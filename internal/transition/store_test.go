package transition

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

// sessionUUID returns the i-th distinct canonical session ID.
func sessionUUID(i int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-000000000000", i)
}

func TestSessionIdentityIsClientKeyPlusSession(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-2", codexTarget("alias-x"), conv("alias-x", user("one"))))
	h.mustCommit(h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	a, b, c := h.stateOf("key-1", sessA), h.stateOf("key-2", sessA), h.stateOf("key-1", sessB)
	if a.binding.Provider != provider.KindAnthropic || b.binding.Provider != provider.KindOpenAI || c.binding.Provider != provider.KindOpenAI {
		t.Fatalf("identities share state: %+v %+v %+v", a, b, c)
	}
	// A different client key with the same session is a first binding, not a
	// switch: no summary is generated from key-1's committed binding.
	if h.anth.count()+h.codex.count() != 0 {
		t.Fatal("cross-key state leaked into a summary")
	}
	if len(h.c.store.entries) != 3 {
		t.Fatalf("entries %d", len(h.c.store.entries))
	}
}

// TestSessionInvalidAgentIsStateless: a subagent request whose
// X-Claude-Code-Agent-Id is empty, not 8-64 lowercase hex, or otherwise
// invalid takes exactly the absent-session branch (S115): one
// StatelessProjector call, zero store access, a disabled report, and the
// parent's state untouched even while the parent holds its gate.
func TestSessionInvalidAgentIsStateless(t *testing.T) {
	cs := &countingStateless{inner: NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)}
	h := newCoord(t, func(c *CoordinatorConfig) { c.Stateless = cs })
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	// The parent is mid-inference (gate held) while its subagents run.
	parent, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	before, ops := h.fingerprint(), h.c.store.ops.Load()
	gens, reports := h.anth.count()+h.codex.count(), len(h.reportList())
	sig := mintTestMarker(t, testMarkerKey)
	body := conv("m", user("sub"), thinkingAssistant("a", sig), user("go"))
	calls := 0
	for _, agent := range []string{"AE5E633089EB593CA", "", "not a canonical id \u0000"} {
		for _, target := range []Target{anthropicTarget("claude-a"), codexTarget("alias-x")} {
			in := h.input(sessA, "key-1", target, body)
			in.Request.Header["X-Claude-Code-Agent-Id"] = []string{agent}
			calls += 2
			p, err := h.c.PrepareInference(context.Background(), in)
			if err != nil {
				t.Fatalf("subagent inference: %v", err)
			}
			got, _ := io.ReadAll(p.Body().Reader())
			if strings.Contains(string(got), bridgeTag) || strings.Contains(string(got), sig) != (target.Provider == provider.KindOpenAI) {
				t.Fatalf("subagent body not the stateless projection: %s", got)
			}
			w := &commitWriter{}
			if r := p.Observer().CommitResponse(bindingFor(target), w.dc()); r != provider.AcceptCommitted {
				t.Fatalf("subagent commit %q", r)
			}
			p.Observer().Finished(provider.PostComplete)
			p.Release()
			q, err := h.c.ProjectForCount(context.Background(), in)
			if err != nil {
				t.Fatalf("subagent count: %v", err)
			}
			if got, _ := io.ReadAll(q.Body().Reader()); strings.Contains(string(got), bridgeTag) {
				t.Fatal("subagent count projected the parent's bridge")
			}
			q.Release()
		}
	}
	cs.mu.Lock()
	if len(cs.calls) != calls || cs.rel != calls {
		t.Fatalf("projector calls=%d releases=%d want %d", len(cs.calls), cs.rel, calls)
	}
	cs.mu.Unlock()
	if h.c.store.ops.Load() != ops || h.fingerprint() != before {
		t.Fatal("subagent request touched the store or the parent's state")
	}
	if h.anth.count()+h.codex.count() != gens {
		t.Fatal("subagent request generated a handoff")
	}
	// Each subagent inference (not count) reports the handoff as disabled,
	// and the value-free counter covers inference and count.
	r := h.reportList()[reports:]
	if len(r) != calls/2 {
		t.Fatalf("subagent reports %d want %d", len(r), calls/2)
	}
	for _, rep := range r {
		if rep != (HandoffReport{Direction: DirectionNone, Outcome: HandoffDisabled, Failure: HandoffFailureNone}) {
			t.Fatalf("subagent report %+v", rep)
		}
	}
	if got := h.c.AgentStatelessRequests(); got != uint64(calls) {
		t.Fatalf("AgentStatelessRequests=%d want %d", got, calls)
	}
	parent.Release()
	h.quiescent()
}

// TestSessionValidAgentHasOwnState: a valid agent ID is part of the session
// key (S115). The subagent's first request binds its own entry without a
// summary, its own provider switch summarizes from its own binding, and the
// parent's binding, bridge, and held gate are never touched.
func TestSessionValidAgentHasOwnState(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	parentBefore := h.stateOf("key-1", sessA)
	gens := h.anth.count() + h.codex.count()
	// The parent is mid-inference (gate held) while its subagents run.
	parent, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	sub := func(agent string, target Target, body string) string {
		t.Helper()
		in := h.input(sessA, "key-1", target, body)
		in.Request.Header["X-Claude-Code-Agent-Id"] = []string{agent}
		return string(h.mustCommit(in))
	}
	const agent1, agent2 = "ae5e633089eb593ca", "0123456789abcdef"
	first := sub(agent1, anthropicTarget("claude-a"), conv("claude-a", user("sub"), assistant("a"), user("go")))
	if strings.Contains(first, bridgeTag) || h.anth.count()+h.codex.count() != gens {
		t.Fatalf("subagent first binding summarized or received the parent's bridge: %s", first)
	}
	sub(agent2, codexTarget("alias-x"), conv("alias-x", user("other"), assistant("b"), user("go")))
	switched := sub(agent1, codexTarget("alias-x"), conv("alias-x", user("sub"), assistant("a"), user("go"), assistant("c"), user("more")))
	if h.anth.count() != 2 || h.codex.count() != 0 || !strings.Contains(switched, bridgeTag) {
		t.Fatalf("subagent switch: anth=%d codex=%d body=%s", h.anth.count(), h.codex.count(), switched)
	}
	a1 := h.stateOfKey(sessionKey{clientKey: "key-1", session: sessA, agent: agent1})
	a2 := h.stateOfKey(sessionKey{clientKey: "key-1", session: sessA, agent: agent2})
	if a1.binding.Provider != provider.KindOpenAI || a1.generation != 2 || a1.bridge == "" ||
		a2.binding.Provider != provider.KindOpenAI || a2.generation != 1 || a2.bridge != "" {
		t.Fatalf("agent states %+v %+v", a1, a2)
	}
	parent.Observer().Reject(provider.FailureTransport)
	parent.Release()
	if after := h.stateOf("key-1", sessA); after.binding != parentBefore.binding || after.generation != parentBefore.generation ||
		after.bridge != parentBefore.bridge {
		t.Fatalf("parent state changed: %+v -> %+v", parentBefore, after)
	}
	if h.c.AgentStatelessRequests() != 0 {
		t.Fatal("valid agent requests counted as stateless fallbacks")
	}
	h.quiescent()
}

func TestGateOneInferencePerSession(t *testing.T) {
	h := newCoord(t)
	first, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		p, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
		if err == nil {
			p.Release()
		}
		done <- err
	}()
	<-started
	waitFor(t, func() bool { return h.waiters("key-1", sessA) == 1 })
	select {
	case <-done:
		t.Fatal("second inference ran while the gate was held")
	default:
	}
	// The gate is held through Finished, not merely acceptance.
	w := &commitWriter{}
	first.Observer().CommitResponse(bindingFor(anthropicTarget("claude-a")), w.dc())
	first.Observer().Finished(provider.PostComplete)
	select {
	case <-done:
		t.Fatal("gate released at acceptance instead of Release")
	case <-time.After(10 * time.Millisecond):
	}
	first.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Distinct sessions do not serialize.
	a, _ := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	b, err := h.c.PrepareInference(context.Background(), h.input(sessB, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	a.Release()
	b.Release()
	h.quiescent()
}

func (h *coordHarness) waiters(clientKey, session string) int {
	s := h.c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[sessionKey{clientKey, session, ""}]; e != nil {
		return len(e.waiters)
	}
	return -1
}

func waitFor(t testing.TB, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWaiterLimitIsFourExcludingHolder(t *testing.T) {
	h := newCoord(t)
	in := func() PrepareInput {
		return h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	}
	holder, err := h.c.PrepareInference(context.Background(), in())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := h.c.PrepareInference(context.Background(), in())
			if err == nil {
				p.Release()
			}
			errs <- err
		}()
	}
	waitFor(t, func() bool { return h.waiters("key-1", sessA) == 4 })
	if _, err := h.c.PrepareInference(context.Background(), in()); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("fifth waiter err %v", err)
	}
	if h.stateOf("key-1", sessA).refs != 5 {
		t.Fatalf("refs %d", h.stateOf("key-1", sessA).refs)
	}
	holder.Release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	h.quiescent()
}

func TestWaiterCancellationLeavesQueueAndGateIntact(t *testing.T) {
	h := newCoord(t)
	in := func() PrepareInput {
		return h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	}
	holder, _ := h.c.PrepareInference(context.Background(), in())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h.c.PrepareInference(ctx, in())
		done <- err
	}()
	waitFor(t, func() bool { return h.waiters("key-1", sessA) == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter err %v", err)
	}
	if h.waiters("key-1", sessA) != 0 || h.stateOf("key-1", sessA).refs != 1 {
		t.Fatal("canceled waiter left a reference")
	}
	if ev := h.terminalList(); len(ev) != 1 || ev[0].Failure != provider.FailureCanceled {
		t.Fatalf("terminal events %+v", ev)
	}
	holder.Release()
	h.quiescent()
	// Race a grant against cancellation many times: the gate is never lost.
	for range 200 {
		holder, _ := h.c.PrepareInference(context.Background(), in())
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			p, err := h.c.PrepareInference(ctx, in())
			if err == nil {
				p.Release()
			}
			done <- err
		}()
		waitFor(t, func() bool { return h.waiters("key-1", sessA) == 1 })
		go cancel()
		holder.Release()
		<-done
	}
	h.quiescent()
	p, err := h.c.PrepareInference(context.Background(), in())
	if err != nil {
		t.Fatal(err)
	}
	p.Release()
}

func TestGatePinsAreSeparateFromGates(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	holder, err := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	// Count needs no gate: it completes while inference holds the gate, and
	// leaves the holder's single pin behind.
	proj, err := h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	if st := h.stateOf("key-1", sessA); st.refs != 1 {
		t.Fatalf("count kept a pin: refs=%d", st.refs)
	}
	proj.Release()
	holder.Release()
	h.quiescent()
}

func TestLRUEntryLimitEvictsLeastRecentUnreferenced(t *testing.T) {
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.MaxEntries = 3 })
	for i := range 3 {
		h.mustCommit(h.input(sessionUUID(i), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
		h.advance(time.Second)
	}
	// Touch session 0 so session 1 becomes least recent.
	h.mustCommit(h.input(sessionUUID(0), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessionUUID(3), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if h.stateOf("key-1", sessionUUID(1)).exists || !h.stateOf("key-1", sessionUUID(0)).exists || len(h.c.store.entries) != 3 {
		t.Fatal("LRU did not evict the least recent entry")
	}
	if h.c.store.lru.Len() != 3 {
		t.Fatalf("lru len %d", h.c.store.lru.Len())
	}
}

func TestLRUReferencedEntriesAreNeverEvicted(t *testing.T) {
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.MaxEntries = 2 })
	a, _ := h.c.PrepareInference(context.Background(), h.input(sessionUUID(0), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	b, _ := h.c.PrepareInference(context.Background(), h.input(sessionUUID(1), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	_, err := h.c.PrepareInference(context.Background(), h.input(sessionUUID(2), "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	if !errors.Is(err, ErrSessionCapacity) {
		t.Fatalf("all-referenced err %v", err)
	}
	if !h.stateOf("key-1", sessionUUID(0)).exists || !h.stateOf("key-1", sessionUUID(1)).exists {
		t.Fatal("referenced entry evicted")
	}
	// Stateless requests are unaffected by a full store.
	in := h.input("", "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one")))
	p, err := h.c.PrepareInference(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	p.Release()
	a.Release()
	b.Release()
	h.quiescent()
}

func TestLRUTTLExpiryIsSlidingAndSkipsReferenced(t *testing.T) {
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.TTL = time.Hour })
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.advance(50 * time.Minute)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.advance(50 * time.Minute) // 100 minutes after creation but 50 after last use
	if st := h.stateOf("key-1", sessA); !st.bound || st.generation != 2 {
		t.Fatalf("sliding TTL expired early: %+v", st)
	}
	h.advance(11 * time.Minute)
	// Expired: the next inference starts a fresh, unbound segment, so a
	// provider change is a first binding without a summary.
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("b"))))
	if h.anth.count() != 0 || h.stateOf("key-1", sessA).generation != 1 {
		t.Fatalf("expired state was reused: %+v", h.stateOf("key-1", sessA))
	}
	// A referenced entry never expires underneath its holder.
	p, _ := h.c.PrepareInference(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	h.advance(2 * time.Hour)
	h.mustCommit(h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if !h.stateOf("key-1", sessA).exists {
		t.Fatal("referenced entry expired")
	}
	w := &commitWriter{}
	if got := p.Observer().CommitResponse(bindingFor(codexTarget("alias-x")), w.dc()); got != provider.AcceptCommitted {
		t.Fatalf("holder commit %q", got)
	}
	p.Observer().Finished(provider.PostComplete)
	p.Release()
	h.quiescent()
}

// TestExpiredEntriesAreSweptOnAnyAcquire: an idle session whose TTL passed
// is removed, and its bridge zeroed and unreserved, when any other session
// is acquired, not only when the same session returns (spec §10.4 retains a
// bridge only until TTL expiry).
func TestExpiredEntriesAreSweptOnAnyAcquire(t *testing.T) {
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.TTL = time.Hour })
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if h.stateOf("key-1", sessA).bridge == "" || h.storeBytes() == 0 {
		t.Fatalf("no bridge installed: %+v", h.stateOf("key-1", sessA))
	}
	h.advance(2 * time.Hour)
	h.mustCommit(h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if h.stateOf("key-1", sessA).exists || h.storeBytes() != 0 {
		t.Fatalf("expired entry retained: %+v bytes=%d", h.stateOf("key-1", sessA), h.storeBytes())
	}
	h.quiescent()
}

func TestReservationAccountingTransfersAndReleases(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	body := conv("alias-x", user("one"), assistant("a"), user("two"))
	// Rejection keeps the reservation with the exact retryable pending state.
	if got := h.serve(h.input(sessA, "key-1", codexTarget("alias-x"), body), false); got.err != nil {
		t.Fatal(got.err)
	}
	doc := handoffDoc("from anthropic")
	st := h.stateOf("key-1", sessA)
	if !st.pending || st.candidate != doc || st.bridge != "" || h.storeBytes() != int64(len(doc)) || st.binding.Provider != provider.KindAnthropic {
		t.Fatalf("after reject %+v bytes=%d", st, h.storeBytes())
	}
	// Acceptance transfers it to the active bridge without double counting.
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if st := h.stateOf("key-1", sessA); st.pending || st.bridge != doc || h.storeBytes() != int64(len(doc)) {
		t.Fatalf("after accept %+v bytes=%d", st, h.storeBytes())
	}
	// Eviction releases it.
	h.c.store.mu.Lock()
	h.c.store.evictLocked(h.c.store.entries[sessionKey{"key-1", sessA, ""}])
	h.c.store.mu.Unlock()
	if h.storeBytes() != 0 {
		t.Fatalf("eviction left %d bytes", h.storeBytes())
	}
}

func TestReservationEvictsUnreferencedLRUAndFailsOpenWhenReferenced(t *testing.T) {
	doc := handoffDoc("from anthropic")
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.MaxBytes = int64(len(doc)) })
	switchSession := func(session string) {
		h.mustCommit(h.input(session, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
		h.mustCommit(h.input(session, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	}
	switchSession(sessA)
	if h.stateOf("key-1", sessA).bridge != doc {
		t.Fatal("first bridge not stored")
	}
	h.advance(time.Second)
	// sessB's candidate evicts the unreferenced LRU sessA.
	switchSession(sessB)
	if h.stateOf("key-1", sessA).exists || h.stateOf("key-1", sessB).bridge != doc || h.storeBytes() != int64(len(doc)) {
		t.Fatal("reservation did not evict the unreferenced LRU entry")
	}
	// While sessB is referenced its bridge cannot be evicted: a third
	// session's candidate fails open to explicit none.
	holder, err := h.c.ProjectForCount(context.Background(), h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	if err != nil {
		t.Fatal(err)
	}
	holder.Release()
	pin, _ := h.c.PrepareInference(context.Background(), h.input(sessB, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"))))
	const sessC = "11111111-2222-4333-8444-555555555555"
	h.mustCommit(h.input(sessC, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	got := h.mustCommit(h.input(sessC, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	if strings.Contains(got, bridgeTag) || h.stateOf("key-1", sessC).bridge != "" || h.stateOf("key-1", sessB).bridge != doc {
		t.Fatal("reservation evicted a referenced bridge")
	}
	r := h.reportList()
	if r[len(r)-1] != (HandoffReport{Direction: DirectionAnthropicToOpenAI, Outcome: HandoffFailedOpen, Failure: HandoffFailureEvicted}) {
		t.Fatalf("report %+v", r[len(r)-1])
	}
	pin.Release()
	h.quiescent()
}

func TestRetryIdenticalKeyReusesPendingSummary(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	body := conv("alias-x", user("one"), assistant("a"), user("two"))
	first := h.serve(h.input(sessA, "key-1", codexTarget("alias-x"), body), false)
	retry := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if h.anth.count() != 1 || first.body != retry {
		t.Fatalf("retry regenerated (calls=%d) or changed body", h.anth.count())
	}
	r := h.reportList()
	if r[len(r)-1].Outcome != HandoffReused {
		t.Fatalf("report %+v", r[len(r)-1])
	}
}

func TestRetryDifferentKeyInvalidatesPending(t *testing.T) {
	for name, second := range map[string]func(*coordHarness) PrepareInput{
		"body": func(h *coordHarness) PrepareInput {
			return h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two!")))
		},
		"target-model": func(h *coordHarness) PrepareInput {
			return h.input(sessA, "key-1", codexTarget("alias-y"), conv("alias-x", user("one"), assistant("a"), user("two")))
		},
		"fingerprint": func(h *coordHarness) PrepareInput {
			in := h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two")))
			in.Target.SelectionFingerprint = [32]byte{2}
			return in
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCoord(t)
			h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
			h.serve(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))), false)
			var kept []byte
			h.c.store.mu.Lock()
			kept = h.c.store.entries[sessionKey{"key-1", sessA, ""}].st.pending.candidate.buf
			h.c.store.mu.Unlock()
			h.serve(second(h), false)
			if h.anth.count() != 2 {
				t.Fatalf("different key reused: calls=%d", h.anth.count())
			}
			for _, c := range kept {
				if c != 0 {
					t.Fatal("invalidated candidate not zeroed")
				}
			}
			if h.storeBytes() != int64(len(handoffDoc("from anthropic"))) {
				t.Fatalf("bytes %d", h.storeBytes())
			}
		})
	}
}

func TestRetryAfterAcceptedSwitchDoesNotReuse(t *testing.T) {
	h := newCoord(t)
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	body := conv("alias-x", user("one"), assistant("a"), user("two"))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	// Post-acceptance retry: same provider segment, bridge reapplied, no summary.
	got := h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if h.anth.count() != 1 || !strings.Contains(got, bridgeTag) {
		t.Fatalf("post-acceptance retry calls=%d body=%s", h.anth.count(), got)
	}
}

// ---- absent session ----

type countingStateless struct {
	inner StatelessProjector
	mu    sync.Mutex
	calls []provider.Kind
	rel   int
}

func (c *countingStateless) Project(ctx context.Context, b provider.BodyView, k provider.Kind) (StatelessProjection, error) {
	c.mu.Lock()
	c.calls = append(c.calls, k)
	c.mu.Unlock()
	p, err := c.inner.Project(ctx, b, k)
	if err != nil {
		return nil, err
	}
	return &countingProjection{StatelessProjection: p, c: c}, nil
}

type countingProjection struct {
	StatelessProjection
	c *countingStateless
}

func (p *countingProjection) Release() {
	p.c.mu.Lock()
	p.c.rel++
	p.c.mu.Unlock()
	p.StatelessProjection.Release()
}

func TestAbsentSessionIsStateless(t *testing.T) {
	cs := &countingStateless{inner: NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)}
	h := newCoord(t, func(c *CoordinatorConfig) { c.Stateless = cs })
	// Seed real state under another session so any accidental store access
	// would be visible in the fingerprint.
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"))))
	h.mustCommit(h.input(sessA, "key-1", codexTarget("alias-x"), conv("alias-x", user("one"), assistant("a"), user("two"))))
	before, ops := h.fingerprint(), h.c.store.ops.Load()
	gens, usage, reports := h.anth.count()+h.codex.count(), len(h.usageList()), len(h.reportList())
	sig := mintTestMarker(t, testMarkerKey)
	body := conv("m", user("one"), thinkingAssistant("a", sig), user("two"))
	calls := 0
	for _, target := range []Target{anthropicTarget("claude-a"), codexTarget("alias-x")} {
		for _, count := range []bool{false, true} {
			for _, accept := range []bool{true, false} {
				calls++
				in := h.input("", "key-1", target, body)
				var got string
				if count {
					p, err := h.c.ProjectForCount(context.Background(), in)
					if err != nil {
						t.Fatal(err)
					}
					b, _ := io.ReadAll(p.Body().Reader())
					got = string(b)
					p.Release()
				} else {
					p, err := h.c.PrepareInference(context.Background(), in)
					if err != nil {
						t.Fatal(err)
					}
					b, _ := io.ReadAll(p.Body().Reader())
					got = string(b)
					o := p.Observer()
					if accept {
						w := &commitWriter{}
						if r := o.CommitResponse(bindingFor(target), w.dc()); r != provider.AcceptCommitted || w.calls.Load() != 1 {
							t.Fatalf("stateless commit %q", r)
						}
						if r := o.CommitResponse(bindingFor(target), w.dc()); r != provider.AcceptConflict {
							t.Fatalf("second commit %q", r)
						}
						o.Finished(provider.PostComplete)
						if r := o.TerminateInternalPanic(true); r != provider.PanicAlreadyTerminal {
							t.Fatalf("terminate after finish %q", r)
						}
					} else if r := o.Reject(provider.FailureTransport); r != provider.RejectRecorded {
						t.Fatalf("stateless reject %q", r)
					}
					p.Release()
					p.Release() // exactly-once: a second call is a no-op
				}
				wantThinking := target.Provider == provider.KindOpenAI
				if strings.Contains(got, sig) != wantThinking {
					t.Fatalf("%s count=%v: verified marker handling wrong: %s", target.Provider, count, got)
				}
			}
		}
	}
	cs.mu.Lock()
	if len(cs.calls) != calls || cs.rel != calls {
		t.Fatalf("projector calls=%d releases=%d want %d", len(cs.calls), cs.rel, calls)
	}
	cs.mu.Unlock()
	if h.c.store.ops.Load() != ops || h.fingerprint() != before {
		t.Fatal("absent session touched the store")
	}
	if h.anth.count()+h.codex.count() != gens || len(h.usageList()) != usage || len(h.reportList()) != reports {
		t.Fatal("absent session generated a summary or handoff report")
	}
	if h.c.AgentStatelessRequests() != 0 {
		t.Fatal("plain absent-session requests counted as agent fallbacks")
	}
	// Terminal events are still emitted exactly once per stateless request.
	ev := h.terminalList()
	var complete, transport int
	for _, e := range ev {
		switch {
		case e.PostCommit == provider.PostComplete:
			complete++
		case e.Failure == provider.FailureTransport:
			transport++
		}
	}
	if complete != 2+2 || transport != 2 { // two seeding commits plus two stateless acceptances
		t.Fatalf("stateless terminal events complete=%d transport=%d", complete, transport)
	}
	h.quiescent()
}

// fingerprint renders every byte of store state, including TTL and LRU order.
func (h *coordHarness) fingerprint() string {
	s := h.c.store
	s.mu.Lock()
	var entries []*entry
	for el := s.lru.Front(); el != nil; el = el.Next() {
		entries = append(entries, el.Value.(*entry))
	}
	total := s.bytes
	n := len(s.entries)
	s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "n=%d bytes=%d\n", n, total)
	for _, e := range entries {
		e.mu.Lock()
		s.mu.Lock()
		fmt.Fprintf(&b, "%v refs=%d held=%v w=%d used=%d bound=%v %+v gen=%d", e.key, e.refs, e.held, len(e.waiters),
			e.lastUsed.UnixNano(), e.st.bound, e.st.binding, e.st.generation)
		if br := e.st.bridge; br != nil {
			fmt.Fprintf(&b, " bridge=%q anchor=%v res=%d", br.doc, br.anchor, br.reserved)
		}
		if p := e.st.pending; p != nil {
			fmt.Fprintf(&b, " pending=%x gen=%d", p.key, p.generation)
			if p.candidate != nil {
				fmt.Fprintf(&b, " cand=%q res=%d", p.candidate.doc, p.candidate.reserved)
			}
		}
		s.mu.Unlock()
		e.mu.Unlock()
		b.WriteByte('\n')
	}
	return b.String()
}

func TestAgentIDGrammar(t *testing.T) {
	cases := []struct {
		header      http.Header
		id          string
		present, ok bool
	}{
		{http.Header{}, "", false, true},
		{http.Header{"X-Claude-Code-Agent-Id": {strings.Repeat("a", 7)}}, "", true, false},
		{http.Header{"X-Claude-Code-Agent-Id": {strings.Repeat("a", 8)}}, strings.Repeat("a", 8), true, true},
		{http.Header{"X-Claude-Code-Agent-Id": {strings.Repeat("f", 64)}}, strings.Repeat("f", 64), true, true},
		{http.Header{"X-Claude-Code-Agent-Id": {strings.Repeat("a", 65)}}, "", true, false},
		{http.Header{"X-Claude-Code-Agent-Id": {"ae5e633089eb593cA"}}, "", true, false},
		{http.Header{"X-Claude-Code-Agent-Id": {"ae5e6330", "ae5e6331"}}, "", true, false},
		{http.Header{"X-Claude-Code-Agent-Id": {"ae5e6330"}, "x-claude-code-agent-id": {"ae5e6331"}}, "", true, false},
		{http.Header{"x-claude-code-agent-id": {"ae5e6330"}}, "ae5e6330", true, true},
		{http.Header{"X-Claude-Code-Agent-Id": {""}}, "", true, false},
	}
	for i, c := range cases {
		id, present, ok := agentID(c.header)
		if id != c.id || present != c.present || ok != c.ok || InvalidAgentHeader(c.header) != (c.present && !c.ok) {
			t.Fatalf("case %d: got %q %v %v", i, id, present, ok)
		}
	}
}
