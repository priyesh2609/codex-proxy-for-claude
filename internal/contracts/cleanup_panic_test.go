package contracts_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/gateway"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// panicStage names the acquisition boundary right after which the fault
// injector panics. Each stage is reached by a request of the matching
// shape through the real HTTP chain, gateway, and session coordinator.
type panicStage string

const (
	stageNone          panicStage = ""
	stageBody          panicStage = "slot+body"        // after the protected slot and bounded body
	stageSnapshot      panicStage = "snapshot"         // after the registry snapshot
	stageGate          panicStage = "gate+pin+builder" // in the handoff acquisition, after gate, pin, builder
	stageSemaphore     panicStage = "semaphore"        // after the handoff semaphore and source capacity
	stageSummaryBuffer panicStage = "summary-buffer"   // after the summary buffer is returned (usage sink)
	stageReservation   panicStage = "reservation"      // after the candidate reservation (handoff sink)
	stageClone         panicStage = "clone"            // after the dispatch clone and target capacity
	stageObserver      panicStage = "observer"         // after the observer accepted the commit
	stageCount         panicStage = "count-projection" // after the count projection
	stageStateless     panicStage = "stateless"        // after the stateless projection
)

type faultInjector struct {
	stage atomic.Value
	mu    sync.Mutex
	fired map[panicStage]int
}

func (f *faultInjector) set(stage panicStage) { f.stage.Store(stage) }

func (f *faultInjector) at(stage panicStage) {
	if current, _ := f.stage.Load().(panicStage); current == stage && stage != stageNone {
		f.mu.Lock()
		if f.fired == nil {
			f.fired = map[panicStage]int{}
		}
		f.fired[stage]++
		f.mu.Unlock()
		panic("injected fault at " + string(stage))
	}
}

func (f *faultInjector) firedCount(stage panicStage) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired[stage]
}

// countingPool is a non-blocking capacity pool with an outstanding count.
type countingPool struct {
	out    atomic.Int64
	faults *faultInjector
	stage  panicStage
}

type countingToken struct {
	pool *countingPool
	once sync.Once
	n    atomic.Int32
}

func (t *countingToken) Release() {
	if t.n.Add(1) > 1 {
		panic("capacity token released twice")
	}
	t.once.Do(func() { t.pool.out.Add(-1) })
}

func (p *countingPool) Acquire(ctx context.Context) (provider.CapacityToken, provider.CapacityResult) {
	if p.faults != nil {
		p.faults.at(p.stage)
	}
	if ctx.Err() != nil {
		return nil, provider.CapacityCanceled
	}
	p.out.Add(1)
	return &countingToken{pool: p}, provider.CapacityAcquired
}

// countingRegistry resolves one Codex alias and counts unreleased snapshots.
type countingRegistry struct {
	out    atomic.Int64
	faults *faultInjector
}

type countingSnapshot struct {
	registry *countingRegistry
	released atomic.Bool
}

const panicCodexAlias = "gpt-alias"

func (r *countingRegistry) Snapshot() modelregistry.Snapshot {
	r.out.Add(1)
	return &countingSnapshot{registry: r}
}

func (s *countingSnapshot) Resolve(model string, _ *credentials.Subscription) (modelregistry.Selection, bool) {
	s.registry.faults.at(stageSnapshot)
	if model != panicCodexAlias {
		return modelregistry.Selection{}, false
	}
	return modelregistry.Selection{RequestedID: model, CanonicalAlias: model,
		Targets: []modelregistry.Target{{Subscription: credentials.Pro, ModelID: "gpt-5", Weight: 1}}, Fingerprint: [32]byte{9}}, true
}

func (s *countingSnapshot) Range(*credentials.Subscription, func(modelregistry.ModelView) bool) {}

func (s *countingSnapshot) Detail(string, *credentials.Subscription) (modelregistry.ModelView, bool) {
	return nil, false
}

func (s *countingSnapshot) Release() {
	if !s.released.CompareAndSwap(false, true) {
		panic("snapshot released twice")
	}
	s.registry.out.Add(-1)
}

// panicGenerator is a summary generator that, like the real ones, takes its
// source provider's capacity inside Generate.
type panicGenerator struct {
	pool   *countingPool
	faults *faultInjector
}

func (g *panicGenerator) Generate(ctx context.Context, _ transition.SummaryInput) (transition.SummaryResult, error) {
	token, result := g.pool.Acquire(ctx)
	if result != provider.CapacityAcquired {
		return transition.SummaryResult{}, provider.Error("summary_capacity_exhausted")
	}
	defer token.Release()
	g.faults.at(stageSemaphore)
	doc := `{"version":1,"objective":"x","established_facts":[],"decisions":[],"constraints":[],"completed_work":[],` +
		`"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`
	return transition.SummaryResult{Body: []byte(doc), Usage: &provider.UsageObservation{Input: 1, Output: 1, Status: 200}}, nil
}

// panicAdapter takes its target capacity, keeps the body view it was lent
// (to prove it is released), and commits through the observer.
type panicAdapter struct {
	binding func(transition.Target) provider.Binding
	pool    *countingPool
	faults  *faultInjector
	mu      sync.Mutex
	views   []provider.BodyView
}

func (a *panicAdapter) Serve(ctx context.Context, w http.ResponseWriter, _ *http.Request, body provider.BodyView,
	target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
	token, result := a.pool.Acquire(ctx)
	if result != provider.CapacityAcquired {
		if observer.Reject(provider.FailureTransport) == provider.RejectRecorded {
			w.WriteHeader(http.StatusTooManyRequests)
		}
		return provider.Outcome{Failure: provider.FailureTransport}
	}
	defer token.Release()
	a.mu.Lock()
	a.views = append(a.views, body)
	a.mu.Unlock()
	a.faults.at(stageClone)
	a.faults.at(stageStateless)
	committed := false
	accepted := observer.CommitResponse(a.binding(target), provider.DownstreamCommit{
		WriteHeader: func() { committed = true; w.WriteHeader(http.StatusOK) },
		Committed:   func() bool { return committed },
	})
	if accepted != provider.AcceptCommitted {
		return provider.Outcome{Failure: provider.FailureCanceled}
	}
	_, _ = io.WriteString(w, "partial")
	http.NewResponseController(w).Flush()
	a.faults.at(stageObserver)
	return provider.Outcome{Accepted: true, Status: http.StatusOK, PostCommit: provider.PostComplete}
}

type panicCounter struct {
	faults *faultInjector
	mu     sync.Mutex
	views  []provider.BodyView
}

func (c *panicCounter) Count(_ context.Context, w http.ResponseWriter, _ *http.Request, body provider.BodyView,
	_ transition.Target, _ *modelregistry.Selection) provider.RelayResult {
	c.mu.Lock()
	c.views = append(c.views, body)
	c.mu.Unlock()
	c.faults.at(stageCount)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"input_tokens":1}`)
	return provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityNotRequired, Status: http.StatusOK}
}

type nativeListing struct{}

func (nativeListing) Discover(context.Context, *http.Request) provider.DiscoveryResult {
	return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted}
}

func (nativeListing) ServeDetail(_ context.Context, w http.ResponseWriter, _ *http.Request, _ string) provider.RelayResult {
	w.WriteHeader(http.StatusNotFound)
	return provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: http.StatusNotFound}
}

type staticHeaders struct{}

func (staticHeaders) Apply(http.Header) error { return nil }

type staticKeys struct{}

func (staticKeys) Lookup(_ context.Context, token string) (*clientkeys.Record, error) {
	if token != "cdx_"+strings.Repeat("A", 32) {
		return nil, provider.Error("unknown key")
	}
	return &clientkeys.Record{ID: "key-1", User: "u", Device: "d", Application: "a"}, nil
}

// panicRig is one composed runtime slice served over a real loopback
// connection.
type panicRig struct {
	t                                   *testing.T
	faults                              *faultInjector
	registry                            *countingRegistry
	handoff, native, codex              *countingPool
	nativeAdapter, codexAdapter         *panicAdapter
	counter                             *panicCounter
	server                              *httptest.Server
	client                              *http.Client
	mu                                  sync.Mutex
	terminals                           map[string]int
	outerViews                          []provider.BodyView
	coordinator                         *transition.SessionCoordinator
	usageSinkCalls, handoffSinkReported atomic.Int32
}

func newPanicRig(t *testing.T) *panicRig {
	t.Helper()
	faults := &faultInjector{}
	faults.set(stageNone)
	r := &panicRig{t: t, faults: faults, terminals: map[string]int{}}
	r.registry = &countingRegistry{faults: faults}
	r.handoff = &countingPool{faults: faults, stage: stageGate}
	r.native, r.codex = &countingPool{}, &countingPool{}
	anthropicBinding := func(target transition.Target) provider.Binding {
		return provider.Binding{Provider: provider.KindAnthropic, RequestedModel: target.RequestedModel,
			ActualModel: target.RequestedModel, AccountRoute: provider.RouteActiveOAuth}
	}
	codexBinding := func(target transition.Target) provider.Binding {
		return provider.Binding{Provider: provider.KindOpenAI, RequestedModel: target.RequestedModel,
			ActualModel: "gpt-5", AccountRoute: provider.RoutePro, Subscription: credentials.Pro}
	}
	r.nativeAdapter = &panicAdapter{binding: anthropicBinding, pool: r.native, faults: faults}
	r.codexAdapter = &panicAdapter{binding: codexBinding, pool: r.codex, faults: faults}
	r.counter = &panicCounter{faults: faults}

	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	markerKey := bytes.Repeat([]byte{'m'}, 32)
	anchorKey, err := transition.NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{'a'}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := transition.NewSessionCoordinator(transition.CoordinatorConfig{
		Stateless: transition.NewStateless(policy, markerKey), Policy: policy, MarkerKey: markerKey, AnchorKey: anchorKey,
		Summaries: map[provider.Kind]transition.SummaryGenerator{
			provider.KindAnthropic: &panicGenerator{pool: r.native, faults: faults},
			provider.KindOpenAI:    &panicGenerator{pool: r.codex, faults: faults},
		},
		Handoff: r.handoff,
		RecordSummaryUsage: func(context.Context, transition.SummaryUsage) {
			r.usageSinkCalls.Add(1)
			faults.at(stageSummaryBuffer)
		},
		OnHandoff: func(context.Context, transition.HandoffReport) {
			r.handoffSinkReported.Add(1)
			faults.at(stageReservation)
		},
		OnTerminal: func(ctx context.Context, _ transition.TerminalEvent) {
			id, _ := httpserver.RequestIDFromContext(ctx)
			r.mu.Lock()
			r.terminals[id]++
			r.mu.Unlock()
		},
		Limits: transition.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.coordinator = coordinator
	gw, err := gateway.New(gateway.Config{
		Registry: r.registry, Coordinator: coordinator, Native: r.nativeAdapter, Codex: r.codexAdapter,
		Discovery: nativeListing{}, Detail: nativeListing{}, NativeCounter: r.counter, CodexCounter: r.counter,
		NativeHeaders: func(*http.Request) transition.NativeHeaderView { return staticHeaders{} },
		Body:          httpserver.BodyFromContext,
		ClientKeyID: func(ctx context.Context) (string, bool) {
			record, ok := httpserver.ClientKeyFromContext(ctx)
			return record.ID, ok
		},
		RequestID:               httpserver.RequestIDFromContext,
		RegisterPanicTerminator: httpserver.RegisterPanicTerminator,
	})
	if err != nil {
		t.Fatal(err)
	}
	outer := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if view, ok := httpserver.BodyFromContext(req.Context()); ok {
			r.mu.Lock()
			r.outerViews = append(r.outerViews, view)
			r.mu.Unlock()
		}
		faults.at(stageBody)
		gw.ServeHTTP(w, req)
	})
	r.server = httptest.NewServer(httpserver.NewHandlerWithOptions(health.NewRegistry(), 1<<20, httpserver.HandlerOptions{
		Keys: staticKeys{}, Gateway: outer, ProtectedSlots: 2,
	}))
	r.client = &http.Client{Transport: &http.Transport{}}
	return r
}

func (r *panicRig) close() {
	r.server.Close()
	r.client.CloseIdleConnections()
	_ = r.coordinator.Close(context.Background())
}

func (r *panicRig) send(path, session, model string, turns ...string) (int, string, error) {
	messages := make([]string, 0, len(turns))
	for index, turn := range turns {
		role := "user"
		if index%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, `{"role":"`+role+`","content":"`+turn+`"}`)
	}
	body := `{"model":"` + model + `","max_tokens":8,"messages":[` + strings.Join(messages, ",") + `]}`
	request, err := http.NewRequest(http.MethodPost, r.server.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(httpserver.LocalKeyHeader, "cdx_"+strings.Repeat("A", 32))
	if session != "" {
		request.Header.Set("X-Claude-Code-Session-Id", session)
	}
	response, err := r.client.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	_, readErr := io.ReadAll(response.Body)
	return response.StatusCode, response.Header.Get("X-Request-ID"), readErr
}

// quiescent asserts every capacity token, snapshot, lent body view, and
// summary buffer path has been released exactly once.
func (r *panicRig) quiescent(stage panicStage) {
	r.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		outstanding := r.handoff.out.Load() + r.native.out.Load() + r.codex.out.Load() + r.registry.out.Load()
		if outstanding == 0 {
			break
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("%s: outstanding handoff=%d native=%d codex=%d snapshots=%d", stage,
				r.handoff.out.Load(), r.native.out.Load(), r.codex.out.Load(), r.registry.out.Load())
		}
		time.Sleep(time.Millisecond)
	}
	r.mu.Lock()
	views := append([]provider.BodyView(nil), r.outerViews...)
	r.mu.Unlock()
	for _, adapter := range []*panicAdapter{r.nativeAdapter, r.codexAdapter} {
		adapter.mu.Lock()
		views = append(views, adapter.views...)
		adapter.mu.Unlock()
	}
	r.counter.mu.Lock()
	views = append(views, r.counter.views...)
	r.counter.mu.Unlock()
	for _, view := range views {
		if view.Len() != 0 || view.Clone() != nil {
			r.t.Fatalf("%s: a lent body view or clone outlived its request", stage)
		}
	}
}

func (r *panicRig) terminalCount(requestID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.terminals[requestID]
}

func openFDs() int {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

// TestCleanupAfterInjectedPanic injects a panic immediately after every
// gate, pin, semaphore, body, reservation, clone, summary buffer, observer,
// connection, and snapshot acquisition, and asserts exactly-once release and
// zeroing, one terminal event per prepared inference, the fixed wire
// behavior (a local 500 before commitment, an aborted connection after),
// that the session is immediately usable again, and goroutine/FD
// convergence.
func TestCleanupAfterInjectedPanic(t *testing.T) {
	runtime.GC()
	baseGoroutines, baseFDs := runtime.NumGoroutine(), openFDs()
	r := newPanicRig(t)
	const session = "0f8fad5b-d9cb-469f-a165-70867728950e"
	switchTurns := []string{"one", "a", "two"}

	cases := []struct {
		stage    panicStage
		path     string
		session  string
		model    string
		turns    []string
		boundary bool // the session is first bound to Anthropic
		status   int  // 0: the committed connection is aborted
		terminal int  // terminal events for the faulted request
	}{
		{stageBody, "/anthropic/v1/messages", session, "claude-a", []string{"one"}, false, 500, 0},
		{stageSnapshot, "/anthropic/v1/messages", session, "claude-a", []string{"one"}, false, 500, 0},
		{stageGate, "/anthropic/v1/messages", session, panicCodexAlias, switchTurns, true, 500, 0},
		{stageSemaphore, "/anthropic/v1/messages", session, panicCodexAlias, switchTurns, true, 500, 0},
		{stageSummaryBuffer, "/anthropic/v1/messages", session, panicCodexAlias, switchTurns, true, 200, 1},
		{stageReservation, "/anthropic/v1/messages", session, panicCodexAlias, switchTurns, true, 200, 1},
		{stageClone, "/anthropic/v1/messages", session, panicCodexAlias, switchTurns, true, 500, 1},
		{stageObserver, "/anthropic/v1/messages", session, "claude-a", []string{"one"}, false, 0, 1},
		{stageCount, "/anthropic/v1/messages/count_tokens", session, panicCodexAlias, switchTurns, true, 500, 0},
		{stageStateless, "/anthropic/v1/messages", "", "claude-a", []string{"one"}, false, 500, 1},
	}
	for _, tc := range cases {
		if tc.boundary {
			r.faults.set(stageNone)
			// A fresh generation bound to Anthropic.
			if status, _, err := r.send("/anthropic/v1/messages", tc.session, "claude-a", "one"); err != nil || status != 200 {
				t.Fatalf("%s: binding request = %d %v", tc.stage, status, err)
			}
		}
		r.faults.set(tc.stage)
		status, requestID, err := r.send(tc.path, tc.session, tc.model, tc.turns...)
		r.faults.set(stageNone)
		// After commitment the connection is aborted: the client sees the
		// committed 200 prefix and a truncated body (or a transport error),
		// never a fabricated error envelope.
		if tc.status == 0 && err == nil && status != 200 {
			t.Fatalf("%s: aborted request status = %d", tc.stage, status)
		}
		if tc.status != 0 && (err != nil || status != tc.status) {
			t.Fatalf("%s: status=%d err=%v, want %d", tc.stage, status, err, tc.status)
		}
		if got := r.faults.firedCount(tc.stage); got != 1 {
			t.Fatalf("%s: injected fault fired %d times, want exactly 1", tc.stage, got)
		}
		r.quiescent(tc.stage)
		if requestID != "" {
			if got := r.terminalCount(requestID); got != tc.terminal {
				t.Fatalf("%s: terminal events = %d, want %d", tc.stage, got, tc.terminal)
			}
		}
		// The gate, pin, and session state were released: the same session
		// serves the next request normally, in either provider.
		if status, _, err := r.send("/anthropic/v1/messages", tc.session, "claude-a", "one", "b", "three"); err != nil || status != 200 {
			t.Fatalf("%s: follow-up = %d %v", tc.stage, status, err)
		}
		r.quiescent(tc.stage)
	}
	if r.usageSinkCalls.Load() == 0 || r.handoffSinkReported.Load() == 0 {
		t.Fatal("the summary and handoff sinks were never reached")
	}
	r.close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		goroutines, fds := runtime.NumGoroutine(), openFDs()
		if goroutines <= baseGoroutines+2 && (baseFDs < 0 || fds <= baseFDs+2) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no convergence: goroutines %d -> %d, fds %d -> %d", baseGoroutines, goroutines, baseFDs, fds)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
