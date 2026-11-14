package translate_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/translate"
)

func parseRequest(t *testing.T, body string, session string) canonical.Request {
	t.Helper()
	request, _, err := canonical.ParseAnthropic([]byte(body), session)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func newContinuity(t *testing.T) (*translate.SigStore, []byte) {
	t.Helper()
	store, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return store, bytes.Repeat([]byte{7}, 32)
}

func TestTranslateRequestSerializesResolvedServiceTierAndPreservesMaxEffort(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{"model":"gpt","messages":[],"output_config":{"effort":"max"}}`, "s")
	base := canonical.PipelineContext{Subscription: "pro", SessionID: "s"}

	tests := []struct {
		name    string
		context canonical.PipelineContext
		want    string
	}{
		{
			name:    "normal emits default tier",
			context: canonical.PipelineContext{Subscription: base.Subscription, SessionID: base.SessionID, ResolvedServiceTier: canonical.ServiceTierDefault},
			want:    `{"model":"gpt","stream":true,"input":[],"tool_choice":"auto","reasoning":{"effort":"max","summary":"auto"},"service_tier":"default","prompt_cache_key":"s","parallel_tool_calls":true,"store":false,"include":["reasoning.encrypted_content"]}`,
		},
		{
			name:    "fast emits priority tier",
			context: canonical.PipelineContext{Subscription: base.Subscription, SessionID: base.SessionID, ResolvedServiceTier: canonical.ServiceTierPriority},
			want:    `{"model":"gpt","stream":true,"input":[],"tool_choice":"auto","reasoning":{"effort":"max","summary":"auto"},"service_tier":"priority","prompt_cache_key":"s","parallel_tool_calls":true,"store":false,"include":["reasoning.encrypted_content"]}`,
		},
		{
			name:    "legacy caller omits tier",
			context: base,
			want:    `{"model":"gpt","stream":true,"input":[],"tool_choice":"auto","reasoning":{"effort":"max","summary":"auto"},"prompt_cache_key":"s","parallel_tool_calls":true,"store":false,"include":["reasoning.encrypted_content"]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			translated, err := translate.ToResponses(request, test.context, store, key)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(translated.Body); got != test.want {
				t.Fatalf("body=%s, want %s", got, test.want)
			}
		})
	}
}

func TestTranslateRequestPrefixChangesWithResolvedServiceTier(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{"model":"gpt","messages":[],"output_config":{"effort":"high"}}`, "s")
	base := canonical.PipelineContext{Subscription: "pro", SessionID: "s"}
	defaultTier, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: base.Subscription, SessionID: base.SessionID, ResolvedServiceTier: canonical.ServiceTierDefault}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	priorityTier, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: base.Subscription, SessionID: base.SessionID, ResolvedServiceTier: canonical.ServiceTierPriority}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if defaultTier.PrefixSHA == priorityTier.PrefixSHA {
		t.Fatal("service tier did not change prefix")
	}
}

func TestTranslateRequestFrozenShapeAndStablePrefix(t *testing.T) {
	store, key := newContinuity(t)
	ctx := canonical.PipelineContext{Subscription: "pro", KeyID: "key-id", SessionID: "session-1", ResolvedModel: "gpt-5.5"}
	one := parseRequest(t, `{
  "model":"gpt", "stream":false,
  "system":[{"type":"text","text":"alpha","cache_control":{"type":"ephemeral"}},{"type":"text","text":"beta"}],
  "messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}},{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}],
  "tools":[{"name":"tool.one","description":"one","input_schema":{"type":"object"}}],
  "tool_choice":{"type":"any"}, "output_config":{"effort":"high"},
  "temperature":0.1, "top_p":0.2, "max_tokens":3, "stop_sequences":["x"],
  "metadata":{"request":"one"}
}`, "session-1")
	two := parseRequest(t, `{
  "model":"gpt", "stream":true,
  "system":[{"type":"text","text":"alpha"},{"type":"text","text":"beta"}],
  "messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}],
  "tools":[{"name":"tool.one","description":"one","input_schema":{"type":"object"}}],
  "tool_choice":{"type":"any"}, "output_config":{"effort":"high"},
  "diagnostics":{"request":"two"}
}`, "session-1")

	a, err := translate.ToResponses(one, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := translate.ToResponses(two, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if a.PrefixSHA != b.PrefixSHA {
		t.Fatalf("stripped fields changed prefix: %s != %s", a.PrefixSHA, b.PrefixSHA)
	}
	wantOrder := []string{`"model"`, `"stream"`, `"instructions"`, `"input"`, `"tools"`, `"tool_choice"`, `"reasoning"`, `"prompt_cache_key"`, `"parallel_tool_calls"`, `"store"`, `"include"`}
	last := -1
	for _, keyName := range wantOrder {
		index := bytes.Index(a.Body, []byte(keyName))
		if index <= last {
			t.Fatalf("field %s out of order in %s", keyName, a.Body)
		}
		last = index
	}
	text := string(a.Body)
	for _, forbidden := range []string{"temperature", "top_p", "max_tokens", "stop_sequences", "cache_control", "previous_response_id", "prompt_cache_options", "metadata"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("forbidden field %q in body", forbidden)
		}
	}
	for _, required := range []string{`"model":"gpt-5.5"`, `"stream":true`, `"instructions":"alpha\nbeta"`, `"prompt_cache_key":"session-1"`, `"parallel_tool_calls":true`, `"store":false`, `"include":["reasoning.encrypted_content"]`, `"summary":"auto"`, `"image_url":"https://example.invalid/a.png"`, `data:image/png;base64,YWJj`} {
		if !strings.Contains(text, required) {
			t.Fatalf("missing %s in body %s", required, text)
		}
	}
	if a.SessionID != "session-1" || a.ToolNames.Restore("tool_one") != "tool.one" {
		t.Fatalf("translation metadata mismatch: %#v", a)
	}
}

func TestTranslateRequestToolsResultsChoicesAndCollisions(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{
  "model":"gpt", "messages":[
    {"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"call-1","name":"a.b","input":{"z":2,"a":1}},{"type":"tool_use","id":"call-2","name":"a@b","input":{}}]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":{"z":2,"a":1}},{"type":"text","text":"after"}]}
  ],
  "tools":[{"name":"a.b","input_schema":{"type":"object"}},{"name":"a@b","input_schema":{"type":"object"}}],
  "tool_choice":{"type":"tool","name":"a@b"}
}`, "")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", KeyID: "client", ResolvedModel: "gpt-5.6-luna"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	body := string(translated.Body)
	for _, required := range []string{`"name":"a_b"`, `"name":"a_b_2"`, `"call_id":"call-1"`, `"type":"function_call_output"`, `"output":"{\"a\":1,\"z\":2}"`, `"tool_choice":{"type":"function","name":"a_b_2"}`} {
		if !strings.Contains(body, required) {
			t.Fatalf("missing %s in %s", required, body)
		}
	}
	if translated.ToolNames.Restore("a_b") != "a.b" || translated.ToolNames.Restore("a_b_2") != "a@b" {
		t.Fatalf("reverse names incorrect: %#v", translated.ToolNames)
	}
	if translated.SessionID == "" || translated.SessionID != translated.PromptCacheKey {
		t.Fatalf("fallback cache/session mismatch: %#v", translated)
	}
	if strings.Contains(translated.PromptCacheKey, "pro") || strings.Contains(translated.PromptCacheKey, "client") {
		t.Fatalf("fallback leaked identity: %q", translated.PromptCacheKey)
	}
}

func TestTranslateRequestPreservesRequiredEmptyTextField(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{
  "model":"gpt",
  "messages":[
    {"role":"assistant","content":[{"type":"text","text":""}]},
    {"role":"user","content":[{"type":"text","text":""}]}
  ]
}`, "s")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.6-sol"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	body := string(translated.Body)
	for _, required := range []string{`"type":"output_text","text":""`, `"type":"input_text","text":""`} {
		if !strings.Contains(body, required) {
			t.Fatalf("missing required empty text field %s in %s", required, body)
		}
	}
}

func TestTranslateRequestDoesNotForceAnthropicToolSchemasIntoStrictMode(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{
  "model":"gpt",
  "messages":[{"role":"user","content":"read"}],
  "tools":[{"name":"Read","input_schema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"file_path":{"type":"string"},"offset":{"type":"integer"}},"required":["file_path"]}}]
}`, "s")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.5"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Tools []struct {
			Name   string `json:"name"`
			Strict *bool  `json:"strict"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(translated.Body, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Tools) != 1 || wire.Tools[0].Name != "Read" || wire.Tools[0].Strict == nil || *wire.Tools[0].Strict {
		t.Fatalf("tools=%#v body=%s", wire.Tools, translated.Body)
	}
}

func TestTranslateRequestLiteAndToolChoiceVariants(t *testing.T) {
	store, key := newContinuity(t)
	for _, test := range []struct {
		choice string
		want   string
	}{
		{`{"type":"auto"}`, `"tool_choice":"auto"`},
		{`{"type":"none"}`, `"tool_choice":"none"`},
		{`{"type":"any"}`, `"tool_choice":"required"`},
		{`{"type":"future"}`, `"tool_choice":"auto"`},
	} {
		request := parseRequest(t, `{"model":"gpt","messages":[],"tool_choice":`+test.choice+`}`, "s")
		translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.6-luna", Model: canonical.ModelMetadata{ResponsesLite: true}}, store, key)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(translated.Body), test.want) || !strings.Contains(string(translated.Body), `"parallel_tool_calls":false`) {
			t.Fatalf("unexpected body %s", translated.Body)
		}
	}
}

func TestTranslateRequestHonorsAnthropicDisableParallelToolUseOnFullModel(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{"model":"gpt","messages":[],"tools":[{"name":"probe","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`, "s")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{
		Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.5",
	}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(translated.Body), `"parallel_tool_calls":false`) {
		t.Fatalf("disable_parallel_tool_use was not preserved upstream: %s", translated.Body)
	}
}

func TestTranslateRequestContinuityIsSubscriptionBoundAndPrefixUsesCiphertextNotHMAC(t *testing.T) {
	store, key := newContinuity(t)
	ciphertext := []byte("synthetic-ciphertext")
	signature, stored := store.Store("pro", ciphertext, key)
	if !stored {
		t.Fatal("continuity was not stored")
	}
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"`+signature+`"}]},{"role":"user","content":"again"}]}`, "s")
	ctx := canonical.PipelineContext{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.5"}
	withBlob, err := translate.ToResponses(request, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(withBlob.Body, ciphertext) || bytes.Contains(withBlob.Body, []byte(signature)) {
		t.Fatalf("wrong continuity exposure: %s", withBlob.Body)
	}

	withoutSignature := request
	withoutSignature.Messages[0].Parts[0].Signature = ""
	plain, err := translate.ToResponses(withoutSignature, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if withBlob.PrefixSHA == plain.PrefixSHA {
		t.Fatal("ciphertext did not change model-visible prefix")
	}

	for _, other := range []canonical.PipelineContext{
		{Subscription: "enterprise", SessionID: "s", ResolvedModel: "gpt-5.5"},
		{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.5", DropContinuity: true},
	} {
		translated, err := translate.ToResponses(request, other, store, key)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(translated.Body, ciphertext) || bytes.Contains(translated.Body, []byte(`"type":"reasoning"`)) {
			t.Fatalf("continuity crossed boundary: %s", translated.Body)
		}
		if !reflect.DeepEqual(translated.Diagnostics, []string{translate.ThinkingContinuityMissDiagnostic}) {
			t.Fatalf("continuity diagnostics = %#v", translated.Diagnostics)
		}
	}

	tampered := request
	tampered.Messages[0].Parts[0].Signature = strings.Repeat("0", 64)
	translated, err := translate.ToResponses(tampered, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(translated.Body, ciphertext) {
		t.Fatal("tampered signature restored continuity")
	}
	if !reflect.DeepEqual(translated.Diagnostics, []string{translate.ThinkingContinuityMissDiagnostic}) {
		t.Fatalf("tampered continuity diagnostics = %#v", translated.Diagnostics)
	}

	changedEffort := request
	changedEffort.Effort = canonical.EffortLow
	changed, err := translate.ToResponses(changedEffort, ctx, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if changed.PrefixSHA == withBlob.PrefixSHA {
		t.Fatal("effort did not change prefix")
	}
}

func TestTranslateRequestPreservesRequiredEmptyReasoningSummary(t *testing.T) {
	store, key := newContinuity(t)
	signature, stored := store.Store("pro", []byte("synthetic-ciphertext"), key)
	if !stored {
		t.Fatal("continuity was not stored")
	}
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+signature+`"}]},{"role":"user","content":"again"}]}`, "s")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s", ResolvedModel: "gpt-5.6-sol"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(translated.Body), `"type":"reasoning","encrypted_content":"synthetic-ciphertext","summary":[]`) {
		t.Fatalf("required empty reasoning summary was omitted: %s", translated.Body)
	}
}

func TestMintSignatureFormula(t *testing.T) {
	key := bytes.Repeat([]byte{4}, 32)
	ciphertext := []byte("blob")
	inner := sha256.Sum256(ciphertext)
	wantPayload := "pro:" + hex.EncodeToString(inner[:])
	want := translate.HMACSHA256Hex(key, []byte(wantPayload))
	if got := translate.MintSignature("pro", ciphertext, key); got != want {
		t.Fatalf("signature=%q, want %q", got, want)
	}
}

func TestTranslatePreservesHistoricalToolCallsWhenDefinitionsChange(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{
  "model":"gpt",
  "messages":[
    {"role":"assistant","content":[{"type":"tool_use","id":"retired-call","name":"team.task","input":{"state":"done"}}]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"retired-call","content":"completed"}]},
    {"role":"user","content":"Summarize the conversation for compaction."}
  ],
  "tools":[{"name":"team@task","input_schema":{"type":"object"}}]
}`, "compact-session")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "enterprise", SessionID: "compact-session", ResolvedModel: "gpt-5.6-terra"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	body := string(translated.Body)
	for _, required := range []string{`"type":"function_call","call_id":"retired-call","name":"team_task_2"`, `"type":"function_call_output","call_id":"retired-call","output":"completed"`, `"tools":[{"type":"function","name":"team_task"`} {
		if !strings.Contains(body, required) {
			t.Fatalf("historical tool translation missing %s: %s", required, body)
		}
	}
	if strings.Contains(body, `"name":"team_task_2","parameters":`) {
		t.Fatalf("retired tool was reintroduced as callable: %s", body)
	}
	if original, callable := translated.ToolNames.Resolve("team_task"); !callable || original != "team@task" {
		t.Fatalf("current collision mapping=%q callable=%t", original, callable)
	}
	if _, callable := translated.ToolNames.Resolve("team_task_2"); callable {
		t.Fatal("retired historical tool became callable in response translation")
	}
}

func TestTranslateRejectsUnknownNamedToolChoice(t *testing.T) {
	store, key := newContinuity(t)
	body := `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"old","name":"missing","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"old","content":"done"}]}],"tools":[{"name":"x","input_schema":{}}],"tool_choice":{"type":"tool","name":"missing"}}`
	request := parseRequest(t, body, "s")
	if _, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key); err == nil {
		t.Fatalf("accepted unknown named tool choice: %s", body)
	}
}

func TestTranslatedBodyIsValidDeterministicJSON(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"user","content":"hello"}]}`, "s")
	a, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(a.Body) || !bytes.Equal(a.Body, b.Body) {
		t.Fatalf("non-deterministic body: %s / %s", a.Body, b.Body)
	}
}

func TestTranslationFormattingDoesNotExposeContinuity(t *testing.T) {
	store, key := newContinuity(t)
	signature, _ := store.Store("pro", []byte("format-secret-ciphertext"), key)
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"`+signature+`"}]}]}`, "s")
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(translated.String(), "format-secret-ciphertext") || strings.Contains(translated.GoString(), "format-secret-ciphertext") {
		t.Fatal("translation formatting exposed request body")
	}
	encoded, err := json.Marshal(translated)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "format-secret-ciphertext") || string(encoded) != `"[REDACTED_TRANSLATION]"` {
		t.Fatalf("translation JSON exposed request body: %s", encoded)
	}
}

// functionOutputs decodes the translated body's function_call_output items by
// call ID, keeping each output's raw JSON so a string and a content array can
// be told apart.
func functionOutputs(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var decoded struct {
		Input []struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	outputs := make(map[string]json.RawMessage)
	for _, item := range decoded.Input {
		if item.Type == "function_call_output" {
			outputs[item.CallID] = item.Output
		}
	}
	return outputs
}

func toolResultRequest(t *testing.T, results ...string) canonical.Request {
	t.Helper()
	uses := make([]string, 0, len(results))
	for index := range results {
		uses = append(uses, `{"type":"tool_use","id":"c`+strconvItoa(index+1)+`","name":"t","input":{}}`)
	}
	return parseRequest(t, `{"model":"gpt","messages":[
  {"role":"assistant","content":[`+strings.Join(uses, ",")+`]},
  {"role":"user","content":[`+strings.Join(results, ",")+`]}
],"tools":[{"name":"t","input_schema":{"type":"object"}}]}`, "s")
}

func strconvItoa(value int) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// TestTranslateToolResultTextIsPlainAndImagesAreInputImages pins F-105 on the
// Codex wire. Before the fix the MCP html_snippet result (one text block of 21
// characters, `<div class="lv">&amp;`) reached Codex as the 65-character JSON
// text `[{"text":"\u003cdiv class=\"lv\"\u003e\u0026amp;","type":"text"}]`, and a
// Read of a 52,548-byte PNG (70,064 base64 characters) reached it as ~70K
// characters of text: 65,510 input tokens instead of 18,110 live. Now text
// arrives verbatim, several text blocks are joined with "\n", and an image is
// an input_image item inside a function_call_output content array, which is
// the shape the Codex CLI itself sends for MCP and view_image results.
func TestTranslateToolResultTextIsPlainAndImagesAreInputImages(t *testing.T) {
	store, key := newContinuity(t)
	const html = "<div class=\"lv\">&amp;\n\ttab \\ 日"
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	request := toolResultRequest(t,
		`{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":`+quote(html)+`}]}`,
		`{"type":"tool_result","tool_use_id":"c2","content":[{"type":"text","text":"part-1"},{"type":"text","text":"part-2"},{"type":"text","text":"part-3"}]}`,
		`{"type":"tool_result","tool_use_id":"c3","content":[{"type":"text","text":"before <b>"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+png+`"}},{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}]}`,
		`{"type":"tool_result","tool_use_id":"c4","content":"plain & <raw>"}`,
		`{"type":"tool_result","tool_use_id":"c5","content":[]}`,
		`{"type":"tool_result","tool_use_id":"c6","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}`,
	)
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	outputs := functionOutputs(t, translated.Body)
	for callID, want := range map[string]string{"c1": html, "c2": "part-1\npart-2\npart-3", "c4": "plain & <raw>", "c5": "", "c6": canonical.OmittedToolResultDocument} {
		var got string
		if err := json.Unmarshal(outputs[callID], &got); err != nil || got != want {
			t.Fatalf("%s output=%s, want plain string %q", callID, outputs[callID], want)
		}
	}
	var items []map[string]string
	if err := json.Unmarshal(outputs["c3"], &items); err != nil {
		t.Fatalf("c3 output=%s is not a content array: %v", outputs["c3"], err)
	}
	want := []map[string]string{
		{"type": "input_text", "text": "before <b>"},
		{"type": "input_image", "image_url": "data:image/png;base64," + png},
		{"type": "input_image", "image_url": "https://example.invalid/a.png"},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("c3 items=%#v", items)
	}
	if strings.Contains(string(translated.Body), `\"type\":\"text\"`) || strings.Contains(string(translated.Body), `\\u003c`) {
		t.Fatalf("a JSON envelope or doubly escaped text leaked into an output: %s", translated.Body)
	}
}

// TestTranslateToolResultErrorAndImageBounds pins how is_error and the image
// bounds reach Codex. Responses has no error flag on function_call_output, so
// an is_error result starts with one fixed marker line: the MCP error_tool
// result "LV-ERR-77: simulated failure" becomes
// "[tool_result is_error=true]\nLV-ERR-77: simulated failure" (before the fix
// the flag was dropped and only the text said so). An image Codex could reject
// is never forwarded as an image: one upstream 400 would fail every later turn
// of the conversation because history is replayed each request. So only
// base64 PNG/JPEG/GIF/WebP with well-formed padded standard base64, and
// http(s) URLs, become input_image; anything else becomes a short placeholder
// text instead of its base64 (a 600 KB BMP would otherwise add ~800K
// characters of text to every later request).
func TestTranslateToolResultErrorAndImageBounds(t *testing.T) {
	store, key := newContinuity(t)
	const png = "iVBORw0KGgo="
	request := toolResultRequest(t,
		`{"type":"tool_result","tool_use_id":"c1","content":"LV-ERR-77: simulated failure","is_error":true}`,
		`{"type":"tool_result","tool_use_id":"c2","content":[],"is_error":true}`,
		`{"type":"tool_result","tool_use_id":"c3","is_error":true,"content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"`+png+`"}}]}`,
		`{"type":"tool_result","tool_use_id":"c4","content":[{"type":"image","source":{"type":"base64","media_type":"image/bmp","data":"`+png+`"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"not base64!"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo"}},{"type":"image","source":{"type":"url","url":"file:///etc/passwd"}}]}`,
		`{"type":"tool_result","tool_use_id":"c5","content":[{"type":"image","source":{"type":"base64","media_type":"image/webp","data":"`+png+`"}},{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"`+png+`"}},{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"`+png+`"}}]}`,
	)
	translated, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	outputs := functionOutputs(t, translated.Body)
	const marker = "[tool_result is_error=true]"
	const omitted = "[image omitted: only PNG, JPEG, GIF, or WebP base64 images and http(s) URLs can be forwarded]"
	for callID, want := range map[string]string{
		"c1": marker + "\nLV-ERR-77: simulated failure",
		"c2": marker,
		"c4": omitted + "\n" + omitted + "\n" + omitted + "\n" + omitted,
	} {
		var got string
		if err := json.Unmarshal(outputs[callID], &got); err != nil || got != want {
			t.Fatalf("%s output=%s, want plain string %q", callID, outputs[callID], want)
		}
	}
	for callID, want := range map[string][]map[string]string{
		"c3": {{"type": "input_text", "text": marker}, {"type": "input_image", "image_url": "data:image/jpeg;base64," + png}},
		"c5": {
			{"type": "input_image", "image_url": "data:image/webp;base64," + png},
			{"type": "input_image", "image_url": "data:image/gif;base64," + png},
			{"type": "input_text", "text": omitted},
		},
	} {
		var items []map[string]string
		if err := json.Unmarshal(outputs[callID], &items); err != nil || !reflect.DeepEqual(items, want) {
			t.Fatalf("%s output=%s, want %#v", callID, outputs[callID], want)
		}
	}
}

func quote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// TestTranslateDisabledThinkingUsesLowestEffortAndNoThinkingBlock pins F-102.
// Live before the fix, `thinking:{"type":"disabled"}` on sol-normal sent no
// reasoning field, so Sol reasoned at its own default (11 reasoning tokens
// against 12 for adaptive) and, because the request still asked for a summary
// and for reasoning.encrypted_content, the reply carried a thinking block
// (empty text, cdxp1 signature) the client had disabled. Now the request asks
// for the lowest effort the target model publishes (Sol's catalogue lists
// low..ultra, so "low"; a model listing "none" gets "none"), requests no
// summary, and includes no encrypted reasoning: the response has nothing to
// turn into a thinking block. An explicit output_config effort still sets the
// level. Without a published effort list the reasoning field stays omitted.
func TestTranslateDisabledThinkingUsesLowestEffortAndNoThinkingBlock(t *testing.T) {
	store, key := newContinuity(t)
	for _, test := range []struct {
		name    string
		body    string
		efforts []string
		want    string
	}{
		{"lowest published", `{"thinking":{"type":"disabled"}}`, []string{"low", "medium", "high", "xhigh", "max", "ultra"}, `"reasoning":{"effort":"low"},`},
		{"order independent", `{"thinking":{"type":"disabled"}}`, []string{"high", "minimal", "low"}, `"reasoning":{"effort":"minimal"},`},
		{"none when published", `{"thinking":{"type":"disabled"}}`, []string{"medium", "none"}, `"reasoning":{"effort":"none"},`},
		{"unknown list omits reasoning", `{"thinking":{"type":"disabled"}}`, nil, `"tool_choice":"auto","prompt_cache_key"`},
		{"explicit effort kept", `{"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, []string{"low", "high"}, `"reasoning":{"effort":"high"},`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := parseRequest(t, `{"model":"gpt","messages":[],`+strings.TrimPrefix(test.body, "{"), "s")
			context := canonical.PipelineContext{Subscription: "pro", SessionID: "s", Model: canonical.ModelMetadata{ReasoningEfforts: test.efforts}}
			translated, err := translate.ToResponses(request, context, store, key)
			if err != nil {
				t.Fatal(err)
			}
			body := string(translated.Body)
			if !strings.Contains(body, test.want) || !strings.HasSuffix(body, `"include":[]}`) || strings.Contains(body, "summary") || strings.Contains(body, "encrypted_content") {
				t.Fatalf("body=%s want %s, no summary, include []", body, test.want)
			}
		})
	}
	// Every other thinking form keeps its mapping and its thinking block.
	for _, body := range []string{
		`{"model":"gpt","messages":[],"thinking":{"type":"adaptive"}}`,
		`{"model":"gpt","messages":[],"output_config":{"effort":"low"}}`,
	} {
		translated, err := translate.ToResponses(parseRequest(t, body, "s"), canonical.PipelineContext{Subscription: "pro", SessionID: "s", Model: canonical.ModelMetadata{ReasoningEfforts: []string{"low", "medium"}}}, store, key)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(translated.Body), `"summary":"auto"},`) || !strings.HasSuffix(string(translated.Body), `"include":["reasoning.encrypted_content"]}`) {
			t.Fatalf("non-disabled mapping changed: %s", translated.Body)
		}
	}
}

// TestTranslateToolResultImageNeedsImageCapableTarget pins R2-6. A target whose
// catalogue entry lacks image input (input_modalities ["text"]) would answer
// 400 to every later turn that replays a Read of a PNG as input_image, until
// compaction dropped it. Such a target gets a one-line note instead; text items
// and every other target keep the F-105 behaviour (a metadata zero value means
// "unknown", which forwards the image as before).
func TestTranslateToolResultImageNeedsImageCapableTarget(t *testing.T) {
	store, key := newContinuity(t)
	request := toolResultRequest(t,
		`{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"chart"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}`,
	)
	textOnly := canonical.PipelineContext{Subscription: "pro", SessionID: "s", Model: canonical.ModelMetadata{ImageInputUnsupported: true}}
	translated, err := translate.ToResponses(request, textOnly, store, key)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := json.Unmarshal(functionOutputs(t, translated.Body)["c1"], &got); err != nil || got != "chart\n"+translate.OmittedToolResultImageForTextModel {
		t.Fatalf("text-only target output=%s err=%v", functionOutputs(t, translated.Body)["c1"], err)
	}
	if strings.Contains(string(translated.Body), "input_image") || strings.Contains(string(translated.Body), "iVBORw0KGgo") {
		t.Fatalf("image reached a text-only target: %s", translated.Body)
	}
	unknown, err := translate.ToResponses(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unknown.Body), `"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="`) {
		t.Fatalf("image-capable/unknown target lost the image: %s", unknown.Body)
	}
}
