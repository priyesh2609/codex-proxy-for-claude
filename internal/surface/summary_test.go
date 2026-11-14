package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/transition"
)

type recordingLimiter struct {
	delegate *meter.Limiter
	mu       sync.Mutex
	acquired []credentials.Subscription
	deny     bool
}

func (l *recordingLimiter) Available(subscription credentials.Subscription, limits meter.Limits) meter.Decision {
	return l.delegate.Available(subscription, limits)
}

func (l *recordingLimiter) Acquire(subscription credentials.Subscription, limits meter.Limits) (*meter.Lease, meter.Decision) {
	l.mu.Lock()
	l.acquired = append(l.acquired, subscription)
	deny := l.deny
	l.mu.Unlock()
	if deny {
		return nil, meter.Decision{RetryAfter: time.Second, Reason: meter.LimitSubscriptionConcurrency}
	}
	return l.delegate.Acquire(subscription, limits)
}

func (l *recordingLimiter) log() []credentials.Subscription {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]credentials.Subscription(nil), l.acquired...)
}

const codexSummaryDoc = `{"version":1,"objective":"ship","established_facts":["a"],"decisions":[],"constraints":[],"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`

const codexSummaryConversation = `{"model":"claude-x","stream":true,"tools":[{"name":"t","input_schema":{}}],"messages":[` +
	`{"role":"user","content":"hello"},` +
	`{"role":"assistant","content":[{"type":"thinking","thinking":"boundary-secret","signature":"sig"},{"type":"text","text":"answer"}]},` +
	`{"role":"user","content":"next"}]}`

func codexSummaryInput(subscription credentials.Subscription, bridge []byte) transition.SummaryInput {
	return transition.SummaryInput{
		Source: provider.Binding{Provider: provider.KindOpenAI, RequestedModel: "gpt", ActualModel: "gpt-5.5",
			AccountRoute: provider.AccountRoute(subscription), Subscription: subscription},
		ParentRequestID: "req_parent",
		Conversation:    &countingView{inner: staticView(codexSummaryConversation)},
		PriorBridge:     bridge,
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 1 << 16, MaxContentBytes: 1 << 15,
	}
}

func staticView(body string) provider.BodyView { return &readerBody{b: []byte(body)} }

type readerBody struct{ b []byte }

func (r *readerBody) Len() int          { return len(r.b) }
func (r *readerBody) Reader() io.Reader { return bytes.NewReader(r.b) }
func (r *readerBody) Clone() []byte     { return append([]byte(nil), r.b...) }

// summaryFrames streams each item of output as its own
// response.output_item.done event, as the Codex backend does, followed by a
// terminal event whose output array is empty (the backend never populates it).
func summaryFrames(output string, status string, usage string) []codex.Frame {
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(output), &items); err != nil {
		panic(err)
	}
	frames := make([]codex.Frame, 0, len(items)+1)
	for i, item := range items {
		frames = append(frames, codex.Frame{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":` + strconv.Itoa(i) + `,"item":` + string(item) + `}`)})
	}
	return append(frames, codex.Frame{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp","status":"` + status + `","output":[],"usage":` + usage + `}}`)})
}

func messageItem(texts ...string) string {
	parts := make([]string, 0, len(texts))
	for _, text := range texts {
		encoded, _ := json.Marshal(text)
		parts = append(parts, `{"type":"output_text","text":`+string(encoded)+`,"annotations":[]}`)
	}
	return `{"id":"m","type":"message","role":"assistant","status":"completed","content":[` + strings.Join(parts, ",") + `]}`
}

const reasoningItem = `{"id":"r","type":"reasoning","encrypted_content":"enc","summary":[{"type":"summary_text","text":"hidden-reasoning"}]}`
const summaryUsage = `{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":4}}`

type summaryFixture struct {
	handler *surface.Handler
	limiter *recordingLimiter
	mu      sync.Mutex
	bodies  map[credentials.Subscription][][]byte
	frames  func() []codex.Frame
	err     error
}

func newSummaryFixture(t *testing.T) *summaryFixture {
	t.Helper()
	f := &summaryFixture{limiter: &recordingLimiter{delegate: meter.NewLimiter(meter.LimiterOptions{})}, bodies: map[credentials.Subscription][][]byte{}}
	client := func(subscription credentials.Subscription) surface.StreamResponses {
		return func(ctx context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.bodies[subscription] = append(f.bodies[subscription], append([]byte(nil), request.Body...))
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if f.err != nil {
				return nil, f.err
			}
			return &sliceStream{frames: f.frames()}, nil
		}
	}
	clients := map[credentials.Subscription]surface.StreamResponses{credentials.Pro: client(credentials.Pro), credentials.Enterprise: client(credentials.Enterprise)}
	handler, _, _, _, _, _, _ := newSurfaceHandler(t, testConfig(), clients, f.limiter)
	f.handler = handler
	return f
}

func expectedCodexSummaryRequest(t *testing.T, in transition.SummaryInput) []byte {
	t.Helper()
	b, err := transition.NewBuilder(in.MaxRequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	instruction, _ := json.Marshal(surface.SummaryInstruction)
	if err := b.Append([]byte(`{"model":"gpt-5.5","stream":true,"instructions":` + string(instruction) + `,"input":`)); err != nil {
		t.Fatal(err)
	}
	state := transition.BridgeNone
	if len(in.PriorBridge) > 0 {
		state = transition.BridgeActive
	}
	if err := transition.ProjectSourceSummary(context.Background(), transition.SourceSummaryInput{
		Source: provider.KindOpenAI, Format: transition.SummaryFormatCodexResponses, Conversation: in.Conversation,
		Bridge: in.PriorBridge, BridgeState: state, RequestTurn: surface.SummaryRequestTurn,
	}, new(transition.Scratch), b); err != nil {
		t.Fatal(err)
	}
	return append(append([]byte(nil), b.Bytes()...), []byte(`,"tool_choice":"none","parallel_tool_calls":false,"store":false,"include":[]}`)...)
}

func TestCodexSummaryExactRequestHardPinAndExtraction(t *testing.T) {
	f := newSummaryFixture(t)
	half := len(codexSummaryDoc) / 2
	f.frames = func() []codex.Frame {
		return summaryFrames(`[`+reasoningItem+`,`+messageItem(codexSummaryDoc[:half], codexSummaryDoc[half:])+`,`+reasoningItem+`]`, "completed", summaryUsage)
	}
	in := codexSummaryInput(credentials.Enterprise, []byte("prior bridge text"))
	res, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if string(res.Body) != codexSummaryDoc {
		t.Fatalf("body = %q", res.Body)
	}
	if res.Usage == nil || res.Usage.Input != 50 || res.Usage.CacheRead != 10 || res.Usage.Output != 9 || res.Usage.Reasoning != 4 || res.Usage.Status != 200 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if len(f.bodies[credentials.Pro]) != 0 || len(f.bodies[credentials.Enterprise]) != 1 {
		t.Fatalf("summary crossed subscriptions: %d/%d", len(f.bodies[credentials.Pro]), len(f.bodies[credentials.Enterprise]))
	}
	got := f.bodies[credentials.Enterprise][0]
	if want := expectedCodexSummaryRequest(t, in); !bytes.Equal(got, want) {
		t.Fatalf("request\n got %s\nwant %s", got, want)
	}
	for _, forbidden := range []string{"boundary-secret", `"tools"`, `"model":"claude-x"`, "cdx_"} {
		if bytes.Contains(got, []byte(forbidden)) {
			t.Fatalf("request contains %q: %s", forbidden, got)
		}
	}
	if !bytes.Contains(got, []byte("prior bridge text")) || !bytes.Contains(got, []byte(`"tool_choice":"none"`)) {
		t.Fatalf("request = %s", got)
	}
	if acquired := f.limiter.log(); len(acquired) != 1 || acquired[0] != credentials.Enterprise {
		t.Fatalf("limiter acquisitions = %v", acquired)
	}
	if !f.limiter.Available(credentials.Enterprise, oneSlotLimits(t)).Allowed {
		t.Fatal("summary lease not released")
	}
	view := in.Conversation.(*countingView)
	if len(view.clones) != 0 {
		t.Fatalf("summary cloned the conversation %d times", len(view.clones))
	}
}

func TestCodexSummaryEnvelopeRejectionsKeepUsage(t *testing.T) {
	doc, _ := json.Marshal(codexSummaryDoc)
	cases := []struct {
		name, output, status string
	}{
		{"function call", `[` + messageItem(codexSummaryDoc) + `,{"type":"function_call","call_id":"c","name":"x","arguments":"{}"}]`, "completed"},
		{"refusal", `[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]`, "completed"},
		{"two messages", `[` + messageItem(codexSummaryDoc) + `,` + messageItem(codexSummaryDoc) + `]`, "completed"},
		{"user message", `[{"type":"message","role":"user","content":[{"type":"output_text","text":` + string(doc) + `}]}]`, "completed"},
		{"no message", `[` + reasoningItem + `]`, "completed"},
		{"empty text", `[` + messageItem("") + `]`, "completed"},
		{"incomplete", `[` + messageItem(codexSummaryDoc) + `]`, "incomplete"},
		{"invalid schema", `[` + messageItem("not json") + `]`, "completed"},
		{"unknown item", `[{"type":"web_search_call","id":"w"},` + messageItem(codexSummaryDoc) + `]`, "completed"},
	}
	for _, tc := range cases {
		f := newSummaryFixture(t)
		f.frames = func() []codex.Frame { return summaryFrames(tc.output, tc.status, summaryUsage) }
		res, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), codexSummaryInput(credentials.Pro, nil))
		if err == nil || res.Body != nil {
			t.Fatalf("%s: accepted %q", tc.name, res.Body)
		}
		if res.Usage == nil || res.Usage.Input != 50 || !res.Valid() {
			t.Fatalf("%s: usage = %+v", tc.name, res.Usage)
		}
	}
	// A provider rejection with usage keeps the usage; one without has none.
	f := newSummaryFixture(t)
	f.err = &codex.ProviderError{StatusCode: 429, Kind: codex.ErrorRateLimit, Usage: canonical.ProviderUsage{InputTokens: 7}, UsagePresent: true}
	res, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), codexSummaryInput(credentials.Pro, nil))
	if !errors.Is(err, surface.ErrSummaryStatus) || res.Usage == nil || res.Usage.Input != 7 || res.Usage.Status != 429 {
		t.Fatalf("provider rejection: %v %+v", err, res.Usage)
	}
}

func TestCodexSummaryBoundsCapacityAndCancellation(t *testing.T) {
	f := newSummaryFixture(t)
	big := strings.Repeat("x", 3000)
	f.frames = func() []codex.Frame { return summaryFrames(`[`+messageItem(big, big)+`]`, "completed", summaryUsage) }
	gen := surface.NewCodexSummaryGenerator(f.handler)

	in := codexSummaryInput(credentials.Pro, nil)
	in.MaxResponseBytes, in.MaxContentBytes = 4096, 1024
	if res, err := gen.Generate(context.Background(), in); err == nil || res.Usage != nil {
		t.Fatalf("response overflow: %v %+v", err, res)
	}
	in = codexSummaryInput(credentials.Pro, nil)
	in.MaxContentBytes = 4000
	if res, err := gen.Generate(context.Background(), in); err == nil || res.Body != nil || res.Usage != nil {
		t.Fatalf("content overflow: %v %+v", err, res)
	}
	calls := len(f.bodies[credentials.Pro])
	in = codexSummaryInput(credentials.Pro, nil)
	in.MaxRequestBytes = 64
	if _, err := gen.Generate(context.Background(), in); !errors.Is(err, surface.ErrSummaryRequest) || len(f.bodies[credentials.Pro]) != calls {
		t.Fatalf("request overflow: %v", err)
	}
	f.limiter.deny = true
	if _, err := gen.Generate(context.Background(), codexSummaryInput(credentials.Pro, nil)); !errors.Is(err, surface.ErrSummaryCapacity) || len(f.bodies[credentials.Pro]) != calls {
		t.Fatalf("exhausted: %v", err)
	}
	f.limiter.deny = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gen.Generate(ctx, codexSummaryInput(credentials.Pro, nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	// An Anthropic source is rejected before capacity.
	anthropic := codexSummaryInput(credentials.Pro, nil)
	anthropic.Source = provider.Binding{Provider: provider.KindAnthropic, RequestedModel: "c", ActualModel: "c", AccountRoute: provider.RouteActiveOAuth}
	if _, err := gen.Generate(context.Background(), anthropic); !errors.Is(err, surface.ErrSummaryInput) {
		t.Fatalf("anthropic source: %v", err)
	}
	for _, sub := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		if !f.limiter.Available(sub, oneSlotLimits(t)).Allowed {
			t.Fatalf("%s lease leaked", sub)
		}
	}
}

func TestCodexSummaryUsesTheInferencePoolOfItsSubscription(t *testing.T) {
	f := newSummaryFixture(t)
	f.frames = func() []codex.Frame {
		return summaryFrames(`[`+messageItem(codexSummaryDoc)+`]`, "completed", summaryUsage)
	}
	if _, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), codexSummaryInput(credentials.Pro, nil)); err != nil {
		t.Fatal(err)
	}
	// The pinned inference path acquires the same limiter for the same
	// subscription the summary used.
	h := newHarnessWithLimiter(t, testConfig(), testCatalogs(), map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("hi", 1, 1)}, nil
		},
	}, f.limiter)
	if response := h.request("POST", "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt-pro","messages":[{"role":"user","content":"hi"}]}`)); response.Code != 200 {
		t.Fatalf("inference = %d %s", response.Code, response.Body.String())
	}
	if acquired := f.limiter.log(); len(acquired) != 2 || acquired[0] != credentials.Pro || acquired[1] != credentials.Pro {
		t.Fatalf("acquisitions = %v", acquired)
	}
}

// oneSlotLimits allows one in-flight lease per subscription, so a leaked
// lease makes Available deny.
func oneSlotLimits(t *testing.T) meter.Limits {
	t.Helper()
	cfg := testConfig()
	for i := range cfg.Subscriptions {
		cfg.Subscriptions[i].ConcurrencyLimit = 1
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return limits
}

func TestCodexSummaryIncompleteAndFailedTerminalsKeepUsage(t *testing.T) {
	for _, terminal := range []codex.Frame{
		{Event: "response.incomplete", Data: []byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + messageItem(codexSummaryDoc) + `],"usage":` + summaryUsage + `}}`)},
		{Event: "response.failed", Data: []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"x"},"usage":` + summaryUsage + `}}`)},
	} {
		f := newSummaryFixture(t)
		f.frames = func() []codex.Frame { return []codex.Frame{terminal} }
		res, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), codexSummaryInput(credentials.Pro, nil))
		if !errors.Is(err, surface.ErrSummaryOutput) || res.Body != nil {
			t.Fatalf("%s: err=%v body=%q", terminal.Event, err, res.Body)
		}
		if res.Usage == nil || res.Usage.Input != 50 || res.Usage.Output != 9 || !res.Valid() {
			t.Fatalf("%s: usage = %+v", terminal.Event, res.Usage)
		}
	}
}

// The Codex backend streams each output item as response.output_item.done
// and sends "output":[] in response.completed; every Phase 0 capture has
// that shape (completed_output_source=output_item_done). The closed envelope
// therefore applies to the streamed items, validated in place as they arrive.
// The generator used to discard those frames and reject every real
// Codex-source summary as summary_output_invalid.
func TestCodexSummaryReadsStreamedOutputItems(t *testing.T) {
	done := func(item string) codex.Frame {
		return codex.Frame{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":` + item + `,"sequence_number":3}`)}
	}
	terminal := func(status string) codex.Frame {
		return codex.Frame{Event: "response." + status, Data: []byte(`{"type":"response.` + status + `","response":{"id":"resp","status":"` + status + `","output":[],"usage":` + summaryUsage + `}}`)}
	}
	msg := messageItem(codexSummaryDoc)
	half := len(codexSummaryDoc) / 2
	call := `{"id":"fc","type":"function_call","call_id":"c","name":"x","arguments":"{}"}`
	cases := []struct {
		name   string
		frames []codex.Frame
		ok     bool
	}{
		{"reasoning, split message, reasoning", []codex.Frame{done(reasoningItem), done(messageItem(codexSummaryDoc[:half], codexSummaryDoc[half:])), done(`{"id":"r2","type":"reasoning","summary":[]}`), terminal("completed")}, true},
		{"populated terminal output is ignored", []codex.Frame{done(msg), {Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + messageItem("ignored") + `,` + call + `],"usage":` + summaryUsage + `}}`)}}, true},
		{"terminal output never supplies the message", []codex.Frame{done(reasoningItem), {Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + msg + `],"usage":` + summaryUsage + `}}`)}}, false},
		{"two messages", []codex.Frame{done(msg), done(strings.Replace(msg, `"id":"m"`, `"id":"m2"`, 1)), terminal("completed")}, false},
		{"function call before the message", []codex.Frame{done(call), done(msg), terminal("completed")}, false},
		{"function call after the message", []codex.Frame{done(msg), done(call), terminal("completed")}, false},
		{"user message", []codex.Frame{done(strings.Replace(msg, `"role":"assistant"`, `"role":"user"`, 1)), terminal("completed")}, false},
		{"refusal", []codex.Frame{done(`{"id":"m","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}`), terminal("completed")}, false},
		{"reasoning only", []codex.Frame{done(reasoningItem), terminal("completed")}, false},
		{"no items", []codex.Frame{terminal("completed")}, false},
		{"empty text", []codex.Frame{done(messageItem("")), terminal("completed")}, false},
		{"unknown item", []codex.Frame{done(`{"id":"w","type":"web_search_call"}`), done(msg), terminal("completed")}, false},
		{"duplicate item key", []codex.Frame{{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","item":` + msg + `,"item":` + msg + `}`)}, terminal("completed")}, false},
		{"incomplete terminal", []codex.Frame{done(msg), terminal("incomplete")}, false},
		{"streamed function call, populated terminal", []codex.Frame{done(call), {Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + msg + `],"usage":` + summaryUsage + `}}`)}}, false},
	}
	for _, tc := range cases {
		f := newSummaryFixture(t)
		frames := tc.frames
		f.frames = func() []codex.Frame {
			cloned := make([]codex.Frame, len(frames))
			for i, frame := range frames {
				cloned[i] = codex.Frame{Event: frame.Event, Data: append([]byte(nil), frame.Data...)}
			}
			return cloned
		}
		in := codexSummaryInput(credentials.Pro, nil)
		in.MaxResponseBytes, in.MaxContentBytes = 262144, 65536
		res, err := surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), in)
		if tc.ok {
			if err != nil || string(res.Body) != codexSummaryDoc || res.Usage == nil {
				t.Errorf("%s: err=%v body=%q usage=%v, want the summary with usage", tc.name, err, res.Body, res.Usage)
			}
			continue
		}
		if !errors.Is(err, surface.ErrSummaryOutput) || res.Body != nil || res.Usage == nil || res.Usage.Input != 50 {
			t.Errorf("%s: err=%v body=%q usage=%v, want summary_output_invalid with usage", tc.name, err, res.Body, res.Usage)
		}
	}
}

// The Codex client receives the generator's builder bytes (the one M×H
// clone), which Generate zeroes before returning on every path. Nothing
// inspected them, so a Release that stopped clearing passed every test.
func TestCodexSummaryZeroesRequestBuilder(t *testing.T) {
	var sent []byte
	half := len(codexSummaryDoc) / 2
	client := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
		sent = request.Body // the builder's own bytes, not a copy
		return &sliceStream{frames: summaryFrames(`[`+messageItem(codexSummaryDoc[:half], codexSummaryDoc[half:])+`]`, "completed", summaryUsage)}, nil
	}
	clients := map[credentials.Subscription]surface.StreamResponses{credentials.Pro: client, credentials.Enterprise: client}
	handler, _, _, _, _, _, _ := newSurfaceHandler(t, testConfig(), clients, &recordingLimiter{delegate: meter.NewLimiter(meter.LimiterOptions{})})
	res, err := surface.NewCodexSummaryGenerator(handler).Generate(context.Background(), codexSummaryInput(credentials.Pro, []byte("prior bridge text")))
	if err != nil || string(res.Body) != codexSummaryDoc || len(sent) == 0 {
		t.Fatalf("Generate = %q, %v (request observed: %v)", res.Body, err, len(sent) != 0)
	}
	if !bytes.Equal(sent, make([]byte, len(sent))) {
		t.Fatalf("summary request builder not zeroed after Generate: %d of %d bytes non-zero", len(sent)-bytes.Count(sent, []byte{0}), len(sent))
	}
}

// goldenSummaryText is a fenced handoff document of about 4 KB, the size the
// spec's amplification figure was observed at.
func goldenSummaryText() string {
	facts := make([]string, 12)
	for i := range facts {
		facts[i] = fmt.Sprintf("%q", fmt.Sprintf("fact %02d: %s", i, strings.Repeat("the gateway keeps subscriptions isolated ", 6)))
	}
	doc := `{"version":1,"objective":"` + strings.Repeat("finish the handoff work ", 40) + `","established_facts":[` + strings.Join(facts, ",") +
		`],"decisions":["stream"],"constraints":[],"completed_work":[],"relevant_identifiers":["S113"],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":["verify"]}`
	return "```json\n" + doc + "\n```"
}

// goldenSummaryStream is the event sequence the Codex backend sends for one
// summary: lifecycle events, a reasoning item, one per-token
// response.output_text.delta per 4 bytes of text (each repeating the item
// envelope), the text again in output_text.done, content_part.done, and
// output_item.done, and a terminal event whose output array is empty.
func goldenSummaryStream(text, terminal string) []codex.Frame {
	seq := 0
	frame := func(event, body string) codex.Frame {
		seq++
		return codex.Frame{Event: event, Data: []byte(`{"type":"` + event + `","sequence_number":` + strconv.Itoa(seq) + `,` + body + `}`)}
	}
	quoted, _ := json.Marshal(text)
	msgItem := `{"id":"msg_0123456789abcdef","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":` + string(quoted) + `}],"role":"assistant"}`
	frames := []codex.Frame{
		frame("response.created", `"response":{"id":"resp","object":"response","status":"in_progress","output":[],"usage":null}`),
		frame("response.in_progress", `"response":{"id":"resp","object":"response","status":"in_progress","output":[],"usage":null}`),
		frame("response.output_item.added", `"output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}`),
		frame("response.output_item.done", `"output_index":0,"item":`+reasoningItem),
		frame("response.output_item.added", `"output_index":1,"item":{"id":"msg_0123456789abcdef","type":"message","status":"in_progress","content":[],"role":"assistant"}`),
		frame("response.content_part.added", `"item_id":"msg_0123456789abcdef","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}`),
	}
	for i := 0; i < len(text); i += 4 {
		token, _ := json.Marshal(text[i:min(i+4, len(text))])
		frames = append(frames, frame("response.output_text.delta", `"item_id":"msg_0123456789abcdef","output_index":1,"content_index":0,"delta":`+string(token)+`,"logprobs":[],"obfuscation":"q7Rk2PzX9w"`))
	}
	frames = append(frames,
		frame("response.output_text.done", `"item_id":"msg_0123456789abcdef","output_index":1,"content_index":0,"text":`+string(quoted)+`,"logprobs":[]`),
		frame("response.content_part.done", `"item_id":"msg_0123456789abcdef","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":`+string(quoted)+`}`),
		frame("response.output_item.done", `"output_index":1,"item":`+msgItem),
		frame(terminal, `"response":{"id":"resp","object":"response","status":"`+strings.TrimPrefix(terminal, "response.")+`","output":[],"usage":`+summaryUsage+`}`),
	)
	return frames
}

func frameBytes(frames []codex.Frame) (largest, total int) {
	for _, frame := range frames {
		size := len(frame.Event) + len(frame.Data)
		largest, total = max(largest, size), total+size
	}
	return largest, total
}

func runSummaryStream(t *testing.T, frames []codex.Frame, maxResponse, maxContent int) (transition.SummaryResult, error) {
	t.Helper()
	f := newSummaryFixture(t)
	f.frames = func() []codex.Frame {
		cloned := make([]codex.Frame, len(frames))
		for i, frame := range frames {
			cloned[i] = codex.Frame{Event: frame.Event, Data: append([]byte(nil), frame.Data...)}
		}
		return cloned
	}
	in := codexSummaryInput(credentials.Pro, nil)
	in.MaxResponseBytes, in.MaxContentBytes = maxResponse, maxContent
	return surface.NewCodexSummaryGenerator(f.handler).Generate(context.Background(), in)
}

// The golden stream is far larger than max_summary_response_bytes in total
// (the per-token deltas repeat the text), yet every event fits it, the
// processed total fits 128x it, and the fenced text fits the content bound.
func TestCodexSummaryGoldenSSEStream(t *testing.T) {
	text := goldenSummaryText()
	frames := goldenSummaryStream(text, "response.completed")
	largest, total := frameBytes(frames)
	if len(text) < 4000 || total < 40*len(text) || total <= largest*8 {
		t.Fatalf("fixture: text=%d largest=%d total=%d is not a realistic amplified stream", len(text), largest, total)
	}
	t.Logf("text=%d bytes, %d events, largest event=%d bytes, stream=%d bytes", len(text), len(frames), largest, total)
	res, err := runSummaryStream(t, frames, largest, len(text))
	if err != nil || string(res.Body) != text {
		t.Fatalf("golden stream: err=%v body=%d bytes", err, len(res.Body))
	}
	if res.Usage == nil || res.Usage.Input != 50 || res.Usage.Output != 9 || res.Usage.Status != 200 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	// A non-completed terminal after a valid stream still returns usage.
	for _, terminal := range []string{"response.incomplete", "response.failed"} {
		res, err := runSummaryStream(t, goldenSummaryStream(text, terminal), largest, len(text))
		if !errors.Is(err, surface.ErrSummaryOutput) || res.Body != nil || res.Usage == nil || res.Usage.Input != 50 {
			t.Fatalf("%s: err=%v body=%q usage=%+v, want summary_output_invalid with usage", terminal, err, res.Body, res.Usage)
		}
	}
}

// Each bound, exceeded by one byte, fails before the terminal event arrives,
// so no usage is observed.
func TestCodexSummaryStreamBoundsOneByteOverflow(t *testing.T) {
	text := goldenSummaryText()
	frames := goldenSummaryStream(text, "response.completed")
	largest, _ := frameBytes(frames)
	wantNoUsage := func(name string, res transition.SummaryResult, err error) {
		t.Helper()
		if !errors.Is(err, surface.ErrSummaryOutput) || res.Body != nil || res.Usage != nil {
			t.Fatalf("%s: err=%v body=%d usage=%+v, want summary_output_invalid without usage", name, err, len(res.Body), res.Usage)
		}
	}
	// Per-event: the largest event (a non-terminal output_item.done) is one
	// byte over.
	res, err := runSummaryStream(t, frames, largest-1, len(text))
	wantNoUsage("per-event", res, err)

	// Content: the fence bytes count, so one byte short of the fenced text
	// fails although the unfenced document would fit.
	res, err = runSummaryStream(t, frames, largest, len(text)-1)
	wantNoUsage("content", res, err)

	// Processed stream: pad with delta events (each within the per-event
	// bound) so the events before the terminal total exactly 128 x max,
	// then one byte more.
	const maxEvent = 4096
	small := goldenSummaryStream(`{"version":1,"objective":"ship","established_facts":[],"decisions":[],"constraints":[],"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`, "response.completed")
	body, terminal := small[:len(small)-1], small[len(small)-1]
	padded := func(target int) []codex.Frame {
		_, used := frameBytes(body)
		out := append([]codex.Frame(nil), body...)
		const event = "response.output_text.delta"
		empty := len(event) + len(`{"type":"response.output_text.delta","delta":""}`)
		for remaining := target - used; remaining > 0; {
			n := min(remaining, maxEvent) - empty
			if n < 0 {
				t.Fatalf("padding remainder %d is below one event", remaining)
			}
			if remaining-(n+empty) > 0 && remaining-(n+empty) < empty {
				n -= empty // leave room for one more whole event
			}
			out = append(out, codex.Frame{Event: event, Data: []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("x", n) + `"}`)})
			remaining -= n + empty
		}
		return append(out, terminal)
	}
	limit := 128 * maxEvent
	_, termSize := frameBytes([]codex.Frame{terminal})
	exact := padded(limit - termSize)
	if _, total := frameBytes(exact); total != limit {
		t.Fatalf("fixture: exact stream is %d bytes, want %d", total, limit)
	}
	if res, err := runSummaryStream(t, exact, maxEvent, 1024); err != nil || res.Usage == nil {
		t.Fatalf("processed stream at the bound: err=%v usage=%+v", err, res.Usage)
	}
	over := padded(limit + 1)
	if _, total := frameBytes(over[:len(over)-1]); total != limit+1 {
		t.Fatalf("fixture: pre-terminal stream is %d bytes, want %d", total, limit+1)
	}
	res, err = runSummaryStream(t, over, maxEvent, 1024)
	wantNoUsage("processed stream", res, err)
}

// claudeCodeConversation has the Claude Code 2.1.318 message shape seen live
// in F-201: role:"system" entries after user turns, one with an extra
// output_config member, and a trailing one after the latest user turn.
const claudeCodeConversation = `{"model":"claude-haiku-5-5","stream":true,"tools":[{"name":"t","input_schema":{}}],"messages":[` +
	`{"role":"user","content":[{"type":"text","text":"Remember: codename BLUE-HERON-7731."}]},` +
	`{"role":"system","content":"session notes","output_config":{"effort":"low"}},` +
	`{"role":"assistant","content":[{"type":"text","text":"NOTED"}]},` +
	`{"role":"user","content":"What is the codename? Reply with just the codename."},` +
	`{"role":"system","content":[{"type":"text","text":"turn notes","cache_control":{"type":"ephemeral"}}]}]}`

// F-201/F-104: each way a Codex-source summary fails is reported under the
// class that matches what happened. Live, a Claude Code conversation never
// reached the provider (the projector rejected its first role:"system"
// entry) and was reported as "provider". Before this change a model that
// answered the question instead of summarizing ("BLUE-HERON-7731") surfaced
// the raw scanner error json_syntax_invalid, also reported as "provider",
// and a stream the backend cut short was reported as invalid output.
func TestCodexSummaryClaudeCodeConversationAndTruthfulErrors(t *testing.T) {
	run := func(conversation string, stream *sliceStream) (transition.SummaryResult, []byte, error) {
		t.Helper()
		var sent []byte
		client := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			sent = append([]byte(nil), request.Body...)
			return stream, nil
		}
		clients := map[credentials.Subscription]surface.StreamResponses{credentials.Pro: client, credentials.Enterprise: client}
		handler, _, _, _, _, _, _ := newSurfaceHandler(t, testConfig(), clients, &recordingLimiter{delegate: meter.NewLimiter(meter.LimiterOptions{})})
		in := codexSummaryInput(credentials.Pro, nil)
		in.Conversation = staticView(conversation)
		res, err := surface.NewCodexSummaryGenerator(handler).Generate(context.Background(), in)
		return res, sent, err
	}

	// The Claude Code conversation is summarized: its system entries travel
	// as user-role data and the request ends with the fixed request turn.
	res, sent, err := run(claudeCodeConversation, &sliceStream{frames: summaryFrames(`[`+messageItem(codexSummaryDoc)+`]`, "completed", summaryUsage)})
	if err != nil || string(res.Body) != codexSummaryDoc || res.Usage == nil {
		t.Fatalf("claude code conversation: err=%v body=%q usage=%v", err, res.Body, res.Usage)
	}
	var request struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(sent, &request); err != nil {
		t.Fatalf("request is not JSON: %v", err)
	}
	var roles []string
	for _, item := range request.Input {
		roles = append(roles, item.Role)
	}
	last := request.Input[len(request.Input)-1]
	if strings.Join(roles, ",") != "user,user,assistant,user,user,user" || len(last.Content) != 1 || last.Content[0].Text != surface.SummaryRequestTurn {
		t.Fatalf("summary input roles = %v, last = %+v", roles, last)
	}
	if bytes.Contains(sent, []byte("output_config")) || bytes.Contains(sent, []byte(`"system"`)) {
		t.Fatalf("request kept a system role or non-content member: %s", sent)
	}

	// The model answered the latest question instead of summarizing.
	res, _, err = run(codexSummaryConversation, &sliceStream{frames: summaryFrames(`[`+messageItem("BLUE-HERON-7731")+`]`, "completed", summaryUsage)})
	if !errors.Is(err, transition.ErrSummarySchema) || res.Body != nil || res.Usage == nil || res.Usage.Input != 50 {
		t.Fatalf("prose answer: err=%v body=%q usage=%+v, want %v with usage", err, res.Body, res.Usage, transition.ErrSummarySchema)
	}

	// The backend ended the stream before a terminal event.
	cut := &sliceStream{frames: summaryFrames(`[`+messageItem(codexSummaryDoc)+`]`, "completed", summaryUsage)[:1],
		err: &codex.ProviderError{Kind: codex.ErrorMalformedStream, Code: "sse_eof_before_terminal"}}
	res, _, err = run(codexSummaryConversation, cut)
	if !errors.Is(err, surface.ErrSummaryTransport) || res.Body != nil || res.Usage != nil {
		t.Fatalf("cut stream: err=%v body=%q usage=%+v, want %v", err, res.Body, res.Usage, surface.ErrSummaryTransport)
	}

	// Review R2-4: the transport's own size limits are summary bounds too.
	// Default max_summary_response_bytes 262,144 gives a processed-stream
	// bound of 128 x 262,144 = 33,554,432 bytes, the same as the transport's
	// MaxBodyBytes, which also counts the SSE framing, so a runaway 32 MiB
	// summary stops in the transport first (sse_body_too_large). That is an
	// exceeded summary bound, invalid_output, not a provider failure.
	for _, code := range []string{"sse_body_too_large", "sse_line_too_large", "sse_frame_too_large"} {
		over := &sliceStream{frames: summaryFrames(`[`+messageItem(codexSummaryDoc)+`]`, "completed", summaryUsage)[:1],
			err: &codex.ProviderError{Kind: codex.ErrorMalformedStream, Code: code}}
		res, _, err = run(codexSummaryConversation, over)
		if !errors.Is(err, surface.ErrSummaryOutput) || res.Body != nil || res.Usage != nil {
			t.Fatalf("%s: err=%v body=%q usage=%+v, want %v", code, err, res.Body, res.Usage, surface.ErrSummaryOutput)
		}
	}
}
