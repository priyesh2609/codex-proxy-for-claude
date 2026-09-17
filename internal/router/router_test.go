package router_test

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/router"
)

func testConfig() config.Config {
	return config.Config{
		ModelNamespaceSeparator: ":",
		Subscriptions: []config.Subscription{
			{Name: "pro", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
			{Name: "enterprise", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
		},
		Aliases: map[string]config.Alias{
			"gpt": {
				Targets: []config.AliasTarget{
					{Target: "pro:gpt-5.5", Weight: 1},
					{Target: "enterprise:gpt-5.5", Weight: 0},
				},
				Surfaces: []string{"anthropic"},
			},
			"balanced": {
				Targets: []config.AliasTarget{
					{Target: "pro:gpt-5.5", Weight: 1},
					{Target: "enterprise:gpt-5.5", Weight: 1},
				},
				Surfaces: []string{"anthropic"},
			},
			"gpt-pro": {
				Targets:  []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}},
				Surfaces: []string{"anthropic"},
			},
			"gpt-ent": {
				Targets:  []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}},
				Surfaces: []string{"anthropic"},
			},
		},
		Settings: config.Settings{AffinityIdleTTL: "1m"},
	}
}

type routerHarness struct {
	router   *router.Router
	breaker  *router.Breaker
	affinity *router.Affinity
}

func newRouterHarness(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model, statuses map[credentials.Subscription]string) routerHarness {
	t.Helper()
	breaker, err := router.NewBreaker(router.BreakerOptions{
		StrikeThreshold: 2,
		OpenDuration:    10 * time.Second,
		JitterFraction:  0,
	})
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 8})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	resolver, err := router.New(router.Options{
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return append([]codex.Model(nil), catalogs[subscription]...)
		},
		AuthStatus: func(subscription credentials.Subscription) string {
			if status := statuses[subscription]; status != "" {
				return status
			}
			return credentials.StatusOK
		},
		Breaker:  breaker,
		Affinity: affinity,
	})
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}
	return routerHarness{router: resolver, breaker: breaker, affinity: affinity}
}

func newDeterministicRouterHarness(t *testing.T) (routerHarness, *fakeClock) {
	t.Helper()
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, nil)
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 8, Clock: clock.Now})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	resolver, err := router.New(router.Options{
		Config: testConfig(),
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return bothCatalogs()[subscription]
		},
		AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
		Breaker:    breaker,
		Affinity:   affinity,
		Clock:      clock.Now,
		Random:     func() float64 { return 0.5 },
	})
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}
	return routerHarness{router: resolver, breaker: breaker, affinity: affinity}, clock
}

func bothCatalogs() map[credentials.Subscription][]codex.Model {
	return map[credentials.Subscription][]codex.Model{
		credentials.Pro:        {{ID: "gpt-5.5"}},
		credentials.Enterprise: {{ID: "gpt-5.5"}},
	}
}

func resolveCode(t *testing.T, err error) router.ErrorCode {
	t.Helper()
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) {
		t.Fatalf("error = %T %v, want *router.ResolveError", err, err)
	}
	return resolveErr.Code
}

func TestResolvePathPinNeverCrossesSubscription(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	enterprise := credentials.Enterprise
	resolution, err := harness.router.Resolve(router.Request{
		Alias: "gpt", Surface: router.SurfaceAnthropic, PathSubscription: &enterprise,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolution.Subscription != credentials.Enterprise {
		t.Fatalf("Resolve() subscription = %q", resolution.Subscription)
	}

	_, err = harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &enterprise,
	})
	if code := resolveCode(t, err); code != router.ErrorNotFound {
		t.Fatalf("pin with no target error = %q", code)
	}
}

func TestResolveRequestScopedTargetsKeepRoutingGuardsWithoutMutatingAliases(t *testing.T) {
	cfg := testConfig()
	catalogs := bothCatalogs()
	catalogs[credentials.Pro] = append(catalogs[credentials.Pro], codex.Model{ID: "gpt-5.6-sol"})
	harness := newRouterHarness(t, cfg, catalogs, nil)
	override := []config.AliasTarget{{Target: "pro:gpt-5.6-sol", Weight: 1}}

	resolution, err := harness.router.Resolve(router.Request{
		Alias: "claude-gpt-pro-5-6-sol-fast", Surface: router.SurfaceAnthropic, OverrideTargets: override,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolution.Subscription != credentials.Pro || resolution.Model != "gpt-5.6-sol" {
		t.Fatalf("Resolve() = %#v", resolution)
	}
	harness.router.Release(resolution.Permit)

	enterprise := credentials.Enterprise
	_, err = harness.router.Resolve(router.Request{
		Alias: "claude-gpt-pro-5-6-sol-fast", Surface: router.SurfaceAnthropic,
		PathSubscription: &enterprise, OverrideTargets: override,
	})
	if code := resolveCode(t, err); code != router.ErrorNotFound {
		t.Fatalf("cross-account pin error = %q", code)
	}
	if _, err := harness.router.Resolve(router.Request{Alias: "claude-gpt-pro-5-6-sol-fast", Surface: router.SurfaceAnthropic}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("request-scoped target leaked into immutable aliases: %v", err)
	}

	cfg.Denylist = []string{"pro:gpt-5.6-sol"}
	denied := newRouterHarness(t, cfg, catalogs, nil)
	if _, err := denied.router.Resolve(router.Request{
		Alias: "claude-gpt-pro-5-6-sol-fast", Surface: router.SurfaceAnthropic, OverrideTargets: override,
	}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("override bypassed denylist: %v", err)
	}
}

func TestResolveRequestScopedTargetsFailClosed(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	for _, test := range []struct {
		name    string
		alias   string
		targets []config.AliasTarget
	}{
		{name: "empty", alias: "generated", targets: []config.AliasTarget{}},
		{name: "malformed", alias: "generated", targets: []config.AliasTarget{{Target: "malformed", Weight: 1}}},
		{name: "negative weight", alias: "generated", targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: -1}}},
		{name: "configured alias override", alias: "gpt-pro", targets: []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := harness.router.Resolve(router.Request{
				Alias: test.alias, Surface: router.SurfaceAnthropic, OverrideTargets: test.targets,
			})
			if code := resolveCode(t, err); code != router.ErrorNotFound {
				t.Fatalf("Resolve() code=%q err=%v", code, err)
			}
		})
	}

	resolution, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic})
	if err != nil || resolution.Subscription != credentials.Pro {
		t.Fatalf("configured alias changed after rejected override: resolution=%#v err=%v", resolution, err)
	}
	harness.router.Release(resolution.Permit)
}

func TestResolveAppliesSurfaceCatalogConfiguredModelsAndDenylistWithoutBorrowing(t *testing.T) {
	cfg := testConfig()
	catalogs := bothCatalogs()
	catalogs[credentials.Pro] = nil
	harness := newRouterHarness(t, cfg, catalogs, nil)
	if _, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("missing Pro catalog error = %v", err)
	}
	if _, err := harness.router.Resolve(router.Request{Alias: "gpt-ent", Surface: "openai"}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("surface filter error = %v", err)
	}
	cfg = testConfig()
	alias := cfg.Aliases["gpt-ent"]
	alias.Surfaces = nil
	cfg.Aliases["gpt-ent"] = alias
	harness = newRouterHarness(t, cfg, bothCatalogs(), nil)
	if _, err := harness.router.Resolve(router.Request{Alias: "gpt-ent", Surface: "openai"}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("unsupported surface with empty allowlist error = %v", err)
	}

	cfg = testConfig()
	cfg.Denylist = []string{"gpt-5.5"}
	harness = newRouterHarness(t, cfg, bothCatalogs(), nil)
	if _, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("denylist error = %v", err)
	}

	cfg = testConfig()
	cfg.Subscriptions[0].Models = config.Models{IDs: []string{"gpt-other"}}
	harness = newRouterHarness(t, cfg, bothCatalogs(), nil)
	if _, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic}); resolveCode(t, err) != router.ErrorNotFound {
		t.Fatalf("configured-model filter error = %v", err)
	}
}

func TestResolveNeedsReauthUsesSiblingAndDropsContinuity(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), map[credentials.Subscription]string{
		credentials.Pro: credentials.StatusNeedsReauth,
	})
	resolution, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolution.Subscription != credentials.Enterprise || !resolution.DropContinuity {
		t.Fatalf("Resolve() = %#v", resolution)
	}
}

func TestResolveHardPinPreservesNeedsReauthWithoutSecondLookup(t *testing.T) {
	cfg := testConfig()
	catalogs := bothCatalogs()
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 8})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	lookups := 0
	resolver, err := router.New(router.Options{
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			if subscription == credentials.Enterprise {
				t.Fatal("Pro path pin looked up Enterprise catalog")
			}
			return catalogs[subscription]
		},
		AuthStatus: func(subscription credentials.Subscription) string {
			lookups++
			if lookups > 1 {
				t.Fatal("auth status was looked up more than once")
			}
			return credentials.StatusNeedsReauth
		},
		Breaker:  breaker,
		Affinity: affinity,
	})
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}
	pro := credentials.Pro
	_, err = resolver.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &pro})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorAuthentication || resolveErr.Subscription != credentials.Pro {
		t.Fatalf("pinned needs-reauth error = %#v, %v", resolveErr, err)
	}
	if resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableNeedsReauth {
		t.Fatalf("pinned needs-reauth causes = %#v", resolveErr.Causes)
	}
}

func TestResolveAuthAggregationDistinguishesNeedsReauthFromPending(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), map[credentials.Subscription]string{
		credentials.Pro:        credentials.StatusNeedsReauth,
		credentials.Enterprise: credentials.StatusPending,
	})
	_, err := harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted503 {
		t.Fatalf("auth aggregate error = %#v, %v", resolveErr, err)
	}
	if resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableNeedsReauth ||
		resolveErr.Causes["enterprise:gpt-5.5"] != router.UnavailableAuth {
		t.Fatalf("auth aggregate causes = %#v", resolveErr.Causes)
	}
}

func TestResolvePinnedPendingAndUnknownRemainAvailabilityFailures(t *testing.T) {
	for _, status := range []string{credentials.StatusPending, "unknown"} {
		t.Run(status, func(t *testing.T) {
			harness := newRouterHarness(t, testConfig(), bothCatalogs(), map[credentials.Subscription]string{
				credentials.Pro: status,
			})
			pro := credentials.Pro
			_, err := harness.router.Resolve(router.Request{
				Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &pro,
			})
			var resolveErr *router.ResolveError
			if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted503 ||
				resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableAuth {
				t.Fatalf("pinned %s error = %#v, %v", status, resolveErr, err)
			}
		})
	}
}

func TestResolveLocalIneligibilityDoesNotStrikeAndPinExhausts429(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	before := harness.breaker.StrikeCount()
	resolution, err := harness.router.Resolve(router.Request{
		Alias: "gpt", Surface: router.SurfaceAnthropic,
		LocalEligible: func(subscription credentials.Subscription) bool { return subscription != credentials.Pro },
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolution.Subscription != credentials.Enterprise || !resolution.DropContinuity {
		t.Fatalf("Resolve() = %#v", resolution)
	}
	if got := harness.breaker.StrikeCount(); got != before {
		t.Fatalf("local ineligibility changed strike count from %d to %d", before, got)
	}

	pro := credentials.Pro
	_, err = harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &pro,
		LocalEligible: func(credentials.Subscription) bool { return false },
	})
	if code := resolveCode(t, err); code != router.ErrorExhausted429 {
		t.Fatalf("locally exhausted pin error = %q", code)
	}
}

func TestResolveLocalEligibilityPrecedesRequestExclusion(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	outcome := mustStrike(t, harness.breaker, "pro:gpt-5.5", router.FailureServer, 0)
	pro := credentials.Pro
	_, err := harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &pro,
		LocalEligible: func(credentials.Subscription) bool { return false },
		Attempts:      []router.AttemptOutcome{outcome},
	})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted429 ||
		resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableLocal {
		t.Fatalf("local+excluded error = %#v, %v", resolveErr, err)
	}
}

func TestResolvePerRequestExclusionPreventsSameTargetRetry(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	outcome := mustStrike(t, harness.breaker, "pro:gpt-5.5", router.FailureServer, 0)
	resolution, err := harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic,
		Attempts: []router.AttemptOutcome{outcome},
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if resolution.TargetID != "enterprise:gpt-5.5" || !resolution.DropContinuity {
		t.Fatalf("Resolve() = %#v", resolution)
	}
}

func TestResolveEvenPicksPositiveTargetsAndKeepsStandbyIdle(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	want := []router.TargetID{"pro:gpt-5.5", "enterprise:gpt-5.5", "pro:gpt-5.5", "enterprise:gpt-5.5"}
	for index, expected := range want {
		resolution, err := harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
		if err != nil {
			t.Fatalf("Resolve(%d) error = %v", index, err)
		}
		if resolution.TargetID != expected {
			t.Fatalf("Resolve(%d) target = %q, want %q", index, resolution.TargetID, expected)
		}
	}
	for range 3 {
		resolution, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic})
		if err != nil {
			t.Fatalf("Resolve(gpt) error = %v", err)
		}
		if resolution.TargetID != "pro:gpt-5.5" {
			t.Fatalf("standby selected while primary healthy: %#v", resolution)
		}
	}
}

func TestResolveOpenPrimaryUsesStandbyAndRepinsAffinity(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	first, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic, SessionID: "s1"})
	if err != nil || first.TargetID != "pro:gpt-5.5" {
		t.Fatalf("first Resolve() = %#v, %v", first, err)
	}
	if _, ok := harness.breaker.Strike(first.Permit, router.FailureRateLimit, time.Minute); !ok {
		t.Fatal("first route was not settled")
	}

	next, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic, SessionID: "s1"})
	if err != nil {
		t.Fatalf("second Resolve() error = %v", err)
	}
	if next.TargetID != "enterprise:gpt-5.5" || !next.DropContinuity {
		t.Fatalf("second Resolve() = %#v", next)
	}
	if pinned, ok := harness.affinity.Get("s1"); !ok || pinned != next.TargetID {
		t.Fatalf("repinned affinity = %q, %v", pinned, ok)
	}
}

func TestResolveCatalogChangeRepinsExistingOverflowAffinity(t *testing.T) {
	catalogs := bothCatalogs()
	harness := newRouterHarness(t, testConfig(), catalogs, nil)
	first, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic, SessionID: "s1"})
	if err != nil || first.TargetID != "pro:gpt-5.5" {
		t.Fatalf("first Resolve() = %#v, %v", first, err)
	}
	catalogs[credentials.Pro] = nil

	next, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic, SessionID: "s1"})
	if err != nil {
		t.Fatalf("second Resolve() error = %v", err)
	}
	if next.TargetID != "enterprise:gpt-5.5" || !next.DropContinuity {
		t.Fatalf("second Resolve() = %#v", next)
	}
	if pinned, ok := harness.affinity.Get("s1"); !ok || pinned != next.TargetID {
		t.Fatalf("repinned affinity = %q, %v", pinned, ok)
	}
}

func TestResolveExhaustionDistinguishesRateLimitFromOtherCauses(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	mustStrike(t, harness.breaker, "pro:gpt-5.5", router.FailureRateLimit, time.Minute)
	mustStrike(t, harness.breaker, "enterprise:gpt-5.5", router.FailureRateLimit, time.Minute)
	_, err := harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if code := resolveCode(t, err); code != router.ErrorExhausted429 {
		t.Fatalf("rate exhaustion error = %q", code)
	}
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.RetryAfter <= 0 {
		t.Fatalf("rate exhaustion RetryAfter = %v", err)
	}

	harness = newRouterHarness(t, testConfig(), bothCatalogs(), map[credentials.Subscription]string{
		credentials.Pro:        credentials.StatusNeedsReauth,
		credentials.Enterprise: credentials.StatusNeedsReauth,
	})
	_, err = harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if code := resolveCode(t, err); code != router.ErrorExhausted503 {
		t.Fatalf("auth exhaustion error = %q", code)
	}
}

func TestResolveAttemptOutcomesPreserveEarliestRateLimitRetryAfter(t *testing.T) {
	harness, _ := newDeterministicRouterHarness(t)

	pro, err := harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if err != nil || pro.TargetID != "pro:gpt-5.5" {
		t.Fatalf("Pro Resolve() = %#v, %v", pro, err)
	}
	proOutcome, ok := harness.router.Strike(pro.Permit, router.FailureRateLimit, 60*time.Second)
	if !ok {
		t.Fatal("Pro rate-limit outcome was not settled")
	}

	enterprise, err := harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{proOutcome},
	})
	if err != nil || enterprise.TargetID != "enterprise:gpt-5.5" {
		t.Fatalf("Enterprise Resolve() = %#v, %v", enterprise, err)
	}
	enterpriseOutcome, ok := harness.router.Strike(enterprise.Permit, router.FailureRateLimit, 30*time.Second)
	if !ok {
		t.Fatal("Enterprise rate-limit outcome was not settled")
	}

	_, err = harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic,
		Attempts: []router.AttemptOutcome{proOutcome, enterpriseOutcome},
	})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted429 {
		t.Fatalf("terminal rate-limit error = %#v, %v", resolveErr, err)
	}
	if resolveErr.RetryAfter != 30*time.Second {
		t.Fatalf("terminal Retry-After = %s, want 30s", resolveErr.RetryAfter)
	}
	if resolveErr.Causes[pro.TargetID] != router.UnavailableRateLimit ||
		resolveErr.Causes[enterprise.TargetID] != router.UnavailableRateLimit {
		t.Fatalf("terminal causes = %#v", resolveErr.Causes)
	}
}

func TestResolveAttemptOutcomesMixRateAndServerAs503(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	pro, err := harness.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if err != nil {
		t.Fatalf("Pro Resolve() error = %v", err)
	}
	proOutcome, ok := harness.router.Strike(pro.Permit, router.FailureRateLimit, time.Minute)
	if !ok {
		t.Fatal("Pro outcome was not settled")
	}
	enterprise, err := harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{proOutcome},
	})
	if err != nil {
		t.Fatalf("Enterprise Resolve() error = %v", err)
	}
	enterpriseOutcome, ok := harness.router.Strike(enterprise.Permit, router.FailureServer, 0)
	if !ok {
		t.Fatal("Enterprise outcome was not settled")
	}

	_, err = harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic,
		Attempts: []router.AttemptOutcome{proOutcome, enterpriseOutcome},
	})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted503 ||
		resolveErr.Causes[enterprise.TargetID] != router.UnavailableBreaker {
		t.Fatalf("mixed terminal error = %#v, %v", resolveErr, err)
	}
}

func TestResolveServerAttemptRemainsExcludedAfterConcurrentSuccess(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	failed, err := harness.router.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic})
	if err != nil || failed.TargetID != "pro:gpt-5.5" {
		t.Fatalf("failed Resolve() = %#v, %v", failed, err)
	}
	serverOutcome, ok := harness.router.Strike(failed.Permit, router.FailureServer, 0)
	if !ok {
		t.Fatal("server outcome was not settled")
	}

	concurrent, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic})
	if err != nil || !harness.router.Success(concurrent.Permit) {
		t.Fatalf("concurrent success = %#v, %v", concurrent, err)
	}

	standby, err := harness.router.Resolve(router.Request{
		Alias: "gpt", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{serverOutcome},
	})
	if err != nil || standby.TargetID != "enterprise:gpt-5.5" {
		t.Fatalf("same-request retry = %#v, %v; want Enterprise standby", standby, err)
	}
}

func TestResolveRateAttemptRemainsExcludedAnd429AfterConcurrentRecovery(t *testing.T) {
	harness, clock := newDeterministicRouterHarness(t)
	failed, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic})
	if err != nil {
		t.Fatalf("failed Resolve() error = %v", err)
	}
	rateOutcome, ok := harness.router.Strike(failed.Permit, router.FailureRateLimit, 10*time.Second)
	if !ok {
		t.Fatal("rate-limit outcome was not settled")
	}

	clock.Advance(10 * time.Second)
	concurrent, err := harness.router.Resolve(router.Request{Alias: "gpt-pro", Surface: router.SurfaceAnthropic})
	if err != nil || !harness.router.Success(concurrent.Permit) {
		t.Fatalf("concurrent recovery = %#v, %v", concurrent, err)
	}

	_, err = harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{rateOutcome},
	})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted429 ||
		resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableRateLimit || resolveErr.RetryAfter != 0 {
		t.Fatalf("recovered rate outcome error = %#v, %v", resolveErr, err)
	}
}

func TestResolveIgnoresMalformedAndStaleAttemptOutcomes(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	resolved, err := harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{{}},
	})
	if err != nil || resolved.TargetID != "pro:gpt-5.5" {
		t.Fatalf("malformed outcome Resolve() = %#v, %v", resolved, err)
	}
	if !harness.router.Release(resolved.Permit) {
		t.Fatal("malformed-outcome route could not be released")
	}
	foreign := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	foreignOutcome := mustStrike(t, foreign.breaker, "pro:gpt-5.5", router.FailureServer, 0)
	resolved, err = harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{foreignOutcome},
	})
	if err != nil || resolved.TargetID != "pro:gpt-5.5" {
		t.Fatalf("foreign outcome Resolve() = %#v, %v", resolved, err)
	}
	if !harness.router.Release(resolved.Permit) {
		t.Fatal("foreign-outcome route could not be released")
	}

	permit := mustAttempt(t, harness.breaker, "pro:gpt-5.5")
	stale, ok := harness.breaker.Strike(permit, router.FailureRateLimit, time.Minute)
	if !ok {
		t.Fatal("stale outcome setup failed")
	}
	harness.breaker.Reset()
	resolved, err = harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, Attempts: []router.AttemptOutcome{stale},
	})
	if err != nil || resolved.TargetID != "pro:gpt-5.5" {
		t.Fatalf("stale outcome Resolve() = %#v, %v", resolved, err)
	}
}

func TestResolveUsesCurrentBreakerCauseInsteadOfStaleOutcomeCause(t *testing.T) {
	harness, clock := newDeterministicRouterHarness(t)
	permit := mustAttempt(t, harness.breaker, "pro:gpt-5.5")
	staleRate, ok := harness.breaker.Strike(permit, router.FailureRateLimit, 10*time.Second)
	if !ok {
		t.Fatal("rate-limit outcome setup failed")
	}
	clock.Advance(10 * time.Second)
	probe := mustAttempt(t, harness.breaker, "pro:gpt-5.5")
	if _, ok := harness.breaker.Strike(probe, router.FailureServer, 0); !ok {
		t.Fatal("server outcome setup failed")
	}

	pro := credentials.Pro
	_, err := harness.router.Resolve(router.Request{
		Alias: "gpt-pro", Surface: router.SurfaceAnthropic, PathSubscription: &pro,
		Attempts: []router.AttemptOutcome{staleRate},
	})
	var resolveErr *router.ResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Code != router.ErrorExhausted503 ||
		resolveErr.Causes["pro:gpt-5.5"] != router.UnavailableBreaker || resolveErr.RetryAfter != 0 {
		t.Fatalf("current breaker error = %#v, %v", resolveErr, err)
	}
}

func TestResolveIsConcurrencySafeAndInstanceLocal(t *testing.T) {
	first := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	second := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	resolution, err := second.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if err != nil || resolution.TargetID != "pro:gpt-5.5" {
		t.Fatalf("second instance first pick = %#v, %v", resolution, err)
	}
	if !second.router.Release(resolution.Permit) {
		t.Fatal("second instance could not release its own permit")
	}

	const requests = 100
	counts := map[router.TargetID]int{}
	var countsMu sync.Mutex
	var wait sync.WaitGroup
	errorsCh := make(chan error, requests)
	for index := range requests {
		wait.Add(1)
		go func(sessionID string) {
			defer wait.Done()
			result, resolveErr := first.router.Resolve(router.Request{
				Alias: "balanced", Surface: router.SurfaceAnthropic, SessionID: sessionID,
			})
			if resolveErr != nil {
				errorsCh <- resolveErr
				return
			}
			if !first.router.Success(result.Permit) {
				errorsCh <- fmt.Errorf("permit for %s was not settled", result.TargetID)
				return
			}
			countsMu.Lock()
			counts[result.TargetID]++
			countsMu.Unlock()
		}(fmt.Sprintf("session-%d", index))
	}
	wait.Wait()
	close(errorsCh)
	for resolveErr := range errorsCh {
		t.Errorf("Resolve() error = %v", resolveErr)
	}
	if counts["pro:gpt-5.5"] != requests/2 || counts["enterprise:gpt-5.5"] != requests/2 {
		t.Fatalf("concurrent even-pick counts = %#v", counts)
	}
}

func TestRouterDefaultBreakerCanBeSettledThroughResolutionPermit(t *testing.T) {
	cfg := testConfig()
	cfg.Settings.BreakerStrikeThreshold = 1
	cfg.Settings.CircuitOpenMS = 5_000
	cfg.Settings.CircuitHalfOpenProbes = 1
	cfg.Settings.CircuitCloseSuccesses = 1
	cfg.Settings.CircuitBackoffFactor = 2
	cfg.Settings.CircuitMaxOpenMS = 120_000
	resolver, err := router.New(router.Options{
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return bothCatalogs()[subscription]
		},
		AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
	})
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}
	first, err := resolver.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic})
	if err != nil {
		t.Fatalf("first Resolve() error = %v", err)
	}
	if first.Permit.Target() != first.TargetID {
		t.Fatal("default router returned a permit for the wrong target")
	}
	if _, ok := resolver.Strike(first.Permit, router.FailureRateLimit, time.Minute); !ok {
		t.Fatal("default router did not settle its returned permit")
	}
	next, err := resolver.Resolve(router.Request{Alias: "gpt", Surface: router.SurfaceAnthropic})
	if err != nil || next.Subscription != credentials.Enterprise {
		t.Fatalf("next Resolve() = %#v, %v", next, err)
	}
	if !resolver.Success(next.Permit) || resolver.Success(next.Permit) {
		t.Fatal("router success settlement was not idempotent")
	}
}

func TestRouterRejectsZeroAffinityTTLAndOverflowingMilliseconds(t *testing.T) {
	for name, settings := range map[string]config.Settings{
		"zero ttl":      {AffinityIdleTTL: "0"},
		"open overflow": {AffinityIdleTTL: "1m", CircuitOpenMS: math.MaxInt64},
		"max overflow":  {AffinityIdleTTL: "1m", CircuitMaxOpenMS: math.MaxInt64},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Settings = settings
			if _, err := router.New(router.Options{
				Config: cfg, Catalog: func(credentials.Subscription) []codex.Model { return nil },
				AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
			}); err == nil {
				t.Fatal("router.New() accepted invalid duration settings")
			}
		})
	}

	maxSafeMS := int64(math.MaxInt64 / int64(time.Millisecond))
	cfg := testConfig()
	cfg.Settings.CircuitOpenMS = maxSafeMS
	cfg.Settings.CircuitMaxOpenMS = maxSafeMS
	cfg.Settings.CircuitBackoffFactor = 2
	if _, err := router.New(router.Options{
		Config: cfg, Catalog: func(credentials.Subscription) []codex.Model { return nil },
		AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
	}); err != nil {
		t.Fatalf("router.New() rejected safe millisecond boundary: %v", err)
	}
}

func TestRouterConfigValidationCannotBeBypassedByInjectedState(t *testing.T) {
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	for name, mutate := range map[string]func(*config.Config){
		"zero ttl": func(cfg *config.Config) { cfg.Settings.AffinityIdleTTL = "0" },
		"duration overflow": func(cfg *config.Config) {
			cfg.Settings.CircuitOpenMS = math.MaxInt64
		},
		"non-finite backoff": func(cfg *config.Config) {
			cfg.Settings.CircuitBackoffFactor = math.NaN()
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			mutate(&cfg)
			_, err := router.New(router.Options{
				Config: cfg, Catalog: func(credentials.Subscription) []codex.Model { return nil },
				AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK },
				Breaker:    breaker, Affinity: affinity,
			})
			if err == nil {
				t.Fatal("router.New() accepted invalid config through injected state")
			}
		})
	}
}

func TestRouterRequiresAuthStatusLookup(t *testing.T) {
	_, err := router.New(router.Options{
		Config:  testConfig(),
		Catalog: func(credentials.Subscription) []codex.Model { return nil },
	})
	if err == nil {
		t.Fatal("router.New() accepted a nil auth-status lookup")
	}
}
