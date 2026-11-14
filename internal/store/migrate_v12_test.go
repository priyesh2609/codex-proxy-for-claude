package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// legacyDatabase builds a database stopped at schema version n by applying the
// real migrations 1..n, exactly as an older binary left it.
func legacyDatabase(t *testing.T, n int) (dir string, db *sql.DB) {
	t.Helper()
	dir = t.TempDir()
	path := filepath.Join(dir, "codex-proxy.db")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	db, err = sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode%28WAL%29&_pragma=busy_timeout%285000%29")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, migrationLedgerDDL)
	for _, item := range migrations[:n] {
		mustExec(t, db, item.sql)
		mustExec(t, db, `INSERT INTO schema_migrations(version, name) VALUES (?, ?)`, item.version, item.name)
	}
	return dir, db
}

func mustExec(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), statement, args...); err != nil {
		t.Fatalf("exec %.60q: %v", statement, err)
	}
}

func insertLegacyUsage(t *testing.T, db *sql.DB, requestID, subscription string, ttft any) {
	t.Helper()
	mustExec(t, db, `INSERT INTO usage_records(request_id, ts, user, device, application, surface, subscription,
requested_model, actual_model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, ttft_ms, status)
VALUES (?, '2026-09-20T00:00:00Z', 'u', 'd', 'a', 'anthropic', ?, 'gpt-claude-pro', 'gpt-5.5', 10, 2, 3, 1, 4, ?, 200)`,
		requestID, subscription, ttft)
}

// insertLegacyLog writes a request-log row valid for schema version n.
func insertLegacyLog(t *testing.T, db *sql.DB, n int, requestID string, user, subscription any, incoming string) {
	t.Helper()
	columns := `request_id, ts, user, device, application, surface, subscription, session_id, prompt_cache_key,
cache_read_tokens, cache_write_tokens, affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint`
	var device, application any = "d", "a"
	if user == nil {
		device, application = nil, nil
	}
	args := []any{requestID, user, device, application, subscription, incoming}
	statement := `INSERT INTO request_log(` + columns + `) VALUES (?, '2026-09-20T00:00:00Z', ?, ?, ?, 'anthropic', ?,
'session', NULL, 3, 1, NULL, 'provider', 200, NULL, ?, 'https://chatgpt.com/backend-api/codex/responses')`
	if n >= 8 {
		statement = `INSERT INTO request_log(` + columns + `, diagnostics) VALUES (?, '2026-09-20T00:00:00Z', ?, ?, ?, 'anthropic', ?,
'session', NULL, 3, 1, NULL, 'provider', 200, NULL, ?, 'https://chatgpt.com/backend-api/codex/responses', '["dropped_cache_control"]')`
	}
	mustExec(t, db, statement, args...)
}

// legacyRows reads the preserved legacy columns with their storage classes.
func legacyRows(t *testing.T, db *sql.DB, table string, columns []string, project map[string]string) []string {
	t.Helper()
	selected := make([]string, 0, len(columns))
	for _, column := range columns {
		expression := column
		if replacement, ok := project[column]; ok {
			expression = replacement
		}
		selected = append(selected, "quote("+expression+") || ':' || typeof("+expression+")")
	}
	rows, err := db.QueryContext(context.Background(), `SELECT `+strings.Join(selected, " || '|' || ")+` FROM `+table+` ORDER BY request_id COLLATE BINARY`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

func schemaSQL(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var entry string
		if err := rows.Scan(&entry); err != nil {
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	return out
}

func ledgerVersions(t *testing.T, db *sql.DB) []int {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			t.Fatal(err)
		}
		out = append(out, version)
	}
	return out
}

func freshSchema(t *testing.T) []string {
	t.Helper()
	fresh, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	return schemaSQL(t, fresh.DB)
}

func TestMigration12FromEveryLegacyVersion(t *testing.T) {
	want := freshSchema(t)
	for n := 1; n <= 11; n++ {
		t.Run(fmt.Sprintf("v%d", n), func(t *testing.T) {
			dir, db := legacyDatabase(t, n)
			insertLegacyUsage(t, db, "u-pro", "pro", nil)
			insertLegacyUsage(t, db, "u-ent", "enterprise", int64(250))
			insertLegacyLog(t, db, n, "l-pro", "u", "pro", "/anthropic/v1/messages")
			insertLegacyLog(t, db, n, "l-hello", "u", "enterprise", "/s/pro/anthropic/api/hello")
			if n >= 4 {
				insertLegacyLog(t, db, n, "l-anon", nil, nil, "/anthropic/v1/models")
			}
			if n >= 6 {
				insertLegacyLog(t, db, n, "l-preroute", "u", nil, "/anthropic/unknown")
			}
			project := map[string]string{}
			if n < 8 {
				project["diagnostics"] = "'[]'"
			}
			beforeUsage := legacyRows(t, db, "usage_records", migration12UsageLegacyColumns, nil)
			beforeLog := legacyRows(t, db, "request_log", migration12RequestLogLegacyColumns, project)
			_ = db.Close()

			opened, err := Open(dir)
			if err != nil {
				t.Fatalf("Open(v%d): %v", n, err)
			}
			defer opened.Close()
			if got := schemaSQL(t, opened.DB); !slices.Equal(got, want) {
				for i := range max(len(got), len(want)) {
					var g, w string
					if i < len(got) {
						g = got[i]
					}
					if i < len(want) {
						w = want[i]
					}
					if g != w {
						t.Errorf("schema entry %d:\n got %q\nwant %q", i, g, w)
					}
				}
			}
			if got := ledgerVersions(t, opened.DB); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}) {
				t.Errorf("ledger = %v", got)
			}
			if got := legacyRows(t, opened.DB, "usage_records", migration12UsageLegacyColumns, nil); !slices.Equal(got, beforeUsage) {
				t.Errorf("usage rows changed:\n got %q\nwant %q", got, beforeUsage)
			}
			if got := legacyRows(t, opened.DB, "request_log", migration12RequestLogLegacyColumns, nil); !slices.Equal(got, beforeLog) {
				t.Errorf("request_log rows changed:\n got %q\nwant %q", got, beforeLog)
			}
			assertBackfill(t, opened.DB)
		})
	}
}

// TestMigration12AcceptsV1BackportDiagnostic pins R2-2. The v1 F-304 backport
// (backups/patches/v1-backport-f304-tool-addition.patch) makes v1, which stays
// at schema 11, write request_log.diagnostics = ["dropped_system_block"] when
// Claude Code sends a system block of an unknown type. Before this change the
// migration-12 preflight treated that value as outside the legacy vocabulary:
// a v11 database with 1 such row reported request_log/diagnostics count 1 and
// the gateway refused to start. Now the row upgrades byte-for-byte.
func TestMigration12AcceptsV1BackportDiagnostic(t *testing.T) {
	dir, db := legacyDatabase(t, 11)
	insertLegacyLog(t, db, 11, "l-v1-backport", "u", "pro", "/anthropic/v1/messages")
	insertLegacyLog(t, db, 11, "l-plain", "u", "pro", "/anthropic/v1/messages/count_tokens")
	mustExec(t, db, `UPDATE request_log SET diagnostics = '["dropped_cache_control","dropped_system_block"]' WHERE request_id = 'l-v1-backport'`)
	before := legacyRows(t, db, "request_log", migration12RequestLogLegacyColumns, nil)
	_ = db.Close()

	opened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(v11 with dropped_system_block): %v", err)
	}
	defer opened.Close()
	if got := ledgerVersions(t, opened.DB); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}) {
		t.Fatalf("ledger = %v", got)
	}
	if got := legacyRows(t, opened.DB, "request_log", migration12RequestLogLegacyColumns, nil); !slices.Equal(got, before) {
		t.Fatalf("request_log rows changed:\n got %q\nwant %q", got, before)
	}
	var diagnostics string
	if err := opened.DB.QueryRow(`SELECT diagnostics FROM request_log WHERE request_id = 'l-v1-backport'`).Scan(&diagnostics); err != nil ||
		diagnostics != `["dropped_cache_control","dropped_system_block"]` {
		t.Fatalf("diagnostics=%q err=%v", diagnostics, err)
	}
}

func assertBackfill(t *testing.T, db *sql.DB) {
	t.Helper()
	var bad int
	if err := db.QueryRow(`SELECT count(*) FROM usage_records WHERE NOT (provider = 'openai' AND account_route = subscription
AND request_kind = 'inference' AND parent_request_id IS NULL)`).Scan(&bad); err != nil || bad != 0 {
		t.Errorf("usage backfill wrong: %d rows, %v", bad, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM request_log WHERE NOT (request_kind = 'inference' AND parent_request_id IS NULL
AND ((subscription IS NULL AND provider IS NULL AND account_route IS NULL)
  OR (provider = 'openai' AND account_route = subscription)))`).Scan(&bad); err != nil || bad != 0 {
		t.Errorf("request_log backfill wrong: %d rows, %v", bad, err)
	}
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(contents))
}

func TestMigration12PreflightRejectsWithClosedCountsAndUnchangedBytes(t *testing.T) {
	dir, db := legacyDatabase(t, 11)
	insertLegacyUsage(t, db, "ok", "pro", nil)
	const canary = "CANARY-VALUE-DO-NOT-LOG"
	mustExec(t, db, `INSERT INTO usage_records(request_id, ts, user, device, application, surface, subscription,
requested_model, actual_model, status) VALUES ('bad-1', 't', ' ', 'd', ?, 'anthropic', 'pro', 'm', 'm', 200),
('bad-2', 't', 'u', 'd', 'a', 'anthropic', 'max', 'm', ?, 700)`, canary, canary)
	insertLegacyLog(t, db, 11, "bad-log", "u", "pro", "/anthropic/v1/models/"+canary)
	mustExec(t, db, `UPDATE request_log SET diagnostics = '["`+canary+`"]', origin = ? WHERE request_id = 'bad-log'`, canary)
	_ = db.Close()
	path := filepath.Join(dir, "codex-proxy.db")
	beforeDB, beforeWAL := fileDigest(t, path), fileDigest(t, path+"-wal")

	opened, err := Open(dir)
	if opened != nil {
		_ = opened.Close()
	}
	var preflight *Migration12PreflightError
	if !errors.As(err, &preflight) {
		t.Fatalf("Open error = %v, want preflight rejection", err)
	}
	want := []Migration12PreflightFailure{
		{"usage_records", migration12CheckRequiredText, 1},
		{"usage_records", migration12CheckSubscription, 1},
		{"usage_records", migration12CheckProviderRoute, 1},
		{"usage_records", migration12CheckStatusRange, 1},
		{"request_log", migration12CheckOrigin, 1},
		{"request_log", migration12CheckIncomingEndpoint, 1},
		{"request_log", migration12CheckDiagnostics, 1},
	}
	if !slices.Equal(preflight.Failures, want) {
		t.Fatalf("failures = %+v, want %+v", preflight.Failures, want)
	}
	if strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), "max") {
		t.Fatalf("preflight error leaked a row value: %q", err)
	}
	if fileDigest(t, path) != beforeDB || fileDigest(t, path+"-wal") != beforeWAL {
		t.Fatal("preflight rejection changed the database or WAL bytes")
	}
}

// TestMigration12PreflightMatchesDDL proves each preflight predicate reports
// exactly the expected closed codes and rejects exactly the projected rows the
// frozen DDL rejects. Every allowed endpoint is taken from the DDL text itself,
// so a typo in the preflight's copy of a list shows up as a disagreement.
func TestMigration12PreflightMatchesDDL(t *testing.T) {
	type differentialCase struct {
		table, column string
		value         any
		want          []string // expected preflight codes; empty means valid
		preflightOnly bool     // closed diagnostic vocabulary is not expressible in a CHECK
		legacyV3      bool     // value only exists before migrations 4/6 added request_log checks
	}
	usage := func(column string, value any, want ...string) differentialCase {
		return differentialCase{table: "usage_records", column: column, value: value, want: want}
	}
	log := func(column string, value any, want ...string) differentialCase {
		return differentialCase{table: "request_log", column: column, value: value, want: want}
	}
	cases := []differentialCase{
		usage("request_id", nil, migration12CheckRequiredText),
		usage("user", "", migration12CheckRequiredText), usage("user", " ", migration12CheckRequiredText),
		usage("requested_model", " ", migration12CheckRequiredText), usage("actual_model", "", migration12CheckRequiredText),
		usage("surface", "openai", migration12CheckSurface), usage("surface", []byte("anthropic"), migration12CheckSurface),
		usage("subscription", "max", migration12CheckSubscription, migration12CheckProviderRoute),
		usage("input_tokens", -1, migration12CheckTokenNonnegative), usage("reasoning_tokens", -5, migration12CheckTokenNonnegative),
		usage("input_tokens", "x"), // TEXT sorts above every number on both sides
		usage("ttft_ms", -1, migration12CheckTTFTNonnegative), usage("ttft_ms", 0),
		usage("status", 99, migration12CheckStatusRange), usage("status", 600, migration12CheckStatusRange),
		usage("status", 100), usage("status", 599), usage("status", 150.5),
		log("request_id", nil, migration12CheckRequiredText),
		log("surface", "x", migration12CheckSurface),
		{table: "request_log", column: "subscription", value: "max", legacyV3: true,
			want: []string{migration12CheckSubscription, migration12CheckProviderRoute}},
		log("subscription", nil),
		{table: "request_log", column: "user", value: " ", legacyV3: true, want: []string{migration12CheckClientIdentity}},
		{table: "request_log", column: "device", value: "", legacyV3: true, want: []string{migration12CheckClientIdentity}},
		log("origin", "upstream", migration12CheckOrigin),
		log("status", 600, migration12CheckStatusRange),
		log("cache_read_tokens", -1, migration12CheckTokenNonnegative),
		log("incoming_endpoint", "/anthropic/v1/models/x", migration12CheckIncomingEndpoint),
		log("incoming_endpoint", "/s/pro/anthropic/api/hello?x=1", migration12CheckIncomingEndpoint),
		log("upstream_endpoint", "https://example.com", migration12CheckUpstreamEndpoint),
		log("upstream_endpoint", nil),
		log("diagnostics", `{}`, migration12CheckDiagnostics), log("diagnostics", `[`, migration12CheckDiagnostics),
		log("diagnostics", `["image_unsupported"]`),
		log("diagnostics", `["dropped_system_block"]`), // F-304 / R2-2: see TestMigration12AcceptsV1BackportDiagnostic
		{table: "request_log", column: "diagnostics", value: `[1]`, want: []string{migration12CheckDiagnostics}, preflightOnly: true},
		{table: "request_log", column: "diagnostics", value: `["other"]`, want: []string{migration12CheckDiagnostics}, preflightOnly: true},
	}
	incoming := sqlStringList(t, migration12RequestLogDDL, "incoming_endpoint IN (")
	upstream := sqlStringList(t, migration12RequestLogDDL, "upstream_endpoint IN (")
	if len(incoming) != 18 || len(upstream) != 5 {
		t.Fatalf("DDL endpoint lists = %d/%d values, want 18/5", len(incoming), len(upstream))
	}
	if got := sqlStringList(t, "("+migration12IncomingEndpoints+")", "("); !slices.Equal(got, incoming) {
		t.Fatalf("preflight incoming list %q differs from DDL %q", got, incoming)
	}
	if got := sqlStringList(t, "("+migration12UpstreamEndpoints+")", "("); !slices.Equal(got, upstream) {
		t.Fatalf("preflight upstream list %q differs from DDL %q", got, upstream)
	}
	for _, value := range incoming {
		cases = append(cases, log("incoming_endpoint", value))
	}
	for _, value := range upstream {
		cases = append(cases, log("upstream_endpoint", value))
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%02d_%s_%s", i, tc.table, tc.column), func(t *testing.T) {
			version := 11
			if tc.legacyV3 {
				version = 3
			}
			_, db := legacyDatabase(t, version)
			insertLegacyUsage(t, db, "row", "pro", nil)
			insertLegacyLog(t, db, version, "row", "u", "pro", "/anthropic/v1/messages")
			if _, err := db.Exec(`UPDATE `+tc.table+` SET `+tc.column+` = ?`, tc.value); err != nil {
				t.Fatalf("legacy schema rejected case value %v: %v", tc.value, err)
			}
			failures, err := migration12Preflight(context.Background(), db)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, failure := range failures {
				if failure.Table != tc.table || failure.Count != 1 {
					t.Fatalf("unexpected failure %+v", failure)
				}
				got = append(got, failure.Code)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("preflight codes = %v, want %v", got, tc.want)
			}
			if tc.legacyV3 {
				return // migrations 4 and 6 would reject the row before the v12 copy
			}

			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ddlErr := func() error {
				if _, err := conn.ExecContext(context.Background(), "BEGIN"); err != nil {
					return err
				}
				defer conn.ExecContext(context.Background(), "ROLLBACK")
				return applyMigration12(context.Background(), conn)
			}()
			ddlRejects := ddlErr != nil
			if tc.preflightOnly {
				if ddlRejects {
					t.Fatalf("vocabulary case rejected by the DDL too: %v", ddlErr)
				}
				return
			}
			if ddlRejects != (len(tc.want) > 0) {
				t.Fatalf("preflight codes %v but DDL copy error = %v", got, ddlErr)
			}
		})
	}
}

// sqlStringList extracts the single-quoted values of the IN list that starts
// at marker.
func sqlStringList(t *testing.T, ddl, marker string) []string {
	t.Helper()
	start := strings.Index(ddl, marker)
	if start < 0 {
		t.Fatalf("marker %q not found", marker)
	}
	rest := ddl[start+len(marker):]
	end := strings.Index(rest, ")")
	var values []string
	for _, field := range strings.Split(rest[:end], ",") {
		field = strings.TrimSpace(field)
		if len(field) < 2 || field[0] != '\'' || field[len(field)-1] != '\'' {
			t.Fatalf("unexpected IN-list entry %q", field)
		}
		values = append(values, field[1:len(field)-1])
	}
	return values
}

func TestMigration12DigestFramingSeparatesCollisions(t *testing.T) {
	digest := func(values ...[2]any) [32]byte {
		hash := sha256.New()
		for _, value := range values {
			if !migration12FrameValue(hash, value[0].(string), value[1]) {
				t.Fatalf("frame rejected %v", value)
			}
		}
		var out [32]byte
		copy(out[:], hash.Sum(nil))
		return out
	}
	distinct := map[string][32]byte{
		"null":       digest([2]any{"null", nil}),
		"empty text": digest([2]any{"text", ""}),
		"NULL text":  digest([2]any{"text", "NULL"}),
		"empty blob": digest([2]any{"blob", []byte{}}),
		"int 1":      digest([2]any{"integer", int64(1)}),
		"text 1":     digest([2]any{"text", "1"}),
		"real 1":     digest([2]any{"real", 1.0}),
		"a|bc":       digest([2]any{"text", "a"}, [2]any{"text", "bc"}),
		"ab|c":       digest([2]any{"text", "ab"}, [2]any{"text", "c"}),
		"x,null":     digest([2]any{"text", "x"}, [2]any{"null", nil}),
		"null,x":     digest([2]any{"null", nil}, [2]any{"text", "x"}),
	}
	seen := map[[32]byte]string{}
	for name, value := range distinct {
		if other, ok := seen[value]; ok {
			t.Errorf("digest collision between %q and %q", name, other)
		}
		seen[value] = name
	}
	if migration12FrameValue(sha256.New(), "integer", "1") || migration12FrameValue(sha256.New(), "text", int64(1)) ||
		migration12FrameValue(sha256.New(), "null", "x") || migration12FrameValue(sha256.New(), "unknown", nil) {
		t.Fatal("storage-class/value mismatch was framed")
	}
}

var migration12LockedPhases = []string{
	"begin", "recheck", "create", "copy", "digest", "swap", "indexes",
	"foreign_key_check", "integrity_check", "ledger", "commit",
}

func TestMigration12FaultAtEveryPhaseRollsBack(t *testing.T) {
	for _, phase := range append([]string{"preflight"}, migration12LockedPhases...) {
		t.Run(phase, func(t *testing.T) {
			dir, db := legacyDatabase(t, 11)
			insertLegacyUsage(t, db, "u-1", "pro", nil)
			insertLegacyLog(t, db, 11, "l-1", "u", "enterprise", "/anthropic/v1/messages")
			beforeSchema := schemaSQL(t, db)
			beforeUsage := legacyRows(t, db, "usage_records", migration12UsageLegacyColumns, nil)
			beforeLog := legacyRows(t, db, "request_log", migration12RequestLogLegacyColumns, nil)
			_ = db.Close()
			path := filepath.Join(dir, "codex-proxy.db")
			beforeDB, beforeWAL := fileDigest(t, path), fileDigest(t, path+"-wal")

			migration12Fault = func(got string) error {
				if got == phase {
					return errors.New("injected")
				}
				return nil
			}
			opened, err := Open(dir)
			migration12Fault = nil
			if opened != nil {
				_ = opened.Close()
			}
			var migrationErr *Migration12Error
			if !errors.As(err, &migrationErr) || migrationErr.Phase != phase {
				t.Fatalf("Open error = %v, want failure at %s", err, phase)
			}
			if phase == "preflight" && (fileDigest(t, path) != beforeDB || fileDigest(t, path+"-wal") != beforeWAL) {
				t.Fatal("read-only preflight fault changed database or WAL bytes")
			}
			check, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			if got := schemaSQL(t, check); !slices.Equal(got, beforeSchema) {
				t.Errorf("schema after %s fault = %q, want %q", phase, got, beforeSchema)
			}
			if got := ledgerVersions(t, check); slices.Contains(got, 12) || len(got) != 11 {
				t.Errorf("ledger after %s fault = %v", phase, got)
			}
			if got := legacyRows(t, check, "usage_records", migration12UsageLegacyColumns, nil); !slices.Equal(got, beforeUsage) {
				t.Errorf("usage rows after %s fault changed", phase)
			}
			if got := legacyRows(t, check, "request_log", migration12RequestLogLegacyColumns, nil); !slices.Equal(got, beforeLog) {
				t.Errorf("request_log rows after %s fault changed", phase)
			}
			_ = check.Close()

			recovered, err := Open(dir)
			if err != nil {
				t.Fatalf("Open after %s fault: %v", phase, err)
			}
			_ = recovered.Close()
		})
	}
}

func TestMigration12FaultDuringOlderPendingMigrationRollsBackEverything(t *testing.T) {
	dir, db := legacyDatabase(t, 3)
	insertLegacyUsage(t, db, "u-1", "pro", nil)
	insertLegacyLog(t, db, 3, "l-1", "u", "pro", "/anthropic/v1/messages")
	beforeSchema := schemaSQL(t, db)
	_ = db.Close()
	migration12Fault = func(phase string) error {
		if phase == "apply_7" {
			return errors.New("injected")
		}
		return nil
	}
	opened, err := Open(dir)
	migration12Fault = nil
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil {
		t.Fatal("fault at apply_7 did not fail Open")
	}
	check, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "codex-proxy.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if got := ledgerVersions(t, check); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("ledger after fault = %v, want [1 2 3]", got)
	}
	if got := schemaSQL(t, check); !slices.Equal(got, beforeSchema) {
		t.Fatal("schema after older-migration fault changed")
	}
}

func TestMigration12FreshDatabaseAppliesWholeChainAtomically(t *testing.T) {
	dir := t.TempDir()
	migration12Fault = func(phase string) error {
		if phase == "commit" {
			return errors.New("injected")
		}
		return nil
	}
	opened, err := Open(dir)
	migration12Fault = nil
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil {
		t.Fatal("commit fault did not fail a fresh Open")
	}
	check, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "codex-proxy.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	if got := schemaSQL(t, check); len(got) != 0 {
		t.Fatalf("fresh database kept partial schema after rollback: %q", got)
	}
	_ = check.Close()
	opened, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if got := ledgerVersions(t, opened.DB); len(got) != 12 {
		t.Fatalf("fresh ledger = %v", got)
	}
}

// An older binary may have created the ledger and died before migration 1
// committed; startup must still apply the whole chain.
func TestMigration12RecoversEmptyLedger(t *testing.T) {
	dir, db := legacyDatabase(t, 0)
	_ = db.Close()
	opened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open with an empty ledger: %v", err)
	}
	defer opened.Close()
	if got := ledgerVersions(t, opened.DB); len(got) != 12 {
		t.Fatalf("ledger = %v", got)
	}
}

func TestMigration12RefusesNewerSchema(t *testing.T) {
	dir, db := legacyDatabase(t, 11)
	mustExec(t, db, `INSERT INTO schema_migrations(version, name) VALUES (13, 'future')`)
	_ = db.Close()
	opened, err := Open(dir)
	if opened != nil {
		_ = opened.Close()
	}
	if !errors.Is(err, errSchemaNewer) {
		t.Fatalf("Open error = %v, want newer-schema refusal", err)
	}
}

func TestMigration12ConcurrentStarters(t *testing.T) {
	dir, db := legacyDatabase(t, 11)
	for i := range 50 {
		insertLegacyUsage(t, db, fmt.Sprintf("u-%02d", i), "pro", nil)
	}
	before := legacyRows(t, db, "usage_records", migration12UsageLegacyColumns, nil)
	_ = db.Close()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			opened, err := Open(dir)
			if opened != nil {
				_ = opened.Close()
			}
			errs[i] = err
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("starter %d: %v", i, err)
		}
	}
	opened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if got := ledgerVersions(t, opened.DB); len(got) != 12 {
		t.Fatalf("ledger = %v", got)
	}
	if got := legacyRows(t, opened.DB, "usage_records", migration12UsageLegacyColumns, nil); !slices.Equal(got, before) {
		t.Fatal("concurrent starters changed usage rows")
	}
}

// A writer that races the migration either lands before the locked snapshot
// (and is copied) or waits for commit (and then meets the v12 schema); it can
// never mutate the snapshot being copied.
func TestMigration12ConcurrentWriterCannotMutateSnapshot(t *testing.T) {
	dir, db := legacyDatabase(t, 11)
	insertLegacyUsage(t, db, "before", "pro", nil)
	_ = db.Close()
	path := filepath.Join(dir, "codex-proxy.db")
	writer, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout%2810000%29")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	locked := make(chan struct{})
	release := make(chan struct{})
	migration12Fault = func(phase string) error {
		if phase == "recheck" {
			close(locked)
			<-release
		}
		return nil
	}
	defer func() { migration12Fault = nil }()
	done := make(chan error, 1)
	go func() {
		opened, err := Open(dir)
		if opened != nil {
			_ = opened.Close()
		}
		done <- err
	}()
	select {
	case <-locked:
	case err := <-done:
		t.Fatalf("migration finished without reaching the locked recheck: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("migration never reached the locked recheck")
	}
	writerDone := make(chan error, 1)
	go func() {
		_, err := writer.Exec(`INSERT INTO usage_records(request_id, ts, user, device, application, surface, subscription,
requested_model, actual_model, status) VALUES ('racer', 't', 'u', 'd', 'a', 'anthropic', 'pro', 'm', 'm', 200)`)
		writerDone <- err
	}()
	select {
	case err := <-writerDone:
		t.Fatalf("writer completed while the migration held the lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	writerErr := <-writerDone
	check, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var racer int
	if err := check.QueryRow(`SELECT count(*) FROM usage_records WHERE request_id = 'racer'`).Scan(&racer); err != nil {
		t.Fatal(err)
	}
	// The racer waited for commit and then met the schema-12 table, whose
	// request_kind it does not set: a constraint failure, never busy timeout.
	if writerErr == nil || !strings.Contains(writerErr.Error(), "NOT NULL constraint failed") || racer != 0 {
		t.Fatalf("writer err=%v racer rows=%d, want NOT NULL rejection after commit", writerErr, racer)
	}
	var before int
	if err := check.QueryRow(`SELECT count(*) FROM usage_records WHERE request_id = 'before'`).Scan(&before); err != nil || before != 1 {
		t.Fatalf("pre-migration row lost: %d, %v", before, err)
	}
}

// Concurrent starters on a fresh DATA_DIR: the first pool connection's
// journal_mode(WAL) conversion can race another starter's and get
// SQLITE_BUSY at once (SQLite skips the busy handler on that upgrade), which
// failed Open with "read migration ledger: database is locked" before the
// BEGIN IMMEDIATE serialization applied. Every starter now succeeds.
func TestMigration12ConcurrentStartersOnFreshDatabase(t *testing.T) {
	for round := range 8 {
		dir := t.TempDir()
		var wg sync.WaitGroup
		errs := make([]error, 4)
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				opened, err := Open(dir)
				if opened != nil {
					_ = opened.Close()
				}
				errs[i] = err
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d starter %d: %v", round, i, err)
			}
		}
		opened, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := ledgerVersions(t, opened.DB); len(got) != 12 {
			t.Fatalf("round %d ledger = %v", round, got)
		}
		_ = opened.Close()
	}
}
