package surface

import (
	"context"
	"errors"
	"net/http"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/transition"
)

// CodexUsageReporter receives one complete, valid Codex usage observation
// with the binding that produced it. usageRequestID is the request ID, or
// its attempt-suffixed form for an attempt that was safely retried. A
// returned error or panic is swallowed: reporting never changes the wire
// outcome.
type CodexUsageReporter func(ctx context.Context, usageRequestID string, binding provider.Binding, usage provider.UsageObservation) error

// CodexAdapter is the unpinned Codex target adapter behind gateway.Adapter.
// It drives the existing Codex surface core (translation, isolation, effort,
// usage, overflow, and safe retry) through a commit-gated writer, so one
// observer spans the whole retry loop: CommitResponse is called exactly once
// at the first downstream commitment, and Reject exactly once for a final
// failure before it.
type CodexAdapter struct {
	h     *Handler
	usage CodexUsageReporter
}

// NewCodexAdapter requires the persistent signature key: every unpinned
// Codex thinking block carries a cdxp1 marker, so the adapter refuses to
// construct rather than emit unmarked thinking.
func NewCodexAdapter(h *Handler, usage CodexUsageReporter) (*CodexAdapter, error) {
	if h == nil || h.markers == nil {
		return nil, errors.New("codex adapter requires the persistent signature key")
	}
	return &CodexAdapter{h: h, usage: usage}, nil
}

// Registry returns the handler's model registry, so the composition root
// hands the unpinned gateway the same immutable snapshots (and the single
// counted local catalogue) the Codex adapter adapts selections against.
func (h *Handler) Registry() *modelregistry.CatalogRegistry {
	if h == nil {
		return nil
	}
	return h.registry
}

func (a *CodexAdapter) Serve(ctx context.Context, w http.ResponseWriter, r *http.Request,
	body provider.BodyView, target transition.Target, selection *modelregistry.Selection, observer provider.Observer) provider.Outcome {
	gate := &gatedWriter{w: w, observer: observer, state: &messageState{}}
	if a == nil || a.h == nil || w == nil || r == nil || body == nil || observer == nil || selection == nil ||
		target.Provider != provider.KindOpenAI || !target.Valid() || !selection.Valid() ||
		selection.Fingerprint != target.SelectionFingerprint || selection.RequestedID != target.RequestedModel {
		return gate.contractFailure()
	}
	key, ok := httpserver.ClientKeyFromContext(r.Context())
	if !ok {
		return gate.contractFailure()
	}
	if ctx != r.Context() {
		r = r.WithContext(ctx)
	}
	if _, ok := canonicalizeClaudeSessionID(r.Header); !ok {
		gate.state.failure = provider.FailureTranslation
		writeError(gate, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return gate.outcome()
	}
	a.h.serveMessages(gate, r, key, nil, body,
		&codexCall{selection: selection, target: target.RequestedModel, usage: a.usage})
	outcome := gate.outcome()
	httpserver.SetRequestDispatch(r.Context(), gate.dispatchReport(outcome))
	return outcome
}

// dispatchReport classifies the finished Codex call into the closed
// section-13 transport outcome and commitment state. A failure before the
// request reached the Codex endpoint (parse error, limiter refusal, missing
// route) is not_dispatched; only a dispatched request names the endpoint.
func (g *gatedWriter) dispatchReport(outcome provider.Outcome) httpserver.RequestDispatch {
	st := g.state
	report := httpserver.RequestDispatch{
		CommitState: diagnostics.CommitPrecommit, Upstream: st.upstream,
		ObserverOutcome: diagnostics.ObserverNotApplicable,
	}
	if g.tracked {
		report.CommitState = diagnostics.CommitCommitted
	}
	if st.usageRecorded {
		report.ObserverOutcome = diagnostics.ObserverRecorded
	}
	if outcome.Accepted {
		switch outcome.PostCommit {
		case provider.PostComplete:
			report.TransportOutcome = diagnostics.TransportComplete
		case provider.PostClientCanceled:
			report.TransportOutcome = diagnostics.TransportClientCanceled
		case provider.PostDownstreamStall:
			report.TransportOutcome = diagnostics.TransportDownstreamStall
		default:
			report.TransportOutcome = diagnostics.TransportStreamError
		}
		return report
	}
	switch outcome.Failure {
	case provider.FailureCanceled:
		report.TransportOutcome = diagnostics.TransportClientCanceled
	case provider.FailureAcceptanceConflict:
		report.TransportOutcome = diagnostics.TransportAcceptanceConflict
	case provider.FailureCommitInvariant:
		report.TransportOutcome = diagnostics.TransportCommitInvariant
	case provider.FailureUpstreamStatus:
		report.TransportOutcome = diagnostics.TransportUpstreamError
	default:
		switch {
		case !st.upstream:
			report.TransportOutcome = diagnostics.TransportNotDispatched
		case outcome.Failure == provider.FailureTranslation:
			report.TransportOutcome = diagnostics.TransportStreamError
		default:
			report.TransportOutcome = diagnostics.TransportConnectError
		}
	}
	return report
}

// report converts one Codex provider usage into the provider-neutral
// observation and hands it to the injected reporter when it is complete and
// valid. It reports whether the observation was delivered.
func (c *codexCall) report(ctx context.Context, usageRequestID string, subscription credentials.Subscription,
	requestedModel, actualModel string, usage canonical.ProviderUsage, ttft *int64, status int) bool {
	binding := codexBinding(requestedModel, actualModel, subscription)
	observation := provider.UsageObservation{
		Input: usage.InputTokens, Output: usage.OutputTokens, CacheRead: usage.CacheReadTokens,
		CacheWrite: usage.CacheWriteTokens, Reasoning: usage.ReasoningTokens, TTFTMillis: ttft, Status: status,
	}
	if c.usage == nil || !binding.Valid() || !observation.Valid() {
		return false
	}
	delivered := false
	func() {
		defer func() { _ = recover() }()
		delivered = c.usage(ctx, usageRequestID, binding, observation) == nil
	}()
	return delivered
}

func codexBinding(requestedModel, actualModel string, subscription credentials.Subscription) provider.Binding {
	return provider.Binding{
		Provider: provider.KindOpenAI, RequestedModel: requestedModel, ActualModel: actualModel,
		AccountRoute: provider.AccountRoute(subscription), Subscription: subscription,
	}
}

// adaptSelection turns the gateway's registry selection into the router
// inputs the Codex core drives, exactly as selectRequestedModel does for a
// locally resolved one. Model metadata comes from this call's snapshot.
func (h *Handler) adaptSelection(snapshot *modelregistry.CatalogSnapshot, selection modelregistry.Selection, requested string) requestedModelSelection {
	separator := h.deps.Config.ModelNamespaceSeparator
	result := requestedModelSelection{
		alias:       selection.CanonicalAlias,
		targets:     make([]filteredTarget, 0, len(selection.Targets)),
		serviceTier: selection.ServiceTier,
		oneMillion:  selection.OneMillion,
	}
	for _, candidate := range selection.Targets {
		model, _ := snapshot.Model(candidate.Subscription, candidate.ModelID)
		target := router.Target{Subscription: candidate.Subscription, Model: candidate.ModelID}
		result.targets = append(result.targets, filteredTarget{target: target, id: target.ID(separator), model: model, weight: candidate.Weight})
	}
	if modelregistry.IsGeneratedID(selection.CanonicalAlias) {
		result.alias = requested
		for _, target := range result.targets {
			result.overrideTargets = append(result.overrideTargets, config.AliasTarget{Target: string(target.id), Weight: 1})
		}
	}
	return result
}

var errGateClosed = errors.New("downstream commitment refused")

type gatePhase uint8

const (
	gateOpen gatePhase = iota
	gateAccepted
	gateRejected // Reject returned recorded: the error response may be written
	gateClosed   // nothing more may be written by the core
)

// gatedWriter sits between the Codex core and the real writer. The core's
// explicit first 2xx header becomes the single synchronous
// CommitResponse, whose DownstreamCommit.WriteHeader performs the explicit
// underlying WriteHeader; the core's first non-2xx header becomes the single
// Reject. Only AcceptCommitted or RejectRecorded let further bytes through;
// every other result closes the gate and applies its fixed wire behavior.
type gatedWriter struct {
	w        http.ResponseWriter
	observer provider.Observer
	state    *messageState
	binding  provider.Binding

	phase        gatePhase
	tracked      bool // underlying WriteHeader performed
	acceptCalled bool
	accept       provider.AcceptanceResult
	commitStatus int
	stream       bool
	rejectCalled bool
	reject       provider.RejectionResult
	failure      provider.FailureClass
}

func (g *gatedWriter) bind(requestedModel, actualModel string, subscription credentials.Subscription) {
	g.binding = codexBinding(requestedModel, actualModel, subscription)
}

func (g *gatedWriter) Header() http.Header { return g.w.Header() }

func (g *gatedWriter) WriteHeader(status int) {
	switch g.phase {
	case gateOpen:
		if status >= 200 && status <= 299 {
			g.commit(status)
			return
		}
		g.rejectWith(status, g.classify(status))
	case gateAccepted, gateRejected:
		g.w.WriteHeader(status)
	}
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	if g.phase == gateOpen {
		// The core always commits with an explicit WriteHeader; a headerless
		// first body write is an internal contract failure, not a 200.
		g.state.failure = provider.FailureTranslation
		g.WriteHeader(http.StatusInternalServerError)
		return 0, errGateClosed
	}
	if g.phase != gateAccepted && g.phase != gateRejected {
		return 0, errGateClosed
	}
	return g.w.Write(p)
}

func (g *gatedWriter) FlushError() error {
	if g.phase != gateAccepted && g.phase != gateRejected {
		return errGateClosed
	}
	return http.NewResponseController(g.w).Flush()
}

func (g *gatedWriter) Flush() { _ = g.FlushError() }

// Unwrap lets response controllers reach the connection for deadlines.
func (g *gatedWriter) Unwrap() http.ResponseWriter { return g.w }

func (g *gatedWriter) commit(status int) {
	g.acceptCalled, g.commitStatus = true, status
	g.stream = g.state.stream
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
		if !g.tracked { // defensive: commit the writer the coordinator accepted
			g.tracked = true
			g.w.WriteHeader(status)
		}
		g.phase = gateAccepted
	case g.tracked:
		g.phase = gateClosed // already on the wire: nothing more is written
	case g.accept == provider.AcceptConflict:
		g.phase = gateClosed
		g.writeLocal(http.StatusServiceUnavailable, "api_error", "service unavailable")
	case g.accept == provider.AcceptWriteFailed:
		g.phase = gateClosed
		g.writeLocal(http.StatusInternalServerError, "api_error", "internal error")
	default: // canceled or an unknown result: close silently
		g.phase = gateClosed
		clear(g.w.Header())
	}
}

func (g *gatedWriter) rejectWith(status int, failure provider.FailureClass) {
	g.rejectCalled, g.failure = true, failure
	g.reject = g.observer.Reject(failure)
	switch g.reject {
	case provider.RejectRecorded:
		g.phase = gateRejected
		g.w.WriteHeader(status)
	case provider.RejectConflict:
		g.phase = gateClosed
		g.writeLocal(http.StatusServiceUnavailable, "api_error", "service unavailable")
	default:
		g.phase = gateClosed
		clear(g.w.Header())
	}
}

// classify maps the core's precommit error response to the closed failure
// class: client cancellation, an upstream HTTP status, a malformed upstream
// stream or invalid request (translation), or anything else (transport).
func (g *gatedWriter) classify(status int) provider.FailureClass {
	st := g.state
	switch {
	case st.origin == meter.OriginClient || status == 499:
		return provider.FailureCanceled
	case st.failure != "":
		return st.failure
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		return provider.FailureTranslation
	default:
		return provider.FailureTransport
	}
}

// reconcile makes the request-log view match what actually reached the
// wire after a refused commit or a non-recorded rejection.
func (g *gatedWriter) reconcile(st *messageState) {
	result := ""
	switch {
	case g.acceptCalled && g.accept != provider.AcceptCommitted:
		result = string(g.accept)
		if g.tracked {
			return // already on the wire as committed; nothing else was written
		}
	case g.rejectCalled && g.reject != provider.RejectRecorded:
		result = string(g.reject)
	default:
		return
	}
	switch result {
	case string(provider.AcceptConflict): // also RejectConflict ("conflict")
		st.status, st.origin, st.errorType = http.StatusServiceUnavailable, meter.OriginGateway, "api_error"
	case string(provider.AcceptWriteFailed):
		st.status, st.origin, st.errorType = http.StatusInternalServerError, meter.OriginGateway, "api_error"
	default: // canceled: closed silently
		st.status, st.origin, st.errorType = 499, meter.OriginClient, "client_canceled"
	}
}

func (g *gatedWriter) writeLocal(status int, errorType, message string) {
	clear(g.w.Header())
	writeError(g.w, status, errorType, message)
}

// contractFailure answers a gateway contract violation before any upstream
// work with a fixed local 500 when the observer permits it.
func (g *gatedWriter) contractFailure() provider.Outcome {
	if g.observer == nil {
		if g.w != nil {
			writeError(g.w, http.StatusInternalServerError, "api_error", "internal error")
		}
		return provider.Outcome{Failure: provider.FailureTranslation}
	}
	g.state.failure = provider.FailureTranslation
	writeError(g, http.StatusInternalServerError, "api_error", "internal error")
	return g.outcome()
}

// outcome pairs the returned Outcome with the observer result the adapter
// actually received.
func (g *gatedWriter) outcome() provider.Outcome {
	switch {
	case g.acceptCalled:
		switch g.accept {
		case provider.AcceptCommitted:
			post := g.state.post
			if post == "" {
				post = provider.PostStreamFailure
			}
			return provider.Outcome{Accepted: true, Status: g.commitStatus, Stream: g.stream, PostCommit: post}
		case provider.AcceptConflict:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureAcceptanceConflict}
		case provider.AcceptWriteFailed:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureCommitInvariant}
		default:
			return provider.Outcome{Status: g.commitStatus, Failure: provider.FailureCanceled}
		}
	case g.rejectCalled:
		status := g.state.upstreamStatus
		if status != 0 && (status < 100 || status > 599) {
			status = 0
		}
		switch g.reject {
		case provider.RejectRecorded:
			return provider.Outcome{Status: status, Failure: g.failure}
		case provider.RejectConflict:
			return provider.Outcome{Status: status, Failure: provider.FailureAcceptanceConflict}
		default:
			return provider.Outcome{Status: status, Failure: provider.FailureCanceled}
		}
	default:
		// The core returned without any response: a contract failure that
		// still terminalizes exactly once.
		g.state.failure = provider.FailureTranslation
		writeError(g, http.StatusInternalServerError, "api_error", "internal error")
		return g.outcome()
	}
}
