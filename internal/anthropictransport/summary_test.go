package anthropictransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

type headerView struct{ h http.Header }

func (v headerView) Apply(out http.Header) error {
	for k, vv := range v.h {
		out[k] = append([]string(nil), vv...)
	}
	return nil
}

const validSummaryDoc = `{"version":1,"objective":"ship","established_facts":[],"decisions":[],"constraints":[],"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`

const summaryConversation = `{"model":"gpt","stream":true,"tools":[{"name":"t","input_schema":{}}],"messages":[` +
	`{"role":"user","content":"hello"},` +
	`{"role":"assistant","content":[{"type":"thinking","thinking":"boundary-secret","signature":"sig"},{"type":"text","text":"answer"}]},` +
	`{"role":"user","content":"next"}]}`

func summaryInput(conversation string, bridge []byte) transition.SummaryInput {
	return transition.SummaryInput{
		Source: provider.Binding{Provider: provider.KindAnthropic, RequestedModel: "claude-src", ActualModel: "claude-src",
			AccountRoute: provider.RouteActiveOAuth},
		ParentRequestID: "req_parent",
		Conversation:    &testBody{b: []byte(conversation)},
		PriorBridge:     bridge,
		NativeHeaders: headerView{h: pairsHeader([][2]string{
			{"Authorization", "Bearer oauth"}, {"X-Api-Key", "cdx_" + strings.Repeat("B", 32)},
			{"Anthropic-Beta", "b1"}, {"Anthropic-Beta", "b2"}, {"Anthropic-Version", "2023-06-01"},
			{"Accept", "text/event-stream"}, {"X-Claude-Code-Session-Id", "s"}, {"X-Codex-Proxy-Key", "cdx_x"},
			{"User-Agent", "claude-cli/2"}, {"Cookie", "c=1"},
		})},
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 1 << 16, MaxContentBytes: 1 << 15,
	}
}

func summaryReply(texts ...string) string {
	blocks := []string{`{"type":"thinking","thinking":"hidden-reasoning","signature":"s"}`}
	for _, text := range texts {
		encoded, _ := json.Marshal(text)
		blocks = append(blocks, `{"type":"text","text":`+string(encoded)+`}`)
	}
	return `{"id":"msg","type":"message","role":"assistant","model":"claude-src","content":[` + strings.Join(blocks, ",") +
		`],"stop_reason":"end_turn","usage":{"input_tokens":40,"output_tokens":12}}`
}

func expectedSummaryRequest(t *testing.T, in transition.SummaryInput) []byte {
	t.Helper()
	b, err := transition.NewBuilder(in.MaxRequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	state := transition.BridgeNone
	if len(in.PriorBridge) > 0 {
		state = transition.BridgeActive
	}
	model, _ := json.Marshal(in.Source.ActualModel)
	format := ""
	if in.Source.ActualModel != "claude-src" && in.Source.ActualModel != "claude-sonnet-4-5" && in.Source.ActualModel != "claude-opus-4-7" {
		format = `,"output_config":` + summarySchemaFormat
	}
	if err := b.Append([]byte(`{"model":` + string(model) + `,"max_tokens":8192,"stream":false` + format + `,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":` + string(summaryInstructionJSON) + `}],"messages":`)); err != nil {
		t.Fatal(err)
	}
	if err := transition.ProjectSourceSummary(context.Background(), transition.SourceSummaryInput{
		Source: provider.KindAnthropic, Format: transition.SummaryFormatAnthropic, Conversation: in.Conversation,
		Bridge: in.PriorBridge, BridgeState: state, Legacy: transition.LegacyDecisionRejectAmbiguous,
		RequestTurn: SummaryRequestTurn,
	}, new(transition.Scratch), b); err != nil {
		t.Fatal(err)
	}
	return append(append([]byte(nil), b.Bytes()...), '}')
}

func TestSummaryAnthropicExactRequestHeadersAndExtraction(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	var gotPath string
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader, gotPath = r.Header.Clone(), r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_sum")
		half := len(validSummaryDoc) / 2
		_, _ = io.WriteString(w, summaryReply("```json\n"+validSummaryDoc[:half], validSummaryDoc[half:]+"\n```"))
	})
	pool := newTestPool(1)
	gen := NewSummaryGenerator(testClient(t, testOptions(), up), pool)
	in := summaryInput(summaryConversation, []byte("prior bridge text"))
	res, err := gen.Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if want := "```json\n" + validSummaryDoc + "\n```"; string(res.Body) != want {
		t.Fatalf("body = %q", res.Body)
	}
	if res.Usage == nil || res.Usage.Input != 40 || res.Usage.Output != 12 || res.Usage.Status != 200 || res.Usage.UpstreamRequestID != "req_sum" {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if want := expectedSummaryRequest(t, in); !bytes.Equal(gotBody, want) {
		t.Fatalf("request body\n got %s\nwant %s", gotBody, want)
	}
	for _, forbidden := range []string{"boundary-secret", `"tools"`, `"stream":true`, "hidden-reasoning", `"model":"gpt"`} {
		if bytes.Contains(gotBody, []byte(forbidden)) {
			t.Fatalf("request contains %q: %s", forbidden, gotBody)
		}
	}
	for _, required := range []string{`"stream":false`, "prior bridge text", `"model":"claude-src"`, "Do not answer"} {
		if !bytes.Contains(gotBody, []byte(required)) {
			t.Fatalf("request lacks %q: %s", required, gotBody)
		}
	}
	if gotPath != "/v1/messages" {
		t.Fatalf("path = %q", gotPath)
	}
	delete(gotHeader, "Content-Length")
	want := http.Header{
		"Authorization": {"Bearer oauth"}, "Anthropic-Beta": {"b1", "b2"}, "Anthropic-Version": {"2023-06-01"},
		"User-Agent": {"claude-cli/2"}, "Content-Type": {"application/json"}, "Accept": {"application/json"},
		"Accept-Encoding": {"identity"},
	}
	if len(gotHeader) != len(want) {
		t.Fatalf("headers = %v", gotHeader)
	}
	for k, v := range want {
		if strings.Join(gotHeader[k], "|") != strings.Join(v, "|") {
			t.Fatalf("header %s = %v (all %v)", k, gotHeader[k], gotHeader)
		}
	}
	if inUse, acquired, released := pool.counts(); inUse != 0 || acquired != 1 || released != 1 {
		t.Fatalf("pool = %d/%d/%d", inUse, acquired, released)
	}
}

func TestSummaryAnthropicEnvelopeRejectionsKeepUsage(t *testing.T) {
	usage := `,"usage":{"input_tokens":3,"output_tokens":4}`
	doc, _ := json.Marshal(validSummaryDoc)
	cases := []struct {
		name, reply string
		status      int
		wantUsage   bool
	}{
		{"tool use", `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"tool_use","id":"t","name":"x","input":{}}]` + usage + `}`, 200, true},
		{"refusal stop", `{"type":"message","role":"assistant","stop_reason":"refusal","content":[{"type":"text","text":` + string(doc) + `}]` + usage + `}`, 200, true},
		{"max tokens", `{"type":"message","role":"assistant","stop_reason":"max_tokens","content":[{"type":"text","text":` + string(doc) + `}]` + usage + `}`, 200, true},
		{"user role", `{"type":"message","role":"user","stop_reason":"end_turn","content":[{"type":"text","text":` + string(doc) + `}]` + usage + `}`, 200, true},
		{"duplicate type", `{"type":"message","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":` + string(doc) + `}]` + usage + `}`, 200, true},
		{"unknown block", `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"image","source":{}}]` + usage + `}`, 200, true},
		{"only thinking", `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"x"}]` + usage + `}`, 200, true},
		{"invalid schema", `{"type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"not json"}]` + usage + `}`, 200, true},
		{"upstream error", `{"type":"error","error":{"type":"overloaded_error","message":"x"}}`, 529, false},
	}
	for _, tc := range cases {
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.reply)
		})
		res, err := NewSummaryGenerator(testClient(t, testOptions(), up), newTestPool(1)).Generate(context.Background(), summaryInput(summaryConversation, nil))
		if err == nil || res.Body != nil {
			t.Fatalf("%s: accepted: %q", tc.name, res.Body)
		}
		if (res.Usage != nil) != tc.wantUsage || !res.Valid() {
			t.Fatalf("%s: usage = %+v", tc.name, res.Usage)
		}
	}
}

func TestSummaryAnthropicBoundsCapacityAndCancellation(t *testing.T) {
	var hits atomic.Int32
	big := strings.Repeat("x", 2000)
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body) // lets the server observe the client going away
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Anthropic-Beta") {
		case "big-response":
			_, _ = io.WriteString(w, summaryReply(strings.Repeat(big, 40)))
		case "big-content":
			_, _ = io.WriteString(w, summaryReply(big, big))
		case "gzip":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, summaryReply(validSummaryDoc))
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	})
	c := testClient(t, testOptions(), up)
	run := func(beta string, mutate func(*transition.SummaryInput), ctx context.Context, pool *testPool) (transition.SummaryResult, error) {
		in := summaryInput(summaryConversation, nil)
		in.NativeHeaders = headerView{h: pairsHeader([][2]string{{"Anthropic-Beta", beta}})}
		if mutate != nil {
			mutate(&in)
		}
		return NewSummaryGenerator(c, pool).Generate(ctx, in)
	}
	pool := newTestPool(1)
	if res, err := run("big-response", func(in *transition.SummaryInput) { in.MaxResponseBytes, in.MaxContentBytes = 4096, 1024 }, context.Background(), pool); err == nil || res.Usage != nil {
		t.Fatalf("response overflow: %v %+v", err, res.Usage)
	}
	if res, err := run("big-content", func(in *transition.SummaryInput) { in.MaxContentBytes = 3000 }, context.Background(), pool); err == nil || res.Body != nil || res.Usage == nil {
		t.Fatalf("content overflow: %v %+v", err, res)
	}
	if res, err := run("gzip", nil, context.Background(), pool); err == nil || res.Usage != nil {
		t.Fatalf("encoded response: %v %+v", err, res)
	}
	before := hits.Load()
	if _, err := run("x", func(in *transition.SummaryInput) { in.MaxRequestBytes = 64 }, context.Background(), pool); !errors.Is(err, ErrSummaryRequest) || hits.Load() != before {
		t.Fatalf("request overflow: %v hits=%d", err, hits.Load()-before)
	}
	if _, err := run("x", nil, context.Background(), newTestPool(0)); !errors.Is(err, ErrSummaryCapacity) || hits.Load() != before {
		t.Fatalf("exhausted pool: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := run("slow", nil, ctx, pool); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if inUse, acquired, released := pool.counts(); inUse != 0 || acquired != released {
		t.Fatalf("pool leaked: %d/%d/%d", inUse, acquired, released)
	}
	// A Codex source or a missing header view is rejected before capacity.
	in := summaryInput(summaryConversation, nil)
	in.Source = provider.Binding{Provider: provider.KindOpenAI, RequestedModel: "gpt", ActualModel: "gpt-5.5", AccountRoute: provider.RoutePro, Subscription: "pro"}
	in.NativeHeaders = nil
	if _, err := NewSummaryGenerator(c, pool).Generate(context.Background(), in); !errors.Is(err, ErrSummaryInput) {
		t.Fatalf("codex source: %v", err)
	}
}

func TestSummaryAppendJSONStringDecodesEscapesWithinBound(t *testing.T) {
	raw := `a\"b\\c\/d\n\té😀\ud800x`
	out, ok := appendJSONString(make([]byte, 0, 64), []byte(raw), true, 64)
	if !ok || string(out) != "a\"b\\c/d\n\té😀�x" {
		t.Fatalf("decoded %q %v", out, ok)
	}
	if _, ok := appendJSONString(make([]byte, 0, 4), []byte(`abcde`), false, 4); ok {
		t.Fatal("bound not enforced")
	}
}

// earlyReplyTransport answers before reading the request body and keeps
// the body, as net/http may: the RoundTripper contract lets the transport
// read or close it after RoundTrip returns (an early 401/413/429).
type earlyReplyTransport struct{ body io.ReadCloser }

func (t *earlyReplyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.body = req.Body
	return &http.Response{
		StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"request_too_large","message":"too large"}}`)),
		ContentLength: -1, Request: req,
	}, nil
}

// Generate zeroes its encoded request builder when it returns. A transport
// read after an early reply must then fail rather than copy bytes being
// cleared: the body is revoked before the builder is zeroed. It used to be a
// plain reader over the builder, so the late read returned zeroed request
// bytes (a data race that -race cannot flag, because clear() is not
// instrumented).
func TestSummaryAnthropicRevokesRequestBodyBeforeZeroing(t *testing.T) {
	transport := &earlyReplyTransport{}
	client, err := newClient("https://api.anthropic.com", transport, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewSummaryGenerator(client, newTestPool(1)).Generate(context.Background(), summaryInput(summaryConversation, nil))
	if !errors.Is(err, ErrSummaryStatus) || transport.body == nil {
		t.Fatalf("early 413: err=%v body captured=%v", err, transport.body != nil)
	}
	if n, rerr := transport.body.Read(make([]byte, 64)); n != 0 || rerr == nil {
		t.Fatalf("request body still readable after Generate returned: n=%d err=%v", n, rerr)
	}
}

// A transport panic during a summary still releases the native slot the
// generator took from the pool shared with inference, count, and detail; a
// release that ran only on normal return would leak one slot per panic
// until every native call answered 429.
func TestSummaryAnthropicReleasesSlotOnPanic(t *testing.T) {
	client, err := newClient("http://127.0.0.1:9", panicTransport{}, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	pool := newTestPool(1)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the transport panic did not propagate")
			}
		}()
		_, _ = NewSummaryGenerator(client, pool).Generate(context.Background(), summaryInput(summaryConversation, nil))
	}()
	if inUse, acquired, released := pool.counts(); inUse != 0 || acquired != 1 || released != 1 {
		t.Fatalf("slot after panic: inUse=%d acquired=%d released=%d", inUse, acquired, released)
	}
}

// max_summary_content_bytes bounds the extracted text including a Markdown
// fence that ValidateSummary removes afterwards: validSummaryDoc is 203 bytes
// and "```json\n"+doc+"\n```" is 215, so a 215-byte bound accepts it and a
// 214-byte bound rejects it although the unfenced document would fit.
func TestSummaryAnthropicContentBoundCountsFence(t *testing.T) {
	fenced := "```json\n" + validSummaryDoc + "\n```"
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, summaryReply(fenced[:5], fenced[5:]))
	})
	c := testClient(t, testOptions(), up)
	pool := newTestPool(1)
	for _, tc := range []struct {
		max int
		ok  bool
	}{{len(fenced), true}, {len(fenced) - 1, false}} {
		in := summaryInput(summaryConversation, nil)
		in.MaxContentBytes = tc.max
		res, err := NewSummaryGenerator(c, pool).Generate(context.Background(), in)
		if tc.ok && (err != nil || string(res.Body) != fenced) {
			t.Fatalf("max=%d: err=%v body=%q, want the fenced summary", tc.max, err, res.Body)
		}
		if !tc.ok && (!errors.Is(err, ErrSummaryOutput) || res.Body != nil || res.Usage == nil) {
			t.Fatalf("max=%d: err=%v body=%q usage=%v, want summary_output_invalid with usage", tc.max, err, res.Body, res.Usage)
		}
	}
	if len(validSummaryDoc) >= len(fenced)-1 {
		t.Fatal("fixture: the unfenced document must fit the rejecting bound")
	}
}

// anthropicSystemRoleRule is the Messages API rule Anthropic enforced live
// (F-201/F-104): a role:"system" entry must directly precede an assistant
// message or end the array; the directive-only form (content [] with
// output_config) may appear anywhere.
func anthropicSystemRoleRule(body []byte) string {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return "invalid JSON"
	}
	for i, message := range request.Messages {
		if message.Role != "system" || string(message.Content) == "[]" || i == len(request.Messages)-1 || request.Messages[i+1].Role == "assistant" {
			continue
		}
		return fmt.Sprintf("messages.%d: role 'system' must precede an 'assistant' message or end the array", i)
	}
	return ""
}

// claudeCodeConversation has the Claude Code 2.1.318 message shape seen live:
// role:"system" entries after user turns, one with an extra output_config
// member, and a trailing one after the latest user turn. It satisfies
// anthropicSystemRoleRule, as Claude Code's own requests do.
const claudeCodeConversation = `{"model":"claude-haiku-5-5","stream":true,"tools":[{"name":"t","input_schema":{}}],"messages":[` +
	`{"role":"user","content":[{"type":"text","text":"Remember: build 4412."}]},` +
	`{"role":"system","content":"session notes","output_config":{"effort":"low"}},` +
	`{"role":"assistant","content":[{"type":"text","text":"NOTED"}]},` +
	`{"role":"user","content":"What is the build number? Reply with just the number."},` +
	`{"role":"system","content":[{"type":"text","text":"turn notes","cache_control":{"type":"ephemeral"}}]}]}`

// F-201/F-104 scenario, Claude -> Codex direction: a Haiku session asked
// "What is the build number I told you? Reply with just the number." switches
// to Codex. Live, the projector first rejected the conversation's role:
// "system" entries (reported as "provider"); keeping the role instead drew
// Anthropic's 400 above, since the bridge and request turn follow the
// trailing system entry; and with the instruction only in the system blocks,
// Haiku replied "4412" (4 output tokens), not a summary. Now the system
// entries travel as user-role data, the request ends with the fixed request
// turn, and a prose reply is classified as invalid output, not provider.
func TestSummaryAnthropicClaudeCodeConversationAndTruthfulErrors(t *testing.T) {
	run := func(bridge []byte, reply func(http.ResponseWriter)) (transition.SummaryResult, []byte, error) {
		t.Helper()
		var sent []byte
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			sent, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			if why := anthropicSystemRoleRule(sent); why != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+why+`"}}`)
				return
			}
			reply(w)
		})
		res, err := NewSummaryGenerator(testClient(t, testOptions(), up), newTestPool(1)).Generate(context.Background(), summaryInput(claudeCodeConversation, bridge))
		return res, sent, err
	}
	summary := func(w http.ResponseWriter) { _, _ = io.WriteString(w, summaryReply(validSummaryDoc)) }
	for _, bridge := range [][]byte{nil, []byte("prior bridge text")} {
		res, sent, err := run(bridge, summary)
		if err != nil || string(res.Body) != validSummaryDoc || res.Usage == nil {
			t.Fatalf("bridge %q: err=%v body=%q usage=%+v", bridge, err, res.Body, res.Usage)
		}
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(sent, &request)
		var roles []string
		for _, message := range request.Messages {
			roles = append(roles, message.Role)
		}
		want := "user,user,assistant,user,user,user"
		if bridge != nil {
			want += ",user"
		}
		last := request.Messages[len(request.Messages)-1]
		if strings.Join(roles, ",") != want || len(last.Content) != 1 || last.Content[0].Text != SummaryRequestTurn {
			t.Fatalf("bridge %q: roles = %v, last = %+v", bridge, roles, last)
		}
		if bytes.Contains(sent, []byte("output_config")) {
			t.Fatalf("request kept a non-content member: %s", sent)
		}
	}

	// A model that answers the latest question instead of summarizing.
	res, _, err := run(nil, func(w http.ResponseWriter) { _, _ = io.WriteString(w, summaryReply("Dana")) })
	if !errors.Is(err, transition.ErrSummarySchema) || res.Body != nil || res.Usage == nil {
		t.Fatalf("prose answer: err=%v body=%q usage=%+v, want %v with usage", err, res.Body, res.Usage, transition.ErrSummarySchema)
	}

	// The connection dropped mid-body: a transport failure, not invalid output.
	res, _, err = run(nil, func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "4096")
		_, _ = io.WriteString(w, `{"type":"message",`)
	})
	if !errors.Is(err, ErrSummaryTransport) || res.Body != nil || res.Usage != nil {
		t.Fatalf("truncated body: err=%v body=%q usage=%+v, want %v", err, res.Body, res.Usage, ErrSummaryTransport)
	}
}

// summarySchemaFormat is the structured-output format of the closed handoff
// schema (S122): every field required, no other field, version the constant
// 1, the others strings or arrays of strings. The byte bounds are not
// expressible there and stay with ValidateSummary.
const summarySchemaFormat = `{"format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false,` +
	`"required":["version","objective","established_facts","decisions","constraints","completed_work","relevant_identifiers","tool_and_artifact_state","unresolved_issues","next_actions"],` +
	`"properties":{"version":{"type":"integer","enum":[1]},"objective":{"type":"string"},` +
	`"established_facts":{"type":"array","items":{"type":"string"}},"decisions":{"type":"array","items":{"type":"string"}},` +
	`"constraints":{"type":"array","items":{"type":"string"}},"completed_work":{"type":"array","items":{"type":"string"}},` +
	`"relevant_identifiers":{"type":"array","items":{"type":"string"}},"tool_and_artifact_state":{"type":"array","items":{"type":"string"}},` +
	`"unresolved_issues":{"type":"array","items":{"type":"string"}},"next_actions":{"type":"array","items":{"type":"string"}}}}}}`

// F-108 (lane A, :11001): two Haiku-source summaries (claude-haiku-5-5,
// 200, 342 and 599 output tokens) were rejected by ValidateSummary as
// invalid_output, while Sonnet/Opus-source summaries on the same build
// passed. The text is never logged, so the exact deviation is unknown, and
// 8 further Haiku-source summaries of the same conversation shape generated
// on the debug instance. Prefill ("{") is not an option: current models,
// Haiku 5.5 included, answer an assistant prefill with 400. For a model with
// documented structured-output support the summary request now carries the
// closed schema as output_config.format, so the reply is one JSON object of
// exactly that shape (no fence, prose, missing, extra, null, or non-string
// field); any other model keeps the plain request.
func TestSummaryAnthropicStructuredOutputFormat(t *testing.T) {
	var got json.RawMessage
	var request struct {
		OutputConfig json.RawMessage `json:"output_config"`
	}
	for _, tc := range []struct {
		model string
		want  string
	}{
		{"claude-haiku-5-5", summarySchemaFormat},
		{"claude-sonnet-5-5", summarySchemaFormat},
		{"claude-opus-5-5", summarySchemaFormat},
		{"claude-fable-5-1", summarySchemaFormat},
		{"claude-opus-4-8", summarySchemaFormat},
		{"claude-haiku-4-5", summarySchemaFormat},
		{"claude-sonnet-4-5", ""},
		{"claude-opus-4-7", ""},
		{"claude-src", ""},
	} {
		var body []byte
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, summaryReply(validSummaryDoc))
		})
		in := summaryInput(summaryConversation, nil)
		in.Source.RequestedModel, in.Source.ActualModel = tc.model, tc.model
		res, err := NewSummaryGenerator(testClient(t, testOptions(), up), newTestPool(1)).Generate(context.Background(), in)
		if err != nil || string(res.Body) != validSummaryDoc {
			t.Fatalf("%s: err=%v body=%q", tc.model, err, res.Body)
		}
		request.OutputConfig = nil
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatalf("%s: request not JSON: %v", tc.model, err)
		}
		got = request.OutputConfig
		if string(got) != tc.want {
			t.Fatalf("%s: output_config = %s, want %s", tc.model, got, tc.want)
		}
		if want := expectedSummaryRequest(t, in); !bytes.Equal(body, want) {
			t.Fatalf("%s: request\n got %s\nwant %s", tc.model, body, want)
		}
	}
}
