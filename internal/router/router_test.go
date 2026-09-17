package router_test

import (
	"errors"
	"fmt"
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

func TestResolvePerRequestExclusionPreventsSameTargetRetry(t *testing.T) {
	harness := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	resolution, err := harness.router.Resolve(router.Request{
		Alias: "balanced", Surface: router.SurfaceAnthropic,
		Exclude: []router.TargetID{"pro:gpt-5.5"},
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
	harness.breaker.Strike(first.TargetID, router.FailureRateLimit, time.Minute)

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
	harness.breaker.Strike("pro:gpt-5.5", router.FailureRateLimit, time.Minute)
	harness.breaker.Strike("enterprise:gpt-5.5", router.FailureRateLimit, time.Minute)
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

func TestResolveIsConcurrencySafeAndInstanceLocal(t *testing.T) {
	first := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	second := newRouterHarness(t, testConfig(), bothCatalogs(), nil)
	resolution, err := second.router.Resolve(router.Request{Alias: "balanced", Surface: router.SurfaceAnthropic})
	if err != nil || resolution.TargetID != "pro:gpt-5.5" {
		t.Fatalf("second instance first pick = %#v, %v", resolution, err)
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
