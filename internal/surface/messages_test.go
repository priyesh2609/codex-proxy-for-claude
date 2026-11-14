package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/surface"
)

func TestMessagesNonStreamTranslatesModelAndPersistsRawUsage(t *testing.T) {
	var posted codex.ResponsesRequest
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			posted = request
			posted.Body = append([]byte(nil), request.Body...)
			return &sliceStream{frames: textFrames("hello", 11, 3)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "pro" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "1" {
		t.Fatalf("evidence headers = %#v", response.Header())
	}
	var upstream struct {
		Model          string `json:"model"`
		Stream         bool   `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	if err := json.Unmarshal(posted.Body, &upstream); err != nil {
		t.Fatal(err)
	}
	if upstream.Model != "gpt-5.5" || !upstream.Stream || !strings.HasPrefix(upstream.PromptCacheKey, "key:") || posted.SessionID != upstream.PromptCacheKey {
		t.Fatalf("upstream=%#v request=%#v", upstream, posted)
	}
	var message struct {
		Type       string                        `json:"type"`
		Model      string                        `json:"model"`
		StopReason string                        `json:"stop_reason"`
		Content    []struct{ Type, Text string } `json:"content"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &message); err != nil {
		t.Fatal(err)
	}
	if message.Type != "message" || message.Model != "gpt" || message.StopReason != "end_turn" || len(message.Content) != 1 || message.Content[0].Text != "hello" {
		t.Fatalf("message=%#v", message)
	}
	var subscription string
	var input, output int64
	if err := h.db.QueryRow(`SELECT subscription,input_tokens,output_tokens FROM usage_records`).Scan(&subscription, &input, &output); err != nil {
		t.Fatal(err)
	}
	if subscription != "pro" || input != 11 || output != 3 {
		t.Fatalf("usage=%s/%d/%d", subscription, input, output)
	}
}

func TestMessagesMeterOnlyWhenTerminalIncludesProviderUsage(t *testing.T) {
	tests := []struct {
		name          string
		stream        bool
		usageField    string
		wantUsageRows int
	}{
		{name: "buffered omitted", stream: false, usageField: "", wantUsageRows: 0},
		{name: "streamed null", stream: true, usageField: `,"usage":null`, wantUsageRows: 0},
		{name: "explicit zero usage", stream: false, usageField: `,"usage":{"input_tokens":0,"output_tokens":0}`, wantUsageRows: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			frames := []codex.Frame{
				{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"item_1","type":"message","content":[{"type":"output_text","text":"ok"}]}}`)},
				{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[]` + test.usageField + `}}`)},
			}
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					return &sliceStream{frames: frames}, nil
				},
			}
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			body := fmt.Sprintf(`{"model":"gpt","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, test.stream)
			response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(body))
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			var usageRows int
			if err := h.db.QueryRow(`SELECT count(*) FROM usage_records`).Scan(&usageRows); err != nil {
				t.Fatal(err)
			}
			if usageRows != test.wantUsageRows {
				t.Fatalf("usage rows=%d want=%d", usageRows, test.wantUsageRows)
			}
		})
	}
}

func TestSessionHeaderRejectsMalformedValuesBeforeStatefulUse(t *testing.T) {
	for _, path := range []string{
		"/anthropic/v1/messages",
		"/anthropic/v1/messages/count_tokens",
	} {
		t.Run(path, func(t *testing.T) {
			var upstreamCalls int
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					upstreamCalls++
					return &sliceStream{frames: textFrames("must not run", 1, 1)}, nil
				},
			}
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
			setTestAuth(request, path, h.token)
			request.Header.Set("content-type", "application/json")
			request.Header.Set("x-claude-code-session-id", strings.Repeat("credential-shaped-session", 64))
			response := httptest.NewRecorder()

			h.handler.ServeHTTP(response, request)

			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) {
				t.Fatalf("response=%d body=%s", response.Code, response.Body.String())
			}
			if upstreamCalls != 0 || h.affinity.Len() != 0 {
				t.Fatalf("malformed session reached stateful use: upstream=%d affinity=%d", upstreamCalls, h.affinity.Len())
			}
			if values := request.Header.Values("x-claude-code-session-id"); len(values) != 0 {
				t.Fatalf("malformed session retained on request: %#v", values)
			}
			var retained int
			if err := h.db.QueryRow(`SELECT count(*) FROM request_log WHERE session_id IS NOT NULL OR prompt_cache_key IS NOT NULL`).Scan(&retained); err != nil {
				t.Fatal(err)
			}
			if retained != 0 {
				t.Fatalf("malformed session was retained in %d request log rows", retained)
			}
		})
	}
}

func TestSessionHeaderRejectsMultipleValues(t *testing.T) {
	var upstreamCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			upstreamCalls++
			return &sliceStream{frames: textFrames("must not run", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set(httpserver.LocalKeyHeader, h.token)
	request.Header.Set("content-type", "application/json")
	request.Header["X-Claude-Code-Session-Id"] = []string{
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"credential-shaped-second-value",
	}
	response := httptest.NewRecorder()

	h.handler.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest || upstreamCalls != 0 || len(request.Header.Values("x-claude-code-session-id")) != 0 {
		t.Fatalf("response=%d upstream=%d retained=%#v body=%s", response.Code, upstreamCalls, request.Header.Values("x-claude-code-session-id"), response.Body.String())
	}
}

func TestSessionHeaderCanonicalizesUUIDBeforeAffinityCacheLogAndUpstream(t *testing.T) {
	const canonicalSession = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	var posted codex.ResponsesRequest
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			posted = request
			posted.Body = append([]byte(nil), request.Body...)
			return &sliceStream{frames: textFrames("ok", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set(httpserver.LocalKeyHeader, h.token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-claude-code-session-id", strings.ToUpper(canonicalSession))
	response := httptest.NewRecorder()

	h.handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("response=%d body=%s", response.Code, response.Body.String())
	}
	if got := request.Header.Get("x-claude-code-session-id"); got != canonicalSession {
		t.Fatalf("canonical request header=%q, want %q", got, canonicalSession)
	}
	var wire struct {
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	if err := json.Unmarshal(posted.Body, &wire); err != nil {
		t.Fatal(err)
	}
	if posted.SessionID != canonicalSession || wire.PromptCacheKey != canonicalSession {
		t.Fatalf("upstream session=%q cache=%q", posted.SessionID, wire.PromptCacheKey)
	}
	if target, ok := h.affinity.Get(canonicalSession); !ok || target != "pro:gpt-5.5" {
		t.Fatalf("canonical affinity=%q present=%v", target, ok)
	}
	if _, ok := h.affinity.Get(strings.ToUpper(canonicalSession)); ok {
		t.Fatal("non-canonical session retained in affinity")
	}
	var storedSession, storedCache string
	if err := h.db.QueryRow(`SELECT session_id,prompt_cache_key FROM request_log`).Scan(&storedSession, &storedCache); err != nil {
		t.Fatal(err)
	}
	if storedSession != canonicalSession || storedCache != canonicalSession {
		t.Fatalf("stored session=%q cache=%q", storedSession, storedCache)
	}
}

func TestDirectOneMillionAliasIsRejectedWhenNotAdvertised(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("scaled", 272000, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	listed := h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	if strings.Contains(listed.Body.String(), `gpt-pro[1m]`) {
		t.Fatalf("ineligible one-million alias was advertised: %s", listed.Body.String())
	}
	response := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt-pro[1m]","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"type":"not_found_error"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestMessagesStreamUsesAnthropicSSEOrderAndFlushes(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("hello", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	text := response.Body.String()
	want := []string{"event: message_start", "event: content_block_start", "event: content_block_delta", "event: content_block_stop", "event: message_delta", "event: message_stop"}
	position := -1
	for _, marker := range want {
		next := strings.Index(text[position+1:], marker)
		if next < 0 {
			t.Fatalf("missing %q in %s", marker, text)
		}
		position += next + 1
	}
}

func TestMessagesStreamStartsWithEstimatedInputAndFinishesWithExactProviderUsage(t *testing.T) {
	frames := []codex.Frame{
		{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"item_1","type":"message","content":[{"type":"output_text","text":"hello"}]}}`)},
		{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":15},"output_tokens":10}}}`)},
	}
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: frames}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"system":"follow instructions","messages":[{"role":"user","content":"explain the token counter"}]}`))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var start struct {
		Message struct {
			Usage canonical.Usage `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(sseEventData(t, response.Body.String(), "message_start"), &start); err != nil {
		t.Fatal(err)
	}
	if start.Message.Usage.InputTokens <= 0 || start.Message.Usage.OutputTokens != 0 {
		t.Fatalf("message_start usage=%#v", start.Message.Usage)
	}
	var terminal struct {
		Usage canonical.Usage `json:"usage"`
	}
	if err := json.Unmarshal(sseEventData(t, response.Body.String(), "message_delta"), &terminal); err != nil {
		t.Fatal(err)
	}
	if terminal.Usage.InputTokens != 45 || terminal.Usage.CacheReadTokens != 40 || terminal.Usage.CacheWriteTokens != 15 || terminal.Usage.OutputTokens != 10 {
		t.Fatalf("message_delta usage=%#v", terminal.Usage)
	}
}

func sseEventData(t *testing.T, stream, event string) []byte {
	t.Helper()
	prefix := "event: " + event + "\ndata: "
	for _, block := range strings.Split(stream, "\n\n") {
		if strings.HasPrefix(block, prefix) {
			return []byte(strings.TrimPrefix(block, prefix))
		}
	}
	t.Fatalf("SSE event %q missing from %s", event, stream)
	return nil
}

func TestOverflowRebuildsRequestAndDropsCrossSubscriptionContinuity(t *testing.T) {
	var mu sync.Mutex
	var proBody, enterpriseBody []byte
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			mu.Lock()
			proBody = append([]byte(nil), request.Body...)
			mu.Unlock()
			return nil, &codex.ProviderError{StatusCode: http.StatusTooManyRequests, Kind: codex.ErrorRateLimit, RetryAfter: 2 * time.Second}
		},
		credentials.Enterprise: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			mu.Lock()
			enterpriseBody = append([]byte(nil), request.Body...)
			mu.Unlock()
			return &sliceStream{frames: textFrames("overflow", 777, 2)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	signature, ok := h.sigStore.Store("pro", []byte("pro-encrypted-content"), h.sigKey)
	if !ok {
		t.Fatal("store continuity")
	}
	body := []byte(`{"model":"gpt","stream":false,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"` + signature + `"}]},{"role":"user","content":"again"}]}`)
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(string(body)))
	request.Header.Set(httpserver.LocalKeyHeader, h.token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-claude-code-session-id", "00000000-0000-4000-8000-000000000010")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "enterprise" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "2" {
		t.Fatalf("overflow evidence headers = %#v", response.Header())
	}
	var enterprise struct {
		Input []struct {
			Type      string `json:"type"`
			Encrypted string `json:"encrypted_content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(enterpriseBody, &enterprise); err != nil {
		t.Fatal(err)
	}
	for _, item := range enterprise.Input {
		if item.Type == "reasoning" || item.Encrypted != "" {
			t.Fatalf("enterprise continuity item=%#v body=%s", item, enterpriseBody)
		}
	}
	if !bytes.Contains(proBody, []byte("pro-encrypted-content")) || bytes.Contains(enterpriseBody, []byte("pro-encrypted-content")) {
		t.Fatalf("continuity pro=%s enterprise=%s", proBody, enterpriseBody)
	}
	for _, body := range [][]byte{proBody, enterpriseBody} {
		var wire struct {
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		if err := json.Unmarshal(body, &wire); err != nil || wire.PromptCacheKey != "00000000-0000-4000-8000-000000000010" {
			t.Fatalf("cache key=%q err=%v body=%s", wire.PromptCacheKey, err, body)
		}
	}
	if !h.breaker.IsOpen("pro:gpt-5.5") {
		t.Fatal("rate limited Pro target did not open")
	}
	var requestID, logSubscription, usageSubscription, requestedModel, actualModel, diagnostics string
	var cacheRead, cacheWrite, input, output, reasoning int64
	var ttft *int64
	var status int
	if err := h.db.QueryRow(`
SELECT l.request_id,l.subscription,l.cache_read_tokens,l.cache_write_tokens,l.status,l.diagnostics,
       u.subscription,u.requested_model,u.actual_model,u.input_tokens,u.output_tokens,u.reasoning_tokens,u.ttft_ms
FROM request_log l JOIN usage_records u ON u.request_id=l.request_id`).Scan(
		&requestID, &logSubscription, &cacheRead, &cacheWrite, &status, &diagnostics,
		&usageSubscription, &requestedModel, &actualModel, &input, &output, &reasoning, &ttft,
	); err != nil {
		t.Fatal(err)
	}
	if requestID == "" || logSubscription != "enterprise" || usageSubscription != "enterprise" || requestedModel != "gpt" || actualModel != "gpt-5.5" || status != 200 || input != 777 || output != 2 || cacheRead != 0 || cacheWrite != 0 || reasoning != 0 || ttft == nil || *ttft < 0 {
		t.Fatalf("overflow accounting id=%q logSub=%q usageSub=%q requested=%q actual=%q status=%d input=%d output=%d read=%d write=%d reasoning=%d ttft=%v", requestID, logSubscription, usageSubscription, requestedModel, actualModel, status, input, output, cacheRead, cacheWrite, reasoning, ttft)
	}
	if diagnostics != `["thinking_continuity_miss"]` {
		t.Fatalf("overflow diagnostics=%s", diagnostics)
	}
	var logCount, usageCount int
	_ = h.db.QueryRow(`SELECT count(*) FROM request_log`).Scan(&logCount)
	_ = h.db.QueryRow(`SELECT count(*) FROM usage_records`).Scan(&usageCount)
	if logCount != 1 || usageCount != 1 {
		t.Fatalf("overflow rows log=%d usage=%d", logCount, usageCount)
	}
	completed := h.logs.snapshot()
	if len(completed) != 1 || completed[0].RequestID != requestID || completed[0].Subscription != "enterprise" || completed[0].Alias != "gpt" || completed[0].ActualModel != "gpt-5.5" || completed[0].Status != 200 || !reflect.DeepEqual(completed[0].Diagnostics, []string{"thinking_continuity_miss"}) {
		t.Fatalf("structured completion=%#v", completed)
	}
	affinitySize := h.affinity.Len()
	countRequest := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"same session"}]}`))
	countRequest.Header.Set(httpserver.LocalKeyHeader, h.token)
	countRequest.Header.Set("content-type", "application/json")
	countRequest.Header.Set("x-claude-code-session-id", "00000000-0000-4000-8000-000000000010")
	countResponse := httptest.NewRecorder()
	h.handler.ServeHTTP(countResponse, countRequest)
	var count struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if countResponse.Code != http.StatusOK || json.Unmarshal(countResponse.Body.Bytes(), &count) != nil || count.InputTokens != 27 {
		t.Fatalf("post-overflow count status=%d body=%s count=%d", countResponse.Code, countResponse.Body.String(), count.InputTokens)
	}
	if h.affinity.Len() != affinitySize {
		t.Fatalf("count_tokens mutated affinity size from %d to %d", affinitySize, h.affinity.Len())
	}
}

func TestDroppedAndUnknownContentDiagnosticsArePersistedAsAllowlistedFlags(t *testing.T) {
	frames := append([]codex.Frame{{Event: "response.future_event", Data: []byte(`{"type":"response.future_event","attacker":"not logged"}`)}}, textFrames("ok", 1, 1)...)
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: frames}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	body := []byte(`{"model":"gpt","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}},{"type":"document","title":"drop"},{"type":"redacted_thinking","data":"drop"}]}]}`)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", body)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var diagnostics string
	if err := h.db.QueryRow(`SELECT diagnostics FROM request_log`).Scan(&diagnostics); err != nil {
		t.Fatal(err)
	}
	if diagnostics != `["dropped_cache_control","dropped_document","dropped_redacted_thinking","unknown_response_event"]` || strings.Contains(diagnostics, "attacker") {
		t.Fatalf("diagnostics=%s", diagnostics)
	}
}

func TestPinnedFailureNeverCrossesSubscriptionAndCancellationIsUnmetered(t *testing.T) {
	var proCalls, enterpriseCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(ctx context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, &codex.ProviderError{StatusCode: 503, Kind: codex.ErrorUpstream5xx}
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("no", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	pinned := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if pinned.Code != http.StatusBadGateway || proCalls != 1 || enterpriseCalls != 0 {
		t.Fatalf("pinned=%d pro=%d enterprise=%d body=%s", pinned.Code, proCalls, enterpriseCalls, pinned.Body.String())
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "/s/pro/anthropic/v1/messages", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`)).WithContext(canceled)
	request.Header.Set("x-api-key", h.token)
	request.Header.Set("content-type", "application/json")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != 499 || !strings.Contains(response.Body.String(), `"type":"client_canceled"`) {
		t.Fatalf("cancel=%d %s", response.Code, response.Body.String())
	}
	var usage int
	if err := h.db.QueryRow(`SELECT count(*) FROM usage_records`).Scan(&usage); err != nil || usage != 0 {
		t.Fatalf("usage=%d err=%v", usage, err)
	}
}

func TestBufferedMalformedStreamRetriesButCommittedStreamDoesNot(t *testing.T) {
	var proCalls, enterpriseCalls int
	malformed := errors.New("malformed")
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			return &sliceStream{err: malformed}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("recovered", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	buffered := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if buffered.Code != http.StatusOK || proCalls != 1 || enterpriseCalls != 1 {
		t.Fatalf("buffered=%d calls=%d/%d body=%s", buffered.Code, proCalls, enterpriseCalls, buffered.Body.String())
	}

	proCalls, enterpriseCalls = 0, 0
	clients[credentials.Pro] = func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
		proCalls++
		frames := textFrames("partial", 2, 1)
		return &sliceStream{frames: frames[:1], err: malformed}, nil
	}
	streamed := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if streamed.Code != http.StatusOK || proCalls != 1 || enterpriseCalls != 0 || !strings.Contains(streamed.Body.String(), "event: error") {
		t.Fatalf("streamed=%d calls=%d/%d body=%s", streamed.Code, proCalls, enterpriseCalls, streamed.Body.String())
	}
	if streamed.Header().Get("X-Codex-Proxy-Subscription") != "pro" || streamed.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "1" {
		t.Fatalf("committed failure evidence headers = %#v", streamed.Header())
	}
	requestID := streamed.Header().Get("X-Request-ID")
	if requestID == "" || !strings.Contains(streamed.Body.String(), "request_id="+requestID) {
		t.Fatalf("streamed failure omitted correlation id: id=%q body=%s", requestID, streamed.Body.String())
	}
	events := h.logs.snapshot()
	if len(events) != 2 || events[1].Provider.Kind != codex.ErrorMalformedStream || events[1].Provider.Code != "unclassified_stream_error" {
		t.Fatalf("stream failure classification=%#v", events)
	}
	if events[1].Stream.LastEvent != "response.output_item.done" || events[1].Stream.Frames != 1 || events[1].Stream.Bytes == 0 || !events[1].Stream.Committed {
		t.Fatalf("stream failure position=%#v", events[1].Stream)
	}
}

func TestLocalAcquireRaceExcludesTargetAndUsesSiblingWithoutBreakerStrike(t *testing.T) {
	var proCalls, enterpriseCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	limiter := &acquireRaceLimiter{delegate: meter.NewLimiter(meter.LimiterOptions{})}
	h := newHarnessWithLimiter(t, testConfig(), testCatalogs(), clients, limiter)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || proCalls != 0 || enterpriseCalls != 1 {
		t.Fatalf("status=%d calls=%d/%d body=%s", response.Code, proCalls, enterpriseCalls, response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "enterprise" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "1" {
		t.Fatalf("local overflow evidence headers = %#v", response.Header())
	}
	if got := h.breaker.StrikeCount(); got != 0 {
		t.Fatalf("local acquire race recorded %d breaker strikes", got)
	}
}

func TestProviderAuthFailureOverflowsBareWithoutStrikeButPinnedReturns401(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			if request.OnAttempt != nil {
				request.OnAttempt()
			}
			return nil, &codex.ProviderError{StatusCode: http.StatusUnauthorized, Kind: codex.ErrorAuth}
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	bare := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := bare.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || bare.breaker.StrikeCount() != 0 {
		t.Fatalf("bare auth response=%d strikes=%d body=%s", response.Code, bare.breaker.StrikeCount(), response.Body.String())
	}

	pinned := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response = pinned.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusUnauthorized || pinned.breaker.StrikeCount() != 0 || !strings.Contains(response.Body.String(), `"type":"authentication_error"`) {
		t.Fatalf("pinned auth response=%d strikes=%d body=%s", response.Code, pinned.breaker.StrikeCount(), response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "pro" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "2" {
		t.Fatalf("pinned auth evidence headers = %#v", response.Header())
	}
}

func TestCredentialGenerationChangeDoesNotStrikeOrOverflow(t *testing.T) {
	var proCalls, enterpriseCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			if request.OnAttempt != nil {
				request.OnAttempt()
			}
			return nil, &codex.ProviderError{Kind: codex.ErrorCredentialChanged}
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("must not overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusServiceUnavailable || proCalls != 1 || enterpriseCalls != 0 || h.breaker.StrikeCount() != 0 {
		t.Fatalf("credential change response=%d calls=%d/%d strikes=%d body=%s",
			response.Code, proCalls, enterpriseCalls, h.breaker.StrikeCount(), response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "pro" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "2" ||
		!strings.Contains(response.Body.String(), `"type":"api_error"`) {
		t.Fatalf("credential change evidence headers=%#v body=%s", response.Header(), response.Body.String())
	}
}

func TestProviderAttemptExhaustionRetainsProviderOrigin(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return nil, &codex.ProviderError{StatusCode: http.StatusUnauthorized, Kind: codex.ErrorAuth}
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return nil, &codex.ProviderError{StatusCode: http.StatusUnauthorized, Kind: codex.ErrorAuth}
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "2" {
		t.Fatalf("response=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var origin, subscription string
	var status int
	if err := h.db.QueryRow(`SELECT origin,subscription,status FROM request_log`).Scan(&origin, &subscription, &status); err != nil {
		t.Fatal(err)
	}
	if origin != "provider" || subscription != "enterprise" || status != http.StatusServiceUnavailable {
		t.Fatalf("origin=%q subscription=%q status=%d", origin, subscription, status)
	}
}

func TestResponseFailedIsServerFailureAndRetriesOnlyBeforeCommit(t *testing.T) {
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"error":{"code":"upstream_error"}}}`)}
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{failed}}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	snapshot := h.breaker.Snapshot()["pro:gpt-5.5"]
	if snapshot.FailureKind != router.FailureServer {
		t.Fatalf("response.failed classified as %q, want server", snapshot.FailureKind)
	}
}

func TestResponseFailedAfterCreatedAndItemAddedRetriesBeforeContent(t *testing.T) {
	created := codex.Frame{Event: "response.created", Data: []byte(`{"type":"response.created","response":{"status":"in_progress"}}`)}
	added := codex.Frame{Event: "response.output_item.added", Data: []byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"item_1","type":"message","content":[]}}`)}
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"upstream_error"}}}`)}
	var enterpriseCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{created, added, failed}}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || enterpriseCalls != 1 || !strings.Contains(response.Body.String(), "overflow") {
		t.Fatalf("response=%d enterprise=%d body=%s", response.Code, enterpriseCalls, response.Body.String())
	}
	if response.Header().Get("X-Codex-Proxy-Subscription") != "enterprise" || response.Header().Get("X-Codex-Proxy-Upstream-Attempts") != "2" {
		t.Fatalf("overflow evidence headers = %#v", response.Header())
	}
}

func TestResponseFailedRequestRejectionsDoNotOverflowOrStrike(t *testing.T) {
	tests := []struct {
		name        string
		errorBody   string
		wantMessage string
		wantLogDiag string
	}{
		{
			name: "context", errorBody: `{"message":"request exceeds the context window"}`,
			wantMessage: "request exceeds the context window", wantLogDiag: `[]`,
		},
		{
			name: "image", errorBody: `{"message":"image input is not supported"}`,
			wantMessage: "image input is not supported", wantLogDiag: `["image_unsupported"]`,
		},
		{
			name: "generic", errorBody: `{"type":"invalid_request_error","code":"unsupported_value","message":"private provider detail"}`,
			wantMessage: "upstream rejected request (type=invalid_request_error, code=unsupported_value)", wantLogDiag: `[]`,
		},
		{
			name: "unknown", errorBody: `{"message":"private unknown failure"}`,
			wantMessage: "upstream rejected request", wantLogDiag: `[]`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":` + test.errorBody + `}}`)}
			enterpriseCalls := 0
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					return &sliceStream{frames: []codex.Frame{failed}}, nil
				},
				credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					enterpriseCalls++
					return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
				},
			}
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
			if response.Code != http.StatusBadRequest || enterpriseCalls != 0 || h.breaker.StrikeCount() != 0 {
				t.Fatalf("response=%d enterprise=%d strikes=%d body=%s", response.Code, enterpriseCalls, h.breaker.StrikeCount(), response.Body.String())
			}
			if !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) || !strings.Contains(response.Body.String(), test.wantMessage) || strings.Contains(response.Body.String(), "private") {
				t.Fatalf("unsafe or incorrect response body=%s", response.Body.String())
			}
			var diagnostics string
			if err := h.db.QueryRow(`SELECT diagnostics FROM request_log`).Scan(&diagnostics); err != nil {
				t.Fatal(err)
			}
			if diagnostics != test.wantLogDiag {
				t.Fatalf("diagnostics=%s want=%s", diagnostics, test.wantLogDiag)
			}
		})
	}
}

func TestPreContentResponseFailedRequestRejectionReturnsHTTPErrorWithoutOverflow(t *testing.T) {
	created := codex.Frame{Event: "response.created", Data: []byte(`{"type":"response.created","response":{"status":"in_progress"}}`)}
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"message":"request exceeds the context window"}}}`)}
	enterpriseCalls := 0
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{created, failed}}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusBadRequest || enterpriseCalls != 0 || h.breaker.StrikeCount() != 0 {
		t.Fatalf("response=%d enterprise=%d strikes=%d body=%s", response.Code, enterpriseCalls, h.breaker.StrikeCount(), response.Body.String())
	}
	if strings.Contains(response.Body.String(), "event:") || !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) || !strings.Contains(response.Body.String(), "request exceeds the context window") {
		t.Fatalf("stream body=%s", response.Body.String())
	}
	var status int
	if err := h.db.QueryRow(`SELECT status FROM request_log`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("request log status=%d want=%d", status, http.StatusBadRequest)
	}
}

func TestCommittedContentThenResponseFailedEmitsNativeSSEErrorWithoutOverflow(t *testing.T) {
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"invalid_request_error","code":"missing_required_parameter","param":"input[1].summary","message":"private provider detail"}}}`)}
	partial := textFrames("partial", 2, 1)[0]
	enterpriseCalls := 0
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{partial, failed}}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || enterpriseCalls != 0 || h.breaker.StrikeCount() != 0 {
		t.Fatalf("response=%d enterprise=%d strikes=%d body=%s", response.Code, enterpriseCalls, h.breaker.StrikeCount(), response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "event: message_start") || !strings.Contains(response.Body.String(), "partial") || !strings.Contains(response.Body.String(), "event: error") || !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("stream body=%s", response.Body.String())
	}
	events := h.logs.snapshot()
	if len(events) != 1 {
		t.Fatalf("completion events=%#v", events)
	}
	completion := events[0]
	if completion.Status != http.StatusBadRequest || completion.ErrorType != "invalid_request_error" || completion.Provider.Type != "invalid_request_error" || completion.Provider.Code != "missing_required_parameter" || completion.Provider.Param != "input[1].summary" {
		t.Fatalf("committed provider failure was not captured: %#v", completion)
	}
	if strings.Contains(completion.Provider.Message, "private") {
		t.Fatalf("completion leaked provider message: %#v", completion.Provider)
	}
}

func TestFailedResponseWithUsageIsMeteredAtMappedStatus(t *testing.T) {
	created := codex.Frame{Event: "response.created", Data: []byte(`{"type":"response.created","response":{"status":"in_progress"}}`)}
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"message":"image input is not supported"},"usage":{"input_tokens":5,"output_tokens":0}}}`)}
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{created, failed}}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var subscription string
	var input, output int64
	var ttft *int64
	var status int
	if err := h.db.QueryRow(`SELECT subscription,input_tokens,output_tokens,ttft_ms,status FROM usage_records`).Scan(&subscription, &input, &output, &ttft, &status); err != nil {
		t.Fatal(err)
	}
	if subscription != "pro" || input != 5 || output != 0 || ttft == nil || *ttft < 0 || status != http.StatusBadRequest {
		t.Fatalf("usage=%s/%d/%d ttft=%v status=%d", subscription, input, output, ttft, status)
	}
}

func TestTTFTMeasuresFirstUpstreamFrameBeforeDelayedContent(t *testing.T) {
	const delay = 100 * time.Millisecond
	created := codex.Frame{Event: "response.created", Data: []byte(`{"type":"response.created","response":{"status":"in_progress"}}`)}
	frames := append([]codex.Frame{created}, textFrames("delayed", 2, 1)...)
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &delayAfterFirstFrameStream{sliceStream: sliceStream{frames: frames}, delay: delay}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	started := time.Now()
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	elapsedMillis := time.Since(started).Milliseconds()
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var ttft int64
	if err := h.db.QueryRow(`SELECT ttft_ms FROM usage_records`).Scan(&ttft); err != nil {
		t.Fatal(err)
	}
	if elapsedMillis-ttft < delay.Milliseconds()/2 {
		t.Fatalf("ttft=%dms elapsed=%dms; TTFT included delayed content", ttft, elapsedMillis)
	}
}

type delayAfterFirstFrameStream struct {
	sliceStream
	delay time.Duration
}

func (s *delayAfterFirstFrameStream) Next() (codex.Frame, error) {
	if s.index == 1 {
		time.Sleep(s.delay)
	}
	return s.sliceStream.Next()
}

func TestHTTPProviderRejectionWithUsageIsMetered(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return nil, &codex.ProviderError{
				StatusCode: http.StatusBadRequest, Kind: codex.ErrorUpstream4xx,
				Message: "image input is not supported", UsagePresent: true,
				Usage: canonical.ProviderUsage{InputTokens: 4, OutputTokens: 1},
			}
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var input int64
	var status int
	if err := h.db.QueryRow(`SELECT input_tokens,status FROM usage_records`).Scan(&input, &status); err != nil {
		t.Fatal(err)
	}
	if input != 4 || status != http.StatusBadRequest {
		t.Fatalf("usage input=%d status=%d", input, status)
	}
}

func TestRetryableFailedResponseUsageAndOverflowSuccessAreBothMetered(t *testing.T) {
	failed := codex.Frame{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"upstream_error"},"usage":{"input_tokens":7,"output_tokens":1}}}`)}
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: []codex.Frame{failed}}, nil
		},
		credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("overflow", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	rows, err := h.db.Query(`SELECT request_id,subscription,input_tokens,status FROM usage_records ORDER BY subscription`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type usageRow struct {
		requestID, subscription string
		input                   int64
		status                  int
	}
	var got []usageRow
	for rows.Next() {
		var row usageRow
		if err := rows.Scan(&row.requestID, &row.subscription, &row.input, &row.status); err != nil {
			t.Fatal(err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].subscription != "enterprise" || got[0].input != 2 || got[0].status != http.StatusOK || got[1].subscription != "pro" || got[1].input != 7 || got[1].status != http.StatusBadGateway || got[0].requestID == got[1].requestID {
		t.Fatalf("usage rows=%#v", got)
	}
}

type failingResponseWriter struct {
	header      http.Header
	status      int
	remaining   int
	writeErr    error
	flushErr    error
	writtenByte int
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingResponseWriter) WriteHeader(status int) { w.status = status }

func (w *failingResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.writeErr == nil {
		w.writtenByte += len(data)
		return len(data), nil
	}
	count := w.remaining
	if count > len(data) {
		count = len(data)
	}
	if count < 0 {
		count = 0
	}
	w.remaining -= count
	w.writtenByte += count
	return count, w.writeErr
}

func (w *failingResponseWriter) FlushError() error { return w.flushErr }

func TestDownstreamWriteAndFlushFailuresNeverOverflowOrStrike(t *testing.T) {
	for _, test := range []struct {
		name      string
		stream    bool
		remaining int
		writeErr  error
		flushErr  error
	}{
		{name: "stream partial write", stream: true, remaining: 1, writeErr: errors.New("client writer closed")},
		{name: "stream flush", stream: true, flushErr: errors.New("client flush failed")},
		{name: "buffered partial write", remaining: 1, writeErr: errors.New("client writer closed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			var enterpriseCalls int
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					return &sliceStream{frames: textFrames("hello", 2, 1)}, nil
				},
				credentials.Enterprise: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					enterpriseCalls++
					return &sliceStream{frames: textFrames("wrong", 2, 1)}, nil
				},
			}
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			writer := &failingResponseWriter{remaining: test.remaining, writeErr: test.writeErr, flushErr: test.flushErr}
			body := fmt.Sprintf(`{"model":"gpt","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, test.stream)
			request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(body))
			request.Header.Set(httpserver.LocalKeyHeader, h.token)
			request.Header.Set("content-type", "application/json")
			h.handler.ServeHTTP(writer, request)
			if enterpriseCalls != 0 || h.breaker.StrikeCount() != 0 {
				t.Fatalf("enterprise calls=%d strikes=%d", enterpriseCalls, h.breaker.StrikeCount())
			}
			var usage int
			if err := h.db.QueryRow(`SELECT count(*) FROM usage_records`).Scan(&usage); err != nil || usage != 0 {
				t.Fatalf("usage=%d err=%v", usage, err)
			}
		})
	}
}

func TestProviderImageAndContextErrorsAreNativeAndNotRetried(t *testing.T) {
	for _, test := range []struct{ name, message string }{
		{"image", "image input is not supported"},
		{"context", "exceeds the context window"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
					calls++
					return nil, &codex.ProviderError{StatusCode: 400, Kind: codex.ErrorUpstream4xx, Message: test.message}
				},
			}
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			body := `{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`
			response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(body))
			if response.Code != 400 || calls != 1 || !strings.Contains(response.Body.String(), test.message) || !strings.Contains(response.Body.String(), "invalid_request_error") {
				t.Fatalf("response=%d calls=%d body=%s", response.Code, calls, response.Body.String())
			}
			var diagnostics string
			if err := h.db.QueryRow(`SELECT diagnostics FROM request_log`).Scan(&diagnostics); err != nil {
				t.Fatal(err)
			}
			if test.name == "image" && diagnostics != `["image_unsupported"]` {
				t.Fatalf("image diagnostics=%s", diagnostics)
			}
			if test.name == "context" && diagnostics != `[]` {
				t.Fatalf("context diagnostics=%s", diagnostics)
			}
		})
	}
}

func TestGenericProvider4xxReturnsOnlySanitizedTypeAndCode(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return nil, &codex.ProviderError{StatusCode: 400, Kind: codex.ErrorUpstream4xx, Type: "invalid_request_error", Code: "unsupported_value"}
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "type=invalid_request_error") || !strings.Contains(response.Body.String(), "code=unsupported_value") || strings.Contains(response.Body.String(), "private") {
		t.Fatalf("response=%d body=%s", response.Code, response.Body.String())
	}
}

func TestMissingRequiredParameterReturnsSafeParamAndCorrelationID(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return nil, &codex.ProviderError{
				StatusCode: 400, Kind: codex.ErrorUpstream4xx,
				Type: "invalid_request_error", Code: "missing_required_parameter", Param: "input[2].output",
			}
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","max_tokens":32768,"messages":[{"role":"user","content":"hi"}]}`))
	requestID := response.Header().Get("X-Request-ID")
	if response.Code != http.StatusBadRequest || requestID == "" ||
		!strings.Contains(response.Body.String(), "param=input[2].output") ||
		!strings.Contains(response.Body.String(), "request_id="+requestID) {
		t.Fatalf("response=%d request_id=%q body=%s", response.Code, requestID, response.Body.String())
	}
	events := h.logs.snapshot()
	if len(events) != 1 || events[0].Provider.Code != "missing_required_parameter" || events[0].Provider.Param != "input[2].output" {
		t.Fatalf("provider completion=%#v", events)
	}
	if events[0].Shape.Model != "gpt-5.5" || events[0].Shape.RequestedMaxOutputTokens != 32768 || events[0].Shape.InputTypes["message"] != 1 || len(events[0].Shape.MissingRequired) != 0 {
		t.Fatalf("request shape=%#v", events[0].Shape)
	}
}

var _ = router.FailureTransport
var _ = errors.Is

// An empty POST reaches the surface as http.NoBody with no body view; like
// every other unparseable body it is a 400 invalid_request_error that keeps
// its X-Request-ID, never a recovered nil-view panic answered as a 500.
// harness.request cannot express this: bytes.NewReader(nil) is not NoBody.
func TestEmptyBodyMessagesAndCountAreInvalidRequests(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	for _, path := range []string{
		"/s/pro/anthropic/v1/messages", "/s/pro/anthropic/v1/messages/count_tokens",
		"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens",
	} {
		request := httptest.NewRequest(http.MethodPost, path, nil)
		request.Body, request.ContentLength = http.NoBody, 0
		setTestAuth(request, path, h.token)
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"invalid_request_error"`) ||
			response.Header().Get("X-Request-ID") == "" {
			t.Fatalf("%s with an empty body: status=%d request-id=%q body=%s", path, response.Code,
				response.Header().Get("X-Request-ID"), response.Body.String())
		}
	}
}

// endlessStream is a Codex stream that never ends: after the item and part
// openings it yields 32 KiB text deltas until it is closed.
type endlessStream struct {
	n      int
	once   sync.Once
	closed chan struct{}
}

func newEndlessStream() *endlessStream { return &endlessStream{closed: make(chan struct{})} }

func (s *endlessStream) Next() (codex.Frame, error) {
	select {
	case <-s.closed:
		return codex.Frame{}, context.Canceled
	default:
	}
	s.n++
	frame := func(event, fields string) (codex.Frame, error) {
		return codex.Frame{Event: event, Data: []byte(`{"type":"` + event + `",` + fields + `}`)}, nil
	}
	switch s.n {
	case 1:
		return frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`)
	case 2:
		return frame("response.content_part.added", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":""}`)
	}
	return frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"`+strings.Repeat("a", 32<<10)+`"`)
}

func (s *endlessStream) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

func (s *endlessStream) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// stalledClient sends one streaming request over a real connection and then
// never reads, so the server's writes block once the socket buffers fill.
func stalledClient(t *testing.T, server *httptest.Server, path string, header [2]string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(4096)
	}
	body := `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	request := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: local\r\nContent-Type: application/json\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s", path, header[0], header[1], len(body), body)
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	return conn
}

// A Codex stream to a client that stops reading used to block its handler in
// a write forever, holding the subscription's protected slot and the
// upstream. Each downstream write now runs under a fixed per-write deadline;
// on expiry the upstream is closed, capacity released, and the outcome
// recorded as downstream_stall.
func TestCodexStreamToStalledClientHitsPerWriteDeadline(t *testing.T) {
	restore := surface.SetCodexDownstreamWriteTimeoutForTest(200 * time.Millisecond)
	t.Cleanup(restore)

	t.Run("pinned route", func(t *testing.T) {
		upstream := newEndlessStream()
		h := newHarnessWith(t, testConfig(), testCatalogs(), map[credentials.Subscription]surface.StreamResponses{
			credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) { return upstream, nil },
		})
		server := httptest.NewServer(h.handler)
		t.Cleanup(server.Close)
		stalledClient(t, server, "/s/pro/anthropic/v1/messages", [2]string{"x-api-key", h.token})
		deadline := time.Now().Add(20 * time.Second)
		var status int
		var errorType string
		for h.db.QueryRow(`SELECT status,error_type FROM request_log`).Scan(&status, &errorType) != nil {
			if time.Now().After(deadline) {
				t.Fatal("handler still blocked writing to a client that stopped reading")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if status != 499 || errorType != "client_canceled" || !upstream.isClosed() {
			t.Fatalf("status=%d error_type=%q upstream closed=%v", status, errorType, upstream.isClosed())
		}
		if !h.limiter.Available(credentials.Pro, oneSlotLimits(t)).Allowed {
			t.Fatal("protected slot not released after the stall")
		}
	})

	t.Run("adapter", func(t *testing.T) {
		upstream := newEndlessStream()
		f := newAdapterFixture(t, map[credentials.Subscription]surface.StreamResponses{
			credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) { return upstream, nil },
			credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
				t.Error("stall crossed subscriptions")
				return nil, errors.New("unexpected")
			},
		})
		adapter := newTestAdapter(t, f, nil)
		observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
		selection, target := f.selection("gpt")
		outcomes := make(chan provider.Outcome, 1)
		f.mu.Lock()
		f.serve = func(w http.ResponseWriter, r *http.Request) {
			view, _ := httpserver.BodyFromContext(r.Context())
			outcomes <- adapter.Serve(r.Context(), w, r, view, target, selection, observer)
		}
		f.mu.Unlock()
		server := httptest.NewServer(f.server)
		t.Cleanup(server.Close)
		stalledClient(t, server, "/anthropic/v1/messages", [2]string{httpserver.LocalKeyHeader, f.token})
		select {
		case outcome := <-outcomes:
			want := provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostDownstreamStall}
			if outcome != want || !upstream.isClosed() {
				t.Fatalf("outcome=%+v upstream closed=%v, want %+v", outcome, upstream.isClosed(), want)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("adapter still blocked writing to a client that stopped reading")
		}
		if !f.limiter.Available(credentials.Pro, oneSlotLimits(t)).Allowed {
			t.Fatal("protected slot not released after the stall")
		}
	})
}
