package transition

import (
	"context"
	"sync"

	"codex-proxy-for-claude/internal/provider"
)

// phase is the per-request commitment phase:
// pending -> accepted | canceled | rejected. It changes exactly once.
type phase uint8

const (
	phasePending phase = iota
	phaseAccepted
	phaseCanceled
	phaseRejected
)

// observer is the prepared transition commit observer. For a session it is
// synchronized by the session's transition lock (entry.mu), so the phase
// decision, the terminal event, and the state swap are one critical section;
// a stateless observer uses its own lock and never touches state.
//
// It owns the cancellation watcher: cancellation before acceptance changes
// pending to canceled and emits exactly one FailureCanceled.
type observer struct {
	c          *SessionCoordinator
	ctx        context.Context
	e          *entry // nil for the stateless branch
	own        sync.Mutex
	target     Target
	generation uint64
	boundary   bool
	pending    *pendingTransition // the transition this request dispatches (boundary only)

	phase    phase
	finished bool
	released bool
	stop     func() bool
}

func newObserver(c *SessionCoordinator, ctx context.Context, e *entry, target Target, generation uint64,
	boundary bool, pending *pendingTransition) *observer {
	o := &observer{c: c, ctx: ctx, e: e, target: target, generation: generation, boundary: boundary, pending: pending}
	o.stop = context.AfterFunc(ctx, o.onCancel)
	return o
}

func (o *observer) mu() *sync.Mutex {
	if o.e != nil {
		return &o.e.mu
	}
	return &o.own
}

// terminalLocked fixes the phase and emits its single event.
func (o *observer) terminalLocked(p phase, failure provider.FailureClass) {
	o.phase = p
	o.c.emitTerminal(o.ctx, TerminalEvent{Failure: failure})
}

func (o *observer) onCancel() {
	m := o.mu()
	m.Lock()
	defer m.Unlock()
	if o.phase == phasePending && !o.released {
		o.terminalLocked(phaseCanceled, provider.FailureCanceled)
	}
}

// release ends the observer's scope: the watcher stops and a retained stale
// callback can never commit or install state afterwards.
func (o *observer) release() {
	o.stop()
	m := o.mu()
	m.Lock()
	o.released = true
	m.Unlock()
}

// currentLocked validates the session generation and transition identity.
func (o *observer) currentLocked() bool {
	if o.e == nil {
		return true
	}
	st := &o.e.st
	return st.generation == o.generation && (!o.boundary || st.pending == o.pending)
}

// installLocked swaps in the accepted state: the target binding, a new
// generation, and for a provider switch the candidate bridge (or clearing
// it for explicit none). The candidate's reservation transfers to the
// active bridge; the replaced bridge and any stale pending are zeroed and
// their reservations returned. It allocates nothing.
func (o *observer) installLocked(binding provider.Binding) {
	if o.e == nil {
		return
	}
	st := &o.e.st
	var drop1, drop2 *bridgeBuf
	if o.boundary {
		drop1 = st.bridge
		st.bridge = o.pending.candidate
	}
	if p := st.pending; p != nil {
		if p.candidate != st.bridge {
			drop2 = p.candidate
		}
		st.pending = nil
	}
	st.binding, st.bound = binding, true
	st.generation++
	for _, d := range []*bridgeBuf{drop1, drop2} {
		if d != nil {
			d.zero()
			o.c.store.release(d.reserved)
		}
	}
}

// CommitResponse atomically validates the phase, generation, and
// transition, then invokes the downstream commit while holding the
// transition lock. State is installed only after the writer reports
// commitment. A deferred guard completes the swap if the writer committed
// and then panicked, or leaves the old state (and the pending reservation)
// untouched if it did not, before re-panicking.
func (o *observer) CommitResponse(binding provider.Binding, commit provider.DownstreamCommit) provider.AcceptanceResult {
	m := o.mu()
	m.Lock()
	defer m.Unlock()
	switch {
	case o.phase == phaseCanceled:
		return provider.AcceptCanceled
	case o.phase != phasePending || o.released:
		return provider.AcceptConflict
	case o.ctx.Err() != nil:
		o.terminalLocked(phaseCanceled, provider.FailureCanceled)
		return provider.AcceptCanceled
	case !commit.Valid() || !binding.Valid() || binding.Provider != o.target.Provider || !o.currentLocked():
		o.terminalLocked(phaseRejected, provider.FailureAcceptanceConflict)
		return provider.AcceptConflict
	}
	done := false
	defer func() {
		if done {
			return
		}
		recovered := recover()
		if committedSafely(commit) {
			o.installLocked(binding)
			o.phase = phaseAccepted
		}
		// Uncommitted: the phase stays pending for TerminateInternalPanic.
		if recovered != nil {
			panic(recovered)
		}
	}()
	commit.WriteHeader()
	if !commit.Committed() {
		// A normal return without commitment is a contract violation. The
		// "rollback" of §10.5.6 is read with §10.5.4: nothing transfers to
		// the active bridge, and the reserved candidate stays on the exact
		// retryable pending entry (a rejection), so a retry can reuse it.
		o.terminalLocked(phaseRejected, provider.FailureCommitInvariant)
		done = true
		return provider.AcceptWriteFailed
	}
	o.installLocked(binding)
	o.phase = phaseAccepted
	done = true
	return provider.AcceptCommitted
}

func committedSafely(commit provider.DownstreamCommit) (committed bool) {
	defer func() {
		if recover() != nil {
			committed = false
		}
	}()
	return commit.Committed()
}

// Reject records one pre-commit failure, observes cancellation, or reports
// a stale/terminal conflict. Every rejection retains the committed binding
// and bridge, and the pending transition stays reusable by an exact retry.
func (o *observer) Reject(failure provider.FailureClass) provider.RejectionResult {
	m := o.mu()
	m.Lock()
	defer m.Unlock()
	switch {
	case o.phase == phaseCanceled:
		return provider.RejectCanceled
	case o.phase != phasePending || o.released:
		return provider.RejectConflict
	case o.ctx.Err() != nil:
		o.terminalLocked(phaseCanceled, provider.FailureCanceled)
		return provider.RejectCanceled
	}
	switch failure {
	case provider.FailureUpstreamStatus, provider.FailureTransport, provider.FailureTranslation, provider.FailureCanceled:
		o.terminalLocked(phaseRejected, failure)
		return provider.RejectRecorded
	}
	// Coordinator-owned or unknown classes are a contract conflict.
	o.terminalLocked(phaseRejected, provider.FailureAcceptanceConflict)
	return provider.RejectConflict
}

// Finished emits the single post-acceptance outcome; only the gateway calls it.
func (o *observer) Finished(outcome provider.PostCommitOutcome) {
	m := o.mu()
	m.Lock()
	defer m.Unlock()
	if o.phase == phaseAccepted && !o.finished && outcome.Valid() {
		o.finished = true
		o.c.emitTerminal(o.ctx, TerminalEvent{PostCommit: outcome})
	}
}

// TerminateInternalPanic inspects and terminalizes under the same lock:
// pending records one FailureInternalPanic, accepted emits one
// Finished(PostInternalPanic), and a terminal request emits nothing.
func (o *observer) TerminateInternalPanic(bool) provider.PanicTermination {
	m := o.mu()
	m.Lock()
	defer m.Unlock()
	switch {
	case o.phase == phasePending:
		o.terminalLocked(phaseRejected, provider.FailureInternalPanic)
		return provider.PanicRejectedBeforeAccept
	case o.phase == phaseAccepted && !o.finished:
		o.finished = true
		o.c.emitTerminal(o.ctx, TerminalEvent{PostCommit: provider.PostInternalPanic})
		return provider.PanicFinishedAfterAccept
	}
	return provider.PanicAlreadyTerminal
}
