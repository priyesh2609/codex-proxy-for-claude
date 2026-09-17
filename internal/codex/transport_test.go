package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/oauth"
)

const completedFrame = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"

func TestDefaultClientUsesExplicitBoundedStreamingTransport(t *testing.T) {
	client, err := isolatedHTTPClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	if client.Timeout != 0 {
		t.Fatalf("streaming client timeout = %s, want no whole-request deadline", client.Timeout)
	}
	isolated, ok := client.Transport.(cookieStrippingTransport)
	if !ok {
		t.Fatalf("client transport = %T", client.Transport)
	}
	transport, ok := isolated.next.(*http.Transport)
	if !ok {
		t.Fatalf("wrapped transport = %T, want *http.Transport", isolated.next)
	}
	if transport.DialContext == nil || transport.TLSHandshakeTimeout != 10*time.Second ||
		transport.ResponseHeaderTimeout != 30*time.Second || transport.ExpectContinueTimeout != time.Second ||
		transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("upstream transport bounds = TLS %s response-header %s expect %s idle %s dial-set=%t",
			transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout,
			transport.ExpectContinueTimeout, transport.IdleConnTimeout, transport.DialContext != nil)
	}
}

func TestStreamingClientResponseHeaderTimeoutIsEffective(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	client, err := isolatedHTTPClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	isolated := client.Transport.(cookieStrippingTransport)
	transport := isolated.next.(*http.Transport)
	transport.ResponseHeaderTimeout = 25 * time.Millisecond
	started := time.Now()
	response, err := client.Get(server.URL)
	if response != nil {
		_ = response.Body.Close()
	}
	if err == nil {
		t.Fatal("server without response headers did not time out")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("response-header timeout took %s", elapsed)
	}
}

func TestResponsesHeadersAreExactAndSubscriptionIsolated(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro, credentials.Enterprise)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected OAuth refresh")
	})}, "https://oauth.test/token")
	type observed struct {
		headers http.Header
		body    string
	}
	seen := make(map[credentials.Subscription]observed)
	var mu sync.Mutex
	clients := make(map[credentials.Subscription]*Client)
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		subscription := subscription
		httpClient := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			seen[subscription] = observed{headers: request.Header.Clone(), body: string(body)}
			mu.Unlock()
			return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(completedFrame))), nil
		})}
		client, err := NewClient(subscription, refresher, ClientOptions{HTTPClient: httpClient})
		if err != nil {
			t.Fatal(err)
		}
		clients[subscription] = client
	}
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		stream, err := clients[subscription].StreamResponses(context.Background(), ResponsesRequest{
			SessionID: "session-" + string(subscription),
			Body:      []byte(`{"model":"gpt-5.5"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Next(); err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
	}
	wantNames := []string{"Accept", "Accept-Encoding", "Authorization", "Chatgpt-Account-Id", "Content-Type", "Originator", "Session-Id", "Thread-Id", "User-Agent", "Version"}
	sort.Strings(wantNames)
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		got := seen[subscription]
		names := make([]string, 0, len(got.headers))
		for name := range got.headers {
			names = append(names, name)
		}
		sort.Strings(names)
		if strings.Join(names, ",") != strings.Join(wantNames, ",") {
			t.Fatalf("%s header names = %v, want %v", subscription, names, wantNames)
		}
		secret := secrets[subscription]
		if got.headers.Get("Authorization") != "Bearer "+secret.access || got.headers.Get("chatgpt-account-id") != secret.account {
			t.Fatalf("%s request did not use its credential snapshot", subscription)
		}
		if got.headers.Get("session-id") != "session-"+string(subscription) || got.headers.Get("thread-id") != got.headers.Get("session-id") {
			t.Fatalf("%s session identity was changed", subscription)
		}
		if got.headers.Get("originator") != Originator || got.headers.Get("User-Agent") != UserAgent || got.headers.Get("version") != Version {
			t.Fatalf("%s frozen client identity is incorrect", subscription)
		}
		if got.body != `{"model":"gpt-5.5"}` {
			t.Fatalf("%s request body was not replayable verbatim", subscription)
		}
		fixturePath := filepath.Join("..", "..", "fixtures", "codex", string(subscription), "responses-turn1.http.json")
		fixtureBytes, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Fatal(err)
		}
		var fixture struct {
			Request struct {
				Headers map[string]string `json:"headers"`
			} `json:"request"`
		}
		if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
			t.Fatal(err)
		}
		fixtureNames := make([]string, 0, len(fixture.Request.Headers))
		for name := range fixture.Request.Headers {
			fixtureNames = append(fixtureNames, http.CanonicalHeaderKey(name))
		}
		sort.Strings(fixtureNames)
		if strings.Join(names, ",") != strings.Join(fixtureNames, ",") {
			t.Fatalf("%s runtime headers %v differ from captured headers %v", subscription, names, fixtureNames)
		}
	}
	pro := seen[credentials.Pro]
	enterprise := seen[credentials.Enterprise]
	for _, forbidden := range []string{secrets[credentials.Enterprise].access, secrets[credentials.Enterprise].account} {
		if strings.Contains(headerText(pro.headers), forbidden) {
			t.Fatal("Enterprise identity appeared on Pro request")
		}
	}
	for _, forbidden := range []string{secrets[credentials.Pro].access, secrets[credentials.Pro].account} {
		if strings.Contains(headerText(enterprise.headers), forbidden) {
			t.Fatal("Pro identity appeared on Enterprise request")
		}
	}
}

func TestClientNeverSendsCookiesEvenWhenInjectedClientHasCookieState(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := url.Parse(ResponsesURL)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(endpoint, []*http.Cookie{{Name: "private", Value: "must-not-send"}})
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: &http.Client{
		Jar: jar,
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Header.Get("Cookie") != "" {
				t.Fatalf("upstream request sent cookies: %q", request.Header.Get("Cookie"))
			}
			return response(http.StatusOK, http.Header{"Set-Cookie": []string{"other=also-private"}}, io.NopCloser(strings.NewReader(completedFrame))), nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "session", Body: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Next(); err != nil {
		t.Fatal(err)
	}
}

func TestClientClonesInjectedStandardTransportState(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	sourceTransport := &http.Transport{MaxIdleConnsPerHost: 7}
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: &http.Client{Transport: sourceTransport}})
	if err != nil {
		t.Fatal(err)
	}
	sourceTransport.MaxIdleConnsPerHost = 19
	isolated, ok := client.httpClient.Transport.(cookieStrippingTransport)
	if !ok {
		t.Fatalf("client transport = %T", client.httpClient.Transport)
	}
	standard, ok := isolated.next.(*http.Transport)
	if !ok || standard.MaxIdleConnsPerHost != 7 {
		t.Fatalf("isolated transport = %#v, want independent MaxIdleConnsPerHost=7", isolated.next)
	}
}

func TestClientNeverFollowsResponsesOrCatalogRedirects(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	tests := []struct {
		name   string
		status int
		invoke func(*Client) error
	}{
		{
			name:   "responses 307",
			status: http.StatusTemporaryRedirect,
			invoke: func(client *Client) error {
				_, err := client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "private-session", Body: []byte(`{"private":"request-body"}`)})
				return err
			},
		},
		{
			name:   "catalog 308",
			status: http.StatusPermanentRedirect,
			invoke: func(client *Client) error {
				_, err := client.RefreshCatalog(context.Background())
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests int
			var reachedRedirect bool
			var redirectedIdentity, redirectedBody bool
			injected := &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
				Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					requests++
					if request.URL.Host == "redirect.invalid" {
						reachedRedirect = true
						if request.Header.Get("Authorization") != "" || request.Header.Get("chatgpt-account-id") != "" {
							redirectedIdentity = true
						}
						if request.Body != nil {
							body, _ := io.ReadAll(request.Body)
							if len(body) != 0 {
								redirectedBody = true
							}
						}
						return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(completedFrame))), nil
					}
					if request.Header.Get("Authorization") != "Bearer "+secrets[credentials.Pro].access {
						t.Fatal("initial frozen endpoint request lacked Pro identity")
					}
					return response(tt.status, http.Header{"Location": []string{"https://redirect.invalid/capture"}}, io.NopCloser(strings.NewReader("redirect"))), nil
				}),
			}
			client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: injected})
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.invoke(client); err == nil {
				t.Fatal("redirect response was accepted")
			}
			if requests != 1 || reachedRedirect {
				t.Fatalf("redirect requests=%d reached_destination=%t, want one frozen-endpoint request", requests, reachedRedirect)
			}
			if redirectedIdentity || redirectedBody {
				t.Fatalf("redirect received identity=%t body=%t", redirectedIdentity, redirectedBody)
			}
		})
	}
}

func TestResponses401RetryRebuildsHeadersAndBodyFromRefreshedSnapshot(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro)
	newAccess, newRefresh, newID := "rotated-access", "rotated-refresh", "x.e30.rotated"
	oauthClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := `{"access_token":"` + newAccess + `","refresh_token":"` + newRefresh + `","id_token":"` + newID + `"}`
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(body))), nil
	})}
	refresher := oauth.New(manager, oauthClient, "https://oauth.test/token")
	var authorizations, bodies []string
	upstream := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		authorizations = append(authorizations, request.Header.Get("Authorization"))
		bodies = append(bodies, string(body))
		if len(authorizations) == 1 {
			return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("never disclose this body"))), nil
		}
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(completedFrame))), nil
	})}
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: upstream})
	if err != nil {
		t.Fatal(err)
	}
	var reportedAttempts atomic.Int64
	stream, err := client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "session", Body: []byte(`{"input":["same"]}`), OnAttempt: func() { reportedAttempts.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Next(); err != nil {
		t.Fatal(err)
	}
	if len(authorizations) != 2 || authorizations[0] != "Bearer "+secrets[credentials.Pro].access || authorizations[1] != "Bearer "+newAccess {
		t.Fatalf("authorization attempts = %v", authorizations)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("retry did not replay body: %q", bodies)
	}
	if got := reportedAttempts.Load(); got != 2 {
		t.Fatalf("reported Responses POST attempts = %d, want 2", got)
	}
}

func TestProviderErrorDetailsAllowOnlyBoundedRecognizedMessages(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		want      string
		wantType  string
		wantCode  string
		wantParam string
		wantUsage bool
		wantInput int64
	}{
		{"context", `{"error":{"message":"request exceeds the context window"}}`, "request exceeds the context window", "", "", "", false, 0},
		{"image", `{"error":{"message":"image input is not supported"}}`, "image input is not supported", "", "", "", false, 0},
		{"sanitized type code", `{"error":{"type":"invalid_request_error","code":"unsupported_value","message":"internal details should stay private"}}`, "", "invalid_request_error", "unsupported_value", "", false, 0},
		{"top level type code", `{"type":"invalid_request_error","code":"bad.model"}`, "", "invalid_request_error", "bad.model", "", false, 0},
		{name: "missing parameter", body: `{"error":{"type":"invalid_request_error","code":"missing_required_parameter","param":"input[2].output","message":"Missing required parameter: 'input[2].output'."}}`, want: "Missing required parameter: 'input[2].output'.", wantType: "invalid_request_error", wantCode: "missing_required_parameter", wantParam: "input[2].output"},
		{name: "missing parameter message is reconstructed", body: `{"error":{"type":"invalid_request_error","code":"missing_required_parameter","param":"input[2].output","message":"Missing required parameter: prompt contents follow"}}`, want: "Missing required parameter: 'input[2].output'.", wantType: "invalid_request_error", wantCode: "missing_required_parameter", wantParam: "input[2].output"},
		{name: "unsafe parameter", body: `{"error":{"type":"invalid_request_error","code":"missing_required_parameter","param":"authorization Bearer cdx_secret","message":"Bearer cdx_secret"}}`, wantType: "invalid_request_error", wantCode: "missing_required_parameter"},
		{"arbitrary", `{"error":{"message":"internal details should stay private"}}`, "", "", "", "", false, 0},
		{"token-like", `{"error":{"type":"Bearer_secret","code":"cdx_secret","message":"image input is not supported Bearer secret"}}`, "", "", "", "", false, 0},
		{"oversized", `{"error":{"type":"` + strings.Repeat("x", 80) + `","message":"image input is not supported ` + strings.Repeat("x", 1024) + `"}}`, "", "", "", "", false, 0},
		{name: "top-level usage", body: `{"error":{"code":"unsupported_value"},"usage":{"input_tokens":8,"output_tokens":1}}`, wantCode: "unsupported_value", wantUsage: true, wantInput: 8},
		{name: "nested usage", body: `{"error":{"code":"unsupported_value","usage":{"input_tokens":6,"output_tokens":1}}}`, wantCode: "unsupported_value", wantUsage: true, wantInput: 6},
		{name: "invalid partial usage", body: `{"error":{"code":"unsupported_value"},"usage":{"input_tokens":8}}`, wantCode: "unsupported_value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, manager, _ := testManager(t, credentials.Pro)
			refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("refresh not expected")
			})}, "https://oauth.test/token")
			client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(http.StatusBadRequest, nil, io.NopCloser(strings.NewReader(test.body))), nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.StreamResponses(context.Background(), ResponsesRequest{Body: []byte(`{}`)})
			var provider *ProviderError
			if !errors.As(err, &provider) || provider.Message != test.want || provider.Type != test.wantType || provider.Code != test.wantCode || provider.Param != test.wantParam {
				t.Fatalf("provider error=%#v, want message/type/code/param %q/%q/%q/%q", provider, test.want, test.wantType, test.wantCode, test.wantParam)
			}
			if provider.UsagePresent != test.wantUsage || provider.Usage.InputTokens != test.wantInput {
				t.Fatalf("provider usage=%#v present=%t, want input/present %d/%t", provider.Usage, provider.UsagePresent, test.wantInput, test.wantUsage)
			}
			if strings.Contains(provider.Error(), test.want) && test.want != "" {
				t.Fatalf("safe detail leaked through generic Error(): %q", provider.Error())
			}
		})
	}
}

func TestSecond401MarksOnlyThatSubscriptionNeedsReauth(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro, credentials.Enterprise)
	newAccess := "rotated-pro-access"
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := `{"access_token":"` + newAccess + `","refresh_token":"rotated-refresh","id_token":"x.e30.rotated"}`
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(body))), nil
	})}, "https://oauth.test/token")
	var attempts int
	registry := health.NewRegistry()
	if err := registry.Set(string(credentials.Pro), credentials.StatusOK, "pro"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Set(string(credentials.Enterprise), credentials.StatusOK, "business"); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{Health: registry, HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("private body "+secrets[credentials.Enterprise].account))), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "pro-session", Body: []byte(`{"input":[]}`)})
	var provider *ProviderError
	if !errors.As(err, &provider) || provider.Kind != ErrorAuth || attempts != 2 {
		t.Fatalf("second 401 error=%#v attempts=%d", err, attempts)
	}
	if strings.Contains(err.Error(), secrets[credentials.Enterprise].account) || strings.Contains(err.Error(), secrets[credentials.Pro].access) {
		t.Fatal("auth error disclosed subscription identity")
	}
	statuses, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Status != credentials.StatusNeedsReauth || statuses[1].Status != credentials.StatusOK {
		t.Fatalf("statuses after second Pro 401 = %#v", statuses)
	}
	assertRegistryAuthState(t, registry, credentials.StatusNeedsReauth, credentials.StatusOK)
}

func TestSecond401UpdatesHealthBeforeResponseDrain(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","id_token":"x.e30.rotated"}`))), nil
	})}, "https://oauth.test/token")
	registry := health.NewRegistry()
	if err := registry.Set(string(credentials.Pro), credentials.StatusOK, "pro"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Set(string(credentials.Enterprise), credentials.StatusOK, "business"); err != nil {
		t.Fatal(err)
	}
	blocked := &gateReadCloser{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-blocked.release:
		default:
			close(blocked.release)
		}
	})
	var attempts int
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{Health: registry, HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("first rejection"))), nil
		}
		return response(http.StatusUnauthorized, nil, blocked), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "session", Body: []byte(`{}`)})
		done <- err
	}()
	select {
	case <-blocked.started:
	case <-time.After(time.Second):
		t.Fatal("second 401 body drain did not start")
	}
	assertRegistryAuthState(t, registry, credentials.StatusNeedsReauth, credentials.StatusOK)
	close(blocked.release)
	select {
	case err := <-done:
		var provider *ProviderError
		if !errors.As(err, &provider) || provider.Kind != ErrorAuth {
			t.Fatalf("second 401 error = %#v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second 401 did not return after body drain release")
	}
}

func TestStreamAcceptsMissingMediaTypeCRLFAndMultipleDataLines(t *testing.T) {
	stream := testStream(t, ": heartbeat\r\nevent: response.created\r\ndata: {\"type\":\r\ndata: \"response.created\"}\r\n\r\nevent: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\r\n\r\n", nil)
	first, err := stream.Next()
	if err != nil {
		t.Fatal(err)
	}
	if first.Event != "response.created" || string(first.Data) != "{\"type\":\n\"response.created\"}" {
		t.Fatalf("first frame = %#v", first)
	}
	terminal, err := stream.Next()
	if err != nil {
		t.Fatal(err)
	}
	if terminal.Event != "response.completed" {
		t.Fatalf("terminal event = %q", terminal.Event)
	}
	if _, err := stream.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("post-terminal Next error = %v, want EOF", err)
	}
}

func TestStreamReturnsOnTerminalWithoutWaitingForTransportEOF(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	stream := testStreamReader(t, reader, nil)
	done := make(chan error, 1)
	go func() {
		_, err := stream.Next()
		done <- err
	}()
	if _, err := io.WriteString(writer, completedFrame); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("terminal frame waited for transport EOF")
	}
}

func TestStreamAcceptsLargeTerminalFrameThatEchoesToolSchemas(t *testing.T) {
	// Responses terminal events can repeat the request's tool definitions. A
	// compaction request with hundreds of tools can therefore produce a single
	// valid SSE data line larger than 2 MiB even when the generated text is
	// small.
	const echoedSchemaBytes = 3 << 20
	payload := `{"type":"response.completed","response":{"output":[],"tools":[{"type":"function","description":"` +
		strings.Repeat("x", echoedSchemaBytes) + `"}]}}`
	stream := testStream(t, "event: response.completed\ndata: "+payload+"\n\n", nil)
	frame, err := stream.Next()
	if err != nil {
		t.Fatalf("large valid terminal frame was rejected: %v", err)
	}
	if frame.Event != "response.completed" {
		t.Fatalf("terminal event = %q", frame.Event)
	}
}

func TestStreamClosesBodyOnTerminalAndMalformedFrame(t *testing.T) {
	terminalBody := &trackingReadCloser{Reader: strings.NewReader(completedFrame)}
	terminalStream := testStreamReader(t, terminalBody, nil)
	if _, err := terminalStream.Next(); err != nil {
		t.Fatal(err)
	}
	if !terminalBody.closed.Load() {
		t.Fatal("terminal event did not close response body")
	}

	malformedBody := &trackingReadCloser{Reader: strings.NewReader("data: not-json\n\n")}
	malformedStream := testStreamReader(t, malformedBody, nil)
	if _, err := malformedStream.Next(); err == nil {
		t.Fatal("malformed frame was accepted")
	}
	if !malformedBody.closed.Load() {
		t.Fatal("malformed frame did not close response body")
	}
}

func TestStreamAcceptsTerminalFrameWithoutTrailingBlankLineAndPassesUnknownEvents(t *testing.T) {
	stream := testStream(t, "event: future.event\ndata: {\"type\":\"future.event\",\"value\":1}\n\n"+
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}", nil)
	unknown, err := stream.Next()
	if err != nil || unknown.Event != "future.event" {
		t.Fatalf("unknown event = %#v err=%v", unknown, err)
	}
	terminal, err := stream.Next()
	if err != nil || terminal.Event != "response.completed" {
		t.Fatalf("terminal event = %#v err=%v", terminal, err)
	}
}

func TestStreamRejectsMalformedAndOversizedInput(t *testing.T) {
	tests := map[string]struct {
		input string
		code  string
	}{
		"corrupt JSON":   {input: "data: not-json\n\n", code: "sse_invalid_json"},
		"field":          {input: "data broken\n\n", code: "sse_invalid_field"},
		"event mismatch": {input: "event: response.created\ndata: {\"type\":\"response.completed\"}\n\n", code: "sse_event_mismatch"},
		"duplicate item": {input: "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"same\"}}\n\n" +
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"same\"}}\n\n", code: "sse_duplicate_item"},
		"duplicate terminal output": {input: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"id\":\"same\"},{\"id\":\"same\"}]}}\n\n", code: "sse_duplicate_terminal_item"},
		"overlong line":             {input: "data: " + strings.Repeat("x", MaxLineBytes+1) + "\n\n", code: "sse_line_too_large"},
		"overlong frame":            {input: strings.Repeat("data: x\n", MaxFrameBytes/8+2) + "\n", code: "sse_frame_too_large"},
		"overlong total":            {input: strings.Repeat(": x\n\n", MaxBodyBytes/5+2), code: "sse_body_too_large"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			stream := testStream(t, test.input, nil)
			for {
				_, err := stream.Next()
				if err != nil {
					var provider *ProviderError
					if !errors.As(err, &provider) || provider.Kind != ErrorMalformedStream {
						t.Fatalf("error = %v, want malformed stream", err)
					}
					if provider.Code != test.code {
						t.Fatalf("code = %q, want %q", provider.Code, test.code)
					}
					return
				}
			}
		})
	}
}

func TestStreamRejectsInvalidCompletionShapesImmediately(t *testing.T) {
	tests := map[string]struct {
		input string
		code  string
	}{
		"done missing item id":        {input: "data: {\"type\":\"response.output_item.done\",\"item\":{}}\n\n", code: "sse_output_item_invalid"},
		"done blank item id":          {input: "data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"  \"}}\n\n", code: "sse_output_item_invalid"},
		"completed missing response":  {input: "data: {\"type\":\"response.completed\"}\n\n", code: "sse_terminal_shape_invalid"},
		"completed null response":     {input: "data: {\"type\":\"response.completed\",\"response\":null}\n\n", code: "sse_terminal_shape_invalid"},
		"completed missing output":    {input: "data: {\"type\":\"response.completed\",\"response\":{}}\n\n", code: "sse_terminal_shape_invalid"},
		"completed null output":       {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":null}}\n\n", code: "sse_terminal_shape_invalid"},
		"completed wrong output":      {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":{}}}\n\n", code: "sse_terminal_shape_invalid"},
		"completed object without id": {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{}]}}\n\n", code: "sse_terminal_shape_invalid"},
		"completed null item":         {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":[null]}}\n\n", code: "sse_terminal_shape_invalid"},
		"completed blank item id":     {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"id\":\"  \"}]}}\n\n", code: "sse_terminal_shape_invalid"},
		"failed missing response":     {input: "data: {\"type\":\"response.failed\"}\n\n", code: "sse_terminal_shape_invalid"},
		"failed null response":        {input: "data: {\"type\":\"response.failed\",\"response\":null}\n\n", code: "sse_terminal_shape_invalid"},
		"incomplete wrong response":   {input: "data: {\"type\":\"response.incomplete\",\"response\":[]}\n\n", code: "sse_terminal_shape_invalid"},
		"truncated terminal":          {input: "data: {\"type\":\"response.completed\",\"response\":{\"output\":[]", code: "sse_invalid_json"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			stream := testStream(t, test.input, nil)
			_, err := stream.Next()
			var provider *ProviderError
			if !errors.As(err, &provider) || provider.Kind != ErrorMalformedStream {
				t.Fatalf("first frame error = %v, want malformed stream", err)
			}
			if provider.Code != test.code {
				t.Fatalf("code = %q, want %q", provider.Code, test.code)
			}
		})
	}
}

func TestStreamAcceptsDistinctTerminalSchemas(t *testing.T) {
	tests := map[string]string{
		"completed empty output": "data: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n",
		"failed error object":    "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"upstream_error\"}}}\n\n",
		"incomplete details":     "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			stream := testStream(t, input, nil)
			frame, err := stream.Next()
			if name == "failed error object" {
				var provider *ProviderError
				if !errors.As(err, &provider) || provider.Kind != ErrorUpstream5xx {
					t.Fatalf("error = %#v, want server ProviderError", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !terminalEvent(frame.Event) {
				t.Fatalf("event = %q, want terminal", frame.Event)
			}
		})
	}
}

func TestStreamReadErrorAndCancellationCloseBody(t *testing.T) {
	stream := testStreamReader(t, &errorReadCloser{}, nil)
	if _, err := stream.Next(); err == nil {
		t.Fatal("body read error was accepted")
	} else {
		var provider *ProviderError
		if !errors.As(err, &provider) || provider.Kind != ErrorTransport || provider.Code != "sse_read_error" {
			t.Fatalf("read error = %#v, want classified transport error", err)
		}
	}

	for range 50 {
		ctx, cancel := context.WithCancel(context.Background())
		reader, writer := io.Pipe()
		stream := testStreamReader(t, reader, ctx)
		done := make(chan error, 1)
		go func() {
			_, err := stream.Next()
			done <- err
		}()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("cancellation did not unblock frame iteration")
		}
		_ = writer.Close()
		_ = stream.Close()
	}
}

func TestProviderErrorClassificationAndRetryTiming(t *testing.T) {
	now := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		status    int
		headers   http.Header
		wantKind  string
		wantRetry time.Duration
	}{
		{"auth", 401, nil, ErrorAuth, 0},
		{"429 seconds", 429, http.Header{"Retry-After": []string{"7"}}, ErrorRateLimit, 7 * time.Second},
		{"429 date", 429, http.Header{"Retry-After": []string{now.Add(9 * time.Second).Format(http.TimeFormat)}}, ErrorRateLimit, 9 * time.Second},
		{"429 reset", 429, http.Header{"X-Codex-Primary-Reset-At": []string{"1789639211"}}, ErrorRateLimit, 11 * time.Second},
		{"429 largest duration seconds", 429, http.Header{"Retry-After": []string{"9223372036"}}, ErrorRateLimit, time.Duration(9223372036) * time.Second},
		{"429 duration overflow uses reset", 429, http.Header{"Retry-After": []string{"9223372037"}, "X-Codex-Primary-Reset-At": []string{"1789639213"}}, ErrorRateLimit, 13 * time.Second},
		{"429 max int duration overflow defaults", 429, http.Header{"Retry-After": []string{"9223372036854775807"}}, ErrorRateLimit, 5 * time.Second},
		{"429 default", 429, nil, ErrorRateLimit, 5 * time.Second},
		{"other 4xx", 400, nil, ErrorUpstream4xx, 0},
		{"5xx", 503, nil, ErrorUpstream5xx, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := classifyResponseError(tt.status, tt.headers, now)
			var provider *ProviderError
			if !errors.As(err, &provider) || provider.Kind != tt.wantKind || provider.StatusCode != tt.status || provider.RetryAfter != tt.wantRetry {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestSupersededCredentialIsNotClassifiedAsTransportFailure(t *testing.T) {
	err := classifyOperationError(oauth.ErrCredentialSuperseded)
	var provider *ProviderError
	if !errors.As(err, &provider) || provider.Kind != ErrorCredentialChanged || provider.StatusCode != 0 {
		t.Fatalf("superseded credential classification = %#v", err)
	}
}

func TestProviderErrorsNeverIncludeBodyOrEitherIdentity(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro, credentials.Enterprise)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	secretBody := secrets[credentials.Pro].access + " " + secrets[credentials.Enterprise].account
	providerBody := &trackingReadCloser{Reader: strings.NewReader(secretBody)}
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusBadGateway, nil, providerBody), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.StreamResponses(context.Background(), ResponsesRequest{SessionID: "safe", Body: []byte(`{}`)})
	if err == nil {
		t.Fatal("non-2xx response was accepted")
	}
	if !providerBody.closed.Load() {
		t.Fatal("non-2xx response body was not closed")
	}
	for _, forbidden := range []string{secretBody, secrets[credentials.Pro].access, secrets[credentials.Enterprise].account} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatal("provider error disclosed sensitive value")
		}
	}
}

func TestPermanentRefreshFailureIsAuthAndChangesOnlyItsSubscription(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("private OAuth body"))), nil
	})}, "https://oauth.test/token")
	registry := health.NewRegistry()
	if err := registry.Set(string(credentials.Pro), credentials.StatusOK, "pro"); err != nil {
		t.Fatal(err)
	}
	if err := registry.Set(string(credentials.Enterprise), credentials.StatusOK, "business"); err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(credentials.Pro, refresher, ClientOptions{Health: registry, HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("private upstream body"))), nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.RefreshCatalog(context.Background())
	var provider *ProviderError
	if !errors.As(err, &provider) || provider.Kind != ErrorAuth {
		t.Fatalf("permanent refresh error = %#v, want auth", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Fatal("permanent refresh error disclosed upstream contents")
	}
	statuses, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Status != credentials.StatusNeedsReauth || statuses[1].Status != credentials.StatusOK {
		t.Fatalf("statuses after Pro auth failure = %#v", statuses)
	}
	assertRegistryAuthState(t, registry, credentials.StatusNeedsReauth, credentials.StatusOK)
}

func TestUsageLimitSSEIsRateLimited(t *testing.T) {
	input := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\",\"message\":\"private quota details\"},\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n"
	stream := testStream(t, input, nil)
	_, err := stream.Next()
	var provider *ProviderError
	if !errors.As(err, &provider) || provider.Kind != ErrorRateLimit || provider.RetryAfter != 5*time.Second || !provider.UsagePresent || provider.Usage.InputTokens != 3 {
		t.Fatalf("usage-limit error = %#v", err)
	}
	if strings.Contains(err.Error(), "private quota details") {
		t.Fatal("usage-limit error disclosed upstream data")
	}
}

func TestUsageLimitSSEMessageVariantsAreRateLimited(t *testing.T) {
	for _, message := range []string{
		"You have reached your usage limit",
		"Usage quota exceeded for this plan",
		"Your weekly limit has been reached",
		"Plan limit reached",
	} {
		t.Run(message, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"type":     "response.failed",
				"response": map[string]any{"error": map[string]string{"message": message}},
			})
			if err != nil {
				t.Fatal(err)
			}
			stream := testStream(t, "event: response.failed\ndata: "+string(payload)+"\n\n", nil)
			_, streamErr := stream.Next()
			var provider *ProviderError
			if !errors.As(streamErr, &provider) || provider.Kind != ErrorRateLimit {
				t.Fatalf("message %q error = %#v", message, streamErr)
			}
		})
	}
}

func TestFailedSSEClassifiesRequestAndServerErrorsWithoutLeakingDetails(t *testing.T) {
	tests := []struct {
		name        string
		event       string
		errorBody   string
		wantKind    string
		wantStatus  int
		wantMessage string
		wantType    string
		wantCode    string
	}{
		{
			name: "context request rejection", event: "response.failed",
			errorBody: `{"message":"request exceeds the context window"}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest, wantMessage: "request exceeds the context window",
		},
		{
			name: "image request rejection", event: "response.failed",
			errorBody: `{"message":"image input is not supported"}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest, wantMessage: "image input is not supported",
		},
		{
			name: "generic request rejection", event: "response.failed",
			errorBody: `{"type":"invalid_request_error","code":"unsupported_value","message":"private provider detail"}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantCode: "unsupported_value",
		},
		{
			name: "unknown failure fails closed", event: "response.failed",
			errorBody: `{"message":"private unknown failure"}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest,
		},
		{
			name: "explicit upstream server failure", event: "response.failed",
			errorBody: `{"code":"upstream_error","message":"private provider detail"}`,
			wantKind:  ErrorUpstream5xx, wantStatus: http.StatusBadGateway, wantCode: "upstream_error",
		},
		{
			name: "unfrozen upstream type fails closed", event: "response.failed",
			errorBody: `{"type":"upstream_error","message":"private provider detail"}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest, wantType: "upstream_error",
		},
		{
			name: "unfrozen server identifier fails closed", event: "error",
			errorBody: `{"type":"error","error":{"type":"server_error","code":"server_error","message":"private provider detail"}}`,
			wantKind:  ErrorUpstream4xx, wantStatus: http.StatusBadRequest, wantType: "server_error", wantCode: "server_error",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var payload string
			if test.event == "response.failed" {
				payload = `{"type":"response.failed","response":{"status":"failed","error":` + test.errorBody + `}}`
			} else {
				payload = test.errorBody
			}
			stream := testStream(t, "event: "+test.event+"\ndata: "+payload+"\n\n", nil)
			_, err := stream.Next()
			var provider *ProviderError
			if !errors.As(err, &provider) {
				t.Fatalf("stream error = %#v, want ProviderError", err)
			}
			if provider.Kind != test.wantKind || provider.StatusCode != test.wantStatus || provider.Message != test.wantMessage || provider.Type != test.wantType || provider.Code != test.wantCode {
				t.Fatalf("provider error = %#v, want kind/status/message/type/code %q/%d/%q/%q/%q", provider, test.wantKind, test.wantStatus, test.wantMessage, test.wantType, test.wantCode)
			}
			if strings.Contains(provider.Error(), "private") || strings.Contains(provider.Message, "private") {
				t.Fatalf("provider error disclosed private detail: %#v", provider)
			}
		})
	}
}

func TestFailedSSEPreservesOnlyValidatedProviderUsage(t *testing.T) {
	for _, test := range []struct {
		name        string
		usage       string
		wantPresent bool
		wantInput   int64
	}{
		{name: "omitted", usage: "", wantPresent: false},
		{name: "null", usage: `,"usage":null`, wantPresent: false},
		{name: "explicit zero", usage: `,"usage":{"input_tokens":0,"output_tokens":0}`, wantPresent: true},
		{name: "nonzero", usage: `,"usage":{"input_tokens":9,"output_tokens":2}`, wantPresent: true, wantInput: 9},
		{name: "partial rejected", usage: `,"usage":{"input_tokens":9}`, wantPresent: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := `{"type":"response.failed","response":{"status":"failed","error":{"code":"unsupported_value"}` + test.usage + `}}`
			stream := testStream(t, "event: response.failed\ndata: "+payload+"\n\n", nil)
			_, err := stream.Next()
			var provider *ProviderError
			if !errors.As(err, &provider) || provider.Kind != ErrorUpstream4xx {
				t.Fatalf("stream error=%#v", err)
			}
			if provider.UsagePresent != test.wantPresent || provider.Usage.InputTokens != test.wantInput {
				t.Fatalf("usage=%#v present=%t want input/present=%d/%t", provider.Usage, provider.UsagePresent, test.wantInput, test.wantPresent)
			}
		})
	}
}

func testStream(t *testing.T, body string, ctx context.Context) *Stream {
	t.Helper()
	return testStreamReader(t, io.NopCloser(strings.NewReader(body)), ctx)
}

func testStreamReader(t *testing.T, body io.ReadCloser, ctx context.Context) *Stream {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	stream, err := newStream(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

type errorReadCloser struct{}

func (*errorReadCloser) Read([]byte) (int, error) { return 0, errors.New("secret body read failure") }
func (*errorReadCloser) Close() error             { return nil }

type trackingReadCloser struct {
	io.Reader
	closed atomic.Bool
}

type gateReadCloser struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *gateReadCloser) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	return 0, io.EOF
}

func (*gateReadCloser) Close() error { return nil }

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestProviderErrorTypeIsValueSafe(t *testing.T) {
	err := &ProviderError{StatusCode: 500, Kind: ErrorTransport}
	if strings.Contains(err.Error(), "secret") || bytes.Contains([]byte(err.Error()), []byte("body")) {
		t.Fatal("provider error should contain classification only")
	}
}

func headerText(headers http.Header) string {
	var values []string
	for name, items := range headers {
		values = append(values, name, strings.Join(items, ","))
	}
	sort.Strings(values)
	return strings.Join(values, "\n")
}

func assertRegistryAuthState(t *testing.T, registry *health.Registry, wantPro, wantEnterprise string) {
	t.Helper()
	statuses := registry.All()
	if statuses[0].Status != wantPro || statuses[0].Plan != "pro" || statuses[1].Status != wantEnterprise || statuses[1].Plan != "business" {
		t.Fatalf("runtime auth statuses = %#v", statuses)
	}
}
