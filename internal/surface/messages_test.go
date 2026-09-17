package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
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
			return &sliceStream{frames: textFrames("overflow", 7, 2)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	signature, ok := h.sigStore.Store("pro", []byte("pro-encrypted-content"), h.sigKey)
	if !ok {
		t.Fatal("store continuity")
	}
	body := []byte(`{"model":"gpt","stream":false,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"` + signature + `"}]},{"role":"user","content":"again"}]}`)
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(string(body)))
	request.Header.Set("x-api-key", h.token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-claude-code-session-id", "session-1")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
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
		if err := json.Unmarshal(body, &wire); err != nil || wire.PromptCacheKey != "session-1" {
			t.Fatalf("cache key=%q err=%v body=%s", wire.PromptCacheKey, err, body)
		}
	}
	if !h.breaker.IsOpen("pro:gpt-5.5") {
		t.Fatal("rate limited Pro target did not open")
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
		})
	}
}

var _ = router.FailureTransport
var _ = errors.Is
