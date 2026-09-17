package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAPIKey    = "cdx_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	testStartupID = "0123456789abcdef0123456789abcdef"
)

func TestEnterprisePinnedSuccessPreservesBlocksAndUsesExactlyTwoPosts(t *testing.T) {
	t.Parallel()
	const (
		signature = "synthetic-thinking-signature"
		toolID    = "toolu_acceptance"
	)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		call := calls.Add(1)
		if request.Method != http.MethodPost || request.URL.Path != "/s/enterprise/anthropic/v1/messages" {
			t.Errorf("request %d = %s %s", call, request.Method, request.URL.Path)
		}
		if request.Header.Get("x-api-key") != testAPIKey {
			t.Error("request did not carry the configured key")
		}
		if request.Header.Get(claudeSessionHeader) != enterpriseSessionID {
			t.Errorf("request %d session ID = %q", call, request.Header.Get(claudeSessionHeader))
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode request %d: %v", call, err)
			return
		}
		if body["model"] != "gpt-ent" || body["stream"] != true {
			t.Errorf("request %d model/stream = %#v/%#v", call, body["model"], body["stream"])
		}
		if call == 1 {
			choice, _ := body["tool_choice"].(map[string]any)
			if choice["type"] != "auto" || choice["disable_parallel_tool_use"] != true {
				t.Errorf("first request tool choice = %#v", choice)
			}
			outputConfig, _ := body["output_config"].(map[string]any)
			if outputConfig["effort"] != "high" || body["system"] != enterpriseSystemPrompt {
				t.Errorf("first request reasoning contract = output=%#v system=%#v", outputConfig, body["system"])
			}
			writeStream(t, w, "enterprise", []string{
				messageStartFrame("gpt-ent"),
				blockStartFrame(0, map[string]any{"type": "thinking", "thinking": ""}),
				blockDeltaFrame(0, map[string]any{"type": "thinking_delta", "thinking": "considered"}),
				blockDeltaFrame(0, map[string]any{"type": "signature_delta", "signature": signature}),
				blockStopFrame(0),
				blockStartFrame(1, map[string]any{"type": "tool_use", "id": toolID, "name": enterpriseToolName, "input": map[string]any{}}),
				blockDeltaFrame(1, map[string]any{"type": "input_json_delta", "partial_json": `{"value":"` + enterpriseToolArgument + `"}`}),
				blockStopFrame(1),
				messageDeltaFrame("tool_use"),
				messageStopFrame(),
			})
			return
		}
		if call == 2 {
			assertEnterpriseContinuation(t, body, signature, toolID)
			writeStream(t, w, "enterprise", []string{
				messageStartFrame("gpt-ent"),
				blockStartFrame(0, map[string]any{"type": "text", "text": ""}),
				blockDeltaFrame(0, map[string]any{"type": "text_delta", "text": enterpriseResultMarker}),
				blockStopFrame(0),
				messageDeltaFrame("end_turn"),
				messageStopFrame(),
			})
			return
		}
		t.Errorf("unexpected third request")
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer server.Close()

	controller, err := New(Config{BaseURL: server.URL, APIKey: testAPIKey, StartupID: testStartupID, Limits: testLimits()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer controller.Close()

	result, err := controller.RunEnterprisePinned(context.Background())
	if err != nil {
		t.Fatalf("RunEnterprisePinned: %v", err)
	}
	if result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 || fmt.Sprint(result.Subscriptions) != "[enterprise enterprise]" {
		t.Fatalf("result = %#v", result)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("server calls = %d, want 2", got)
	}
}

func TestOverflowSuccessUsesBareRouteInRequiredOrderAndExactlyTwoPosts(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		call := calls.Add(1)
		if request.Method != http.MethodPost || request.URL.Path != "/anthropic/v1/messages" {
			t.Errorf("request %d = %s %s", call, request.Method, request.URL.Path)
		}
		if request.Header.Get(claudeSessionHeader) != overflowSessionID {
			t.Errorf("request %d session ID = %q", call, request.Header.Get(claudeSessionHeader))
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode request %d: %v", call, err)
			return
		}
		if body["model"] != "gpt" || body["stream"] != true {
			t.Errorf("request %d model/stream = %#v/%#v", call, body["model"], body["stream"])
		}
		subscription := "pro"
		if call == 2 {
			subscription = "enterprise"
		} else if call > 2 {
			t.Errorf("unexpected third request")
		}
		frames := textFrames("gpt", "response "+subscription)
		if call == 1 {
			frames = []string{
				messageStartFrame("gpt"),
				blockStartFrame(0, map[string]any{"type": "thinking", "thinking": ""}),
				blockDeltaFrame(0, map[string]any{"type": "thinking_delta", "thinking": "brief reasoning"}),
				blockDeltaFrame(0, map[string]any{"type": "signature_delta", "signature": "synthetic-overflow-signature"}),
				blockStopFrame(0),
				blockStartFrame(1, map[string]any{"type": "text", "text": ""}),
				blockDeltaFrame(1, map[string]any{"type": "text_delta", "text": "response " + subscription}),
				blockStopFrame(1),
				messageDeltaFrame("end_turn"),
				messageStopFrame(),
			}
		}
		writeStream(t, w, subscription, frames)
	}))
	defer server.Close()

	controller, err := New(Config{BaseURL: server.URL, APIKey: testAPIKey, StartupID: testStartupID, Limits: testLimits()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer controller.Close()
	result, err := controller.RunOverflow(context.Background())
	if err != nil {
		t.Fatalf("RunOverflow: %v", err)
	}
	if result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 || fmt.Sprint(result.Subscriptions) != "[pro enterprise]" {
		t.Fatalf("result = %#v", result)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("server calls = %d, want 2", got)
	}
}

func TestValidOverflowTextAcceptsOnlySupportedShapes(t *testing.T) {
	t.Parallel()
	validText := responseBlock{Type: "text", Text: "accepted"}
	validThinking := responseBlock{Type: "thinking", Thinking: "brief reasoning", Signature: "synthetic-signature"}
	tests := []struct {
		name     string
		response streamResponse
		want     bool
	}{
		{name: "text", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validText}}, want: true},
		{name: "signed thinking then text", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validThinking, validText}}, want: true},
		{name: "wrong model", response: streamResponse{Model: "gpt-pro", StopReason: "end_turn", Blocks: []responseBlock{validText}}},
		{name: "wrong stop reason", response: streamResponse{Model: "gpt", StopReason: "tool_use", Blocks: []responseBlock{validText}}},
		{name: "no blocks", response: streamResponse{Model: "gpt", StopReason: "end_turn"}},
		{name: "blank text", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{{Type: "text", Text: " \t"}}}},
		{name: "thinking only", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validThinking}}},
		{name: "blank thinking", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{{Type: "thinking", Thinking: " \t", Signature: "synthetic-signature"}, validText}}},
		{name: "missing signature", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{{Type: "thinking", Thinking: "reasoning"}, validText}}},
		{name: "blank signature", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{{Type: "thinking", Thinking: "reasoning", Signature: " \t"}, validText}}},
		{name: "text then thinking", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validText, validThinking}}},
		{name: "two text blocks", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validText, validText}}},
		{name: "two thinking blocks", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validThinking, validThinking}}},
		{name: "tool then text", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{{Type: "tool_use", ID: "toolu_test"}, validText}}},
		{name: "three blocks", response: streamResponse{Model: "gpt", StopReason: "end_turn", Blocks: []responseBlock{validThinking, validText, validText}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := validOverflowText(test.response); got != test.want {
				t.Fatalf("validOverflowText() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestEnterprisePinnedRetryUsesDistinctScenarioAndExactlyTwoPosts(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		call := calls.Add(1)
		if request.URL.Path != "/s/enterprise/anthropic/v1/messages" {
			t.Errorf("request %d path = %q", call, request.URL.Path)
		}
		if request.Header.Get(claudeSessionHeader) != enterpriseRetrySessionID {
			t.Errorf("request %d session ID = %q", call, request.Header.Get(claudeSessionHeader))
		}
		if call == 1 {
			writeStream(t, writer, "enterprise", enterpriseFirstFrames("retry-signature", false))
			return
		}
		writeStream(t, writer, "enterprise", textFrames("gpt-ent", enterpriseResultMarker))
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	result, err := controller.RunEnterprisePinnedRetry(context.Background())
	if err != nil {
		t.Fatalf("RunEnterprisePinnedRetry: %v", err)
	}
	if calls.Load() != 2 || result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 {
		t.Fatalf("calls/result = %d/%#v", calls.Load(), result)
	}
}

func TestPinnedScenarioCanBeProValidatedBeforeEnterpriseRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		call := calls.Add(1)
		if request.URL.Path != "/s/pro/anthropic/v1/messages" {
			t.Errorf("request %d path = %q", call, request.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["model"] != "gpt-pro" {
			t.Errorf("request %d model = %#v", call, body["model"])
		}
		if call == 1 {
			writeStream(t, writer, "pro", proDiagnosticFirstFrames("pro-signature"))
			return
		}
		writeStream(t, writer, "pro", textFrames("gpt-pro", enterpriseResultMarker))
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	result, err := controller.runPinned(context.Background(), proDiagnosticScenario, "/s/pro/anthropic/v1/messages", "pro", "gpt-pro")
	if err != nil {
		t.Fatalf("runPinned: %v", err)
	}
	if calls.Load() != 2 || fmt.Sprint(result.Subscriptions) != "[pro pro]" {
		t.Fatalf("calls/result = %d/%#v", calls.Load(), result)
	}
}

func proDiagnosticFirstFrames(signature string) []string {
	frames := enterpriseFirstFrames(signature, false)
	var start map[string]any
	if err := json.Unmarshal([]byte(frames[0]), &start); err != nil {
		panic(err)
	}
	start["message"].(map[string]any)["model"] = "gpt-pro"
	frames[0] = marshalFrame(start)
	return frames
}

func TestEnterpriseFinalThinkingAndTextAreAccepted(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			writeStream(t, writer, "enterprise", enterpriseFirstFrames("first-signature", false))
			return
		}
		writeStream(t, writer, "enterprise", []string{
			messageStartFrame("gpt-ent"),
			blockStartFrame(0, map[string]any{"type": "thinking", "thinking": ""}),
			blockDeltaFrame(0, map[string]any{"type": "thinking_delta", "thinking": "verified result"}),
			blockDeltaFrame(0, map[string]any{"type": "signature_delta", "signature": "second-signature"}),
			blockStopFrame(0),
			blockStartFrame(1, map[string]any{"type": "text", "text": ""}),
			blockDeltaFrame(1, map[string]any{"type": "text_delta", "text": enterpriseResultMarker}),
			blockStopFrame(1),
			messageDeltaFrame("end_turn"),
			messageStopFrame(),
		})
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	if _, err := controller.RunEnterprisePinned(context.Background()); err != nil {
		t.Fatalf("RunEnterprisePinned: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestEnterpriseFinalTextBeforeThinkingIsRejected(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			writeStream(t, writer, "enterprise", enterpriseFirstFrames("first-signature", false))
			return
		}
		writeStream(t, writer, "enterprise", []string{
			messageStartFrame("gpt-ent"),
			blockStartFrame(0, map[string]any{"type": "text", "text": ""}),
			blockDeltaFrame(0, map[string]any{"type": "text_delta", "text": enterpriseResultMarker}),
			blockStopFrame(0),
			blockStartFrame(1, map[string]any{"type": "thinking", "thinking": ""}),
			blockDeltaFrame(1, map[string]any{"type": "thinking_delta", "thinking": "late"}),
			blockDeltaFrame(1, map[string]any{"type": "signature_delta", "signature": "late-signature"}),
			blockStopFrame(1),
			messageDeltaFrame("end_turn"),
			messageStopFrame(),
		})
	}))
	defer server.Close()
	controller := mustController(t, server.URL, testLimits())
	defer controller.Close()
	_, err := controller.RunEnterprisePinned(context.Background())
	assertErrorCode(t, err, ErrorResponse)
}

func textFrames(model, text string) []string {
	return []string{
		messageStartFrame(model),
		blockStartFrame(0, map[string]any{"type": "text", "text": ""}),
		blockDeltaFrame(0, map[string]any{"type": "text_delta", "text": text}),
		blockStopFrame(0),
		messageDeltaFrame("end_turn"),
		messageStopFrame(),
	}
}

func testLimits() Limits {
	return Limits{
		RequestTimeout:         time.Second,
		ResponseHeaderTimeout:  time.Second,
		MaxResponseHeaderBytes: 8 << 10,
		MaxBodyBytes:           64 << 10,
		MaxSSELineBytes:        8 << 10,
		MaxSSEFrames:           64,
	}
}

func writeStream(t *testing.T, writer http.ResponseWriter, subscription string, frames []string) {
	writeStreamWithStartup(t, writer, subscription, testStartupID, frames)
}

func writeStreamWithStartup(t *testing.T, writer http.ResponseWriter, subscription, startupID string, frames []string) {
	t.Helper()
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set(subscriptionHeader, subscription)
	writer.Header().Set(upstreamAttemptsHeader, "1")
	writer.Header().Set(startupIDHeader, startupID)
	writer.WriteHeader(http.StatusOK)
	for _, frame := range frames {
		if _, err := fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", frameType(t, frame), frame); err != nil {
			return
		}
	}
}

func frameType(t *testing.T, frame string) string {
	t.Helper()
	var value struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(frame), &value); err != nil {
		t.Fatalf("invalid test frame: %v", err)
	}
	return value.Type
}

func marshalFrame(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func messageStartFrame(model string) string {
	return marshalFrame(map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_acceptance", "type": "message", "role": "assistant", "model": model, "content": []any{}}})
}

func blockStartFrame(index int, block map[string]any) string {
	return marshalFrame(map[string]any{"type": "content_block_start", "index": index, "content_block": block})
}

func blockDeltaFrame(index int, delta map[string]any) string {
	return marshalFrame(map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
}

func blockStopFrame(index int) string {
	return marshalFrame(map[string]any{"type": "content_block_stop", "index": index})
}

func messageDeltaFrame(reason string) string {
	return marshalFrame(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
}

func messageStopFrame() string { return `{"type":"message_stop"}` }

func assertEnterpriseContinuation(t *testing.T, body map[string]any, signature, toolID string) {
	t.Helper()
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 3 {
		t.Fatalf("continuation messages = %#v", body["messages"])
	}
	assistant := messages[1].(map[string]any)
	blocks := assistant["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("assistant blocks = %#v", blocks)
	}
	thinking := blocks[0].(map[string]any)
	tool := blocks[1].(map[string]any)
	if thinking["thinking"] != "considered" || thinking["signature"] != signature {
		t.Fatalf("thinking was not preserved: %#v", thinking)
	}
	if tool["id"] != toolID || tool["name"] != enterpriseToolName {
		t.Fatalf("tool use was not preserved: %#v", tool)
	}
	user := messages[2].(map[string]any)
	results := user["content"].([]any)
	result := results[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != toolID || result["content"] != enterpriseResultMarker {
		t.Fatalf("tool result = %#v", result)
	}
}
