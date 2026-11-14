package meter

import (
	"context"
	"strings"

	"codex-proxy-for-claude/internal/credentials"
)

// ProviderUsageSummaryRow is one PROVIDER/ACCOUNT_ROUTE/KIND/MODEL group.
// CacheHitRatio is the share of prompt tokens served from cache over the whole
// provider/route/kind group, repeated on each of its model rows, or zero when
// the denominator is zero. OpenAI input already includes cached tokens, so the
// denominator is sum(input) and the ratio is printed unclamped (an upstream
// report of 150 cached with input 100 shows 1.5). Anthropic input excludes
// cache reads and writes, so the denominator is
// sum(input)+sum(cache_read)+sum(cache_write): input 12, cache read 90,000,
// and cache write 800 give 90000/90812, not 7,500.
type ProviderUsageSummaryRow struct {
	Provider         Provider
	AccountRoute     AccountRoute
	RequestKind      RequestKind
	Model            string
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	CacheHitRatio    float64
}

// ProviderUsageSummary orders OpenAI Pro, OpenAI Enterprise, then Anthropic
// active OAuth; within a route inference precedes handoff, and models sort by
// raw bytes.
func (r *Recorder) ProviderUsageSummary(ctx context.Context) ([]ProviderUsageSummaryRow, error) {
	if r == nil || r.database == nil {
		return nil, ErrUsageSummaryUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := r.database.QueryContext(ctx, `
SELECT provider, account_route, request_kind, actual_model, input_tokens, output_tokens,
       cache_read_tokens, cache_write_tokens, reasoning_tokens
FROM usage_records
ORDER BY CASE account_route WHEN 'pro' THEN 0 WHEN 'enterprise' THEN 1 WHEN 'active-oauth' THEN 2 ELSE 3 END,
         CASE request_kind WHEN 'inference' THEN 0 WHEN 'handoff' THEN 1 ELSE 2 END,
         actual_model COLLATE BINARY, ts, request_id`)
	if err != nil {
		return nil, ErrUsageSummaryUnavailable
	}
	defer rows.Close()

	type groupKey struct {
		provider Provider
		route    AccountRoute
		kind     RequestKind
	}
	type groupUsage struct{ input, cacheRead, cacheWrite int64 }
	groups := make(map[groupKey]*groupUsage, 4)
	summaries := make([]ProviderUsageSummaryRow, 0)
	for rows.Next() {
		var provider, route, kind, model string
		var input, output, cacheRead, cacheWrite, reasoning int64
		if err := rows.Scan(&provider, &route, &kind, &model, &input, &output, &cacheRead, &cacheWrite, &reasoning); err != nil {
			return nil, ErrUsageSummaryUnavailable
		}
		key := groupKey{Provider(provider), AccountRoute(route), RequestKind(kind)}
		subscription := credentials.Subscription(route)
		var attributed *credentials.Subscription
		if key.provider == ProviderOpenAI {
			attributed = &subscription
		}
		if !validAttribution(key.provider, key.route, attributed) || !key.kind.Valid() || strings.TrimSpace(model) == "" ||
			input < 0 || output < 0 || cacheRead < 0 || cacheWrite < 0 || reasoning < 0 {
			return nil, ErrUsageSummaryUnavailable
		}
		if last := len(summaries) - 1; last < 0 || summaries[last].Provider != key.provider ||
			summaries[last].AccountRoute != key.route || summaries[last].RequestKind != key.kind || summaries[last].Model != model {
			summaries = append(summaries, ProviderUsageSummaryRow{Provider: key.provider, AccountRoute: key.route, RequestKind: key.kind, Model: model})
		}
		group := groups[key]
		if group == nil {
			group = &groupUsage{}
			groups[key] = group
		}
		summary := &summaries[len(summaries)-1]
		if !addNonnegative(&group.input, input) || !addNonnegative(&group.cacheRead, cacheRead) ||
			!addNonnegative(&group.cacheWrite, cacheWrite) ||
			!addNonnegative(&summary.Requests, 1) || !addNonnegative(&summary.InputTokens, input) ||
			!addNonnegative(&summary.OutputTokens, output) || !addNonnegative(&summary.CacheReadTokens, cacheRead) ||
			!addNonnegative(&summary.CacheWriteTokens, cacheWrite) || !addNonnegative(&summary.ReasoningTokens, reasoning) {
			return nil, ErrUsageSummaryOverflow
		}
	}
	if err := rows.Err(); err != nil {
		return nil, ErrUsageSummaryUnavailable
	}
	ratios := make(map[groupKey]float64, len(groups))
	for key, group := range groups {
		denominator := group.input
		if key.provider == ProviderAnthropic &&
			(!addNonnegative(&denominator, group.cacheRead) || !addNonnegative(&denominator, group.cacheWrite)) {
			return nil, ErrUsageSummaryOverflow
		}
		if denominator != 0 {
			ratios[key] = float64(group.cacheRead) / float64(denominator)
		}
	}
	for index := range summaries {
		row := &summaries[index]
		row.CacheHitRatio = ratios[groupKey{row.Provider, row.AccountRoute, row.RequestKind}]
	}
	return summaries, nil
}
