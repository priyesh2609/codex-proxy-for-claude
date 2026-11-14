package gateway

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
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// ---- shared event-log fakes ----

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *eventLog) count(prefix string) int {
	n := 0
	for _, event := range l.list() {
		if strings.HasPrefix(event, prefix) {
			n++
		}
	}
	return n
}

// testBody is the outer-owned body view; invalidate models the outer
// middleware zeroing it after the protected handler returns.
type testBody struct {
	log  *eventLog
	name string
	mu   sync.RWMutex
	data []byte
	dead bool
}

func newTestBody(log *eventLog, name, data string) *testBody {
	return &testBody{log: log, name: name, data: []byte(data)}
}

func (b *testBody) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.dead {
		return 0
	}
	return len(b.data)
}

func (b *testBody) Reader() io.Reader {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.dead {
		return bytes.NewReader(nil)
	}
	return bytes.NewReader(b.data)
}

func (b *testBody) Clone() []byte {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.dead {
		return nil
	}
	return bytes.Clone(b.data)
}

func (b *testBody) valid() bool { return b.Len() > 0 }

func (b *testBody) invalidate() {
	b.mu.Lock()
	b.dead = true
	b.mu.Unlock()
	b.log.add(b.name + ".invalidate")
}

type fakeView struct{ id, json string }

func (v fakeView) ID() string { return v.id }
func (v fakeView) WriteJSON(w io.Writer) error {
	_, err := io.WriteString(w, v.json)
	return err
}

type fakeRegistry struct {
	log      *eventLog
	aliases  map[string]modelregistry.Selection
	records  []fakeView // sorted ascending by id
	acquired atomic.Int32
	current  atomic.Pointer[fakeSnapshot]
}

func (r *fakeRegistry) Snapshot() modelregistry.Snapshot {
	r.acquired.Add(1)
	r.log.add("snapshot.acquire")
	snapshot := &fakeSnapshot{registry: r}
	r.current.Store(snapshot)
	return snapshot
}

func (r *fakeRegistry) live() bool {
	snapshot := r.current.Load()
	return snapshot != nil && !snapshot.released.Load()
}

type fakeSnapshot struct {
	registry *fakeRegistry
	released atomic.Bool
}

func (s *fakeSnapshot) check(pin *credentials.Subscription) {
	if s.released.Load() {
		s.registry.log.add("snapshot.use-after-release")
	}
	if pin != nil {
		s.registry.log.add("snapshot.pinned-lookup")
	}
}

func (s *fakeSnapshot) Resolve(model string, pin *credentials.Subscription) (modelregistry.Selection, bool) {
	s.check(pin)
	selection, ok := s.registry.aliases[model]
	return selection, ok
}

func (s *fakeSnapshot) Range(pin *credentials.Subscription, yield func(modelregistry.ModelView) bool) {
	s.check(pin)
	for _, record := range s.registry.records {
		if !yield(record) {
			return
		}
	}
}

func (s *fakeSnapshot) Detail(model string, pin *credentials.Subscription) (modelregistry.ModelView, bool) {
	s.check(pin)
	for _, record := range s.registry.records {
		if record.id == model {
			return record, true
		}
	}
	return nil, false
}

func (s *fakeSnapshot) Release() {
	if !s.released.CompareAndSwap(false, true) {
		s.registry.log.add("snapshot.double-release")
		return
	}
	s.registry.log.add("snapshot.release")
}

// fakeObserver is the prepared transition observer.
type fakeObserver struct {
	log           *eventLog
	accept        provider.AcceptanceResult
	reject        provider.RejectionResult
	panicOnCommit bool
	commitHook    func() provider.AcceptanceResult
}

func (o *fakeObserver) CommitResponse(_ provider.Binding, commit provider.DownstreamCommit) provider.AcceptanceResult {
	o.log.add("observer.commit")
	if o.panicOnCommit {
		panic("observer callback panic")
	}
	result := o.accept
	if o.commitHook != nil {
		result = o.commitHook()
	}
	if result == provider.AcceptCommitted {
		commit.WriteHeader()
	}
	return result
}

func (o *fakeObserver) Reject(failure provider.FailureClass) provider.RejectionResult {
	o.log.add("observer.reject:" + string(failure))
	return o.reject
}

func (o *fakeObserver) Finished(outcome provider.PostCommitOutcome) {
	o.log.add("observer.finished:" + string(outcome))
}

func (o *fakeObserver) TerminateInternalPanic(committed bool) provider.PanicTermination {
	o.log.add(fmt.Sprintf("observer.terminate:%v", committed))
	if committed {
		return provider.PanicFinishedAfterAccept
	}
	return provider.PanicRejectedBeforeAccept
}

type fakePrepared struct {
	log      *eventLog
	body     *testBody
	observer provider.Observer
	panics   bool
}

func (p *fakePrepared) Body() provider.BodyView     { return p.body }
func (p *fakePrepared) Observer() provider.Observer { return p.observer }
func (p *fakePrepared) Release() {
	p.body.invalidate()
	p.log.add("prepared.release")
	if p.panics {
		panic("release panic")
	}
}

type fakeProjection struct {
	log  *eventLog
	body *testBody
}

func (p *fakeProjection) Body() provider.BodyView { return p.body }
func (p *fakeProjection) Release() {
	p.body.invalidate()
	p.log.add("projection.release")
}

type fakeCoordinator struct {
	log           *eventLog
	registry      *fakeRegistry
	observer      *fakeObserver
	prepareErr    error
	projectErr    error
	releasePanics bool
	mu            sync.Mutex
	inputs        []transition.PrepareInput
}

func (c *fakeCoordinator) record(event string, in transition.PrepareInput) {
	c.log.add(event)
	if !in.Valid() {
		c.log.add("coordinator.invalid-input")
	}
	if !c.registry.live() {
		c.log.add("coordinator.without-snapshot")
	}
	c.mu.Lock()
	c.inputs = append(c.inputs, in)
	c.mu.Unlock()
}

func (c *fakeCoordinator) PrepareInference(_ context.Context, in transition.PrepareInput) (transition.PreparedRequest, error) {
	c.record("coordinator.prepare", in)
	if c.prepareErr != nil {
		return nil, c.prepareErr
	}
	return &fakePrepared{log: c.log, body: newTestBody(c.log, "prepared.body", `{"model":"projected"}`), observer: c.observer, panics: c.releasePanics}, nil
}

func (c *fakeCoordinator) ProjectForCount(_ context.Context, in transition.PrepareInput) (transition.CountProjection, error) {
	c.record("coordinator.project", in)
	if c.projectErr != nil {
		return nil, c.projectErr
	}
	return &fakeProjection{log: c.log, body: newTestBody(c.log, "projection.body", `{"model":"projected"}`)}, nil
}

type serveFunc func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView,
	transition.Target, *modelregistry.Selection, provider.Observer) provider.Outcome

type adapterCall struct {
	target    transition.Target
	selection *modelregistry.Selection
	body      provider.BodyView
}

type fakeAdapter struct {
	log      *eventLog
	registry *fakeRegistry
	name     string
	serve    serveFunc
	calls    []adapterCall
}

func (a *fakeAdapter) Serve(ctx context.Context, w http.ResponseWriter, r *http.Request, body provider.BodyView,
	target transition.Target, selection *modelregistry.Selection, observer provider.Observer) provider.Outcome {
	a.log.add("adapter." + a.name)
	if !a.registry.live() || body.Len() == 0 {
		a.log.add("adapter.invalid-borrow")
	}
	a.calls = append(a.calls, adapterCall{target: target, selection: selection, body: body})
	return a.serve(ctx, w, r, body, target, selection, observer)
}

// acceptAndComplete is the ordinary accepted adapter path.
func acceptAndComplete(post provider.PostCommitOutcome) serveFunc {
	return func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		result := observer.CommitResponse(provider.Binding{Provider: target.Provider, RequestedModel: target.RequestedModel,
			ActualModel: target.RequestedModel, AccountRoute: provider.RouteActiveOAuth},
			provider.DownstreamCommit{WriteHeader: func() { w.WriteHeader(http.StatusOK) }, Committed: func() bool { return true }})
		if result != provider.AcceptCommitted {
			return provider.Outcome{Status: http.StatusOK, Failure: provider.FailureCanceled}
		}
		_, _ = io.WriteString(w, "ok")
		return provider.Outcome{Accepted: true, Status: http.StatusOK, PostCommit: post}
	}
}

type fakeCounter struct {
	log      *eventLog
	registry *fakeRegistry
	name     string
	status   int
	result   provider.RelayResult
	panics   bool
	calls    []adapterCall
	seen     []string // projected body bytes, read during the call
}

func (c *fakeCounter) Count(ctx context.Context, w http.ResponseWriter, _ *http.Request, body provider.BodyView,
	target transition.Target, selection *modelregistry.Selection) provider.RelayResult {
	c.log.add("capacity.acquire")
	defer c.log.add("capacity.release")
	c.log.add("count." + c.name)
	if !c.registry.live() || body.Len() == 0 || (selection != nil && !selection.Valid()) {
		c.log.add("count.invalid-borrow")
	}
	c.calls = append(c.calls, adapterCall{target: target, selection: selection, body: body})
	seen, _ := io.ReadAll(body.Reader())
	c.seen = append(c.seen, string(seen))
	if c.panics {
		panic("counter panic")
	}
	if c.status != 0 {
		w.WriteHeader(c.status)
	}
	return c.result
}

type fakeDiscovery struct {
	log    *eventLog
	result func() provider.DiscoveryResult
	panics bool
	calls  int
}

func (d *fakeDiscovery) Discover(context.Context, *http.Request) provider.DiscoveryResult {
	d.calls++
	d.log.add("discovery")
	if d.panics {
		panic("discovery panic")
	}
	return d.result()
}

type fakeCatalog struct {
	log      *eventLog
	records  [][2]string // id, record in the order Range yields
	released atomic.Int32
}

func (c *fakeCatalog) Len() int { return len(c.records) }
func (c *fakeCatalog) Range(yield func(id, record []byte) bool) {
	if c.released.Load() != 0 {
		c.log.add("catalog.use-after-release")
	}
	for _, record := range c.records {
		if !yield([]byte(record[0]), []byte(record[1])) {
			return
		}
	}
}
func (c *fakeCatalog) Release() {
	c.released.Add(1)
	c.log.add("catalog.release")
}

type fakeDetail struct {
	log    *eventLog
	models []string
}

func (d *fakeDetail) ServeDetail(_ context.Context, w http.ResponseWriter, _ *http.Request, model string) provider.RelayResult {
	d.log.add("detail.native")
	d.models = append(d.models, model)
	w.WriteHeader(http.StatusTeapot)
	return provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: http.StatusTeapot}
}

type fakeHeaders struct{}

func (fakeHeaders) Apply(http.Header) error { return nil }

type testBodyKey struct{}

const (
	codexAlias = "claude-codex-alias"
	sessionID  = "0f8fad5b-d9cb-469f-a165-70867728950e"
)

func codexSelection(id string) modelregistry.Selection {
	return modelregistry.Selection{RequestedID: id, CanonicalAlias: id,
		Targets:     []modelregistry.Target{{Subscription: credentials.Pro, ModelID: "gpt-5", Weight: 1}},
		Fingerprint: [32]byte{7}}
}

type harness struct {
	t           *testing.T
	log         *eventLog
	registry    *fakeRegistry
	observer    *fakeObserver
	coordinator *fakeCoordinator
	coord       transition.Coordinator // overrides coordinator when set (real coordinator tests)
	native      *fakeAdapter
	codex       *fakeAdapter
	nativeCount *fakeCounter
	codexCount  *fakeCounter
	discovery   *fakeDiscovery
	detail      *fakeDetail
	diagnostics []string
	terminators []func(bool)
	maxList     int
	handler     *Handler
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	log := &eventLog{}
	registry := &fakeRegistry{log: log, aliases: map[string]modelregistry.Selection{
		codexAlias:        codexSelection(codexAlias),
		"claude-callable": codexSelection("claude-callable"),
	}, records: []fakeView{
		{id: codexAlias, json: `{"id":"claude-codex-alias","type":"model"}`},
		{id: "claude-z", json: `{"id":"claude-z","type":"model"}`},
	}}
	registry.aliases["claude-z"] = codexSelection("claude-z")
	observer := &fakeObserver{log: log, accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	x := &harness{t: t, log: log, registry: registry, observer: observer,
		coordinator: &fakeCoordinator{log: log, registry: registry, observer: observer},
		native:      &fakeAdapter{log: log, registry: registry, name: "native", serve: acceptAndComplete(provider.PostComplete)},
		codex:       &fakeAdapter{log: log, registry: registry, name: "codex", serve: acceptAndComplete(provider.PostComplete)},
		nativeCount: &fakeCounter{log: log, registry: registry, name: "native", status: http.StatusOK,
			result: provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: http.StatusOK}},
		codexCount: &fakeCounter{log: log, registry: registry, name: "codex", status: http.StatusOK,
			result: provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityNotRequired, Status: http.StatusOK}},
		discovery: &fakeDiscovery{log: log, result: func() provider.DiscoveryResult {
			return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted}
		}},
		detail: &fakeDetail{log: log},
	}
	return x
}

func (x *harness) build() *Handler {
	x.t.Helper()
	var coordinator transition.Coordinator = x.coordinator
	if x.coord != nil {
		coordinator = x.coord
	}
	handler, err := New(Config{
		Registry: x.registry, Coordinator: coordinator,
		Native: x.native, Codex: x.codex,
		Discovery: x.discovery, Detail: x.detail,
		NativeCounter: x.nativeCount, CodexCounter: x.codexCount,
		NativeHeaders: func(*http.Request) transition.NativeHeaderView { return fakeHeaders{} },
		Body: func(ctx context.Context) (provider.BodyView, bool) {
			body, ok := ctx.Value(testBodyKey{}).(*testBody)
			if !ok {
				return nil, false
			}
			return body, true
		},
		ClientKeyID: func(context.Context) (string, bool) { return "key-1", true },
		RequestID:   func(context.Context) (string, bool) { return "req-1", true },
		RegisterPanicTerminator: func(_ context.Context, fn func(bool)) bool {
			x.terminators = append(x.terminators, fn)
			return true
		},
		Diagnose:          func(_ context.Context, code string) { x.diagnostics = append(x.diagnostics, code) },
		MaxModelListBytes: x.maxList,
	})
	if err != nil {
		x.t.Fatal(err)
	}
	x.handler = handler
	return handler
}

type result struct {
	*httptest.ResponseRecorder
	panicked any
}

// do serves one request the way the protected outer chain would: the body
// view comes from context, a panic unwinds to a simulated outer recovery
// that runs the registered terminator, and the outer body is invalidated
// only after the handler returns.
func (x *harness) do(ctx context.Context, request *http.Request, body string) result {
	x.t.Helper()
	if x.handler == nil {
		x.build()
	}
	outer := newTestBody(x.log, "body", body)
	if ctx == nil {
		ctx = context.Background()
	}
	if body != "" {
		ctx = context.WithValue(ctx, testBodyKey{}, outer)
	}
	recorder := httptest.NewRecorder()
	var panicked any
	func() {
		defer func() {
			if panicked = recover(); panicked != nil {
				for _, terminate := range x.terminators {
					terminate(recorder.Body.Len() > 0)
				}
			}
		}()
		x.handler.ServeHTTP(recorder, request.WithContext(ctx))
	}()
	outer.invalidate()
	return result{ResponseRecorder: recorder, panicked: panicked}
}

func newJSONRequest(method, target, body string) *http.Request {
	request := httptest.NewRequest(method, target, nil)
	request.Header.Set("Content-Type", "application/json")
	return request
}

func (x *harness) post(target, body string, headers ...string) result {
	x.t.Helper()
	request := newJSONRequest(http.MethodPost, target, body)
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Add(headers[i], headers[i+1])
	}
	return x.do(nil, request, body)
}

func (x *harness) get(target string) result {
	x.t.Helper()
	return x.do(nil, httptest.NewRequest(http.MethodGet, target, nil), "")
}

// modelBody carries one assistant message so a session request keeps its
// session ID (a body without history is served statelessly, S114).
func modelBody(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"assistant","content":"a"}]}`
}

func assertEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("events:\n got %q\nwant %q", got, want)
	}
}

// ---- Step 1: endpoint, scanner, session, dispatch ----

func TestEndpointMethodsAllowAndUnknownPaths(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{http.MethodGet, "/anthropic/v1/messages", 405, "POST"},
		{http.MethodPut, "/anthropic/v1/messages/count_tokens", 405, "POST"},
		{http.MethodPost, "/anthropic/v1/models", 405, "GET"},
		{http.MethodHead, "/anthropic/v1/models", 405, "GET"},
		{http.MethodDelete, "/anthropic/v1/models/claude-x", 405, "GET"},
		{http.MethodPost, "/anthropic/v1/nope", 404, ""},
		{http.MethodPost, "/anthropic/v1/messages/extra", 404, ""},
		{http.MethodGet, "/anthropic/v1/models/a/b", 404, ""},
		{http.MethodGet, "/anthropic/v1/models/", 404, ""},
		{http.MethodPost, "/anthropic/v1/m%65ssages", 404, ""},
		{http.MethodPost, "/s/pro/anthropic/v1/messages", 404, ""},
	} {
		x := newHarness(t)
		got := x.do(nil, newJSONRequest(tc.method, tc.path, ""), modelBody("m"))
		if got.Code != tc.status || got.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: status=%d allow=%q, want %d %q", tc.method, tc.path, got.Code, got.Header().Get("Allow"), tc.status, tc.allow)
		}
		if tc.allow != "" && len(got.Header().Values("Allow")) != 1 {
			t.Errorf("%s %s: Allow not exact: %q", tc.method, tc.path, got.Header().Values("Allow"))
		}
		if x.registry.acquired.Load() != 0 || len(x.coordinator.inputs) != 0 || x.discovery.calls != 0 {
			t.Errorf("%s %s: dispatched a rejected request: %q", tc.method, tc.path, x.log.list())
		}
		if !strings.Contains(got.Body.String(), `"type":"error"`) {
			t.Errorf("%s %s: non-Anthropic error body %q", tc.method, tc.path, got.Body.String())
		}
	}
}

func TestEndpointMediaTypeEncodingAndTrailers(t *testing.T) {
	for _, path := range []string{"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"} {
		for _, tc := range []struct {
			name   string
			mutate func(*http.Request)
			status int
		}{
			{"json", func(*http.Request) {}, 200},
			{"charset utf-8", func(r *http.Request) { r.Header.Set("Content-Type", "Application/JSON; Charset=UTF-8") }, 200},
			{"identity", func(r *http.Request) { r.Header.Set("Content-Encoding", "IDENTITY") }, 200},
			{"absent type", func(r *http.Request) { r.Header.Del("Content-Type") }, 415},
			{"text", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415},
			{"latin1", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=latin1") }, 415},
			{"extra param", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8; x=1") }, 415},
			{"other param", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; boundary=x") }, 415},
			{"malformed type", func(r *http.Request) { r.Header.Set("Content-Type", "application/json;;") }, 415},
			{"duplicate type", func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, 400},
			{"gzip", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, 415},
			{"duplicate identity", func(r *http.Request) {
				r.Header.Add("Content-Encoding", "identity")
				r.Header.Add("Content-Encoding", "identity")
			}, 415},
			{"comma identity", func(r *http.Request) { r.Header.Set("Content-Encoding", "identity, identity") }, 415},
			{"trailer", func(r *http.Request) { r.Trailer = http.Header{"X-Late": nil} }, 400},
			{"trailer header", func(r *http.Request) { r.Header.Set("Trailer", "X-Late") }, 400},
		} {
			x := newHarness(t)
			request := newJSONRequest(http.MethodPost, path, "")
			tc.mutate(request)
			got := x.do(nil, request, modelBody("claude-native"))
			if got.Code != tc.status {
				t.Errorf("%s %s: status=%d want %d", path, tc.name, got.Code, tc.status)
			}
			if tc.status != 200 && (x.registry.acquired.Load() != 0 || len(x.coordinator.inputs) != 0) {
				t.Errorf("%s %s: dispatched a rejected request", path, tc.name)
			}
		}
	}
}

func TestModelScanStrictRootEnvelope(t *testing.T) {
	long := strings.Repeat("m", provider.MaxModelIDBytes)
	for _, tc := range []struct {
		body  string
		model string
		ok    bool
	}{
		{`{"model":"claude-x","messages":[{"role":"user","content":"hi"}]}`, "claude-x", true},
		{` {"messages":[1,2.5e-3,true,false,null,{"model":"inner"}],"model":"a"} `, "a", true},
		{`{"model":"escaped-key"}`, "escaped-key", true},
		{`{"model":"café"}`, "café", true},
		{`{"model":"` + long + `"}`, long, true},
		{`{"model":"` + long + `m"}`, "", false},
		{`{"model":"a","model":"a"}`, "", false},
		{`{"model":"a","model":"b"}`, "", false},
		{`{"messages":[]}`, "", false},
		{`{"x":{"model":"inner"}}`, "", false},
		{`{"model":1}`, "", false},
		{`{"model":null}`, "", false},
		{`{"model":""}`, "", false},
		{`{"model":"   "}`, "", false},
		{`{"model":"a\u0001"}`, "", false},
		{`{"model":"a\u007f"}`, "", false},
		{"{\"model\":\"a\xff\"}", "", false},
		{"{\"model\":\"a\tb\"}", "", false},
		{`{"model":"a"} {}`, "", false},
		{`{"model":"a"}x`, "", false},
		{`{"model":"a",}`, "", false},
		{`{"model":"a"`, "", false},
		{`["model","a"]`, "", false},
		{`"model"`, "", false},
		{``, "", false},
		{`{"model":"a","x":01}`, "", false},
		{`{"model":"a","x":tru}`, "", false},
		{`{"model":"a","x":"\q"}`, "", false},
		{`{"model":"a","x":[1,]}`, "", false},
		{`{"model":"a","x":{"k" 1}}`, "", false},
		{`{"model":"a","x":-}`, "", false},
		{`{"model":"a","x":1.}`, "", false},
		{`{"model":"a","x":"\u12"}`, "", false},
		{`{"model":"a","x":` + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + `}`, "", false},
		{`{"model":"a","x":` + strings.Repeat("[", 100) + strings.Repeat("]", 100) + `}`, "a", true},
	} {
		model, ok := scanRootModel(strings.NewReader(tc.body))
		if ok != tc.ok || model != tc.model {
			name := tc.body
			if len(name) > 60 {
				name = name[:60]
			}
			t.Errorf("scan %q = (%q, %v), want (%q, %v)", name, model, ok, tc.model, tc.ok)
		}
	}
}

func TestModelScanRejectionIsLocal400(t *testing.T) {
	for _, body := range []string{`{"model":"a","model":"b"}`, `{"model":"a"}{}`, `{}`, `{"model":""}`} {
		for _, path := range []string{"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"} {
			x := newHarness(t)
			got := x.post(path, body)
			if got.Code != 400 || !strings.Contains(got.Body.String(), "invalid_request_error") {
				t.Errorf("%s %q: status=%d body=%q", path, body, got.Code, got.Body.String())
			}
			if x.registry.acquired.Load() != 0 || len(x.coordinator.inputs) != 0 {
				t.Errorf("%s %q dispatched", path, body)
			}
		}
	}
	x := newHarness(t)
	got := x.do(nil, newJSONRequest(http.MethodPost, "/anthropic/v1/messages", ""), "")
	if got.Code != 400 {
		t.Fatalf("absent body status=%d", got.Code)
	}
}

func TestSessionHeaderCanonicalScanner(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string
		ok     bool
	}{
		{nil, "", true},
		{[]string{sessionID}, sessionID, true},
		{[]string{"00000000-0000-1000-8000-000000000000"}, "00000000-0000-1000-8000-000000000000", true},
		{[]string{"00000000-0000-8000-b000-000000000000"}, "00000000-0000-8000-b000-000000000000", true},
		// F-103: macOS uuidgen prints uppercase; v1 lowercased it, so the
		// gateway now does too. Only the hex case changes: the version
		// nibble (1-8), the variant (8, 9, a, b) and the shape are checked
		// on the lowercased value exactly as before.
		{[]string{strings.ToUpper(sessionID)}, sessionID, true},
		{[]string{"0F8FAD5B-d9cb-469F-A165-70867728950e"}, "0f8fad5b-d9cb-469f-a165-70867728950e", true},
		{[]string{"0F8FAD5B-D9CB-969F-A165-70867728950E"}, "", false}, // version 9, uppercase
		{[]string{"0F8FAD5B-D9CB-469F-C165-70867728950E"}, "", false}, // variant c, uppercase
		{[]string{"0F8FAD5B-D9CB-469F-A165-70867728950G"}, "", false}, // non-hex, uppercase
		{[]string{"0F8FAD5B-D9CB-469F-A165-70867728950\u212a"}, "", false},
		{[]string{" " + strings.ToUpper(sessionID)}, "", false},
		{[]string{" " + sessionID}, "", false},
		{[]string{sessionID + " "}, "", false},
		{[]string{""}, "", false},
		{[]string{sessionID, sessionID}, "", false},
		{[]string{sessionID + "," + sessionID}, "", false},
		{[]string{"0f8fad5b-d9cb-069f-a165-70867728950e"}, "", false}, // version 0
		{[]string{"0f8fad5b-d9cb-969f-a165-70867728950e"}, "", false}, // version 9
		{[]string{"0f8fad5b-d9cb-469f-c165-70867728950e"}, "", false}, // variant c
		{[]string{"0f8fad5bd9cb469fa16570867728950e"}, "", false},
		{[]string{"0f8fad5b-d9cb-469f-a165-70867728950g"}, "", false},
	} {
		header := http.Header{}
		for _, value := range tc.values {
			header.Add("X-Claude-Code-Session-Id", value)
		}
		got, ok := sessionFromHeader(header)
		if got != tc.want || ok != tc.ok {
			t.Errorf("session %q = (%q, %v), want (%q, %v)", tc.values, got, ok, tc.want, tc.ok)
		}
	}
	// A noncanonical spelling of the header name is the same header.
	header := http.Header{"x-claude-code-session-id": {sessionID}, "X-Claude-Code-Session-Id": {sessionID}}
	if _, ok := sessionFromHeader(header); ok {
		t.Fatal("two header spellings accepted as one value")
	}
	for _, path := range []string{"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"} {
		// Still rejected before any coordinator or registry work.
		x := newHarness(t)
		got := x.post(path, modelBody(codexAlias), "X-Claude-Code-Session-Id", "0F8FAD5B-D9CB-969F-A165-70867728950E")
		if got.Code != 400 || len(x.coordinator.inputs) != 0 || x.registry.acquired.Load() != 0 {
			t.Errorf("%s: noncanonical session status=%d events=%q", path, got.Code, x.log.list())
		}
		// F-103: the uppercase spelling is served, and every consumer sees the
		// one lowercase value: the session key and the forwarded header (which
		// the Codex adapter copies into prompt_cache_key/session-id/thread-id
		// and the request log reads).
		x = newHarness(t)
		got = x.post(path, modelBody(codexAlias), "x-claude-code-session-id", strings.ToUpper(sessionID))
		if got.Code == 400 || len(x.coordinator.inputs) != 1 {
			t.Fatalf("%s: uppercase session status=%d events=%q", path, got.Code, x.log.list())
		}
		in := x.coordinator.inputs[0]
		var spellings []string
		for name, values := range in.Request.Header {
			if strings.EqualFold(name, "X-Claude-Code-Session-Id") {
				spellings = append(spellings, name+"="+strings.Join(values, ","))
			}
		}
		if in.SessionID != sessionID || strings.Join(spellings, ";") != "X-Claude-Code-Session-Id="+sessionID {
			t.Errorf("%s: session=%q header=%q, want %q once", path, in.SessionID, spellings, sessionID)
		}
	}
}

func TestDispatchExactCodexAliasWinsAndArbitraryModelsGoNative(t *testing.T) {
	for _, tc := range []struct {
		model, adapter string
		provider       provider.Kind
	}{
		{codexAlias, "codex", provider.KindOpenAI},
		{"claude-callable", "codex", provider.KindOpenAI},
		{"claude-sonnet-9", "native", provider.KindAnthropic},
		{"gpt-5", "native", provider.KindAnthropic},
		{codexAlias + "-x", "native", provider.KindAnthropic},
		{"CLAUDE-CODEX-ALIAS", "native", provider.KindAnthropic},
	} {
		x := newHarness(t)
		got := x.post("/anthropic/v1/messages?beta=true", modelBody(tc.model), "X-Claude-Code-Session-Id", sessionID)
		if got.Code != 200 || got.Body.String() != "ok" {
			t.Fatalf("%s: status=%d body=%q", tc.model, got.Code, got.Body.String())
		}
		adapter, other := x.native, x.codex
		if tc.adapter == "codex" {
			adapter, other = x.codex, x.native
		}
		if len(adapter.calls) != 1 || len(other.calls) != 0 || len(x.coordinator.inputs) != 1 {
			t.Fatalf("%s: adapter calls=%d other=%d prepares=%d", tc.model, len(adapter.calls), len(other.calls), len(x.coordinator.inputs))
		}
		call, in := adapter.calls[0], x.coordinator.inputs[0]
		if call.target != in.Target || call.target.Provider != tc.provider || call.target.RequestedModel != tc.model || !call.target.Valid() {
			t.Fatalf("%s: target %+v input target %+v", tc.model, call.target, in.Target)
		}
		if (tc.provider == provider.KindOpenAI) != (call.selection != nil) {
			t.Fatalf("%s: selection=%v", tc.model, call.selection)
		}
		if call.selection != nil && (call.selection.Fingerprint != call.target.SelectionFingerprint || call.selection.RequestedID != tc.model) {
			t.Fatalf("%s: selection %+v does not match target", tc.model, call.selection)
		}
		if in.ClientKeyID != "key-1" || in.SessionID != sessionID || in.ParentRequestID != "req-1" ||
			in.Request == nil || in.Request.URL.RawQuery != "beta=true" || in.NativeHeaders == nil {
			t.Fatalf("%s: prepare input %+v", tc.model, in)
		}
		if outer, ok := in.Body.(*testBody); !ok || outer.name != "body" {
			t.Fatalf("%s: coordinator did not receive the outer body", tc.model)
		}
		if projected, ok := call.body.(*testBody); !ok || projected.name != "prepared.body" {
			t.Fatalf("%s: adapter did not receive the prepared body", tc.model)
		}
		if x.log.count("snapshot.pinned-lookup") != 0 {
			t.Fatalf("%s: unpinned dispatch used a pinned registry view", tc.model)
		}
	}
}

func TestDispatchPrepareErrors(t *testing.T) {
	x := newHarness(t)
	x.coordinator.prepareErr = transition.ErrLegacyThinkingProvenanceUnavailable
	got := x.post("/anthropic/v1/messages", modelBody("claude-native"))
	if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), `"type":"invalid_request_error"`) ||
		!strings.Contains(got.Body.String(), "legacy_thinking_provenance_unavailable") {
		t.Fatalf("legacy provenance: status=%d body=%q", got.Code, got.Body.String())
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "coordinator.prepare", "snapshot.release", "body.invalidate")

	x = newHarness(t)
	x.coordinator.prepareErr = errors.New("boom")
	if got := x.post("/anthropic/v1/messages", modelBody(codexAlias)); got.Code != 500 || len(x.codex.calls) != 0 {
		t.Fatalf("generic prepare error status=%d", got.Code)
	}

	x = newHarness(t)
	x.coordinator.prepareErr = context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := modelBody(codexAlias)
	got = x.do(ctx, newJSONRequest(http.MethodPost, "/anthropic/v1/messages", body), body)
	if got.Body.Len() != 0 {
		t.Fatalf("canceled prepare wrote %q", got.Body.String())
	}

	// A context error while the client is still connected is an ordinary
	// 500, never an empty 200.
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		x = newHarness(t)
		x.coordinator.prepareErr = err
		if got := x.post("/anthropic/v1/messages", modelBody(codexAlias)); got.Code != 500 || got.Body.Len() == 0 {
			t.Fatalf("%v on a live request: status=%d body=%q", err, got.Code, got.Body.String())
		}
	}
}

// TestDispatchTerminatorDisarmedAfterFinished proves a panic in a release
// after a valid terminal outcome never reaches TerminateInternalPanic.
func TestDispatchTerminatorDisarmedAfterFinished(t *testing.T) {
	for name, serve := range map[string]serveFunc{
		"accepted": acceptAndComplete(provider.PostComplete),
		"rejected": scripted(func(_ context.Context, _ http.ResponseWriter, _ transition.Target, observer provider.Observer) provider.Outcome {
			observer.Reject(provider.FailureTransport)
			return provider.Outcome{Failure: provider.FailureTransport}
		}),
	} {
		x := newHarness(t)
		x.coordinator.releasePanics = true
		x.native.serve = serve
		got := x.post("/anthropic/v1/messages", modelBody("claude-native"))
		if got.panicked == nil || x.log.count("observer.terminate") != 0 || x.log.count("snapshot.release") != 1 {
			t.Fatalf("%s: panicked=%v events=%q", name, got.panicked, x.log.list())
		}
	}
}

func TestStatelessWithoutSessionUsesExactlyOnePrepare(t *testing.T) {
	for _, model := range []string{codexAlias, "claude-native"} {
		x := newHarness(t)
		got := x.post("/anthropic/v1/messages", modelBody(model))
		if got.Code != 200 {
			t.Fatalf("%s: status=%d", model, got.Code)
		}
		if len(x.coordinator.inputs) != 1 || x.coordinator.inputs[0].SessionID != "" || !x.coordinator.inputs[0].Valid() {
			t.Fatalf("%s: stateless prepares=%+v", model, x.coordinator.inputs)
		}
		adapter := "adapter.native"
		if model == codexAlias {
			adapter = "adapter.codex"
		}
		assertEvents(t, x.log.list(), "snapshot.acquire", "coordinator.prepare", adapter, "observer.commit",
			"observer.finished:complete", "prepared.body.invalidate", "prepared.release", "snapshot.release", "body.invalidate")
	}
}

func TestSnapshotExactlyOnePerRequestAndReleasedOnEveryExit(t *testing.T) {
	cases := map[string]func(x *harness) result{
		"messages": func(x *harness) result { return x.post("/anthropic/v1/messages", modelBody(codexAlias)) },
		"count":    func(x *harness) result { return x.post("/anthropic/v1/messages/count_tokens", modelBody("claude-n")) },
		"models":   func(x *harness) result { return x.get("/anthropic/v1/models") },
		"detail":   func(x *harness) result { return x.get("/anthropic/v1/models/claude-native") },
		"local":    func(x *harness) result { return x.get("/anthropic/v1/models/claude-z") },
		"prepare error": func(x *harness) result {
			x.coordinator.prepareErr = errors.New("x")
			return x.post("/anthropic/v1/messages", modelBody(codexAlias))
		},
		"adapter panic": func(x *harness) result {
			x.native.serve = func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView,
				transition.Target, *modelregistry.Selection, provider.Observer) provider.Outcome {
				panic("adapter")
			}
			return x.post("/anthropic/v1/messages", modelBody("claude-n"))
		},
	}
	for name, run := range cases {
		x := newHarness(t)
		run(x)
		if x.registry.acquired.Load() != 1 || x.log.count("snapshot.release") != 1 ||
			x.log.count("snapshot.double-release") != 0 || x.log.count("snapshot.use-after-release") != 0 {
			t.Errorf("%s: snapshot lifecycle %q", name, x.log.list())
		}
		events := x.log.list()
		if events[0] != "snapshot.acquire" || events[len(events)-2] != "snapshot.release" || events[len(events)-1] != "body.invalidate" {
			t.Errorf("%s: snapshot not outermost: %q", name, events)
		}
	}
}

func TestNewRejectsIncompleteConfiguration(t *testing.T) {
	x := newHarness(t)
	x.build()
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty configuration accepted")
	}
}

// ---- Task 14: real coordinator integration ----

type gwPool struct {
	name      string
	log       *eventLog
	exhausted bool
}

type gwToken struct {
	p    *gwPool
	once sync.Once
}

func (t *gwToken) Release() { t.once.Do(func() { t.p.log.add("cap." + t.p.name + "-") }) }

func (p *gwPool) Acquire(ctx context.Context) (provider.CapacityToken, provider.CapacityResult) {
	if ctx.Err() != nil {
		return nil, provider.CapacityCanceled
	}
	if p.exhausted {
		p.log.add("cap." + p.name + "!")
		return nil, provider.CapacityExhausted
	}
	p.log.add("cap." + p.name + "+")
	return &gwToken{p: p}, provider.CapacityAcquired
}

// gwGen acquires its source provider's normal pool inside Generate, like
// the real summary generators.
type gwGen struct {
	pool   *gwPool
	doc    string
	calls  atomic.Int32
	source atomic.Value // provider.Binding
}

func (g *gwGen) Generate(ctx context.Context, in transition.SummaryInput) (transition.SummaryResult, error) {
	token, res := g.pool.Acquire(ctx)
	if res != provider.CapacityAcquired {
		return transition.SummaryResult{}, errors.New("summary capacity")
	}
	defer token.Release()
	g.calls.Add(1)
	g.source.Store(in.Source)
	return transition.SummaryResult{Body: []byte(g.doc), Usage: &provider.UsageObservation{Input: 3, Output: 2, Status: 200}}, nil
}

func gwDoc(objective string) string {
	return `{"version":1,"objective":"` + objective + `","established_facts":[],"decisions":[],"constraints":[],` +
		`"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`
}

type gwRig struct {
	*harness
	handoff, nativePool, proPool *gwPool
	anth, codexGen               *gwGen
	mu                           sync.Mutex
	terminals                    []transition.TerminalEvent
	usage                        []transition.SummaryUsage
	reports                      []transition.HandoffReport
	bodies                       map[string][]string // adapter name -> dispatched bodies
}

func (g *gwRig) events() []transition.TerminalEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.terminals)
}

// newGatewayRig wires the real SessionCoordinator behind the gateway with
// adapters that acquire their target provider's capacity inside Serve.
func newGatewayRig(t *testing.T) *gwRig {
	t.Helper()
	x := newHarness(t)
	g := &gwRig{harness: x, bodies: map[string][]string{}}
	g.handoff = &gwPool{name: "handoff", log: x.log}
	g.nativePool = &gwPool{name: "native", log: x.log}
	g.proPool = &gwPool{name: "pro", log: x.log}
	g.anth = &gwGen{pool: g.nativePool, doc: gwDoc("from native")}
	g.codexGen = &gwGen{pool: g.proPool, doc: gwDoc("from codex")}
	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	markerKey := bytes.Repeat([]byte{'k'}, 32)
	anchorKey, err := transition.NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{'a'}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	limits := transition.DefaultLimits()
	limits.MaxRequestBytes = 1 << 20
	coord, err := transition.NewSessionCoordinator(transition.CoordinatorConfig{
		Stateless: transition.NewStateless(policy, markerKey), Policy: policy, MarkerKey: markerKey, AnchorKey: anchorKey,
		Summaries: map[provider.Kind]transition.SummaryGenerator{provider.KindAnthropic: g.anth, provider.KindOpenAI: g.codexGen},
		Handoff:   g.handoff,
		RecordSummaryUsage: func(_ context.Context, u transition.SummaryUsage) {
			g.mu.Lock()
			g.usage = append(g.usage, u)
			g.mu.Unlock()
		},
		OnHandoff: func(_ context.Context, r transition.HandoffReport) {
			g.mu.Lock()
			g.reports = append(g.reports, r)
			g.mu.Unlock()
		},
		OnTerminal: func(_ context.Context, e transition.TerminalEvent) {
			g.mu.Lock()
			g.terminals = append(g.terminals, e)
			g.mu.Unlock()
		},
		Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	x.coord = coord
	x.native.serve = g.committing("native", g.nativePool, nil)
	x.codex.serve = g.committing("codex", g.proPool, nil)
	return g
}

func gwBinding(target transition.Target) provider.Binding {
	if target.Provider == provider.KindOpenAI {
		return provider.Binding{Provider: provider.KindOpenAI, RequestedModel: target.RequestedModel, ActualModel: "gpt-5",
			AccountRoute: provider.RoutePro, Subscription: credentials.Pro}
	}
	return provider.Binding{Provider: provider.KindAnthropic, RequestedModel: target.RequestedModel,
		ActualModel: target.RequestedModel, AccountRoute: provider.RouteActiveOAuth}
}

// committing is a provider-correct adapter: target capacity, then one
// CommitResponse whose WriteHeader commits the gateway writer, then the
// wire behavior of each non-committed result. before runs ahead of commit.
func (g *gwRig) committing(name string, pool *gwPool, before func(context.Context, http.ResponseWriter)) serveFunc {
	return func(ctx context.Context, w http.ResponseWriter, _ *http.Request, body provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		token, res := pool.Acquire(ctx)
		if res != provider.CapacityAcquired {
			if observer.Reject(provider.FailureTransport) == provider.RejectRecorded {
				w.WriteHeader(http.StatusTooManyRequests)
			}
			return provider.Outcome{Failure: provider.FailureTransport}
		}
		defer token.Release()
		b, _ := io.ReadAll(body.Reader())
		g.mu.Lock()
		g.bodies[name] = append(g.bodies[name], string(b))
		g.mu.Unlock()
		if before != nil {
			before(ctx, w)
		}
		committed := false
		result := observer.CommitResponse(gwBinding(target), provider.DownstreamCommit{
			WriteHeader: func() { committed = true; w.WriteHeader(http.StatusOK) },
			Committed:   func() bool { return committed },
		})
		switch result {
		case provider.AcceptCommitted:
			_, _ = io.WriteString(w, "ok")
			return provider.Outcome{Accepted: true, Status: http.StatusOK, PostCommit: provider.PostComplete}
		case provider.AcceptCanceled:
			return provider.Outcome{Failure: provider.FailureCanceled}
		case provider.AcceptConflict:
			writeError(w, http.StatusServiceUnavailable, "api_error", "acceptance conflict")
			return provider.Outcome{Status: http.StatusServiceUnavailable, Failure: provider.FailureAcceptanceConflict}
		default:
			writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
			return provider.Outcome{Status: http.StatusInternalServerError, Failure: provider.FailureCommitInvariant}
		}
	}
}

func gwConv(model string, texts ...string) string {
	msgs := make([]string, len(texts))
	for i, text := range texts {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = `{"role":"` + role + `","content":"` + text + `"}`
	}
	return `{"model":"` + model + `","messages":[` + strings.Join(msgs, ",") + `]}`
}

const handoffMarker = "codex-proxy handoff v1"

func (g *gwRig) session(path, body string) result {
	g.t.Helper()
	return g.post(path, body, "X-Claude-Code-Session-Id", sessionID)
}

func TestPrepareSessionErrorsMapToLocalResponses(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		want   string
	}{
		{transition.ErrSessionBusy, http.StatusTooManyRequests, `"type":"rate_limit_error"`},
		{transition.ErrSessionCapacity, http.StatusTooManyRequests, `"type":"rate_limit_error"`},
		{transition.ErrScanDuplicateKey, http.StatusBadRequest, `"type":"invalid_request_error"`},
	} {
		for _, path := range []string{"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"} {
			x := newHarness(t)
			x.coordinator.prepareErr, x.coordinator.projectErr = tc.err, tc.err
			got := x.post(path, modelBody(codexAlias))
			if got.Code != tc.status || !strings.Contains(got.Body.String(), tc.want) {
				t.Fatalf("%v %s: status=%d body=%s", tc.err, path, got.Code, got.Body.String())
			}
			if tc.status == http.StatusTooManyRequests && got.Header().Get("Retry-After") != "1" {
				t.Fatalf("%v: Retry-After=%q", tc.err, got.Header().Get("Retry-After"))
			}
			if len(x.codex.calls)+len(x.codexCount.calls) != 0 {
				t.Fatalf("%v dispatched upstream", tc.err)
			}
		}
	}
}

func TestSwitchThroughGatewayInjectsAndCommits(t *testing.T) {
	g := newGatewayRig(t)
	if got := g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one")); got.Code != 200 {
		t.Fatalf("first binding status=%d", got.Code)
	}
	if got := g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two")); got.Code != 200 {
		t.Fatalf("switch status=%d body=%s", got.Code, got.Body.String())
	}
	if g.anth.calls.Load() != 1 || g.anth.source.Load().(provider.Binding).Provider != provider.KindAnthropic {
		t.Fatal("switch did not summarize from the committed native source")
	}
	codexBodies := g.bodies["codex"]
	if len(codexBodies) != 1 || !strings.Contains(codexBodies[0], handoffMarker) {
		t.Fatalf("codex dispatch bodies %q", codexBodies)
	}
	// The same provider segment reapplies without regenerating; switching
	// back summarizes from Codex.
	g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two", "b", "three"))
	g.session("/anthropic/v1/messages", gwConv("claude-native", "one", "a", "two", "b", "three", "c", "four"))
	if g.anth.calls.Load() != 1 || g.codexGen.calls.Load() != 1 {
		t.Fatalf("generations native=%d codex=%d", g.anth.calls.Load(), g.codexGen.calls.Load())
	}
	if nb := g.bodies["native"]; len(nb) != 2 || !strings.Contains(nb[1], "from codex") || strings.Contains(nb[1], "from native") {
		t.Fatalf("native bodies %q", nb)
	}
	var finished int
	for _, e := range g.events() {
		if e.PostCommit == provider.PostComplete {
			finished++
		}
	}
	if finished != 4 || len(g.usage) != 2 {
		t.Fatalf("finished=%d usage=%d", finished, len(g.usage))
	}
}

func TestAcquisitionOrderThroughGateway(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	start := len(g.log.list())
	g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	var caps []string
	for _, e := range g.log.list()[start:] {
		if strings.HasPrefix(e, "cap.") {
			caps = append(caps, e)
		}
	}
	want := []string{"cap.handoff+", "cap.native+", "cap.native-", "cap.handoff-", "cap.pro+", "cap.pro-"}
	if !slices.Equal(caps, want) {
		t.Fatalf("capacity order\n got %v\nwant %v", caps, want)
	}
}

func TestCapacityHandoffExhaustedFailsOpenThroughGateway(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	g.handoff.exhausted = true
	got := g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	if got.Code != 200 || g.anth.calls.Load() != 0 || strings.Contains(g.bodies["codex"][0], handoffMarker) {
		t.Fatalf("status=%d calls=%d", got.Code, g.anth.calls.Load())
	}
}

func TestCancelBeforeCommitThroughGatewayClosesSilently(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	ctx, cancel := context.WithCancel(context.Background())
	g.codex.serve = g.committing("codex", g.proPool, func(context.Context, http.ResponseWriter) { cancel() })
	body := gwConv(codexAlias, "one", "a", "two")
	req := newJSONRequest(http.MethodPost, "/anthropic/v1/messages", body)
	req.Header.Set("X-Claude-Code-Session-Id", sessionID)
	before := len(g.events())
	got := g.do(ctx, req, body)
	if got.Body.Len() != 0 || got.panicked != nil {
		t.Fatalf("canceled request wrote %q", got.Body.String())
	}
	ev := g.events()[before:]
	if len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
		t.Fatalf("events %+v", ev)
	}
	// The committed native binding and the retryable pending summary are
	// retained: the retry reuses the summary.
	g.codex.serve = g.committing("codex", g.proPool, nil)
	if got := g.session("/anthropic/v1/messages", body); got.Code != 200 || g.anth.calls.Load() != 1 {
		t.Fatalf("retry status=%d generations=%d", got.Code, g.anth.calls.Load())
	}
}

func TestCommitWriteFailedThroughGatewayIs500(t *testing.T) {
	g := newGatewayRig(t)
	g.native.serve = func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		result := observer.CommitResponse(gwBinding(target), provider.DownstreamCommit{
			WriteHeader: func() {}, Committed: func() bool { return false }})
		if result != provider.AcceptWriteFailed {
			t.Errorf("result %q", result)
		}
		writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
		return provider.Outcome{Status: http.StatusInternalServerError, Failure: provider.FailureCommitInvariant}
	}
	got := g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	if got.Code != 500 || len(g.events()) != 1 || g.events()[0].Failure != provider.FailureCommitInvariant {
		t.Fatalf("status=%d events=%+v", got.Code, g.events())
	}
}

func TestConflictThroughGatewayIs503(t *testing.T) {
	g := newGatewayRig(t)
	g.native.serve = func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		// A binding for the wrong provider is a defensive acceptance conflict.
		result := observer.CommitResponse(gwBinding(transition.Target{Provider: provider.KindOpenAI, RequestedModel: "x"}),
			provider.DownstreamCommit{WriteHeader: func() { w.WriteHeader(200) }, Committed: func() bool { return true }})
		if result != provider.AcceptConflict {
			t.Errorf("result %q", result)
		}
		writeError(w, http.StatusServiceUnavailable, "api_error", "acceptance conflict")
		return provider.Outcome{Status: http.StatusServiceUnavailable, Failure: provider.FailureAcceptanceConflict}
	}
	got := g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	if got.Code != 503 || len(g.events()) != 1 || g.events()[0].Failure != provider.FailureAcceptanceConflict {
		t.Fatalf("status=%d events=%+v", got.Code, g.events())
	}
}

func TestPanicAfterCommitThroughGatewayTerminatesOnceAndReleases(t *testing.T) {
	g := newGatewayRig(t)
	g.native.serve = func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		target transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		committed := false
		observer.CommitResponse(gwBinding(target), provider.DownstreamCommit{
			WriteHeader: func() { committed = true; w.WriteHeader(200) }, Committed: func() bool { return committed }})
		panic("adapter boom")
	}
	got := g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	if got.panicked == nil {
		t.Fatal("panic swallowed")
	}
	if ev := g.events(); len(ev) != 1 || ev[0].PostCommit != provider.PostInternalPanic {
		t.Fatalf("events %+v", ev)
	}
	// Release ran: the session gate is free and the binding was installed.
	g.native.serve = g.committing("native", g.nativePool, nil)
	done := make(chan result, 1)
	go func() { done <- g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one")) }()
	select {
	case r := <-done:
		if r.Code != 200 {
			t.Fatalf("follow-up status=%d", r.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session gate leaked after panic")
	}
}

func TestPanicBeforeCommitThroughGatewayRecordsInternalPanic(t *testing.T) {
	g := newGatewayRig(t)
	g.native.serve = func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView,
		transition.Target, *modelregistry.Selection, provider.Observer) provider.Outcome {
		panic("pre-commit boom")
	}
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	if ev := g.events(); len(ev) != 1 || ev[0].Failure != provider.FailureInternalPanic {
		t.Fatalf("events %+v", ev)
	}
}

func TestCountProjectionThroughGatewayIsPure(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	gens, events, usage := g.anth.calls.Load()+g.codexGen.calls.Load(), len(g.events()), len(g.usage)
	start := len(g.log.list())
	// Same provider: the active bridge is projected at its anchor.
	g.session("/anthropic/v1/messages/count_tokens", gwConv(codexAlias, "one", "a", "two", "b", "three"))
	// Provider change: the candidate is excluded and nothing is generated.
	g.session("/anthropic/v1/messages/count_tokens", gwConv("claude-native", "one", "a", "two", "b", "three"))
	if len(g.codexCount.seen) != 1 || !strings.Contains(g.codexCount.seen[0], handoffMarker) {
		t.Fatalf("codex count bodies %q", g.codexCount.seen)
	}
	if len(g.nativeCount.seen) != 1 || strings.Contains(g.nativeCount.seen[0], handoffMarker) {
		t.Fatalf("native count bodies %q", g.nativeCount.seen)
	}
	for _, e := range g.log.list()[start:] {
		if strings.HasPrefix(e, "cap.") {
			t.Fatalf("count acquired handoff or source capacity: %v", g.log.list()[start:])
		}
	}
	if g.anth.calls.Load()+g.codexGen.calls.Load() != gens || len(g.events()) != events || len(g.usage) != usage {
		t.Fatal("count generated a summary or emitted a terminal event")
	}
	// Counts never committed anything: the next native inference is still a
	// switch that summarizes from Codex.
	g.session("/anthropic/v1/messages", gwConv("claude-native", "one", "a", "two", "b", "three"))
	if g.codexGen.calls.Load() != 1 {
		t.Fatal("count changed the committed binding")
	}
}

func TestAbsentSessionThroughGatewayIsStateless(t *testing.T) {
	g := newGatewayRig(t)
	g.post("/anthropic/v1/messages", gwConv("claude-native", "one"))
	g.post("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	g.post("/anthropic/v1/messages/count_tokens", gwConv(codexAlias, "one", "a", "two"))
	if g.anth.calls.Load()+g.codexGen.calls.Load() != 0 || len(g.reports) != 0 {
		t.Fatal("stateless requests generated a handoff")
	}
	if cb := g.bodies["codex"]; len(cb) != 1 || cb[0] != gwConv(codexAlias, "one", "a", "two") {
		t.Fatalf("stateless codex body %q", cb)
	}
	if ev := g.events(); len(ev) != 2 {
		t.Fatalf("events %+v", ev)
	}
}

// TestInvalidSubagentHeaderIsStatelessThroughGateway: an agent ID outside
// the 8-64 lowercase hex grammar falls back to the stateless branch (S115);
// a valid one is keyed state (transition TestSessionValidAgentHasOwnState).
func TestInvalidSubagentHeaderIsStatelessThroughGateway(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv("claude-native", "zero", "z", "one"))
	g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	gens, reports := g.anth.calls.Load()+g.codexGen.calls.Load(), len(g.reports)
	for _, model := range []string{codexAlias, "claude-native"} {
		for _, path := range []string{"/anthropic/v1/messages", "/anthropic/v1/messages/count_tokens"} {
			got := g.post(path, gwConv(model, "sub", "a", "two"), "X-Claude-Code-Session-Id", sessionID,
				"X-Claude-Code-Agent-Id", "AE5E633089EB593CA")
			if got.Code != 200 {
				t.Fatalf("%s %s: status=%d body=%s", model, path, got.Code, got.Body.String())
			}
		}
	}
	if g.anth.calls.Load()+g.codexGen.calls.Load() != gens {
		t.Fatal("subagent requests ran the stateful handoff")
	}
	// Two subagent inferences each report a disabled handoff; the counter
	// covers inference and count.
	disabled := transition.HandoffReport{Direction: transition.DirectionNone, Outcome: transition.HandoffDisabled, Failure: transition.HandoffFailureNone}
	if r := g.reports[reports:]; len(r) != 2 || r[0] != disabled || r[1] != disabled {
		t.Fatalf("subagent reports %+v", r)
	}
	if n := g.coord.(*transition.SessionCoordinator).AgentStatelessRequests(); n != 4 {
		t.Fatalf("AgentStatelessRequests=%d", n)
	}
	if cb := g.bodies["codex"]; strings.Contains(cb[len(cb)-1], handoffMarker) {
		t.Fatal("subagent inference received the parent's bridge")
	}
	// The parent's committed Codex binding is unchanged by the native
	// subagent request: the parent's next native turn is still a switch.
	g.session("/anthropic/v1/messages", gwConv("claude-native", "one", "a", "two", "b", "three"))
	if g.codexGen.calls.Load() != 1 {
		t.Fatal("subagent request changed the parent's binding")
	}
}

// TestSessionRequestWithoutHistoryIsStateless: Claude Code's quota probe,
// /model check, and title call carry the session ID but no assistant
// message. With the session bound to Codex, a native title call must not
// move the binding: the next Codex turn is no switch and nothing is
// summarized (S114). Without the rule the title call would bind the session
// to native and the next Codex turn would summarize the whole conversation.
func TestSessionRequestWithoutHistoryIsStateless(t *testing.T) {
	g := newGatewayRig(t)
	g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two"))
	reports := len(g.reports)
	emptyTools := `{"model":"claude-native","tools":[],"messages":[{"role":"user","content":"check"}]}`
	for _, body := range []string{gwConv("claude-native", "title"), gwConv(codexAlias, "quota"), emptyTools} {
		if got := g.session("/anthropic/v1/messages", body); got.Code != 200 {
			t.Fatalf("background call status=%d body=%s", got.Code, got.Body.String())
		}
	}
	if got := g.session("/anthropic/v1/messages", gwConv(codexAlias, "one", "a", "two", "b", "three")); got.Code != 200 {
		t.Fatalf("next turn status=%d", got.Code)
	}
	if g.anth.calls.Load()+g.codexGen.calls.Load() != 0 {
		t.Fatalf("generations native=%d codex=%d", g.anth.calls.Load(), g.codexGen.calls.Load())
	}
	for _, r := range g.reports[reports:] {
		if r.Direction != transition.DirectionNone {
			t.Fatalf("background call caused a transition: %+v", r)
		}
	}
	if nb := g.bodies["native"]; len(nb) != 2 || nb[0] != gwConv("claude-native", "title") || nb[1] != emptyTools {
		t.Fatalf("native bodies %q", nb)
	}
	// The first real turn after /compact has no assistant message but does
	// carry tools: it keeps the session, so a switch is handled at once.
	compacted := `{"model":"claude-native","tools":[{"name":"t"}],"messages":[{"role":"user","content":"summary and next prompt"}]}`
	if got := g.session("/anthropic/v1/messages", compacted); got.Code != 200 {
		t.Fatalf("compacted turn status=%d", got.Code)
	}
	if g.codexGen.calls.Load() != 1 {
		t.Fatalf("compacted switch generations codex=%d", g.codexGen.calls.Load())
	}
}
