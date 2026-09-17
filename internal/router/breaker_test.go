package router_test

import (
	"testing"
	"time"

	"codex-proxy-for-claude/internal/router"
)

func newTestBreaker(t *testing.T, clock *fakeClock, mutate func(*router.BreakerOptions)) *router.Breaker {
	t.Helper()
	options := router.BreakerOptions{
		StrikeThreshold: 2,
		OpenDuration:    10 * time.Second,
		HalfOpenProbes:  1,
		CloseSuccesses:  1,
		BackoffFactor:   2,
		MaxOpenDuration: time.Minute,
		JitterFraction:  0,
		Clock:           clock.Now,
		Random:          func() float64 { return 0.5 },
	}
	if mutate != nil {
		mutate(&options)
	}
	breaker, err := router.NewBreaker(options)
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	return breaker
}

func TestBreakerRateLimitOpensImmediatelyForRetryAfterOrFallback(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, nil)
	target := router.TargetID("pro:gpt-5.5")

	breaker.Strike(target, router.FailureRateLimit, 3*time.Second)
	if !breaker.IsOpen(target) {
		t.Fatal("IsOpen() = false during rate-limit cooldown")
	}
	if breaker.CanAttempt(target) {
		t.Fatal("rate-limited target remained available")
	}
	clock.Advance(2999 * time.Millisecond)
	if breaker.CanAttempt(target) {
		t.Fatal("target became available before Retry-After")
	}
	clock.Advance(time.Millisecond)
	if breaker.IsOpen(target) {
		t.Fatal("IsOpen() = true after cooldown entered half-open")
	}
	if !breaker.CanAttempt(target) {
		t.Fatal("target did not enter half-open after Retry-After")
	}

	other := router.TargetID("enterprise:gpt-5.5")
	breaker.Strike(other, router.FailureRateLimit, 0)
	clock.Advance(router.DefaultRateLimitOpen - time.Millisecond)
	if breaker.CanAttempt(other) {
		t.Fatal("fallback-open target became available early")
	}
	clock.Advance(time.Millisecond)
	if !breaker.CanAttempt(other) {
		t.Fatal("fallback-open target did not become available after five seconds")
	}
}

func TestBreakerServerAndTransportFailuresOpenAtThresholdPerTarget(t *testing.T) {
	for _, kind := range []router.FailureKind{router.FailureServer, router.FailureTransport} {
		t.Run(string(kind), func(t *testing.T) {
			clock := newFakeClock()
			breaker := newTestBreaker(t, clock, nil)
			pro := router.TargetID("pro:gpt-5.5")
			enterprise := router.TargetID("enterprise:gpt-5.5")

			breaker.Strike(pro, kind, 0)
			if !breaker.CanAttempt(pro) {
				t.Fatal("target opened below threshold")
			}
			breaker.Strike(pro, kind, 0)
			if breaker.CanAttempt(pro) {
				t.Fatal("target remained available at threshold")
			}
			if !breaker.CanAttempt(enterprise) {
				t.Fatal("sibling target was affected by another target's breaker")
			}
		})
	}
}

func TestBreakerSuccessResetsClosedFailuresAndClosesAfterConfiguredProbes(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.CloseSuccesses = 2
	})
	target := router.TargetID("pro:gpt-5.5")

	breaker.Strike(target, router.FailureServer, 0)
	breaker.Success(target)
	breaker.Strike(target, router.FailureServer, 0)
	if !breaker.CanAttempt(target) {
		t.Fatal("success did not reset closed-state failures")
	}
	breaker.Strike(target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)

	if !breaker.Attempt(target) {
		t.Fatal("first half-open probe was not admitted")
	}
	if breaker.Attempt(target) {
		t.Fatal("half-open probe concurrency exceeded configured bound")
	}
	breaker.Success(target)
	if !breaker.Attempt(target) {
		t.Fatal("second sequential half-open probe was not admitted")
	}
	breaker.Success(target)
	if got := breaker.Snapshot()[target].State; got != router.CircuitClosed {
		t.Fatalf("state after close successes = %q, want closed", got)
	}
}

func TestBreakerHalfOpenFailureUsesExponentialCappedJitter(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
		options.MaxOpenDuration = 25 * time.Second
		options.JitterFraction = 0.2
		options.Random = func() float64 { return 1 }
	})
	target := router.TargetID("pro:gpt-5.5")

	breaker.Strike(target, router.FailureServer, 0)
	first := breaker.Snapshot()[target]
	if got := first.OpenUntil.Sub(clock.Now()); got != 12*time.Second {
		t.Fatalf("first open duration = %s, want 12s", got)
	}
	clock.Advance(12 * time.Second)
	if !breaker.Attempt(target) {
		t.Fatal("first half-open probe was not admitted")
	}
	breaker.Strike(target, router.FailureTransport, 0)
	second := breaker.Snapshot()[target]
	if got := second.OpenUntil.Sub(clock.Now()); got != 24*time.Second {
		t.Fatalf("second open duration = %s, want 24s", got)
	}
	clock.Advance(24 * time.Second)
	if !breaker.Attempt(target) {
		t.Fatal("second half-open probe was not admitted")
	}
	breaker.Strike(target, router.FailureServer, 0)
	third := breaker.Snapshot()[target]
	if got := third.OpenUntil.Sub(clock.Now()); got != 25*time.Second {
		t.Fatalf("capped open duration = %s, want 25s", got)
	}
}

func TestBreakerReleaseFreesUnusedHalfOpenProbe(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	target := router.TargetID("pro:gpt-5.5")
	breaker.Strike(target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)
	if !breaker.Attempt(target) {
		t.Fatal("half-open probe was not admitted")
	}
	breaker.Release(target)
	if !breaker.Attempt(target) {
		t.Fatal("released half-open probe was not made available")
	}
}

func TestBreakerStaleSuccessDoesNotCloseHalfOpenCircuit(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	target := router.TargetID("pro:gpt-5.5")
	breaker.Strike(target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)

	breaker.Success(target)
	if got := breaker.Snapshot()[target].State; got != router.CircuitHalfOpen {
		t.Fatalf("stale success changed state to %q, want half_open", got)
	}
	if !breaker.Attempt(target) {
		t.Fatal("probe was not available after stale success")
	}
}

func TestBreakerResetClearsAllStateAndCounters(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	breaker.Strike("pro:gpt-5.5", router.FailureRateLimit, time.Second)
	breaker.Strike("enterprise:gpt-5.5", router.FailureServer, 0)
	if breaker.StrikeCount() != 2 || len(breaker.Snapshot()) != 2 {
		t.Fatal("test setup did not populate breaker state")
	}

	breaker.Reset()
	if breaker.StrikeCount() != 0 {
		t.Fatalf("StrikeCount() after Reset = %d", breaker.StrikeCount())
	}
	if snapshot := breaker.Snapshot(); len(snapshot) != 0 {
		t.Fatalf("Snapshot() after Reset = %#v", snapshot)
	}
	if !breaker.CanAttempt("pro:gpt-5.5") {
		t.Fatal("Reset target is not available")
	}
}

func TestBreakerRejectsInvalidConfigurationAndFailureKind(t *testing.T) {
	if _, err := router.NewBreaker(router.BreakerOptions{StrikeThreshold: -1}); err == nil {
		t.Fatal("NewBreaker() accepted an invalid threshold")
	}
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatalf("NewBreaker() error = %v", err)
	}
	breaker.Strike("pro:gpt-5.5", router.FailureKind("unknown"), 0)
	if breaker.StrikeCount() != 0 || len(breaker.Snapshot()) != 0 {
		t.Fatal("unknown failure kind mutated breaker state")
	}
}
