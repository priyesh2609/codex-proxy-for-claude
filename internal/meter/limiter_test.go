package meter

import (
	"math"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

func testLimits(t *testing.T, globalConcurrency, globalRPM, proConcurrency, proRPM, enterpriseConcurrency, enterpriseRPM int) Limits {
	t.Helper()
	limits, err := LimitsFromConfig(config.Config{
		Settings: config.Settings{RateLimits: config.RateLimits{
			GlobalConcurrency: globalConcurrency,
			GlobalRPM:         globalRPM,
		}},
		Subscriptions: []config.Subscription{
			{Name: string(credentials.Pro), ConcurrencyLimit: proConcurrency, RPMLimit: proRPM},
			{Name: string(credentials.Enterprise), ConcurrencyLimit: enterpriseConcurrency, RPMLimit: enterpriseRPM},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return limits
}

func TestLimiterEnforcesAtomicGlobalAndSubscriptionConcurrency(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	limiter := NewLimiter(LimiterOptions{Now: clock.Now})
	limits := testLimits(t, 2, 0, 1, 0, 0, 0)

	proLease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed || proLease == nil {
		t.Fatalf("first Pro acquire = %#v, lease=%v", decision, proLease)
	}
	if lease, got := limiter.Acquire(credentials.Pro, limits); got.Allowed || lease != nil || got.RetryAfter != time.Second {
		t.Fatalf("second Pro acquire = %#v, lease=%v; want concurrency denial", got, lease)
	}
	enterpriseLease, decision := limiter.Acquire(credentials.Enterprise, limits)
	if !decision.Allowed || enterpriseLease == nil {
		t.Fatalf("Enterprise acquire = %#v, lease=%v", decision, enterpriseLease)
	}
	if lease, got := limiter.Acquire(credentials.Enterprise, limits); got.Allowed || lease != nil || got.RetryAfter != time.Second {
		t.Fatalf("global concurrency acquire = %#v, lease=%v; want denial", got, lease)
	}

	proLease.Release()
	proLease.Release()
	replacement, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed || replacement == nil {
		t.Fatalf("Pro acquire after idempotent release = %#v, lease=%v", decision, replacement)
	}
	replacement.Release()
	enterpriseLease.Release()
}

func TestLimiterAvailableDoesNotConsumeAndSubscriptionsHaveIndependentRPM(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	limiter := NewLimiter(LimiterOptions{Now: clock.Now})
	limits := testLimits(t, 0, 0, 0, 1, 0, 1)

	for range 3 {
		if got := limiter.Available(credentials.Pro, limits); !got.Allowed {
			t.Fatalf("non-consuming availability check = %#v", got)
		}
	}
	proLease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed {
		t.Fatalf("Pro acquire = %#v", decision)
	}
	proLease.Release()
	if lease, got := limiter.Acquire(credentials.Pro, limits); got.Allowed || lease != nil {
		t.Fatalf("second Pro RPM acquire = %#v, lease=%v; want denial", got, lease)
	}
	enterpriseLease, decision := limiter.Acquire(credentials.Enterprise, limits)
	if !decision.Allowed || enterpriseLease == nil {
		t.Fatalf("Enterprise must remain independent: %#v", decision)
	}
	enterpriseLease.Release()
}

func TestLimiterRPMSnapshotIsReadOnlyRaceSafeAndWindowAware(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC)}
	limiter := NewLimiter(LimiterOptions{Now: clock.Now, RPMWindow: time.Minute})
	limits := testLimits(t, 0, 0, 0, 1, 0, 3)

	before, ok := limiter.RPMSnapshot(credentials.Pro, limits)
	if !ok || before.Limit != 1 || before.Used != 0 {
		t.Fatalf("initial Pro snapshot = %#v ok=%t", before, ok)
	}
	if len(limiter.subscriptions) != 0 {
		t.Fatal("read-only snapshot allocated limiter state")
	}
	lease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed || lease == nil {
		t.Fatalf("Pro acquire = %#v lease=%v", decision, lease)
	}
	lease.Release()
	after, ok := limiter.RPMSnapshot(credentials.Pro, limits)
	if !ok || after.Limit != 1 || after.Used != 1 {
		t.Fatalf("used Pro snapshot = %#v ok=%t", after, ok)
	}

	clock.Advance(time.Minute)
	expired, ok := limiter.RPMSnapshot(credentials.Pro, limits)
	if !ok || expired.Limit != 1 || expired.Used != 0 {
		t.Fatalf("expired Pro snapshot = %#v ok=%t", expired, ok)
	}
	if limiter.subscriptions[credentials.Pro].rpm.used != 1 {
		t.Fatal("snapshot refreshed or consumed the stored RPM bucket")
	}
	if _, ok := limiter.RPMSnapshot("unknown", limits); ok {
		t.Fatal("snapshot accepted unknown subscription")
	}
}

func TestLimiterRPMSnapshotIsSafeDuringConcurrentAcquires(t *testing.T) {
	limiter := NewLimiter(LimiterOptions{})
	limits := testLimits(t, 0, 0, 0, 10_000, 0, 10_000)
	var workers sync.WaitGroup
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 100 {
				lease, decision := limiter.Acquire(credentials.Pro, limits)
				if !decision.Allowed || lease == nil {
					t.Errorf("concurrent acquire = %#v lease=%v", decision, lease)
					return
				}
				lease.Release()
			}
		}()
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 100 {
				snapshot, ok := limiter.RPMSnapshot(credentials.Pro, limits)
				if !ok || snapshot.Limit != 10_000 || snapshot.Used < 0 || snapshot.Used > 10_000 {
					t.Errorf("concurrent snapshot = %#v ok=%t", snapshot, ok)
					return
				}
			}
		}()
	}
	workers.Wait()
}

func TestLimiterFailedAcquireConsumesNoGlobalOrSubscriptionRPM(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	limiter := NewLimiter(LimiterOptions{Now: clock.Now})
	limits := testLimits(t, 1, 3, 1, 1, 0, 0)

	proLease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed {
		t.Fatalf("first acquire = %#v", decision)
	}
	if lease, got := limiter.Acquire(credentials.Enterprise, limits); got.Allowed || lease != nil {
		t.Fatalf("concurrency-blocked acquire = %#v, lease=%v", got, lease)
	}
	proLease.Release()

	// This fails at Pro's RPM limit. Neither failure may consume global RPM.
	if lease, got := limiter.Acquire(credentials.Pro, limits); got.Allowed || lease != nil {
		t.Fatalf("subscription-RPM-blocked acquire = %#v, lease=%v", got, lease)
	}
	for attempt := 0; attempt < 2; attempt++ {
		lease, got := limiter.Acquire(credentials.Enterprise, limits)
		if !got.Allowed || lease == nil {
			t.Fatalf("Enterprise acquire %d = %#v, lease=%v; failed acquires consumed RPM", attempt+1, got, lease)
		}
		lease.Release()
	}
	if lease, got := limiter.Acquire(credentials.Enterprise, limits); got.Allowed || lease != nil {
		t.Fatalf("fourth successful global-RPM acquire = %#v, lease=%v; want denial", got, lease)
	}
}

func TestLimiterRetryAfterIsClockDrivenRoundedAndBounded(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	limiter := NewLimiter(LimiterOptions{Now: clock.Now})
	limits := testLimits(t, 0, 1, 0, 0, 0, 0)

	lease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed {
		t.Fatalf("first acquire = %#v", decision)
	}
	lease.Release()
	if _, got := limiter.Acquire(credentials.Enterprise, limits); got.RetryAfter != time.Minute {
		t.Fatalf("retry after at start = %v, want 1m", got.RetryAfter)
	}
	clock.Advance(30*time.Second + 200*time.Millisecond)
	if _, got := limiter.Acquire(credentials.Enterprise, limits); got.RetryAfter != 30*time.Second {
		t.Fatalf("retry after with fractional second = %v, want ceiling 30s", got.RetryAfter)
	}
	clock.Advance(30 * time.Second)
	if lease, got := limiter.Acquire(credentials.Enterprise, limits); !got.Allowed || lease == nil {
		t.Fatalf("acquire after RPM window = %#v, lease=%v", got, lease)
	} else {
		lease.Release()
	}
}

func TestLimiterResetInvalidatesOldLeasesWithoutFreeingNewOnes(t *testing.T) {
	limiter := NewLimiter(LimiterOptions{})
	limits := testLimits(t, 1, 0, 0, 0, 0, 0)
	oldLease, decision := limiter.Acquire(credentials.Pro, limits)
	if !decision.Allowed {
		t.Fatalf("old acquire = %#v", decision)
	}
	limiter.Reset()
	newLease, decision := limiter.Acquire(credentials.Enterprise, limits)
	if !decision.Allowed {
		t.Fatalf("new acquire = %#v", decision)
	}
	oldLease.Release()
	if lease, got := limiter.Acquire(credentials.Pro, limits); got.Allowed || lease != nil {
		t.Fatalf("stale release freed current generation: %#v, lease=%v", got, lease)
	}
	newLease.Release()
}

func TestLimiterConcurrentAcquireNeverOversubscribes(t *testing.T) {
	limiter := NewLimiter(LimiterOptions{})
	limits := testLimits(t, 7, 0, 7, 0, 0, 0)
	start := make(chan struct{})
	leases := make(chan *Lease, 200)
	var wait sync.WaitGroup
	for range 200 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			if lease, decision := limiter.Acquire(credentials.Pro, limits); decision.Allowed {
				leases <- lease
			}
		}()
	}
	close(start)
	wait.Wait()
	close(leases)

	var acquired []*Lease
	for lease := range leases {
		acquired = append(acquired, lease)
	}
	if len(acquired) != 7 {
		t.Fatalf("concurrent successes = %d, want exactly 7", len(acquired))
	}
	for _, lease := range acquired {
		lease.Release()
	}
}

func TestLimiterConcurrentRPMAndLeaseReleaseAreRaceSafe(t *testing.T) {
	limiter := NewLimiter(LimiterOptions{})
	rpmLimits := testLimits(t, 0, 7, 0, 7, 0, 0)
	start := make(chan struct{})
	results := make(chan bool, 200)
	var wait sync.WaitGroup
	for range 200 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			lease, decision := limiter.Acquire(credentials.Pro, rpmLimits)
			results <- decision.Allowed
			if lease != nil {
				lease.Release()
			}
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for allowed := range results {
		if allowed {
			successes++
		}
	}
	if successes != 7 {
		t.Fatalf("concurrent RPM successes = %d, want exactly 7", successes)
	}

	limiter.Reset()
	concurrencyLimits := testLimits(t, 1, 0, 1, 0, 0, 0)
	lease, decision := limiter.Acquire(credentials.Pro, concurrencyLimits)
	if !decision.Allowed {
		t.Fatalf("release-race setup acquire = %#v", decision)
	}
	for range 100 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			lease.Release()
		}()
	}
	wait.Wait()
	replacement, decision := limiter.Acquire(credentials.Pro, concurrencyLimits)
	if !decision.Allowed || replacement == nil {
		t.Fatalf("replacement after release race = %#v, lease=%v", decision, replacement)
	}
	if extra, got := limiter.Acquire(credentials.Pro, concurrencyLimits); got.Allowed || extra != nil {
		t.Fatalf("concurrent releases freed more than one slot: %#v, lease=%v", got, extra)
	}
	replacement.Release()
}

func TestLimiterRejectsUnlimitedConcurrencyCounterOverflow(t *testing.T) {
	limiter := NewLimiter(LimiterOptions{})
	limits := testLimits(t, 0, 0, 0, 0, 0, 0)
	limiter.globalInFlight = math.MaxInt
	limiter.subscriptions[credentials.Pro] = &subscriptionState{inFlight: math.MaxInt}

	lease, decision := limiter.Acquire(credentials.Pro, limits)
	if decision.Allowed || decision.Reason != LimitInvalid || lease != nil {
		t.Fatalf("overflowing acquire = %#v, lease=%v; want invalid denial", decision, lease)
	}
	if limiter.globalInFlight != math.MaxInt || limiter.subscriptions[credentials.Pro].inFlight != math.MaxInt {
		t.Fatal("overflowing acquire mutated concurrency counters")
	}
}

func TestLimitsFromConfigRejectsInvalidDefinitionsAndAcceptsMaxInt(t *testing.T) {
	cases := []config.Config{
		{Settings: config.Settings{RateLimits: config.RateLimits{GlobalConcurrency: -1}}},
		{Settings: config.Settings{RateLimits: config.RateLimits{GlobalRPM: -1}}},
		{Subscriptions: []config.Subscription{{Name: "other"}}},
		{Subscriptions: []config.Subscription{{Name: "pro"}, {Name: "pro"}}},
		{Subscriptions: []config.Subscription{{Name: "pro", ConcurrencyLimit: -1}}},
		{Subscriptions: []config.Subscription{{Name: "pro", RPMLimit: -1}}},
	}
	for index, cfg := range cases {
		if _, err := LimitsFromConfig(cfg); err == nil {
			t.Errorf("invalid config %d succeeded", index)
		}
	}
	limits, err := LimitsFromConfig(config.Config{
		Settings:      config.Settings{RateLimits: config.RateLimits{GlobalConcurrency: math.MaxInt, GlobalRPM: math.MaxInt}},
		Subscriptions: []config.Subscription{{Name: "pro", ConcurrencyLimit: math.MaxInt, RPMLimit: math.MaxInt}},
	})
	if err != nil {
		t.Fatalf("maximum representable limits rejected: %v", err)
	}
	limiter := NewLimiter(LimiterOptions{})
	if lease, got := limiter.Acquire(credentials.Enterprise, limits); got.Allowed || lease != nil || got.Reason != LimitInvalid {
		t.Fatalf("unconfigured subscription acquire = %#v, lease=%v", got, lease)
	}
}
