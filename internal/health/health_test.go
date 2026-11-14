package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/health"
)

func allReady() map[health.Component]health.Check {
	ok := func(context.Context) bool { return true }
	return map[health.Component]health.Check{
		health.ComponentStorage: ok, health.ComponentConfiguration: ok, health.ComponentClientKeys: ok,
		health.ComponentDispatcher: ok, health.ComponentAnthropicTransport: ok,
	}
}

func encode(t *testing.T, report health.Report) string {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestReadinessIsLocalAndProviderIndependent(t *testing.T) {
	readiness, err := health.NewReadiness(allReady())
	if err != nil {
		t.Fatal(err)
	}
	statuses := health.NewRegistry()
	for _, name := range []string{"pro", "enterprise"} {
		if err := statuses.Set(name, "needs-reauth", ""); err != nil {
			t.Fatal(err)
		}
	}
	// Both Codex accounts need reauthentication, yet the gateway is ready
	// for native traffic: account status never controls the result.
	got := encode(t, readiness.Evaluate(context.Background(), statuses))
	want := `{"ok":true,"anthropic":{"status":"configured","auth":"per_request"},` +
		`"providers":[{"name":"pro","status":"needs-reauth"},{"name":"enterprise","status":"needs-reauth"}]}`
	if got != want {
		t.Fatalf("ready body\n got %s\nwant %s", got, want)
	}
	pending := encode(t, readiness.Evaluate(context.Background(), health.NewRegistry()))
	if !strings.HasPrefix(pending, `{"ok":true,`) || !strings.Contains(pending, `{"name":"pro","status":"pending"},{"name":"enterprise","status":"pending"}`) {
		t.Fatalf("pending ready body = %s", pending)
	}
}

func TestReadinessLocalFailuresAreClosedOrderedAndValueFree(t *testing.T) {
	checks := allReady()
	checks[health.ComponentAnthropicTransport] = func(context.Context) bool { return false }
	checks[health.ComponentStorage] = func(context.Context) bool { return false }
	checks[health.ComponentClientKeys] = func(context.Context) bool { panic("SECRET-panic-value") }
	readiness, err := health.NewReadiness(checks)
	if err != nil {
		t.Fatal(err)
	}
	got := encode(t, readiness.Evaluate(context.Background(), nil))
	want := `{"ok":false,"anthropic":{"status":"configured","auth":"per_request"},` +
		`"providers":[{"name":"pro","status":"unknown"},{"name":"enterprise","status":"unknown"}],` +
		`"local":[{"component":"storage","status":"error"},{"component":"client_keys","status":"error"},` +
		`{"component":"anthropic_transport","status":"error"}]}`
	if got != want {
		t.Fatalf("failed ready body\n got %s\nwant %s", got, want)
	}
}

func TestReadinessCheckIsBoundedByTimeout(t *testing.T) {
	checks := allReady()
	checks[health.ComponentDispatcher] = func(ctx context.Context) bool {
		<-ctx.Done()
		return ctx.Err() == nil
	}
	readiness, err := health.NewReadiness(checks)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	report := readiness.Evaluate(ctx, health.NewRegistry())
	if report.OK || len(report.Local) != 1 || report.Local[0].Component != health.ComponentDispatcher || time.Since(started) > 3*time.Second {
		t.Fatalf("blocked check report = %#v", report)
	}
}

func TestReadinessRequiresEveryClosedComponent(t *testing.T) {
	missing := allReady()
	delete(missing, health.ComponentConfiguration)
	unknown := allReady()
	unknown["metrics"] = func(context.Context) bool { return true }
	delete(unknown, health.ComponentDispatcher)
	nilCheck := allReady()
	nilCheck[health.ComponentStorage] = nil
	for name, checks := range map[string]map[health.Component]health.Check{"missing": missing, "unknown": unknown, "nil": nilCheck} {
		if readiness, err := health.NewReadiness(checks); readiness != nil || !errors.Is(err, health.ErrReadinessIncomplete) {
			t.Fatalf("%s checks accepted: %v", name, err)
		}
	}
	// A nil readiness fails every local component rather than claiming ready.
	var none *health.Readiness
	if report := none.Evaluate(context.Background(), health.NewRegistry()); report.OK || len(report.Local) != 5 {
		t.Fatalf("nil readiness = %#v", report)
	}
}

func TestReadinessPlanIsVisibleASCIIAndBounded(t *testing.T) {
	readiness, err := health.NewReadiness(allReady())
	if err != nil {
		t.Fatal(err)
	}
	statuses := health.NewRegistry()
	if err := statuses.Set("pro", "ok", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := statuses.Set("enterprise", "ok", "bad plan\n"); err != nil {
		t.Fatal(err)
	}
	report := readiness.Evaluate(context.Background(), statuses)
	if report.Providers[0].Plan != "pro" || report.Providers[1].Plan != "" {
		t.Fatalf("plans = %#v", report.Providers)
	}
	if err := statuses.Set("enterprise", "unknown", strings.Repeat("p", 65)); err != nil {
		t.Fatal(err)
	}
	if report := readiness.Evaluate(context.Background(), statuses); report.Providers[1].Plan != "" || report.Providers[1].Status != "unknown" {
		t.Fatalf("oversized plan retained: %#v", report.Providers)
	}
	if err := statuses.Set("enterprise", "ok", strings.Repeat("p", 64)); err != nil {
		t.Fatal(err)
	}
	if report := readiness.Evaluate(context.Background(), statuses); len(report.Providers[1].Plan) != 64 {
		t.Fatalf("64-byte plan dropped: %#v", report.Providers)
	}
}

func TestHealthRegistryClosedStatuses(t *testing.T) {
	statuses := health.NewRegistry()
	if err := statuses.Set("max", "ok", ""); err == nil {
		t.Fatal("unknown account accepted")
	}
	if err := statuses.Set("pro", "healthy", ""); err == nil {
		t.Fatal("unknown status accepted")
	}
	all := statuses.All()
	if len(all) != 2 || all[0].Name != "pro" || all[1].Name != "enterprise" {
		t.Fatalf("registry order = %#v", all)
	}
}
