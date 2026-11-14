package canonical_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	if result.Kind != canonical.PartToolResult || result.ToolUseID != "call_1" || result.ToolResultIsError ||
		len(result.ToolResultContent) != 1 || result.ToolResultContent[0].Kind != canonical.PartText || result.ToolResultContent[0].Text != "ok" {
		t.Fatalf("tool result was not deterministic: %#v", result)
	}
}

// TestParseAnthropicToolResultKeepsTextAndImagesAsItems pins F-105: a
// tool_result whose content is a block array used to become one compact JSON
// string (`[{"text":"\u003cdiv\u003e","type":"text"}]`), so a Codex model saw
// a JSON envelope with `<` escaped as `\u003c` and an image as ~70K base64
// characters of text. The parser now keeps each block as an ordered item: text
// verbatim, images as images, documents dropped like top-level documents but
// replaced by a one-line note (so the tool output is not silently empty), and
// anything else as its own compact JSON text without HTML escaping. It never
// rejects tool_result content it accepted before.
func TestParseAnthropicToolResultKeepsTextAndImagesAsItems(t *testing.T) {
	const html = "<div class=\"lv\">&amp;\ttab\\ 日\n"
	content := `[
  {"type":"text","text":` + quoteJSON(t, html) + `,"cache_control":{"type":"ephemeral"}},
  {"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},
  {"type":"text","text":"second"},
  {"type":"image","source":{"type":"url","url":"https://example.invalid/i.png"}},
  {"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}},
  {"type":"search_result","title":"<t>","content":[{"type":"text","text":"a&b"}],"source":"s"},
  {"type":"image","source":{"type":"file","file_id":"f"}},
  {"type":"text","text":7}
]`
	body := `{"model":"gpt","messages":[
  {"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"t","input":{}},{"type":"tool_use","id":"c2","name":"t","input":{}},{"type":"tool_use","id":"c3","name":"t","input":{}},{"type":"tool_use","id":"c4","name":"t","input":{}},{"type":"tool_use","id":"c5","name":"t","input":{}}]},
  {"role":"user","content":[
    {"type":"tool_result","tool_use_id":"c1","content":` + content + `},
    {"type":"tool_result","tool_use_id":"c2","content":"plain <b>&","is_error":true},
    {"type":"tool_result","tool_use_id":"c3","content":{"z":"<x>","a":1},"is_error":false},
    {"type":"tool_result","tool_use_id":"c4","content":[],"is_error":null},
    {"type":"tool_result","tool_use_id":"c5","content":"s","is_error":"yes"}
  ]}
]}`
	request, diagnostics, err := canonical.ParseAnthropic([]byte(body), "")
	if err != nil {
		t.Fatal(err)
	}
	if !diagnostics.DroppedDocument || !diagnostics.DroppedCacheControl {
		t.Fatalf("nested document/cache_control not diagnosed: %#v", diagnostics)
	}
	parts := request.Messages[1].Parts
	first := parts[0].ToolResultContent
	want := []canonical.Part{
		{Kind: canonical.PartText, Text: html},
		{Kind: canonical.PartImage, Image: canonical.Image{MediaType: "image/png", Data: "iVBORw0KGgo="}},
		{Kind: canonical.PartText, Text: "second"},
		{Kind: canonical.PartImage, Image: canonical.Image{URL: "https://example.invalid/i.png"}},
		{Kind: canonical.PartText, Text: canonical.OmittedToolResultDocument},
		{Kind: canonical.PartText, Text: `{"content":[{"text":"a&b","type":"text"}],"source":"s","title":"<t>","type":"search_result"}`},
		{Kind: canonical.PartText, Text: `{"source":{"file_id":"f","type":"file"},"type":"image"}`},
		{Kind: canonical.PartText, Text: `{"text":7,"type":"text"}`},
	}
	if len(first) != len(want) {
		t.Fatalf("items=%#v", first)
	}
	for index := range want {
		if first[index].Kind != want[index].Kind || first[index].Text != want[index].Text || first[index].Image != want[index].Image {
			t.Fatalf("item %d=%#v, want %#v", index, first[index], want[index])
		}
	}
	if parts[0].ToolResultIsError {
		t.Fatal("absent is_error read as true")
	}
	if got := parts[1]; !got.ToolResultIsError || len(got.ToolResultContent) != 1 || got.ToolResultContent[0].Text != "plain <b>&" {
		t.Fatalf("string error result=%#v", got)
	}
	if got := parts[2]; got.ToolResultIsError || len(got.ToolResultContent) != 1 || got.ToolResultContent[0].Text != `{"a":1,"z":"<x>"}` {
		t.Fatalf("object result=%#v", got)
	}
	if got := parts[3]; got.ToolResultIsError || len(got.ToolResultContent) != 0 {
		t.Fatalf("empty result=%#v", got)
	}
	// Only a literal true marks an error; a malformed flag is ignored exactly
	// as the whole field was before, so no previously accepted body now fails.
	if got := parts[4]; got.ToolResultIsError {
		t.Fatalf("non-boolean is_error marked an error: %#v", got)
	}
}

func quoteJSON(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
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

// TestParseAnthropicRecordsDisabledThinking pins F-102: `thinking:
// {"type":"disabled"}` is recorded separately from the effort level, so the
// Codex adapter can drop the thinking block while an explicit output_config
// effort still selects the level exactly as before. With an explicit effort
// the thinking field is still not validated (a malformed one is ignored, as
// it always was); only a well-formed disabled value is recognized.
func TestParseAnthropicRecordsDisabledThinking(t *testing.T) {
	for _, test := range []struct {
		name     string
		body     string
		effort   canonical.Effort
		disabled bool
	}{
		{"disabled", `{"model":"gpt","messages":[],"thinking":{"type":"disabled"}}`, canonical.EffortNone, true},
		{"explicit effort keeps level", `{"model":"gpt","messages":[],"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, canonical.EffortHigh, true},
		{"adaptive", `{"model":"gpt","messages":[],"thinking":{"type":"adaptive"}}`, canonical.EffortMedium, false},
		{"enabled", `{"model":"gpt","messages":[],"thinking":{"type":"enabled","budget_tokens":1024}}`, canonical.EffortMedium, false},
		{"absent", `{"model":"gpt","messages":[]}`, canonical.EffortNone, false},
		{"explicit effort ignores malformed thinking", `{"model":"gpt","messages":[],"thinking":{"type":7},"output_config":{"effort":"low"}}`, canonical.EffortLow, false},
		{"explicit effort ignores unknown thinking", `{"model":"gpt","messages":[],"thinking":"off","output_config":{"effort":"low"}}`, canonical.EffortLow, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, _, err := canonical.ParseAnthropic([]byte(test.body), "")
			if err != nil {
				t.Fatal(err)
			}
			if request.Effort != test.effort || request.ThinkingDisabled != test.disabled {
				t.Fatalf("effort=%q disabled=%v, want %q %v", request.Effort, request.ThinkingDisabled, test.effort, test.disabled)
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

// systemToolAdditionBody is a sanitized copy of the request interactive Claude
// Code 2.1.318 sent once it added tools mid-conversation (beta
// mid-conversation-tool-changes-2026-07-01; LV capture #11 and probe
// body-B06-ta.json): a trailing role:"system" message carries a text block plus
// one tool_addition block per added tool, and the added tools are NOT in the
// top-level tools[] (capture: Artifact and AskUserQuestion absent from its 12
// tools). Long strings are shortened; block and key shapes are verbatim.
const systemToolAdditionBody = `{"model":"gpt-claude-pro-5-6-sol-normal","max_tokens":64,"stream":false,
 "tools":[{"name":"Read","description":"read a file","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}}],
 "messages":[
  {"role":"user","content":"Say hi in one word."},
  {"role":"assistant","content":[{"type":"text","text":"Hi."}]},
  {"role":"user","content":"Say it again in one word."},
  {"role":"system","content":[
   {"type":"text","text":"# Environment update\n - Scratchpad directory: /tmp/x"},
   {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Artifact","description":"Publish a page","input_schema":{"type":"object","properties":{"file_path":{"type":"string"}}}}}},
   {"type":"tool_addition","cache_control":{"type":"ephemeral"},"tool":{"type":"tool_definition","definition":{"name":"AskUserQuestion","description":"Ask <the> user","input_schema":{"type":"object","properties":{"questions":{"type":"array"}}}}}}
  ]}
 ]}`

// TestParseAnthropicAcceptsSystemToolAdditions pins F-304. Before, parseSystem
// accepted only text blocks, so this body was a local 400 "invalid request"
// with no upstream call on every Codex alias, and the system message stays in
// the resent history, so every later turn and /compact failed the same way
// (live: 6 x 400 per prompt). Now each tool_addition's tool_definition joins
// the tool list after tools[] in order of first appearance (Read, Artifact,
// AskUserQuestion), so Codex can call the added tools; the text still folds
// into instructions as before.
func TestParseAnthropicAcceptsSystemToolAdditions(t *testing.T) {
	request, diagnostics, err := canonical.ParseAnthropic([]byte(systemToolAdditionBody), "")
	if err != nil {
		t.Fatalf("interactive tool_addition body rejected: %v", err)
	}
	if len(request.System) != 1 || request.System[0] != "# Environment update\n - Scratchpad directory: /tmp/x" {
		t.Fatalf("system=%q", request.System)
	}
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "Read,Artifact,AskUserQuestion" {
		t.Fatalf("tools=%q", names)
	}
	if got := request.Tools[2]; got.Description != "Ask <the> user" || string(got.InputSchema) != `{"properties":{"questions":{"type":"array"}},"type":"object"}` {
		t.Fatalf("added tool=%#v schema=%s", got, got.InputSchema)
	}
	if !diagnostics.DroppedCacheControl || diagnostics.DroppedSystemBlock {
		t.Fatalf("diagnostics=%#v", diagnostics)
	}
}

// TestParseAnthropicSystemBlockEdgeCases covers the defensive rules: an
// unknown or malformed system block is skipped (DroppedSystemBlock, its
// content never kept) instead of failing the request; a tools[] definition
// wins over an addition with the same name; a later addition of the same name
// replaces the earlier one in place; a top-level system array gets the same
// treatment; a malformed text block, or a known message block (tool_use,
// image, ...) in a system message, still fails exactly as before.
func TestParseAnthropicSystemBlockEdgeCases(t *testing.T) {
	body := `{"model":"gpt","system":[{"type":"text","text":"base"},{"type":"future_block","data":"SECRET-1"}],
 "tools":[{"name":"Read","description":"top","input_schema":{"type":"object"}}],
 "messages":[{"role":"user","content":"q"},{"role":"system","content":[
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Read","description":"shadow","input_schema":{"type":"object"}}}},
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"X","description":"v1","input_schema":{"type":"object"}}}},
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Y","input_schema":{"type":"object"}}}},
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"X","description":"v2","input_schema":{"type":"object","properties":{}}}}},
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"NoSchema"}}},
  {"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":" ","input_schema":{"type":"object"}}}},
  {"type":"tool_addition","tool":{"type":"web_search_20250305","name":"web_search"}},
  {"type":"tool_removal","tool_name":"Y"},
  {"type":7},
  "SECRET-2",
  {"type":"text","text":"late"}
 ]}]}`
	request, diagnostics, err := canonical.ParseAnthropic([]byte(body), "")
	if err != nil {
		t.Fatalf("defensive system blocks rejected: %v", err)
	}
	if strings.Join(request.System, "|") != "base|late" || !diagnostics.DroppedSystemBlock {
		t.Fatalf("system=%q diagnostics=%#v", request.System, diagnostics)
	}
	got := map[string]string{}
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Name)
		got[tool.Name] = tool.Description + " " + string(tool.InputSchema)
	}
	if strings.Join(names, ",") != "Read,X,Y" || got["Read"] != `top {"type":"object"}` || got["X"] != `v2 {"properties":{},"type":"object"}` {
		t.Fatalf("tools=%q %#v", names, got)
	}
	if strings.Contains(fmt.Sprintf("%#v", request), "SECRET") {
		t.Fatal("a dropped system block's content was kept")
	}
	for _, content := range []string{
		`[{"type":"text","text":null},{"type":"tool_addition"}]`,
		`[{"type":"tool_addition"},{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}]`,
		`[{"type":"thinking","thinking":"x"}]`,
	} {
		_, _, err = canonical.ParseAnthropic([]byte(`{"model":"gpt","messages":[{"role":"system","content":`+content+`}]}`), "")
		var invalid *canonical.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("system content %s accepted: %v", content, err)
		}
	}
}
