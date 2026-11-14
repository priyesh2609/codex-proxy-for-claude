package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/store"
)

func TestOpenMigratesRequiredTablesWithoutSecretLogColumns(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	for _, table := range []string{"schema_migrations", "api_keys", "usage_records", "request_log", "subscription_state", "encrypted_credentials", "subscription_model_catalog"} {
		if !tableExists(t, database, table) {
			t.Errorf("table %q was not created", table)
		}
	}
	for _, index := range []string{"usage_records_ts_request_id", "request_log_ts_request_id"} {
		var count int
		if err := database.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("retention index %q count = %d, want 1", index, count)
		}
	}

	logColumns := tableColumns(t, database, "request_log")
	for _, required := range []string{"request_id", "subscription", "session_id", "prompt_cache_key", "cache_read_tokens", "cache_write_tokens", "origin", "incoming_endpoint", "upstream_endpoint", "status", "diagnostics"} {
		if !logColumns[required] {
			t.Errorf("request_log missing column %q", required)
		}
	}
	for _, forbidden := range []string{"authorization", "bearer", "encrypted_content", "thinking_signature", "raw_body"} {
		if logColumns[forbidden] {
			t.Errorf("request_log contains forbidden column %q", forbidden)
		}
	}
}

func TestOpenAcceptsRelativeDataDirectory(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(workingDirectory, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(relative)
	if err != nil {
		t.Fatalf("Open relative data directory: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
}

func TestOpenMigratesClientKeyDisplayPrefixesFromStoredHashes(t *testing.T) {
	dir := t.TempDir()
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hashA := mustDecodeHex(t, "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	hashB := mustDecodeHex(t, "8899aabbccddeeff00112233445566778899aabbccddeeff0011223344556677")
	if _, err := database.ExecContext(context.Background(), `
DROP INDEX IF EXISTS api_keys_prefix_unique;
DELETE FROM schema_migrations WHERE version = 9;
INSERT INTO api_keys(id, hash, prefix, user, device, application, label, created_at)
VALUES
  ('key-a', ?, 'cdx_plain-a', 'u', 'd', 'a', '', '2026-09-17T00:00:00Z'),
  ('key-b', ?, 'cdx_plain-b', 'u', 'd', 'a', '', '2026-09-17T00:00:01Z');`, hashA, hashB); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	database, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	rows, err := database.QueryContext(context.Background(), `SELECT id, prefix FROM api_keys ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]string{
		"key-a": "cdx_h_0011223344556677",
		"key-b": "cdx_h_8899aabbccddeeff",
	}
	for rows.Next() {
		var id, prefix string
		if err := rows.Scan(&id, &prefix); err != nil {
			t.Fatal(err)
		}
		if prefix != want[id] {
			t.Fatalf("migrated prefix for %s = %q, want %q", id, prefix, want[id])
		}
		if strings.Contains(prefix, "plain") {
			t.Fatalf("migrated prefix retained plaintext-derived material: %q", prefix)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	var migrationCount, indexCount int
	if err := database.QueryRowContext(context.Background(), `SELECT count(*) FROM schema_migrations WHERE version = 9`).Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(context.Background(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='api_keys_prefix_unique'`).Scan(&indexCount); err != nil {
		t.Fatal(err)
	}
	if migrationCount != 1 || indexCount != 1 {
		t.Fatalf("migration/index counts = %d/%d, want 1/1", migrationCount, indexCount)
	}
	otherHash := sha256.Sum256([]byte("other-key"))
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO api_keys(id, hash, prefix, user, device, application, label, created_at)
VALUES ('duplicate-display', ?, 'cdx_h_0011223344556677', 'u', 'd', 'a', '', '2026-09-17T00:00:02Z')`, otherHash[:]); err == nil {
		t.Fatal("duplicate hash-derived display prefix bypassed uniqueness constraint")
	}
}

func TestClientKeyPrefixMigrationFailsClosedAndRollsBackOnHashPrefixCollision(t *testing.T) {
	dir := t.TempDir()
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hashA := mustDecodeHex(t, "0011223344556677000000000000000000000000000000000000000000000001")
	hashB := mustDecodeHex(t, "0011223344556677000000000000000000000000000000000000000000000002")
	if _, err := database.ExecContext(context.Background(), `
DROP INDEX IF EXISTS api_keys_prefix_unique;
DELETE FROM schema_migrations WHERE version = 9;
INSERT INTO api_keys(id, hash, prefix, user, device, application, label, created_at)
VALUES
  ('key-a', ?, 'cdx_original-a', 'u', 'd', 'a', '', '2026-09-17T00:00:00Z'),
  ('key-b', ?, 'cdx_original-b', 'u', 'd', 'a', '', '2026-09-17T00:00:01Z');`, hashA, hashB); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	database, err = store.Open(dir)
	if database != nil {
		_ = database.Close()
	}
	if err == nil {
		t.Fatal("colliding hash-derived display prefixes were accepted")
	}

	direct, err := sql.Open("sqlite", filepath.Join(dir, "codex-proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })
	var count int
	if err := direct.QueryRowContext(context.Background(), `
SELECT count(*) FROM api_keys
WHERE (id='key-a' AND prefix='cdx_original-a') OR (id='key-b' AND prefix='cdx_original-b')`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("failed migration did not roll back both original prefixes: count=%d", count)
	}
	if err := direct.QueryRowContext(context.Background(), `SELECT count(*) FROM schema_migrations WHERE version=9`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed key-prefix migration was recorded as applied")
	}
}

func TestOpenMigratesLegacyRequestLogToNullableIdentityAndPreservesRowsAndIndex(t *testing.T) {
	dir := t.TempDir()
	seedLegacyRequestLogDatabase(t, dir, "pro")
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	var user, device, application, subscription, sessionID, promptCacheKey, affinityTarget, errorType, upstreamEndpoint string
	var cacheRead, cacheWrite, status int64
	if err := database.QueryRowContext(context.Background(), `
SELECT user, device, application, subscription, session_id, prompt_cache_key,
       cache_read_tokens, cache_write_tokens, affinity_target, status, error_type, upstream_endpoint
FROM request_log WHERE request_id = 'legacy-request'`).Scan(
		&user, &device, &application, &subscription, &sessionID, &promptCacheKey,
		&cacheRead, &cacheWrite, &affinityTarget, &status, &errorType, &upstreamEndpoint,
	); err != nil {
		t.Fatalf("read preserved request_log row: %v", err)
	}
	if user != "legacy-user" || device != "legacy-device" || application != "legacy-app" || subscription != "pro" ||
		sessionID != "legacy-session" || promptCacheKey != "legacy-cache" || cacheRead != 4 || cacheWrite != 2 ||
		affinityTarget != "pro:gpt-5.5" || status != 200 || errorType != "legacy-error" ||
		upstreamEndpoint != "https://chatgpt.com/backend-api/codex/responses" {
		t.Fatalf("legacy request_log row changed during migration: user=%q device=%q application=%q subscription=%q session=%q cache=%q read=%d write=%d affinity=%q status=%d error=%q upstream=%q",
			user, device, application, subscription, sessionID, promptCacheKey, cacheRead, cacheWrite, affinityTarget, status, errorType, upstreamEndpoint)
	}

	for _, column := range []string{"user", "device", "application", "subscription"} {
		if columnNotNull(t, database, "request_log", column) {
			t.Errorf("request_log.%s remained NOT NULL", column)
		}
	}
	// Schema 12 rebuilt request_log after migration 4: the legacy
	// request_log_ts index is replaced by the migration-12 index set.
	var legacyIndex, retentionIndex, migrationCount int
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='request_log_ts'").Scan(&legacyIndex); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='request_log_ts_request_id'").Scan(&retentionIndex); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM schema_migrations WHERE version IN (4, 12)").Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if legacyIndex != 0 || retentionIndex != 1 || migrationCount != 2 {
		t.Fatalf("post-migration legacy/retention index and ledger counts = %d/%d/%d, want 0/1/2", legacyIndex, retentionIndex, migrationCount)
	}

	if _, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts, surface, origin, status, incoming_endpoint, request_kind)
VALUES ('pre-auth', '2026-09-17T00:00:00Z', 'anthropic', 'gateway', 401, '/anthropic/v1/messages', 'inference')`); err != nil {
		t.Fatalf("all-null pre-auth identity rejected: %v", err)
	}
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts, user, surface, origin, status, incoming_endpoint, request_kind)
VALUES ('partial-identity', '2026-09-17T00:00:00Z', 'u', 'anthropic', 'gateway', 401, '/anthropic/v1/messages', 'inference')`); err == nil {
		t.Fatal("partial request identity bypassed request_log constraint")
	}
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(request_id, ts, user, device, application, subscription, surface, origin, status, incoming_endpoint, request_kind)
VALUES ('invalid-subscription', '2026-09-17T00:00:00Z', 'u', 'd', 'a', 'other', 'anthropic', 'gateway', 200, '/anthropic/v1/messages', 'inference')`); err == nil {
		t.Fatal("invalid request subscription bypassed request_log constraint")
	}
}

func TestRequestLogRebuildRollsBackAtomicallyWhenLegacyDataViolatesNewConstraint(t *testing.T) {
	dir := t.TempDir()
	seedLegacyRequestLogDatabase(t, dir, "other")
	database, err := store.Open(dir)
	if database != nil {
		_ = database.Close()
	}
	if err == nil {
		t.Fatal("migration accepted an invalid legacy subscription")
	}

	direct, err := sql.Open("sqlite", filepath.Join(dir, "codex-proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })
	var subscription string
	if err := direct.QueryRowContext(context.Background(), "SELECT subscription FROM request_log WHERE request_id='legacy-request'").Scan(&subscription); err != nil {
		t.Fatalf("legacy table/row did not survive failed migration: %v", err)
	}
	if subscription != "other" {
		t.Fatalf("legacy subscription after rollback = %q, want other", subscription)
	}
	var indexCount, migrationCount int
	if err := direct.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='request_log_ts'").Scan(&indexCount); err != nil {
		t.Fatal(err)
	}
	if err := direct.QueryRowContext(context.Background(), "SELECT count(*) FROM schema_migrations WHERE version=4").Scan(&migrationCount); err != nil {
		t.Fatal(err)
	}
	if indexCount != 1 || migrationCount != 0 {
		t.Fatalf("failed migration index/ledger counts = %d/%d, want 1/0", indexCount, migrationCount)
	}
}

// Catches schema changes that either drop authenticated encryption metadata or
// create a place where plaintext credentials/request bodies could be stored.
func TestCredentialSchemaHasEnvelopeOnlyAndNoForbiddenApplicationColumns(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	credentialColumns := tableColumns(t, database, "encrypted_credentials")
	for _, required := range []string{
		"subscription", "envelope_version", "schema_version", "nonce", "ciphertext",
		"source_digest", "account_fingerprint", "plan", "status", "generation",
		"created_at", "updated_at",
	} {
		if !credentialColumns[required] {
			t.Errorf("encrypted_credentials missing column %q", required)
		}
	}

	for _, violation := range forbiddenApplicationColumns(t, database) {
		t.Errorf("application schema contains forbidden column %q", violation)
	}
}

func TestForbiddenApplicationColumnScanRejectsEmbeddedSecretNames(t *testing.T) {
	for _, column := range []string{"oauth_refresh_token", "client_secret_value", "raw_request_body"} {
		t.Run(column, func(t *testing.T) {
			database, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.Close() })

			if _, err := database.ExecContext(context.Background(), fmt.Sprintf("CREATE TABLE unsafe_schema (%s TEXT)", column)); err != nil {
				t.Fatal(err)
			}

			violations := forbiddenApplicationColumns(t, database)
			want := "unsafe_schema." + column
			if !containsString(violations, want) {
				t.Fatalf("forbidden columns = %v, want %q", violations, want)
			}
		})
	}
}

func forbiddenApplicationColumns(t *testing.T, database *store.Store) []string {
	t.Helper()
	rows, err := database.QueryContext(context.Background(), `
SELECT name FROM sqlite_master
WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> 'schema_migrations'
ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	var violations []string
	for _, table := range tables {
		for column := range tableColumns(t, database, table) {
			qualified := strings.ToLower(table + "." + column)
			if _, approved := approvedApplicationSchemaColumns[qualified]; approved {
				continue
			}
			if forbiddenApplicationColumn(column) {
				violations = append(violations, table+"."+column)
			}
		}
	}
	sort.Strings(violations)
	return violations
}

// The encrypted credential table contains only authenticated-encryption
// envelope fields and non-secret metadata. Token counters are aggregate usage,
// not bearer credentials. Keep this allowlist exact so similarly named future
// columns still fail the scan.
var approvedApplicationSchemaColumns = map[string]struct{}{
	"encrypted_credentials.subscription":            {},
	"encrypted_credentials.envelope_version":        {},
	"encrypted_credentials.schema_version":          {},
	"encrypted_credentials.nonce":                   {},
	"encrypted_credentials.ciphertext":              {},
	"encrypted_credentials.source_digest":           {},
	"encrypted_credentials.account_fingerprint":     {},
	"encrypted_credentials.plan":                    {},
	"encrypted_credentials.status":                  {},
	"encrypted_credentials.generation":              {},
	"encrypted_credentials.created_at":              {},
	"encrypted_credentials.updated_at":              {},
	"usage_records.input_tokens":                    {},
	"usage_records.output_tokens":                   {},
	"usage_records.cache_read_tokens":               {},
	"usage_records.cache_write_tokens":              {},
	"usage_records.reasoning_tokens":                {},
	"request_log.cache_read_tokens":                 {},
	"request_log.cache_write_tokens":                {},
	"subscription_model_catalog.max_input_tokens":   {},
	"subscription_model_catalog.max_output_tokens":  {},
	"subscription_model_catalog.max_context_tokens": {},
}

func forbiddenApplicationColumn(column string) bool {
	normalized := strings.ToLower(column)
	for _, forbidden := range []string{
		"token", "secret", "body", "authorization", "bearer", "plaintext",
		"encrypted_content", "thinking_signature", "account_id", "workspace_id",
	} {
		if strings.Contains(normalized, forbidden) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestOpenAppliesSQLiteSafetyPragmasAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	database, err = store.Open(dir)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	var foreignKeys int
	if err := database.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	var journalMode string
	if err := database.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}
}

func TestOpenSecuresFreshDatabaseAndSQLiteSidecars(t *testing.T) {
	dir := t.TempDir()
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	databasePath := filepath.Join(dir, "codex-proxy.db")
	assertPathMode(t, databasePath, 0, 0o600)
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO subscription_state(name, onboarded, auth_generation, updated_at)
VALUES ('pro', 0, 0, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		info, err := os.Lstat(databasePath + suffix)
		if err != nil {
			t.Fatalf("stat SQLite sidecar %s: %v", suffix, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("SQLite sidecar %s is not an ordinary file", suffix)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("SQLite sidecar %s permissions = %04o, group/other bits must be zero", suffix, info.Mode().Perm())
		}
	}
}

func TestOpenTightensDataDirectoryPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	assertPathMode(t, dir, os.ModeDir, 0o700)
}

func TestOpenTightensExistingDatabasePermissions(t *testing.T) {
	dir := t.TempDir()
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(dir, "codex-proxy.db")
	if err := os.Chmod(databasePath, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err = store.Open(dir)
	if err != nil {
		t.Fatalf("open permission-upgrade database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	assertPathMode(t, databasePath, 0, 0o600)
}

func TestOpenRefusesSymlinkDatabaseBeforeTouchingTarget(t *testing.T) {
	targetDir := t.TempDir()
	target, err := store.Open(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(targetDir, "codex-proxy.db")
	if err := os.Chmod(targetPath, 0o644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	databasePath := filepath.Join(dir, "codex-proxy.db")
	if err := os.Symlink(targetPath, databasePath); err != nil {
		t.Fatal(err)
	}
	opened, err := store.Open(dir)
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil {
		t.Fatal("Open accepted a symlink database path")
	}
	targetInfo, err := os.Stat(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if targetInfo.Mode().Perm() != 0o644 {
		t.Fatalf("symlink target permissions changed to %04o before refusal", targetInfo.Mode().Perm())
	}
}

func TestOpenPreflightRefusesUnsupportedDatabaseFileType(t *testing.T) {
	dir := t.TempDir()
	databasePath := filepath.Join(dir, "codex-proxy.db")
	if err := os.Mkdir(databasePath, 0o700); err != nil {
		t.Fatal(err)
	}
	opened, err := store.Open(dir)
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil {
		t.Fatal("Open accepted a directory as its database file")
	}
	if !strings.Contains(err.Error(), "database file must be a regular file") {
		t.Fatalf("unsupported database type was not rejected by preflight: %v", err)
	}
}

func assertPathMode(t *testing.T, path string, fileType os.FileMode, permissions os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeType != fileType {
		t.Fatalf("%s type = %v, want %v", filepath.Base(path), info.Mode()&os.ModeType, fileType)
	}
	if info.Mode().Perm() != permissions {
		t.Fatalf("%s permissions = %04o, want %04o", filepath.Base(path), info.Mode().Perm(), permissions)
	}
}

func mustDecodeHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func tableExists(t *testing.T, database *store.Store, name string) bool {
	t.Helper()
	var count int
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count == 1
}

func tableColumns(t *testing.T, database *store.Store, table string) map[string]bool {
	t.Helper()
	rows, err := database.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return columns
}

func columnNotNull(t *testing.T, database *store.Store, table, wantColumn string) bool {
	t.Helper()
	rows, err := database.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		if name == wantColumn {
			return notNull == 1
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Fatalf("column %s.%s not found", table, wantColumn)
	return false
}

func seedLegacyRequestLogDatabase(t *testing.T, dir, subscription string) {
	t.Helper()
	path := filepath.Join(dir, "codex-proxy.db")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	database, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`INSERT INTO schema_migrations(version, name) VALUES (1, 'foundation'), (2, 'encrypted_credentials'), (3, 'subscription_model_catalog')`,
		`CREATE TABLE api_keys (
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
)`,
		`CREATE TABLE usage_records (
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
)`,
		`CREATE TABLE request_log (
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
)`,
		`CREATE INDEX request_log_ts ON request_log(ts)`,
	}
	for _, statement := range statements {
		if _, err := database.ExecContext(context.Background(), statement); err != nil {
			_ = database.Close()
			t.Fatal(err)
		}
	}
	if _, err := database.ExecContext(context.Background(), `
INSERT INTO request_log(
    request_id, ts, user, device, application, surface, subscription,
    session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens,
    affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint
) VALUES (
    'legacy-request', '2026-09-16T00:00:00Z', 'legacy-user', 'legacy-device', 'legacy-app', 'anthropic', ?,
    'legacy-session', 'legacy-cache', 4, 2,
    'pro:gpt-5.5', 'provider', 200, 'legacy-error', '/anthropic/v1/messages',
    'https://chatgpt.com/backend-api/codex/responses'
)`, subscription); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
}
