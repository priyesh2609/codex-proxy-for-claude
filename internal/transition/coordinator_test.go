package transition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/provider"
)

// ---- shared coordinator harness ----

// acqLog records capacity acquisitions and releases in order.
type acqLog struct {
	mu     sync.Mutex
	events []string
}

func (l *acqLog) add(e string) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *acqLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *acqLog) reset() {
	l.mu.Lock()
	l.events = nil
	l.mu.Unlock()
}

type fakePool struct {
	name      string
	log       *acqLog
	exhausted atomic.Bool
	held      atomic.Int64
	onAcquire func() // runs after a successful acquisition (barrier/panic injection)
}

type fakeToken struct {
	p    *fakePool
	once sync.Once
}

func (t *fakeToken) Release() {
	t.once.Do(func() {
		t.p.held.Add(-1)
		t.p.log.add(t.p.name + "-")
	})
}

func (p *fakePool) Acquire(ctx context.Context) (provider.CapacityToken, provider.CapacityResult) {
	if ctx.Err() != nil {
		return nil, provider.CapacityCanceled
	}
	if p.exhausted.Load() {
		p.log.add(p.name + "!")
		return nil, provider.CapacityExhausted
	}
	p.held.Add(1)
	p.log.add(p.name + "+")
	return &fakeToken{p: p}, provider.CapacityAcquired
}

// fakeGen is a summary generator that, like the real ones, acquires one slot
// from its source provider's normal pool inside Generate.
type fakeGen struct {
	pool  *fakePool
	mu    sync.Mutex
	calls int
	last  SummaryInput
	conv  string
	prior string
	fn    func(context.Context, SummaryInput) (SummaryResult, error)
}

func (g *fakeGen) Generate(ctx context.Context, in SummaryInput) (SummaryResult, error) {
	if !in.Valid() {
		return SummaryResult{}, errors.New("invalid summary input")
	}
	token, res := g.pool.Acquire(ctx)
	switch res {
	case provider.CapacityAcquired:
		defer token.Release()
		if g.pool.onAcquire != nil {
			g.pool.onAcquire()
		}
	case provider.CapacityCanceled:
		return SummaryResult{}, context.Canceled
	default:
		return SummaryResult{}, errors.New("summary capacity")
	}
	conv, _ := io.ReadAll(in.Conversation.Reader())
	g.mu.Lock()
	g.calls++
	g.last, g.conv, g.prior = in, string(conv), string(in.PriorBridge)
	fn := g.fn
	g.mu.Unlock()
	return fn(ctx, in)
}

func (g *fakeGen) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func handoffDoc(objective string) string {
	return `{"version":1,"objective":"` + objective + `","established_facts":[],"decisions":[],"constraints":[],` +
		`"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`
}

func testUsage() *provider.UsageObservation {
	return &provider.UsageObservation{Input: 11, Output: 7, Status: 200, UpstreamRequestID: "req_up"}
}

func returning(doc string) func(context.Context, SummaryInput) (SummaryResult, error) {
	return func(context.Context, SummaryInput) (SummaryResult, error) {
		return SummaryResult{Body: []byte(doc), Usage: testUsage()}, nil
	}
}

type fakeHeaderView struct{}

func (fakeHeaderView) Apply(http.Header) error { return nil }

type coordHarness struct {
	t                    testing.TB
	c                    *SessionCoordinator
	log                  *acqLog
	handoff, native, pro *fakePool
	anth, codex          *fakeGen
	clock                atomic.Int64
	mu                   sync.Mutex
	usage                []SummaryUsage
	reports              []HandoffReport
	terminals            []TerminalEvent
}

func newCoord(t testing.TB, mutate ...func(*CoordinatorConfig)) *coordHarness {
	t.Helper()
	log := &acqLog{}
	h := &coordHarness{t: t, log: log,
		handoff: &fakePool{name: "handoff", log: log},
		native:  &fakePool{name: "native", log: log},
		pro:     &fakePool{name: "pro", log: log},
	}
	h.anth = &fakeGen{pool: h.native, fn: returning(handoffDoc("from anthropic"))}
	h.codex = &fakeGen{pool: h.pro, fn: returning(handoffDoc("from codex"))}
	h.clock.Store(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	limits := DefaultLimits()
	limits.MaxRequestBytes = 1 << 20
	cfg := CoordinatorConfig{
		Stateless: NewStateless(Policy{state: LegacyStatePending}, testMarkerKey),
		Policy:    Policy{state: LegacyStatePending},
		MarkerKey: testMarkerKey,
		AnchorKey: testAnchorKey(t),
		Summaries: map[provider.Kind]SummaryGenerator{provider.KindAnthropic: h.anth, provider.KindOpenAI: h.codex},
		Handoff:   h.handoff,
		RecordSummaryUsage: func(_ context.Context, u SummaryUsage) {
			h.mu.Lock()
			h.usage = append(h.usage, u)
			h.mu.Unlock()
		},
		OnHandoff: func(_ context.Context, r HandoffReport) {
			h.mu.Lock()
			h.reports = append(h.reports, r)
			h.mu.Unlock()
		},
		OnTerminal: func(_ context.Context, e TerminalEvent) {
			h.mu.Lock()
			h.terminals = append(h.terminals, e)
			h.mu.Unlock()
		},
		Now:    func() time.Time { return time.Unix(0, h.clock.Load()).UTC() },
		Limits: limits,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	c, err := NewSessionCoordinator(cfg)
	if err != nil {
		t.Fatalf("NewSessionCoordinator: %v", err)
	}
	h.c = c
	return h
}

func (h *coordHarness) advance(d time.Duration) { h.clock.Add(int64(d)) }

func (h *coordHarness) terminalList() []TerminalEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.terminals)
}

func (h *coordHarness) reportList() []HandoffReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reports)
}

func (h *coordHarness) usageList() []SummaryUsage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.usage)
}

const (
	sessA = "0f8fad5b-d9cb-469f-a165-70867728950e"
	sessB = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
)

func anthropicTarget(model string) Target {
	return Target{Provider: provider.KindAnthropic, RequestedModel: model}
}

func codexTarget(model string) Target {
	return Target{Provider: provider.KindOpenAI, RequestedModel: model, SelectionFingerprint: [32]byte{1}}
}

func bindingFor(t Target) provider.Binding {
	if t.Provider == provider.KindOpenAI {
		return provider.Binding{Provider: provider.KindOpenAI, RequestedModel: t.RequestedModel, ActualModel: "gpt-5",
			AccountRoute: provider.RoutePro, Subscription: credentials.Pro}
	}
	return provider.Binding{Provider: provider.KindAnthropic, RequestedModel: t.RequestedModel,
		ActualModel: t.RequestedModel, AccountRoute: provider.RouteActiveOAuth}
}

// conv builds a request body from pre-encoded message objects.
func conv(model string, msgs ...string) string {
	return `{"model":"` + model + `","max_tokens":10,"messages":[` + strings.Join(msgs, ",") + `]}`
}

func user(text string) string      { return `{"role":"user","content":"` + text + `"}` }
func assistant(text string) string { return `{"role":"assistant","content":"` + text + `"}` }

func thinkingAssistant(text, sig string) string {
	return `{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + sig + `"},{"type":"text","text":"` + text + `"}]}`
}

func (h *coordHarness) input(session, clientKey string, target Target, body string) PrepareInput {
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil)
	r.Header.Set("User-Agent", "claude-cli/1.0.0 (external, cli)")
	return PrepareInput{ClientKeyID: clientKey, SessionID: session, ParentRequestID: "req-parent",
		Target: target, Request: r, Body: newTestBody(body), NativeHeaders: fakeHeaderView{}}
}

// commitWriter is a DownstreamCommit double.
type commitWriter struct {
	committed atomic.Bool
	calls     atomic.Int32
	onWrite   func()
	noCommit  bool
}

func (w *commitWriter) dc() provider.DownstreamCommit {
	return provider.DownstreamCommit{
		WriteHeader: func() {
			w.calls.Add(1)
			if !w.noCommit {
				w.committed.Store(true)
			}
			if w.onWrite != nil {
				w.onWrite()
			}
		},
		Committed: w.committed.Load,
	}
}

type served struct {
	body   string
	accept provider.AcceptanceResult
	err    error
}

// serve runs one inference through the coordinator the way the gateway
// does: prepare, one CommitResponse (or Reject), Finished on acceptance,
// then Release.
func (h *coordHarness) serve(in PrepareInput, commit bool) served {
	h.t.Helper()
	p, err := h.c.PrepareInference(context.Background(), in)
	if err != nil {
		return served{err: err}
	}
	defer p.Release()
	body, _ := io.ReadAll(p.Body().Reader())
	o := p.Observer()
	if !commit {
		if got := o.Reject(provider.FailureUpstreamStatus); got != provider.RejectRecorded {
			h.t.Fatalf("Reject = %q", got)
		}
		return served{body: string(body)}
	}
	w := &commitWriter{}
	res := o.CommitResponse(bindingFor(in.Target), w.dc())
	if res == provider.AcceptCommitted {
		o.Finished(provider.PostComplete)
	}
	return served{body: string(body), accept: res}
}

func (h *coordHarness) mustCommit(in PrepareInput) string {
	h.t.Helper()
	got := h.serve(in, true)
	if got.err != nil || got.accept != provider.AcceptCommitted {
		h.t.Fatalf("serve: err=%v accept=%q", got.err, got.accept)
	}
	return got.body
}

// stateOf snapshots a session's committed state under the store locks.
type stateView struct {
	exists     bool
	bound      bool
	binding    provider.Binding
	generation uint64
	bridge     string
	anchor     Anchor
	pending    bool
	candidate  string
	refs       int
}

func (h *coordHarness) stateOf(clientKey, session string) stateView {
	return h.stateOfKey(sessionKey{clientKey: clientKey, session: session})
}

func (h *coordHarness) stateOfKey(key sessionKey) stateView {
	s := h.c.store
	s.mu.Lock()
	e := s.entries[key]
	s.mu.Unlock()
	if e == nil {
		return stateView{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := stateView{exists: true, bound: e.st.bound, binding: e.st.binding, generation: e.st.generation, refs: e.refs}
	if e.st.bridge != nil {
		v.bridge, v.anchor = string(e.st.bridge.doc), e.st.bridge.anchor
	}
	if e.st.pending != nil {
		v.pending = true
		if e.st.pending.candidate != nil {
			v.candidate = string(e.st.pending.candidate.doc)
		}
	}
	return v
}

func (h *coordHarness) storeBytes() int64 {
	h.c.store.mu.Lock()
	defer h.c.store.mu.Unlock()
	return h.c.store.bytes
}

// quiescent asserts no pin, gate, waiter, or capacity token remains.
func (h *coordHarness) quiescent() {
	h.t.Helper()
	s := h.c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.entries {
		if e.refs != 0 || e.held || len(e.waiters) != 0 {
			h.t.Fatalf("entry %v refs=%d held=%v waiters=%d", k, e.refs, e.held, len(e.waiters))
		}
	}
	for _, p := range []*fakePool{h.handoff, h.native, h.pro} {
		if n := p.held.Load(); n != 0 {
			h.t.Fatalf("pool %s holds %d tokens", p.name, n)
		}
	}
}

var bridgeTag = jsonEscapeForTest(targetBridgePrologue)

// ---- construction ----

func TestPrepareConstructorRejectsIncompleteConfig(t *testing.T) {
	if _, err := NewSessionCoordinator(baseConfig(t)); err != nil {
		t.Fatalf("base config: %v", err)
	}
	for name, mutate := range map[string]func(*CoordinatorConfig){
		"stateless": func(c *CoordinatorConfig) { c.Stateless = nil },
		"usage":     func(c *CoordinatorConfig) { c.RecordSummaryUsage = nil },
		"handoff":   func(c *CoordinatorConfig) { c.Handoff = nil },
		"summaries": func(c *CoordinatorConfig) { delete(c.Summaries, provider.KindOpenAI) },
		"marker":    func(c *CoordinatorConfig) { c.MarkerKey = c.MarkerKey[:16] },
		"anchor":    func(c *CoordinatorConfig) { c.AnchorKey = &AnchorKey{} },
		"policy":    func(c *CoordinatorConfig) { c.Policy = Policy{} },
		"limits":    func(c *CoordinatorConfig) { c.Limits.MaxWaiters = -1 },
		"content":   func(c *CoordinatorConfig) { c.Limits.MaxSummaryContentBytes = c.Limits.MaxSummaryResponseBytes },
	} {
		cfg := baseConfig(t)
		mutate(&cfg)
		if _, err := NewSessionCoordinator(cfg); !errors.Is(err, ErrCoordinatorConfig) {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
}

func baseConfig(t testing.TB) CoordinatorConfig {
	log := &acqLog{}
	native, pro := &fakePool{name: "native", log: log}, &fakePool{name: "pro", log: log}
	return CoordinatorConfig{
		Stateless: NewStateless(Policy{state: LegacyStatePending}, testMarkerKey),
		Policy:    Policy{state: LegacyStatePending}, MarkerKey: testMarkerKey, AnchorKey: testAnchorKey(t),
		Summaries: map[provider.Kind]SummaryGenerator{
			provider.KindAnthropic: &fakeGen{pool: native, fn: returning(handoffDoc("a"))},
			provider.KindOpenAI:    &fakeGen{pool: pro, fn: returning(handoffDoc("c"))},
		},
		Handoff:            &fakePool{name: "handoff", log: log},
		RecordSummaryUsage: func(context.Context, SummaryUsage) {},
		Limits:             DefaultLimits(),
	}
}

func TestPrepareDefaultLimitsMatchSpec(t *testing.T) {
	l := DefaultLimits()
	if l.MaxEntries != 1024 || l.MaxBytes != 32<<20 || l.TTL != 24*time.Hour || l.MaxWaiters != 4 ||
		l.MaxSummaryContentBytes != 64<<10 || l.MaxSummaryResponseBytes != 256<<10 || l.SummaryTimeout != 60*time.Second {
		t.Fatalf("defaults %+v", l)
	}
}

// ---- first binding, same provider, switches ----

func TestPrepareFirstBindingInitializesOnAcceptance(t *testing.T) {
	h := newCoord(t)
	in := h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	p, err := h.c.PrepareInference(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if st := h.stateOf("key-1", sessA); st.bound || st.generation != 0 || st.refs != 1 {
		t.Fatalf("pre-commit state %+v", st)
	}
	w := &commitWriter{}
	if got := p.Observer().CommitResponse(bindingFor(in.Target), w.dc()); got != provider.AcceptCommitted {
		t.Fatalf("commit %q", got)
	}
	p.Observer().Finished(provider.PostComplete)
	p.Release()
	st := h.stateOf("key-1", sessA)
	if !st.bound || st.binding != bindingFor(in.Target) || st.generation != 1 || st.bridge != "" || st.refs != 0 {
		t.Fatalf("post-commit state %+v", st)
	}
	if h.anth.count()+h.codex.count() != 0 {
		t.Fatal("first binding generated a summary")
	}
	if r := h.reportList(); len(r) != 1 || r[0] != (HandoffReport{Direction: DirectionNone, Outcome: HandoffNotNeeded, Failure: HandoffFailureNone}) {
		t.Fatalf("reports %+v", r)
	}
	h.quiescent()
}

func TestPrepareSameProviderModelChangeUpdatesBindingOnly(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	body := conv("claude-b", user("one"), assistant("r"), user("two"))
	got := h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-b"), body))
	if got != body {
		t.Fatalf("same-provider body changed: %s", got)
	}
	st := h.stateOf("key-1", sessA)
	if st.binding.RequestedModel != "claude-b" || st.generation != 2 || h.anth.count() != 0 {
		t.Fatalf("state %+v gens=%d", st, h.anth.count())
	}
	// Codex overflow within one provider segment is also only a binding update.
	h.mustCommit(h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	h.mustCommit(h.input(sessB, "key-1", codexTarget("alias-y"), conv("alias-y", user("one"), assistant("r"), user("two"))))
	if h.codex.count()+h.anth.count() != 0 || h.stateOf("key-1", sessB).binding.RequestedModel != "alias-y" {
		t.Fatal("codex model change generated a summary")
	}
	h.quiescent()
}

func TestSwitchAnthropicToOpenAIGeneratesAndInjects(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	sig := mintTestMarker(t, testMarkerKey)
	body := conv("alias-x", user("one"), thinkingAssistant("a1", sig), user("two"))
	in := h.input(sessA, "key-1", codexTarget("alias-x"), body)
	got := h.mustCommit(in)
	doc := handoffDoc("from anthropic")
	want := conv("alias-x", user("one"), `{"role":"assistant","content":[{"type":"text","text":"a1"}]}`,
		`{"role":"user","content":[{"type":"text","text":"two"},`+bridgeBlock(doc)+`]}`)
	if got != want {
		t.Fatalf("dispatch body\n got %s\nwant %s", got, want)
	}
	if h.anth.count() != 1 || h.codex.count() != 0 {
		t.Fatalf("generator calls anth=%d codex=%d", h.anth.count(), h.codex.count())
	}
	last := h.anth.last
	if last.Source != bindingFor(anthropicTarget("claude-a")) || last.ParentRequestID != "req-parent" ||
		h.anth.conv != body || h.anth.prior != "" || last.NativeHeaders == nil {
		t.Fatalf("summary input %+v conv=%q prior=%q", last, h.anth.conv, h.anth.prior)
	}
	st := h.stateOf("key-1", sessA)
	if st.binding != bindingFor(in.Target) || st.bridge != doc || st.pending || st.generation != 2 || !st.anchor.Valid() || st.anchor.Ordinal() != 2 {
		t.Fatalf("state %+v", st)
	}
	if h.storeBytes() <= 0 {
		t.Fatal("active bridge not accounted")
	}
	r := h.reportList()
	if r[len(r)-1] != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffGenerated, Failure: HandoffFailureNone}) {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	h.quiescent()
}

func TestSwitchOpenAIToAnthropicCarriesPriorBridgeAndReplaces(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a1"), user("two"))))
	first := handoffDoc("from anthropic")
	// Back to Anthropic: the Codex source summarizes with the active bridge.
	body := conv("claude-a", user("one"), assistant("a1"), user("two"), assistant("a2"), user("three"))
	in := h.input(sessA, "key-1", anthropicTarget("claude-a"), body)
	got := h.mustCommit(in)
	second := handoffDoc("from codex")
	if h.codex.count() != 1 || h.codex.prior != first || h.codex.last.NativeHeaders != nil ||
		h.codex.last.Source != bindingFor(codexTarget("alias-x")) {
		t.Fatalf("codex summary input prior=%q src=%+v", h.codex.prior, h.codex.last.Source)
	}
	if !strings.Contains(got, bridgeBlock(second)) || strings.Contains(got, jsonEscapeForTest(first)) {
		t.Fatalf("dispatch body %s", got)
	}
	st := h.stateOf("key-1", sessA)
	if st.bridge != second || st.anchor.Ordinal() != 4 || st.binding.Provider != provider.KindAnthropic || st.generation != 3 {
		t.Fatalf("state %+v", st)
	}
	if r := h.reportList(); r[len(r)-1].Direction != DirectionOpenAIToAnthropic || r[len(r)-1].Outcome != HandoffGenerated {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	h.quiescent()
}

func TestSwitchRepeatedKeepsOneBridgeAndExactAccounting(t *testing.T) {
	h := newCoord(t)
	msgs := []string{user("u0")}
	targets := []Target{anthropicTarget("claude-a"), codexTarget("alias-x"), anthropicTarget("claude-a"), codexTarget("alias-x"), anthropicTarget("claude-a")}
	for i, target := range targets {
		h.mustCommit(h.input(sessA, "key-1", target, conv(target.RequestedModel, msgs...)))
		st := h.stateOf("key-1", sessA)
		if i > 0 && (st.bridge == "" || h.storeBytes() != int64(len(st.bridge))) {
			t.Fatalf("switch %d: bridge=%q bytes=%d", i, st.bridge, h.storeBytes())
		}
		msgs = append(msgs, assistant(fmt.Sprintf("a%d", i)), user(fmt.Sprintf("u%d", i+1)))
	}
	if h.anth.count() != 2 || h.codex.count() != 2 {
		t.Fatalf("generations anth=%d codex=%d", h.anth.count(), h.codex.count())
	}
	if len(h.usageList()) != 4 {
		t.Fatalf("usage rows %d", len(h.usageList()))
	}
	h.quiescent()
}

func TestSwitchFailedOpenCandidatesAreExplicitNone(t *testing.T) {
	cases := map[string]struct {
		fn      func(context.Context, SummaryInput) (SummaryResult, error)
		failure HandoffFailure
		usage   int
	}{
		"invalid-output": {returning(`{"version":1}`), HandoffFailureInvalidOutput, 1},
		"prose":          {returning("Sure! " + handoffDoc("x")), HandoffFailureInvalidOutput, 1},
		"provider-error": {func(context.Context, SummaryInput) (SummaryResult, error) {
			return SummaryResult{Usage: testUsage()}, errors.New("upstream 500")
		}, HandoffFailureProvider, 1},
		"schema-error-no-usage": {func(context.Context, SummaryInput) (SummaryResult, error) {
			return SummaryResult{Body: []byte("x")}, ErrSummarySchema
		}, HandoffFailureInvalidOutput, 0},
		"timeout": {func(ctx context.Context, _ SummaryInput) (SummaryResult, error) {
			<-ctx.Done()
			return SummaryResult{}, ctx.Err()
		}, HandoffFailureTimeout, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.SummaryTimeout = 20 * time.Millisecond })
			h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
			// A prior bridge exists from an earlier successful switch.
			h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
			h.codex.fn = tc.fn
			sig := mintTestMarker(t, testMarkerKey)
			body := conv("claude-a", user("one"), assistant("a"), user("two"), thinkingAssistant("b", sig), user("three"))
			got := h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), body))
			want := conv("claude-a", user("one"), assistant("a"), user("two"), `{"role":"assistant","content":[{"type":"text","text":"b"}]}`, user("three"))
			if got != want {
				t.Fatalf("fail-open body\n got %s\nwant %s", got, want)
			}
			st := h.stateOf("key-1", sessA)
			if st.bridge != "" || st.binding.Provider != provider.KindAnthropic || st.pending || h.storeBytes() != 0 {
				t.Fatalf("explicit none must clear the bridge: %+v bytes=%d", st, h.storeBytes())
			}
			r := h.reportList()
			if r[len(r)-1] != (HandoffReport{Direction: DirectionOpenAIToAnthropic, Outcome: HandoffFailedOpen, Failure: tc.failure}) {
				t.Fatalf("report %+v", r[len(r)-1])
			}
			if n := len(h.usageList()); n != 1+tc.usage {
				t.Fatalf("usage rows %d", n)
			}
			h.quiescent()
		})
	}
}

func TestSwitchNoEligibleUserMessageSkipsSummary(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	body := conv("alias-x", user("one"), assistant("tail"))
	body = strings.Replace(body, user("one"), `{"role":"user","content":null}`, 1)
	got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if h.anth.count() != 0 || strings.Contains(got, bridgeTag) {
		t.Fatalf("summary generated without an eligible user message")
	}
	if st := h.stateOf("key-1", sessA); st.bridge != "" || st.binding.Provider != provider.KindOpenAI {
		t.Fatalf("state %+v", st)
	}
	r := h.reportList()
	if r[len(r)-1] != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffFailedOpen, Failure: HandoffFailureAnchorMissing}) {
		t.Fatalf("report %+v", r[len(r)-1])
	}
}

func TestSwitchToolLoopReappliesBridgeAtAnchor(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	doc := handoffDoc("from anthropic")
	toolUse := `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}`
	toolResult := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}`
	body := conv("alias-x", user("one"), assistant("a"), user("two"), toolUse, toolResult)
	got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	want := conv("alias-x", user("one"), assistant("a"), `{"role":"user","content":[{"type":"text","text":"two"},`+bridgeBlock(doc)+`]}`, toolUse, toolResult)
	if got != want {
		t.Fatalf("tool loop body\n got %s\nwant %s", got, want)
	}
	if h.anth.count() != 1 {
		t.Fatal("same-provider tool loop regenerated")
	}
	if st := h.stateOf("key-1", sessA); st.bridge != doc || st.generation != 3 {
		t.Fatalf("state %+v", st)
	}
}

func TestBridgeSuspendedThenReapplied(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	doc := handoffDoc("from anthropic")
	// Compaction/pruning: the anchored message changed. The bridge is
	// suspended, never relocated, and the request is otherwise unchanged.
	pruned := conv("alias-x", user("summary of earlier"), assistant("a"), user("TWO"), assistant("b"), user("three"))
	if got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), pruned)); got != pruned {
		t.Fatalf("suspended body changed: %s", got)
	}
	if st := h.stateOf("key-1", sessA); st.bridge != doc {
		t.Fatalf("suspended bridge not retained: %+v", st)
	}
	r := h.reportList()
	if r[len(r)-1].Failure != HandoffFailureAnchorMismatch {
		t.Fatalf("suspension report %+v", r[len(r)-1])
	}
	short := conv("alias-x", user("one"))
	if got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), short)); got != short {
		t.Fatalf("absent-anchor body changed: %s", got)
	}
	// The exact original ordinal and HMAC reapply it.
	exact := conv("alias-x", user("one"), assistant("a"), user("two"), assistant("b"), user("three"))
	if got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), exact)); !strings.Contains(got, bridgeBlock(doc)) {
		t.Fatalf("exact anchor not reapplied: %s", got)
	}
	if h.anth.count() != 1 {
		t.Fatal("suspension regenerated")
	}
}

func TestSwitchSummaryUsageAttributedToSource(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	in := h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"), assistant("a"), user("two")))
	in.ParentRequestID = "req-77"
	h.mustCommit(in)
	u := h.usageList()
	if len(u) != 1 || u[0].Source != bindingFor(codexTarget("alias-x")) || u[0].ParentRequestID != "req-77" || u[0].Usage != *testUsage() {
		t.Fatalf("usage %+v", u)
	}
	// An invalid observation is never recorded.
	h.anth.fn = func(context.Context, SummaryInput) (SummaryResult, error) {
		return SummaryResult{Body: []byte(handoffDoc("z")), Usage: &provider.UsageObservation{Input: -1, Status: 200}}, nil
	}
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"), assistant("b"), user("c"))))
	if len(h.usageList()) != 1 {
		t.Fatal("invalid usage recorded")
	}
}

func TestSwitchSummaryBodyZeroedOnEveryPath(t *testing.T) {
	var kept [][]byte
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.anth.fn = func(context.Context, SummaryInput) (SummaryResult, error) {
		b := []byte("not json " + handoffDoc("x"))
		kept = append(kept, b)
		return SummaryResult{Body: b}, nil
	}
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if len(kept) != 1 || !bytes.Equal(kept[0], make([]byte, len(kept[0]))) {
		t.Fatalf("invalid summary body not zeroed: %q", kept)
	}
}

func TestPrepareRejectsInvalidInput(t *testing.T) {
	h := newCoord(t)
	in := h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	in.ClientKeyID = ""
	if _, err := h.c.PrepareInference(context.Background(), in); !errors.Is(err, ErrPrepareInput) {
		t.Fatalf("err %v", err)
	}
	if _, err := h.c.ProjectForCount(context.Background(), in); !errors.Is(err, ErrPrepareInput) {
		t.Fatalf("count err %v", err)
	}
	var nilCoord *SessionCoordinator
	if _, err := nilCoord.PrepareInference(context.Background(), in); err == nil {
		t.Fatal("nil coordinator")
	}
}

func TestPrepareLegacyAmbiguousIs409AndStateUnchanged(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	before := h.stateOf("key-1", sessA)
	legacy := strings.Repeat("a", 64)
	body := conv("claude-a", user("one"), thinkingAssistant("x", legacy), user("two"))
	if _, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), body)); !errors.Is(err, ErrLegacyThinkingProvenanceUnavailable) {
		t.Fatalf("err %v", err)
	}
	if after := h.stateOf("key-1", sessA); after != before {
		t.Fatalf("state changed %+v -> %+v", before, after)
	}
	h.quiescent()
}

func TestPrepareCanonicalizationLimitIsRequestInvalid(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	dup := `{"role":"user","content":"two","content":"dup"}`
	_, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), dup)))
	if err == nil || !IsRequestInvalid(err) {
		t.Fatalf("err %v", err)
	}
	if IsRequestInvalid(errors.New("x")) || IsRequestInvalid(ErrLegacyThinkingProvenanceUnavailable) {
		t.Fatal("IsRequestInvalid too broad")
	}
	h.quiescent()
}

func TestSwitchCandidateRetainsExactlyReservedBytes(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	doc := handoffDoc("short")
	var returned []byte
	h.anth.fn = func(context.Context, SummaryInput) (SummaryResult, error) {
		// Like the real generators: a fixed content-bound capacity buffer.
		returned = make([]byte, len(doc), 64<<10)
		copy(returned, doc)
		return SummaryResult{Body: returned, Usage: testUsage()}, nil
	}
	body := conv("alias-x", user("one"), assistant("a"), user("two"))
	h.serve(h.input(sessA, "key-1", codexTarget("alias-x"), body), false)
	check := func(stage string, b *bridgeBuf) {
		if b == nil || cap(b.buf) != len(doc) || b.reserved != int64(cap(b.buf)) || h.storeBytes() != b.reserved || string(b.doc) != doc {
			t.Fatalf("%s: retained cap/reservation mismatch", stage)
		}
	}
	e := h.c.store.entries[sessionKey{"key-1", sessA, ""}]
	check("pending", e.st.pending.candidate)
	for _, c := range returned[:cap(returned)] {
		if c != 0 {
			t.Fatal("generator buffer not zeroed after the exact copy")
		}
	}
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	check("active", e.st.bridge)
}

func TestSwitchSummaryErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want HandoffFailure
	}{
		{provider.Error("summary_capacity_exhausted"), HandoffFailureCapacity},
		{provider.Error("summary_output_invalid"), HandoffFailureInvalidOutput},
		{fmt.Errorf("wrapped: %w", provider.Error("summary_output_invalid")), HandoffFailureInvalidOutput},
		{ErrSummarySchema, HandoffFailureInvalidOutput},
		{provider.Error("summary_upstream_status"), HandoffFailureProvider},
		{provider.Error("summary_transport_failed"), HandoffFailureProvider},
		{errors.New("other"), HandoffFailureProvider},
		{context.DeadlineExceeded, HandoffFailureTimeout},
		// F-201/F-104: the summary request could not be built from the
		// incoming conversation, so the source provider was never called.
		// These used to be reported as "provider".
		{ErrSourceSummaryInput, HandoffFailureInvalidRequest},
		{fmt.Errorf("wrapped: %w", ErrSourceSummaryInput), HandoffFailureInvalidRequest},
		{provider.Error("summary_input_invalid"), HandoffFailureInvalidRequest},
		{provider.Error("summary_request_too_large"), HandoffFailureInvalidRequest},
		{ErrLegacyThinkingProvenanceUnavailable, HandoffFailureInvalidRequest},
		{ErrBuilderOverflow, HandoffFailureInvalidRequest},
		{ErrScanSyntax, HandoffFailureInvalidRequest},
		{ErrScanDuplicateKey, HandoffFailureInvalidRequest},
		{ErrScanDepth, HandoffFailureInvalidRequest},
		{ErrScanObjectMembers, HandoffFailureInvalidRequest},
		{ErrScanTotalMembers, HandoffFailureInvalidRequest},
		{ErrScanUTF8, HandoffFailureInvalidRequest},
		{ErrScanControl, HandoffFailureInvalidRequest},
		{ErrScanOffset, HandoffFailureInvalidRequest},
		{ErrScanRead, HandoffFailureInvalidRequest},
	} {
		h := newCoord(t)
		h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
		h.anth.fn = func(context.Context, SummaryInput) (SummaryResult, error) { return SummaryResult{}, tc.err }
		h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
		r := h.reportList()
		if got := r[len(r)-1]; got != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffFailedOpen, Failure: tc.want}) {
			t.Fatalf("%v: report %+v", tc.err, got)
		}
	}
}

// TestHandoffUsageSinkPanicsAreContained proves the optional diagnostic and
// metering sinks (summary usage, handoff report, terminal event) can panic
// without changing the prepared request, stranding a gate, pin, capacity
// token, or summary buffer, or reaching the caller.
func TestHandoffUsageSinkPanicsAreContained(t *testing.T) {
	h := newCoord(t, func(cfg *CoordinatorConfig) {
		cfg.RecordSummaryUsage = func(context.Context, SummaryUsage) { panic("usage sink") }
		cfg.OnHandoff = func(context.Context, HandoffReport) { panic("handoff sink") }
		cfg.OnTerminal = func(context.Context, TerminalEvent) { panic("terminal sink") }
	})
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if !strings.Contains(got, jsonEscapeForTest(handoffDoc("from anthropic"))) {
		t.Fatalf("summary not injected despite sink panics: %s", got)
	}
	if st := h.stateOf("key-1", sessA); st.binding != bindingFor(codexTarget("alias-x")) || st.bridge == "" {
		t.Fatalf("state after sink panics = %+v", st)
	}
	// The stateless agent branch reports disabled; its sink panic is contained too.
	in := h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	in.Request.Header.Set("X-Claude-Code-Agent-Id", "agent-1")
	h.mustCommit(in)
	h.quiescent()
}

// TestHandoffUsageAttributesSourceBindingAndParentForBothDirections proves a
// summary usage row always carries the committed source binding that
// generated it and the initiating target request as its parent.
func TestHandoffUsageAttributesSourceBindingAndParentForBothDirections(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	toCodex := h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two")))
	toCodex.ParentRequestID = "req-to-codex"
	h.mustCommit(toCodex)
	toClaude := h.input(sessA, "key-1", anthropicTarget("claude-b"), conv("claude-b", user("one"), assistant("a"), user("two"), assistant("b"), user("three")))
	toClaude.ParentRequestID = "req-to-claude"
	h.mustCommit(toClaude)
	u := h.usageList()
	if len(u) != 2 ||
		u[0].Source != bindingFor(anthropicTarget("claude-a")) || u[0].ParentRequestID != "req-to-codex" ||
		u[1].Source != bindingFor(codexTarget("alias-x")) || u[1].ParentRequestID != "req-to-claude" {
		t.Fatalf("usage = %+v", u)
	}
	// A failed summary with no valid usage object writes no handoff row.
	h.codex.fn = func(context.Context, SummaryInput) (SummaryResult, error) {
		return SummaryResult{}, errors.New("provider failure")
	}
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"), assistant("b"), user("three"), assistant("c"), user("four"))))
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-b"), conv("claude-b", user("one"), assistant("a"), user("two"), assistant("b"), user("three"), assistant("c"), user("four"), assistant("d"), user("five"))))
	if len(h.usageList()) != 3 {
		t.Fatalf("usage rows = %d, want 3 (the failed codex-source summary writes none)", len(h.usageList()))
	}
	h.quiescent()
}

// TestLifecycleCloseWaitsForReleasePurgesAndRejectsNewWork proves shutdown
// order inside the coordinator: Close refuses new preparations at once,
// waits for in-flight prepared requests and count projections, then zeroes
// every bridge and both keys exactly once.
func TestLifecycleCloseWaitsForReleasePurgesAndRejectsNewWork(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	st := h.stateOf("key-1", sessA)
	if st.bridge == "" {
		t.Fatal("no bridge to purge")
	}
	h.c.store.mu.Lock()
	bridge := h.c.store.entries[sessionKey{clientKey: "key-1", session: sessA}].st.bridge.buf
	h.c.store.mu.Unlock()

	inflight, err := h.c.PrepareInference(context.Background(), h.input(sessB, "key-2", anthropicTarget("claude-a"), conv("claude-a", user("x"))))
	if err != nil {
		t.Fatal(err)
	}
	count, err := h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	// Close cannot finish while work is in flight.
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.c.Close(short); !errors.Is(err, ErrCoordinatorBusy) {
		t.Fatalf("Close with in-flight work = %v", err)
	}
	if _, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))); !errors.Is(err, ErrCoordinatorClosed) {
		t.Fatalf("prepare after close = %v", err)
	}
	if _, err := h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))); !errors.Is(err, ErrCoordinatorClosed) {
		t.Fatalf("count after close = %v", err)
	}
	if !bytes.Contains(bridge, []byte("from anthropic")) {
		t.Fatal("state purged while work was in flight")
	}
	// A busy Close is final: it keeps its first result.
	count.Release()
	inflight.Observer().Reject(provider.FailureUpstreamStatus)
	inflight.Release()
	if err := h.c.Close(context.Background()); !errors.Is(err, ErrCoordinatorBusy) {
		t.Fatalf("second Close = %v", err)
	}

	// A fresh coordinator closed after release purges and zeroes.
	h2 := newCoord(t)
	h2.mustCommit(h2.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h2.mustCommit(h2.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	h2.c.store.mu.Lock()
	buf := h2.c.store.entries[sessionKey{clientKey: "key-1", session: sessA}].st.bridge.buf
	h2.c.store.mu.Unlock()
	if err := h2.c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, make([]byte, len(buf))) || len(h2.c.store.entries) != 0 || h2.storeBytes() != 0 {
		t.Fatal("Close did not zero and evict session state")
	}
	if !bytes.Equal(h2.c.markerKey, make([]byte, len(h2.c.markerKey))) || h2.c.anchorKey.Valid() {
		t.Fatal("Close did not zero the keys")
	}
	h2.quiescent()
}

// TestHandoffUsageDisabledModeTracksBindingsWithoutSummaries proves the
// emergency degraded mode: a provider switch strips foreign thinking and
// commits the new binding, but generates, stores, injects, and meters
// nothing, reporting the disabled outcome.
func TestHandoffUsageDisabledModeTracksBindingsWithoutSummaries(t *testing.T) {
	h := newCoord(t, func(cfg *CoordinatorConfig) { cfg.HandoffDisabled = true })
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	sig := mintTestMarker(t, testMarkerKey)
	got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), thinkingAssistant("a1", sig), user("two"))))
	want := conv("alias-x", user("one"), `{"role":"assistant","content":[{"type":"text","text":"a1"}]}`, user("two"))
	if got != want {
		t.Fatalf("disabled dispatch body\n got %s\nwant %s", got, want)
	}
	if h.anth.count() != 0 || h.codex.count() != 0 || len(h.usageList()) != 0 || h.storeBytes() != 0 {
		t.Fatal("disabled mode generated, stored, or metered a summary")
	}
	if st := h.stateOf("key-1", sessA); st.binding != bindingFor(codexTarget("alias-x")) || st.bridge != "" {
		t.Fatalf("disabled state = %+v", st)
	}
	r := h.reportList()
	if r[len(r)-1] != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffDisabled, Failure: HandoffFailureNone}) {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	h.quiescent()
}
