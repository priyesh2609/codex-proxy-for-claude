package store_test

import (
	"context"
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

	for _, table := range []string{"schema_migrations", "api_keys", "usage_records", "request_log", "subscription_state", "encrypted_credentials"} {
		if !tableExists(t, database, table) {
			t.Errorf("table %q was not created", table)
		}
	}

	logColumns := tableColumns(t, database, "request_log")
	for _, required := range []string{"request_id", "subscription", "session_id", "prompt_cache_key", "cache_read_tokens", "cache_write_tokens", "origin", "incoming_endpoint", "upstream_endpoint", "status"} {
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

	for _, table := range tables {
		for column := range tableColumns(t, database, table) {
			normalized := strings.ToLower(column)
			for _, forbidden := range []string{
				"access_token", "refresh_token", "id_token", "account_id", "authorization",
				"bearer", "plaintext", "secret", "raw_body", "request_body", "response_body",
			} {
				if normalized == forbidden {
					t.Errorf("application table %q contains forbidden column %q", table, column)
				}
			}
		}
	}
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
