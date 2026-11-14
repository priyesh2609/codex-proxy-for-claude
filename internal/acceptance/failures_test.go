package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEvidenceHeaderFailuresStopBeforeSecondPost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		headers func(http.Header)
	}{
		{"missing subscription", func(header http.Header) { header.Set(upstreamAttemptsHeader, "1") }},
		{"wrong subscription", func(header http.Header) {
			header.Set(subscriptionHeader, "enterprise")
			header.Set(upstreamAttemptsHeader, "1")
		}},
		{"duplicate subscription", func(header http.Header) {
			header.Add(subscriptionHeader, "pro")
			header.Add(subscriptionHeader, "pro")
			header.Set(upstreamAttemptsHeader, "1")
		}},
		{"missing attempts", func(header http.Header) { header.Set(subscriptionHeader, "pro") }},
		{"wrong attempts", func(header http.Header) {
			header.Set(subscriptionHeader, "pro")
			header.Set(upstreamAttemptsHeader, "2")
		}},
		{"duplicate attempts", func(header http.Header) {
			header.Set(subscriptionHeader, "pro")
			header.Add(upstreamAttemptsHeader, "1")
			header.Add(upstreamAttemptsHeader, "1")
		}},
		{"missing startup ID", func(header http.Header) {
			header.Set(subscriptionHeader, "pro")
			header.Set(upstreamAttemptsHeader, "1")
			header.Del(startupIDHeader)
		}},
		{"wrong startup ID", func(header http.Header) {
			header.Set(subscriptionHeader, "pro")
			header.Set(upstreamAttemptsHeader, "1")
			header.Set(startupIDHeader, "abcdef0123456789abcdef0123456789")
		}},
		{"duplicate startup ID", func(header http.Header) {
			header.Set(subscriptionHeader, "pro")
			header.Set(upstreamAttemptsHeader, "1")
			header.Add(startupIDHeader, testStartupID)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writer.Header().Set(startupIDHeader, testStartupID)
				test.headers(writer.Header())
				writer.Header().Set("Content-Type", "text/event-stream")
				writer.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			}))
			defer server.Close()
			controller := mustController(t, server.URL, testLimits())
			defer controller.Close()
			_, err := controller.RunOverflow(context.Background())
			assertErrorCode(t, err, ErrorEvidence)
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			local, upstream := controller.Counts()
			if local != 1 || upstream != 0 {
				t.Fatalf("counts = %d/%d, want 1/0", local, upstream)
			}
		})
	}
}

func TestRedirectIsRefusedWithoutFollowingOrRetrying(t *testing.T) {
	t.Parallel()
	var targetCalls atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetCalls.Add(1)
	}))
	defer target.Close()
	var sourceCalls atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sourceCalls.Add(1)
		http.Redirect(writer, request, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	controller := mustController(t, source.URL, testLimits())
	defer controller.Close()

	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorRedirect)
	if sourceCalls.Load() != 1 || targetCalls.Load() != 0 {
		t.Fatalf("source/target calls = %d/%d", sourceCalls.Load(), targetCalls.Load())
	}
}

func TestHTTPFailureDoesNotExposeBodyOrRetry(t *testing.T) {
	t.Parallel()
	const forbidden = "raw-response-secret synthetic-thinking-signature"
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(writer, forbidden)
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorHTTPStatus)
	if strings.Contains(err.Error(), forbidden) || calls.Load() != 1 {
		t.Fatalf("unsafe error or retry: %q calls=%d", err, calls.Load())
	}
}

func TestNearMatchContentTypeIsRejectedBeforeContinuation(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.Header().Set("Content-Type", "text/event-streamish")
		writer.Header().Set(subscriptionHeader, "pro")
		writer.Header().Set(upstreamAttemptsHeader, "1")
		writer.Header().Set(startupIDHeader, testStartupID)
		writer.WriteHeader(http.StatusOK)
		for _, frame := range textFrames("gpt", "text") {
			_, _ = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", frameType(t, frame), frame)
		}
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorContentType)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestOversizedResponseHeadersAreBoundedAndNotRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.Header().Set("X-Oversized", strings.Repeat("x", 16<<10))
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	limits := testLimits()
	limits.MaxResponseHeaderBytes = 1024
	controller := mustController(t, server.URL, limits)
	defer controller.Close()
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorTransport)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestMalformedAndOversizedStreamsStopAfterOnePost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		limits Limits
		stream string
	}{
		{"malformed json", testLimits(), "event: message_start\ndata: {not-json}\n\n"},
		{"mismatched event", testLimits(), "event: message_stop\ndata: {\"type\":\"message_start\"}\n\n"},
		{"incomplete message start", testLimits(), rawSSE(append([]string{marshalFrame(map[string]any{"type": "message_start", "message": map[string]any{"model": "gpt"}})}, textFrames("gpt", "text")[1:]...))},
		{"oversized line", func() Limits { value := testLimits(); value.MaxSSELineBytes = 128; return value }(), "event: message_start\ndata: " + strings.Repeat("x", 256) + "\n\n"},
		{"oversized frame count", func() Limits { value := testLimits(); value.MaxSSEFrames = 1; return value }(), "event: ping\ndata: {\"type\":\"ping\"}\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n"},
		{"oversized body", func() Limits { value := testLimits(); value.MaxBodyBytes = 128; return value }(), "event: ping\ndata: {\"type\":\"ping\",\"padding\":\"" + strings.Repeat("x", 256) + "\"}\n\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writer.Header().Set("Content-Type", "text/event-stream")
				writer.Header().Set(subscriptionHeader, "pro")
				writer.Header().Set(upstreamAttemptsHeader, "1")
				writer.Header().Set(startupIDHeader, testStartupID)
				writer.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(writer, test.stream)
			}))
			defer server.Close()
			controller := mustController(t, server.URL, test.limits)
			defer controller.Close()
			_, err := controller.RunOverflow(context.Background())
			assertErrorCode(t, err, ErrorStream)
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
		})
	}
}

func rawSSE(frames []string) string {
	var stream strings.Builder
	for _, frame := range frames {
		_, _ = fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", frameTypeForString(frame), frame)
	}
	return stream.String()
}

func frameTypeForString(frame string) string {
	var value struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(frame), &value)
	return value.Type
}

func TestTimeoutAndCancellationDoNotRetry(t *testing.T) {
	tests := []struct {
		name      string
		context   func() (context.Context, context.CancelFunc)
		want      ErrorCode
		wantCalls int64
	}{
		{
			name: "deadline",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 25*time.Millisecond)
			},
			want: ErrorTimeout, wantCalls: 1,
		},
		{
			name: "already canceled",
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			want: ErrorCanceled, wantCalls: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				select {
				case <-request.Context().Done():
				case <-time.After(100 * time.Millisecond):
				}
			}))
			defer server.Close()
			limits := testLimits()
			limits.RequestTimeout = 50 * time.Millisecond
			controller := mustController(t, server.URL, limits)
			defer controller.Close()
			ctx, cancel := test.context()
			defer cancel()
			_, err := controller.RunOverflow(ctx)
			assertErrorCode(t, err, test.want)
			if calls.Load() != test.wantCalls {
				t.Fatalf("calls = %d, want %d", calls.Load(), test.wantCalls)
			}
		})
	}
}

func TestMidstreamCancellationStopsWithoutRetry(t *testing.T) {
	var calls atomic.Int64
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.Header().Set(subscriptionHeader, "pro")
		writer.Header().Set(upstreamAttemptsHeader, "1")
		writer.Header().Set(startupIDHeader, testStartupID)
		writer.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(writer, "event: message_start\ndata: %s\n\n", messageStartFrame("gpt"))
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		select {
		case <-request.Context().Done():
		case <-time.After(250 * time.Millisecond):
		}
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := controller.RunOverflow(ctx)
		result <- err
	}()
	<-started
	cancel()
	err := <-result
	assertErrorCode(t, err, ErrorCanceled)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestControllerCannotBeReplayedAfterSuccess(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		call := calls.Add(1)
		subscription := "pro"
		if call == 2 {
			subscription = "enterprise"
		}
		writeStream(t, writer, subscription, textFrames("gpt", "text"))
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	if _, err := controller.RunOverflow(context.Background()); err != nil {
		t.Fatalf("first RunOverflow: %v", err)
	}
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorAlreadyRun)
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestControllerOwnsAProxyFreeBoundedTransport(t *testing.T) {
	t.Parallel()
	controller := mustController(t, "http://127.0.0.1:10001", testLimits())
	defer controller.Close()
	if controller.transport == nil || controller.client.Transport != controller.transport {
		t.Fatal("controller does not own its transport")
	}
	if controller.transport.Proxy != nil {
		t.Fatal("controller transport inherited a proxy")
	}
	if controller.transport.MaxResponseHeaderBytes != testLimits().MaxResponseHeaderBytes ||
		controller.transport.ResponseHeaderTimeout != testLimits().ResponseHeaderTimeout {
		t.Fatalf("transport bounds = %#v", controller.transport)
	}
}

func TestEnterpriseInvalidFirstResponseSuppressesContinuation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		frames []string
	}{
		{"missing thinking and tool", textFrames("gpt-ent", "only text")},
		{"duplicate tool block", enterpriseFirstFrames("sig", true)},
		{"tool before thinking", enterpriseReversedFirstFrames("sig")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				writeStream(t, writer, "enterprise", test.frames)
			}))
			defer server.Close()
			controller := mustController(t, server.URL, testLimits())
			defer controller.Close()
			_, err := controller.RunEnterprisePinned(context.Background())
			assertErrorCode(t, err, ErrorResponse)
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
		})
	}
}

func TestOverflowWrongResponseModelSuppressesSecondPost(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeStream(t, writer, "pro", textFrames("unexpected-model", "text"))
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorResponse)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestOverflowUnsignedThinkingSuppressesSecondPost(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeStream(t, writer, "pro", []string{
			messageStartFrame("gpt"),
			blockStartFrame(0, map[string]any{"type": "thinking", "thinking": ""}),
			blockDeltaFrame(0, map[string]any{"type": "thinking_delta", "thinking": "brief reasoning"}),
			blockStopFrame(0),
			blockStartFrame(1, map[string]any{"type": "text", "text": ""}),
			blockDeltaFrame(1, map[string]any{"type": "text_delta", "text": "accepted"}),
			blockStopFrame(1),
			messageDeltaFrame("end_turn"),
			messageStopFrame(),
		})
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	_, err := controller.RunOverflow(context.Background())
	assertErrorCode(t, err, ErrorResponse)
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestEnterpriseSecondFailureNeverCreatesThirdPost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		second func(http.ResponseWriter)
		want   ErrorCode
	}{
		{"http failure", func(writer http.ResponseWriter) { writer.WriteHeader(http.StatusBadGateway) }, ErrorHTTPStatus},
		{"missing result marker", func(writer http.ResponseWriter) {
			writeStream(t, writer, "enterprise", textFrames("gpt-ent", "wrong final text"))
		}, ErrorResponse},
		{"startup changed", func(writer http.ResponseWriter) {
			writeStreamWithStartup(t, writer, "enterprise", strings.Repeat("a", 32), textFrames("gpt-ent", "completed "+enterpriseResultMarker))
		}, ErrorEvidence},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					writeStream(t, writer, "enterprise", enterpriseFirstFrames("synthetic-signature", false))
					return
				}
				test.second(writer)
			}))
			defer server.Close()
			controller := mustController(t, server.URL, testLimits())
			defer controller.Close()
			_, err := controller.RunEnterprisePinned(context.Background())
			assertErrorCode(t, err, test.want)
			if calls.Load() != 2 {
				t.Fatalf("calls = %d, want 2", calls.Load())
			}
		})
	}
}

func TestConfigurationAndFormattingNeverExposeSecrets(t *testing.T) {
	t.Parallel()
	secretKey := testAPIKey
	config := Config{BaseURL: "http://127.0.0.1:10001", APIKey: secretKey, StartupID: testStartupID, Limits: testLimits()}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	for _, formatted := range []string{fmt.Sprint(config), fmt.Sprintf("%#v", config), string(encoded)} {
		if strings.Contains(formatted, secretKey) {
			t.Fatalf("formatted config exposed key: %q", formatted)
		}
	}
	controller, err := New(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer controller.Close()
	for _, formatted := range []string{fmt.Sprint(controller), fmt.Sprintf("%#v", controller)} {
		if strings.Contains(formatted, secretKey) {
			t.Fatalf("formatted controller exposed key: %q", formatted)
		}
	}
	_, err = New(Config{BaseURL: "http://127.0.0.1:10001?token=url-secret", APIKey: secretKey, StartupID: testStartupID, Limits: testLimits()})
	assertErrorCode(t, err, ErrorInvalidConfiguration)
	if strings.Contains(err.Error(), "url-secret") || strings.Contains(err.Error(), secretKey) {
		t.Fatalf("configuration error exposed secret: %q", err)
	}
}

func TestConfigurationRejectsMalformedKeysAndUnboundedLimits(t *testing.T) {
	t.Parallel()
	tests := []Config{
		{BaseURL: "http://127.0.0.1:10001", APIKey: "cdx_!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!", StartupID: testStartupID, Limits: testLimits()},
		{BaseURL: "http://localhost:10001", APIKey: testAPIKey, StartupID: testStartupID, Limits: testLimits()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, Limits: testLimits()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, StartupID: "not-a-startup-id", Limits: testLimits()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, StartupID: testStartupID, Limits: func() Limits { value := testLimits(); value.MaxBodyBytes = 1 << 40; return value }()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, StartupID: testStartupID, Limits: func() Limits { value := testLimits(); value.MaxSSELineBytes = int(^uint(0) >> 1); return value }()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, StartupID: testStartupID, Limits: func() Limits { value := testLimits(); value.MaxSSEFrames = 10_000_000; return value }()},
		{BaseURL: "http://127.0.0.1:10001", APIKey: testAPIKey, StartupID: testStartupID, Limits: func() Limits { value := testLimits(); value.RequestTimeout = 24 * time.Hour; return value }()},
	}
	for index, config := range tests {
		if _, err := New(config); err == nil {
			t.Fatalf("configuration %d was accepted", index)
		} else {
			assertErrorCode(t, err, ErrorInvalidConfiguration)
		}
	}
}

func mustController(t *testing.T, baseURL string, limits Limits) *Controller {
	t.Helper()
	controller, err := New(Config{BaseURL: baseURL, APIKey: testAPIKey, StartupID: testStartupID, Limits: limits})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	controller.sessionFor = historicalSessionID
	return controller
}

func assertErrorCode(t *testing.T, err error, want ErrorCode) {
	t.Helper()
	var acceptanceError *AcceptanceError
	if !errors.As(err, &acceptanceError) || acceptanceError.Code() != want {
		t.Fatalf("error = %v (%T), want %s", err, err, want)
	}
}

func enterpriseFirstFrames(signature string, duplicateTool bool) []string {
	frames := []string{
		messageStartFrame("gpt-ent"),
		blockStartFrame(0, map[string]any{"type": "thinking", "thinking": ""}),
		blockDeltaFrame(0, map[string]any{"type": "thinking_delta", "thinking": "considered"}),
		blockDeltaFrame(0, map[string]any{"type": "signature_delta", "signature": signature}),
		blockStopFrame(0),
		blockStartFrame(1, map[string]any{"type": "tool_use", "id": "toolu_acceptance", "name": enterpriseToolName, "input": map[string]any{}}),
		blockDeltaFrame(1, map[string]any{"type": "input_json_delta", "partial_json": `{"value":"` + enterpriseToolArgument + `"}`}),
		blockStopFrame(1),
	}
	if duplicateTool {
		frames = append(frames,
			blockStartFrame(2, map[string]any{"type": "tool_use", "id": "toolu_duplicate", "name": enterpriseToolName, "input": map[string]any{}}),
			blockDeltaFrame(2, map[string]any{"type": "input_json_delta", "partial_json": `{"value":"` + enterpriseToolArgument + `"}`}),
			blockStopFrame(2),
		)
	}
	return append(frames, messageDeltaFrame("tool_use"), messageStopFrame())
}

func enterpriseReversedFirstFrames(signature string) []string {
	return []string{
		messageStartFrame("gpt-ent"),
		blockStartFrame(0, map[string]any{"type": "tool_use", "id": "toolu_acceptance", "name": enterpriseToolName, "input": map[string]any{}}),
		blockDeltaFrame(0, map[string]any{"type": "input_json_delta", "partial_json": `{"value":"` + enterpriseToolArgument + `"}`}),
		blockStopFrame(0),
		blockStartFrame(1, map[string]any{"type": "thinking", "thinking": ""}),
		blockDeltaFrame(1, map[string]any{"type": "thinking_delta", "thinking": "considered"}),
		blockDeltaFrame(1, map[string]any{"type": "signature_delta", "signature": signature}),
		blockStopFrame(1),
		messageDeltaFrame("tool_use"),
		messageStopFrame(),
	}
}

// TestPinnedContractRequiresAFixedSessionBinding proves the route-agnostic
// pinned contract refuses to send anything unless a canonical lowercase
// session UUID is bound; a production controller (New) binds none, so no
// pinned scenario can run outside the hermetic fixtures.
func TestPinnedContractRequiresAFixedSessionBinding(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	for _, session := range []string{"", "00000000-0000-4000-8000-00000000000", "00000000-0000-4000-8000-00000000000A", "00000000_0000-4000-8000-000000000001", "g0000000-0000-4000-8000-000000000001"} {
		controller := mustController(t, server.URL, testLimits())
		controller.sessionFor = func(string) string { return session }
		_, err := controller.runPinned(context.Background(), "fixture", "/fixture", "fixture", "fixture-model")
		assertErrorCode(t, err, ErrorInvalidConfiguration)
		controller.Close()
	}
	production, err := New(Config{BaseURL: server.URL, APIKey: testAPIKey, StartupID: testStartupID, Limits: testLimits()})
	if err != nil {
		t.Fatal(err)
	}
	defer production.Close()
	_, err = production.runPinned(context.Background(), proDiagnosticScenario, "/fixture", "fixture", "fixture-model")
	assertErrorCode(t, err, ErrorInvalidConfiguration)
	if calls.Load() != 0 {
		t.Fatalf("invalid session binding sent %d requests", calls.Load())
	}
}
