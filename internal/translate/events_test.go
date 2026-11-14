package translate_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/transition"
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

func TestMarshalMessageStartIncludesProvisionalInputUsage(t *testing.T) {
	payload, err := translate.MarshalAnthropicEvent(canonical.Event{
		Kind:      canonical.EventMessageStart,
		MessageID: "msg_usage",
		Model:     "gpt-test",
		Usage:     canonical.Usage{InputTokens: 321},
	})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Message struct {
			Usage canonical.Usage `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Message.Usage.InputTokens != 321 || envelope.Message.Usage.OutputTokens != 0 {
		t.Fatalf("message_start usage=%#v", envelope.Message.Usage)
	}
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
		frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":0,"item_id":"provider-reasoning","part":{"type":"summary_text","text":""}`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":0,"item_id":"provider-reasoning","delta":"think"`),
		frame("response.reasoning_summary_text.done", `"output_index":0,"summary_index":0,"item_id":"provider-reasoning","text":"think"`),
		frame("response.reasoning_summary_part.done", `"output_index":0,"summary_index":0,"item_id":"provider-reasoning","part":{"type":"summary_text","text":"think"}`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"provider-reasoning","type":"reasoning","encrypted_content":"ciphertext","summary":[{"type":"summary_text","text":"think"}]}`),
		frame("response.output_item.added", `"output_index":1,"item":{"id":"provider-tool","type":"function_call","call_id":"call_1","name":"tool_one","arguments":""}`),
		frame("response.function_call_arguments.delta", `"output_index":1,"item_id":"provider-tool","delta":"{\"x\":"`),
		frame("response.function_call_arguments.delta", `"output_index":1,"item_id":"provider-tool","delta":"1}"`),
		frame("response.function_call_arguments.done", `"output_index":1,"item_id":"provider-tool","arguments":"{\"x\":1}"`),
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
	if last.RawUsage.InputTokens != 100 || unknown[translate.UnknownEventDiagnostic] != 1 || len(unknown) != 1 {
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
		frame("response.completed", `"response":{"status":"incomplete","output":[],"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"output_tokens":2}}`),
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
		code   string
	}{
		{"malformed JSON", []codex.Frame{{Event: "x", Data: []byte(`{"type":`)}}, "translator_json"},
		{"event mismatch", []codex.Frame{{Event: "response.created", Data: []byte(`{"type":"response.completed","response":{}}`)}}, "translator_json"},
		{"missing item id", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"type":"message"}`)}, "translator_item"},
		{"duplicate start", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`)}, "translator_ordering"},
		{"duplicate index", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_item.added", `"output_index":0,"item":{"id":"y","type":"message"}`)}, "translator_ordering"},
		{"cross item delta", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"y","delta":"bad"`)}, "translator_ordering"},
		{"duplicate completion", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"message","content":[]}`), frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"message","content":[]}`)}, "translator_ordering"},
		{"incomplete active item", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.completed", `"response":{"status":"completed","output":[]}`)}, "translator_ordering"},
		{"bad function arguments", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"function_call","call_id":"c","name":"n","arguments":"{"}`)}, "translator_item"},
		{"unknown function name", []codex.Frame{frame("response.output_item.done", `"output_index":0,"item":{"id":"x","type":"function_call","call_id":"c","name":"n","arguments":"{}"}`)}, "translator_item"},
		{"missing content index", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"x","type":"message"}`), frame("response.output_text.delta", `"output_index":0,"item_id":"x","delta":"bad"`)}, "translator_ordering"},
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
			if streamError.Code() != test.code {
				t.Fatalf("diagnostic code=%q want=%q", streamError.Code(), test.code)
			}
		})
	}
}

func TestEventTranslatorClassifiesUnknownFailedResponseAsNonRetryable(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	_, err := translator.Consume(frame("response.failed", `"response":{"status":"failed","error":{"message":"sensitive upstream body"}}`))
	var provider *codex.ProviderError
	if !errors.As(err, &provider) || provider.Kind != codex.ErrorUpstream4xx || provider.StatusCode != http.StatusBadRequest {
		t.Fatalf("failure error = %#v, want non-retryable ProviderError", err)
	}
	if strings.Contains(provider.Error(), "sensitive") || provider.Message != "" {
		t.Fatalf("unsafe provider failure: %#v", provider)
	}
}

func TestEventTranslatorFinishRejectsMissingTerminal(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	if err := translator.Finish(); err == nil {
		t.Fatal("missing terminal event was accepted")
	}
	if _, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[]}`)); err != nil {
		t.Fatal(err)
	}
	if err := translator.Finish(); err != nil {
		t.Fatalf("complete stream rejected: %v", err)
	}
}

func TestTerminalUsagePresenceDistinguishesMissingFromExplicitZero(t *testing.T) {
	tests := []struct {
		name        string
		usage       string
		wantPresent bool
	}{
		{name: "omitted", usage: "", wantPresent: false},
		{name: "null", usage: `,"usage":null`, wantPresent: false},
		{name: "explicit zero", usage: `,"usage":{"input_tokens":0,"output_tokens":0}`, wantPresent: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
			events, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[]`+test.usage+`}`))
			if err != nil {
				t.Fatal(err)
			}
			var delta *canonical.Event
			for index := range events {
				if events[index].Kind == canonical.EventMessageDelta {
					delta = &events[index]
				}
			}
			if delta == nil || delta.UsagePresent != test.wantPresent {
				t.Fatalf("message delta=%#v want usage present=%t", delta, test.wantPresent)
			}
		})
	}
}

func TestEventTranslatorNoDuplicateWhenDeltasAndDoneAgree(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	frames := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`),
		frame("response.content_part.added", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":""}`),
		frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"a"`),
		frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"b"`),
		frame("response.output_text.done", `"output_index":0,"content_index":0,"item_id":"m","text":"ab"`),
		frame("response.content_part.done", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":"ab"}`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"ab"}]}`),
		frame("response.completed", `"response":{"status":"completed","output":[]}`),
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
			canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockStop,
			canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockStop,
		}) {
			t.Fatalf("iteration %d: events=%#v", iteration, events)
		}
		if events[3].Index != 0 || events[6].Index != 1 {
			t.Fatalf("iteration %d: unordered stops %#v", iteration, events)
		}
	}
}

func TestEventTranslatorSupportsMultipleReasoningSummaryParts(t *testing.T) {
	store, key := newContinuity(t)
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), store, key, translate.EventOptions{ID: func() string { return "msg" }})
	frames := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"r","type":"reasoning"}`),
		frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":0,"item_id":"r","part":{"type":"summary_text","text":""}`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":0,"item_id":"r","delta":"first"`),
		frame("response.reasoning_summary_text.done", `"output_index":0,"summary_index":0,"item_id":"r","text":"first"`),
		frame("response.reasoning_summary_part.done", `"output_index":0,"summary_index":0,"item_id":"r","part":{"type":"summary_text","text":"first"}`),
		frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":1,"item_id":"r","part":{"type":"summary_text","text":""}`),
		frame("response.reasoning_summary_text.delta", `"output_index":0,"summary_index":1,"item_id":"r","delta":"second"`),
		frame("response.reasoning_summary_text.done", `"output_index":0,"summary_index":1,"item_id":"r","text":"second"`),
		frame("response.reasoning_summary_part.done", `"output_index":0,"summary_index":1,"item_id":"r","part":{"type":"summary_text","text":"second"}`),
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
	if events[1].Index != 0 {
		t.Fatalf("summary block index lost: %#v", events)
	}
	var signatureCount int
	for _, event := range events {
		if event.BlockType == "signature_delta" {
			signatureCount++
			if event.Index != 0 {
				t.Fatalf("signature attached to wrong summary: %#v", event)
			}
		}
	}
	if signatureCount != 1 {
		t.Fatalf("signature count=%d", signatureCount)
	}
	if got := eventKinds(events); !reflect.DeepEqual(got, []canonical.EventKind{
		canonical.EventMessageStart, canonical.EventBlockStart,
		canonical.EventBlockDelta, canonical.EventBlockDelta, canonical.EventBlockDelta,
		canonical.EventBlockStop,
	}) {
		t.Fatalf("reasoning parts were not collapsed: %#v", events)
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

func TestEventTranslatorReconcilesTerminalOutputAndSynthesizesTerminalOnlyItems(t *testing.T) {
	message := `{"id":"m","type":"message","content":[{"type":"output_text","text":"terminal"}]}`
	toolNames := translate.NewToolNameMap(nil)

	t.Run("terminal only", func(t *testing.T) {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		events, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[`+message+`]}`))
		if err != nil {
			t.Fatal(err)
		}
		buffered, err := translate.ReduceAnthropic(events)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(buffered, []byte(`"text":"terminal"`)) {
			t.Fatalf("terminal item was not synthesized: %s", buffered)
		}
	})

	t.Run("matching done and terminal", func(t *testing.T) {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		if _, err := translator.Consume(frame("response.output_item.done", `"output_index":0,"item":`+message)); err != nil {
			t.Fatal(err)
		}
		if _, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[`+message+`]}`)); err != nil {
			t.Fatal(err)
		}
	})

	for _, test := range []struct {
		name     string
		terminal string
	}{
		{"conflicting identity", `[{"id":"other","type":"message","content":[{"type":"output_text","text":"terminal"}]}]`},
		{"conflicting content", `[{"id":"m","type":"message","content":[{"type":"output_text","text":"different"}]}]`},
		{"lost completed item", `[{"id":"m","type":"message","content":[{"type":"output_text","text":"terminal"}]}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
			if _, err := translator.Consume(frame("response.output_item.done", `"output_index":0,"item":`+message)); err != nil {
				t.Fatal(err)
			}
			if test.name == "lost completed item" {
				second := `{"id":"m2","type":"message","content":[{"type":"output_text","text":"second"}]}`
				if _, err := translator.Consume(frame("response.output_item.done", `"output_index":1,"item":`+second)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":`+test.terminal+`}`)); err == nil {
				t.Fatal("conflicting terminal output was accepted")
			}
		})
	}

	t.Run("active item completed by matching terminal item", func(t *testing.T) {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		if _, err := translator.Consume(frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`)); err != nil {
			t.Fatal(err)
		}
		events, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[`+message+`]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(events) < 4 {
			t.Fatalf("active terminal completion did not synthesize events: %#v", events)
		}
	})

	t.Run("active item requires matching terminal item", func(t *testing.T) {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		if _, err := translator.Consume(frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := translator.Consume(frame("response.completed", `"response":{"status":"completed","output":[{"id":"other","type":"message","content":[]}]}`)); err == nil {
			t.Fatal("mismatched active item was accepted")
		}
	})
}

func TestEventTranslatorRequiresContiguousOutputIndexesAndUniqueCallIDs(t *testing.T) {
	toolNames := translate.NewToolNameMap(map[string]string{"one": "one", "two": "two"})
	tests := []struct {
		name   string
		frames []codex.Frame
	}{
		{"lone index five", []codex.Frame{frame("response.output_item.added", `"output_index":5,"item":{"id":"m","type":"message"}`)}},
		{"gap", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"m0","type":"message"}`), frame("response.output_item.added", `"output_index":2,"item":{"id":"m2","type":"message"}`)}},
		{"reverse completion", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"m0","type":"message"}`), frame("response.output_item.added", `"output_index":1,"item":{"id":"m1","type":"message"}`), frame("response.output_item.done", `"output_index":1,"item":{"id":"m1","type":"message","content":[]}`)}},
		{"duplicate call id", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"f0","type":"function_call","call_id":"same","name":"one"}`), frame("response.output_item.added", `"output_index":1,"item":{"id":"f1","type":"function_call","call_id":"same","name":"two"}`)}},
		{"blank call id", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"f0","type":"function_call","call_id":"  ","name":"one"}`)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", toolNames, nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
			var got error
			for _, input := range test.frames {
				_, got = translator.Consume(input)
				if got != nil {
					break
				}
			}
			if got == nil {
				t.Fatal("invalid output ordering/call ID was accepted")
			}
		})
	}
}

func TestEventTranslatorEnforcesSequentialAuthoritativeContentParts(t *testing.T) {
	validPrefix := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`),
		frame("response.content_part.added", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":""}`),
		frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"one"`),
		frame("response.output_text.done", `"output_index":0,"content_index":0,"item_id":"m","text":"one"`),
		frame("response.content_part.done", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":"one"}`),
	}
	t.Run("valid sequential blocks", func(t *testing.T) {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
		frames := append(append([]codex.Frame{}, validPrefix...),
			frame("response.content_part.added", `"output_index":0,"content_index":1,"item_id":"m","part":{"type":"output_text","text":""}`),
			frame("response.output_text.done", `"output_index":0,"content_index":1,"item_id":"m","text":"two"`),
			frame("response.content_part.done", `"output_index":0,"content_index":1,"item_id":"m","part":{"type":"output_text","text":"two"}`),
			frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"one"},{"type":"output_text","text":"two"}]}`),
		)
		var events []canonical.Event
		for _, input := range frames {
			out, err := translator.Consume(input)
			if err != nil {
				t.Fatal(err)
			}
			events = append(events, out...)
		}
		if got := eventKinds(events); !reflect.DeepEqual(got, []canonical.EventKind{
			canonical.EventMessageStart,
			canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockStop,
			canonical.EventBlockStart, canonical.EventBlockDelta, canonical.EventBlockStop,
		}) {
			t.Fatalf("invalid block lifecycle: %#v", events)
		}
	})

	tests := []struct {
		name   string
		frames []codex.Frame
	}{
		{"first part gap", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`), frame("response.content_part.added", `"output_index":0,"content_index":1,"item_id":"m","part":{"type":"output_text","text":""}`)}},
		{"next part before stop", []codex.Frame{frame("response.output_item.added", `"output_index":0,"item":{"id":"m","type":"message"}`), frame("response.content_part.added", `"output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":""}`), frame("response.content_part.added", `"output_index":0,"content_index":1,"item_id":"m","part":{"type":"output_text","text":""}`)}},
		{"delta after part done", append(append([]codex.Frame{}, validPrefix...), frame("response.output_text.delta", `"output_index":0,"content_index":0,"item_id":"m","delta":"late"`))},
		{"streamed part absent from done", append(append([]codex.Frame{}, validPrefix...), frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[]}`))},
		{"done part absent from stream", append(append([]codex.Frame{}, validPrefix...), frame("response.output_item.done", `"output_index":0,"item":{"id":"m","type":"message","content":[{"type":"output_text","text":"one"},{"type":"output_text","text":"extra"}]}`))},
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
			if got == nil {
				t.Fatal("invalid content part sequence was accepted")
			}
		})
	}
}

func TestReasoningSummariesCollapseAndNoKeyRemainsRoundTrippable(t *testing.T) {
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{ID: func() string { return "msg" }})
	frames := []codex.Frame{
		frame("response.output_item.added", `"output_index":0,"item":{"id":"r","type":"reasoning"}`),
		frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":0,"item_id":"r","part":{"type":"summary_text","text":""}`),
		frame("response.reasoning_summary_text.done", `"output_index":0,"summary_index":0,"item_id":"r","text":"first"`),
		frame("response.reasoning_summary_part.done", `"output_index":0,"summary_index":0,"item_id":"r","part":{"type":"summary_text","text":"first"}`),
		frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":1,"item_id":"r","part":{"type":"summary_text","text":""}`),
		frame("response.reasoning_summary_text.done", `"output_index":0,"summary_index":1,"item_id":"r","text":"second"`),
		frame("response.reasoning_summary_part.done", `"output_index":0,"summary_index":1,"item_id":"r","part":{"type":"summary_text","text":"second"}`),
		frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning","encrypted_content":"ciphertext","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":"second"}]}`),
		frame("response.completed", `"response":{"status":"completed","output":[]}`),
	}
	var events []canonical.Event
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, out...)
	}
	starts, stops, signatures := 0, 0, 0
	for _, event := range events {
		switch event.Kind {
		case canonical.EventBlockStart:
			starts++
		case canonical.EventBlockStop:
			stops++
		}
		if event.BlockType == "signature_delta" {
			signatures++
		}
	}
	if starts != 1 || stops != 1 || signatures != 0 {
		t.Fatalf("reasoning did not collapse safely: starts=%d stops=%d signatures=%d events=%#v", starts, stops, signatures, events)
	}
	buffered, err := translate.ReduceAnthropic(events)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buffered, []byte(`"thinking":"firstsecond"`)) || bytes.Contains(buffered, []byte("signature")) || bytes.Contains(buffered, []byte("ciphertext")) {
		t.Fatalf("invalid unsigned thinking output: %s", buffered)
	}
	var response struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(buffered, &response); err != nil || len(response.Content) != 1 {
		t.Fatalf("decode buffered: %v %s", err, buffered)
	}
	roundTrip := `{"model":"gpt","messages":[{"role":"assistant","content":[` + string(response.Content[0]) + `]}]}`
	if _, _, err := canonical.ParseAnthropic([]byte(roundTrip), "s"); err != nil {
		t.Fatalf("unsigned thinking did not round trip: %v body=%s", err, roundTrip)
	}
}

func TestBufferedBlocksUseTypeSpecificRequiredFields(t *testing.T) {
	events := []canonical.Event{
		{Kind: canonical.EventMessageStart, MessageID: "msg", Model: "gpt"},
		{Kind: canonical.EventBlockStart, Index: 0, BlockType: "text"},
		{Kind: canonical.EventBlockStop, Index: 0},
		{Kind: canonical.EventBlockStart, Index: 1, BlockType: "thinking"},
		{Kind: canonical.EventBlockStop, Index: 1},
		{Kind: canonical.EventMessageDelta, StopReason: "end_turn"},
		{Kind: canonical.EventMessageStop},
	}
	buffered, err := translate.ReduceAnthropic(events)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Content []map[string]json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(buffered, &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Content) != 2 {
		t.Fatalf("content=%s", buffered)
	}
	if _, ok := response.Content[0]["text"]; !ok || len(response.Content[0]) != 2 {
		t.Fatalf("text block is not type-specific/required: %s", response.Content[0])
	}
	if _, ok := response.Content[1]["thinking"]; !ok || len(response.Content[1]) != 2 {
		t.Fatalf("thinking block is not type-specific/required: %s", response.Content[1])
	}
}

func TestUnknownEventDiagnosticIsConstantAndOncePerTranslator(t *testing.T) {
	var values []string
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt", translate.NewToolNameMap(nil), nil, nil, translate.EventOptions{UnknownEvent: func(value string) { values = append(values, value) }})
	for _, eventType := range []string{"response.future_one", "response.future_two", "response.future_three"} {
		if _, err := translator.Consume(frame(eventType, `"attacker_controlled":"value"`)); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(values, []string{translate.UnknownEventDiagnostic}) {
		t.Fatalf("unsafe/amplified diagnostics: %#v", values)
	}
}

func markerSignatures(t *testing.T, translator *translate.EventTranslator, frames []codex.Frame) []string {
	t.Helper()
	var signatures []string
	for _, input := range frames {
		out, err := translator.Consume(input)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range out {
			if event.BlockType == "signature_delta" {
				signatures = append(signatures, event.Signature)
			}
		}
	}
	return signatures
}

func TestThinkingMarkersUseCdxp1WithAndWithoutContinuity(t *testing.T) {
	store, key := newContinuity(t)
	markers, err := translate.NewThinkingMarkers(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, subscription, encrypted string
	}{
		{"pro with continuity", "pro", `"encrypted_content":"ciphertext",`},
		{"enterprise with continuity", "enterprise", `"encrypted_content":"ciphertext-e",`},
		{"pro without continuity", "pro", ""},
	} {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: tc.subscription}, "gpt",
			translate.NewToolNameMap(nil), store, key, translate.EventOptions{Markers: markers})
		signatures := markerSignatures(t, translator, []codex.Frame{
			frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning",`+tc.encrypted+`"summary":[{"type":"summary_text","text":"think"}]}`),
			frame("response.completed", `"response":{"status":"completed","output":[]}`),
		})
		if len(signatures) != 1 {
			t.Fatalf("%s: signatures = %q", tc.name, signatures)
		}
		marker := transition.VerifyMarker(key, signatures[0])
		wantRoute := transition.MarkerRoutePro
		if tc.subscription == "enterprise" {
			wantRoute = transition.MarkerRouteEnterprise
		}
		if !marker.Valid() || marker.Route() != wantRoute || !strings.HasPrefix(signatures[0], "cdxp1.") {
			t.Fatalf("%s: signature %q is not a verified cdxp1 marker", tc.name, signatures[0])
		}
		resolved := markers.Resolve(signatures[0], tc.subscription)
		if tc.encrypted == "" {
			if resolved != "" {
				t.Fatalf("%s: marker without continuity resolved to %q", tc.name, resolved)
			}
			continue
		}
		blob, ok := store.Lookup(resolved, tc.subscription, key, false)
		if !ok || !strings.HasPrefix(string(blob), "ciphertext") {
			t.Fatalf("%s: marker did not key continuity: %q %v", tc.name, resolved, ok)
		}
		other := "enterprise"
		if tc.subscription == "enterprise" {
			other = "pro"
		}
		if markers.Resolve(signatures[0], other) != "" {
			t.Fatalf("%s: marker resolved across subscriptions", tc.name)
		}
	}
}

func TestThinkingMarkersLegacyHexIsCompatibilityInputOnly(t *testing.T) {
	store, key := newContinuity(t)
	markers, err := translate.NewThinkingMarkers(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacy, ok := store.Store("pro", []byte("cipher"), key)
	if !ok {
		t.Fatal("store")
	}
	if got := markers.Resolve(legacy, "pro"); got != legacy {
		t.Fatalf("legacy hex was not accepted unchanged: %q", got)
	}
	// A forged or foreign-key marker never resolves.
	otherKey := bytes.Repeat([]byte{9}, 32)
	foreign, err := transition.MintMarker(otherKey, transition.MarkerRoutePro, strings.NewReader(strings.Repeat("n", 16)))
	if err != nil {
		t.Fatal(err)
	}
	if got := markers.Resolve(foreign.String(), "pro"); got != "" {
		t.Fatalf("foreign marker resolved: %q", got)
	}
	if got := markers.Resolve("cdxp1.p.garbage", "pro"); got != "" {
		t.Fatalf("malformed marker resolved: %q", got)
	}
	// Legacy translators without markers keep emitting the 64-hex form.
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt",
		translate.NewToolNameMap(nil), store, key, translate.EventOptions{})
	signatures := markerSignatures(t, translator, []codex.Frame{
		frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning","encrypted_content":"c2","summary":[]}`),
		frame("response.completed", `"response":{"status":"completed","output":[]}`),
	})
	if len(signatures) != 1 || len(signatures[0]) != 64 {
		t.Fatalf("pinned signatures = %q", signatures)
	}
}

type failingEntropy struct{}

func (failingEntropy) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestThinkingMarkerCreationFailureAbortsBeforeThinkingBegins(t *testing.T) {
	store, key := newContinuity(t)
	if _, err := translate.NewThinkingMarkers(key[:16], nil); err == nil {
		t.Fatal("short marker key accepted")
	}
	markers, err := translate.NewThinkingMarkers(key, failingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: "pro"}, "gpt",
		translate.NewToolNameMap(nil), store, key, translate.EventOptions{Markers: markers})
	out, err := translator.Consume(frame("response.output_item.added", `"output_index":0,"item":{"id":"r","type":"reasoning"}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err = translator.Consume(frame("response.reasoning_summary_part.added", `"output_index":0,"summary_index":0,"item_id":"r","part":{"type":"summary_text","text":""}`))
	var streamErr *translate.StreamError
	if !errors.As(err, &streamErr) || streamErr.Code() != "translator_marker" {
		t.Fatalf("marker failure = %v", err)
	}
	for _, event := range out {
		if event.BlockType == "thinking" {
			t.Fatalf("thinking began without a marker: %#v", out)
		}
	}
}

func TestThinkingMarkersKeepOneBoundedIndexPerSubscription(t *testing.T) {
	store, key := newContinuity(t)
	markers, err := translate.NewThinkingMarkers(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	markers.SetMaxPerSubscription(2)
	mint := func(subscription, encrypted string) string {
		translator := translate.NewEventTranslator(canonical.PipelineContext{Subscription: subscription}, "gpt",
			translate.NewToolNameMap(nil), store, key, translate.EventOptions{Markers: markers})
		signatures := markerSignatures(t, translator, []codex.Frame{
			frame("response.output_item.done", `"output_index":0,"item":{"id":"r","type":"reasoning","encrypted_content":"`+encrypted+`","summary":[]}`),
			frame("response.completed", `"response":{"status":"completed","output":[]}`),
		})
		return signatures[0]
	}
	enterprise := mint("enterprise", "e-cipher")
	var pro []string
	for i := 0; i < 5; i++ { // fills and overflows only the Pro index
		pro = append(pro, mint("pro", fmt.Sprintf("p-cipher-%d", i)))
	}
	if markers.Resolve(enterprise, "enterprise") == "" {
		t.Fatal("Pro traffic evicted an Enterprise marker")
	}
	if markers.Resolve(pro[0], "pro") != "" || markers.Resolve(pro[4], "pro") == "" {
		t.Fatal("Pro index is not bounded FIFO")
	}
}
