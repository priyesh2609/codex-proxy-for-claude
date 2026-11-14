package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Pinned SHA-256 of every frozen migration-12 constant. Task 6 may add code
// around these constants but must not change a byte of them.
var migration12Pins = map[string]string{
	"usage_ddl":          "5d4846a19773baf100212b0938a372b6fc3992310a82bf596284abe38f94ae2d",
	"request_log_ddl":    "73eaa8b5c3165bbea4981d801e65004b00279c9ca5dd20754603a2a210076abe",
	"index_ddl":          "cfd76d02b341231920e8c66233cd09724e05029522c9717353033a0b3b64b9f5",
	"usage_legacy":       "c02f98fc544151035af6bb9e9079a4eb79b81e947c919ec03a6324653f31c7ef",
	"request_log_legacy": "374a213209e34e7d5a4faf23f1465d3562dedecbd855ef8f39f295e18b0023e7",
	"check_codes":        "7476451ceb3307b15ff7d3494618a02537a0621e4a3f92fd37fa72caa1bd3682",
	"digest_domain":      "eaceff066b2818a277ed1a8610e8b93b66826d13804b078ef93a19fcc39034e2",
}

func migration12Digests() map[string]string {
	sum := func(parts ...string) string {
		hash := sha256.New()
		for _, part := range parts {
			hash.Write([]byte(part))
			hash.Write([]byte{0})
		}
		return hex.EncodeToString(hash.Sum(nil))
	}
	return map[string]string{
		"usage_ddl":          sum(migration12UsageDDL),
		"request_log_ddl":    sum(migration12RequestLogDDL),
		"index_ddl":          sum(migration12IndexDDL...),
		"usage_legacy":       sum(migration12UsageLegacyColumns...),
		"request_log_legacy": sum(migration12RequestLogLegacyColumns...),
		"check_codes":        sum(migration12CheckCodes...),
		"digest_domain":      sum(migration12DigestDomain, migration12UsageTable, migration12RequestLogTable, migration12Name),
	}
}

func TestMigration12ContractFrozenBytes(t *testing.T) {
	for name, got := range migration12Digests() {
		if want := migration12Pins[name]; got != want {
			t.Errorf("migration 12 %s sha256 = %s, want %s", name, got, want)
		}
	}
	if migration12Version != 12 || migration12DigestDomain != "codex-proxy/migration12/digest/v1\x00" {
		t.Fatal("migration 12 version or digest domain changed")
	}
	tags := []byte{migration12TagNull, migration12TagInteger, migration12TagReal, migration12TagText, migration12TagBlob}
	if !slices.Equal(tags, []byte{0, 1, 2, 3, 4}) {
		t.Fatalf("storage-class tags = %v", tags)
	}
	code := regexp.MustCompile(`^[a-z][a-z_]*[a-z]$`)
	seen := map[string]bool{}
	for _, value := range migration12CheckCodes {
		if !code.MatchString(value) || seen[value] {
			t.Errorf("invalid or duplicate check code %q", value)
		}
		seen[value] = true
	}
}

// The legacy digest order is the schema-11 declaration order, so build a
// database from exactly migrations 1-11 rather than the current chain.
func TestMigration12ContractLegacyColumnOrder(t *testing.T) {
	database, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	for _, item := range migrations {
		if item.version > 11 {
			break
		}
		if _, err := database.Exec(item.sql); err != nil {
			t.Fatalf("apply migration %d: %v", item.version, err)
		}
	}
	if got := columnNames(t, database, "usage_records"); !slices.Equal(got, migration12UsageLegacyColumns) {
		t.Errorf("legacy usage columns = %v, want %v", got, migration12UsageLegacyColumns)
	}
	if got := columnNames(t, database, "request_log"); !slices.Equal(got, migration12RequestLogLegacyColumns) {
		t.Errorf("legacy request_log columns = %v, want %v", got, migration12RequestLogLegacyColumns)
	}
}

func TestMigration12ContractSchema(t *testing.T) {
	database := migration12Schema(t)
	usage := columnNames(t, database, "usage_records")
	if !slices.Equal(usage[:len(migration12UsageLegacyColumns)], migration12UsageLegacyColumns) ||
		!slices.Equal(usage[len(migration12UsageLegacyColumns):], []string{"provider", "account_route", "request_kind", "parent_request_id"}) {
		t.Errorf("rebuilt usage columns = %v", usage)
	}
	requestLog := columnNames(t, database, "request_log")
	if !slices.Equal(requestLog[:len(migration12RequestLogLegacyColumns)], migration12RequestLogLegacyColumns) ||
		!slices.Equal(requestLog[len(migration12RequestLogLegacyColumns):], []string{"provider", "account_route", "request_kind", "parent_request_id"}) {
		t.Errorf("rebuilt request_log columns = %v", requestLog)
	}
	rows, err := database.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, name)
	}
	want := []string{
		"request_log_provider_route_kind_ts", "request_log_ts_request_id",
		"usage_records_provider_route_kind_model_ts", "usage_records_subscription_model_ts", "usage_records_ts_request_id",
	}
	if !slices.Equal(indexes, want) {
		t.Errorf("indexes = %v, want %v", indexes, want)
	}
}

func TestMigration12ContractUsageChecks(t *testing.T) {
	database := migration12Schema(t)
	insert := func(values map[string]any) error {
		row := map[string]any{
			"request_id": "req-1", "ts": "2026-09-27T00:00:00Z", "user": "u", "device": "d", "application": "a",
			"surface": "anthropic", "subscription": "pro", "requested_model": "gpt-claude-pro", "actual_model": "gpt-5.5",
			"input_tokens": 1, "output_tokens": 1, "cache_read_tokens": 0, "cache_write_tokens": 0, "reasoning_tokens": 0,
			"ttft_ms": nil, "status": 200, "provider": "openai", "account_route": "pro", "request_kind": "inference",
			"parent_request_id": nil,
		}
		for key, value := range values {
			row[key] = value
		}
		return insertRow(database, "usage_records", row)
	}
	valid := []map[string]any{
		{},
		{"request_id": "req-2", "subscription": "enterprise", "account_route": "enterprise", "ttft_ms": 0},
		{"request_id": "req-3", "provider": "anthropic", "account_route": "active-oauth", "subscription": nil},
		{"request_id": "req-4", "provider": "anthropic", "account_route": "active-oauth", "subscription": nil, "request_kind": "handoff", "parent_request_id": "req-1"},
		{"request_id": "req-5", "status": 100},
		{"request_id": "req-6", "status": 599},
	}
	for i, values := range valid {
		if err := insert(values); err != nil {
			t.Fatalf("valid usage row %d rejected: %v", i, err)
		}
	}
	invalid := map[string]map[string]any{
		"blank request":         {"request_id": " "},
		"null request":          {"request_id": nil},
		"blank user":            {"user": ""},
		"blank device":          {"device": " "},
		"blank application":     {"application": ""},
		"blank requested model": {"requested_model": ""},
		"blank actual model":    {"actual_model": " "},
		"other surface":         {"surface": "openai"},
		"unknown subscription":  {"subscription": "max"},
		"unknown provider":      {"provider": "google"},
		"unknown route":         {"account_route": "max"},
		"unknown kind":          {"request_kind": "count"},
		"openai route mismatch": {"account_route": "enterprise"},
		"openai null sub":       {"subscription": nil},
		"openai oauth route":    {"account_route": "active-oauth", "subscription": nil},
		"anthropic with sub":    {"provider": "anthropic", "account_route": "active-oauth"},
		"anthropic pro route":   {"provider": "anthropic", "subscription": nil},
		"inference parent":      {"parent_request_id": "req-1"},
		"handoff no parent":     {"request_kind": "handoff"},
		"handoff self parent":   {"request_id": "req-self", "request_kind": "handoff", "parent_request_id": "req-self"},
		"negative input":        {"input_tokens": -1},
		"negative output":       {"output_tokens": -1},
		"negative cache read":   {"cache_read_tokens": -1},
		"negative cache write":  {"cache_write_tokens": -1},
		"negative reasoning":    {"reasoning_tokens": -1},
		"negative ttft":         {"ttft_ms": -1},
		"status 99":             {"status": 99},
		"status 600":            {"status": 600},
	}
	assertRejected(t, "usage", invalid, insert)
}

func TestMigration12ContractRequestLogChecks(t *testing.T) {
	database := migration12Schema(t)
	insert := func(values map[string]any) error {
		row := map[string]any{
			"request_id": "req-1", "ts": "2026-09-27T00:00:00Z", "user": "u", "device": "d", "application": "a",
			"surface": "anthropic", "subscription": "pro", "session_id": nil, "prompt_cache_key": nil,
			"cache_read_tokens": 0, "cache_write_tokens": 0, "affinity_target": nil, "origin": "provider", "status": 200,
			"error_type": nil, "incoming_endpoint": "/anthropic/v1/messages",
			"upstream_endpoint": "https://chatgpt.com/backend-api/codex/responses", "diagnostics": "[]",
			"provider": "openai", "account_route": "pro", "request_kind": "inference", "parent_request_id": nil,
		}
		for key, value := range values {
			row[key] = value
		}
		return insertRow(database, "request_log", row)
	}
	valid := []map[string]any{
		{},
		{"request_id": "req-2", "user": nil, "device": nil, "application": nil, "subscription": nil, "provider": nil,
			"account_route": nil, "status": 401, "origin": "gateway", "upstream_endpoint": nil},
		{"request_id": "req-3", "subscription": nil, "provider": nil, "account_route": nil, "upstream_endpoint": nil, "status": 400},
		{"request_id": "req-4", "subscription": nil, "provider": "anthropic", "account_route": "active-oauth",
			"incoming_endpoint": "/anthropic/v1/models/{model}", "upstream_endpoint": "https://api.anthropic.com/v1/models/{model}"},
		{"request_id": "req-5", "subscription": nil, "provider": "anthropic", "account_route": "active-oauth",
			"request_kind": "handoff", "parent_request_id": "req-4", "upstream_endpoint": "https://api.anthropic.com/v1/messages"},
		{"request_id": "req-7", "user": nil, "device": nil, "application": nil, "subscription": nil, "provider": nil,
			"account_route": nil, "status": 401, "origin": "gateway", "upstream_endpoint": nil,
			"incoming_endpoint": "/s/pro/anthropic/api/hello"},
		{"request_id": "req-6", "incoming_endpoint": "/s/enterprise/anthropic/unknown", "subscription": "enterprise",
			"account_route": "enterprise", "diagnostics": `["thinking_continuity_miss"]`, "status": 499, "origin": "client"},
	}
	for i, values := range valid {
		if err := insert(values); err != nil {
			t.Fatalf("valid request_log row %d rejected: %v", i, err)
		}
	}
	invalid := map[string]map[string]any{
		"blank request":        {"request_id": ""},
		"other surface":        {"surface": "openai"},
		"partial identity":     {"device": nil},
		"blank identity":       {"user": " "},
		"absent identity sub":  {"user": nil, "device": nil, "application": nil},
		"absent identity prov": {"user": nil, "device": nil, "application": nil, "subscription": nil, "account_route": nil},
		// Only the identity clause rejects this row: the provider matrix accepts it.
		"absent identity anthropic": {"user": nil, "device": nil, "application": nil, "subscription": nil,
			"provider": "anthropic", "account_route": "active-oauth"},
		"provider without route": {"account_route": nil},
		"route without provider": {"provider": nil, "subscription": nil},
		"anthropic null route":   {"provider": "anthropic", "account_route": nil, "subscription": nil},
		"openai null sub":        {"subscription": nil},
		"openai route mismatch":  {"account_route": "enterprise"},
		"anthropic with sub":     {"provider": "anthropic", "account_route": "active-oauth"},
		"unknown origin":         {"origin": "upstream"},
		"status 600":             {"status": 600},
		"negative cache read":    {"cache_read_tokens": -1},
		"negative cache write":   {"cache_write_tokens": -1},
		"raw incoming path":      {"incoming_endpoint": "/anthropic/v1/models/claude-opus"},
		"raw hello query":        {"incoming_endpoint": "/s/pro/anthropic/api/hello?x=1"},
		"unknown upstream":       {"upstream_endpoint": "https://example.com/v1/messages"},
		"diagnostics object":     {"diagnostics": `{}`},
		"diagnostics invalid":    {"diagnostics": `[`},
		"inference parent":       {"parent_request_id": "req-1"},
		"handoff no parent":      {"request_kind": "handoff"},
		"handoff self parent":    {"request_id": "req-self", "request_kind": "handoff", "parent_request_id": "req-self"},
		"unknown kind":           {"request_kind": "count"},
	}
	assertRejected(t, "request_log", invalid, insert)
}

// assertRejected inserts each case under a unique request ID (unless the case
// sets one) and requires a constraint failure, so one wrongly accepted row
// cannot make later cases fail on a primary-key clash instead.
func assertRejected(t *testing.T, table string, cases map[string]map[string]any, insert func(map[string]any) error) {
	t.Helper()
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	slices.Sort(names)
	for i, name := range names {
		values := cases[name]
		if _, ok := values["request_id"]; !ok {
			values["request_id"] = fmt.Sprintf("req-invalid-%d", i)
		}
		err := insert(values)
		if err == nil {
			t.Errorf("%s row with %s accepted", table, name)
			continue
		}
		if message := err.Error(); !strings.Contains(message, "CHECK constraint failed") && !strings.Contains(message, "NOT NULL constraint failed") {
			t.Errorf("%s row with %s failed for the wrong reason: %v", table, name, err)
		}
	}
}

func migration12Schema(t *testing.T) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "migration12.db"))
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = database.Close() })
	statements := []string{
		migration12UsageDDL, migration12RequestLogDDL,
		`ALTER TABLE usage_records_v12 RENAME TO usage_records`,
		`ALTER TABLE request_log_v12 RENAME TO request_log`,
	}
	statements = append(statements, migration12IndexDDL...)
	for _, statement := range statements {
		if _, err := database.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("apply %q: %v", strings.TrimSpace(statement)[:40], err)
		}
	}
	return database
}

func columnNames(t *testing.T, database *sql.DB, table string) []string {
	t.Helper()
	rows, err := database.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

func insertRow(database *sql.DB, table string, row map[string]any) error {
	columns := make([]string, 0, len(row))
	for column := range row {
		columns = append(columns, column)
	}
	slices.Sort(columns)
	values := make([]any, len(columns))
	for i, column := range columns {
		values[i] = row[column]
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ")
	_, err := database.Exec(`INSERT INTO `+table+` (`+strings.Join(columns, ", ")+`) VALUES (`+placeholders+`)`, values...)
	return err
}
