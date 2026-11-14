package surface_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/surface"
)

// TestInteractiveToolAdditionReachesCodex pins F-304 end to end. The body is
// the LV probe body-B06-ta.json (the minimal reproduction of interactive
// Claude Code 2.1.318 after a mid-conversation tool change) plus one block of
// an unknown type. Before, the gateway answered a local 400 "invalid request"
// with no upstream call. Now the request is forwarded, the added tool is in
// the Codex tools list, the system text still reaches instructions, and the
// unknown block is logged only as the closed diagnostic dropped_system_block
// (its content is never logged or sent).
func TestInteractiveToolAdditionReachesCodex(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	capture := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
		mu.Lock()
		bodies = append(bodies, string(request.Body))
		mu.Unlock()
		return &sliceStream{frames: textFrames("Hi.", 7, 2)}, nil
	}
	clients := map[credentials.Subscription]surface.StreamResponses{credentials.Pro: capture, credentials.Enterprise: capture}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	body := `{"model": "gpt-claude-pro-5-6-sol-normal", "max_tokens": 64, "stream": false, "messages": [{"role": "user", "content": "Say hi in one word."}, {"role": "assistant", "content": [{"type": "text", "text": "Hi."}]}, {"role": "user", "content": "Say it again in one word."}, {"role": "system", "content": [{"type": "text", "text": "# Environment update"}, {"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {"name": "LvProbeTool", "description": "probe", "input_schema": {"type": "object", "properties": {"x": {"type": "string"}}}}}}, {"type": "future_block", "data": "UNKNOWN-BLOCK-SECRET"}]}]}`
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(body))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"text":"Hi."`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("upstream calls=%d", len(bodies))
	}
	var upstream struct {
		Instructions string `json:"instructions"`
		Tools        []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &upstream); err != nil {
		t.Fatal(err)
	}
	if upstream.Instructions != "# Environment update" || len(upstream.Tools) != 1 || upstream.Tools[0].Name != "LvProbeTool" ||
		upstream.Tools[0].Description != "probe" || string(upstream.Tools[0].Parameters) != `{"properties":{"x":{"type":"string"}},"type":"object"}` {
		t.Fatalf("upstream=%s", bodies[0])
	}
	if strings.Contains(bodies[0], "UNKNOWN-BLOCK-SECRET") {
		t.Fatalf("unknown block content forwarded: %s", bodies[0])
	}
	var diagnostics string
	if err := h.db.QueryRow(`SELECT diagnostics FROM request_log`).Scan(&diagnostics); err != nil {
		t.Fatal(err)
	}
	if diagnostics != `["dropped_system_block"]` {
		t.Fatalf("diagnostics=%s", diagnostics)
	}

	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(body))
	if count.Code != http.StatusOK {
		t.Fatalf("count status=%d body=%s", count.Code, count.Body.String())
	}
	// R2-5: the runtime completion line of both the inference and the count
	// request carries the diagnostic. It passes the httpserver allow-list, so
	// removing dropped_system_block from that list fails here (the meter row
	// above comes from a separate path and would stay green).
	events := h.logs.snapshot()
	if len(events) != 2 {
		t.Fatalf("completions=%d: %#v", len(events), events)
	}
	for index, event := range events {
		if !slices.Contains(event.Diagnostics, "dropped_system_block") {
			t.Fatalf("completion %d (inference, then count) diagnostics=%q", index, event.Diagnostics)
		}
	}
}
