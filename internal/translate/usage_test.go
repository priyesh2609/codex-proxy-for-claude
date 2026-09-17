package translate_test

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		RequestedModel: "gpt[1m]", Eligible: true, MaxInputTokens: 272000,
	})
	if result.Client.InputTokens != 999993 || result.Client.CacheReadTokens != 4 || result.Client.CacheWriteTokens != 4 {
		t.Fatalf("incorrect scaled components: %#v", result.Client)
	}
	overflow := translate.MapUsage(canonical.ProviderUsage{InputTokens: math.MaxInt64}, translate.ScaleOptions{
		RequestedModel: "gpt[1m]", Eligible: true, MaxInputTokens: 1,
	})
	if overflow.Client.InputTokens != math.MaxInt64 {
		t.Fatalf("overflow was not saturated: %d", overflow.Client.InputTokens)
	}
}

func TestMapUsageSkipsIneligibleOrUnknownScaling(t *testing.T) {
	var diagnostics atomic.Int64
	notice := translate.NewScaleDiagnostics(func() { diagnostics.Add(1) })
	for _, options := range []translate.ScaleOptions{
		{RequestedModel: "gpt", Eligible: true, MaxInputTokens: 272000, Diagnostics: notice},
		{RequestedModel: "gpt[1m]", Eligible: false, MaxInputTokens: 272000, Diagnostics: notice},
		{RequestedModel: "gpt[1m]", Eligible: true, MaxInputTokens: 0, Diagnostics: notice},
	} {
		result := translate.MapUsage(canonical.ProviderUsage{InputTokens: 5}, options)
		if result.Client.InputTokens != 5 {
			t.Fatalf("unexpected scale: %#v", result)
		}
		if options.RequestedModel == "gpt[1m]" && options.Eligible && options.MaxInputTokens == 0 {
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
		options := translate.ScaleOptions{RequestedModel: "gpt[1m]", Eligible: true, Diagnostics: notice}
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

func TestProviderTotalCacheExactSessionSubscriptionFallbackAndExpiry(t *testing.T) {
	now := time.Unix(1, 0)
	cache, err := translate.NewProviderTotalCache(time.Minute, 2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	proSession := canonical.PipelineContext{Subscription: "pro", SessionID: "s", KeyID: "k"}
	enterpriseSession := canonical.PipelineContext{Subscription: "enterprise", SessionID: "s", KeyID: "k"}
	cache.Remember(proSession, 123)
	if got := cache.Estimate(proSession, 9, translate.ScaleOptions{}); got != 123 {
		t.Fatalf("same-session total=%d", got)
	}
	if got := cache.Estimate(enterpriseSession, 9, translate.ScaleOptions{}); got != 9 {
		t.Fatalf("cross-account total leaked: %d", got)
	}
	otherKeySameSession := canonical.PipelineContext{Subscription: "pro", SessionID: "s", KeyID: "other-key"}
	if got := cache.Estimate(otherKeySameSession, 10, translate.ScaleOptions{}); got != 10 {
		t.Fatalf("cross-key total leaked: %d", got)
	}
	cache.Remember(otherKeySameSession, 222)
	if got := cache.Estimate(proSession, 11, translate.ScaleOptions{}); got != 123 {
		t.Fatalf("cross-key total corrupted original key: %d", got)
	}
	if got := cache.Estimate(otherKeySameSession, 12, translate.ScaleOptions{}); got != 222 {
		t.Fatalf("other-key total=%d", got)
	}
	if got := cache.Estimate(canonical.PipelineContext{Subscription: "pro", SessionID: "other", KeyID: "k"}, 8, translate.ScaleOptions{}); got != 8 {
		t.Fatalf("cross-session total leaked: %d", got)
	}
	proFallback := canonical.PipelineContext{Subscription: "pro", KeyID: "key-a"}
	cache.Remember(proFallback, 77)
	if got := cache.Estimate(proFallback, 4, translate.ScaleOptions{}); got != 77 {
		t.Fatalf("key fallback total=%d", got)
	}
	cache.Remember(canonical.PipelineContext{Subscription: "pro", SessionID: "third", KeyID: "key-a"}, 88)
	if got := cache.Estimate(proSession, 7, translate.ScaleOptions{}); got != 7 {
		t.Fatalf("LRU bound was not enforced: %d", got)
	}
	now = now.Add(time.Minute)
	if got := cache.Estimate(proFallback, 6, translate.ScaleOptions{}); got != 6 {
		t.Fatalf("expired total survived: %d", got)
	}
}

func TestProviderTotalCacheScalesSelectedEstimateAndIsConcurrent(t *testing.T) {
	cache, err := translate.NewProviderTotalCache(time.Minute, 1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	context := canonical.PipelineContext{Subscription: "pro", SessionID: "s", KeyID: "key"}
	cache.Remember(context, 272000)
	if got := cache.Estimate(context, 1, translate.ScaleOptions{RequestedModel: "gpt[1m]", Eligible: true, MaxInputTokens: 272000}); got != 1_000_000 {
		t.Fatalf("scaled estimate=%d", got)
	}
	var group sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		group.Add(1)
		go func(worker int) {
			defer group.Done()
			ctx := canonical.PipelineContext{Subscription: "pro", SessionID: string(rune('a' + worker)), KeyID: "key"}
			for iteration := 0; iteration < 100; iteration++ {
				cache.Remember(ctx, int64(iteration+1))
				if cache.Estimate(ctx, 1, translate.ScaleOptions{}) <= 0 {
					t.Error("zero concurrent estimate")
					return
				}
			}
		}(worker)
	}
	group.Wait()
}
