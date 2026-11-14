package meter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

const (
	WarningUsageRecord = "meter: usage record write failed"
	WarningRequestLog  = "meter: request log write failed"

	DiagnosticDroppedDocument         = "dropped_document"
	DiagnosticDroppedRedactedThinking = "dropped_redacted_thinking"
	DiagnosticDroppedCacheControl     = "dropped_cache_control"
	DiagnosticThinkingContinuityMiss  = "thinking_continuity_miss"
	DiagnosticUnknownResponseEvent    = "unknown_response_event"
	DiagnosticImageUnsupported        = "image_unsupported"
	// DiagnosticDroppedSystemBlock: a system block of an unknown type, or a
	// malformed tool_addition, was skipped (F-304). Content is never logged.
	DiagnosticDroppedSystemBlock = "dropped_system_block"
)

var (
	ErrUsageSummaryUnavailable = errors.New("usage summary unavailable")
	ErrUsageSummaryOverflow    = errors.New("usage summary overflow")
	ErrInvalidRetention        = errors.New("retention durations must be non-negative")
	ErrPruneUnavailable        = errors.New("meter retention prune unavailable")
)

type Surface string

const SurfaceAnthropic Surface = "anthropic"

type LogOrigin string

const (
	OriginClient   LogOrigin = "client"
	OriginGateway  LogOrigin = "gateway"
	OriginProvider LogOrigin = "provider"
)

// UsageRow contains only the normalized identity fields and raw provider usage
// that are permitted in usage_records.
//
// Provider, AccountRoute, RequestKind, and ParentRequestID attribute the row.
// Subscription is empty exactly when the provider is Anthropic. A legacy Codex
// caller that leaves Provider, AccountRoute, and RequestKind all empty is
// normalized to openai, route equal to Subscription, and inference; nothing
// empty is ever persisted. The Codex surface (pinned routes and the unpinned
// Codex adapter) still relies on this path, matching the migration-12
// backfill of pre-provider rows.
type UsageRow struct {
	RequestID       string
	User            string
	Device          string
	Application     string
	Surface         Surface
	Subscription    credentials.Subscription
	RequestedModel  string
	ActualModel     string
	ProviderUsage   canonical.ProviderUsage
	TTFTMillis      *int64
	Status          int
	Provider        Provider
	AccountRoute    AccountRoute
	RequestKind     RequestKind
	ParentRequestID *string
}

// RequestLogRow deliberately has no generic metadata, headers, bodies, bearer
// values, credentials, or encrypted reasoning fields.
//
// Provider and AccountRoute are nil for a failure before provider dispatch.
// A legacy Codex caller that leaves Provider, AccountRoute, and RequestKind
// all empty is normalized from Subscription (openai plus that route, or all
// null) as an inference row. The Codex surface still relies on this: a Codex
// failure after routing but before any upstream call (for example both
// subscriptions' limiters refuse) is attributed openai/<subscription> with no
// upstream endpoint, and a pinned route's pre-dispatch failure is attributed
// openai/<pin>, matching the migration-12 backfill.
type RequestLogRow struct {
	RequestID        string
	User             *string
	Device           *string
	Application      *string
	Surface          Surface
	Subscription     *credentials.Subscription
	SessionID        *string
	PromptCacheKey   *string
	CacheReadTokens  int64
	CacheWriteTokens int64
	AffinityTarget   *string
	Origin           LogOrigin
	Status           int
	ErrorType        *string
	IncomingEndpoint string
	UpstreamEndpoint *string
	Diagnostics      []string
	Provider         *Provider
	AccountRoute     *AccountRoute
	RequestKind      RequestKind
	ParentRequestID  *string
}

type RecorderOptions struct {
	Now  func() time.Time
	Warn func(string)
}

// Recorder binds awaited meter operations to exactly one Store.
type Recorder struct {
	database *store.Store
	now      func() time.Time
	warn     func(string)
}

func NewRecorder(database *store.Store, options RecorderOptions) *Recorder {
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Recorder{database: database, now: now, warn: options.Warn}
}

// RecordUsage completes its INSERT before returning. Duplicate request IDs do
// not create another row, but are reported as a static sanitized warning.
func (r *Recorder) RecordUsage(ctx context.Context, row UsageRow) bool {
	row = normalizeLegacyUsage(row)
	if r == nil || r.database == nil || !validUsageRow(row) {
		return r.recordFailure(WarningUsageRecord)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := r.database.ExecContext(ctx, `
INSERT INTO usage_records(
    request_id, ts, user, device, application, surface, subscription,
    requested_model, actual_model, input_tokens, output_tokens,
    cache_read_tokens, cache_write_tokens, reasoning_tokens, ttft_ms, status,
    provider, account_route, request_kind, parent_request_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(request_id) DO NOTHING`,
		row.RequestID, r.now().UTC().Format(time.RFC3339Nano), row.User, row.Device,
		row.Application, row.Surface, nullableSubscription(usageSubscription(row)), row.RequestedModel, row.ActualModel,
		row.ProviderUsage.InputTokens, row.ProviderUsage.OutputTokens,
		row.ProviderUsage.CacheReadTokens, row.ProviderUsage.CacheWriteTokens,
		row.ProviderUsage.ReasoningTokens, nullableInt64(row.TTFTMillis), row.Status,
		string(row.Provider), string(row.AccountRoute), string(row.RequestKind), nullableString(row.ParentRequestID),
	)
	if err != nil {
		return r.recordFailure(WarningUsageRecord)
	}
	inserted, err := result.RowsAffected()
	if err != nil || inserted != 1 {
		return r.recordFailure(WarningUsageRecord)
	}
	return true
}

// RecordRequestLog completes its INSERT before returning. Duplicate request
// IDs remain no-ops but are surfaced through the safe warning callback.
func (r *Recorder) RecordRequestLog(ctx context.Context, row RequestLogRow) bool {
	row = normalizeLegacyRequestLog(row)
	if r == nil || r.database == nil || !validRequestLogRow(row) {
		return r.recordFailure(WarningRequestLog)
	}
	diagnostics, err := encodeDiagnostics(row.Diagnostics)
	if err != nil {
		return r.recordFailure(WarningRequestLog)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := r.database.ExecContext(ctx, `
INSERT INTO request_log(
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint,
    diagnostics, provider, account_route, request_kind, parent_request_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(request_id) DO NOTHING`,
		row.RequestID, r.now().UTC().Format(time.RFC3339Nano), nullableString(row.User), nullableString(row.Device),
		nullableString(row.Application), row.Surface, nullableSubscription(row.Subscription), nullableString(row.SessionID),
		nullableString(row.PromptCacheKey), row.CacheReadTokens, row.CacheWriteTokens,
		nullableString(row.AffinityTarget), row.Origin, row.Status, nullableString(row.ErrorType),
		row.IncomingEndpoint, nullableString(row.UpstreamEndpoint), diagnostics,
		nullableProvider(row.Provider), nullableRoute(row.AccountRoute), string(row.RequestKind), nullableString(row.ParentRequestID),
	)
	if err != nil {
		return r.recordFailure(WarningRequestLog)
	}
	inserted, err := result.RowsAffected()
	if err != nil || inserted != 1 {
		return r.recordFailure(WarningRequestLog)
	}
	return true
}

func (r *Recorder) recordFailure(message string) bool {
	if r == nil || r.warn == nil {
		return false
	}
	func() {
		defer func() { _ = recover() }()
		r.warn(message)
	}()
	return false
}

func normalizeLegacyUsage(row UsageRow) UsageRow {
	if row.Provider == "" && row.AccountRoute == "" && row.RequestKind == "" && validSubscription(row.Subscription) {
		row.Provider, row.AccountRoute, row.RequestKind = ProviderOpenAI, AccountRoute(row.Subscription), KindInference
	}
	return row
}

func normalizeLegacyRequestLog(row RequestLogRow) RequestLogRow {
	if row.Provider == nil && row.AccountRoute == nil && row.RequestKind == "" {
		row.RequestKind = KindInference
		if row.Subscription != nil && validSubscription(*row.Subscription) {
			provider, route := ProviderOpenAI, AccountRoute(*row.Subscription)
			row.Provider, row.AccountRoute = &provider, &route
		}
	}
	return row
}

func usageSubscription(row UsageRow) *credentials.Subscription {
	if row.Subscription == "" {
		return nil
	}
	subscription := row.Subscription
	return &subscription
}

func validUsageRow(row UsageRow) bool {
	usage := row.ProviderUsage
	return requiredStrings(row.RequestID, row.User, row.Device, row.Application, row.RequestedModel, row.ActualModel) &&
		row.Surface == SurfaceAnthropic && validAttribution(row.Provider, row.AccountRoute, usageSubscription(row)) &&
		validKindParent(row.RequestKind, row.ParentRequestID, row.RequestID) && validStatus(row.Status) &&
		usage.InputTokens >= 0 && usage.OutputTokens >= 0 && usage.CacheReadTokens >= 0 &&
		usage.CacheWriteTokens >= 0 && usage.ReasoningTokens >= 0 &&
		(row.TTFTMillis == nil || *row.TTFTMillis >= 0)
}

func validRequestLogRow(row RequestLogRow) bool {
	identityAbsent := row.User == nil && row.Device == nil && row.Application == nil && row.Subscription == nil &&
		row.Provider == nil
	identityPresent := row.User != nil && row.Device != nil && row.Application != nil
	identityValid := identityAbsent || (identityPresent &&
		requiredStrings(*row.User, *row.Device, *row.Application) &&
		(row.Subscription == nil || validSubscription(*row.Subscription)))
	attributionValid := (row.Provider == nil && row.AccountRoute == nil && row.Subscription == nil) ||
		(row.Provider != nil && row.AccountRoute != nil && validAttribution(*row.Provider, *row.AccountRoute, row.Subscription))
	upstreamValid := row.UpstreamEndpoint == nil || canonicalUpstreamEndpoints[*row.UpstreamEndpoint]
	return requiredStrings(row.RequestID) && canonicalIncomingEndpoints[row.IncomingEndpoint] && upstreamValid &&
		identityValid && attributionValid && validKindParent(row.RequestKind, row.ParentRequestID, row.RequestID) &&
		row.Surface == SurfaceAnthropic && validOrigin(row.Origin) &&
		validStatus(row.Status) && row.CacheReadTokens >= 0 && row.CacheWriteTokens >= 0 && validDiagnostics(row.Diagnostics)
}

func nullableProvider(value *Provider) any {
	if value == nil {
		return nil
	}
	return string(*value)
}

func nullableRoute(value *AccountRoute) any {
	if value == nil {
		return nil
	}
	return string(*value)
}

func validDiagnostics(values []string) bool {
	for _, value := range values {
		switch value {
		case DiagnosticDroppedDocument, DiagnosticDroppedRedactedThinking, DiagnosticDroppedCacheControl,
			DiagnosticThinkingContinuityMiss, DiagnosticUnknownResponseEvent, DiagnosticImageUnsupported,
			DiagnosticDroppedSystemBlock:
		default:
			return false
		}
	}
	return true
}

func encodeDiagnostics(values []string) (string, error) {
	if !validDiagnostics(values) {
		return "", errors.New("invalid request diagnostics")
	}
	unique := make(map[string]struct{}, len(values))
	for _, value := range values {
		unique[value] = struct{}{}
	}
	normalized := make([]string, 0, len(unique))
	for value := range unique {
		normalized = append(normalized, value)
	}
	sort.Strings(normalized)
	if normalized == nil {
		normalized = []string{}
	}
	encoded, err := json.Marshal(normalized)
	return string(encoded), err
}

func validSubscription(subscription credentials.Subscription) bool {
	return subscription == credentials.Pro || subscription == credentials.Enterprise
}

func validOrigin(origin LogOrigin) bool {
	return origin == OriginClient || origin == OriginGateway || origin == OriginProvider
}

func validStatus(status int) bool {
	return status >= 100 && status <= 599
}

func requiredStrings(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

func nullableString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableSubscription(value *credentials.Subscription) any {
	if value == nil {
		return nil
	}
	return string(*value)
}

type UsageSummary struct {
	Subscription     credentials.Subscription
	ActualModel      string
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	CacheHitRatio    float64
}

// UsageSummary groups Codex (OpenAI) counts by subscription and actual model.
// The cache-hit ratio is the higher-authority subscription aggregate repeated
// on each model. It serves the pre-Task-15 CLI and excludes Anthropic rows,
// which have no subscription; ProviderUsageSummary covers every provider.
func (r *Recorder) UsageSummary(ctx context.Context) ([]UsageSummary, error) {
	if r == nil || r.database == nil {
		return nil, ErrUsageSummaryUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := r.database.QueryContext(ctx, `
SELECT subscription, actual_model, input_tokens, output_tokens,
       cache_read_tokens, cache_write_tokens, reasoning_tokens
FROM usage_records
WHERE provider = 'openai'
ORDER BY CASE subscription WHEN 'pro' THEN 0 WHEN 'enterprise' THEN 1 ELSE 2 END,
         subscription, actual_model, ts, request_id`)
	if err != nil {
		return nil, ErrUsageSummaryUnavailable
	}
	defer rows.Close()

	type subscriptionUsage struct {
		input     int64
		cacheRead int64
	}
	subscriptionTotals := make(map[credentials.Subscription]*subscriptionUsage, 2)
	summaries := make([]UsageSummary, 0)
	for rows.Next() {
		var subscriptionString, actualModel string
		var input, output, cacheRead, cacheWrite, reasoning int64
		if err := rows.Scan(&subscriptionString, &actualModel, &input, &output, &cacheRead, &cacheWrite, &reasoning); err != nil {
			return nil, ErrUsageSummaryUnavailable
		}
		subscription := credentials.Subscription(subscriptionString)
		if !validSubscription(subscription) || strings.TrimSpace(actualModel) == "" ||
			input < 0 || output < 0 || cacheRead < 0 || cacheWrite < 0 || reasoning < 0 {
			return nil, ErrUsageSummaryUnavailable
		}
		if len(summaries) == 0 || summaries[len(summaries)-1].Subscription != subscription || summaries[len(summaries)-1].ActualModel != actualModel {
			summaries = append(summaries, UsageSummary{Subscription: subscription, ActualModel: actualModel})
		}
		totals := subscriptionTotals[subscription]
		if totals == nil {
			totals = &subscriptionUsage{}
			subscriptionTotals[subscription] = totals
		}
		if !addNonnegative(&totals.input, input) || !addNonnegative(&totals.cacheRead, cacheRead) {
			return nil, ErrUsageSummaryOverflow
		}
		summary := &summaries[len(summaries)-1]
		if !addNonnegative(&summary.Requests, 1) ||
			!addNonnegative(&summary.InputTokens, input) ||
			!addNonnegative(&summary.OutputTokens, output) ||
			!addNonnegative(&summary.CacheReadTokens, cacheRead) ||
			!addNonnegative(&summary.CacheWriteTokens, cacheWrite) ||
			!addNonnegative(&summary.ReasoningTokens, reasoning) {
			return nil, ErrUsageSummaryOverflow
		}
	}
	if err := rows.Err(); err != nil {
		return nil, ErrUsageSummaryUnavailable
	}
	for index := range summaries {
		totals := subscriptionTotals[summaries[index].Subscription]
		if totals != nil && totals.input != 0 {
			summaries[index].CacheHitRatio = float64(totals.cacheRead) / float64(totals.input)
		}
	}
	return summaries, nil
}

func addNonnegative(total *int64, value int64) bool {
	if value < 0 || *total > math.MaxInt64-value {
		return false
	}
	*total += value
	return true
}

type Retention struct {
	Usage      time.Duration
	RequestLog time.Duration
}

type PruneResult struct {
	UsageRecords int64
	RequestLogs  int64
}

const pruneScanBatchSize = 256

// Prune deletes expired rows only from usage_records and request_log. A zero
// duration disables pruning for that table.
func (r *Recorder) Prune(ctx context.Context, retention Retention) (PruneResult, error) {
	if retention.Usage < 0 || retention.RequestLog < 0 {
		return PruneResult{}, ErrInvalidRetention
	}
	if retention.Usage == 0 && retention.RequestLog == 0 {
		return PruneResult{}, nil
	}
	if r == nil || r.database == nil {
		return PruneResult{}, ErrPruneUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	result := PruneResult{}
	now := r.now().UTC()
	if retention.Usage > 0 {
		deleted, err := pruneBefore(ctx, r.database, "usage_records", now.Add(-retention.Usage))
		result.UsageRecords += deleted
		if err != nil {
			return result, ErrPruneUnavailable
		}
	}
	if retention.RequestLog > 0 {
		deleted, err := pruneBefore(ctx, r.database, "request_log", now.Add(-retention.RequestLog))
		result.RequestLogs += deleted
		if err != nil {
			return result, ErrPruneUnavailable
		}
	}
	return result, nil
}

func pruneBefore(ctx context.Context, database *store.Store, table string, cutoff time.Time) (int64, error) {
	var firstQuery, nextQuery, deleteQuery string
	switch table {
	case "usage_records":
		firstQuery = "SELECT request_id, ts FROM usage_records WHERE ts < ? ORDER BY ts, request_id LIMIT ?"
		nextQuery = "SELECT request_id, ts FROM usage_records WHERE ts < ? AND (ts > ? OR (ts = ? AND request_id > ?)) ORDER BY ts, request_id LIMIT ?"
		deleteQuery = "DELETE FROM usage_records WHERE request_id = ?"
	case "request_log":
		firstQuery = "SELECT request_id, ts FROM request_log WHERE ts < ? ORDER BY ts, request_id LIMIT ?"
		nextQuery = "SELECT request_id, ts FROM request_log WHERE ts < ? AND (ts > ? OR (ts = ? AND request_id > ?)) ORDER BY ts, request_id LIMIT ?"
		deleteQuery = "DELETE FROM request_log WHERE request_id = ?"
	default:
		return 0, errors.New("unsupported retention table")
	}
	var deleted int64
	// RFC3339Nano strings are not lexically ordered within a second because the
	// fractional component is optional. Use the start of the following second
	// only as an indexed candidate bound, then make the exact decision in Go.
	candidateUpperBound := cutoff.Truncate(time.Second).Add(time.Second).UTC().Format(time.RFC3339)
	var cursorTimestamp, cursorRequestID string
	haveCursor := false
	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		query := firstQuery
		arguments := []any{candidateUpperBound, pruneScanBatchSize}
		if haveCursor {
			query = nextQuery
			arguments = []any{candidateUpperBound, cursorTimestamp, cursorTimestamp, cursorRequestID, pruneScanBatchSize}
		}
		rows, err := database.QueryContext(ctx, query, arguments...)
		if err != nil {
			return deleted, err
		}
		expired := make([]string, 0, pruneScanBatchSize)
		scanned := 0
		for rows.Next() {
			var requestID, timestampText string
			if err := rows.Scan(&requestID, &timestampText); err != nil {
				_ = rows.Close()
				return deleted, err
			}
			timestamp, err := time.Parse(time.RFC3339Nano, timestampText)
			if err != nil {
				_ = rows.Close()
				return deleted, err
			}
			cursorTimestamp = timestampText
			cursorRequestID = requestID
			scanned++
			if timestamp.Before(cutoff) {
				expired = append(expired, requestID)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return deleted, err
		}
		if err := rows.Close(); err != nil {
			return deleted, err
		}
		if scanned == 0 {
			return deleted, nil
		}

		if len(expired) > 0 {
			count, err := deletePruneBatch(ctx, database, deleteQuery, expired)
			if err != nil {
				return deleted, err
			}
			if count < 0 || deleted > math.MaxInt64-count {
				return deleted, errors.New("invalid retention delete count")
			}
			deleted += count
		}
		if scanned < pruneScanBatchSize {
			return deleted, nil
		}
		haveCursor = true
	}
}

func deletePruneBatch(ctx context.Context, database *store.Store, deleteQuery string, requestIDs []string) (int64, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var deleted int64
	for _, requestID := range requestIDs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		result, err := tx.ExecContext(ctx, deleteQuery, requestID)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil || count < 0 || deleted > math.MaxInt64-count {
			return 0, errors.New("invalid retention delete count")
		}
		deleted += count
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}
