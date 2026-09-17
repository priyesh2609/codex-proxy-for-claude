package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/store"
)

const usageHeader = "subscription\tactual_model\trequests\tinput\toutput\tcache_read\tcache_write\treasoning\thit_ratio\n"

func TestUsageSummaryUsesInjectedStoreAndPrintsSubscriptionWideRatios(t *testing.T) {
	database := openCLIStore(t)
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	for _, row := range []meter.UsageRow{
		cliUsageRow("pro-a", credentials.Pro, "gpt-5.5", 10, 1, 10, 2, 7),
		cliUsageRow("pro-b", credentials.Pro, "gpt-5.6", 100, 2, 0, 3, 11),
		cliUsageRow("enterprise-a", credentials.Enterprise, "gpt-5.5", 0, 4, 0, 5, 13),
	} {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("record usage %q failed", row.RequestID)
		}
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{Store: database})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("usage summary code=%d stderr=%q", code, stderr.String())
	}
	want := usageHeader +
		"pro\tgpt-5.5\t1\t10\t1\t10\t2\t7\t0.090909\n" +
		"pro\tgpt-5.6\t1\t100\t2\t0\t3\t11\t0.090909\n" +
		"enterprise\tgpt-5.5\t1\t0\t4\t0\t5\t13\t0.000000\n"
	if got := stdout.String(); got != want {
		t.Fatalf("usage summary output = %q, want %q", got, want)
	}
	var count int
	if err := database.QueryRowContext(context.Background(), "SELECT count(*) FROM usage_records").Scan(&count); err != nil {
		t.Fatalf("injected store was closed: %v", err)
	}
	if count != 3 {
		t.Fatalf("usage rows = %d, want 3", count)
	}
}

func TestUsageSummaryNoRowsIsAHeaderOnlySuccess(t *testing.T) {
	database := openCLIStore(t)
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{Store: database})
	if code != 0 || stdout.String() != usageHeader || stderr.Len() != 0 {
		t.Fatalf("empty usage summary code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if err := database.PingContext(context.Background()); err != nil {
		t.Fatalf("injected store was closed: %v", err)
	}
}

func TestUsageSummaryProductionPathOpensDataDirectory(t *testing.T) {
	dir := secureDataDir(t)
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !meter.NewRecorder(database, meter.RecorderOptions{}).RecordUsage(context.Background(), cliUsageRow("production", credentials.Pro, "gpt-5.5", 5, 2, 1, 0, 9)) {
		t.Fatal("record usage failed")
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "pro\tgpt-5.5\t1\t5\t2\t1\t0\t9\t0.200000") {
		t.Fatalf("production usage summary code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestUsageSummaryUsageAndReadFailureExitCodes(t *testing.T) {
	for _, args := range [][]string{{"usage"}, {"usage", "other"}, {"usage", "summary", "extra"}} {
		var stdout, stderr bytes.Buffer
		code := cli.RunWithOptions(context.Background(), args, &stdout, &stderr, cli.Options{})
		if code != 2 || stdout.Len() != 0 || stderr.String() != "usage: codex-proxy usage summary\n" {
			t.Fatalf("args=%v code=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
		}
	}

	database := openCLIStore(t)
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{Store: database})
	if code != 1 || stdout.Len() != 0 || stderr.String() != "usage summary: usage summary unavailable\n" {
		t.Fatalf("closed store code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func openCLIStore(t *testing.T) *store.Store {
	t.Helper()
	database, err := store.Open(secureDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func cliUsageRow(requestID string, subscription credentials.Subscription, model string, input, output, cacheRead, cacheWrite, reasoning int64) meter.UsageRow {
	return meter.UsageRow{
		RequestID: requestID, User: "u", Device: "d", Application: "claude-code",
		Surface: meter.SurfaceAnthropic, Subscription: subscription,
		RequestedModel: "gpt", ActualModel: model, Status: 200,
		ProviderUsage: canonical.ProviderUsage{
			InputTokens: input, OutputTokens: output,
			CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite, ReasoningTokens: reasoning,
		},
	}
}
