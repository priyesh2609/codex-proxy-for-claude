package gateway

import (
	"net/http"
	"sync"
	"sync/atomic"

	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// trackingObserver is the call-scoped wrapper the gateway hands an adapter
// around the prepared observer. It records only the closed CommitResponse or
// Reject result, forbids a second path, and never forwards Finished or
// TerminateInternalPanic: the gateway alone owns those. Any contract
// violation is recorded rather than forwarded, so the gateway's
// invalid-outcome branch terminalizes the request.
type trackingObserver struct {
	inner provider.Observer

	mu        sync.Mutex
	closed    bool // the adapter returned; the wrapper must not be retained
	violated  bool
	inflight  bool // a claimed callback has not returned yet
	committed bool // CommitResponse path taken
	rejected  bool // Reject path taken
	accept    provider.AcceptanceResult
	reject    provider.RejectionResult
	failure   provider.FailureClass
}

func newTrackingObserver(inner provider.Observer) *trackingObserver {
	return &trackingObserver{inner: inner}
}

// claim atomically takes the single observer path under the lock and marks
// the callback in flight; it reports false (recording a violation) for a
// second path, a concurrent call, or a call after the adapter returned.
func (t *trackingObserver) claim(commit bool, failure provider.FailureClass) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.committed || t.rejected {
		t.violated = true
		return false
	}
	t.inflight = true
	if commit {
		t.committed = true
	} else {
		t.rejected, t.failure = true, failure
	}
	return true
}

func (t *trackingObserver) CommitResponse(binding provider.Binding, commit provider.DownstreamCommit) provider.AcceptanceResult {
	if !commit.Valid() || !t.claim(true, "") {
		t.violate()
		return provider.AcceptConflict
	}
	result := t.inner.CommitResponse(binding, commit)
	t.mu.Lock()
	t.accept, t.inflight = result, false
	if !result.Valid() {
		t.violated = true
	}
	t.mu.Unlock()
	return result
}

func (t *trackingObserver) Reject(failure provider.FailureClass) provider.RejectionResult {
	if !failure.Valid() || failure == provider.FailureInternalPanic || !t.claim(false, failure) {
		t.violate()
		return provider.RejectConflict
	}
	result := t.inner.Reject(failure)
	t.mu.Lock()
	t.reject, t.inflight = result, false
	if !result.Valid() {
		t.violated = true
	}
	t.mu.Unlock()
	return result
}

// Finished is gateway-owned; an adapter call is a violation.
func (t *trackingObserver) Finished(provider.PostCommitOutcome) { t.violate() }

// TerminateInternalPanic is gateway/recovery-owned; an adapter call is a
// violation and reports nothing terminal.
func (t *trackingObserver) TerminateInternalPanic(bool) provider.PanicTermination {
	t.violate()
	return provider.PanicAlreadyTerminal
}

func (t *trackingObserver) violate() {
	t.mu.Lock()
	t.violated = true
	t.mu.Unlock()
}

// close ends the wrapper's call scope when the adapter returns.
func (t *trackingObserver) close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}

// pairs reports whether outcome is a valid normal return for the observer
// result the adapter actually received: an accepted outcome follows exactly
// one AcceptCommitted, and an unaccepted one follows the matching terminal
// acceptance or rejection result. No other pairing is valid.
func (t *trackingObserver) pairs(outcome provider.Outcome) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	// An adapter returning while its own callback is still running is a
	// contract violation, never a pairing.
	if t.violated || t.inflight || !outcome.Valid() {
		return false
	}
	switch {
	case t.committed:
		switch t.accept {
		case provider.AcceptCommitted:
			return outcome.Accepted
		case provider.AcceptCanceled:
			return !outcome.Accepted && outcome.Failure == provider.FailureCanceled
		case provider.AcceptConflict:
			return !outcome.Accepted && outcome.Failure == provider.FailureAcceptanceConflict
		case provider.AcceptWriteFailed:
			return !outcome.Accepted && outcome.Failure == provider.FailureCommitInvariant
		}
	case t.rejected:
		if outcome.Accepted {
			return false
		}
		switch t.reject {
		case provider.RejectRecorded:
			return outcome.Failure == t.failure
		case provider.RejectCanceled:
			return outcome.Failure == provider.FailureCanceled
		case provider.RejectConflict:
			return outcome.Failure == provider.FailureAcceptanceConflict
		}
	}
	return false
}

// panicTerminator makes TerminateInternalPanic atomic and at-most-once across
// the gateway's own recovery, its invalid-outcome branch, and the outer
// recovery callback registered for the same request.
// Once the gateway has finished a valid outcome it disarms the terminator, so
// a later panic (for example in a Release) cannot terminalize an observer
// that is already terminal.
type panicTerminator struct {
	observer provider.Observer
	done     atomic.Bool
}

func (p *panicTerminator) terminate(responseCommitted bool) {
	if p.done.CompareAndSwap(false, true) {
		p.observer.TerminateInternalPanic(responseCommitted)
	}
}

// disarm permanently prevents termination; it reports false if a
// termination already happened.
func (p *panicTerminator) disarm() bool { return p.done.CompareAndSwap(false, true) }

// commitWriter tracks whether the downstream response was committed, so a
// panic or invalid outcome terminalizes with the true commit state. It
// forwards flushing and exposes the underlying writer to
// http.ResponseController for write deadlines and aborts.
type commitWriter struct {
	http.ResponseWriter
	committed atomic.Bool
}

func (w *commitWriter) WriteHeader(status int) {
	w.committed.Store(true)
	w.ResponseWriter.WriteHeader(status)
}

func (w *commitWriter) Write(p []byte) (int, error) {
	w.committed.Store(true)
	return w.ResponseWriter.Write(p)
}

func (w *commitWriter) Flush() {
	w.committed.Store(true)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *commitWriter) FlushError() error {
	w.committed.Store(true)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *commitWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// TerminalTransport maps the single terminal observer event of one
// inference onto the closed section-13 transport outcome and commitment
// state. The observer contract fixes the pairing: a post-commit outcome
// follows exactly one AcceptCommitted (so the response is committed), and a
// failure class ends a request before acceptance (precommit). A valid event
// carries exactly one of the two; anything else reports ok=false and is
// never recorded.
//
// The mapping is deliberately coarse where the observer cannot see the
// transport: a pre-acceptance FailureTransport is recorded as connect_error
// and FailureTranslation as not_dispatched. Adapters that know better (the
// native adapter distinguishes header and body-idle timeouts, the Codex
// adapter knows whether the endpoint was reached) report their own outcome,
// which the request audit prefers.
func TerminalTransport(ev transition.TerminalEvent) (diagnostics.TransportOutcome, bool, bool) {
	switch {
	case ev.PostCommit != "" && ev.Failure == "":
		switch ev.PostCommit {
		case provider.PostComplete:
			return diagnostics.TransportComplete, true, true
		case provider.PostStreamFailure:
			return diagnostics.TransportStreamError, true, true
		case provider.PostClientCanceled:
			return diagnostics.TransportClientCanceled, true, true
		case provider.PostDownstreamStall:
			return diagnostics.TransportDownstreamStall, true, true
		case provider.PostInternalPanic:
			return diagnostics.TransportInternalPanic, true, true
		}
	case ev.Failure != "" && ev.PostCommit == "":
		switch ev.Failure {
		case provider.FailureUpstreamStatus:
			return diagnostics.TransportUpstreamError, false, true
		case provider.FailureTransport:
			return diagnostics.TransportConnectError, false, true
		case provider.FailureTranslation:
			return diagnostics.TransportNotDispatched, false, true
		case provider.FailureCanceled:
			return diagnostics.TransportClientCanceled, false, true
		case provider.FailureAcceptanceConflict:
			return diagnostics.TransportAcceptanceConflict, false, true
		case provider.FailureCommitInvariant:
			return diagnostics.TransportCommitInvariant, false, true
		case provider.FailureInternalPanic:
			return diagnostics.TransportInternalPanic, false, true
		}
	}
	return "", false, false
}

// HandoffDiagnostics maps one coordinator handoff report onto the closed
// section-13 diagnostic vocabularies; an invalid report yields ok=false.
func HandoffDiagnostics(report transition.HandoffReport) (diagnostics.TransitionDirection, diagnostics.HandoffOutcome, diagnostics.HandoffFailure, bool) {
	if !report.Direction.Valid() || !report.Outcome.Valid() || !report.Failure.Valid() {
		return "", "", "", false
	}
	direction := diagnostics.TransitionDirection(report.Direction)
	outcome := diagnostics.HandoffOutcome(report.Outcome)
	failure := diagnostics.HandoffFailure(report.Failure)
	if !direction.Valid() || !outcome.Valid() || !failure.Valid() {
		return "", "", "", false
	}
	return direction, outcome, failure, true
}
