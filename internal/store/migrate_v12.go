package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
)

// Migration 12 frozen contract. These primary-owned constants are the exact
// rebuilt-table DDL, index DDL, legacy digest column orders, and closed
// preflight constraint codes. Task 6 adds the locked two-phase application
// around them and must not change any byte here.
//
// Every composite CHECK guards nullable operands with IS NOT NULL: SQLite
// accepts a CHECK that evaluates to NULL, so the spec's literal
// "subscription = account_route" alone would admit an OpenAI row whose
// subscription is NULL.
//
// The incoming_endpoint list is httpserver.CanonicalAnthropicEndpoint's
// output plus the three historical "/api/hello" paths. Before a4c2338 the
// audit log stored the raw request path, and real v1 databases hold
// Claude Code hello-preflight 401 rows under that value; current code maps
// it to "<base>/unknown". Any other pre-a4c2338 raw path still fails the
// preflight closed with a count.
//
// SQLite forbids subqueries in CHECK constraints, so the per-element closed
// diagnostic vocabulary is enforced by the Go preflight/meter layer; the table
// itself only requires a JSON array.

const (
	migration12Version = 12
	migration12Name    = "multi_provider_usage"

	// migration12DigestDomain begins every framed SHA-256 digest stream.
	migration12DigestDomain = "codex-proxy/migration12/digest/v1\x00"

	migration12UsageTable      = "usage_records_v12"
	migration12RequestLogTable = "request_log_v12"
)

// Framed digest storage-class tags.
const (
	migration12TagNull    byte = 0
	migration12TagInteger byte = 1
	migration12TagReal    byte = 2
	migration12TagText    byte = 3
	migration12TagBlob    byte = 4
)

// migration12UsageLegacyColumns is the legacy usage_records declaration order
// (request_id through status) hashed on both sides of the copy.
var migration12UsageLegacyColumns = []string{
	"request_id", "ts", "user", "device", "application", "surface", "subscription",
	"requested_model", "actual_model", "input_tokens", "output_tokens",
	"cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "ttft_ms", "status",
}

// migration12RequestLogLegacyColumns is the legacy request_log declaration
// order (request_id through upstream_endpoint, plus diagnostics, which
// versions before 8 project as '[]').
var migration12RequestLogLegacyColumns = []string{
	"request_id", "ts", "user", "device", "application", "surface", "subscription",
	"session_id", "prompt_cache_key", "cache_read_tokens", "cache_write_tokens",
	"affinity_target", "origin", "status", "error_type", "incoming_endpoint",
	"upstream_endpoint", "diagnostics",
}

// Closed preflight constraint codes. Preflight reports only table name, one of
// these codes, and a failing row count; offending values are never logged.
const (
	migration12CheckRequiredText     = "required_text"
	migration12CheckSurface          = "surface"
	migration12CheckSubscription     = "subscription"
	migration12CheckProviderRoute    = "provider_route"
	migration12CheckKindParent       = "request_kind_parent"
	migration12CheckTokenNonnegative = "token_nonnegative"
	migration12CheckTTFTNonnegative  = "ttft_nonnegative"
	migration12CheckStatusRange      = "status_range"
	migration12CheckOrigin           = "origin"
	migration12CheckIncomingEndpoint = "incoming_endpoint"
	migration12CheckUpstreamEndpoint = "upstream_endpoint"
	migration12CheckClientIdentity   = "client_identity"
	migration12CheckDiagnostics      = "diagnostics"
)

var migration12CheckCodes = []string{
	migration12CheckRequiredText, migration12CheckSurface, migration12CheckSubscription,
	migration12CheckProviderRoute, migration12CheckKindParent, migration12CheckTokenNonnegative,
	migration12CheckTTFTNonnegative, migration12CheckStatusRange, migration12CheckOrigin,
	migration12CheckIncomingEndpoint, migration12CheckUpstreamEndpoint,
	migration12CheckClientIdentity, migration12CheckDiagnostics,
}

const migration12UsageDDL = `
CREATE TABLE usage_records_v12 (
    request_id TEXT PRIMARY KEY NOT NULL CHECK (length(trim(request_id)) > 0),
    ts TEXT NOT NULL,
    user TEXT NOT NULL CHECK (length(trim(user)) > 0),
    device TEXT NOT NULL CHECK (length(trim(device)) > 0),
    application TEXT NOT NULL CHECK (length(trim(application)) > 0),
    surface TEXT NOT NULL CHECK (surface = 'anthropic'),
    subscription TEXT NULL CHECK (subscription IS NULL OR subscription IN ('pro', 'enterprise')),
    requested_model TEXT NOT NULL CHECK (length(trim(requested_model)) > 0),
    actual_model TEXT NOT NULL CHECK (length(trim(actual_model)) > 0),
    input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    reasoning_tokens INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    ttft_ms INTEGER NULL CHECK (ttft_ms IS NULL OR ttft_ms >= 0),
    status INTEGER NOT NULL CHECK (status BETWEEN 100 AND 599),
    provider TEXT NOT NULL CHECK (provider IN ('openai', 'anthropic')),
    account_route TEXT NOT NULL CHECK (account_route IN ('pro', 'enterprise', 'active-oauth')),
    request_kind TEXT NOT NULL CHECK (request_kind IN ('inference', 'handoff')),
    parent_request_id TEXT NULL,
    CHECK (
      (provider = 'openai' AND account_route IN ('pro', 'enterprise')
       AND subscription IS NOT NULL AND subscription = account_route)
      OR
      (provider = 'anthropic' AND account_route = 'active-oauth' AND subscription IS NULL)
    ),
    CHECK (
      (request_kind = 'inference' AND parent_request_id IS NULL)
      OR
      (request_kind = 'handoff' AND parent_request_id IS NOT NULL AND parent_request_id <> request_id)
    )
);
`

const migration12RequestLogDDL = `
CREATE TABLE request_log_v12 (
    request_id TEXT PRIMARY KEY NOT NULL CHECK (length(trim(request_id)) > 0),
    ts TEXT NOT NULL,
    user TEXT NULL,
    device TEXT NULL,
    application TEXT NULL,
    surface TEXT NOT NULL CHECK (surface = 'anthropic'),
    subscription TEXT NULL CHECK (subscription IS NULL OR subscription IN ('pro', 'enterprise')),
    session_id TEXT NULL,
    prompt_cache_key TEXT NULL,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    affinity_target TEXT NULL,
    origin TEXT NOT NULL CHECK (origin IN ('client', 'gateway', 'provider')),
    status INTEGER NOT NULL CHECK (status BETWEEN 100 AND 599),
    error_type TEXT NULL,
    incoming_endpoint TEXT NOT NULL CHECK (incoming_endpoint IN (
      '/anthropic/v1/messages', '/anthropic/v1/messages/count_tokens',
      '/anthropic/v1/models', '/anthropic/v1/models/{model}', '/anthropic/unknown',
      '/s/pro/anthropic/v1/messages', '/s/pro/anthropic/v1/messages/count_tokens',
      '/s/pro/anthropic/v1/models', '/s/pro/anthropic/v1/models/{model}', '/s/pro/anthropic/unknown',
      '/s/enterprise/anthropic/v1/messages', '/s/enterprise/anthropic/v1/messages/count_tokens',
      '/s/enterprise/anthropic/v1/models', '/s/enterprise/anthropic/v1/models/{model}',
      '/s/enterprise/anthropic/unknown',
      '/anthropic/api/hello', '/s/pro/anthropic/api/hello', '/s/enterprise/anthropic/api/hello'
    )),
    upstream_endpoint TEXT NULL CHECK (upstream_endpoint IS NULL OR upstream_endpoint IN (
      'https://chatgpt.com/backend-api/codex/responses',
      'https://api.anthropic.com/v1/messages',
      'https://api.anthropic.com/v1/messages/count_tokens',
      'https://api.anthropic.com/v1/models',
      'https://api.anthropic.com/v1/models/{model}'
    )),
    diagnostics TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(diagnostics) AND json_type(diagnostics) = 'array'),
    provider TEXT NULL CHECK (provider IS NULL OR provider IN ('openai', 'anthropic')),
    account_route TEXT NULL CHECK (account_route IS NULL OR account_route IN ('pro', 'enterprise', 'active-oauth')),
    request_kind TEXT NOT NULL CHECK (request_kind IN ('inference', 'handoff')),
    parent_request_id TEXT NULL,
    CHECK (
      (user IS NULL AND device IS NULL AND application IS NULL AND subscription IS NULL AND provider IS NULL)
      OR
      (user IS NOT NULL AND length(trim(user)) > 0
       AND device IS NOT NULL AND length(trim(device)) > 0
       AND application IS NOT NULL AND length(trim(application)) > 0)
    ),
    CHECK (
      (provider IS NULL AND account_route IS NULL AND subscription IS NULL)
      OR
      (provider IS NOT NULL AND account_route IS NOT NULL AND (
        (provider = 'openai' AND account_route IN ('pro', 'enterprise')
         AND subscription IS NOT NULL AND subscription = account_route)
        OR
        (provider = 'anthropic' AND account_route = 'active-oauth' AND subscription IS NULL)
      ))
    ),
    CHECK (
      (request_kind = 'inference' AND parent_request_id IS NULL)
      OR
      (request_kind = 'handoff' AND parent_request_id IS NOT NULL AND parent_request_id <> request_id)
    )
);
`

// migration12IndexDDL is recreated after the swap, in this order. The
// migration-6 request_log_ts index is intentionally not recreated:
// request_log_ts_request_id serves the same ts lookups.
var migration12IndexDDL = []string{
	`CREATE INDEX usage_records_ts_request_id
  ON usage_records(ts, request_id);`,
	`CREATE INDEX usage_records_provider_route_kind_model_ts
  ON usage_records(provider, account_route, request_kind, actual_model, ts);`,
	`CREATE INDEX usage_records_subscription_model_ts
  ON usage_records(subscription, actual_model, ts);`,
	`CREATE INDEX request_log_ts_request_id
  ON request_log(ts, request_id);`,
	`CREATE INDEX request_log_provider_route_kind_ts
  ON request_log(provider, account_route, request_kind, ts);`,
}

// ---- Locked two-phase application (Task 6) --------------------------------
//
// Startup first runs a read-only, query-only preflight connection that
// projects every legacy row into the migration-12 shape and counts failures
// per closed constraint code. Only a clean preflight may open the normal WAL
// connection. That connection takes BEGIN IMMEDIATE, rechecks the ledger and
// the projection on the locked snapshot, applies every pending migration
// through 12, verifies framed digests and row counts, swaps, recreates
// indexes, runs foreign_key_check and integrity_check, records the ledger, and
// commits. Any failure rolls back every migration applied by that startup.

// migration12Fault is a test-only hook invoked at every named phase; a
// non-nil error aborts the migration at that phase. It is nil in production.
var migration12Fault func(phase string) error

func migration12Phase(phase string) error {
	if migration12Fault != nil {
		if err := migration12Fault(phase); err != nil {
			return &Migration12Error{Phase: phase}
		}
	}
	return nil
}

// Migration12Error carries only a fixed phase name; the underlying SQLite
// text, which can quote constraint expressions, is never surfaced.
type Migration12Error struct {
	Phase string
}

func (e *Migration12Error) Error() string { return "migration 12 failed at " + e.Phase }

// Migration12PreflightError reports only table names, closed constraint codes,
// and failing row counts. Offending values are never read into Go memory.
type Migration12PreflightError struct {
	Failures []Migration12PreflightFailure
}

type Migration12PreflightFailure struct {
	Table string
	Code  string
	Count int64
}

func (e *Migration12PreflightError) Error() string {
	parts := make([]string, 0, len(e.Failures))
	for _, failure := range e.Failures {
		parts = append(parts, fmt.Sprintf("%s %s=%d", failure.Table, failure.Code, failure.Count))
	}
	return "migration 12 preflight rejected legacy rows: " + strings.Join(parts, ", ")
}

// errSchemaNewer refuses a database written by a newer binary.
var errSchemaNewer = errors.New("database schema is newer than this binary")

type migration12Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The preflight lists mirror the frozen DDL above; the differential test
// proves every predicate rejects exactly the rows the DDL rejects.
const (
	migration12IncomingEndpoints = `'/anthropic/v1/messages', '/anthropic/v1/messages/count_tokens',
'/anthropic/v1/models', '/anthropic/v1/models/{model}', '/anthropic/unknown',
'/s/pro/anthropic/v1/messages', '/s/pro/anthropic/v1/messages/count_tokens',
'/s/pro/anthropic/v1/models', '/s/pro/anthropic/v1/models/{model}', '/s/pro/anthropic/unknown',
'/s/enterprise/anthropic/v1/messages', '/s/enterprise/anthropic/v1/messages/count_tokens',
'/s/enterprise/anthropic/v1/models', '/s/enterprise/anthropic/v1/models/{model}',
'/s/enterprise/anthropic/unknown',
'/anthropic/api/hello', '/s/pro/anthropic/api/hello', '/s/enterprise/anthropic/api/hello'`
	migration12UpstreamEndpoints = `'https://chatgpt.com/backend-api/codex/responses',
'https://api.anthropic.com/v1/messages', 'https://api.anthropic.com/v1/messages/count_tokens',
'https://api.anthropic.com/v1/models', 'https://api.anthropic.com/v1/models/{model}'`
	// migration12LegacyDiagnostics is the closed vocabulary legacy rows can
	// hold: the meter's Diagnostic* constants at schema 11, plus
	// dropped_system_block (F-304), which a v1 binary with the F-304 backport
	// writes while its database stays at schema 11. Without it, one such row
	// stops gateway startup with "request_log diagnostics=1" (R2-2).
	migration12LegacyDiagnostics = `'dropped_document', 'dropped_redacted_thinking', 'dropped_cache_control',
'thinking_continuity_miss', 'unknown_response_event', 'image_unsupported', 'dropped_system_block'`
)

type migration12Check struct {
	code    string
	failing string // SQL predicate over one legacy row; true means the row fails
}

// Usage rows project to provider='openai', account_route=subscription,
// request_kind='inference', parent_request_id NULL. The backfill never
// produces a handoff row, so no legacy row can fail
// migration12CheckKindParent and neither table checks it.
var migration12UsageChecks = []migration12Check{
	{migration12CheckRequiredText, `coalesce(length(trim(request_id)) > 0 AND length(trim(user)) > 0
 AND length(trim(device)) > 0 AND length(trim(application)) > 0
 AND length(trim(requested_model)) > 0 AND length(trim(actual_model)) > 0, 0) = 0`},
	{migration12CheckSurface, `coalesce(surface = 'anthropic', 0) = 0`},
	{migration12CheckSubscription, `subscription IS NOT NULL AND subscription NOT IN ('pro', 'enterprise')`},
	{migration12CheckProviderRoute, `coalesce(subscription IN ('pro', 'enterprise'), 0) = 0`},
	{migration12CheckTokenNonnegative, `coalesce(input_tokens >= 0 AND output_tokens >= 0 AND cache_read_tokens >= 0
 AND cache_write_tokens >= 0 AND reasoning_tokens >= 0, 0) = 0`},
	{migration12CheckTTFTNonnegative, `ttft_ms IS NOT NULL AND ttft_ms < 0`},
	{migration12CheckStatusRange, `coalesce(status BETWEEN 100 AND 599, 0) = 0`},
}

// Request-log rows project to provider='openai' and account_route=subscription
// when a subscription exists, and all-null otherwise.
func migration12RequestLogChecks(hasDiagnostics bool) []migration12Check {
	checks := []migration12Check{
		{migration12CheckRequiredText, `coalesce(length(trim(request_id)) > 0, 0) = 0`},
		{migration12CheckSurface, `coalesce(surface = 'anthropic', 0) = 0`},
		{migration12CheckSubscription, `subscription IS NOT NULL AND subscription NOT IN ('pro', 'enterprise')`},
		{migration12CheckProviderRoute, `subscription IS NOT NULL AND subscription NOT IN ('pro', 'enterprise')`},
		{migration12CheckClientIdentity, `NOT ((user IS NULL AND device IS NULL AND application IS NULL AND subscription IS NULL)
 OR coalesce(length(trim(user)) > 0 AND length(trim(device)) > 0 AND length(trim(application)) > 0, 0))`},
		{migration12CheckTokenNonnegative, `coalesce(cache_read_tokens >= 0 AND cache_write_tokens >= 0, 0) = 0`},
		{migration12CheckOrigin, `coalesce(origin IN ('client', 'gateway', 'provider'), 0) = 0`},
		{migration12CheckStatusRange, `coalesce(status BETWEEN 100 AND 599, 0) = 0`},
		{migration12CheckIncomingEndpoint, `coalesce(incoming_endpoint IN (` + migration12IncomingEndpoints + `), 0) = 0`},
		{migration12CheckUpstreamEndpoint, `upstream_endpoint IS NOT NULL AND upstream_endpoint NOT IN (` + migration12UpstreamEndpoints + `)`},
	}
	if hasDiagnostics {
		checks = append(checks, migration12Check{migration12CheckDiagnostics, `CASE
 WHEN coalesce(json_valid(diagnostics), 0) = 0 THEN 1
 WHEN json_type(diagnostics) <> 'array' THEN 1
 ELSE EXISTS (SELECT 1 FROM json_each(request_log.diagnostics)
              WHERE type <> 'text' OR value NOT IN (` + migration12LegacyDiagnostics + `))
 END`})
	}
	return checks
}

// migration12Preflight counts failing legacy rows per closed code.
func migration12Preflight(ctx context.Context, q migration12Queryer) ([]Migration12PreflightFailure, error) {
	hasDiagnostics, err := migration12ColumnExists(ctx, q, "request_log", "diagnostics")
	if err != nil {
		return nil, err
	}
	var failures []Migration12PreflightFailure
	for _, table := range []struct {
		name   string
		checks []migration12Check
	}{
		{"usage_records", migration12UsageChecks},
		{"request_log", migration12RequestLogChecks(hasDiagnostics)},
	} {
		for _, check := range table.checks {
			var count int64
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM `+table.name+` WHERE `+check.failing).Scan(&count); err != nil {
				return nil, &Migration12Error{Phase: "preflight"}
			}
			if count > 0 {
				failures = append(failures, Migration12PreflightFailure{Table: table.name, Code: check.code, Count: count})
			}
		}
	}
	return failures, nil
}

func migration12ColumnExists(ctx context.Context, q migration12Queryer, table, column string) (bool, error) {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&count); err != nil {
		return false, &Migration12Error{Phase: "preflight"}
	}
	return count == 1, nil
}

// migration12Ledger returns applied versions, or nil when no ledger exists.
func migration12Ledger(ctx context.Context, q migration12Queryer) (map[int]bool, error) {
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tables); err != nil {
		return nil, fmt.Errorf("read migration ledger: %w", err)
	}
	if tables == 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read migration ledger: %w", err)
	}
	defer rows.Close()
	applied := map[int]bool{}
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("read migration ledger: %w", err)
		}
		if version > migration12Version {
			return nil, errSchemaNewer
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read migration ledger: %w", err)
	}
	return applied, nil
}

// preflightMigration12ReadOnly runs the diagnostic pass through a read-only,
// query-only connection that issues no write-capable PRAGMA. A rejection
// leaves the primary database file and any durable WAL bytes unchanged.
//
// For a WAL database whose sidecars are absent, SQLite may create an empty
// -wal and a -shm for this connection; the primary file and existing WAL bytes
// are never written, and Open re-secures sidecar modes after migrating.
func preflightMigration12ReadOnly(ctx context.Context, databasePath string) error {
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     databasePath,
		RawQuery: "mode=ro&_pragma=query_only%281%29&_pragma=busy_timeout%285000%29",
	}).String()
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return &Migration12Error{Phase: "preflight"}
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	applied, err := migration12Ledger(ctx, database)
	if err != nil {
		return err
	}
	if applied == nil || !applied[1] || applied[migration12Version] {
		return nil // fresh or empty-ledger database, or already at schema 12
	}
	failures, err := migration12Preflight(ctx, database)
	if err != nil {
		return err
	}
	if len(failures) > 0 {
		return &Migration12PreflightError{Failures: failures}
	}
	return migration12Phase("preflight")
}

// applyMigration12 rebuilds usage_records and request_log inside the caller's
// locked transaction.
func applyMigration12(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, migration12UsageDDL+migration12RequestLogDDL); err != nil {
		return &Migration12Error{Phase: "create"}
	}
	if err := migration12Phase("create"); err != nil {
		return err
	}
	usageColumns := strings.Join(migration12UsageLegacyColumns, ", ")
	logColumns := strings.Join(migration12RequestLogLegacyColumns, ", ")
	if _, err := conn.ExecContext(ctx, `
INSERT INTO usage_records_v12(`+usageColumns+`, provider, account_route, request_kind, parent_request_id)
SELECT `+usageColumns+`, 'openai', subscription, 'inference', NULL FROM usage_records;
INSERT INTO request_log_v12(`+logColumns+`, provider, account_route, request_kind, parent_request_id)
SELECT `+logColumns+`, CASE WHEN subscription IS NULL THEN NULL ELSE 'openai' END, subscription, 'inference', NULL
FROM request_log;`); err != nil {
		return &Migration12Error{Phase: "copy"}
	}
	if err := migration12Phase("copy"); err != nil {
		return err
	}
	for _, table := range []struct {
		logical, source, destination string
		columns                      []string
	}{
		{"usage_records", "usage_records", migration12UsageTable, migration12UsageLegacyColumns},
		{"request_log", "request_log", migration12RequestLogTable, migration12RequestLogLegacyColumns},
	} {
		sourceDigest, sourceRows, err := migration12TableDigest(ctx, conn, table.logical, table.source, table.columns)
		if err != nil {
			return err
		}
		destinationDigest, destinationRows, err := migration12TableDigest(ctx, conn, table.logical, table.destination, table.columns)
		if err != nil {
			return err
		}
		if sourceRows != destinationRows || sourceDigest != destinationDigest {
			return &Migration12Error{Phase: "digest"}
		}
	}
	if err := migration12Phase("digest"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
DROP TABLE usage_records;
ALTER TABLE usage_records_v12 RENAME TO usage_records;
DROP TABLE request_log;
ALTER TABLE request_log_v12 RENAME TO request_log;`); err != nil {
		return &Migration12Error{Phase: "swap"}
	}
	if err := migration12Phase("swap"); err != nil {
		return err
	}
	for _, statement := range migration12IndexDDL {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return &Migration12Error{Phase: "indexes"}
		}
	}
	if err := migration12Phase("indexes"); err != nil {
		return err
	}
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return &Migration12Error{Phase: "foreign_key_check"}
	}
	violation := rows.Next()
	closeErr := rows.Close()
	if violation || closeErr != nil {
		return &Migration12Error{Phase: "foreign_key_check"}
	}
	if err := migration12Phase("foreign_key_check"); err != nil {
		return err
	}
	var integrity string
	if err := conn.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&integrity); err != nil || integrity != "ok" {
		return &Migration12Error{Phase: "integrity_check"}
	}
	return migration12Phase("integrity_check")
}

// migration12TableDigest hashes the framed stream: domain, logical table
// name, row count, column names, then every row in request_id COLLATE
// BINARY order with each value framed by its SQLite storage class.
func migration12TableDigest(ctx context.Context, conn *sql.Conn, logical, table string, columns []string) ([32]byte, int64, error) {
	fail := func() ([32]byte, int64, error) { return [32]byte{}, 0, &Migration12Error{Phase: "digest"} }
	var count int64
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&count); err != nil {
		return fail()
	}
	hash := sha256.New()
	hash.Write([]byte(migration12DigestDomain))
	migration12Frame(hash, migration12TagText, []byte(logical))
	migration12FrameInteger(hash, count)
	for _, column := range columns {
		migration12Frame(hash, migration12TagText, []byte(column))
	}
	selected := make([]string, 0, 2*len(columns))
	for _, column := range columns {
		selected = append(selected, "typeof("+column+")", column)
	}
	rows, err := conn.QueryContext(ctx, `SELECT `+strings.Join(selected, ", ")+` FROM `+table+` ORDER BY request_id COLLATE BINARY`)
	if err != nil {
		return fail()
	}
	defer rows.Close()
	values := make([]any, 2*len(columns))
	pointers := make([]any, len(values))
	for i := range values {
		pointers[i] = &values[i]
	}
	var seen int64
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return fail()
		}
		for i := 0; i < len(values); i += 2 {
			class, _ := values[i].(string)
			if !migration12FrameValue(hash, class, values[i+1]) {
				return fail()
			}
		}
		seen++
	}
	if rows.Err() != nil || seen != count {
		return fail()
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return digest, count, nil
}

func migration12FrameValue(hash io.Writer, class string, value any) bool {
	switch class {
	case "null":
		if value != nil {
			return false
		}
		hash.Write([]byte{migration12TagNull})
	case "integer":
		v, ok := value.(int64)
		if !ok {
			return false
		}
		migration12FrameInteger(hash, v)
	case "real":
		v, ok := value.(float64)
		if !ok {
			return false
		}
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], math.Float64bits(v))
		migration12Frame(hash, migration12TagReal, raw[:])
	case "text":
		switch v := value.(type) {
		case string:
			migration12Frame(hash, migration12TagText, []byte(v))
		case []byte:
			migration12Frame(hash, migration12TagText, v)
		default:
			return false
		}
	case "blob":
		v, ok := value.([]byte)
		if !ok {
			return false
		}
		migration12Frame(hash, migration12TagBlob, v)
	default:
		return false
	}
	return true
}

func migration12FrameInteger(hash io.Writer, value int64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(value))
	migration12Frame(hash, migration12TagInteger, raw[:])
}

func migration12Frame(hash io.Writer, tag byte, payload []byte) {
	var header [9]byte
	header[0] = tag
	binary.BigEndian.PutUint64(header[1:], uint64(len(payload)))
	hash.Write(header[:])
	hash.Write(payload)
}
