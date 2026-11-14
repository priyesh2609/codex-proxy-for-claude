package transition

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

// dispatchTarget models the target adapter: it acquires the target
// provider's capacity only after preparation returned.
func dispatchTarget(t *testing.T, h *coordHarness, p PreparedRequest, target Target) provider.AcceptanceResult {
	t.Helper()
	pool := h.native
	if target.Provider == provider.KindOpenAI {
		pool = h.pro
	}
	token, res := pool.Acquire(context.Background())
	if res != provider.CapacityAcquired {
		t.Fatalf("target capacity %q", res)
	}
	defer token.Release()
	w := &commitWriter{}
	got := p.Observer().CommitResponse(bindingFor(target), w.dc())
	if got == provider.AcceptCommitted {
		p.Observer().Finished(provider.PostComplete)
	}
	return got
}

func TestAcquisitionOrderHandoffSourceReleaseThenTarget(t *testing.T) {
	for _, dir := range []struct {
		from, to Target
		want     []string
	}{
		{anthropicTarget("claude-a"), codexTarget("alias-x"), []string{"handoff+", "native+", "native-", "handoff-", "pro+", "pro-"}},
		{codexTarget("alias-x"), anthropicTarget("claude-a"), []string{"handoff+", "pro+", "pro-", "handoff-", "native+", "native-"}},
	} {
		h := newCoord(t)
		h.mustCommit(h.input(sessA, "key-1", dir.from, conv(dir.from.RequestedModel, user("one"))))
		h.log.reset()
		p, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", dir.to, conv(dir.to.RequestedModel, user("one"), assistant("a"), user("two"))))
		if err != nil {
			t.Fatal(err)
		}
		// Both handoff and source capacity are released before preparation
		// returns, so the target can never be acquired while they are held.
		if h.handoff.held.Load() != 0 || h.native.held.Load() != 0 || h.pro.held.Load() != 0 {
			t.Fatal("handoff or source capacity held past preparation")
		}
		if got := dispatchTarget(t, h, p, dir.to); got != provider.AcceptCommitted {
			t.Fatalf("commit %q", got)
		}
		p.Release()
		if got := h.log.list(); !slices.Equal(got, dir.want) {
			t.Fatalf("acquisition order\n got %v\nwant %v", got, dir.want)
		}
		h.quiescent()
	}
}

func TestAcquisitionOrderNoHandoffWithoutSwitch(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	h.log.reset()
	p, _ := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-y"), conv("alias-y", user("one"))))
	dispatchTarget(t, h, p, codexTarget("alias-y"))
	p.Release()
	if got := h.log.list(); !slices.Equal(got, []string{"pro+", "pro-"}) {
		t.Fatalf("log %v", got)
	}
}

func TestCapacityHandoffExhaustedFailsOpenToTarget(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.handoff.exhausted.Store(true)
	h.log.reset()
	body := conv("alias-x", user("one"), assistant("a"), user("two"))
	p, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if err != nil {
		t.Fatal(err)
	}
	if got := dispatchTarget(t, h, p, codexTarget("alias-x")); got != provider.AcceptCommitted {
		t.Fatalf("commit %q", got)
	}
	p.Release()
	if h.anth.count() != 0 || !slices.Equal(h.log.list(), []string{"handoff!", "pro+", "pro-"}) {
		t.Fatalf("calls=%d log=%v", h.anth.count(), h.log.list())
	}
	r := h.reportList()
	if r[len(r)-1] != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffFailedOpen, Failure: HandoffFailureCapacity}) {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindOpenAI || st.bridge != "" {
		t.Fatalf("state %+v", st)
	}
	h.quiescent()
}

func TestCapacitySourceExhaustedFailsOpenAndReleasesHandoff(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.native.exhausted.Store(true)
	h.log.reset()
	p, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if err != nil {
		t.Fatal(err)
	}
	dispatchTarget(t, h, p, codexTarget("alias-x"))
	p.Release()
	if got := h.log.list(); !slices.Equal(got, []string{"handoff+", "native!", "handoff-", "pro+", "pro-"}) {
		t.Fatalf("log %v", got)
	}
	r := h.reportList()
	if r[len(r)-1].Outcome != HandoffFailedOpen {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	h.quiescent()
}

var switchStages = []string{"gate", "builder", "handoff", "source", "summary", "reserve", "pending", "project"}

// armStage runs fn at the named acquisition boundary of one switch.
func armStage(h *coordHarness, stage string, fn func()) {
	if stage == "source" {
		h.native.onAcquire = fn
		return
	}
	h.c.hook = func(s string) {
		if s == stage {
			fn()
		}
	}
}

func consistentBytes(t *testing.T, h *coordHarness) {
	t.Helper()
	st := h.stateOf("key-1", sessA)
	if want := int64(len(st.bridge) + len(st.candidate)); h.storeBytes() != want {
		t.Fatalf("bytes %d want %d (%+v)", h.storeBytes(), want, st)
	}
}

func TestCapacityCancelAfterEveryAcquisition(t *testing.T) {
	for _, stage := range switchStages {
		t.Run(stage, func(t *testing.T) {
			h := newCoord(t)
			h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
			base := len(h.terminalList())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			armStage(h, stage, cancel)
			p, err := h.c.PrepareInference(ctx, h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
			if err == nil {
				// Cancellation won after the last preparation check: the
				// observer reports it and forbids commitment.
				w := &commitWriter{}
				if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptCanceled || w.calls.Load() != 0 {
					t.Fatalf("commit %q", got)
				}
				p.Release()
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("err %v", err)
			}
			if ev := h.terminalsAfter(base); len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
				t.Fatalf("events %+v", ev)
			}
			if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindAnthropic || st.bridge != "" {
				t.Fatalf("state %+v", st)
			}
			consistentBytes(t, h)
			h.quiescent()
		})
	}
}

func TestCapacityPanicAfterEveryAcquisition(t *testing.T) {
	for _, stage := range switchStages {
		t.Run(stage, func(t *testing.T) {
			h := newCoord(t)
			h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
			armStage(h, stage, func() { panic("stage boom") })
			func() {
				defer func() {
					if r := recover(); r != "stage boom" {
						t.Fatalf("recovered %v", r)
					}
				}()
				_, _ = h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
			}()
			h.c.hook, h.native.onAcquire = nil, nil
			if st := h.stateOf("key-1", sessA); st.binding.Provider != provider.KindAnthropic || st.bridge != "" {
				t.Fatalf("state %+v", st)
			}
			consistentBytes(t, h)
			h.quiescent()
			// The session is still usable and the switch completes.
			got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
			if !strings.Contains(got, bridgeTag) {
				t.Fatal("switch after panic did not inject")
			}
			consistentBytes(t, h)
			h.quiescent()
		})
	}
}

func TestCapacityCountStagesReleaseOnPanic(t *testing.T) {
	for _, stage := range []string{"count-pin", "count-builder"} {
		h := newCoord(t)
		bindSegment(t, h, provider.KindOpenAI)
		armStage(h, stage, func() { panic("count boom") })
		body, _ := countBody(t, "alias-x", "two")
		func() {
			defer func() { _ = recover() }()
			_, _ = h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), body))
		}()
		h.quiescent()
	}
}
