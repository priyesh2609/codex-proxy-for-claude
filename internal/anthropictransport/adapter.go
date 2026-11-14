// Package anthropictransport is the transparent native Anthropic transport:
// the target adapter, native discovery/detail/count, and the Anthropic-source
// summary generator. It never imports the gateway, the CLI, or the Codex
// transport.
package anthropictransport

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// UsageReporter receives one complete, valid native usage observation with
// the binding that produced it. A returned error or panic is swallowed:
// reporting never changes the wire outcome.
type UsageReporter func(context.Context, provider.Binding, provider.UsageObservation) error

// Adapter is the native Anthropic inference adapter. It relays one request
// through the fixed-origin client with no retry, acquiring exactly one slot
// from the injected normal native pool (the same pool native count, model
// detail, and the Anthropic-source summary use).
type Adapter struct {
	client   *Client
	native   provider.CapacityPool
	usage    UsageReporter
	dispatch DispatchReporter
}

func NewAdapter(client *Client, native provider.CapacityPool, usage UsageReporter) *Adapter {
	return &Adapter{client: statusObservingClient(client), native: native, usage: usage}
}

// Closed section-13 transport outcomes reported by the native adapter.
const (
	TransportNotDispatched      = "not_dispatched"
	TransportComplete           = "complete"
	TransportUpstreamError      = "upstream_error"
	TransportConnectError       = "connect_error"
	TransportHeaderTimeout      = "header_timeout"
	TransportBodyIdleTimeout    = "body_idle_timeout"
	TransportStreamError        = "stream_error"
	TransportDownstreamStall    = "downstream_stall"
	TransportClientCanceled     = "client_canceled"
	TransportAcceptanceConflict = "acceptance_conflict"
	TransportCommitInvariant    = "commit_invariant"
)

// DispatchReport is the value-free diagnostic of one native inference. It
// carries no header, body, credential, or provider text.
type DispatchReport struct {
	// Binding is the native binding the request targeted.
	Binding provider.Binding
	// Dispatched is true once the request was handed to the upstream
	// transport; a local failure before that (header validation, native
	// capacity, a canceled acquisition) leaves it false and attributes
	// nothing to the provider.
	Dispatched bool
	// Upstream is true when the upstream returned a response status.
	Upstream bool
	// Transport is one closed section-13 transport outcome.
	Transport string
	// Observer is the best-effort usage-observer result.
	Observer ObservationOutcome
	// Committed is true when the downstream response was committed.
	Committed bool
	// UpstreamRequestID is grammar-validated or empty.
	UpstreamRequestID string
	// CacheRead and CacheWrite are the observed cache counters, zero unless
	// the observer recorded a complete usage object.
	CacheRead, CacheWrite int64
}

// DispatchReporter receives exactly one DispatchReport per native
// inference, synchronously, before Serve returns. A panic is swallowed.
type DispatchReporter func(context.Context, DispatchReport)

// NewNativeHeaderView returns the call-scoped closed header view of one
// inbound request that the coordinator hands an Anthropic-source summary:
// only the client's own Authorization, X-Api-Key, anthropic-*, and
// User-Agent fields, never a local cdx_ key. It is valid only while the
// request is live (Apply fails once its context ends), and its String,
// GoString, and JSON forms are redacted.
func NewNativeHeaderView(r *http.Request) transition.NativeHeaderView {
	if r == nil {
		return nativeHeaderView{}
	}
	return nativeHeaderView{ctx: r.Context(), header: r.Header}
}

type nativeHeaderView struct {
	ctx    context.Context
	header http.Header
}

var errHeaderViewExpired = errors.New("anthropictransport: header view expired")

func (v nativeHeaderView) Apply(out http.Header) error {
	if v.ctx == nil || v.ctx.Err() != nil || out == nil {
		return errHeaderViewExpired
	}
	for name, values := range stripLocalCredentials(v.header) {
		lower := strings.ToLower(name)
		if lower == "authorization" || lower == "x-api-key" || lower == "user-agent" || strings.HasPrefix(lower, "anthropic-") {
			canonical := http.CanonicalHeaderKey(name)
			out[canonical] = append(out[canonical], values...)
		}
	}
	return nil
}

func (nativeHeaderView) String() string               { return "[REDACTED_HEADERS]" }
func (nativeHeaderView) GoString() string             { return "[REDACTED_HEADERS]" }
func (nativeHeaderView) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED_HEADERS]"`), nil }

// NativeOptions carries the optional native reporters.
type NativeOptions struct {
	Usage    UsageReporter
	Dispatch DispatchReporter
	// Count, when set, is native count_tokens' own pool (sized
	// settings.count_request_slots, F-203), distinct from the normal native
	// and discovery pools, so a /context burst never takes capacity from
	// native inference. Nil keeps count on the normal native pool.
	Count provider.CapacityPool
	// SummaryMaxOutputTokens is handoff.max_output_tokens; zero keeps the
	// default SummaryMaxOutputTokens.
	SummaryMaxOutputTokens int
}

// NewLoopbackClient builds a client for a loopback test origin
// (http://127.0.0.1:<port> or http://[::1]:<port>). Production always uses
// NewClient's fixed origin; configuration can never select this, and only
// the composition root's injected test options reach it.
func NewLoopbackClient(origin string, opts Options) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return nil, errors.New("anthropictransport: loopback origin required")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return nil, errors.New("anthropictransport: loopback origin required")
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return newClient(origin, newTransport(opts), opts)
}

type upstreamStatusKey struct{}

// statusObservingClient shares the client's transport and connection pool
// but records each upstream response status into a call-scoped slot carried
// by the request context, so a relay-local error written after the upstream
// answered (a response-metadata overrun) still reports that status.
func statusObservingClient(client *Client) *Client {
	if client == nil {
		return nil
	}
	observed := *client
	observed.http = &http.Client{
		Transport: statusRecorder{next: client.transport}, Jar: nil, CheckRedirect: refuseRedirect,
	}
	return &observed
}

type statusRecorder struct{ next http.RoundTripper }

func (s statusRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(req)
	if resp != nil {
		if slot, ok := req.Context().Value(upstreamStatusKey{}).(*int); ok {
			*slot = resp.StatusCode
		}
	}
	return resp, err
}

// Native bundles every native operation over one client, so native
// inference, count, model detail, and the Anthropic-source summary share
// the identical normal native pool and discovery alone uses its dedicated
// pool.
type Native struct {
	Adapter *Adapter
	Counter *Counter
	Models  *Models
	Summary *SummaryGenerator
}

// NewNative wires the concrete native constructors. The discovery and
// normal pools must be distinct instances.
func NewNative(client *Client, discovery, native provider.CapacityPool, usage UsageReporter) (*Native, error) {
	return NewNativeWithOptions(client, discovery, native, NativeOptions{Usage: usage})
}

// NewNativeWithOptions is NewNative plus the optional per-inference
// dispatch reporter the composition root uses for request-log attribution
// and section-13 diagnostics.
func NewNativeWithOptions(client *Client, discovery, native provider.CapacityPool, options NativeOptions) (*Native, error) {
	if client == nil || discovery == nil || native == nil || discovery == native ||
		(options.Count != nil && (options.Count == native || options.Count == discovery)) {
		return nil, errors.New("anthropictransport: invalid native wiring")
	}
	count := native
	if options.Count != nil {
		count = options.Count
	}
	adapter := NewAdapter(client, native, options.Usage)
	adapter.dispatch = options.Dispatch
	return &Native{
		Adapter: adapter,
		Counter: NewCounter(client, count),
		Models:  NewModels(client, discovery, native),
		Summary: NewSummaryGenerator(client, native).WithMaxOutputTokens(options.SummaryMaxOutputTokens),
	}, nil
}

// Serve relays one native inference. The adapter never calls Finished: it
// calls CommitResponse exactly once when the downstream 2xx header is
// written, or Reject exactly once for a failure before that, and returns
// the Outcome that pairs with the result it received.
func (a *Adapter) Serve(ctx context.Context, w http.ResponseWriter, r *http.Request,
	body provider.BodyView, target transition.Target, selection *modelregistry.Selection, observer provider.Observer) provider.Outcome {
	g := &commitGate{w: w, observer: observer, ctx: ctx}
	if a == nil || a.client == nil || a.native == nil || w == nil || r == nil || body == nil || observer == nil ||
		target.Provider != provider.KindAnthropic || !target.Valid() || selection != nil {
		return g.localFailure(provider.FailureTranslation, http.StatusInternalServerError, "api_error", "internal error")
	}
	g.binding = provider.Binding{Provider: provider.KindAnthropic, RequestedModel: target.RequestedModel,
		ActualModel: target.RequestedModel, AccountRoute: provider.RouteActiveOAuth}

	header, lerr := nativeRequestHeaders(stripLocalCredentials(r.Header), r.Trailer)
	if lerr != nil {
		defer a.reportLocal(ctx, g)
		return g.localFailure(provider.FailureTranslation, lerr.status, lerr.errType, lerr.message)
	}
	// Ask for an unencoded reply whenever the client admits one, so the
	// usage observer can meter it (F-002; see preferIdentityEncoding).
	preferIdentityEncoding(header)
	token, capacity := a.native.Acquire(ctx)
	switch {
	case capacity == provider.CapacityAcquired && token != nil:
		defer token.Release()
	case capacity == provider.CapacityCanceled:
		defer a.reportLocal(ctx, g)
		return g.localFailure(provider.FailureCanceled, 0, "", "")
	case capacity == provider.CapacityExhausted:
		defer a.reportLocal(ctx, g)
		return g.localFailure(provider.FailureTransport, http.StatusTooManyRequests, "rate_limit_error", "native provider capacity exhausted")
	default:
		defer a.reportLocal(ctx, g)
		return g.localFailure(provider.FailureTranslation, http.StatusInternalServerError, "api_error", "internal error")
	}

	ctx = context.WithValue(ctx, upstreamStatusKey{}, &g.observedStatus)
	g.ctx = ctx
	res := a.client.relay(ctx, g, relaySpec{
		Operation: OpInference, Method: http.MethodPost, Path: "/v1/messages", RawQuery: r.URL.RawQuery,
		Header: header, Body: body, Observe: true, BeforeCommit: g.beforeCommit,
	})
	outcome := g.outcome(res)
	a.report(ctx, g, res)
	if outcome.Accepted && res.Outcome == provider.RelayComplete &&
		res.Observation.Outcome == ObservationRecorded && res.Observation.Usage.Valid() {
		reportUsage(ctx, a.usage, g.binding, res.Observation.Usage)
	}
	return outcome
}

// reportLocal reports a failure found before the request reached the
// upstream transport: nothing is attributed to the provider.
func (a *Adapter) reportLocal(ctx context.Context, g *commitGate) {
	a.deliver(ctx, DispatchReport{Binding: g.binding, Transport: TransportNotDispatched, Observer: ObservationNotApplicable})
}

// report classifies one relay into the closed section-13 transport outcome.
func (a *Adapter) report(ctx context.Context, g *commitGate, res relayResult) {
	upstream := res.Committed || g.upstreamStatus != 0 || (g.observedStatus >= 100 && g.observedStatus <= 599)
	rep := DispatchReport{
		Binding: g.binding, Dispatched: true, Upstream: upstream, Committed: g.tracked,
		Observer: res.Observation.Outcome, UpstreamRequestID: res.UpstreamRequestID,
	}
	if rep.Observer == "" {
		rep.Observer = ObservationNotApplicable
	}
	if !provider.ValidUpstreamRequestID(rep.UpstreamRequestID) {
		rep.UpstreamRequestID = ""
	}
	if res.Observation.Outcome == ObservationRecorded && res.Observation.Usage.Valid() {
		rep.CacheRead, rep.CacheWrite = res.Observation.Usage.CacheRead, res.Observation.Usage.CacheWrite
	}
	switch res.Outcome {
	case provider.RelayComplete:
		rep.Transport = TransportComplete
		if g.upstreamStatus != 0 || res.Status < 200 || res.Status > 299 {
			rep.Transport = TransportUpstreamError
		}
	case provider.RelayLocalError:
		switch res.reason {
		case "response_header_timeout":
			rep.Transport = TransportHeaderTimeout
		case "metadata", "status":
			rep.Transport = TransportUpstreamError
		case "write_deadline_unsupported", "request":
			rep.Dispatched, rep.Transport = false, TransportNotDispatched
		default:
			rep.Transport = TransportConnectError
		}
	case provider.RelayStreamFailure:
		rep.Transport = TransportStreamError
		if res.reason == "upstream_idle" {
			rep.Transport = TransportBodyIdleTimeout
		}
	case provider.RelayDownstreamStall:
		rep.Transport = TransportDownstreamStall
	default: // client canceled, or a commit or rejection the observer refused
		rep.Transport = TransportClientCanceled
		switch {
		case g.acceptCalled && g.accept == provider.AcceptConflict:
			rep.Transport = TransportAcceptanceConflict
		case g.acceptCalled && g.accept == provider.AcceptWriteFailed:
			rep.Transport = TransportCommitInvariant
		case g.rejectCalled && g.reject == provider.RejectConflict:
			rep.Transport = TransportAcceptanceConflict
		}
	}
	a.deliver(ctx, rep)
}

func (a *Adapter) deliver(ctx context.Context, rep DispatchReport) {
	if a == nil || a.dispatch == nil {
		return
	}
	defer func() { _ = recover() }()
	a.dispatch(ctx, rep)
}

func reportUsage(ctx context.Context, report UsageReporter, binding provider.Binding, usage provider.UsageObservation) {
	if report == nil || !binding.Valid() || !usage.Valid() {
		return
	}
	defer func() { _ = recover() }()
	_ = report(ctx, binding, usage)
}

// stripLocalCredentials returns h without any Authorization or x-api-key
// value carrying a local cdx_ proxy key, which must never reach Anthropic.
// It returns h itself when nothing is stripped and never mutates it.
func stripLocalCredentials(h http.Header) http.Header {
	found := false
	for k, vv := range h {
		if isCredentialHeader(k) {
			for _, v := range vv {
				if localCredential(v) {
					found = true
				}
			}
		}
	}
	if !found {
		return h
	}
	out := make(http.Header, len(h))
	for k, vv := range h {
		if !isCredentialHeader(k) {
			out[k] = vv
			continue
		}
		kept := make([]string, 0, len(vv))
		for _, v := range vv {
			if !localCredential(v) {
				kept = append(kept, v)
			}
		}
		if len(kept) > 0 {
			out[k] = kept
		}
	}
	return out
}

// withoutLocalCredentials returns r, or a shallow copy carrying the
// stripped header when a local cdx_ key was present.
func withoutLocalCredentials(r *http.Request) *http.Request {
	stripped := stripLocalCredentials(r.Header)
	if len(stripped) == len(r.Header) && sameCredentialHeaders(stripped, r.Header) {
		return r
	}
	copied := *r
	copied.Header = stripped
	return &copied
}

func sameCredentialHeaders(a, b http.Header) bool {
	for k := range b {
		if isCredentialHeader(k) && len(a[k]) != len(b[k]) {
			return false
		}
	}
	return true
}

func isCredentialHeader(name string) bool {
	return strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "X-Api-Key")
}

// localCredential reports a cdx_-shaped local proxy key, bare or as a
// bearer/other-scheme token.
func localCredential(value string) bool {
	for _, field := range strings.Fields(value) {
		if strings.HasPrefix(field, "cdx_") {
			return true
		}
	}
	return false
}

var errGateClosed = errors.New("anthropictransport: downstream commitment refused")

type gatePhase uint8

const (
	gateOpen gatePhase = iota
	gateHeaders
	gateAccepted
	gateRejected
	gateClosed
)

// commitGate is the adapter's view of the ResponseWriter handed to the
// relay. The relay's BeforeCommit hook sees the accepted upstream status;
// a 2xx becomes the single CommitResponse at the relay's WriteHeader (after
// the permitted upstream headers are in place), and the observer's
// DownstreamCommit.WriteHeader performs the one explicit underlying
// WriteHeader. A non-2xx upstream status, or a local error written by the
// relay before any upstream response, becomes the single Reject. Only
// AcceptCommitted or RejectRecorded let bytes through.
type commitGate struct {
	w        http.ResponseWriter
	observer provider.Observer
	ctx      context.Context
	binding  provider.Binding

	phase          gatePhase
	tracked        bool
	acceptCalled   bool
	accept         provider.AcceptanceResult
	commitStatus   int
	stream         bool
	rejectCalled   bool
	reject         provider.RejectionResult
	failure        provider.FailureClass
	upstreamStatus int
	observedStatus int // set by statusRecorder once the upstream answered
}

func (g *commitGate) Header() http.Header { return g.w.Header() }

// Unwrap lets the relay's response controller reach the connection for
// write deadlines and post-commit abort.
func (g *commitGate) Unwrap() http.ResponseWriter { return g.w }

func (g *commitGate) beforeCommit(status int) bool {
	if status >= 200 && status <= 299 {
		g.phase = gateHeaders
		return true
	}
	g.upstreamStatus = status
	return g.rejectNow(provider.FailureUpstreamStatus)
}

func (g *commitGate) WriteHeader(status int) {
	switch g.phase {
	case gateHeaders:
		g.commit(status)
	case gateOpen:
		// A local relay error before any upstream response. The relay's
		// only local 500s are internal contract failures (a writer without
		// write-deadline support, an unbuildable request), never transport.
		failure := provider.FailureTransport
		switch {
		case g.ctx.Err() != nil:
			failure = provider.FailureCanceled
		case status == http.StatusInternalServerError:
			failure = provider.FailureTranslation
		}
		if g.observedStatus >= 100 && g.observedStatus <= 599 {
			g.upstreamStatus = g.observedStatus // e.g. a metadata overrun
		}
		if g.rejectNow(failure) {
			g.w.WriteHeader(status)
		}
	case gateAccepted, gateRejected:
		g.w.WriteHeader(status)
	}
}

func (g *commitGate) Write(p []byte) (int, error) {
	if g.phase != gateAccepted && g.phase != gateRejected {
		return 0, errGateClosed
	}
	return g.w.Write(p)
}

func (g *commitGate) FlushError() error {
	if g.phase != gateAccepted && g.phase != gateRejected {
		return errGateClosed
	}
	return http.NewResponseController(g.w).Flush()
}

func (g *commitGate) commit(status int) {
	g.acceptCalled, g.commitStatus = true, status
	g.stream = isEventStream(g.w.Header().Get("Content-Type"))
	g.accept = g.observer.CommitResponse(g.binding, provider.DownstreamCommit{
		WriteHeader: func() {
			if g.tracked {
				return
			}
			g.tracked = true
			g.w.WriteHeader(status)
		},
		Committed: func() bool { return g.tracked },
	})
	switch {
	case g.accept == provider.AcceptCommitted:
		if !g.tracked {
			g.tracked = true
			g.w.WriteHeader(status)
		}
		g.phase = gateAccepted
	case g.tracked:
		g.phase = gateClosed
	case g.accept == provider.AcceptConflict:
		g.phase = gateClosed
		g.writeLocal(http.StatusServiceUnavailable, "api_error", "service unavailable")
	case g.accept == provider.AcceptWriteFailed:
		g.phase = gateClosed
		g.writeLocal(http.StatusInternalServerError, "api_error", "internal error")
	default:
		g.phase = gateClosed
		clear(g.w.Header())
	}
}

// rejectNow calls Reject once and reports whether an error response may be
// written.
func (g *commitGate) rejectNow(failure provider.FailureClass) bool {
	g.rejectCalled, g.failure = true, failure
	g.reject = g.observer.Reject(failure)
	switch g.reject {
	case provider.RejectRecorded:
		g.phase = gateRejected
		return true
	case provider.RejectConflict:
		g.phase = gateClosed
		g.writeLocal(http.StatusServiceUnavailable, "api_error", "service unavailable")
	default:
		g.phase = gateClosed
		clear(g.w.Header())
	}
	return false
}

func (g *commitGate) writeLocal(status int, errType, message string) {
	clear(g.w.Header())
	writeLocalError(g.w, status, errType, message)
}

// localFailure rejects a failure found before any relay and writes its
// fixed local error only when the observer records it.
func (g *commitGate) localFailure(failure provider.FailureClass, status int, errType, message string) provider.Outcome {
	if g.observer == nil {
		if g.w != nil && status != 0 {
			writeLocalError(g.w, status, errType, message)
		}
		return provider.Outcome{Failure: failure}
	}
	if g.rejectNow(failure) && status != 0 {
		writeLocalError(g.w, status, errType, message)
	}
	return g.outcome(relayResult{})
}

// outcome pairs the relay result with the observer result received.
func (g *commitGate) outcome(res relayResult) provider.Outcome {
	switch {
	case g.acceptCalled:
		switch g.accept {
		case provider.AcceptCommitted:
			return provider.Outcome{Accepted: true, Status: g.commitStatus, Stream: g.stream, PostCommit: postCommit(res.Outcome)}
		case provider.AcceptConflict:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureAcceptanceConflict}
		case provider.AcceptWriteFailed:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureCommitInvariant}
		default:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureCanceled}
		}
	case g.rejectCalled:
		switch g.reject {
		case provider.RejectRecorded:
			return provider.Outcome{Status: g.upstreamStatus, Failure: g.failure}
		case provider.RejectConflict:
			return provider.Outcome{Status: g.upstreamStatus, Failure: provider.FailureAcceptanceConflict}
		default:
			return provider.Outcome{Status: g.upstreamStatus, Failure: provider.FailureCanceled}
		}
	default:
		// The relay returned without writing: client cancellation or an
		// abandoned upstream before any response.
		failure := provider.FailureTransport
		if g.ctx.Err() != nil || res.Outcome == provider.RelayClientCanceled {
			failure = provider.FailureCanceled
		}
		if g.rejectNow(failure) && failure != provider.FailureCanceled {
			writeLocalError(g.w, http.StatusBadGateway, "api_error", "upstream unavailable")
		}
		return g.outcome(res)
	}
}

func postCommit(outcome provider.RelayOutcome) provider.PostCommitOutcome {
	switch outcome {
	case provider.RelayComplete:
		return provider.PostComplete
	case provider.RelayClientCanceled:
		return provider.PostClientCanceled
	case provider.RelayDownstreamStall:
		return provider.PostDownstreamStall
	default:
		return provider.PostStreamFailure
	}
}
