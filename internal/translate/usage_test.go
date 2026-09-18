package translate_test

import (
	"math"
	"sync/atomic"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/translate"
)

func TestMapUsageDisjointMathAndReasoningSubset(t *testing.T) {
	result := translate.MapUsage(canonical.ProviderUsage{
		InputTokens: 100, OutputTokens: 10, CacheReadTokens: 40, CacheWriteTokens: 15, ReasoningTokens: 4,
	}, translate.ScaleOptions{})
	if result.Client.InputTokens != 45 || result.Client.CacheReadTokens != 40 || result.Client.CacheWriteTokens != 15 || result.Client.OutputTokens != 10 || result.Client.ReasoningTokens != 4 {
		t.Fatalf("incorrect disjoint usage: %#v", result)
	}
	if result.Raw.OutputTokens != 10 {
		t.Fatal("reasoning was double-counted into output")
	}
}

func TestMapUsageClampsNegativeAndUnderflow(t *testing.T) {
	result := translate.MapUsage(canonical.ProviderUsage{InputTokens: 5, OutputTokens: -1, CacheReadTokens: 6, CacheWriteTokens: 7, ReasoningTokens: -2}, translate.ScaleOptions{})
	if result.Client.InputTokens != 0 || result.Client.OutputTokens != 0 || result.Client.ReasoningTokens != 0 || result.Raw.OutputTokens != 0 {
		t.Fatalf("unsafe usage clamp: %#v", result)
	}
}

func TestMapUsageScalesEachInputComponentWithIntegerCeiling(t *testing.T) {
	result := translate.MapUsage(canonical.ProviderUsage{InputTokens: 272000, CacheReadTokens: 1, CacheWriteTokens: 1}, translate.ScaleOptions{
		OneMillion: true, MaxInputTokens: 272000,
	})
	if result.Client.InputTokens != 999993 || result.Client.CacheReadTokens != 4 || result.Client.CacheWriteTokens != 4 {
		t.Fatalf("incorrect scaled components: %#v", result.Client)
	}
	overflow := translate.MapUsage(canonical.ProviderUsage{InputTokens: math.MaxInt64}, translate.ScaleOptions{
		OneMillion: true, MaxInputTokens: 1,
	})
	if overflow.Client.InputTokens != math.MaxInt64 {
		t.Fatalf("overflow was not saturated: %d", overflow.Client.InputTokens)
	}
}

func TestMapUsageSkipsIneligibleOrUnknownScaling(t *testing.T) {
	var diagnostics atomic.Int64
	notice := translate.NewScaleDiagnostics(func() { diagnostics.Add(1) })
	for _, options := range []translate.ScaleOptions{
		{OneMillion: false, MaxInputTokens: 272000, Diagnostics: notice},
		{OneMillion: true, MaxInputTokens: 0, Diagnostics: notice},
	} {
		result := translate.MapUsage(canonical.ProviderUsage{InputTokens: 5}, options)
		if result.Client.InputTokens != 5 {
			t.Fatalf("unexpected scale: %#v", result)
		}
		if options.OneMillion && options.MaxInputTokens == 0 {
			_ = translate.MapUsage(canonical.ProviderUsage{InputTokens: 5}, options)
		}
	}
	if diagnostics.Load() != 1 {
		t.Fatalf("diagnostics=%d, want 1", diagnostics.Load())
	}
}

func TestScaleDiagnosticsAreIsolatedPerRuntime(t *testing.T) {
	for runtime := 0; runtime < 2; runtime++ {
		var calls atomic.Int64
		notice := translate.NewScaleDiagnostics(func() { calls.Add(1) })
		options := translate.ScaleOptions{OneMillion: true, Diagnostics: notice}
		_ = translate.MapUsage(canonical.ProviderUsage{InputTokens: 1}, options)
		_ = translate.MapUsage(canonical.ProviderUsage{InputTokens: 1}, options)
		if calls.Load() != 1 {
			t.Fatalf("runtime %d calls=%d, want 1", runtime, calls.Load())
		}
	}
}

func TestCountLocalTokensUsesO200kAndNeverReturnsZero(t *testing.T) {
	request := parseRequest(t, `{"model":"gpt","system":"x","messages":[{"role":"user","content":"hello world"}],"tools":[{"name":"tool","input_schema":{"type":"object"}}],"output_config":{"effort":"low"}}`, "s")
	count, err := translate.CountLocalTokens(request)
	if err != nil {
		t.Fatal(err)
	}
	if count <= 0 {
		t.Fatalf("token count=%d", count)
	}
	second, err := translate.CountLocalTokens(request)
	if err != nil || second != count {
		t.Fatalf("token count is not deterministic: %d %d %v", count, second, err)
	}
}

func TestCountLocalTokensUsesFrozenInstructionsInputToolsPrefixOnly(t *testing.T) {
	withoutEffort := parseRequest(t, `{"model":"gpt","system":"x","messages":[{"role":"user","content":"hello"}]}`, "s")
	withEffort := parseRequest(t, `{"model":"gpt","system":"x","messages":[{"role":"user","content":"hello"}],"output_config":{"effort":"xhigh"}}`, "s")
	a, err := translate.CountLocalTokens(withoutEffort)
	if err != nil {
		t.Fatal(err)
	}
	b, err := translate.CountLocalTokens(withEffort)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("reasoning effort entered frozen tokenizer prefix: %d != %d", a, b)
	}
}

func TestCountLocalTokensWithContextIncludesRestoredContinuity(t *testing.T) {
	store, key := newContinuity(t)
	signature, ok := store.Store("pro", []byte("a deliberately long synthetic encrypted continuity payload for token counting"), key)
	if !ok {
		t.Fatal("store failed")
	}
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"`+signature+`"}]},{"role":"user","content":"next"}]}`, "s")
	withContinuity, err := translate.CountLocalTokensWithContext(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	withoutContinuity, err := translate.CountLocalTokensWithContext(request, canonical.PipelineContext{Subscription: "enterprise", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if withContinuity <= withoutContinuity {
		t.Fatalf("restored continuity was not counted: with=%d without=%d", withContinuity, withoutContinuity)
	}
}

func TestCountLocalTokensWithDiagnosticsReportsContinuityMiss(t *testing.T) {
	store, key := newContinuity(t)
	request := parseRequest(t, `{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"missing-signature"}]},{"role":"user","content":"next"}]}`, "s")
	count, continuityMiss, err := translate.CountLocalTokensWithDiagnostics(request, canonical.PipelineContext{Subscription: "pro", SessionID: "s"}, store, key)
	if err != nil {
		t.Fatal(err)
	}
	if count < 1 || !continuityMiss {
		t.Fatalf("count=%d continuityMiss=%t", count, continuityMiss)
	}
}
