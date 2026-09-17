package canonical_test

import (
	"encoding/json"
	"errors"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
)

func TestParseAnthropicPreservesOrderedSupportedContent(t *testing.T) {
	body := []byte(`{
  "model":"gpt[1m]",
  "system":[{"type":"text","text":"first","cache_control":{"type":"ephemeral"}},{"type":"text","text":"second"}],
  "messages":[
    {"role":"user","content":[
      {"type":"text","text":"hello","cache_control":{"type":"ephemeral"}},
      {"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}},
      {"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}},
      {"type":"document","title":"drop"},
      {"type":"redacted_thinking","data":"drop"}
    ]},
    {"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"tool.one","input":{"z":2,"a":1}}]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"ok"}]}]},
    {"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}
  ],
  "tools":[{"name":"tool.one","description":"one","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
  "tool_choice":{"type":"any"},
  "output_config":{"effort":"max"},
  "max_tokens":100,
  "temperature":0.2,
  "top_p":0.9,
  "top_k":4,
  "metadata":{"secret":"drop"},
  "diagnostics":{"drop":true},
  "mcp_servers":[{"drop":true}],
  "unknown":"drop"
}`)

	request, diagnostics, err := canonical.ParseAnthropic(body, "session-child")
	if err != nil {
		t.Fatal(err)
	}
	if request.Model != "gpt[1m]" || request.SessionID != "session-child" || request.Effort != canonical.EffortMax {
		t.Fatalf("unexpected request identity/effort: %#v", request)
	}
	if len(request.System) != 2 || request.System[0] != "first" || request.System[1] != "second" {
		t.Fatalf("system order lost: %#v", request.System)
	}
	if got := len(request.Messages[0].Parts); got != 3 {
		t.Fatalf("user part count=%d, want 3", got)
	}
	if request.ToolChoice.Kind != canonical.ToolChoiceRequired {
		t.Fatalf("tool choice=%q, want required", request.ToolChoice.Kind)
	}
	if !diagnostics.DroppedDocument || !diagnostics.DroppedRedactedThinking || !diagnostics.DroppedCacheControl {
		t.Fatalf("missing drop diagnostics: %#v", diagnostics)
	}
	if request.MaxTokens == nil || *request.MaxTokens != 100 || request.Temperature == nil || request.TopP == nil {
		t.Fatal("IR did not retain client tuning fields")
	}
	result := request.Messages[2].Parts[0]
	if result.Kind != canonical.PartToolResult || result.ToolUseID != "call_1" || string(result.ToolResult) != `[{"text":"ok","type":"text"}]` {
		t.Fatalf("tool result was not deterministic: %#v", result)
	}
}

func TestParseAnthropicEffortFirstMatch(t *testing.T) {
	tests := []struct {
		name string
		body string
		want canonical.Effort
	}{
		{"absent", `{"model":"gpt","messages":[]}`, canonical.EffortNone},
		{"disabled", `{"model":"gpt","messages":[],"thinking":{"type":"disabled"}}`, canonical.EffortNone},
		{"adaptive", `{"model":"gpt","messages":[],"thinking":{"type":"adaptive"}}`, canonical.EffortMedium},
		{"enabled", `{"model":"gpt","messages":[],"thinking":{"type":"enabled","budget_tokens":1}}`, canonical.EffortMedium},
		{"explicit wins", `{"model":"gpt","messages":[],"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, canonical.EffortHigh},
		{"explicit none wins", `{"model":"gpt","messages":[],"thinking":{"type":"adaptive"},"output_config":{"effort":"none"}}`, canonical.EffortNone},
		{"explicit max remains distinct from xhigh", `{"model":"gpt","messages":[],"output_config":{"effort":"max"}}`, canonical.EffortMax},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, _, err := canonical.ParseAnthropic([]byte(test.body), "")
			if err != nil {
				t.Fatal(err)
			}
			if request.Effort != test.want {
				t.Fatalf("effort=%q, want %q", request.Effort, test.want)
			}
		})
	}
}

func TestParseAnthropicFoldsMessageRoleSystemTextIntoInstructions(t *testing.T) {
	body := []byte(`{
  "model":"gpt",
  "system":"base",
  "messages":[
    {"role":"user","content":"question"},
    {"role":"system","content":"late instruction"},
    {"role":"system","content":[{"type":"text","text":"last instruction","cache_control":{"type":"ephemeral"}}]},
    {"role":"assistant","content":"answer"}
  ]
}`)
	request, diagnostics, err := canonical.ParseAnthropic(body, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := request.System; len(got) != 3 || got[0] != "base" || got[1] != "late instruction" || got[2] != "last instruction" {
		t.Fatalf("system=%#v", got)
	}
	if len(request.Messages) != 2 || request.Messages[0].Role != "user" || request.Messages[1].Role != "assistant" {
		t.Fatalf("messages=%#v", request.Messages)
	}
	if !diagnostics.DroppedCacheControl {
		t.Fatal("system-message cache_control was not diagnosed")
	}
}

func TestParseAnthropicRejectsMalformedKnownShapesAndDuplicateKeys(t *testing.T) {
	tests := []string{
		`{"model":"gpt","model":"other","messages":[]}`,
		`{"model":"gpt","messages":[{"role":"user","content":{"type":"text","type":"image","text":"x"}}]}`,
		`{"model":" ","messages":[]}`,
		`{"model":"gpt","messages":null}`,
		`{"model":"gpt","messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","id":"x"}}]}]}`,
		`{"model":"gpt","messages":[],"output_config":{"effort":"banana"}}`,
		`{"model":"gpt","messages":[],"tool_choice":{"type":"tool"}}`,
		`{"model":"gpt","messages":[],"stream":null}`,
		`{"model":"gpt","messages":[],"max_tokens":null}`,
		`{"model":"gpt","messages":[],"temperature":null}`,
		`{"model":"gpt","messages":[],"stop_sequences":null}`,
		`{"model":"gpt","messages":[],"output_config":null}`,
		`{"model":"gpt","messages":[],"thinking":null}`,
	}
	for _, body := range tests {
		_, _, err := canonical.ParseAnthropic([]byte(body), "")
		var invalid *canonical.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("body %s: err=%v, want InvalidRequestError", body, err)
		}
		encoded, marshalErr := json.Marshal(invalid)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if string(encoded) != `{"type":"invalid_request_error","message":"invalid request"}` {
			t.Fatalf("unsafe error payload: %s", encoded)
		}
	}
}

func TestParseAnthropicUnknownToolChoiceDegradesToAuto(t *testing.T) {
	request, _, err := canonical.ParseAnthropic([]byte(`{"model":"gpt","messages":[],"tool_choice":{"type":"future"}}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if request.ToolChoice.Kind != canonical.ToolChoiceAuto {
		t.Fatalf("tool choice=%q, want auto", request.ToolChoice.Kind)
	}
}

func TestParseAnthropicCapturesParallelToolCallIntent(t *testing.T) {
	request, _, err := canonical.ParseAnthropic([]byte(`{"model":"gpt","messages":[],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if request.ParallelToolCalls {
		t.Fatal("disable_parallel_tool_use was ignored")
	}
	_, _, err = canonical.ParseAnthropic([]byte(`{"model":"gpt","messages":[],"tool_choice":{"type":"auto","disable_parallel_tool_use":"yes"}}`), "")
	var invalid *canonical.InvalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatal("malformed disable_parallel_tool_use was accepted")
	}
}

func TestParseAnthropicRejectsRoleViolationsAndAmbiguousToolLinkage(t *testing.T) {
	tests := []string{
		`{"model":"gpt","messages":[{"role":"system","content":[{"type":"tool_use","id":"c","name":"x","input":{}}]}],"tools":[{"name":"x","input_schema":{}}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":[{"type":"tool_use","id":"c","name":"x","input":{}}]}],"tools":[{"name":"x","input_schema":{}}]}`,
		`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"c","content":"x"}]}]}`,
		`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid"}}]}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":[{"type":"thinking","thinking":"x","signature":"s"}]}]}`,
		`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"x","input":[]},{"type":"tool_use","id":"c","name":"x","input":{}}]}],"tools":[{"name":"x","input_schema":{}}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"missing","content":"x"}]}]}`,
		`{"model":"gpt","messages":[],"tools":[{"name":"x","input_schema":[]}]}`,
	}
	for _, body := range tests {
		_, _, err := canonical.ParseAnthropic([]byte(body), "")
		var invalid *canonical.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("accepted invalid role/linkage: %s", body)
		}
	}
}

func TestParseAnthropicRejectsNullOrMalformedKnownStrings(t *testing.T) {
	tests := []string{
		`{"model":"gpt","system":null,"messages":[]}`,
		`{"model":"gpt","system":[{"type":"text","text":null}],"messages":[]}`,
		`{"model":"gpt","messages":[{"role":"system"}]}`,
		`{"model":"gpt","messages":[{"role":"system","content":null}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":null}]}`,
		`{"model":"gpt","messages":[{"role":"user","content":[{"type":"text","text":null}]}]}`,
		`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":null}]}]}`,
		`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"ok","signature":null}]}]}`,
		`{"model":"gpt","messages":[],"stop_sequences":["ok",null]}`,
		`{"model":"gpt","messages":[],"tools":[{"name":"x","description":null,"input_schema":{}}]}`,
	}
	for _, body := range tests {
		_, _, err := canonical.ParseAnthropic([]byte(body), "")
		var invalid *canonical.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("accepted malformed known string: %s", body)
		}
	}
}

func TestParseAnthropicAcceptsUnsignedThinkingAsContinuityMiss(t *testing.T) {
	for _, block := range []string{
		`{"type":"thinking","thinking":"summary"}`,
		`{"type":"thinking","thinking":"summary","signature":""}`,
	} {
		request, _, err := canonical.ParseAnthropic([]byte(`{"model":"gpt","messages":[{"role":"assistant","content":[`+block+`]}]}`), "")
		if err != nil {
			t.Fatal(err)
		}
		if got := request.Messages[0].Parts[0]; got.Kind != canonical.PartReasoning || got.Text != "summary" || got.Signature != "" {
			t.Fatalf("unexpected unsigned thinking: %#v", got)
		}
	}
}
