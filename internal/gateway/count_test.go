package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

const countPath = "/anthropic/v1/messages/count_tokens"

// TestCountDispatchReleaseOrderMatrix proves, for native/Codex and
// present/absent session, the exact count lifecycle on success, provider
// error, cancellation, and panic: snapshot, one ProjectForCount, provider
// capacity and call while the snapshot is valid, capacity release,
// CountProjection.Release, Snapshot.Release, then outer-body invalidation.
func TestCountDispatchReleaseOrderMatrix(t *testing.T) {
	type variant struct {
		name   string
		mutate func(*fakeCounter)
		panics bool
	}
	variants := []variant{
		{name: "success"},
		{name: "provider error", mutate: func(c *fakeCounter) {
			c.status = http.StatusBadGateway
			c.result = provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: http.StatusBadGateway}
		}},
		{name: "cancel", mutate: func(c *fakeCounter) {
			c.status = 0
			c.result = provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityCanceled}
		}},
		{name: "panic", mutate: func(c *fakeCounter) { c.panics = true }, panics: true},
	}
	for _, model := range []string{"claude-native", codexAlias} {
		for _, session := range []string{"", sessionID} {
			for _, v := range variants {
				x := newHarness(t)
				counter, other, name := x.nativeCount, x.codexCount, "native"
				if model == codexAlias {
					counter, other, name = x.codexCount, x.nativeCount, "codex"
				}
				if v.mutate != nil {
					v.mutate(counter)
				}
				var headers []string
				if session != "" {
					headers = []string{"X-Claude-Code-Session-Id", session}
				}
				got := x.post(countPath+"?beta=true", modelBody(model), headers...)
				label := model + "/" + session + "/" + v.name
				if (got.panicked != nil) != v.panics {
					t.Fatalf("%s: panicked=%v", label, got.panicked)
				}
				assertEvents(t, x.log.list(), "snapshot.acquire", "coordinator.project", "capacity.acquire", "count."+name,
					"capacity.release", "projection.body.invalidate", "projection.release", "snapshot.release", "body.invalidate")
				if len(counter.calls) != 1 || len(other.calls) != 0 || len(x.coordinator.inputs) != 1 {
					t.Fatalf("%s: calls=%d other=%d projections=%d", label, len(counter.calls), len(other.calls), len(x.coordinator.inputs))
				}
				in, call := x.coordinator.inputs[0], counter.calls[0]
				if in.SessionID != session || in.Target != call.target || !in.Valid() || in.Request.URL.RawQuery != "beta=true" {
					t.Fatalf("%s: input %+v call %+v", label, in, call.target)
				}
				if projected, ok := call.body.(*testBody); !ok || projected.name != "projection.body" {
					t.Fatalf("%s: counter did not receive the projection body", label)
				}
				if (model == codexAlias) != (call.selection != nil) {
					t.Fatalf("%s: selection %v", label, call.selection)
				}
				if x.log.count("observer.") != 0 || x.log.count("coordinator.prepare") != 0 || len(x.native.calls)+len(x.codex.calls) != 0 {
					t.Fatalf("%s: count touched inference: %q", label, x.log.list())
				}
			}
		}
	}
}

// TestCountDispatchUsesTheInferenceResolution proves count and inference
// select the same target and selection for the same registry snapshot.
func TestCountDispatchUsesTheInferenceResolution(t *testing.T) {
	for _, model := range []string{codexAlias, "claude-callable", "claude-other"} {
		x := newHarness(t)
		x.post("/anthropic/v1/messages", modelBody(model))
		x.post(countPath, modelBody(model))
		if len(x.coordinator.inputs) != 2 || x.coordinator.inputs[0].Target != x.coordinator.inputs[1].Target {
			t.Fatalf("%s: inference and count targets differ: %+v", model, x.coordinator.inputs)
		}
		counts := append(x.nativeCount.calls, x.codexCount.calls...)
		serves := append(x.native.calls, x.codex.calls...)
		if len(counts) != 1 || len(serves) != 1 || counts[0].target != serves[0].target ||
			(counts[0].selection == nil) != (serves[0].selection == nil) ||
			(counts[0].selection != nil && counts[0].selection.Fingerprint != serves[0].selection.Fingerprint) {
			t.Fatalf("%s: count and inference dispatch differ", model)
		}
	}
}

func TestCountDispatchProjectionErrors(t *testing.T) {
	x := newHarness(t)
	x.coordinator.projectErr = transition.ErrLegacyThinkingProvenanceUnavailable
	got := x.post(countPath, modelBody("claude-native"))
	if got.Code != http.StatusConflict {
		t.Fatalf("legacy status=%d", got.Code)
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "coordinator.project", "snapshot.release", "body.invalidate")

	x = newHarness(t)
	x.coordinator.projectErr = errors.New("boom")
	if got := x.post(countPath, modelBody(codexAlias)); got.Code != 500 || len(x.codexCount.calls) != 0 {
		t.Fatalf("generic projection error status=%d", got.Code)
	}

	x = newHarness(t)
	x.coordinator.projectErr = context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := modelBody(codexAlias)
	if got := x.do(ctx, newJSONRequest(http.MethodPost, countPath, body), body); got.Body.Len() != 0 {
		t.Fatalf("canceled projection wrote %q", got.Body.String())
	}

	x = newHarness(t)
	x.coordinator.projectErr = context.Canceled
	if got := x.post(countPath, modelBody(codexAlias)); got.Code != 500 || got.Body.Len() == 0 {
		t.Fatalf("context error on a live count: status=%d body=%q", got.Code, got.Body.String())
	}
}

// TestCountDispatchStatelessCreatesNoSessionObject proves the absent-session
// count goes through exactly one ProjectForCount with an empty session and
// never registers an observer or panic terminator.
func TestCountDispatchStatelessCreatesNoSessionObject(t *testing.T) {
	for _, model := range []string{"claude-native", codexAlias} {
		x := newHarness(t)
		if got := x.post(countPath, modelBody(model)); got.Code != 200 {
			t.Fatalf("%s: status=%d", model, got.Code)
		}
		if len(x.coordinator.inputs) != 1 || x.coordinator.inputs[0].SessionID != "" || len(x.terminators) != 0 {
			t.Fatalf("%s: inputs=%+v terminators=%d", model, x.coordinator.inputs, len(x.terminators))
		}
	}
}
