package router_test

import (
	"math"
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

func mustAttempt(t *testing.T, breaker *router.Breaker, target router.TargetID) router.Permit {
	t.Helper()
	permit, ok := breaker.Attempt(target)
	if !ok {
		t.Fatalf("Attempt(%q) was not admitted", target)
	}
	return permit
}

func mustStrike(t *testing.T, breaker *router.Breaker, target router.TargetID, kind router.FailureKind, retryAfter time.Duration) router.AttemptOutcome {
	t.Helper()
	outcome, ok := breaker.Strike(mustAttempt(t, breaker, target), kind, retryAfter)
	if !ok {
		t.Fatalf("Strike(%q, %q) was not settled", target, kind)
	}
	return outcome
}

func TestBreakerRateLimitOpensImmediatelyForRetryAfterOrFallback(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, nil)
	target := router.TargetID("pro:gpt-5.5")

	mustStrike(t, breaker, target, router.FailureRateLimit, 3*time.Second)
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
	mustStrike(t, breaker, other, router.FailureRateLimit, 0)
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

			mustStrike(t, breaker, pro, kind, 0)
			if !breaker.CanAttempt(pro) {
				t.Fatal("target opened below threshold")
			}
			mustStrike(t, breaker, pro, kind, 0)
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

	mustStrike(t, breaker, target, router.FailureServer, 0)
	if !breaker.Success(mustAttempt(t, breaker, target)) {
		t.Fatal("closed-state success was not settled")
	}
	mustStrike(t, breaker, target, router.FailureServer, 0)
	if !breaker.CanAttempt(target) {
		t.Fatal("success did not reset closed-state failures")
	}
	mustStrike(t, breaker, target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)

	firstProbe := mustAttempt(t, breaker, target)
	if _, ok := breaker.Attempt(target); ok {
		t.Fatal("half-open probe concurrency exceeded configured bound")
	}
	if !breaker.Success(firstProbe) {
		t.Fatal("first half-open success was not settled")
	}
	secondProbe := mustAttempt(t, breaker, target)
	if !breaker.Success(secondProbe) {
		t.Fatal("second half-open success was not settled")
	}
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

	mustStrike(t, breaker, target, router.FailureServer, 0)
	first := breaker.Snapshot()[target]
	if got := first.OpenUntil.Sub(clock.Now()); got != 12*time.Second {
		t.Fatalf("first open duration = %s, want 12s", got)
	}
	clock.Advance(12 * time.Second)
	firstProbe := mustAttempt(t, breaker, target)
	if _, ok := breaker.Strike(firstProbe, router.FailureTransport, 0); !ok {
		t.Fatal("first half-open failure was not settled")
	}
	second := breaker.Snapshot()[target]
	if got := second.OpenUntil.Sub(clock.Now()); got != 24*time.Second {
		t.Fatalf("second open duration = %s, want 24s", got)
	}
	clock.Advance(24 * time.Second)
	secondProbe := mustAttempt(t, breaker, target)
	if _, ok := breaker.Strike(secondProbe, router.FailureServer, 0); !ok {
		t.Fatal("second half-open failure was not settled")
	}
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
	mustStrike(t, breaker, target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)
	probe := mustAttempt(t, breaker, target)
	if !breaker.Release(probe) {
		t.Fatal("half-open probe was not released")
	}
	mustAttempt(t, breaker, target)
}

func TestBreakerStaleSuccessDoesNotCloseHalfOpenCircuit(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	target := router.TargetID("pro:gpt-5.5")
	mustStrike(t, breaker, target, router.FailureServer, 0)
	clock.Advance(10 * time.Second)

	stale := mustAttempt(t, breaker, target)
	if !breaker.Release(stale) {
		t.Fatal("test probe was not released")
	}
	breaker.Success(stale)
	if got := breaker.Snapshot()[target].State; got != router.CircuitHalfOpen {
		t.Fatalf("stale success changed state to %q, want half_open", got)
	}
	mustAttempt(t, breaker, target)
}

func TestBreakerResetClearsAllStateAndCounters(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	mustStrike(t, breaker, "pro:gpt-5.5", router.FailureRateLimit, time.Second)
	mustStrike(t, breaker, "enterprise:gpt-5.5", router.FailureServer, 0)
	stale := mustAttempt(t, breaker, "pro:gpt-other")
	if breaker.StrikeCount() != 2 || len(breaker.Snapshot()) != 3 {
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
	if breaker.Success(stale) {
		t.Fatal("pre-reset permit settled after Reset")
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
	permit := mustAttempt(t, breaker, "pro:gpt-5.5")
	if _, ok := breaker.Strike(permit, router.FailureKind("unknown"), 0); ok {
		t.Fatal("unknown failure kind was accepted")
	}
	if !breaker.Release(permit) {
		t.Fatal("invalid strike consumed the permit")
	}
	snapshot := breaker.Snapshot()["pro:gpt-5.5"]
	if breaker.StrikeCount() != 0 || snapshot.State != router.CircuitClosed || snapshot.ConsecutiveStrikes != 0 {
		t.Fatal("unknown failure kind mutated breaker state")
	}
}

func TestBreakerPermitPreventsStaleSuccessFromSettlingNewHalfOpenProbe(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
	})
	target := router.TargetID("pro:gpt-5.5")
	requestA, ok := breaker.Attempt(target)
	if !ok {
		t.Fatal("closed request A was not admitted")
	}
	opener, ok := breaker.Attempt(target)
	if _, settled := breaker.Strike(opener, router.FailureRateLimit, 10*time.Second); !ok || !settled {
		t.Fatal("opening request was not settled")
	}
	clock.Advance(10 * time.Second)
	requestB, ok := breaker.Attempt(target)
	if !ok {
		t.Fatal("half-open request B was not admitted")
	}

	if breaker.Success(requestA) {
		t.Fatal("stale request A success changed the newer generation")
	}
	snapshot := breaker.Snapshot()[target]
	if snapshot.State != router.CircuitHalfOpen || snapshot.HalfOpenInFlight != 1 {
		t.Fatalf("stale success consumed B reservation: %#v", snapshot)
	}
	if _, ok := breaker.Strike(requestB, router.FailureServer, 0); !ok {
		t.Fatal("request B failure was not settled")
	}
	if snapshot = breaker.Snapshot()[target]; snapshot.State != router.CircuitOpen || snapshot.OpenCount != 2 {
		t.Fatalf("request B failure did not reopen circuit: %#v", snapshot)
	}
}

func TestBreakerPermitSettlementIsIdempotentAndReservationSpecific(t *testing.T) {
	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
		options.HalfOpenProbes = 2
		options.CloseSuccesses = 2
	})
	target := router.TargetID("pro:gpt-5.5")
	opener, ok := breaker.Attempt(target)
	if _, settled := breaker.Strike(opener, router.FailureServer, 0); !ok || !settled {
		t.Fatal("opening request was not settled")
	}
	clock.Advance(10 * time.Second)
	first, firstOK := breaker.Attempt(target)
	second, secondOK := breaker.Attempt(target)
	if !firstOK || !secondOK {
		t.Fatal("configured half-open reservations were not admitted")
	}
	other := newTestBreaker(t, clock, nil)
	if other.Release(first) {
		t.Fatal("permit was accepted by a different breaker")
	}
	if !breaker.Release(first) || breaker.Release(first) {
		t.Fatal("release was not idempotent")
	}
	if got := breaker.Snapshot()[target].HalfOpenInFlight; got != 1 {
		t.Fatalf("release consumed wrong reservations: %d", got)
	}
	if _, ok := breaker.Strike(second, router.FailureServer, 0); !ok {
		t.Fatal("strike was not settled")
	}
	if _, ok := breaker.Strike(second, router.FailureServer, 0); ok {
		t.Fatal("strike was not idempotent")
	}
}

func TestBreakerRejectsNonFiniteMathAndSaturatesAtMaxDuration(t *testing.T) {
	invalid := []router.BreakerOptions{
		{BackoffFactor: math.NaN()},
		{BackoffFactor: math.Inf(1)},
		{JitterFraction: math.NaN()},
		{JitterFraction: math.Inf(1)},
	}
	for _, options := range invalid {
		if _, err := router.NewBreaker(options); err == nil {
			t.Fatalf("NewBreaker(%#v) accepted non-finite math", options)
		}
	}

	clock := newFakeClock()
	breaker := newTestBreaker(t, clock, func(options *router.BreakerOptions) {
		options.StrikeThreshold = 1
		options.OpenDuration = 10 * time.Second
		options.MaxOpenDuration = time.Duration(math.MaxInt64)
		options.BackoffFactor = math.MaxFloat64
	})
	target := router.TargetID("pro:gpt-5.5")
	permit, ok := breaker.Attempt(target)
	if _, settled := breaker.Strike(permit, router.FailureServer, 0); !ok || !settled {
		t.Fatal("first saturated strike was not settled")
	}
	snapshot := breaker.Snapshot()[target]
	if snapshot.RetryAfter <= 0 || snapshot.OpenUntil.Before(clock.Now()) {
		t.Fatalf("duration wrapped on first open: %#v", snapshot)
	}
	clock.Advance(10 * time.Second)
	second := mustAttempt(t, breaker, target)
	if _, ok := breaker.Strike(second, router.FailureServer, 0); !ok {
		t.Fatal("second saturated strike was not settled")
	}
	snapshot = breaker.Snapshot()[target]
	if snapshot.RetryAfter != time.Duration(math.MaxInt64) {
		t.Fatalf("saturated RetryAfter = %s, want MaxInt64 duration", snapshot.RetryAfter)
	}
}
