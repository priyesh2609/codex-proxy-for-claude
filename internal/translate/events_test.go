package translate_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/translate"
)

func frame(eventType, fields string) codex.Frame {
	if fields != "" {
		fields = "," + fields
	}
	return codex.Frame{Event: eventType, Data: []byte(`{"type":"` + eventType + `"` + fields + `}`)}
}

func eventKinds(events []canonical.Event) []canonical.EventKind {
	kinds := make([]canonical.EventKind, len(events))
	for index := range events {
		kinds[index] = events[index].Kind
	}
	return kinds
}

func TestEventTranslatorReasoningToolAndUsage(t *testing.T) {
	store, key := newContinuity(t)
	unknown := map[string]int{}
	translator := translate.NewEventTranslator(
		canonical.PipelineContext{Subscription: "pro", Model: canonical.ModelMetadata{MaxInputTokens: 272000}},
		"gpt", translate.NewToolNameMap(map[string]string{"tool_one": "tool.one"}), store, key,
		translate.EventOptions{ID: func() string { return "msg_local" }, UnknownEvent: func(value string) { unknown[value]++ }},
	)
	frames := []codex.Frame{
		frame("response.created", `"response":{"id":"provider-id"}`),
		frame("response.output_item.added", `"output_index":0,"item":{"id":"provider-reasoning","type":"reasoning","summary":[]}`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":0,"item_id":"provider-reasoning","delta":"think"`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"provider-reasoning","type":"reasoning","encrypted_content":"ciphertext","summary":[{"type":"summary_text","text":"think"}]}`),
		frame("response.output_item.added", `"output_index":1,"item":{"id":"provider-tool","type":"function_call","call_id":"call_1","name":"tool_one","arguments":""}`),
		frame("response.function_call_arguments.delta", `"output_index":1,"item_id":"provider-tool","delta":"{\"x\":"`),
		frame("response.function_call_arguments.delta", `"output_index":1,"item_id":"provider-tool","delta":"1}"`),
		frame("response.output_item.done", `"output_index":1,"item":{"id":"provider-tool","type":"function_call","call_id":"call_1","name":"tool_one","arguments":"{\"x\":1}"}`),
		frame("response.future", `"secret":"not reported"`),
		frame("response.future", `"secret":"not reported twice"`),
		frame("response.completed", `"response":{"status":"completed","output":[],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40,"cache_write_tokens":15},"output_tokens":10,"output_tokens_details":{"reasoning_tokens":4}}}`),
	}
	var events []canonical.Event
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatalf("consume %s: %v", input.Event, err)
		}
		events = append(events, out...)
	}
	wantKinds := []canonical.EventKind{
		canonical.EventMessageStart,
		canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockDelta, canonical.EventBlockStop,
		canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockDelta, canonical.EventBlockStop,
		canonical.EventMessageDelta, canonical.EventMessageStop,
	}
	if !reflect.DeepEqual(eventKinds(events), wantKinds) {
		t.Fatalf("event kinds=%v, want %v", eventKinds(events), wantKinds)
	}
	if events[0].MessageID != "msg_local" || events[1].Index != 0 || events[5].Index != 1 {
		t.Fatalf("unstable identity/indexes: %#v", events)
	}
	if events[2].BlockType != "thinking_delta" || events[2].Text != "think" {
		t.Fatalf("thinking delta lost: %#v", events[2])
	}
	signature := events[3].Signature
	if signature == "" || strings.Contains(signature, "ciphertext") {
		t.Fatalf("unsafe signature: %#v", events[3])
	}
	if blob, ok := store.Lookup(signature, "pro", key, false); !ok || string(blob) != "ciphertext" {
		t.Fatal("encrypted continuity was not retained")
	}
	if events[5].ToolName != "tool.one" || events[5].ToolUseID != "call_1" || events[6].JSONDelta != `{"x":` || events[7].JSONDelta != `1}` {
		t.Fatalf("tool events incorrect: %#v", events[5:8])
	}
	last := events[len(events)-2]
	if last.StopReason != "tool_use" || last.Usage.InputTokens != 45 || last.Usage.CacheReadTokens != 40 || last.Usage.CacheWriteTokens != 15 || last.Usage.OutputTokens != 10 || last.Usage.ReasoningTokens != 4 {
		t.Fatalf("terminal event mismatch: %#v", last)
	}
	if last.RawUsage.InputTokens != 100 || unknown["response.future"] != 1 {
		t.Fatalf("raw usage/unknown callback mismatch: %#v / %#v", last.RawUsage, unknown)
	}
	serialized, err := translate.MarshalAnthropicEvent(events[3])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(serialized, []byte("ciphertext")) || !bytes.Contains(serialized, []byte(`"type":"signature_delta"`)) {
		t.Fatalf("unsafe serialized signature event: %s", serialized)
	}
	buffered, err := translate.ReduceAnthropic(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"id":"msg_local"`, `"type":"thinking"`, `"thinking":"think"`, `"signature":"` + signature + `"`, `"type":"tool_use"`, `"name":"tool.one"`, `"input":{"x":1}`, `"stop_reason":"tool_use"`, `"input_tokens":45`} {
		if !bytes.Contains(buffered, []byte(required)) {
			t.Fatalf("buffered response missing %s: %s", required, buffered)
		}
	}
	if bytes.Contains(buffered, []byte("ciphertext")) || bytes.Contains(buffered, []byte("provider-id")) {
		t.Fatalf("buffered response leaked upstream identity/continuity: %s", buffered)
	}
}

func TestEventTranslatorSynthesizesDoneItemsAndStopsAtTerminalWithoutEOF(t *testing.T) {
	store, key := newContinuity(t)
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), store, key, translate.EventOptions{ID: func() string { return "msg_synth" }})
	frames := []codex.Frame{
		frame("response.output_item.done", `"output_index":0,"item":{"id":"upstream-message","type":"message","content":[{"type":"output_text","text":"hello"}]}`),
		frame("response.completed", `"response":{"status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2}}`),
	}
	var events []canonical.Event
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, out...)
	}
	if got := eventKinds(events); !reflect.DeepEqual(got, []canonical.EventKind{canonical.EventMessageStart, canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockStop, canonical.EventMessageDelta, canonical.EventMessageStop}) {
		t.Fatalf("unexpected synthesized events: %v", got)
	}
	if events[2].Text != "hello" || events[4].StopReason != "end_turn" {
		t.Fatalf("synthesized content/stop mismatch: %#v", events)
	}
	if _, err := translator.Consume(frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"upstream-message","delta":"late"`)); err == nil {
		t.Fatal("content after terminal was accepted")
	}
}

func TestEventTranslatorIncompleteUsesMaxTokens(t *testing.T) {
	for _, terminal := range []codex.Frame{
		frame("response.incomplete", `"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2}}`),
		frame("response.completed", `"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2}}`),
	} {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg_max" }})
		events, err := translator.Consume(terminal)
		if err != nil {
			t.Fatal(err)
		}
		if events[len(events)-2].StopReason != "max_tokens" {
			t.Fatalf("stop reason=%q", events[len(events)-2].StopReason)
		}
	}
}

func TestEventTranslatorRejectsMalformedOrderingAndFailuresSafely(t *testing.T) {
	tests := []struct {
		name   string
		frames []codex.Frame
	}{
		{"malformed JSON", []codex.Frame{{Event: "x", Data: []byte(`{"type":`)}}},
		{"event mismatch", []codex.Frame{{Event: "response.created", Data: []byte(`{"type":"response.completed","response":{}}`)}}},
		{"missing item id", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"type":"message"}`)}},
		{"duplicate start", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`)}},
		{"duplicate index", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_item.added", `"output_index":0,"item":{"id":"y","type":"message"}`)}},
		{"cross item delta", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"y","delta":"bad"`)}},
		{"duplicate completion", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"message","content":[]}`), frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"message","content":[]}`)}},
		{"incomplete active item", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.completed", `"response":{"status":"completed"}`)}},
		{"bad function arguments", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"function_call","call_id":"c","name":"n","arguments":"{"}`)}},
		{"unknown function name", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"function_call","call_id":"c","name":"n","arguments":"{}"}`)}},
		{"missing content index", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_text.delta", `"output_index":0,"item_id":"x","delta":"bad"`)}},
		{"failed response", []codex.Frame{frame("response.failed", `"response":{"status":"failed","error":{"message":"sensitive upstream body"}}`)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
			var got error
			for _, input := range test.frames {
				_, got = translator.Consume(input)
				if got != nil {
					break
				}
			}
			var streamError *translate.StreamError
			if !errors.As(got, &streamError) {
				t.Fatalf("err=%v, want StreamError", got)
			}
			if strings.Contains(got.Error(), "sensitive") || strings.Contains(got.Error(), "provider") || strings.Contains(got.Error(), "x") {
				t.Fatalf("unsafe stream error: %v", got)
			}
			if streamError.Kind() == "" {
				t.Fatal("typed stream error omitted its safe kind")
			}
		})
	}
}

func TestEventTranslatorFinishRejectsMissingTerminal(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	if err := translator.Finish(); err == nil {
		t.Fatal("missing terminal event was accepted")
	}
	if _, err := translator.Consume(frame("response.completed", `"response":{"status":"completed"}`)); err != nil {
		t.Fatal(err)
	}
	if err := translator.Finish(); err != nil {
		t.Fatalf("complete stream rejected: %v", err)
	}
}

func TestEventTranslatorNoDuplicateWhenDeltasAndDoneAgree(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	frames := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`),
		frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"a"`),
		frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"b"`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"ab"}]}`),
		frame("response.completed", `"response":{"status":"completed"}`),
	}
	var events []canonical.Event
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, out...)
	}
	var text strings.Builder
	for _, event := range events {
		if event.BlockType == "text_delta" {
			text.WriteString(event.Text)
		}
	}
	if text.String() != "ab" {
		t.Fatalf("text duplicated or lost: %q", text.String())
	}
	buffered, err := translate.ReduceAnthropic(events)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(buffered, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Content) != 1 || decoded.Content[0].Text != "ab" {
		t.Fatalf("buffered output duplicated: %s", buffered)
	}
}

func TestEventTranslatorPreservesMultipleDoneBlockOrder(t *testing.T) {
	for iteration := 0; iteration < 50; iteration++ {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		events, err := translator.Consume(frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"first"},{"type":"output_text","text":"second"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := eventKinds(events); !reflect.DeepEqual(got, []canonical.EventKind{
			canonical.EventMessageStart,
			canonical.EventBlockStart, canonical.EventBlockDelta,
			canonical.EventBlockStart, canonical.EventBlockDelta,
			canonical.EventBlockStop, canonical.EventBlockStop,
		}) {
			t.Fatalf("iteration %d: events=%#v", iteration, events)
		}
		if events[5].Index != 0 || events[6].Index != 1 {
			t.Fatalf("iteration %d: unordered stops %#v", iteration, events[5:])
		}
	}
}

func TestEventTranslatorSupportsMultipleReasoningSummaryParts(t *testing.T) {
	store, key := newContinuity(t)
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), store, key, translate.EventOptions{ID: func() string { return "msg" }})
	frames := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"r","type":"reasoning"}`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":0,"item_id":"r","delta":"first"`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":1,"item_id":"r","delta":"second"`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning","encrypted_content":"cipher","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":"second"}]}`),
	}
	var events []canonical.Event
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, out...)
	}
	if events[1].Index != 0 || events[3].Index != 1 {
		t.Fatalf("summary part indexes lost: %#v", events)
	}
	var signatureCount int
	for _, event := range events {
		if event.BlockType == "signature_delta" {
			signatureCount++
			if event.Index != 1 {
				t.Fatalf("signature attached to wrong summary: %#v", event)
			}
		}
	}
	if signatureCount != 1 {
		t.Fatalf("signature count=%d", signatureCount)
	}
}

func TestSigStoreConcurrentEventCompletion(t *testing.T) {
	store, key := newContinuity(t)
	var group sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		group.Add(1)
		go func(worker int) {
			defer group.Done()
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), store, key, translate.EventOptions{ID: func() string { return "msg" }})
			_, err := translator.Consume(frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning","encrypted_content":"cipher","summary":[]}`))
			if err != nil {
				t.Errorf("worker %d: %v", worker, err)
			}
		}(worker)
	}
	group.Wait()
}

func TestFrozenPhase0FramesTranslateWithoutTerminalOutput(t *testing.T) {
	for _, name := range []string{"responses-turn1.http.json", "responses-turn2.http.json"} {
		t.Run(name, func(t *testing.T) {
			contents, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "codex", "pro", name))
			if err != nil {
				t.Fatal(err)
			}
			var fixture struct {
				SSE []struct {
					Event string `json:"event"`
					Data  string `json:"data"`
				} `json:"sse"`
			}
			if err := json.Unmarshal(contents, &fixture); err != nil {
				t.Fatal(err)
			}
			store, key := newContinuity(t)
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(map[string]string{"phase0_probe": "phase0_probe"}), store, key, translate.EventOptions{ID: func() string { return "msg_fixture" }})
			var events []canonical.Event
			for _, captured := range fixture.SSE {
				out, err := translator.Consume(codex.Frame{Event: captured.Event, Data: []byte(captured.Data)})
				if err != nil {
					t.Fatalf("%s: %v", captured.Event, err)
				}
				events = append(events, out...)
			}
			buffered, err := translate.ReduceAnthropic(events)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(buffered, []byte("resp_")) || bytes.Contains(buffered, []byte("rs_")) || bytes.Contains(buffered, []byte("fc_")) || bytes.Contains(buffered, []byte("[REDACTED_ENCRYPTED_CONTENT]")) {
				t.Fatalf("fixture translation leaked provider identity/continuity: %s", buffered)
			}
			if name == "responses-turn1.http.json" && !bytes.Contains(buffered, []byte(`"stop_reason":"tool_use"`)) {
				t.Fatalf("turn1 did not preserve tool stop: %s", buffered)
			}
			if name == "responses-turn2.http.json" && (!bytes.Contains(buffered, []byte(`"text":"PHASE0_OK"`)) || !bytes.Contains(buffered, []byte(`"stop_reason":"end_turn"`))) {
				t.Fatalf("turn2 did not preserve text completion: %s", buffered)
			}
		})
	}
}
