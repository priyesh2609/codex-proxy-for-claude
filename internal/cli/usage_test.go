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

const usageHeader = "PROVIDER  ACCOUNT_ROUTE  KIND  MODEL  REQUESTS  INPUT  OUTPUT  CACHE_READ  CACHE_WRITE  REASONING  CACHE_HIT_RATIO\n"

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
		"openai  pro  inference  gpt-5.5  1  10  1  10  2  7  0.090909\n" +
		"openai  pro  inference  gpt-5.6  1  100  2  0  3  11  0.090909\n" +
		"openai  enterprise  inference  gpt-5.5  1  0  4  0  5  13  0.000000\n"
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
	if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "\nopenai  pro  inference  gpt-5.5  1  5  2  1  0  9  0.200000\n") {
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

// TestUsageCLIProviderAwareOrderCountersAndGroupRatios proves the exact
// provider-aware summary: header, row order (OpenAI Pro, OpenAI
// Enterprise, then Anthropic active OAuth; inference before handoff;
// models by raw bytes), summed counters, and the per-group cache-hit ratio
// repeated on each model row. OpenAI input already includes cached tokens
// (ratio = cache_read/input); Anthropic input excludes cache reads and
// writes, so input 12, cache read 90,000, and cache write 800 report
// 90000/90812 = 0.991058, not 7,500.
func TestUsageCLIProviderAwareOrderCountersAndGroupRatios(t *testing.T) {
	database := openCLIStore(t)
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	parent := "parent-1"
	rows := []meter.UsageRow{
		providerRow("n1", "anthropic", "active-oauth", "", "inference", nil, "claude-sonnet-4-5", 12, 30, 90000, 800),
		providerRow("n2", "anthropic", "active-oauth", "", "inference", nil, "claude-opus-4-1", 0, 5, 0, 0),
		providerRow("h1", "anthropic", "active-oauth", "", "handoff", &parent, "claude-sonnet-4-5", 100, 7, 0, 100),
		providerRow("h2", "openai", "pro", credentials.Pro, "handoff", &parent, "gpt-5.5", 40, 3, 10, 0),
		providerRow("p1", "openai", "pro", credentials.Pro, "inference", nil, "gpt-5.5", 100, 2, 150, 0),
		providerRow("e1", "openai", "enterprise", credentials.Enterprise, "inference", nil, "gpt-5.6", 50, 1, 25, 0),
		providerRow("p2", "openai", "pro", credentials.Pro, "inference", nil, "gpt-5.5", 0, 1, 0, 0),
	}
	for _, row := range rows {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("record usage %q failed", row.RequestID)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{Store: database}); code != 0 || stderr.Len() != 0 {
		t.Fatalf("usage summary code=%d stderr=%q", code, stderr.String())
	}
	want := usageHeader +
		// OpenAI Pro inference: 150 cached of 100 input is printed unclamped.
		"openai  pro  inference  gpt-5.5  2  100  3  150  0  0  1.500000\n" +
		"openai  pro  handoff  gpt-5.5  1  40  3  10  0  0  0.250000\n" +
		"openai  enterprise  inference  gpt-5.6  1  50  1  25  0  0  0.500000\n" +
		// Anthropic inference group: 90000 / (12+0 + 90000+0 + 800+0).
		"anthropic  active-oauth  inference  claude-opus-4-1  1  0  5  0  0  0  0.991058\n" +
		"anthropic  active-oauth  inference  claude-sonnet-4-5  1  12  30  90000  800  0  0.991058\n" +
		"anthropic  active-oauth  handoff  claude-sonnet-4-5  1  100  7  0  100  0  0.000000\n"
	if got := stdout.String(); got != want {
		t.Fatalf("usage summary\n got %q\nwant %q", got, want)
	}
}

func providerRow(requestID, providerName, route string, subscription credentials.Subscription, kind string, parent *string, model string, input, output, cacheRead, cacheWrite int64) meter.UsageRow {
	return meter.UsageRow{
		RequestID: requestID, User: "u", Device: "d", Application: "claude-code",
		Surface: meter.SurfaceAnthropic, Subscription: subscription,
		RequestedModel: model, ActualModel: model, Status: 200,
		ProviderUsage: canonical.ProviderUsage{InputTokens: input, OutputTokens: output, CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite},
		Provider:      meter.Provider(providerName), AccountRoute: meter.AccountRoute(route),
		RequestKind: meter.RequestKind(kind), ParentRequestID: parent,
	}
}
