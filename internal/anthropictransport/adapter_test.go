package anthropictransport

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
)

type recordingObserver struct {
	mu       sync.Mutex
	events   []string
	bindings []provider.Binding
	accept   provider.AcceptanceResult
	reject   provider.RejectionResult
}

func (o *recordingObserver) CommitResponse(b provider.Binding, d provider.DownstreamCommit) provider.AcceptanceResult {
	o.mu.Lock()
	o.events = append(o.events, "commit")
	o.bindings = append(o.bindings, b)
	o.mu.Unlock()
	if o.accept == provider.AcceptCommitted {
		if d.Committed() {
			panic("committed before WriteHeader")
		}
		d.WriteHeader()
		if !d.Committed() {
			panic("WriteHeader did not commit")
		}
	}
	return o.accept
}

func (o *recordingObserver) Reject(f provider.FailureClass) provider.RejectionResult {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "reject:"+string(f))
	return o.reject
}

func (o *recordingObserver) Finished(provider.PostCommitOutcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "finished")
}

func (o *recordingObserver) TerminateInternalPanic(bool) provider.PanicTermination {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "panic")
	return provider.PanicAlreadyTerminal
}

func (o *recordingObserver) log() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

type serveRun struct {
	outcome provider.Outcome
	status  int
	header  http.Header
	body    string
	err     error
}

// runServe drives one Adapter.Serve behind a real downstream server.
func runServe(t *testing.T, adapter *Adapter, observer provider.Observer, body string, header http.Header) serveRun {
	t.Helper()
	outcomes := make(chan provider.Outcome, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		outcomes <- adapter.Serve(r.Context(), w, r, &testBody{b: raw}, anthropicTarget(), nil, observer)
	})
	req, err := http.NewRequest(http.MethodPost, ds.URL+"/anthropic/v1/messages?beta=true", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "")
	var run serveRun
	resp, err := plainClient().Do(req)
	run.err = err
	if err == nil {
		raw, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		run.status, run.header, run.body, run.err = resp.StatusCode, resp.Header, string(raw), rerr
	}
	select {
	case run.outcome = <-outcomes:
	case <-time.After(10 * time.Second):
		t.Fatal("adapter did not return")
	}
	return run
}

const nonstreamReply = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":2,"cache_creation_input_tokens":1}}`

func TestAdapterCommitsOnceOn2xxBufferedAndStreaming(t *testing.T) {
	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, tc := range []struct {
		name, contentType, reply string
		stream                   bool
		input, output            int64
	}{
		{"buffered", "application/json", nonstreamReply, false, 11, 7},
		{"streaming", "text/event-stream", sse, true, 5, 9},
	} {
		var hits atomic.Int32
		var gotBody, gotKey, gotAuth string
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			gotBody, gotKey, gotAuth = string(raw), r.Header.Get("X-Api-Key"), r.Header.Get("Authorization")
			w.Header().Set("Content-Type", tc.contentType)
			w.Header().Set("Request-Id", "req_up")
			_, _ = io.WriteString(w, tc.reply)
		})
		pool := newTestPool(1)
		var reports []provider.UsageObservation
		var reportBinding provider.Binding
		adapter := NewAdapter(testClient(t, testOptions(), up), pool, func(_ context.Context, b provider.Binding, u provider.UsageObservation) error {
			reportBinding = b
			reports = append(reports, u)
			return nil
		})
		observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
		run := runServe(t, adapter, observer, `{"model":"claude-sonnet-4-5","messages":[]}`,
			pairsHeader([][2]string{{"Authorization", "Bearer oauth"}, {"X-Api-Key", "cdx_" + strings.Repeat("A", 32)}}))
		if got := observer.log(); len(got) != 1 || got[0] != "commit" {
			t.Fatalf("%s: events = %v", tc.name, got)
		}
		want := provider.Outcome{Accepted: true, Status: 200, Stream: tc.stream, PostCommit: provider.PostComplete}
		if run.outcome != want || !run.outcome.Valid() {
			t.Fatalf("%s: outcome = %+v", tc.name, run.outcome)
		}
		if run.status != 200 || run.body != tc.reply || hits.Load() != 1 {
			t.Fatalf("%s: relay status=%d hits=%d body=%q", tc.name, run.status, hits.Load(), run.body)
		}
		if gotBody != `{"model":"claude-sonnet-4-5","messages":[]}` || gotAuth != "Bearer oauth" || gotKey != "" {
			t.Fatalf("%s: upstream body=%q auth=%q key=%q (local cdx_ key must never be forwarded)", tc.name, gotBody, gotAuth, gotKey)
		}
		b := observer.bindings[0]
		if b != (provider.Binding{Provider: provider.KindAnthropic, RequestedModel: "claude-sonnet-4-5", ActualModel: "claude-sonnet-4-5", AccountRoute: provider.RouteActiveOAuth}) || !b.Valid() {
			t.Fatalf("%s: binding = %+v", tc.name, b)
		}
		if len(reports) != 1 || reports[0].Input != tc.input || reports[0].Output != tc.output || reports[0].UpstreamRequestID != "req_up" || reportBinding != b {
			t.Fatalf("%s: reports = %+v", tc.name, reports)
		}
		if inUse, acquired, released := pool.counts(); inUse != 0 || acquired != 1 || released != 1 {
			t.Fatalf("%s: pool = %d/%d/%d", tc.name, inUse, acquired, released)
		}
	}
}

func TestCommitRefusalHasFixedWireBehaviorAndNoReject(t *testing.T) {
	for _, tc := range []struct {
		accept  provider.AcceptanceResult
		status  int
		failure provider.FailureClass
	}{
		{provider.AcceptCanceled, 0, provider.FailureCanceled},
		{provider.AcceptConflict, http.StatusServiceUnavailable, provider.FailureAcceptanceConflict},
		{provider.AcceptWriteFailed, http.StatusInternalServerError, provider.FailureCommitInvariant},
	} {
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Upstream-Secret", "leak")
			_, _ = io.WriteString(w, `{"secret":"upstream-output"}`)
		})
		var reports int
		adapter := NewAdapter(testClient(t, testOptions(), up), newTestPool(1), func(context.Context, provider.Binding, provider.UsageObservation) error {
			reports++
			return nil
		})
		observer := &recordingObserver{accept: tc.accept, reject: provider.RejectRecorded}
		run := runServe(t, adapter, observer, `{"model":"m"}`, nil)
		if got := observer.log(); len(got) != 1 || got[0] != "commit" {
			t.Fatalf("%s: events = %v", tc.accept, got)
		}
		if run.outcome.Accepted || run.outcome.Failure != tc.failure || run.outcome.Status != 200 || !run.outcome.Valid() {
			t.Fatalf("%s: outcome = %+v", tc.accept, run.outcome)
		}
		if strings.Contains(run.body, "upstream-output") || run.header.Get("X-Upstream-Secret") != "" || reports != 0 {
			t.Fatalf("%s: upstream bytes leaked after refusal: %d %v %q reports=%d", tc.accept, run.status, run.header, run.body, reports)
		}
		if tc.status == 0 {
			if run.err == nil && run.body != "" {
				t.Fatalf("canceled wrote %d %q", run.status, run.body)
			}
		} else if run.status != tc.status {
			t.Fatalf("%s: status = %d", tc.accept, run.status)
		}
	}
}

func TestRejectOnceForUpstreamStatusAndPrecommitFailures(t *testing.T) {
	for _, tc := range []struct {
		reject provider.RejectionResult
		status int
		want   provider.FailureClass
	}{
		{provider.RejectRecorded, 429, provider.FailureUpstreamStatus},
		{provider.RejectCanceled, 0, provider.FailureCanceled},
		{provider.RejectConflict, http.StatusServiceUnavailable, provider.FailureAcceptanceConflict},
	} {
		var hits atomic.Int32
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"upstream"}}`)
		})
		observer := &recordingObserver{accept: provider.AcceptCommitted, reject: tc.reject}
		run := runServe(t, NewAdapter(testClient(t, testOptions(), up), newTestPool(1), nil), observer, `{"model":"m"}`, nil)
		if got := observer.log(); len(got) != 1 || got[0] != "reject:upstream_status" {
			t.Fatalf("%s: events = %v", tc.reject, got)
		}
		if want := (provider.Outcome{Status: 429, Failure: tc.want}); run.outcome != want {
			t.Fatalf("%s: outcome = %+v", tc.reject, run.outcome)
		}
		if hits.Load() != 1 {
			t.Fatalf("%s: native inference retried: hits=%d", tc.reject, hits.Load())
		}
		switch tc.status {
		case 0:
			if run.err == nil && run.body != "" {
				t.Fatalf("canceled reject wrote %d %q", run.status, run.body)
			}
		case 429:
			if run.status != 429 || !strings.Contains(run.body, `"message":"upstream"`) {
				t.Fatalf("recorded reject did not relay upstream error: %d %q", run.status, run.body)
			}
		default:
			if run.status != tc.status || strings.Contains(run.body, "upstream") {
				t.Fatalf("conflict = %d %q", run.status, run.body)
			}
		}
	}

	// Capacity exhaustion and transport failure reject before any commit.
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) { t.Error("exhausted request reached upstream") })
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	run := runServe(t, NewAdapter(testClient(t, testOptions(), up), newTestPool(0), nil), observer, `{}`, nil)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:transport" || run.status != 429 || run.outcome.Failure != provider.FailureTransport {
		t.Fatalf("exhausted: events=%v status=%d outcome=%+v", got, run.status, run.outcome)
	}
	dead := testClientFor(t, testOptions(), "http://127.0.0.1:1", nil)
	observer = &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	run = runServe(t, NewAdapter(dead, newTestPool(1), nil), observer, `{}`, nil)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:transport" || run.status != 502 ||
		run.outcome != (provider.Outcome{Failure: provider.FailureTransport}) {
		t.Fatalf("transport: events=%v status=%d outcome=%+v", got, run.status, run.outcome)
	}
}

func TestOutcomeAfterCommitStreamFailureIsNeverRejected(t *testing.T) {
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	var reports int
	run := runServe(t, NewAdapter(testClient(t, testOptions(), up), newTestPool(1), func(context.Context, provider.Binding, provider.UsageObservation) error {
		reports++
		return nil
	}), observer, `{}`, nil)
	if got := observer.log(); len(got) != 1 || got[0] != "commit" {
		t.Fatalf("events = %v", got)
	}
	want := provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostStreamFailure}
	if run.outcome != want || reports != 0 {
		t.Fatalf("outcome = %+v reports=%d", run.outcome, reports)
	}
}

func TestAdapterContractViolationsAndReporterFailureCannotChangeWire(t *testing.T) {
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, nonstreamReply)
	})
	c := testClient(t, testOptions(), up)
	// A panicking reporter is contained.
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	run := runServe(t, NewAdapter(c, newTestPool(1), func(context.Context, provider.Binding, provider.UsageObservation) error {
		panic("reporter exploded")
	}), observer, `{}`, nil)
	if run.status != 200 || run.body != nonstreamReply || !run.outcome.Accepted {
		t.Fatalf("reporter panic changed the wire: %d %+v", run.status, run.outcome)
	}
	// A selection for a native target is a contract violation: local 500.
	observer = &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	outcomes := make(chan provider.Outcome, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		outcomes <- NewAdapter(c, newTestPool(1), nil).Serve(r.Context(), w, r, &testBody{b: []byte(`{}`)}, anthropicTarget(), &modelregistry.Selection{}, observer)
	})
	resp, err := plainClient().Post(ds.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if outcome := <-outcomes; resp.StatusCode != 500 || outcome.Failure != provider.FailureTranslation || len(observer.log()) != 1 {
		t.Fatalf("contract: status=%d outcome=%+v events=%v", resp.StatusCode, outcome, observer.log())
	}
}

func TestAdapterNativeWiringSharesOneNormalPool(t *testing.T) {
	c := testClientFor(t, testOptions(), "http://127.0.0.1:1", nil)
	discovery, native := newTestPool(1), newTestPool(1)
	if _, err := NewNative(c, native, native, nil); err == nil {
		t.Fatal("identical discovery and native pools accepted")
	}
	n, err := NewNative(c, discovery, native, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n.Adapter.native != provider.CapacityPool(native) || n.Counter.native != provider.CapacityPool(native) ||
		n.Models.native != provider.CapacityPool(native) || n.Summary.native != provider.CapacityPool(native) ||
		n.Models.discovery != provider.CapacityPool(discovery) {
		t.Fatal("native operations do not share the one normal native pool")
	}
}

func TestRejectLocalContractFailureIsNotTransport(t *testing.T) {
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) { t.Error("upstream contacted") })
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	// A recorder has no write-deadline support: the relay answers local 500.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	outcome := NewAdapter(testClient(t, testOptions(), up), newTestPool(1), nil).Serve(context.Background(), rec, req,
		&testBody{b: []byte(`{}`)}, anthropicTarget(), nil, observer)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:translation" || rec.Code != 500 ||
		outcome != (provider.Outcome{Failure: provider.FailureTranslation}) {
		t.Fatalf("events=%v status=%d outcome=%+v", got, rec.Code, outcome)
	}
}

func TestRejectMetadataOverrunReportsTheUpstreamStatus(t *testing.T) {
	var hp, tp atomic.Int64
	hp.Store(MaxResponseMetadataBytes - 4000)
	up := startUpstream(t, false, padServer(&hp, &tp, 300))
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	run := runServe(t, NewAdapter(testClient(t, testOptions(), up), newTestPool(1), nil), observer, `{}`, nil)
	if got := observer.log(); len(got) != 1 || got[0] != "reject:transport" || run.status != 502 {
		t.Fatalf("events=%v status=%d", got, run.status)
	}
	if run.outcome != (provider.Outcome{Status: 200, Failure: provider.FailureTransport}) || !run.outcome.Valid() {
		t.Fatalf("outcome = %+v", run.outcome)
	}
}

// TestMeteringIntegrationNativeDispatchReport proves the native adapter's
// single value-free dispatch report: only a request handed to the upstream
// transport is attributed to the provider, and every relay result maps to
// one closed section-13 transport outcome.
func TestMeteringIntegrationNativeDispatchReport(t *testing.T) {
	ok := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_ok")
		_, _ = io.WriteString(w, nonstreamReply)
	})
	bad := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req bad value")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`)
	})
	dead := testClientFor(t, testOptions(), "http://127.0.0.1:1", nil)
	cases := []struct {
		name   string
		client *Client
		pool   *testPool
		header http.Header
		want   DispatchReport
	}{
		{"complete", testClient(t, testOptions(), ok), newTestPool(1), nil, DispatchReport{
			Dispatched: true, Upstream: true, Transport: TransportComplete, Observer: ObservationRecorded,
			Committed: true, UpstreamRequestID: "req_ok", CacheRead: 2, CacheWrite: 1}},
		{"upstream error", testClient(t, testOptions(), bad), newTestPool(1), nil, DispatchReport{
			Dispatched: true, Upstream: true, Transport: TransportUpstreamError, Observer: ObservationMissing}},
		{"connect error", dead, newTestPool(1), nil, DispatchReport{
			Dispatched: true, Transport: TransportConnectError, Observer: ObservationNotApplicable}},
		{"capacity", testClient(t, testOptions(), ok), newTestPool(0), nil, DispatchReport{
			Transport: TransportNotDispatched, Observer: ObservationNotApplicable}},
		{"invalid header", testClient(t, testOptions(), ok), newTestPool(1),
			pairsHeader([][2]string{{"Authorization", "Bearer a"}, {"Authorization", "Bearer b"}}), DispatchReport{
				Transport: TransportNotDispatched, Observer: ObservationNotApplicable}},
	}
	for _, tc := range cases {
		n, err := NewNativeWithOptions(tc.client, newTestPool(1), tc.pool, NativeOptions{
			Dispatch: func(_ context.Context, rep DispatchReport) {
				// Reporter failure never changes the wire.
				defer panic("reporter panic")
				tc.want.Binding = rep.Binding
				if rep != tc.want {
					t.Errorf("%s: report = %+v, want %+v", tc.name, rep, tc.want)
				}
				tc.want.Transport = "reported"
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
		runServe(t, n.Adapter, observer, `{"model":"claude-x"}`, tc.header)
		if tc.want.Transport != "reported" {
			t.Fatalf("%s: no dispatch report delivered", tc.name)
		}
		if b := tc.want.Binding; b.Provider != provider.KindAnthropic || b.AccountRoute != provider.RouteActiveOAuth {
			t.Fatalf("%s: binding = %+v", tc.name, b)
		}
	}
}

func TestMeteringIntegrationLoopbackClientRejectsNonLoopbackOrigins(t *testing.T) {
	for _, origin := range []string{"https://api.anthropic.com", "http://example.com:80", "http://10.0.0.1:80", "http://127.0.0.1", "ftp://127.0.0.1:21"} {
		if c, err := NewLoopbackClient(origin, testOptions()); err == nil || c != nil {
			t.Fatalf("NewLoopbackClient(%q) accepted", origin)
		}
	}
	if c, err := NewLoopbackClient("http://127.0.0.1:9", testOptions()); err != nil || c == nil {
		t.Fatalf("loopback origin rejected: %v", err)
	}
}

// TestMeteringIntegrationNativeHeaderViewIsClosedCallScopedAndRedacted
// proves the composed header view handed to an Anthropic-source summary:
// only the client's own credential, anthropic-*, and User-Agent fields,
// never a local cdx_ key or other header, redacted in every text form, and
// unusable once the request ends.
func TestMeteringIntegrationNativeHeaderViewIsClosedCallScopedAndRedacted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer claude-oauth")
	r.Header.Set("X-Api-Key", "cdx_"+strings.Repeat("A", 32))
	r.Header.Set("Anthropic-Beta", "b1")
	r.Header.Set("User-Agent", "claude-cli/1.0")
	r.Header.Set("Cookie", "secret")
	r.Header.Set("X-Codex-Proxy-Key", "cdx_"+strings.Repeat("B", 32))
	view := NewNativeHeaderView(r)
	out := http.Header{}
	if err := view.Apply(out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 || out.Get("Authorization") != "Bearer claude-oauth" || out.Get("Anthropic-Beta") != "b1" || out.Get("User-Agent") != "claude-cli/1.0" {
		t.Fatalf("applied = %v", out)
	}
	for _, text := range []string{fmt.Sprint(view), fmt.Sprintf("%#v", view)} {
		if strings.Contains(text, "claude-oauth") || !strings.Contains(text, "REDACTED") {
			t.Fatalf("view text %q", text)
		}
	}
	if encoded, err := json.Marshal(view); err != nil || strings.Contains(string(encoded), "oauth") {
		t.Fatalf("view JSON %s %v", encoded, err)
	}
	cancel()
	if err := view.Apply(http.Header{}); err == nil {
		t.Fatal("expired view applied")
	}
	if err := NewNativeHeaderView(nil).Apply(http.Header{}); err == nil {
		t.Fatal("nil request view applied")
	}
}

// negotiatingUpstream answers like Anthropic's edge: it gzips the reply
// whenever the request's Accept-Encoding offers gzip, and sends the plain
// bytes otherwise. It records every Accept-Encoding value it received.
func negotiatingUpstream(t *testing.T, contentType, reply string, seen chan<- []string) *httptest.Server {
	t.Helper()
	return startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		values := r.Header.Values("Accept-Encoding")
		seen <- values
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Request-Id", "req_negotiated")
		w.Header().Set("Vary", "Accept-Encoding")
		offered := strings.ToLower(strings.Join(values, ","))
		if strings.Contains(offered, "gzip") && !strings.Contains(offered, "gzip;q=0") {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, reply)
			_ = zw.Close()
			return
		}
		_, _ = io.WriteString(w, reply)
	})
}

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := io.WriteString(zw, s); err != nil || zw.Close() != nil {
		t.Fatal("gzip")
	}
	return b.Bytes()
}

// TestAdapterMetersGzipRequestingClient is the F-002 regression. Claude
// Code 2.1.318 sends "Accept-Encoding: gzip, deflate, br, zstd". Forwarded
// unchanged, Anthropic compressed the 200 reply, the observer (which never
// decodes) reported not_applicable, and no usage row was ever written for
// a native turn. Inference now asks for identity, so the same reply is
// observed and metered with its exact counters, and the client still
// receives the identical, valid entity (JSON object or SSE stream) without
// a Content-Encoding it would have had to undo.
func TestAdapterMetersGzipRequestingClient(t *testing.T) {
	sse := string(readStreamFixture(t, "sse_cumulative_usage.txt"))
	for _, tc := range []struct {
		name, contentType, reply string
		stream                   bool
		want                     provider.UsageObservation
	}{
		{"buffered", "application/json", nonstreamReply, false,
			provider.UsageObservation{Input: 11, Output: 7, CacheRead: 2, CacheWrite: 1, Status: 200, UpstreamRequestID: "req_negotiated"}},
		{"streaming", "text/event-stream", sse, true,
			provider.UsageObservation{Input: 120, Output: 15, CacheRead: 400, CacheWrite: 30, Status: 200, UpstreamRequestID: "req_negotiated"}},
	} {
		seen := make(chan []string, 1)
		up := negotiatingUpstream(t, tc.contentType, tc.reply, seen)
		var reports []provider.UsageObservation
		var dispatch []DispatchReport
		n, err := NewNativeWithOptions(testClient(t, testOptions(), up), newTestPool(1), newTestPool(1), NativeOptions{
			Usage: func(_ context.Context, _ provider.Binding, u provider.UsageObservation) error {
				reports = append(reports, u)
				return nil
			},
			Dispatch: func(_ context.Context, rep DispatchReport) { dispatch = append(dispatch, rep) },
		})
		if err != nil {
			t.Fatal(err)
		}
		observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
		run := runServe(t, n.Adapter, observer, `{"model":"claude-haiku-5-5","messages":[]}`,
			pairsHeader([][2]string{{"Authorization", "Bearer oauth"}, {"Accept-Encoding", "gzip, deflate, br, zstd"}}))
		if got := <-seen; len(got) != 1 || got[0] != "identity" {
			t.Fatalf("%s: upstream Accept-Encoding = %q, want exactly identity", tc.name, got)
		}
		if run.err != nil || run.status != 200 || run.header.Get("Content-Encoding") != "" || run.body != tc.reply {
			t.Fatalf("%s: client got status=%d encoding=%q body=%q err=%v", tc.name, run.status, run.header.Get("Content-Encoding"), run.body, run.err)
		}
		if !tc.stream && !json.Valid([]byte(run.body)) {
			t.Fatalf("%s: client body is not valid JSON", tc.name)
		}
		if tc.stream && !isEventStream(run.header.Get("Content-Type")) {
			t.Fatalf("%s: client content type %q", tc.name, run.header.Get("Content-Type"))
		}
		if len(reports) != 1 || reports[0] != tc.want {
			t.Fatalf("%s: usage reports = %+v, want %+v", tc.name, reports, tc.want)
		}
		if len(dispatch) != 1 || dispatch[0].Observer != ObservationRecorded || dispatch[0].Transport != TransportComplete ||
			dispatch[0].CacheRead != tc.want.CacheRead || dispatch[0].CacheWrite != tc.want.CacheWrite {
			t.Fatalf("%s: dispatch = %+v", tc.name, dispatch)
		}
	}
}

// TestAdapterKeepsEncodingWhenClientExcludesIdentity: a client that says
// identity;q=0 cannot be sent an unencoded body, so its field is forwarded
// unchanged, the encoded bytes are relayed byte for byte, nothing is ever
// decoded, and that one response stays unmetered (no row, not_applicable).
func TestAdapterKeepsEncodingWhenClientExcludesIdentity(t *testing.T) {
	seen := make(chan []string, 1)
	up := negotiatingUpstream(t, "application/json", nonstreamReply, seen)
	var reports int
	var dispatch []DispatchReport
	n, err := NewNativeWithOptions(testClient(t, testOptions(), up), newTestPool(1), newTestPool(1), NativeOptions{
		Usage:    func(context.Context, provider.Binding, provider.UsageObservation) error { reports++; return nil },
		Dispatch: func(_ context.Context, rep DispatchReport) { dispatch = append(dispatch, rep) },
	})
	if err != nil {
		t.Fatal(err)
	}
	observer := &recordingObserver{accept: provider.AcceptCommitted, reject: provider.RejectRecorded}
	run := runServe(t, n.Adapter, observer, `{"model":"claude-haiku-5-5","messages":[]}`,
		pairsHeader([][2]string{{"Authorization", "Bearer oauth"}, {"Accept-Encoding", "gzip, identity;q=0"}}))
	if got := <-seen; len(got) != 1 || got[0] != "gzip, identity;q=0" {
		t.Fatalf("upstream Accept-Encoding = %q, want the client's own value", got)
	}
	if run.status != 200 || run.header.Get("Content-Encoding") != "gzip" || run.body != string(gzipped(t, nonstreamReply)) {
		t.Fatalf("encoded relay changed: status=%d encoding=%q", run.status, run.header.Get("Content-Encoding"))
	}
	if reports != 0 || len(dispatch) != 1 || dispatch[0].Observer != ObservationNotApplicable || dispatch[0].Transport != TransportComplete {
		t.Fatalf("reports=%d dispatch=%+v", reports, dispatch)
	}
}

// TestCountKeepsClientEncodingNegotiation: only inference is metered, so
// count_tokens (and model detail, which shares serveNative) still forwards
// the client's Accept-Encoding unchanged and relays whatever encoding
// Anthropic chose.
func TestCountKeepsClientEncodingNegotiation(t *testing.T) {
	seen := make(chan []string, 2)
	up := negotiatingUpstream(t, "application/json", `{"input_tokens":42}`, seen)
	c := testClient(t, testOptions(), up)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"claude-haiku-5-5"}`,
		pairsHeader([][2]string{{"Authorization", "Bearer oauth"}, {"Accept-Encoding", "gzip, deflate, br, zstd"}})))
	if got := <-seen; len(got) != 1 || got[0] != "gzip, deflate, br, zstd" {
		t.Fatalf("count upstream Accept-Encoding = %q", got)
	}
	if run.err != nil || run.resp.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(run.body, gzipped(t, `{"input_tokens":42}`)) {
		t.Fatalf("count relay changed: err=%v encoding=%q", run.err, run.resp.Header.Get("Content-Encoding"))
	}
}

// TestNativeCountUsesItsOwnPool pins F-203: with NativeOptions.Count set,
// native count_tokens draws from its own pool (sized
// settings.count_request_slots) instead of anthropic.max_concurrency. Before,
// 8 native inference streams in flight made every native count a local 429
// "native provider capacity exhausted"; here the one native token is held and
// the count is still relayed, and the native pool is never touched by it.
func TestNativeCountUsesItsOwnPool(t *testing.T) {
	var hits atomic.Int32
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":7}`)
	})
	c := testClient(t, testOptions(), up)
	discovery, native, count := newTestPool(1), newTestPool(1), newTestPool(1)
	for _, bad := range []provider.CapacityPool{native, discovery} {
		if _, err := NewNativeWithOptions(c, discovery, native, NativeOptions{Count: bad}); err == nil {
			t.Fatal("count pool shared with another pool accepted")
		}
	}
	n, err := NewNativeWithOptions(c, discovery, native, NativeOptions{Count: count})
	if err != nil {
		t.Fatal(err)
	}
	if n.Counter.native != provider.CapacityPool(count) || n.Adapter.native != provider.CapacityPool(native) ||
		n.Models.native != provider.CapacityPool(native) || n.Summary.native != provider.CapacityPool(native) {
		t.Fatal("count pool wiring")
	}
	held, result := native.Acquire(context.Background())
	if result != provider.CapacityAcquired {
		t.Fatal("could not hold the native token")
	}
	defer held.Release()
	run := runCount(t, n.Counter, countRequest(`{"model":"claude-haiku-5-5"}`, nil))
	if run.resp.StatusCode != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("count with native capacity exhausted: status=%d hits=%d result=%+v", run.resp.StatusCode, hits.Load(), run.result)
	}
	if _, acquired, _ := native.counts(); acquired != 1 {
		t.Fatalf("count drew from the native pool: acquired=%d", acquired)
	}
	if _, acquired, released := count.counts(); acquired != 1 || released != 1 {
		t.Fatalf("count pool acquired=%d released=%d", acquired, released)
	}
}
