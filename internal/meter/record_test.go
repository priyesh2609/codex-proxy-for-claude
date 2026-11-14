package meter

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
	"modernc.org/sqlite"
)

func openMeterStore(t *testing.T) *store.Store {
	t.Helper()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func usageRow(requestID string, subscription credentials.Subscription, model string, input, output, cacheRead, cacheWrite, reasoning int64) UsageRow {
	return UsageRow{
		RequestID:      requestID,
		User:           "user-a",
		Device:         "device-a",
		Application:    "claude-code",
		Surface:        SurfaceAnthropic,
		Subscription:   subscription,
		RequestedModel: "gpt",
		ActualModel:    model,
		ProviderUsage: canonical.ProviderUsage{
			InputTokens: input, OutputTokens: output, CacheReadTokens: cacheRead,
			CacheWriteTokens: cacheWrite, ReasoningTokens: reasoning,
		},
		Status: 200,
	}
}

func requestLogRow(requestID string, subscription credentials.Subscription) RequestLogRow {
	user, device, application := "user-a", "device-a", "claude-code"
	return RequestLogRow{
		RequestID:        requestID,
		User:             &user,
		Device:           &device,
		Application:      &application,
		Surface:          SurfaceAnthropic,
		Subscription:     &subscription,
		Origin:           OriginProvider,
		Status:           200,
		IncomingEndpoint: "/s/pro/anthropic/v1/messages",
	}
}

func TestRecorderWritesPreAuthRequestLogWithNullIdentityBeforeReturning(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	row := RequestLogRow{
		RequestID:        "pre-auth-request",
		Surface:          SurfaceAnthropic,
		Origin:           OriginGateway,
		Status:           401,
		IncomingEndpoint: "/anthropic/v1/messages",
	}
	if !recorder.RecordRequestLog(context.Background(), row) {
		t.Fatal("pre-auth request log was rejected")
	}
	var user, device, application, subscription sql.NullString
	if err := database.QueryRowContext(context.Background(), `
SELECT user, device, application, subscription FROM request_log WHERE request_id='pre-auth-request'`).Scan(
		&user, &device, &application, &subscription,
	); err != nil {
		t.Fatalf("SELECT on line after pre-auth insert: %v", err)
	}
	if user.Valid || device.Valid || application.Valid || subscription.Valid {
		t.Fatalf("pre-auth identity was not NULL: user=%#v device=%#v application=%#v subscription=%#v", user, device, application, subscription)
	}
}

func TestRecorderAllowsAuthenticatedIdentityBeforeRoutingSelectsSubscription(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	user, device, application := "u", "d", "claude-code"
	row := RequestLogRow{
		RequestID: "pre-route-authenticated", User: &user, Device: &device, Application: &application,
		Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 400,
		IncomingEndpoint: "/anthropic/v1/messages",
	}
	if !recorder.RecordRequestLog(context.Background(), row) {
		t.Fatal("authenticated pre-route request log was rejected")
	}
	var gotUser string
	var subscription sql.NullString
	if err := database.QueryRowContext(context.Background(), `SELECT user,subscription FROM request_log WHERE request_id=?`, row.RequestID).Scan(&gotUser, &subscription); err != nil {
		t.Fatal(err)
	}
	if gotUser != user || subscription.Valid {
		t.Fatalf("row user=%q subscription=%#v", gotUser, subscription)
	}
}

func TestRecorderRejectsPartialEmptyAndInvalidRequestLogIdentity(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	user, device, application := "u", "d", "a"
	blank := " "
	invalidSubscription := credentials.Subscription("other")
	cases := []RequestLogRow{
		{RequestID: "partial", User: &user, Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 401, IncomingEndpoint: "/anthropic/v1/messages"},
		{RequestID: "blank", User: &blank, Device: &device, Application: &application, Subscription: ptr(credentials.Pro), Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 401, IncomingEndpoint: "/anthropic/v1/messages"},
		{RequestID: "invalid-sub", User: &user, Device: &device, Application: &application, Subscription: &invalidSubscription, Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 401, IncomingEndpoint: "/anthropic/v1/messages"},
	}
	for _, row := range cases {
		if recorder.RecordRequestLog(context.Background(), row) {
			t.Errorf("invalid request identity %q was accepted", row.RequestID)
		}
	}
	var count int
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM request_log").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("invalid request identity inserted %d rows", count)
	}
}

func ptr[T any](value T) *T { return &value }

func TestRecorderWritesUsageAndRequestLogBeforeReturningWithRawAttribution(t *testing.T) {
	database := openMeterStore(t)
	clock := &fakeClock{now: time.Date(2026, 9, 17, 8, 9, 10, 123, time.UTC)}
	recorder := NewRecorder(database, RecorderOptions{Now: clock.Now})
	ttft := int64(321)
	usage := usageRow("req-usage", credentials.Enterprise, "gpt-5.5", 100, 11, 40, 15, 7)
	usage.User = "operator"
	usage.Device = "macbook"
	usage.Application = "claude-code"
	usage.RequestedModel = "gpt-ent"
	usage.TTFTMillis = &ttft

	if !recorder.RecordUsage(context.Background(), usage) {
		t.Fatal("RecordUsage reported failure")
	}
	var timestamp, user, device, application, surface, subscription, requestedModel, actualModel string
	var input, output, cacheRead, cacheWrite, reasoning, storedTTFT int64
	var status int
	if err := database.QueryRowContext(context.Background(), `
SELECT ts, user, device, application, surface, subscription, requested_model, actual_model,
       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, ttft_ms, status
FROM usage_records WHERE request_id = 'req-usage'`).Scan(
		&timestamp, &user, &device, &application, &surface, &subscription, &requestedModel, &actualModel,
		&input, &output, &cacheRead, &cacheWrite, &reasoning, &storedTTFT, &status,
	); err != nil {
		t.Fatalf("SELECT on line after RecordUsage: %v", err)
	}
	if timestamp != "2026-09-17T08:09:10.000000123Z" || user != "operator" || device != "macbook" || application != "claude-code" {
		t.Fatalf("usage identity/time mismatch: %q %q %q %q", timestamp, user, device, application)
	}
	if surface != "anthropic" || subscription != "enterprise" || requestedModel != "gpt-ent" || actualModel != "gpt-5.5" {
		t.Fatalf("usage attribution mismatch: %q %q %q %q", surface, subscription, requestedModel, actualModel)
	}
	if input != 100 || output != 11 || cacheRead != 40 || cacheWrite != 15 || reasoning != 7 || storedTTFT != 321 || status != 200 {
		t.Fatalf("raw provider usage mismatch: input=%d output=%d read=%d write=%d reasoning=%d ttft=%d status=%d", input, output, cacheRead, cacheWrite, reasoning, storedTTFT, status)
	}

	sessionID, cacheKey, affinity, errorType, upstream := "session-a", "cache-a", "enterprise:gpt-5.5", "rate_limit_error", "https://chatgpt.com/backend-api/codex/responses"
	logRow := requestLogRow("req-log", credentials.Enterprise)
	logRow.SessionID = &sessionID
	logRow.PromptCacheKey = &cacheKey
	logRow.CacheReadTokens = 40
	logRow.CacheWriteTokens = 15
	logRow.AffinityTarget = &affinity
	logRow.ErrorType = &errorType
	logRow.UpstreamEndpoint = &upstream
	logRow.Diagnostics = []string{DiagnosticThinkingContinuityMiss, DiagnosticDroppedDocument}
	if !recorder.RecordRequestLog(context.Background(), logRow) {
		t.Fatal("RecordRequestLog reported failure")
	}
	var gotSession, gotCache, gotAffinity, gotOrigin, gotError, gotIncoming, gotUpstream, gotDiagnostics string
	if err := database.QueryRowContext(context.Background(), `
SELECT session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens, affinity_target,
       origin, error_type, incoming_endpoint, upstream_endpoint, diagnostics
FROM request_log WHERE request_id = 'req-log'`).Scan(
		&gotSession, &gotCache, &cacheRead, &cacheWrite, &gotAffinity,
		&gotOrigin, &gotError, &gotIncoming, &gotUpstream, &gotDiagnostics,
	); err != nil {
		t.Fatalf("SELECT on line after RecordRequestLog: %v", err)
	}
	if gotSession != sessionID || gotCache != cacheKey || cacheRead != 40 || cacheWrite != 15 || gotAffinity != affinity || gotOrigin != "provider" || gotError != errorType || gotIncoming != logRow.IncomingEndpoint || gotUpstream != upstream {
		t.Fatalf("request log attribution mismatch: session=%q cache=%q read=%d write=%d affinity=%q origin=%q error=%q incoming=%q upstream=%q", gotSession, gotCache, cacheRead, cacheWrite, gotAffinity, gotOrigin, gotError, gotIncoming, gotUpstream)
	}
	if gotDiagnostics != `["dropped_document","thinking_continuity_miss"]` {
		t.Fatalf("request diagnostics = %s", gotDiagnostics)
	}
}

func TestRecorderRejectsUnknownRequestDiagnosticsWithoutPersistingThem(t *testing.T) {
	database := openMeterStore(t)
	var warnings []string
	recorder := NewRecorder(database, RecorderOptions{Warn: func(message string) { warnings = append(warnings, message) }})
	row := requestLogRow("unsafe-diagnostic", credentials.Pro)
	row.Diagnostics = []string{"attacker controlled secret"}
	if recorder.RecordRequestLog(context.Background(), row) {
		t.Fatal("unknown request diagnostic was persisted")
	}
	if !reflect.DeepEqual(warnings, []string{WarningRequestLog}) {
		t.Fatalf("warnings=%#v", warnings)
	}
	var count int
	if err := database.QueryRowContext(context.Background(), `SELECT count(*) FROM request_log`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("request logs=%d err=%v", count, err)
	}
}

func TestRecorderIsStoreScopedAndRequestIDsAreIdempotent(t *testing.T) {
	first := openMeterStore(t)
	second := openMeterStore(t)
	var duplicateWarnings []string
	firstRecorder := NewRecorder(first, RecorderOptions{Warn: func(message string) { duplicateWarnings = append(duplicateWarnings, message) }})
	secondRecorder := NewRecorder(second, RecorderOptions{})
	initialUsage := usageRow("same-id", credentials.Pro, "gpt-5.5", 10, 1, 4, 0, 0)
	initialLog := requestLogRow("same-id", credentials.Pro)

	if !firstRecorder.RecordUsage(context.Background(), initialUsage) || !firstRecorder.RecordRequestLog(context.Background(), initialLog) {
		t.Fatal("initial records failed")
	}
	duplicateUsage := usageRow("same-id", credentials.Enterprise, "different", 999, 999, 999, 999, 999)
	duplicateLog := requestLogRow("same-id", credentials.Enterprise)
	if firstRecorder.RecordUsage(context.Background(), duplicateUsage) || firstRecorder.RecordRequestLog(context.Background(), duplicateLog) {
		t.Fatal("duplicate request ID was silently reported as a successful insert")
	}
	if !reflect.DeepEqual(duplicateWarnings, []string{WarningUsageRecord, WarningRequestLog}) {
		t.Fatalf("duplicate warnings = %#v, want static safe warnings", duplicateWarnings)
	}
	for _, warning := range duplicateWarnings {
		if strings.Contains(warning, duplicateUsage.RequestID) || strings.Contains(warning, duplicateUsage.ActualModel) {
			t.Fatalf("duplicate warning %q leaked row values", warning)
		}
	}

	for table, database := range map[string]*store.Store{"usage_records": first, "request_log": first} {
		var count int
		if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s count = %d, want 1", table, count)
		}
	}
	var subscription, actualModel string
	var input int64
	if err := first.QueryRowContext(context.Background(), "SELECT subscription, actual_model, input_tokens FROM usage_records WHERE request_id = 'same-id'").Scan(&subscription, &actualModel, &input); err != nil {
		t.Fatal(err)
	}
	if subscription != "pro" || actualModel != "gpt-5.5" || input != 10 {
		t.Fatalf("duplicate replaced original row: %q %q %d", subscription, actualModel, input)
	}

	if !secondRecorder.RecordUsage(context.Background(), usageRow("second-only", credentials.Enterprise, "gpt-5.5", 1, 1, 0, 0, 0)) {
		t.Fatal("second-store record failed")
	}
	var firstCount, secondCount int
	_ = first.QueryRowContext(context.Background(), "SELECT count(*) FROM usage_records").Scan(&firstCount)
	_ = second.QueryRowContext(context.Background(), "SELECT count(*) FROM usage_records").Scan(&secondCount)
	if firstCount != 1 || secondCount != 1 {
		t.Fatalf("store-scoped counts = first:%d second:%d, want 1/1", firstCount, secondCount)
	}
}

func TestRecorderRejectsInvalidValuesAndPersistsMaxInt64Exactly(t *testing.T) {
	database := openMeterStore(t)
	var warnings []string
	recorder := NewRecorder(database, RecorderOptions{Warn: func(message string) { warnings = append(warnings, message) }})

	invalidUsage := usageRow("do-not-log-this-id", credentials.Pro, "do-not-log-this-model", -1, 0, 0, 0, 0)
	if recorder.RecordUsage(context.Background(), invalidUsage) {
		t.Fatal("negative provider usage was accepted")
	}
	invalidLog := requestLogRow("do-not-log-this-log-id", credentials.Pro)
	invalidLog.CacheReadTokens = -1
	if recorder.RecordRequestLog(context.Background(), invalidLog) {
		t.Fatal("negative log cache usage was accepted")
	}
	if len(warnings) != 2 || warnings[0] != WarningUsageRecord || warnings[1] != WarningRequestLog {
		t.Fatalf("warnings = %#v, want static sanitized warnings", warnings)
	}
	for _, warning := range warnings {
		for _, rowValue := range []string{invalidUsage.RequestID, invalidUsage.ActualModel, invalidLog.RequestID, *invalidLog.User} {
			if strings.Contains(warning, rowValue) {
				t.Fatalf("warning %q leaked row value %q", warning, rowValue)
			}
		}
	}

	maximum := usageRow("maximum", credentials.Pro, "gpt-max", math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64)
	if !recorder.RecordUsage(context.Background(), maximum) {
		t.Fatal("maximum representable provider usage was rejected")
	}
	var input, output, read, write, reasoning int64
	if err := database.QueryRowContext(context.Background(), `
SELECT input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens
FROM usage_records WHERE request_id = 'maximum'`).Scan(&input, &output, &read, &write, &reasoning); err != nil {
		t.Fatal(err)
	}
	if input != math.MaxInt64 || output != math.MaxInt64 || read != math.MaxInt64 || write != math.MaxInt64 || reasoning != math.MaxInt64 {
		t.Fatalf("maximum values changed: %d %d %d %d %d", input, output, read, write, reasoning)
	}

	if !recorder.RecordUsage(context.Background(), usageRow("overflow", credentials.Pro, "gpt-other", 1, 0, 0, 0, 0)) {
		t.Fatal("overflow fixture insert failed")
	}
	if _, err := recorder.UsageSummary(context.Background()); !errors.Is(err, ErrUsageSummaryOverflow) {
		t.Fatalf("UsageSummary error = %v, want ErrUsageSummaryOverflow", err)
	}
}

func TestRecorderClosedStoreWarnsWithoutPanicOrRowValues(t *testing.T) {
	database := openMeterStore(t)
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	recorder := NewRecorder(database, RecorderOptions{Warn: func(message string) { warnings = append(warnings, message) }})
	if recorder.RecordUsage(context.Background(), usageRow("closed-usage", credentials.Pro, "closed-model", 1, 1, 0, 0, 0)) {
		t.Fatal("usage write against closed database succeeded")
	}
	if recorder.RecordRequestLog(context.Background(), requestLogRow("closed-log", credentials.Pro)) {
		t.Fatal("request log write against closed database succeeded")
	}
	if !reflect.DeepEqual(warnings, []string{WarningUsageRecord, WarningRequestLog}) {
		t.Fatalf("closed-store warnings = %#v", warnings)
	}

	panicking := NewRecorder(nil, RecorderOptions{Warn: func(string) { panic("logger unavailable") }})
	if panicking.RecordUsage(context.Background(), usageRow("panic", credentials.Pro, "panic", 1, 0, 0, 0, 0)) {
		t.Fatal("nil-store write succeeded")
	}
}

func TestRecorderConcurrentWritesAreComplete(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	const count = 120
	start := make(chan struct{})
	results := make(chan bool, count*2)
	var wait sync.WaitGroup
	for index := range count {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			requestID := "concurrent-" + string(rune(index+1000))
			results <- recorder.RecordUsage(context.Background(), usageRow(requestID, credentials.Pro, "gpt-5.5", int64(index), 1, 0, 0, 0))
			results <- recorder.RecordRequestLog(context.Background(), requestLogRow(requestID, credentials.Pro))
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	for ok := range results {
		if !ok {
			t.Fatal("concurrent write reported failure")
		}
	}
	for _, table := range []string{"usage_records", "request_log"} {
		var got int
		if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != count {
			t.Fatalf("%s concurrent rows = %d, want %d", table, got, count)
		}
	}
}

func TestUsageSummaryGroupsDeterministicallyBySubscriptionAndActualModel(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	rows := []UsageRow{
		usageRow("p-z", credentials.Pro, "z-model", 0, 3, 0, 1, 1),
		usageRow("e-a", credentials.Enterprise, "a-model", 20, 2, 2, 0, 0),
		usageRow("p-a-1", credentials.Pro, "a-model", 10, 1, 5, 2, 1),
		usageRow("p-a-2", credentials.Pro, "a-model", 30, 4, 15, 3, 2),
	}
	for _, row := range rows {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("record %q failed", row.RequestID)
		}
	}

	got, err := recorder.UsageSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []UsageSummary{
		{Subscription: credentials.Pro, ActualModel: "a-model", Requests: 2, InputTokens: 40, OutputTokens: 5, CacheReadTokens: 20, CacheWriteTokens: 5, ReasoningTokens: 3, CacheHitRatio: 0.5},
		{Subscription: credentials.Pro, ActualModel: "z-model", Requests: 1, InputTokens: 0, OutputTokens: 3, CacheReadTokens: 0, CacheWriteTokens: 1, ReasoningTokens: 1, CacheHitRatio: 0.5},
		{Subscription: credentials.Enterprise, ActualModel: "a-model", Requests: 1, InputTokens: 20, OutputTokens: 2, CacheReadTokens: 2, CacheWriteTokens: 0, ReasoningTokens: 0, CacheHitRatio: 0.1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UsageSummary = %#v, want %#v", got, want)
	}
}

func TestUsageSummaryRepeatsHigherAuthoritySubscriptionHitRatioAcrossModels(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	rows := []UsageRow{
		usageRow("pro-small", credentials.Pro, "a-model", 10, 1, 10, 0, 0),
		usageRow("pro-large", credentials.Pro, "b-model", 100, 1, 0, 0, 0),
		usageRow("enterprise-zero", credentials.Enterprise, "zero-model", 0, 1, 0, 0, 0),
	}
	for _, row := range rows {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("record %q failed", row.RequestID)
		}
	}

	got, err := recorder.UsageSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("summary groups = %d, want 3", len(got))
	}
	const proRatio = 0.09090909090909091 // 10 cache-read / 110 input across Pro.
	if got[0].Subscription != credentials.Pro || got[0].ActualModel != "a-model" || got[0].CacheHitRatio != proRatio {
		t.Fatalf("first Pro model ratio = %#v, want %v", got[0], proRatio)
	}
	if got[1].Subscription != credentials.Pro || got[1].ActualModel != "b-model" || got[1].CacheHitRatio != proRatio {
		t.Fatalf("second Pro model ratio = %#v, want %v", got[1], proRatio)
	}
	if got[2].Subscription != credentials.Enterprise || got[2].CacheHitRatio != 0 {
		t.Fatalf("zero-denominator Enterprise ratio = %#v, want 0", got[2])
	}
}

func TestPruneUsesInjectedClockAndTouchesOnlyMeterTables(t *testing.T) {
	database := openMeterStore(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	recorder := NewRecorder(database, RecorderOptions{Now: func() time.Time { return now }})
	seedOtherTables(t, database, now)
	insertDatedUsage(t, database, "usage-old", now.Add(-2*time.Hour))
	insertDatedUsage(t, database, "usage-cutoff", now.Add(-time.Hour))
	insertDatedUsage(t, database, "usage-fraction-new", now.Add(-time.Hour+100*time.Millisecond))
	insertDatedUsage(t, database, "usage-new", now.Add(-time.Minute))
	insertDatedLog(t, database, "log-old", now.Add(-2*time.Hour))
	insertDatedLog(t, database, "log-cutoff", now.Add(-30*time.Minute))
	insertDatedLog(t, database, "log-fraction-new", now.Add(-30*time.Minute+100*time.Millisecond))
	insertDatedLog(t, database, "log-new", now.Add(-time.Minute))

	otherTables := []string{"api_keys", "subscription_state", "encrypted_credentials", "subscription_model_catalog", "schema_migrations"}
	before := tableCounts(t, database, otherTables)
	result, err := recorder.Prune(ctx, Retention{Usage: time.Hour, RequestLog: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if result.UsageRecords != 1 || result.RequestLogs != 1 {
		t.Fatalf("prune result = %#v, want 1/1", result)
	}
	if after := tableCounts(t, database, otherTables); !reflect.DeepEqual(after, before) {
		t.Fatalf("non-meter table counts changed: before=%v after=%v", before, after)
	}
	assertRequestIDs(t, database, "usage_records", []string{"usage-cutoff", "usage-fraction-new", "usage-new"})
	assertRequestIDs(t, database, "request_log", []string{"log-cutoff", "log-fraction-new", "log-new"})

	if _, err := recorder.Prune(ctx, Retention{Usage: -time.Second}); !errors.Is(err, ErrInvalidRetention) {
		t.Fatalf("negative retention error = %v, want ErrInvalidRetention", err)
	}
}

func TestPruneScansAndDeletesExpiredRowsInBoundedOrderedBatches(t *testing.T) {
	var mu sync.Mutex
	var requestLogScans []string
	database := openObservedMeterStore(t, func(query string) {
		if strings.Contains(query, "SELECT request_id, ts FROM request_log") {
			mu.Lock()
			requestLogScans = append(requestLogScans, strings.Join(strings.Fields(query), " "))
			mu.Unlock()
		}
	})
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	recorder := NewRecorder(database, RecorderOptions{Now: func() time.Time { return now }})
	const expiredRows = 257
	for index := range expiredRows {
		insertObservedDatedLog(t, database, fmt.Sprintf("expired-%04d", expiredRows-index), now.Add(-2*time.Hour))
	}
	insertObservedDatedLog(t, database, "live-middle", now.Add(-time.Minute))

	result, err := recorder.Prune(context.Background(), Retention{RequestLog: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequestLogs != expiredRows {
		t.Fatalf("deleted request logs = %d, want %d", result.RequestLogs, expiredRows)
	}
	assertRequestIDs(t, database, "request_log", []string{"live-middle"})
	mu.Lock()
	scans := append([]string(nil), requestLogScans...)
	mu.Unlock()
	if len(scans) < 2 {
		t.Fatalf("request_log scans = %d, want multiple bounded batches", len(scans))
	}
	if scans[0] != "SELECT request_id, ts FROM request_log WHERE ts < ? ORDER BY ts, request_id LIMIT ?" ||
		scans[1] != "SELECT request_id, ts FROM request_log WHERE ts < ? AND (ts > ? OR (ts = ? AND request_id > ?)) ORDER BY ts, request_id LIMIT ?" {
		t.Fatalf("request_log batch queries are not deterministic keyset scans: %q", scans[:2])
	}
}

func TestPruneCancellationBetweenBatchesPreservesCommittedProgress(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	requestLogScans := 0
	database := openObservedMeterStore(t, func(query string) {
		if !strings.Contains(query, "SELECT request_id, ts FROM request_log") {
			return
		}
		mu.Lock()
		requestLogScans++
		if requestLogScans == 2 {
			cancel()
		}
		mu.Unlock()
	})
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	recorder := NewRecorder(database, RecorderOptions{Now: func() time.Time { return now }})
	const expiredRows = 257
	for index := range pruneScanBatchSize + 1 {
		insertObservedDatedLog(t, database, fmt.Sprintf("a-live-%04d", index), now.Add(-time.Minute))
	}
	for index := range expiredRows {
		insertObservedDatedLog(t, database, fmt.Sprintf("z-expired-%04d", index), now.Add(-2*time.Hour))
	}

	result, err := recorder.Prune(ctx, Retention{RequestLog: time.Hour})
	if !errors.Is(err, ErrPruneUnavailable) {
		t.Fatalf("canceled prune error = %v, want ErrPruneUnavailable", err)
	}
	if result.RequestLogs != pruneScanBatchSize {
		t.Fatalf("canceled prune result = %#v, want one committed batch", result)
	}
	var remaining int
	if err := database.QueryRowContext(context.Background(), `SELECT count(*) FROM request_log`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	wantRemaining := pruneScanBatchSize + 1 + expiredRows - pruneScanBatchSize
	if remaining != wantRemaining {
		t.Fatalf("canceled prune retained %d rows, want %d", remaining, wantRemaining)
	}
	assertRequestIDsWithPrefixCount(t, database, "request_log", "a-live-", pruneScanBatchSize+1)
}

func TestPruneReleasesWriterBetweenReadAndDeleteBatches(t *testing.T) {
	var writer *sql.DB
	var writerErr error
	var writerAttempted bool
	database, path := openObservedMeterStoreAfterFirstRow(t, nil, func(query string) {
		if !strings.Contains(query, "SELECT request_id, ts FROM request_log") {
			return
		}
		writerAttempted = true
		_, writerErr = writer.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts) VALUES ('concurrent-live', '2026-09-17T12:00:00Z')`)
	})
	writerDSN := (&url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=journal_mode%28WAL%29&_pragma=busy_timeout%280%29",
	}).String()
	var err error
	writer, err = sql.Open("sqlite", writerDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	insertObservedDatedLog(t, database, "expired", now.Add(-2*time.Hour))
	result, err := NewRecorder(database, RecorderOptions{Now: func() time.Time { return now }}).
		Prune(context.Background(), Retention{RequestLog: time.Hour})
	if err != nil {
		t.Fatalf("prune failed around concurrent WAL writer: %v", err)
	}
	if !writerAttempted {
		t.Fatal("concurrent writer was not attempted after the retention read snapshot")
	}
	if writerErr != nil {
		t.Fatalf("prune monopolized the WAL writer during its read batch: %v", writerErr)
	}
	if result.RequestLogs != 1 {
		t.Fatalf("deleted request logs = %d, want 1", result.RequestLogs)
	}
	assertRequestIDs(t, database, "request_log", []string{"concurrent-live"})
	if _, err := writer.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts) VALUES ('post-prune-live', '2026-09-17T12:00:00Z')`); err != nil {
		t.Fatalf("write reservation was not released after prune commit: %v", err)
	}
}

func TestMeterSchemaAndPublicRowsHaveNoSecretOrRawBodySurface(t *testing.T) {
	database := openMeterStore(t)
	rows, err := database.QueryContext(context.Background(), "PRAGMA table_info(request_log)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	forbidden := []string{"authorization", "bearer", "refresh_token", "encrypted_content", "thinking_signature", "raw_body", "request_body", "response_body"}
	for _, column := range columns {
		for _, fragment := range forbidden {
			if strings.Contains(strings.ToLower(column), fragment) {
				t.Fatalf("request_log has forbidden column %q", column)
			}
		}
	}

	for _, rowType := range []reflect.Type{reflect.TypeOf(UsageRow{}), reflect.TypeOf(RequestLogRow{})} {
		for index := 0; index < rowType.NumField(); index++ {
			field := rowType.Field(index)
			normalized := normalizeIdentifier(field.Name)
			for _, fragment := range []string{"authorization", "bearer", "refreshtoken", "secret", "encryptedcontent", "thinkingsignature", "rawbody", "requestbody", "responsebody"} {
				if strings.Contains(normalized, fragment) {
					t.Fatalf("%s exposes secret-bearing field %s", rowType.Name(), field.Name)
				}
			}
			kind := field.Type.Kind()
			if kind == reflect.Interface || kind == reflect.Map || (kind == reflect.Slice && field.Type.Elem().Kind() == reflect.Uint8) {
				t.Fatalf("%s exposes untyped or byte-bearing field %s (%s)", rowType.Name(), field.Name, field.Type)
			}
		}
	}
}

func normalizeIdentifier(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, value)
}

type observingConnector struct {
	driver.Connector
	observe       func(string)
	afterFirstRow func(string)
	once          *sync.Once
}

func (c observingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &observingConn{Conn: connection, observe: c.observe, afterFirstRow: c.afterFirstRow, once: c.once}, nil
}

type observingConn struct {
	driver.Conn
	observe       func(string)
	afterFirstRow func(string)
	once          *sync.Once
}

func (c *observingConn) QueryContext(ctx context.Context, query string, arguments []driver.NamedValue) (driver.Rows, error) {
	if c.observe != nil {
		c.observe(query)
	}
	querier, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := querier.QueryContext(ctx, query, arguments)
	if err != nil || c.afterFirstRow == nil {
		return rows, err
	}
	return &observingRows{Rows: rows, query: query, afterFirstRow: c.afterFirstRow, once: c.once}, nil
}

func (c *observingConn) ExecContext(ctx context.Context, query string, arguments []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return execer.ExecContext(ctx, query, arguments)
}

func openObservedMeterStore(t *testing.T, observe func(string)) *store.Store {
	t.Helper()
	database, _ := openObservedMeterStoreAfterFirstRow(t, observe, nil)
	return database
}

type observingRows struct {
	driver.Rows
	query         string
	afterFirstRow func(string)
	once          *sync.Once
}

func (r *observingRows) Next(values []driver.Value) error {
	err := r.Rows.Next(values)
	if err == nil {
		r.once.Do(func() { r.afterFirstRow(r.query) })
	}
	return err
}

func openObservedMeterStoreAfterFirstRow(t *testing.T, observe, afterFirstRow func(string)) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "observed.db")
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=journal_mode%28WAL%29&_pragma=busy_timeout%285000%29",
	}).String()
	connector, err := sqlite.NewConnector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	database := sql.OpenDB(observingConnector{
		Connector: connector, observe: observe, afterFirstRow: afterFirstRow, once: &sync.Once{},
	})
	database.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.ExecContext(context.Background(), `
CREATE TABLE usage_records (request_id TEXT PRIMARY KEY, ts TEXT NOT NULL);
CREATE TABLE request_log (request_id TEXT PRIMARY KEY, ts TEXT NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	return &store.Store{DB: database}, path
}

func insertObservedDatedLog(t *testing.T, database *store.Store, requestID string, timestamp time.Time) {
	t.Helper()
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts) VALUES (?, ?)`, requestID, timestamp.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func seedOtherTables(t *testing.T, database *store.Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	timestamp := now.Format(time.RFC3339Nano)
	statements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO api_keys(id, hash, prefix, user, device, application, label, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, []any{"key", []byte{1}, "cdx_test", "u", "d", "a", "l", timestamp}},
		{`INSERT INTO subscription_state(name, onboarded, auth_generation, plan, updated_at) VALUES (?, ?, ?, ?, ?)`, []any{"pro", 1, 1, "pro", timestamp}},
		{`INSERT INTO encrypted_credentials(subscription, envelope_version, schema_version, nonce, ciphertext, source_digest, account_fingerprint, plan, status, generation, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, []any{"pro", 1, 1, []byte{1}, []byte{2}, []byte{3}, []byte{4}, "pro", "ok", 1, timestamp, timestamp}},
		{`INSERT INTO subscription_model_catalog(subscription, model_id, position, fetched_at) VALUES (?, ?, ?, ?)`, []any{"pro", "gpt-5.5", 0, timestamp}},
	}
	for _, statement := range statements {
		if _, err := database.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func insertDatedUsage(t *testing.T, database *store.Store, requestID string, timestamp time.Time) {
	t.Helper()
	_, err := database.ExecContext(context.Background(), `
INSERT INTO usage_records(request_id, ts, user, device, application, surface, subscription, requested_model, actual_model, status,
    provider, account_route, request_kind)
VALUES (?, ?, 'u', 'd', 'a', 'anthropic', 'pro', 'gpt', 'gpt-5.5', 200, 'openai', 'pro', 'inference')`, requestID, timestamp.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
}

func insertDatedLog(t *testing.T, database *store.Store, requestID string, timestamp time.Time) {
	t.Helper()
	_, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts, user, device, application, surface, subscription, origin, status, incoming_endpoint,
    provider, account_route, request_kind)
VALUES (?, ?, 'u', 'd', 'a', 'anthropic', 'pro', 'gateway', 200, '/anthropic/v1/messages', 'openai', 'pro', 'inference')`, requestID, timestamp.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
}

func tableCounts(t *testing.T, database *store.Store, tables []string) map[string]int {
	t.Helper()
	counts := make(map[string]int, len(tables))
	for _, table := range tables {
		var count int
		if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		counts[table] = count
	}
	return counts
}

func assertRequestIDs(t *testing.T, database *store.Store, table string, want []string) {
	t.Helper()
	rows, err := database.QueryContext(context.Background(), "SELECT request_id FROM "+table+" ORDER BY request_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var requestID string
		if err := rows.Scan(&requestID); err != nil {
			t.Fatal(err)
		}
		got = append(got, requestID)
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s request IDs = %v, want %v", table, got, want)
	}
}

func assertRequestIDsWithPrefixCount(t *testing.T, database *store.Store, table, prefix string, want int) {
	t.Helper()
	var got int
	if err := database.QueryRowContext(
		context.Background(),
		"SELECT count(*) FROM "+table+" WHERE request_id LIKE ?",
		prefix+"%",
	).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s request IDs with prefix %q = %d, want %d", table, prefix, got, want)
	}
}

func anthropicUsage(requestID, model string, input, output, cacheRead, cacheWrite int64) UsageRow {
	row := usageRow(requestID, "", model, input, output, cacheRead, cacheWrite, 0)
	row.Provider, row.AccountRoute, row.RequestKind = ProviderAnthropic, RouteActiveOAuth, KindInference
	row.RequestedModel = model
	return row
}

func TestProviderAwareUsageMatrix(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	explicitPro := usageRow("openai-pro", credentials.Pro, "gpt-5.5", 1, 1, 0, 0, 0)
	explicitPro.Provider, explicitPro.AccountRoute, explicitPro.RequestKind = ProviderOpenAI, RoutePro, KindInference
	valid := []UsageRow{
		usageRow("legacy-enterprise", credentials.Enterprise, "gpt-5.5", 1, 1, 0, 0, 0),
		explicitPro,
		anthropicUsage("anthropic-inference", "claude-opus-4-1", 10, 2, 5, 1),
	}
	for _, row := range valid {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("valid usage %q rejected", row.RequestID)
		}
	}
	want := map[string][3]any{
		"legacy-enterprise":   {"openai", "enterprise", "enterprise"},
		"openai-pro":          {"openai", "pro", "pro"},
		"anthropic-inference": {"anthropic", "active-oauth", nil},
	}
	for id, expected := range want {
		var provider, route, kind string
		var subscription, parent sql.NullString
		if err := database.QueryRow(`SELECT provider, account_route, request_kind, subscription, parent_request_id FROM usage_records WHERE request_id = ?`, id).
			Scan(&provider, &route, &kind, &subscription, &parent); err != nil {
			t.Fatal(err)
		}
		gotSubscription := any(nil)
		if subscription.Valid {
			gotSubscription = subscription.String
		}
		if provider != expected[0] || route != expected[1] || gotSubscription != expected[2] || kind != "inference" || parent.Valid {
			t.Errorf("%s = %s/%s/%v/%s parent=%v", id, provider, route, gotSubscription, kind, parent)
		}
	}

	mismatch := explicitPro
	mismatch.RequestID, mismatch.AccountRoute = "route-mismatch", RouteEnterprise
	anthropicWithSubscription := anthropicUsage("anthropic-sub", "claude", 1, 1, 0, 0)
	anthropicWithSubscription.Subscription = credentials.Pro
	anthropicWrongRoute := anthropicUsage("anthropic-route", "claude", 1, 1, 0, 0)
	anthropicWrongRoute.AccountRoute = RoutePro
	openAIOAuth := explicitPro
	openAIOAuth.RequestID, openAIOAuth.AccountRoute = "openai-oauth", RouteActiveOAuth
	unknownProvider := explicitPro
	unknownProvider.RequestID, unknownProvider.Provider = "unknown-provider", Provider("google")
	missingKind := explicitPro
	missingKind.RequestID, missingKind.RequestKind = "missing-kind", ""
	anthropicNoProvider := anthropicUsage("anthropic-empty", "claude", 1, 1, 0, 0)
	anthropicNoProvider.Provider, anthropicNoProvider.AccountRoute, anthropicNoProvider.RequestKind = "", "", ""
	for _, row := range []UsageRow{mismatch, anthropicWithSubscription, anthropicWrongRoute, openAIOAuth, unknownProvider, missingKind, anthropicNoProvider} {
		if recorder.RecordUsage(context.Background(), row) {
			t.Errorf("invalid attribution %q accepted", row.RequestID)
		}
	}
}

func TestHandoffUsageUsesSourceAttributionAndParent(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	// A switch from native Claude to a Codex alias: the summary call is metered
	// under the committed Anthropic source binding, parented to the target
	// inference request that initiated the transition.
	handoff := anthropicUsage("handoff-1", "claude-opus-4-1", 900, 120, 0, 0)
	handoff.RequestKind, handoff.ParentRequestID = KindHandoff, ptr("target-inference-1")
	if !recorder.RecordUsage(context.Background(), handoff) {
		t.Fatal("valid handoff row rejected")
	}
	var provider, route, kind, parent string
	if err := database.QueryRow(`SELECT provider, account_route, request_kind, parent_request_id FROM usage_records WHERE request_id = 'handoff-1'`).
		Scan(&provider, &route, &kind, &parent); err != nil {
		t.Fatal(err)
	}
	if provider != "anthropic" || route != "active-oauth" || kind != "handoff" || parent != "target-inference-1" {
		t.Fatalf("handoff row = %s/%s/%s parent=%s", provider, route, kind, parent)
	}
	codexHandoff := usageRow("handoff-2", credentials.Pro, "gpt-5.5", 50, 5, 0, 0, 0)
	codexHandoff.Provider, codexHandoff.AccountRoute, codexHandoff.RequestKind = ProviderOpenAI, RoutePro, KindHandoff
	codexHandoff.ParentRequestID = ptr("target-inference-2")
	if !recorder.RecordUsage(context.Background(), codexHandoff) {
		t.Fatal("valid Codex-source handoff rejected")
	}
	for name, mutate := range map[string]func(*UsageRow){
		"no parent":        func(row *UsageRow) { row.ParentRequestID = nil },
		"blank parent":     func(row *UsageRow) { row.ParentRequestID = ptr(" ") },
		"self parent":      func(row *UsageRow) { row.ParentRequestID = ptr(row.RequestID) },
		"inference parent": func(row *UsageRow) { row.RequestKind = KindInference },
	} {
		row := anthropicUsage("bad-"+strings.ReplaceAll(name, " ", "-"), "claude", 1, 1, 0, 0)
		row.RequestKind, row.ParentRequestID = KindHandoff, ptr("target")
		mutate(&row)
		if recorder.RecordUsage(context.Background(), row) {
			t.Errorf("handoff with %s accepted", name)
		}
	}
}

func TestProviderAwareRequestLogMatrix(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	anthropic, activeOAuth := ProviderAnthropic, RouteActiveOAuth
	openAI, pro := ProviderOpenAI, RoutePro
	native := requestLogRow("native", credentials.Pro)
	native.Subscription, native.Provider, native.AccountRoute, native.RequestKind = nil, &anthropic, &activeOAuth, KindInference
	native.IncomingEndpoint = "/anthropic/v1/messages"
	upstream := "https://api.anthropic.com/v1/messages"
	native.UpstreamEndpoint = &upstream
	preRoute := requestLogRow("pre-route", credentials.Pro)
	preRoute.Subscription, preRoute.RequestKind = nil, KindInference
	handoff := native
	handoff.RequestID, handoff.RequestKind, handoff.ParentRequestID = "handoff-log", KindHandoff, ptr("native")
	for _, row := range []RequestLogRow{native, preRoute, handoff, requestLogRow("legacy", credentials.Enterprise)} {
		if !recorder.RecordRequestLog(context.Background(), row) {
			t.Fatalf("valid request log %q rejected", row.RequestID)
		}
	}
	var provider, route sql.NullString
	if err := database.QueryRow(`SELECT provider, account_route FROM request_log WHERE request_id = 'pre-route'`).Scan(&provider, &route); err != nil {
		t.Fatal(err)
	}
	if provider.Valid || route.Valid {
		t.Fatalf("pre-route row attributed: %v/%v", provider, route)
	}

	anonymousNative := RequestLogRow{
		RequestID: "anon-native", Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 401,
		IncomingEndpoint: "/anthropic/v1/messages", Provider: &anthropic, AccountRoute: &activeOAuth, RequestKind: KindInference,
	}
	providerNoRoute := native
	providerNoRoute.RequestID, providerNoRoute.AccountRoute = "provider-no-route", nil
	openAINoSubscription := preRoute
	openAINoSubscription.RequestID, openAINoSubscription.Provider, openAINoSubscription.AccountRoute = "openai-no-sub", &openAI, &pro
	subscriptionNoProvider := requestLogRow("sub-no-provider", credentials.Pro)
	subscriptionNoProvider.RequestKind = KindInference
	rawIncoming := native
	rawIncoming.RequestID, rawIncoming.IncomingEndpoint = "raw-incoming", "/anthropic/v1/models/claude-opus-4-1"
	historicalHello := native
	historicalHello.RequestID, historicalHello.IncomingEndpoint = "hello", "/s/pro/anthropic/api/hello"
	unknownUpstream := native
	unknownUpstream.RequestID, unknownUpstream.UpstreamEndpoint = "unknown-upstream", ptr("https://example.com/v1/messages")
	for _, row := range []RequestLogRow{anonymousNative, providerNoRoute, openAINoSubscription, subscriptionNoProvider, rawIncoming, historicalHello, unknownUpstream} {
		if recorder.RecordRequestLog(context.Background(), row) {
			t.Errorf("invalid request log %q accepted", row.RequestID)
		}
	}
}

func TestUsageSummaryProviderAwareOrderAndGroupRatio(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	rows := []UsageRow{
		anthropicUsage("a-1", "claude-sonnet-4-5", 100, 10, 50, 5),
		anthropicUsage("a-2", "claude-opus-4-1", 300, 30, 150, 0),
		usageRow("e-1", credentials.Enterprise, "gpt-5.5", 200, 20, 20, 0, 3),
		usageRow("p-1", credentials.Pro, "gpt-5.5-mini", 100, 1, 90, 0, 0),
		usageRow("p-2", credentials.Pro, "gpt-5.5", 300, 3, 10, 0, 1),
		usageRow("p-3", credentials.Pro, "gpt-5.5", 0, 3, 0, 0, 0),
	}
	handoff := anthropicUsage("h-1", "claude-opus-4-1", 40, 4, 0, 0)
	handoff.RequestKind, handoff.ParentRequestID = KindHandoff, ptr("p-2")
	rows = append(rows, handoff)
	for _, row := range rows {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("seed %q rejected", row.RequestID)
		}
	}
	got, err := recorder.ProviderUsageSummary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Pro inference group: input 400, cache read 100 -> 0.25 on both models.
	// Enterprise: 20/200 = 0.1. Anthropic inference: input 400, cache read
	// 200, cache write 5 -> 200/605. Anthropic handoff: 0/40 = 0.
	want := []ProviderUsageSummaryRow{
		{ProviderOpenAI, RoutePro, KindInference, "gpt-5.5", 2, 300, 6, 10, 0, 1, 0.25},
		{ProviderOpenAI, RoutePro, KindInference, "gpt-5.5-mini", 1, 100, 1, 90, 0, 0, 0.25},
		{ProviderOpenAI, RouteEnterprise, KindInference, "gpt-5.5", 1, 200, 20, 20, 0, 3, 0.1},
		{ProviderAnthropic, RouteActiveOAuth, KindInference, "claude-opus-4-1", 1, 300, 30, 150, 0, 0, 200.0 / 605},
		{ProviderAnthropic, RouteActiveOAuth, KindInference, "claude-sonnet-4-5", 1, 100, 10, 50, 5, 0, 200.0 / 605},
		{ProviderAnthropic, RouteActiveOAuth, KindHandoff, "claude-opus-4-1", 1, 40, 4, 0, 0, 0, 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("summary:\n got %+v\nwant %+v", got, want)
	}
	// The legacy Codex-only summary still serves the pre-Task-15 CLI and
	// ignores Anthropic rows rather than failing on their null subscription.
	legacy, err := recorder.UsageSummary(context.Background())
	if err != nil {
		t.Fatalf("legacy summary with Anthropic rows: %v", err)
	}
	if len(legacy) != 3 {
		t.Fatalf("legacy summary rows = %+v", legacy)
	}
}

func TestUsageSummaryProviderAwareOverflowFails(t *testing.T) {
	database := openMeterStore(t)
	recorder := NewRecorder(database, RecorderOptions{})
	for _, id := range []string{"big-1", "big-2"} {
		if !recorder.RecordUsage(context.Background(), anthropicUsage(id, "claude", math.MaxInt64, 0, 0, 0)) {
			t.Fatal("seed rejected")
		}
	}
	if _, err := recorder.ProviderUsageSummary(context.Background()); !errors.Is(err, ErrUsageSummaryOverflow) {
		t.Fatalf("overflow error = %v", err)
	}
	if rows, err := NewRecorder(database, RecorderOptions{}).ProviderUsageSummary(context.Background()); err == nil || rows != nil {
		t.Fatal("overflowing summary returned rows")
	}
	empty := NewRecorder(openMeterStore(t), RecorderOptions{})
	if rows, err := empty.ProviderUsageSummary(context.Background()); err != nil || len(rows) != 0 {
		t.Fatalf("empty summary = %v, %v", rows, err)
	}
}

func TestRetentionPrunesAnthropicAndHandoffRows(t *testing.T) {
	database := openMeterStore(t)
	clock := &fakeClock{now: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)}
	recorder := NewRecorder(database, RecorderOptions{Now: clock.Now})
	handoff := anthropicUsage("old-handoff", "claude", 1, 1, 0, 0)
	handoff.RequestKind, handoff.ParentRequestID = KindHandoff, ptr("old-target")
	for _, row := range []UsageRow{anthropicUsage("old-native", "claude", 1, 1, 0, 0), handoff} {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatal("seed rejected")
		}
	}
	clock.now = clock.now.Add(48 * time.Hour)
	if !recorder.RecordUsage(context.Background(), anthropicUsage("new-native", "claude", 1, 1, 0, 0)) {
		t.Fatal("seed rejected")
	}
	result, err := recorder.Prune(context.Background(), Retention{Usage: 24 * time.Hour})
	if err != nil || result.UsageRecords != 2 {
		t.Fatalf("prune = %+v, %v", result, err)
	}
	assertRequestIDs(t, database, "usage_records", []string{"new-native"})
}

// The schema-12 CHECKs would also reject these rows, so this exercises the
// Go-side validators directly: they must reject before any SQL runs.
func TestProviderAwareValidatorsRejectBeforeSQL(t *testing.T) {
	pro := credentials.Pro
	cases := []struct {
		name                string
		provider            Provider
		route               AccountRoute
		subscription        *credentials.Subscription
		kind                RequestKind
		parent              *string
		wantAttr, wantKinds bool
	}{
		{"openai pro", ProviderOpenAI, RoutePro, &pro, KindInference, nil, true, true},
		{"openai route mismatch", ProviderOpenAI, RouteEnterprise, &pro, KindInference, nil, false, true},
		{"openai no subscription", ProviderOpenAI, RoutePro, nil, KindInference, nil, false, true},
		{"anthropic", ProviderAnthropic, RouteActiveOAuth, nil, KindInference, nil, true, true},
		{"anthropic with subscription", ProviderAnthropic, RouteActiveOAuth, &pro, KindInference, nil, false, true},
		{"anthropic pro route", ProviderAnthropic, RoutePro, nil, KindInference, nil, false, true},
		{"unknown provider", Provider("x"), RoutePro, &pro, KindInference, nil, false, true},
		{"inference with parent", ProviderAnthropic, RouteActiveOAuth, nil, KindInference, ptr("p"), true, false},
		{"handoff", ProviderAnthropic, RouteActiveOAuth, nil, KindHandoff, ptr("p"), true, true},
		{"handoff self parent", ProviderAnthropic, RouteActiveOAuth, nil, KindHandoff, ptr("self"), true, false},
		{"handoff no parent", ProviderAnthropic, RouteActiveOAuth, nil, KindHandoff, nil, true, false},
		{"empty kind", ProviderAnthropic, RouteActiveOAuth, nil, "", nil, true, false},
	}
	for _, tc := range cases {
		if got := validAttribution(tc.provider, tc.route, tc.subscription); got != tc.wantAttr {
			t.Errorf("%s: validAttribution = %v, want %v", tc.name, got, tc.wantAttr)
		}
		if got := validKindParent(tc.kind, tc.parent, "self"); got != tc.wantKinds {
			t.Errorf("%s: validKindParent = %v, want %v", tc.name, got, tc.wantKinds)
		}
	}
	anthropic, oauth := ProviderAnthropic, RouteActiveOAuth
	anonymous := RequestLogRow{
		RequestID: "anon", Surface: SurfaceAnthropic, Origin: OriginGateway, Status: 401,
		IncomingEndpoint: "/anthropic/v1/messages", Provider: &anthropic, AccountRoute: &oauth, RequestKind: KindInference,
	}
	if validRequestLogRow(anonymous) {
		t.Error("absent identity with a provider passed Go validation")
	}
	anonymous.Provider, anonymous.AccountRoute = nil, nil
	if !validRequestLogRow(anonymous) {
		t.Error("valid anonymous pre-auth row failed Go validation")
	}
	for _, endpoint := range []string{"/s/pro/anthropic/api/hello", "/anthropic/v1/models/claude-opus-4-1", ""} {
		row := anonymous
		row.IncomingEndpoint = endpoint
		if validRequestLogRow(row) {
			t.Errorf("non-canonical incoming endpoint %q passed Go validation", endpoint)
		}
	}
	row := anonymous
	row.UpstreamEndpoint = ptr("/backend-api/codex/responses")
	if validRequestLogRow(row) {
		t.Error("non-canonical upstream endpoint passed Go validation")
	}
}

// Spec section 15.2 cache-hit ratio goldens.
func TestUsageSummaryCacheHitRatioGoldens(t *testing.T) {
	ratio := func(t *testing.T, rows ...UsageRow) (float64, error) {
		t.Helper()
		recorder := NewRecorder(openMeterStore(t), RecorderOptions{})
		for _, row := range rows {
			if !recorder.RecordUsage(context.Background(), row) {
				t.Fatalf("seed %q rejected", row.RequestID)
			}
		}
		summary, err := recorder.ProviderUsageSummary(context.Background())
		if err != nil {
			return 0, err
		}
		if len(summary) != 1 {
			t.Fatalf("summary rows = %+v", summary)
		}
		return summary[0].CacheHitRatio, nil
	}
	t.Run("anthropic worked example", func(t *testing.T) {
		got, err := ratio(t, anthropicUsage("a", "claude", 12, 1, 90000, 800))
		if err != nil || got != 90000.0/90812 {
			t.Fatalf("ratio = %v, %v; want 90000/90812", got, err)
		}
	})
	t.Run("openai group", func(t *testing.T) {
		got, err := ratio(t, usageRow("o-1", credentials.Pro, "gpt", 300, 1, 100, 0, 0), usageRow("o-2", credentials.Pro, "gpt", 100, 1, 0, 50, 0))
		if err != nil || got != 0.25 {
			t.Fatalf("ratio = %v, %v; want 100/400 (cache write not in the OpenAI denominator)", got, err)
		}
	})
	t.Run("openai unclamped above one", func(t *testing.T) {
		got, err := ratio(t, usageRow("o", credentials.Enterprise, "gpt", 100, 1, 150, 0, 0))
		if err != nil || got != 1.5 {
			t.Fatalf("ratio = %v, %v; want unclamped 1.5", got, err)
		}
	})
	t.Run("zero denominator", func(t *testing.T) {
		got, err := ratio(t, usageRow("o", credentials.Pro, "gpt", 0, 1, 5, 0, 0))
		if err != nil || got != 0 {
			t.Fatalf("ratio = %v, %v; want 0 for zero OpenAI input", got, err)
		}
		got, err = ratio(t, anthropicUsage("a", "claude", 0, 1, 0, 0))
		if err != nil || got != 0 {
			t.Fatalf("ratio = %v, %v; want 0 for an all-zero Anthropic group", got, err)
		}
	})
	t.Run("anthropic three-term denominator overflow", func(t *testing.T) {
		// Every column and per-column group sum fits. The first case
		// overflows at input + cache_read; the second only when cache_write
		// is added: (MaxInt64-10) + 5 fits, + 10 does not.
		if _, err := ratio(t, anthropicUsage("a", "claude", math.MaxInt64-10, 1, 20, 0)); !errors.Is(err, ErrUsageSummaryOverflow) {
			t.Fatalf("second-term error = %v, want overflow", err)
		}
		if _, err := ratio(t, anthropicUsage("b", "claude", math.MaxInt64-10, 1, 5, 10)); !errors.Is(err, ErrUsageSummaryOverflow) {
			t.Fatalf("third-term error = %v, want overflow", err)
		}
	})
}
