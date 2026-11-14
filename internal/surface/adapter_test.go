package surface_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/transition"
	"codex-proxy-for-claude/internal/translate"
)

// ---- recording observer ----

type observerLog struct {
	mu       sync.Mutex
	events   []string
	bindings []provider.Binding
	accept   provider.AcceptanceResult
	reject   provider.RejectionResult
	// skipWrite makes CommitResponse return its result without invoking the
	// downstream-commit closure.
	skipWrite bool
}

func newObserver(accept provider.AcceptanceResult, reject provider.RejectionResult) *observerLog {
	return &observerLog{accept: accept, reject: reject}
}

func (o *observerLog) CommitResponse(b provider.Binding, d provider.DownstreamCommit) provider.AcceptanceResult {
	o.mu.Lock()
	o.events = append(o.events, "commit")
	o.bindings = append(o.bindings, b)
	o.mu.Unlock()
	if !d.Valid() {
		panic("invalid downstream commit")
	}
	if o.accept == provider.AcceptCommitted && !o.skipWrite {
		d.WriteHeader()
		if !d.Committed() {
			panic("writer not committed")
		}
	}
	return o.accept
}

func (o *observerLog) Reject(f provider.FailureClass) provider.RejectionResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "reject:"+string(f))
	return o.reject
}

func (o *observerLog) Finished(provider.PostCommitOutcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "finished")
}

func (o *observerLog) TerminateInternalPanic(bool) provider.PanicTermination {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "panic")
	return provider.PanicAlreadyTerminal
}

func (o *observerLog) log() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

// ---- counting body view ----

type countingView struct {
	inner   provider.BodyView
	mu      sync.Mutex
	clones  [][]byte
	readers int
}

func (v *countingView) Len() int { return v.inner.Len() }
func (v *countingView) Reader() io.Reader {
	v.mu.Lock()
	v.readers++
	v.mu.Unlock()
	return v.inner.Reader()
}
func (v *countingView) Clone() []byte {
	c := v.inner.Clone()
	v.mu.Lock()
	v.clones = append(v.clones, c)
	v.mu.Unlock()
	return c
}

// ---- fixture ----

type adapterFixture struct {
	t        *testing.T
	handler  *surface.Handler
	server   http.Handler
	token    string
	registry *modelregistry.CatalogRegistry
	sigStore *translate.SigStore
	key      []byte
	limiter  surface.LocalLimiter
	breaker  *router.Breaker
	db       *store.Store

	mu          sync.Mutex
	serve       func(w http.ResponseWriter, r *http.Request)
	bodyNone    bool
	completions []httpserver.RequestCompletion
}

func newSurfaceHandler(t *testing.T, cfg config.Config, clients map[credentials.Subscription]surface.StreamResponses, limiter surface.LocalLimiter) (*surface.Handler, *store.Store, *health.Registry, *translate.SigStore, []byte, *router.Breaker, surface.LocalLimiter) {
	t.Helper()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	catalogs := testCatalogs()
	lookup := func(subscription credentials.Subscription) []codex.Model {
		return append([]codex.Model(nil), catalogs[subscription]...)
	}
	statuses := health.NewRegistry()
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		if err := statuses.Set(string(subscription), credentials.StatusOK, string(subscription)); err != nil {
			t.Fatal(err)
		}
	}
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 100})
	if err != nil {
		t.Fatal(err)
	}
	routerInstance, err := router.New(router.Options{
		Config: cfg, Catalog: router.CatalogLookup(lookup),
		AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
		Breaker:    breaker, Affinity: affinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	sigStore, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if limiter == nil {
		limiter = meter.NewLimiter(meter.LimiterOptions{})
	}
	key := bytes.Repeat([]byte{3}, 32)
	handler, err := surface.New(surface.Dependencies{
		Config: cfg, Catalog: lookup, Router: routerInstance, Clients: clients, Limiter: limiter, Limits: limits,
		Recorder: meter.NewRecorder(database, meter.RecorderOptions{}), SigStore: sigStore, SignatureKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler, database, statuses, sigStore, key, breaker, limiter
}

func newAdapterFixture(t *testing.T, clients map[credentials.Subscription]surface.StreamResponses) *adapterFixture {
	t.Helper()
	cfg := testConfig()
	handler, database, statuses, sigStore, key, breaker, limiter := newSurfaceHandler(t, cfg, clients, nil)
	issued, err := clientkeys.New(database).Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := modelregistry.NewConfiguredRegistry(cfg, modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Publish(testCatalogs()); err != nil {
		t.Fatal(err)
	}
	f := &adapterFixture{t: t, handler: handler, token: issued.Plaintext, registry: registry, sigStore: sigStore, key: key, limiter: limiter, breaker: breaker, db: database}
	f.server = httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database),
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			serve := f.serve
			f.mu.Unlock()
			serve(w, r)
		}),
		RequestComplete: func(event httpserver.RequestCompletion) {
			f.mu.Lock()
			f.completions = append(f.completions, event)
			f.mu.Unlock()
		},
	})
	return f
}

func (f *adapterFixture) lastCompletion() httpserver.RequestCompletion {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.completions) == 0 {
		f.t.Fatal("no request completion")
	}
	return f.completions[len(f.completions)-1]
}

type adapterRun struct {
	outcome  provider.Outcome
	response *httptest.ResponseRecorder
	view     *countingView
	rBody    []byte
}

func (f *adapterFixture) selection(model string) (*modelregistry.Selection, transition.Target) {
	f.t.Helper()
	snapshot := f.registry.Acquire()
	defer snapshot.Release()
	selection, ok := snapshot.Resolve(model, nil)
	if !ok {
		f.t.Fatalf("model %q not resolvable", model)
	}
	return &selection, transition.Target{Provider: provider.KindOpenAI, RequestedModel: model, SelectionFingerprint: selection.Fingerprint}
}

func (f *adapterFixture) run(adapter *surface.CodexAdapter, observer provider.Observer, body string) adapterRun {
	f.t.Helper()
	selection, target := f.selection("gpt")
	var run adapterRun
	f.mu.Lock()
	f.serve = func(w http.ResponseWriter, r *http.Request) {
		view, ok := httpserver.BodyFromContext(r.Context())
		if !ok {
			f.t.Fatal("no body view")
		}
		run.rBody, _ = io.ReadAll(r.Body)
		run.view = &countingView{inner: view}
		run.outcome = adapter.Serve(r.Context(), w, r, run.view, target, selection, observer)
	}
	f.mu.Unlock()
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(body))
	request.Header.Set(httpserver.LocalKeyHeader, f.token)
	request.Header.Set("content-type", "application/json")
	run.response = httptest.NewRecorder()
	f.server.ServeHTTP(run.response, request)
	return run
}

func newTestAdapter(t *testing.T, f *adapterFixture, usage surface.CodexUsageReporter) *surface.CodexAdapter {
	t.Helper()
	adapter, err := surface.NewCodexAdapter(f.handler, usage)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func okClients(frames func() []codex.Frame) map[credentials.Subscription]surface.StreamResponses {
	return map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: frames()}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: frames()}, nil
		},
	}
}

const bufferedBody = `{"model":"gpt","stream":false,"messages":[{"role":"user","content":"hi"}]}`
const streamingBody = `{"model":"gpt","stream":true,"messages":[{"role":"user","content":"hi"}]}`

func TestAdapterCommitsExactlyOnceForStreamingAndBuffered(t *testing.T) {
	for _, stream := range []bool{false, true} {
		f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("hello", 3, 2) }))
		var reports []provider.UsageObservation
		adapter := newTestAdapter(t, f, func(_ context.Context, _ string, b provider.Binding, u provider.UsageObservation) error {
			if !b.Valid() || b.Provider != provider.KindOpenAI {
				t.Errorf("report binding = %+v", b)
			}
			reports = append(reports, u)
			return nil
		})
		observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
		body := bufferedBody
		if stream {
			body = streamingBody
		}
		run := f.run(adapter, observer, body)
		if got := observer.log(); len(got) != 1 || got[0] != "commit" {
			t.Fatalf("stream=%v observer events = %v", stream, got)
		}
		b := observer.bindings[0]
		if b != (provider.Binding{Provider: provider.KindOpenAI, RequestedModel: "gpt", ActualModel: "gpt-5.5", AccountRoute: provider.RoutePro, Subscription: credentials.Pro}) {
			t.Fatalf("binding = %+v", b)
		}
		want := provider.Outcome{Accepted: true, Status: 200, Stream: stream, PostCommit: provider.PostComplete}
		if run.outcome != want || !run.outcome.Valid() {
			t.Fatalf("stream=%v outcome = %+v", stream, run.outcome)
		}
		if run.response.Code != 200 || !strings.Contains(run.response.Body.String(), "hello") {
			t.Fatalf("stream=%v response = %d %s", stream, run.response.Code, run.response.Body.String())
		}
		if len(reports) != 1 || reports[0].Input != 3 || reports[0].Output != 2 || reports[0].Status != 200 {
			t.Fatalf("usage reports = %+v", reports)
		}
	}
}

func TestCommitNonCommittedResultsHaveFixedWireBehavior(t *testing.T) {
	cases := []struct {
		accept  provider.AcceptanceResult
		status  int
		failure provider.FailureClass
		body    string
	}{
		{provider.AcceptCanceled, 0, provider.FailureCanceled, ""},
		{provider.AcceptConflict, http.StatusServiceUnavailable, provider.FailureAcceptanceConflict, "service unavailable"},
		{provider.AcceptWriteFailed, http.StatusInternalServerError, provider.FailureCommitInvariant, "internal error"},
	}
	for _, stream := range []bool{false, true} {
		for _, tc := range cases {
			f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("secret-output", 1, 1) }))
			var reports int
			adapter := newTestAdapter(t, f, func(context.Context, string, provider.Binding, provider.UsageObservation) error {
				reports++
				return nil
			})
			observer := newObserver(tc.accept, provider.RejectRecorded)
			body := bufferedBody
			if stream {
				body = streamingBody
			}
			run := f.run(adapter, observer, body)
			if got := observer.log(); len(got) != 1 || got[0] != "commit" {
				t.Fatalf("%s: events = %v (no Reject after CommitResponse)", tc.accept, got)
			}
			if run.outcome.Accepted || run.outcome.Failure != tc.failure || !run.outcome.Valid() {
				t.Fatalf("%s: outcome = %+v", tc.accept, run.outcome)
			}
			if strings.Contains(run.response.Body.String(), "secret-output") {
				t.Fatalf("%s: output leaked after refusal: %s", tc.accept, run.response.Body.String())
			}
			if tc.status == 0 {
				if run.response.Body.Len() != 0 {
					t.Fatalf("canceled wrote %q", run.response.Body.String())
				}
			} else if run.response.Code != tc.status || !strings.Contains(run.response.Body.String(), tc.body) ||
				run.response.Result().Header.Get("X-Codex-Proxy-Subscription") != "" {
				t.Fatalf("%s: response = %d %v %s", tc.accept, run.response.Code, run.response.Header(), run.response.Body.String())
			}
			// A refused commit delivered nothing, so it reports no usage (the
			// native adapter's test enforces the same rule).
			if reports != 0 {
				t.Fatalf("%s stream=%v: refused commit reported usage %d time(s)", tc.accept, stream, reports)
			}
		}
	}
}

func TestRejectOnlyForFinalPrecommitFailure(t *testing.T) {
	rejected := func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
		return nil, &codex.ProviderError{StatusCode: 400, Kind: codex.ErrorUpstream4xx, Type: "invalid_request_error"}
	}
	for _, tc := range []struct {
		reject provider.RejectionResult
		status int
		want   provider.FailureClass
	}{
		{provider.RejectRecorded, http.StatusBadRequest, provider.FailureUpstreamStatus},
		{provider.RejectCanceled, 0, provider.FailureCanceled},
		{provider.RejectConflict, http.StatusServiceUnavailable, provider.FailureAcceptanceConflict},
	} {
		f := newAdapterFixture(t, map[credentials.Subscription]surface.StreamResponses{credentials.Pro: rejected, credentials.Enterprise: rejected})
		observer := newObserver(provider.AcceptCommitted, tc.reject)
		run := f.run(newTestAdapter(t, f, nil), observer, bufferedBody)
		if got := observer.log(); len(got) != 1 || got[0] != "reject:upstream_status" {
			t.Fatalf("%s: events = %v", tc.reject, got)
		}
		want := provider.Outcome{Status: 400, Failure: tc.want}
		if run.outcome != want || !run.outcome.Valid() {
			t.Fatalf("%s: outcome = %+v", tc.reject, run.outcome)
		}
		if tc.status == 0 {
			if run.response.Body.Len() != 0 {
				t.Fatalf("canceled reject wrote %q", run.response.Body.String())
			}
		} else if run.response.Code != tc.status {
			t.Fatalf("%s: status = %d", tc.reject, run.response.Code)
		}
	}
	// A local precommit failure (unsupported effort) is rejected as a
	// translation failure without contacting the upstream.
	var calls int
	counting := func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
		calls++
		return &sliceStream{frames: textFrames("x", 1, 1)}, nil
	}
	f := newAdapterFixture(t, map[credentials.Subscription]surface.StreamResponses{credentials.Pro: counting, credentials.Enterprise: counting})
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	run := f.run(newTestAdapter(t, f, nil), observer, `{"model":"gpt","messages":"not-an-array"}`)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:translation" || calls != 0 || run.response.Code != 400 {
		t.Fatalf("local reject events=%v calls=%d status=%d", got, calls, run.response.Code)
	}
}

func TestRetryUsesOneObserverAcrossCodexRetryLoopWithoutCrossingIsolation(t *testing.T) {
	var proCalls, enterpriseCalls int
	var enterpriseBody []byte
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			return nil, &codex.ProviderError{StatusCode: 503, Kind: codex.ErrorUpstream5xx,
				Usage: providerUsage(5, 0), UsagePresent: true}
		},
		credentials.Enterprise: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			enterpriseBody = append([]byte(nil), request.Body...)
			return &sliceStream{frames: textFrames("recovered", 2, 1)}, nil
		},
	}
	f := newAdapterFixture(t, clients)
	var ids []string
	var routes []provider.AccountRoute
	adapter := newTestAdapter(t, f, func(_ context.Context, id string, b provider.Binding, _ provider.UsageObservation) error {
		ids = append(ids, id)
		routes = append(routes, b.AccountRoute)
		return errors.New("reporter down") // must not change the wire outcome
	})
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	run := f.run(adapter, observer, bufferedBody)
	if proCalls != 1 || enterpriseCalls != 1 {
		t.Fatalf("calls = %d/%d", proCalls, enterpriseCalls)
	}
	if got := observer.log(); len(got) != 1 || got[0] != "commit" || observer.bindings[0].Subscription != credentials.Enterprise ||
		observer.bindings[0].AccountRoute != provider.RouteEnterprise {
		t.Fatalf("events=%v bindings=%+v", got, observer.bindings)
	}
	if !run.outcome.Accepted || run.outcome.PostCommit != provider.PostComplete || run.response.Code != 200 {
		t.Fatalf("outcome=%+v status=%d", run.outcome, run.response.Code)
	}
	if len(routes) != 2 || routes[0] != provider.RoutePro || routes[1] != provider.RouteEnterprise ||
		!strings.Contains(ids[0], ":attempt:") || strings.Contains(ids[1], ":attempt:") {
		t.Fatalf("usage ids=%v routes=%v", ids, routes)
	}
	if !bytes.Contains(enterpriseBody, []byte(`"model":"gpt-5.5"`)) {
		t.Fatalf("enterprise body = %s", enterpriseBody)
	}
}

func TestOutcomeReportsPostCommitStreamFailureWithoutReject(t *testing.T) {
	var proCalls, enterpriseCalls int
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls++
			return &sliceStream{frames: textFrames("partial", 1, 1)[:1], err: &codex.ProviderError{Kind: codex.ErrorUpstream5xx, Code: "server_error"}}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls++
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	f := newAdapterFixture(t, clients)
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	run := f.run(newTestAdapter(t, f, nil), observer, streamingBody)
	if got := observer.log(); len(got) != 1 || got[0] != "commit" {
		t.Fatalf("events = %v", got)
	}
	want := provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostStreamFailure}
	if run.outcome != want || proCalls != 1 || enterpriseCalls != 0 || !strings.Contains(run.response.Body.String(), "event: error") {
		t.Fatalf("outcome=%+v calls=%d/%d body=%s", run.outcome, proCalls, enterpriseCalls, run.response.Body.String())
	}
}

func TestAdapterReadsOnlyTheBodyViewThroughOneZeroedClone(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("hello", 1, 1) }))
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	run := f.run(newTestAdapter(t, f, nil), observer, bufferedBody)
	if len(run.rBody) != 0 {
		t.Fatalf("r.Body bridge still carries the payload: %q", run.rBody)
	}
	if len(run.view.clones) != 1 || run.view.readers != 0 {
		t.Fatalf("clones=%d readers=%d, want exactly one clone and no second full read", len(run.view.clones), run.view.readers)
	}
	if clone := run.view.clones[0]; len(clone) != len(bufferedBody) || !bytes.Equal(clone, make([]byte, len(clone))) {
		t.Fatalf("clone not zeroed: %q", clone)
	}
	if run.response.Code != 200 {
		t.Fatalf("status = %d", run.response.Code)
	}
}

func TestAdapterThinkingUsesCdxp1MarkersWithAndWithoutContinuity(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	reasoning := func(encrypted string) []codex.Frame {
		field := ""
		if encrypted != "" {
			field = `"encrypted_content":"` + encrypted + `",`
		}
		return append([]codex.Frame{
			{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"r1","type":"reasoning",` + field + `"summary":[{"type":"summary_text","text":"think"}]}}`)},
			{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":1,"item":{"id":"m1","type":"message","content":[{"type":"output_text","text":"done"}]}}`)},
		}, codex.Frame{Event: "response.completed", Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)})
	}
	next := "cipher-one"
	client := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, append([]byte(nil), request.Body...))
		return &sliceStream{frames: reasoning(next)}, nil
	}
	f := newAdapterFixture(t, map[credentials.Subscription]surface.StreamResponses{credentials.Pro: client, credentials.Enterprise: client})
	adapter := newTestAdapter(t, f, nil)
	signature := func(body string) string {
		index := strings.Index(body, `"signature":"`)
		if index < 0 {
			t.Fatalf("no signature in %s", body)
		}
		rest := body[index+len(`"signature":"`):]
		return rest[:strings.IndexByte(rest, '"')]
	}
	for _, stream := range []bool{false, true} {
		for _, encrypted := range []string{"cipher-one", ""} {
			next = encrypted
			body := bufferedBody
			if stream {
				body = streamingBody
			}
			run := f.run(adapter, newObserver(provider.AcceptCommitted, provider.RejectRecorded), body)
			sig := signature(run.response.Body.String())
			if marker := transition.VerifyMarker(f.key, sig); !marker.Valid() || marker.Route() != transition.MarkerRoutePro {
				t.Fatalf("stream=%v encrypted=%q: signature %q is not a verified cdxp1 marker", stream, encrypted, sig)
			}
			// Presenting the marker back restores continuity only when it exists.
			follow := `{"model":"gpt","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"think","signature":"` + sig + `"},{"type":"text","text":"done"}]},{"role":"user","content":"b"}]}`
			next = "cipher-two"
			f.run(adapter, newObserver(provider.AcceptCommitted, provider.RejectRecorded), follow)
			last := bodies[len(bodies)-1]
			if restored := bytes.Contains(last, []byte("cipher-one")); restored != (encrypted != "") {
				t.Fatalf("stream=%v encrypted=%q: continuity restored=%v body=%s", stream, encrypted, restored, last)
			}
		}
	}
}

func TestAdapterCodexCounterReportsNoCapacityAndNoObserver(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("x", 1, 1) }))
	counter := surface.NewCodexCounter(f.handler)
	selection, target := f.selection("gpt")
	var result provider.RelayResult
	var view *countingView
	f.mu.Lock()
	f.serve = func(w http.ResponseWriter, r *http.Request) {
		inner, _ := httpserver.BodyFromContext(r.Context())
		view = &countingView{inner: inner}
		result = counter.Count(r.Context(), w, r, view, target, selection)
	}
	f.mu.Unlock()
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"count me"}]}`))
	request.Header.Set(httpserver.LocalKeyHeader, f.token)
	request.Header.Set("content-type", "application/json")
	response := httptest.NewRecorder()
	f.server.ServeHTTP(response, request)
	if result != (provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityNotRequired, Status: 200}) || !result.Valid() {
		t.Fatalf("result = %+v", result)
	}
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"input_tokens"`) {
		t.Fatalf("response = %d %s", response.Code, response.Body.String())
	}
	if len(view.clones) != 1 || !bytes.Equal(view.clones[0], make([]byte, len(view.clones[0]))) {
		t.Fatal("count did not take exactly one zeroed clone")
	}
	// A contract violation is a fixed local 500 without capacity.
	wrong := target
	wrong.SelectionFingerprint[0] ^= 1
	f.mu.Lock()
	f.serve = func(w http.ResponseWriter, r *http.Request) {
		inner, _ := httpserver.BodyFromContext(r.Context())
		result = counter.Count(r.Context(), w, r, inner, wrong, selection)
	}
	f.mu.Unlock()
	request = httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt","messages":[]}`))
	request.Header.Set(httpserver.LocalKeyHeader, f.token)
	f.server.ServeHTTP(httptest.NewRecorder(), request)
	if result.Outcome != provider.RelayLocalError || result.Status != 500 || result.Capacity != provider.CapacityNotRequired {
		t.Fatalf("contract result = %+v", result)
	}
}

func TestAdapterRequiresSignatureKeyAndRejectsContractViolations(t *testing.T) {
	if _, err := surface.NewCodexAdapter(nil, nil); err == nil {
		t.Fatal("nil handler accepted")
	}
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("x", 1, 1) }))
	adapter := newTestAdapter(t, f, nil)
	selection, target := f.selection("gpt")
	wrong := target
	wrong.Provider = provider.KindAnthropic
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	f.mu.Lock()
	var outcome provider.Outcome
	f.serve = func(w http.ResponseWriter, r *http.Request) {
		inner, _ := httpserver.BodyFromContext(r.Context())
		outcome = adapter.Serve(r.Context(), w, r, inner, wrong, selection, observer)
	}
	f.mu.Unlock()
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(bufferedBody))
	request.Header.Set(httpserver.LocalKeyHeader, f.token)
	response := httptest.NewRecorder()
	f.server.ServeHTTP(response, request)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:translation" || response.Code != 500 || outcome.Failure != provider.FailureTranslation {
		t.Fatalf("contract violation events=%v status=%d outcome=%+v", got, response.Code, outcome)
	}
}

func providerUsage(input, output int64) canonical.ProviderUsage {
	return canonical.ProviderUsage{InputTokens: input, OutputTokens: output}
}

func TestCommitRefusalRequestLogMatchesTheWire(t *testing.T) {
	for _, tc := range []struct {
		accept provider.AcceptanceResult
		reject provider.RejectionResult
		failed bool
		status int
		errTyp string
	}{
		{accept: provider.AcceptConflict, status: 503, errTyp: "api_error"},
		{accept: provider.AcceptWriteFailed, status: 500, errTyp: "api_error"},
		{accept: provider.AcceptCanceled, status: 499, errTyp: "client_canceled"},
		{accept: provider.AcceptCommitted, reject: provider.RejectConflict, failed: true, status: 503, errTyp: "api_error"},
		{accept: provider.AcceptCommitted, reject: provider.RejectCanceled, failed: true, status: 499, errTyp: "client_canceled"},
	} {
		clients := okClients(func() []codex.Frame { return textFrames("x", 1, 1) })
		if tc.failed {
			rejected := func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
				return nil, &codex.ProviderError{StatusCode: 400, Kind: codex.ErrorUpstream4xx}
			}
			clients = map[credentials.Subscription]surface.StreamResponses{credentials.Pro: rejected, credentials.Enterprise: rejected}
		}
		f := newAdapterFixture(t, clients)
		run := f.run(newTestAdapter(t, f, nil), newObserver(tc.accept, tc.reject), bufferedBody)
		if tc.status != 499 && run.response.Code != tc.status {
			t.Fatalf("%s/%s: wire = %d", tc.accept, tc.reject, run.response.Code)
		}
		var status int
		var errorType string
		if err := f.db.QueryRow(`SELECT status, coalesce(error_type,'') FROM request_log`).Scan(&status, &errorType); err != nil {
			t.Fatal(err)
		}
		if status != tc.status || errorType != tc.errTyp {
			t.Fatalf("%s/%s: logged %d %q, want %d %q", tc.accept, tc.reject, status, errorType, tc.status, tc.errTyp)
		}
	}
}

// A gateway selection for a different model than the body names is a
// contract failure. The counter answers it like the Messages adapter (a
// fixed 500), not with a client-facing 404 "model not found" for a model the
// gateway had just selected, which is what it used to do.
func TestAdapterCodexCounterSelectionMismatchIsContractFailure(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("x", 1, 1) }))
	counter := surface.NewCodexCounter(f.handler)
	selection, target := f.selection("gpt")
	var result provider.RelayResult
	f.mu.Lock()
	f.serve = func(w http.ResponseWriter, r *http.Request) {
		inner, _ := httpserver.BodyFromContext(r.Context())
		result = counter.Count(r.Context(), w, r, inner, target, selection)
	}
	f.mu.Unlock()
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt-pro","messages":[{"role":"user","content":"count me"}]}`))
	request.Header.Set(httpserver.LocalKeyHeader, f.token)
	request.Header.Set("content-type", "application/json")
	response := httptest.NewRecorder()
	f.server.ServeHTTP(response, request)
	if result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusInternalServerError}) ||
		response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), `"api_error"`) {
		t.Fatalf("selection/body mismatch: result=%+v status=%d body=%s", result, response.Code, response.Body.String())
	}
}

// The single body clone is zeroed on every result, including a request that
// fails to parse (400); only the 200 path was checked, so zeroing only after
// a successful parse would have left the prompt copy in memory unnoticed.
func TestAdapterZeroesCloneOnParseFailure(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("hello", 1, 1) }))
	observer := newObserver(provider.AcceptCommitted, provider.RejectRecorded)
	truncated := `{"model":"gpt","stream":false,"messages":[{"role":"user","content":"secret-prompt"}]`
	run := f.run(newTestAdapter(t, f, nil), observer, truncated)
	if run.response.Code != http.StatusBadRequest {
		t.Fatalf("truncated body status = %d, want 400", run.response.Code)
	}
	if len(run.view.clones) != 1 {
		t.Fatalf("clones = %d, want exactly one", len(run.view.clones))
	}
	if clone := run.view.clones[0]; !bytes.Equal(clone, make([]byte, len(clone))) {
		t.Fatalf("clone not zeroed after a parse failure: %q", clone)
	}
}

// TestMeteringIntegrationCodexAdapterDispatchDiagnostics proves the Codex
// adapter's closed section-13 transport report reaches the request audit:
// a dispatched success is complete/committed and attributed to the Codex
// subscription, an upstream rejection is upstream_error before commitment,
// and a local failure before the Codex endpoint is not_dispatched.
func TestMeteringIntegrationCodexAdapterDispatchDiagnostics(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("hello", 3, 2) }))
	f.run(newTestAdapter(t, f, nil), newObserver(provider.AcceptCommitted, provider.RejectRecorded), bufferedBody)
	got := f.lastCompletion()
	if got.TransportOutcome != diagnostics.TransportComplete || got.CommitState != diagnostics.CommitCommitted ||
		got.ProviderKind != diagnostics.ProviderOpenAI || got.AccountRoute != diagnostics.RoutePro || got.Status != 200 {
		t.Fatalf("success completion = %+v", got)
	}

	rejected := func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
		return nil, &codex.ProviderError{StatusCode: 400, Kind: codex.ErrorUpstream4xx, Type: "invalid_request_error"}
	}
	f = newAdapterFixture(t, map[credentials.Subscription]surface.StreamResponses{credentials.Pro: rejected, credentials.Enterprise: rejected})
	f.run(newTestAdapter(t, f, nil), newObserver(provider.AcceptCommitted, provider.RejectRecorded), bufferedBody)
	got = f.lastCompletion()
	if got.TransportOutcome != diagnostics.TransportUpstreamError || got.CommitState != diagnostics.CommitPrecommit || got.Status != 400 {
		t.Fatalf("rejected completion = %+v", got)
	}

	f = newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("x", 1, 1) }))
	f.run(newTestAdapter(t, f, nil), newObserver(provider.AcceptCommitted, provider.RejectRecorded), `{"model":"gpt","messages":"not-an-array"}`)
	got = f.lastCompletion()
	if got.TransportOutcome != diagnostics.TransportNotDispatched || got.CommitState != diagnostics.CommitPrecommit ||
		got.ProviderKind != "" || got.AccountRoute != "" {
		t.Fatalf("local failure completion = %+v", got)
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM request_log WHERE provider IS NULL AND account_route IS NULL AND subscription IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unpinned pre-dispatch failure log rows with a null provider = %d, %v", count, err)
	}
}

// TestMeteringIntegrationRegistryIsSharedWithTheGateway proves the handler
// exposes its own registry (the one the Codex adapter adapts selections
// against), so the composition root shares one local catalogue.
func TestMeteringIntegrationRegistryIsSharedWithTheGateway(t *testing.T) {
	f := newAdapterFixture(t, okClients(func() []codex.Frame { return textFrames("x", 1, 1) }))
	registry := f.handler.Registry()
	if registry == nil || registry != f.handler.Registry() {
		t.Fatal("handler registry unavailable or not stable")
	}
	snapshot := registry.Acquire()
	defer snapshot.Release()
	if _, ok := snapshot.Resolve("gpt", nil); !ok {
		t.Fatal("shared registry does not resolve the configured alias")
	}
	var none *surface.Handler
	if none.Registry() != nil {
		t.Fatal("nil handler returned a registry")
	}
}
