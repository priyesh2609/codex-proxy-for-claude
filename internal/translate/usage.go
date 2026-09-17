package translate

import (
	"math"
	"math/big"
	"strings"
	"sync"

	"codex-proxy-for-claude/internal/canonical"
)

type ScaleOptions struct {
	RequestedModel string
	Eligible       bool
	MaxInputTokens int64
	Diagnostics    *ScaleDiagnostics
}

// ScaleDiagnostics owns once-only scale diagnostics for one proxy runtime.
// It is deliberately not package-global so independent server and test
// instances cannot suppress one another's notices.
type ScaleDiagnostics struct {
	once   sync.Once
	notify func()
}

func NewScaleDiagnostics(notify func()) *ScaleDiagnostics {
	return &ScaleDiagnostics{notify: notify}
}

type UsageResult struct {
	Raw    canonical.ProviderUsage
	Client canonical.Usage
}

func MapUsage(raw canonical.ProviderUsage, options ScaleOptions) UsageResult {
	raw.InputTokens = clampNonnegative(raw.InputTokens)
	raw.OutputTokens = clampNonnegative(raw.OutputTokens)
	raw.CacheReadTokens = clampNonnegative(raw.CacheReadTokens)
	raw.CacheWriteTokens = clampNonnegative(raw.CacheWriteTokens)
	raw.ReasoningTokens = clampNonnegative(raw.ReasoningTokens)
	fresh := saturatingSubtract(raw.InputTokens, raw.CacheReadTokens, raw.CacheWriteTokens)
	client := canonical.Usage{
		InputTokens: fresh, OutputTokens: raw.OutputTokens,
		CacheReadTokens: raw.CacheReadTokens, CacheWriteTokens: raw.CacheWriteTokens,
		ReasoningTokens: raw.ReasoningTokens,
	}
	if strings.HasSuffix(options.RequestedModel, "[1m]") && options.Eligible {
		if options.MaxInputTokens > 0 {
			client.InputTokens = scaleMillion(client.InputTokens, options.MaxInputTokens)
			client.CacheReadTokens = scaleMillion(client.CacheReadTokens, options.MaxInputTokens)
			client.CacheWriteTokens = scaleMillion(client.CacheWriteTokens, options.MaxInputTokens)
		} else {
			notifyScaleSkipped(options)
		}
	}
	return UsageResult{Raw: raw, Client: client}
}

func notifyScaleSkipped(options ScaleOptions) {
	if options.Diagnostics != nil && options.Diagnostics.notify != nil {
		options.Diagnostics.once.Do(options.Diagnostics.notify)
	}
}

func clampNonnegative(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

func saturatingSubtract(total int64, values ...int64) int64 {
	result := new(big.Int).SetInt64(total)
	for _, value := range values {
		result.Sub(result, new(big.Int).SetInt64(value))
	}
	if result.Sign() < 0 {
		return 0
	}
	if !result.IsInt64() {
		return math.MaxInt64
	}
	return result.Int64()
}

func scaleMillion(value, denominator int64) int64 {
	if value <= 0 || denominator <= 0 {
		return 0
	}
	numerator := new(big.Int).Mul(new(big.Int).SetInt64(value), big.NewInt(1_000_000))
	numerator.Add(numerator, new(big.Int).Sub(big.NewInt(denominator), big.NewInt(1)))
	numerator.Quo(numerator, big.NewInt(denominator))
	if !numerator.IsInt64() {
		return math.MaxInt64
	}
	return numerator.Int64()
}
