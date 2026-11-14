package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "foundation",
		sql: `
CREATE TABLE api_keys (
    id TEXT PRIMARY KEY,
    hash BLOB NOT NULL UNIQUE,
    prefix TEXT NOT NULL,
    user TEXT NOT NULL,
    device TEXT NOT NULL,
    application TEXT NOT NULL,
    label TEXT NOT NULL,
    pin_subscription TEXT NULL CHECK (pin_subscription IS NULL OR pin_subscription IN ('pro', 'enterprise')),
    created_at TEXT NOT NULL,
    revoked_at TEXT NULL
);

CREATE TABLE subscription_state (
    name TEXT PRIMARY KEY CHECK (name IN ('pro', 'enterprise')),
    onboarded INTEGER NOT NULL DEFAULT 0 CHECK (onboarded IN (0, 1)),
    auth_generation INTEGER NOT NULL DEFAULT 0,
    plan TEXT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE usage_records (
    request_id TEXT PRIMARY KEY,
    ts TEXT NOT NULL,
    user TEXT NOT NULL,
    device TEXT NOT NULL,
    application TEXT NOT NULL,
    surface TEXT NOT NULL,
    subscription TEXT NOT NULL,
    requested_model TEXT NOT NULL,
    actual_model TEXT NOT NULL,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens INTEGER NOT NULL DEFAULT 0,
    ttft_ms INTEGER NULL,
    status INTEGER NOT NULL
);

CREATE TABLE request_log (
    request_id TEXT PRIMARY KEY,
    ts TEXT NOT NULL,
    user TEXT NOT NULL,
    device TEXT NOT NULL,
    application TEXT NOT NULL,
    surface TEXT NOT NULL,
    subscription TEXT NOT NULL,
    session_id TEXT NULL,
    prompt_cache_key TEXT NULL,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    affinity_target TEXT NULL,
    origin TEXT NOT NULL,
    status INTEGER NOT NULL,
    error_type TEXT NULL,
    incoming_endpoint TEXT NOT NULL,
    upstream_endpoint TEXT NULL
);

CREATE INDEX usage_records_subscription_model_ts
    ON usage_records(subscription, actual_model, ts);
CREATE INDEX request_log_ts ON request_log(ts);
`,
	},
	{
		version: 2,
		name:    "encrypted_credentials",
		sql: `
CREATE TABLE encrypted_credentials (
    subscription TEXT PRIMARY KEY CHECK (subscription IN ('pro', 'enterprise')),
    envelope_version INTEGER NOT NULL,
    schema_version INTEGER NOT NULL,
    nonce BLOB NOT NULL,
    ciphertext BLOB NOT NULL,
    source_digest BLOB NOT NULL UNIQUE,
    account_fingerprint BLOB NOT NULL UNIQUE,
    plan TEXT NULL,
    status TEXT NOT NULL CHECK (status IN ('ok', 'needs-reauth')),
    generation INTEGER NOT NULL CHECK (generation > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 3,
		name:    "subscription_model_catalog",
		sql: `
CREATE TABLE subscription_model_catalog (
    subscription TEXT NOT NULL CHECK (subscription IN ('pro', 'enterprise')),
    model_id TEXT NOT NULL CHECK (length(trim(model_id)) > 0),
    position INTEGER NOT NULL CHECK (position >= 0),
    max_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_input_tokens >= 0),
    max_output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_output_tokens >= 0),
    max_context_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_context_tokens >= 0),
    default_reasoning_level TEXT NOT NULL DEFAULT '',
    fetched_at TEXT NOT NULL,
    PRIMARY KEY (subscription, model_id),
    UNIQUE (subscription, position)
);
CREATE INDEX subscription_model_catalog_fetched_at
    ON subscription_model_catalog(subscription, fetched_at);
`,
	},
	{
		version: 4,
		name:    "request_log_optional_identity",
		sql: `
CREATE TABLE request_log_v4 (
    request_id TEXT PRIMARY KEY,
    ts TEXT NOT NULL,
    user TEXT NULL,
    device TEXT NULL,
    application TEXT NULL,
    surface TEXT NOT NULL,
    subscription TEXT NULL CHECK (subscription IS NULL OR subscription IN ('pro', 'enterprise')),
    session_id TEXT NULL,
    prompt_cache_key TEXT NULL,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    affinity_target TEXT NULL,
    origin TEXT NOT NULL,
    status INTEGER NOT NULL,
    error_type TEXT NULL,
    incoming_endpoint TEXT NOT NULL,
    upstream_endpoint TEXT NULL,
    CHECK (
        (user IS NULL AND device IS NULL AND application IS NULL AND subscription IS NULL)
        OR
        (user IS NOT NULL AND length(trim(user)) > 0
         AND device IS NOT NULL AND length(trim(device)) > 0
         AND application IS NOT NULL AND length(trim(application)) > 0
         AND subscription IS NOT NULL)
    )
);

INSERT INTO request_log_v4(
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint
)
SELECT
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint
FROM request_log;

DROP TABLE request_log;
ALTER TABLE request_log_v4 RENAME TO request_log;
CREATE INDEX request_log_ts ON request_log(ts);
`,
	},
	{
		version: 5,
		name:    "catalog_responses_lite",
		sql: `
CREATE TABLE IF NOT EXISTS subscription_model_catalog (
    subscription TEXT NOT NULL CHECK (subscription IN ('pro', 'enterprise')),
    model_id TEXT NOT NULL CHECK (length(trim(model_id)) > 0),
    position INTEGER NOT NULL CHECK (position >= 0),
    max_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_input_tokens >= 0),
    max_output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_output_tokens >= 0),
    max_context_tokens INTEGER NOT NULL DEFAULT 0 CHECK (max_context_tokens >= 0),
    default_reasoning_level TEXT NOT NULL DEFAULT '',
    fetched_at TEXT NOT NULL,
    PRIMARY KEY (subscription, model_id),
    UNIQUE (subscription, position)
);
ALTER TABLE subscription_model_catalog
    ADD COLUMN use_responses_lite INTEGER NOT NULL DEFAULT 0 CHECK (use_responses_lite IN (0, 1));
`,
	},
	{
		version: 6,
		name:    "request_log_pre_route_identity",
		sql: `
CREATE TABLE request_log_v6 (
    request_id TEXT PRIMARY KEY,
    ts TEXT NOT NULL,
    user TEXT NULL,
    device TEXT NULL,
    application TEXT NULL,
    surface TEXT NOT NULL,
    subscription TEXT NULL CHECK (subscription IS NULL OR subscription IN ('pro', 'enterprise')),
    session_id TEXT NULL,
    prompt_cache_key TEXT NULL,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    affinity_target TEXT NULL,
    origin TEXT NOT NULL,
    status INTEGER NOT NULL,
    error_type TEXT NULL,
    incoming_endpoint TEXT NOT NULL,
    upstream_endpoint TEXT NULL,
    CHECK (
        (user IS NULL AND device IS NULL AND application IS NULL AND subscription IS NULL)
        OR
        (user IS NOT NULL AND length(trim(user)) > 0
         AND device IS NOT NULL AND length(trim(device)) > 0
         AND application IS NOT NULL AND length(trim(application)) > 0)
    )
);

INSERT INTO request_log_v6(
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint
)
SELECT
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint
FROM request_log;

DROP TABLE request_log;
ALTER TABLE request_log_v6 RENAME TO request_log;
CREATE INDEX request_log_ts ON request_log(ts);
`,
	},
	{
		version: 7,
		name:    "catalog_image_capability",
		sql: `
ALTER TABLE subscription_model_catalog
    ADD COLUMN supports_image INTEGER NOT NULL DEFAULT 0 CHECK (supports_image IN (0, 1));
`,
	},
	{
		version: 8,
		name:    "request_log_diagnostics",
		sql: `
ALTER TABLE request_log
    ADD COLUMN diagnostics TEXT NOT NULL DEFAULT '[]';
`,
	},
	{
		version: 9,
		name:    "api_key_hash_display_prefix",
		sql: `
UPDATE api_keys
SET prefix = CASE
    WHEN typeof(hash) = 'blob' AND length(hash) = 32
    THEN 'cdx_h_' || lower(hex(substr(hash, 1, 8)))
    ELSE NULL
END;
CREATE UNIQUE INDEX api_keys_prefix_unique ON api_keys(prefix);
`,
	},
	{
		version: 10,
		name:    "meter_retention_indexes",
		sql: `
CREATE INDEX usage_records_ts_request_id ON usage_records(ts, request_id);
CREATE INDEX request_log_ts_request_id ON request_log(ts, request_id);
`,
	},
	{
		version: 11,
		name:    "catalog_live_capabilities",
		sql: `
ALTER TABLE subscription_model_catalog
    ADD COLUMN display_name TEXT NOT NULL DEFAULT '';
ALTER TABLE subscription_model_catalog
    ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE subscription_model_catalog
    ADD COLUMN visibility TEXT NOT NULL DEFAULT '';
ALTER TABLE subscription_model_catalog
    ADD COLUMN supported_reasoning_efforts TEXT NOT NULL DEFAULT '[]';
ALTER TABLE subscription_model_catalog
    ADD COLUMN default_service_tier TEXT NOT NULL DEFAULT '';
ALTER TABLE subscription_model_catalog
    ADD COLUMN has_priority_service_tier INTEGER NOT NULL DEFAULT 0 CHECK (has_priority_service_tier IN (0, 1));
ALTER TABLE subscription_model_catalog
    ADD COLUMN has_fast_speed_tier INTEGER NOT NULL DEFAULT 0 CHECK (has_fast_speed_tier IN (0, 1));
ALTER TABLE subscription_model_catalog
    ADD COLUMN supports_experimental_context INTEGER NOT NULL DEFAULT 0 CHECK (supports_experimental_context IN (0, 1));
`,
	},
}

const migrationLedgerDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    applied_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);`

// migrate applies every pending migration, through 12, in one BEGIN
// IMMEDIATE transaction on a dedicated connection. A second starter waits on
// the write lock and then finds nothing pending; a concurrent writer either
// finishes before the locked recheck or waits for commit. Any failure rolls
// back every migration this startup applied.
func (s *Store) migrate(ctx context.Context) error {
	applied, err := s.initialLedger(ctx)
	if err != nil {
		return err
	}
	if migrationsComplete(applied) {
		return nil
	}
	conn, err := s.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open migration connection: %w", err)
	}
	defer conn.Close()
	// Migration 12 rewrites whole tables, which can outlast the pool's
	// 5-second busy timeout; a second starter must wait for it rather than
	// fail. The connection returns to the pool with the normal timeout.
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 300000"); err != nil {
		return fmt.Errorf("set migration lock timeout: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout = 5000") }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin migrations: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err := migration12Phase("begin"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, migrationLedgerDDL); err != nil {
		return fmt.Errorf("create migration ledger: %w", err)
	}
	applied, err = migration12Ledger(ctx, conn)
	if err != nil {
		return err
	}
	if migrationsComplete(applied) {
		return nil // another starter finished first; the deferred rollback releases the lock
	}
	if !applied[migration12Version] && applied[1] {
		failures, err := migration12Preflight(ctx, conn)
		if err != nil {
			return err
		}
		if len(failures) > 0 {
			return &Migration12PreflightError{Failures: failures}
		}
	}
	if err := migration12Phase("recheck"); err != nil {
		return err
	}
	for _, item := range migrations {
		if applied[item.version] {
			continue
		}
		if _, err := conn.ExecContext(ctx, item.sql); err != nil {
			return fmt.Errorf("apply migration %d: %w", item.version, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations(version, name) VALUES (?, ?)", item.version, item.name); err != nil {
			return fmt.Errorf("record migration %d: %w", item.version, err)
		}
		if err := migration12Phase(fmt.Sprintf("apply_%d", item.version)); err != nil {
			return err
		}
	}
	if !applied[migration12Version] {
		if err := applyMigration12(ctx, conn); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations(version, name) VALUES (?, ?)", migration12Version, migration12Name); err != nil {
			return &Migration12Error{Phase: "ledger"}
		}
		if err := migration12Phase("ledger"); err != nil {
			return err
		}
	}
	if err := migration12Phase("commit"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	committed = true
	return nil
}

// initialLedger reads the ledger on the pool's first connection. On a fresh
// database that connection's DSN journal_mode(WAL) converts the file under a
// rollback-journal write lock; when another starter converts at the same
// moment, SQLite returns SQLITE_BUSY at once rather than invoking the busy
// handler, because waiting could deadlock. Retrying opens a new connection,
// which then finds WAL already set and writes nothing.
func (s *Store) initialLedger(ctx context.Context) (map[int]bool, error) {
	delay := 10 * time.Millisecond
	deadline := time.Now().Add(5 * time.Second)
	for {
		applied, err := migration12Ledger(ctx, s.DB)
		var sqliteErr *sqlite.Error
		if err == nil || !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 5 || time.Now().After(deadline) {
			return applied, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
		delay = min(2*delay, 200*time.Millisecond)
	}
}

func migrationsComplete(applied map[int]bool) bool {
	if applied == nil {
		return false
	}
	for _, item := range migrations {
		if !applied[item.version] {
			return false
		}
	}
	return applied[migration12Version]
}
