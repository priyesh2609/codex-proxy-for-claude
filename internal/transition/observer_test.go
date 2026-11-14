package transition

import (
	"context"
	"errors"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

// switchPrepared binds sessA to Anthropic and prepares (without committing)
// a switch to Codex, returning the prepared request and its context cancel.
func switchPrepared(t *testing.T, h *coordHarness) (PreparedRequest, context.CancelFunc) {
	t.Helper()
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	ctx, cancel := context.WithCancel(context.Background())
	p, err := h.c.PrepareInference(ctx, h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if err != nil {
		t.Fatal(err)
	}
	return p, cancel
}

func (h *coordHarness) terminalsAfter(n int) []TerminalEvent { return h.terminalList()[n:] }

func TestCommitInstallsExactStateOnce(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	o := p.Observer()
	w := &commitWriter{}
	h.c.store.mu.Lock()
	e := h.c.store.entries[sessionKey{"key-1", sessA, ""}]
	h.c.store.mu.Unlock()
	w.onWrite = func() {
		// WriteHeader runs inside the transition critical section (this
		// goroutine holds e.mu), and the swap happens only after the writer
		// reports commitment.
		if e.st.bridge != nil || e.st.generation != 1 {
			t.Error("state installed before WriteHeader")
		}
	}
	if got := o.CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptCommitted {
		t.Fatalf("commit %q", got)
	}
	st := h.stateOf("key-1", sessA)
	if st.bridge != handoffDoc("from anthropic") || st.binding != bindingFor(codexTarget("alias-x")) || st.generation != 2 || st.pending {
		t.Fatalf("installed %+v", st)
	}
	// Idempotent: stale second calls cannot recreate or change state.
	if got := o.CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptConflict || w.calls.Load() != 1 {
		t.Fatalf("second commit %q calls=%d", got, w.calls.Load())
	}
	if got := o.Reject(provider.FailureTransport); got != provider.RejectConflict {
		t.Fatalf("reject after commit %q", got)
	}
	cancel() // post-acceptance cancellation changes nothing
	o.Finished(provider.PostClientCanceled)
	o.Finished(provider.PostComplete)
	p.Release()
	if st2 := h.stateOf("key-1", sessA); st2 != (stateView{exists: true, bound: st.bound, binding: st.binding, generation: 2, bridge: st.bridge, anchor: st.anchor}) {
		t.Fatalf("state after release %+v", st2)
	}
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0] != (TerminalEvent{PostCommit: provider.PostClientCanceled}) {
		t.Fatalf("terminal events %+v", ev)
	}
	h.quiescent()
}

func TestCommitRejectedRetainsBindingAndBridge(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	before := h.stateOf("key-1", sessA)
	for _, f := range []provider.FailureClass{provider.FailureUpstreamStatus, provider.FailureTransport, provider.FailureTranslation} {
		p, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"),
			conv("claude-a", user("one"), assistant("a"), user("two"), assistant("b"), user("three"))))
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Observer().Reject(f); got != provider.RejectRecorded {
			t.Fatalf("reject %q", got)
		}
		if got := p.Observer().Reject(f); got != provider.RejectConflict {
			t.Fatalf("second reject %q", got)
		}
		p.Release()
		after := h.stateOf("key-1", sessA)
		if after.binding != before.binding || after.bridge != before.bridge || after.generation != before.generation {
			t.Fatalf("%s changed committed state %+v", f, after)
		}
	}
	h.quiescent()
}

func TestCancelBeforeCommitWins(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	base := len(h.terminalList())
	cancel()
	w := &commitWriter{}
	if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptCanceled || w.calls.Load() != 0 {
		t.Fatalf("commit after cancel %q writes=%d", got, w.calls.Load())
	}
	if got := p.Observer().Reject(provider.FailureTransport); got != provider.RejectCanceled {
		t.Fatalf("reject after cancel %q", got)
	}
	if got := p.Observer().TerminateInternalPanic(false); got != provider.PanicAlreadyTerminal {
		t.Fatalf("terminate after cancel %q", got)
	}
	p.Release()
	st := h.stateOf("key-1", sessA)
	if st.binding.Provider != provider.KindAnthropic || st.bridge != "" || !st.pending {
		t.Fatalf("cancel changed state %+v", st)
	}
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
		t.Fatalf("terminal events %+v", ev)
	}
	h.quiescent()
}

func TestCancelDuringSummaryReturnsCanceledWithOneEvent(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	ctx, cancel := context.WithCancel(context.Background())
	h.anth.fn = func(sctx context.Context, _ SummaryInput) (SummaryResult, error) {
		cancel()
		<-sctx.Done()
		return SummaryResult{Usage: testUsage()}, sctx.Err()
	}
	base := len(h.terminalList())
	_, err := h.c.PrepareInference(ctx, h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
		t.Fatalf("events %+v", ev)
	}
	// Usage observed before cancellation is still metered.
	if len(h.usageList()) != 1 {
		t.Fatalf("usage %d", len(h.usageList()))
	}
	if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindAnthropic || st.pending || h.storeBytes() != 0 {
		t.Fatalf("state %+v bytes=%d", st, h.storeBytes())
	}
	h.quiescent()
}

func TestCancelRacesCommitExactlyOneOutcome(t *testing.T) {
	for range 200 {
		h := newCoord(t)
		p, cancel := switchPrepared(t, h)
		base := len(h.terminalList())
		w := &commitWriter{}
		var got provider.AcceptanceResult
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); cancel() }()
		go func() { defer wg.Done(); got = p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()) }()
		wg.Wait()
		if got == provider.AcceptCommitted {
			p.Observer().Finished(provider.PostClientCanceled)
		}
		p.Release()
		st := h.stateOf("key-1", sessA)
		ev := h.terminalsAfter(base)
		switch got {
		case provider.AcceptCommitted:
			if st.bridge == "" || w.calls.Load() != 1 || len(ev) != 1 || ev[0].PostCommit != provider.PostClientCanceled {
				t.Fatalf("committed: %+v %+v", st, ev)
			}
		case provider.AcceptCanceled:
			if st.bridge != "" || w.calls.Load() != 0 || len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
				t.Fatalf("canceled: %+v %+v", st, ev)
			}
		default:
			t.Fatalf("result %q", got)
		}
		h.quiescent()
	}
}

func TestConflictStaleGenerationDoesNotWrite(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	s := h.c.store
	s.mu.Lock()
	e := s.entries[sessionKey{"key-1", sessA, ""}]
	s.mu.Unlock()
	e.mu.Lock()
	e.st.generation += 7 // a stale observer generation
	e.mu.Unlock()
	w := &commitWriter{}
	if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptConflict || w.calls.Load() != 0 {
		t.Fatalf("stale commit %q writes=%d", got, w.calls.Load())
	}
	cancel() // cannot reinterpret the fixed conflict
	if got := p.Observer().Reject(provider.FailureTransport); got != provider.RejectConflict {
		t.Fatalf("reject after conflict %q", got)
	}
	p.Release()
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureAcceptanceConflict {
		t.Fatalf("events %+v", ev)
	}
	if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindAnthropic || st.bridge != "" {
		t.Fatalf("conflict mutated state %+v", st)
	}
}

func TestConflictBindingMismatchAndStaleCallbackAfterRelease(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	w := &commitWriter{}
	// A binding for a different provider than the prepared target.
	if got := p.Observer().CommitResponse(bindingFor(anthropicTarget("claude-a")), w.dc()); got != provider.AcceptConflict || w.calls.Load() != 0 {
		t.Fatalf("mismatch commit %q", got)
	}
	p.Release()
	// A callback retained past Release cannot recreate state.
	q, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if err != nil {
		t.Fatal(err)
	}
	o := q.Observer()
	q.Release()
	if got := o.CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptConflict || w.calls.Load() != 0 {
		t.Fatalf("post-release commit %q", got)
	}
	if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindAnthropic {
		t.Fatalf("stale callback installed %+v", st)
	}
	h.quiescent()
}

func TestCommitWriteFailedInvariantRollsBack(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	w := &commitWriter{noCommit: true}
	if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptWriteFailed {
		t.Fatalf("commit %q", got)
	}
	if got := p.Observer().Reject(provider.FailureTransport); got != provider.RejectConflict {
		t.Fatalf("reject after write_failed %q", got)
	}
	p.Release()
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureCommitInvariant {
		t.Fatalf("events %+v", ev)
	}
	st := h.stateOf("key-1", sessA)
	if st.binding.Provider != provider.KindAnthropic || st.bridge != "" || !st.pending || h.storeBytes() != int64(len(st.candidate)) {
		t.Fatalf("write_failed state %+v bytes=%d", st, h.storeBytes())
	}
	h.quiescent()
}

func TestPanicInWriteHeaderAfterCommitCompletesSwap(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	w := &commitWriter{onWrite: func() { panic("write header boom") }}
	func() {
		defer func() {
			if r := recover(); r != "write header boom" {
				t.Fatalf("recovered %v", r)
			}
		}()
		p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc())
	}()
	if st := h.stateOf("key-1", sessA); st.bridge != handoffDoc("from anthropic") || st.binding.Provider != provider.KindOpenAI {
		t.Fatalf("deferred guard did not complete the swap: %+v", st)
	}
	if got := p.Observer().TerminateInternalPanic(true); got != provider.PanicFinishedAfterAccept {
		t.Fatalf("terminate %q", got)
	}
	if got := p.Observer().TerminateInternalPanic(true); got != provider.PanicAlreadyTerminal {
		t.Fatalf("second terminate %q", got)
	}
	p.Release()
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].PostCommit != provider.PostInternalPanic {
		t.Fatalf("events %+v", ev)
	}
	h.quiescent()
}

func TestPanicInWriteHeaderBeforeCommitRollsBack(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	w := &commitWriter{noCommit: true, onWrite: func() { panic("pre-commit boom") }}
	func() {
		defer func() { _ = recover() }()
		p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc())
	}()
	if st := h.stateOf("key-1", sessA); st.bridge != "" || st.binding.Provider != provider.KindAnthropic {
		t.Fatalf("uncommitted panic installed %+v", st)
	}
	if got := p.Observer().TerminateInternalPanic(false); got != provider.PanicRejectedBeforeAccept {
		t.Fatalf("terminate %q", got)
	}
	p.Release()
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureInternalPanic {
		t.Fatalf("events %+v", ev)
	}
	h.quiescent()
}

func TestPanicTerminationMatrix(t *testing.T) {
	h := newCoord(t)
	p, cancel := switchPrepared(t, h)
	defer cancel()
	base := len(h.terminalList())
	if got := p.Observer().TerminateInternalPanic(false); got != provider.PanicRejectedBeforeAccept {
		t.Fatalf("pending terminate %q", got)
	}
	w := &commitWriter{}
	if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptConflict || w.calls.Load() != 0 {
		t.Fatalf("commit after panic termination %q", got)
	}
	p.Release()
	if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureInternalPanic {
		t.Fatalf("events %+v", ev)
	}
	// Rejected, then panic: already terminal, no second event.
	q, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	q.Observer().Reject(provider.FailureTransport)
	if got := q.Observer().TerminateInternalPanic(false); got != provider.PanicAlreadyTerminal {
		t.Fatalf("terminate after reject %q", got)
	}
	q.Release()
	if ev := h.terminalsAfter(base); len(ev) != 2 {
		t.Fatalf("events %+v", ev)
	}
	h.quiescent()
}

func TestCommitInvalidRejectFailureIsConflict(t *testing.T) {
	for _, f := range []provider.FailureClass{"", "bogus", provider.FailureInternalPanic} {
		h := newCoord(t)
		p, cancel := switchPrepared(t, h)
		base := len(h.terminalList())
		if got := p.Observer().Reject(f); got != provider.RejectConflict {
			t.Fatalf("reject %q = %q", f, got)
		}
		p.Release()
		cancel()
		if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureAcceptanceConflict {
			t.Fatalf("%q events %+v", f, ev)
		}
		h.quiescent()
	}
}
