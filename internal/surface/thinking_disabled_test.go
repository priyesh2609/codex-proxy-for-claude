package surface_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/surface"
)

// TestDisabledThinkingSendsTargetLowestEffortAndNoThinkingBlock pins F-102
// through the surface. sol-normal's live catalogue publishes
// ["low","medium","high","xhigh","max","ultra"] and gpt-5.5's
// ["low","medium","high","xhigh"], so `thinking:{"type":"disabled"}` sends
// `"reasoning":{"effort":"low"}` with `"include":[]` to whichever target the
// request resolves to (before: no reasoning field, so the model default
// applied, plus the summary/encrypted-content request that produced an empty
// thinking block). The reply is the text alone.
func TestDisabledThinkingSendsTargetLowestEffortAndNoThinkingBlock(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	frames := func() []codex.Frame {
		return []codex.Frame{
			{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`)},
			{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"OK"}]}}`)},
			{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":9,"output_tokens":3,"output_tokens_details":{"reasoning_tokens":1}}}}`)},
		}
	}
	capture := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
		mu.Lock()
		bodies = append(bodies, string(request.Body))
		mu.Unlock()
		return &sliceStream{frames: frames()}, nil
	}
	clients := map[credentials.Subscription]surface.StreamResponses{credentials.Pro: capture, credentials.Enterprise: capture}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	for _, model := range []string{"gpt-claude-pro-5-6-sol-normal", "gpt-claude-pro-5-5-normal"} {
		response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+model+`","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"say OK"}]}`))
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"thinking"`) || !strings.Contains(response.Body.String(), `"text":"OK"`) {
			t.Fatalf("%s status=%d body=%s", model, response.Code, response.Body.String())
		}
	}
	adaptive := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt-claude-pro-5-6-sol-normal","max_tokens":64,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"say OK"}]}`))
	if adaptive.Code != http.StatusOK {
		t.Fatalf("adaptive status=%d body=%s", adaptive.Code, adaptive.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("upstream calls=%d", len(bodies))
	}
	for _, body := range bodies[:2] {
		if !strings.Contains(body, `"reasoning":{"effort":"low"},`) || !strings.HasSuffix(body, `"include":[]}`) {
			t.Fatalf("disabled thinking upstream body=%s", body)
		}
	}
	if !strings.Contains(bodies[2], `"reasoning":{"effort":"medium","summary":"auto"}`) || !strings.HasSuffix(bodies[2], `"include":["reasoning.encrypted_content"]}`) {
		t.Fatalf("adaptive mapping changed: %s", bodies[2])
	}
}
