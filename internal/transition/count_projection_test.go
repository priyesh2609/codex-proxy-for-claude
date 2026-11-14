package transition

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

const nativeThinkingMsg = `{"role":"assistant","content":[{"type":"thinking","thinking":"n","signature":"` + nativeSignature + `"},{"type":"text","text":"c"}]}`

// bindSegment leaves sessA bound to provider p with an active bridge
// anchored at ordinal 2 (user "two").
func bindSegment(t *testing.T, h *coordHarness, p provider.Kind) {
	t.Helper()
	first, second := anthropicTarget("claude-a"), codexTarget("alias-x")
	if p == provider.KindAnthropic {
		first, second = second, first
	}
	h.mustCommit(h.input(sessA, "key-1", first, conv(first.RequestedModel, user("one"))))
	h.mustCommit(h.input(sessA, "key-1", second, conv(second.RequestedModel, user("one"), assistant("a"), user("two"))))
	if st := h.stateOf("key-1", sessA); st.bridge == "" || st.binding.Provider != p {
		t.Fatalf("segment setup %+v", st)
	}
}

func countBody(t *testing.T, model, anchorText string) (body, sig string) {
	sig = mintTestMarker(t, testMarkerKey)
	return conv(model, user("one"), assistant("a"), user(anchorText), thinkingAssistant("b", sig), nativeThinkingMsg, user("three")), sig
}

func (h *coordHarness) count(in PrepareInput) string {
	h.t.Helper()
	p, err := h.c.ProjectForCount(context.Background(), in)
	if err != nil {
		h.t.Fatalf("ProjectForCount: %v", err)
	}
	b, _ := io.ReadAll(p.Body().Reader())
	p.Release()
	return string(b)
}

func TestCountProjectionMatrixIsPure(t *testing.T) {
	for _, target := range []Target{anthropicTarget("claude-a"), codexTarget("alias-x")} {
		other := provider.KindOpenAI
		if target.Provider == provider.KindOpenAI {
			other = provider.KindAnthropic
		}
		for _, state := range []string{"unbound", "active", "suspended", "provider-change"} {
			t.Run(string(target.Provider)+"/"+state, func(t *testing.T) {
				h := newCoord(t)
				anchorText := "two"
				switch state {
				case "active":
					bindSegment(t, h, target.Provider)
				case "suspended":
					bindSegment(t, h, target.Provider)
					anchorText = "TWO"
				case "provider-change":
					bindSegment(t, h, other)
				}
				body, sig := countBody(t, target.RequestedModel, anchorText)
				before := h.fingerprint()
				gens, usage, reports, terms := h.anth.count()+h.codex.count(), len(h.usageList()), len(h.reportList()), len(h.terminalList())
				h.log.reset()
				h.advance(time.Hour) // a count must not refresh the sliding TTL
				got := h.count(h.input(sessA, "key-1", target, body))
				if h.fingerprint() != before {
					t.Fatalf("count mutated state:\n%s\n%s", before, h.fingerprint())
				}
				if h.anth.count()+h.codex.count() != gens || len(h.usageList()) != usage || len(h.reportList()) != reports || len(h.terminalList()) != terms {
					t.Fatal("count generated a summary or emitted an event")
				}
				if len(h.log.list()) != 0 {
					t.Fatalf("count acquired capacity %v", h.log.list())
				}
				anthropic := target.Provider == provider.KindAnthropic
				hasBridge := strings.Contains(got, bridgeTag)
				hasVerified := strings.Contains(got, sig)
				hasNative := strings.Contains(got, nativeSignature)
				switch state {
				case "unbound", "suspended":
					if hasBridge || hasVerified == anthropic || !hasNative {
						t.Fatalf("bridge=%v verified=%v native=%v: %s", hasBridge, hasVerified, hasNative, got)
					}
				case "active":
					if !hasBridge || hasVerified == anthropic || !hasNative {
						t.Fatalf("bridge=%v verified=%v native=%v: %s", hasBridge, hasVerified, hasNative, got)
					}
					if !strings.Contains(got, `{"type":"text","text":"two"},`+bridgeBlock(h.stateOf("key-1", sessA).bridge)) {
						t.Fatalf("bridge not at the exact anchor: %s", got)
					}
				case "provider-change":
					// The not-yet-generated candidate is excluded; boundary
					// sanitization removes every thinking block.
					if hasBridge || hasVerified || hasNative || strings.Contains(got, `"thinking"`) {
						t.Fatalf("provider-change projection %s", got)
					}
				}
				if state == "unbound" && target.Provider == provider.KindOpenAI && got != body {
					t.Fatal("unbound Codex count must be byte-identical")
				}
				h.quiescent()
			})
		}
	}
}

func TestCountProjectionReleasesPinBeforeReturn(t *testing.T) {
	h := newCoord(t)
	bindSegment(t, h, provider.KindOpenAI)
	body, _ := countBody(t, "alias-x", "two")
	in := h.input(sessA, "key-1", codexTarget("alias-x"), body)
	refsDuring := -1
	in.Body.(*testBody).onRead = func(int) {
		if refsDuring < 0 {
			h.c.store.mu.Lock()
			refsDuring = h.c.store.entries[sessionKey{"key-1", sessA, ""}].refs
			h.c.store.mu.Unlock()
		}
	}
	p, err := h.c.ProjectForCount(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if refsDuring != 1 {
		t.Fatalf("snapshot was not pinned while projecting: refs=%d", refsDuring)
	}
	if st := h.stateOf("key-1", sessA); st.refs != 0 {
		t.Fatalf("pin held after return: %d", st.refs)
	}
	// The projection outlives any later state change: a concurrent
	// replacement of the bridge cannot alter the returned clone.
	before, _ := io.ReadAll(p.Body().Reader())
	h.mustCommit(h.input(sessA, "key-1", anthropicTarget("claude-a"), conv("claude-a", user("one"), assistant("a"), user("two"), assistant("x"), user("y"))))
	after, _ := io.ReadAll(p.Body().Reader())
	if string(before) != string(after) {
		t.Fatal("count clone aliases store memory")
	}
	p.Release()
	h.quiescent()
}

func TestCountProjectionCloneZeroedOnRelease(t *testing.T) {
	h := newCoord(t)
	bindSegment(t, h, provider.KindOpenAI)
	body, _ := countBody(t, "alias-x", "two")
	p, err := h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", codexTarget("alias-x"), body))
	if err != nil {
		t.Fatal(err)
	}
	cp, ok := p.(*countProjection)
	if !ok || cp.builder == nil {
		t.Fatalf("expected an owned clone, got %T", p)
	}
	buf := cp.builder.buf[:cap(cp.builder.buf)]
	p.Release()
	p.Release()
	for _, c := range buf {
		if c != 0 {
			t.Fatal("clone not zeroed")
		}
	}
	if p.Body().Len() != 0 {
		t.Fatal("released body still readable")
	}
	// An unchanged projection borrows the outer body and releases nothing.
	plain := conv("alias-x", user("hello"))
	q, err := h.c.ProjectForCount(context.Background(), h.input(sessB, "key-1", codexTarget("alias-x"), plain))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(q.Body().Reader()); string(b) != plain {
		t.Fatal("unchanged projection differs")
	}
	q.Release()
	if h.stateOf("key-1", sessB).exists {
		t.Fatal("count created a session entry")
	}
	h.quiescent()
}

func TestCountProjectionExpiredEntryIsUnboundAndKept(t *testing.T) {
	h := newCoord(t, func(c *CoordinatorConfig) { c.Limits.TTL = time.Minute })
	bindSegment(t, h, provider.KindOpenAI)
	h.advance(2 * time.Minute)
	body, _ := countBody(t, "alias-x", "two")
	before := h.fingerprint()
	if got := h.count(h.input(sessA, "key-1", codexTarget("alias-x"), body)); got != body {
		t.Fatalf("expired entry projected state: %s", got)
	}
	if h.fingerprint() != before {
		t.Fatal("count removed or touched an expired entry")
	}
}

func TestCountProjectionLegacyAmbiguousRejected(t *testing.T) {
	h := newCoord(t)
	bindSegment(t, h, provider.KindAnthropic)
	body := conv("claude-a", user("one"), thinkingAssistant("x", strings.Repeat("b", 64)), user("two"))
	if _, err := h.c.ProjectForCount(context.Background(), h.input(sessA, "key-1", anthropicTarget("claude-a"), body)); err != ErrLegacyThinkingProvenanceUnavailable {
		t.Fatalf("err %v", err)
	}
	h.quiescent()
}
