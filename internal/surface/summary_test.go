package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func summaryFrames(output string, status string, usage string) []codex.Frame {
	return []codex.Frame{
		{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"r","type":"reasoning","summary":[{"type":"summary_text","text":"hidden-reasoning"}]}}`)},
		{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"id":"resp","status":"` + status + `","output":` + output + `,"usage":` + usage + `}}`)},
	}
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
		Bridge: in.PriorBridge, BridgeState: state,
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
	if res, err := gen.Generate(context.Background(), in); err == nil || res.Body != nil || res.Usage == nil {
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
		{"populated terminal stays authoritative", []codex.Frame{done(msg), {Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + msg + `],"usage":` + summaryUsage + `}}`)}}, true},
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
		{"content over the bound", []codex.Frame{done(messageItem(strings.Repeat("x", 70000))), terminal("completed")}, false},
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
