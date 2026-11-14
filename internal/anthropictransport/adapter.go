// Package anthropictransport is the transparent native Anthropic transport:
// the target adapter, native discovery/detail/count, and the Anthropic-source
// summary generator. It never imports the gateway, the CLI, or the Codex
// transport.
package anthropictransport

import (
	"context"
	"errors"
	"net/http"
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
	client *Client
	native provider.CapacityPool
	usage  UsageReporter
}

func NewAdapter(client *Client, native provider.CapacityPool, usage UsageReporter) *Adapter {
	return &Adapter{client: statusObservingClient(client), native: native, usage: usage}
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
	if client == nil || discovery == nil || native == nil || discovery == native {
		return nil, errors.New("anthropictransport: invalid native wiring")
	}
	return &Native{
		Adapter: NewAdapter(client, native, usage),
		Counter: NewCounter(client, native),
		Models:  NewModels(client, discovery, native),
		Summary: NewSummaryGenerator(client, native),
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
		return g.localFailure(provider.FailureTranslation, lerr.status, lerr.errType, lerr.message)
	}
	token, capacity := a.native.Acquire(ctx)
	switch {
	case capacity == provider.CapacityAcquired && token != nil:
		defer token.Release()
	case capacity == provider.CapacityCanceled:
		return g.localFailure(provider.FailureCanceled, 0, "", "")
	case capacity == provider.CapacityExhausted:
		return g.localFailure(provider.FailureTransport, http.StatusTooManyRequests, "rate_limit_error", "native provider capacity exhausted")
	default:
		return g.localFailure(provider.FailureTranslation, http.StatusInternalServerError, "api_error", "internal error")
	}

	ctx = context.WithValue(ctx, upstreamStatusKey{}, &g.observedStatus)
	g.ctx = ctx
	res := a.client.relay(ctx, g, relaySpec{
		Operation: OpInference, Method: http.MethodPost, Path: "/v1/messages", RawQuery: r.URL.RawQuery,
		Header: header, Body: body, Observe: true, BeforeCommit: g.beforeCommit,
	})
	outcome := g.outcome(res)
	if outcome.Accepted && res.Outcome == provider.RelayComplete &&
		res.Observation.Outcome == ObservationRecorded && res.Observation.Usage.Valid() {
		reportUsage(ctx, a.usage, g.binding, res.Observation.Usage)
	}
	return outcome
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
