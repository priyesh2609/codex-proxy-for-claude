package meter

import (
	"errors"
	"math"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
)

const (
	defaultRPMWindow = time.Minute
	concurrencyRetry = time.Second
	maxRetryAfter    = time.Minute
)

type SubscriptionLimits struct {
	Concurrency int
	RPM         int
}

// Limits is an immutable snapshot of the configured limiter values.
type Limits struct {
	globalConcurrency int
	globalRPM         int
	subscriptions     map[credentials.Subscription]SubscriptionLimits
}

func LimitsFromConfig(cfg config.Config) (Limits, error) {
	if cfg.Settings.RateLimits.GlobalConcurrency < 0 || cfg.Settings.RateLimits.GlobalRPM < 0 {
		return Limits{}, errors.New("global rate limits must be non-negative")
	}
	limits := Limits{
		globalConcurrency: cfg.Settings.RateLimits.GlobalConcurrency,
		globalRPM:         cfg.Settings.RateLimits.GlobalRPM,
		subscriptions:     make(map[credentials.Subscription]SubscriptionLimits, len(cfg.Subscriptions)),
	}
	for _, configured := range cfg.Subscriptions {
		subscription := credentials.Subscription(configured.Name)
		if subscription != credentials.Pro && subscription != credentials.Enterprise {
			return Limits{}, errors.New("unknown subscription in rate limits")
		}
		if configured.ConcurrencyLimit < 0 || configured.RPMLimit < 0 {
			return Limits{}, errors.New("subscription rate limits must be non-negative")
		}
		if _, duplicate := limits.subscriptions[subscription]; duplicate {
			return Limits{}, errors.New("duplicate subscription in rate limits")
		}
		limits.subscriptions[subscription] = SubscriptionLimits{
			Concurrency: configured.ConcurrencyLimit,
			RPM:         configured.RPMLimit,
		}
	}
	return limits, nil
}

type LimitReason string

const (
	LimitNone                    LimitReason = ""
	LimitInvalid                 LimitReason = "invalid"
	LimitGlobalConcurrency       LimitReason = "global_concurrency"
	LimitSubscriptionConcurrency LimitReason = "subscription_concurrency"
	LimitGlobalRPM               LimitReason = "global_rpm"
	LimitSubscriptionRPM         LimitReason = "subscription_rpm"
)

type Decision struct {
	Allowed    bool
	RetryAfter time.Duration
	Reason     LimitReason
}

// RPMSnapshot is a read-only view of one subscription's current RPM window.
// A zero limit means unlimited; Used is then always zero because unlimited
// requests are not counted by the limiter.
type RPMSnapshot struct {
	Limit int
	Used  int
}

type LimiterOptions struct {
	Now       func() time.Time
	RPMWindow time.Duration
}

type rpmBucket struct {
	windowStart time.Time
	used        int
}

type subscriptionState struct {
	inFlight int
	rpm      rpmBucket
}

// Limiter owns all concurrency and RPM state for one running proxy instance.
type Limiter struct {
	mu             sync.Mutex
	now            func() time.Time
	rpmWindow      time.Duration
	generation     uint64
	globalInFlight int
	globalRPM      rpmBucket
	subscriptions  map[credentials.Subscription]*subscriptionState
}

func NewLimiter(options LimiterOptions) *Limiter {
	now := options.Now
	if now == nil {
		now = time.Now
	}
	window := options.RPMWindow
	if window <= 0 {
		window = defaultRPMWindow
	}
	return &Limiter{
		now:           now,
		rpmWindow:     window,
		subscriptions: make(map[credentials.Subscription]*subscriptionState, 2),
	}
}

// Available reports the result of an acquire without consuming RPM or a
// concurrency slot.
func (l *Limiter) Available(subscription credentials.Subscription, limits Limits) Decision {
	if l == nil {
		return Decision{Reason: LimitInvalid}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.decisionLocked(subscription, limits, l.now())
}

// RPMSnapshot reports the configured subscription limit and logically current
// usage without allocating state, consuming a request, or refreshing an
// expired bucket.
func (l *Limiter) RPMSnapshot(subscription credentials.Subscription, limits Limits) (RPMSnapshot, bool) {
	if l == nil {
		return RPMSnapshot{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	configured, ok := limits.subscriptions[subscription]
	if !ok || (subscription != credentials.Pro && subscription != credentials.Enterprise) {
		return RPMSnapshot{}, false
	}
	snapshot := RPMSnapshot{Limit: configured.RPM}
	state := l.subscriptions[subscription]
	if configured.RPM == 0 || state == nil || state.rpm.windowStart.IsZero() {
		return snapshot, true
	}
	now := l.now()
	if now.Before(state.rpm.windowStart.Add(l.rpmWindow)) {
		snapshot.Used = state.rpm.used
	}
	return snapshot, true
}

// Acquire atomically checks global and per-subscription limits. A successful
// call consumes both RPM counters and returns a concurrency lease.
func (l *Limiter) Acquire(subscription credentials.Subscription, limits Limits) (*Lease, Decision) {
	if l == nil {
		return nil, Decision{Reason: LimitInvalid}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	decision := l.decisionLocked(subscription, limits, now)
	if !decision.Allowed {
		return nil, decision
	}
	state := l.stateLocked(subscription)
	l.globalInFlight++
	state.inFlight++
	consumeRPM(&l.globalRPM, limits.globalRPM, now, l.rpmWindow)
	consumeRPM(&state.rpm, limits.subscriptions[subscription].RPM, now, l.rpmWindow)
	return &Lease{limiter: l, subscription: subscription, generation: l.generation}, decision
}

// Reset drops every in-flight and RPM counter. Leases created before a reset
// cannot release slots acquired in the new generation.
func (l *Limiter) Reset() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.generation++
	l.globalInFlight = 0
	l.globalRPM = rpmBucket{}
	l.subscriptions = make(map[credentials.Subscription]*subscriptionState, 2)
	l.mu.Unlock()
}

func (l *Limiter) decisionLocked(subscription credentials.Subscription, limits Limits, now time.Time) Decision {
	subscriptionLimits, configured := limits.subscriptions[subscription]
	if !configured || (subscription != credentials.Pro && subscription != credentials.Enterprise) {
		return Decision{Reason: LimitInvalid}
	}
	state := l.stateLocked(subscription)
	if (limits.globalConcurrency == 0 && l.globalInFlight == math.MaxInt) ||
		(subscriptionLimits.Concurrency == 0 && state.inFlight == math.MaxInt) {
		return Decision{Reason: LimitInvalid}
	}
	decision := Decision{Allowed: true}
	if limits.globalConcurrency > 0 && l.globalInFlight >= limits.globalConcurrency {
		decision = denied(decision, LimitGlobalConcurrency, concurrencyRetry)
	}
	if subscriptionLimits.Concurrency > 0 && state.inFlight >= subscriptionLimits.Concurrency {
		decision = denied(decision, LimitSubscriptionConcurrency, concurrencyRetry)
	}
	if retry, blocked := rpmRetry(l.globalRPM, limits.globalRPM, now, l.rpmWindow); blocked {
		decision = denied(decision, LimitGlobalRPM, retry)
	}
	if retry, blocked := rpmRetry(state.rpm, subscriptionLimits.RPM, now, l.rpmWindow); blocked {
		decision = denied(decision, LimitSubscriptionRPM, retry)
	}
	return decision
}

func (l *Limiter) stateLocked(subscription credentials.Subscription) *subscriptionState {
	state := l.subscriptions[subscription]
	if state == nil {
		state = &subscriptionState{}
		l.subscriptions[subscription] = state
	}
	return state
}

func denied(current Decision, reason LimitReason, retry time.Duration) Decision {
	retry = boundedRetry(retry)
	if current.Allowed || retry > current.RetryAfter {
		return Decision{RetryAfter: retry, Reason: reason}
	}
	return current
}

func rpmRetry(bucket rpmBucket, limit int, now time.Time, window time.Duration) (time.Duration, bool) {
	if limit == 0 || bucket.used < limit || bucket.windowStart.IsZero() {
		return 0, false
	}
	end := bucket.windowStart.Add(window)
	if !now.Before(end) {
		return 0, false
	}
	return ceilSecond(end.Sub(now)), true
}

func consumeRPM(bucket *rpmBucket, limit int, now time.Time, window time.Duration) {
	if limit == 0 {
		return
	}
	if bucket.windowStart.IsZero() || !now.Before(bucket.windowStart.Add(window)) {
		bucket.windowStart = now
		bucket.used = 0
	}
	bucket.used++
}

func ceilSecond(duration time.Duration) time.Duration {
	if duration <= 0 {
		return time.Second
	}
	seconds := duration / time.Second
	if duration%time.Second != 0 {
		seconds++
	}
	return seconds * time.Second
}

func boundedRetry(duration time.Duration) time.Duration {
	if duration < time.Second {
		return time.Second
	}
	if duration > maxRetryAfter {
		return maxRetryAfter
	}
	return duration
}

// Lease owns one global and one per-subscription concurrency slot.
type Lease struct {
	once         sync.Once
	limiter      *Limiter
	subscription credentials.Subscription
	generation   uint64
}

// Release is safe to call more than once and from any goroutine.
func (l *Lease) Release() {
	if l == nil || l.limiter == nil {
		return
	}
	l.once.Do(func() {
		limiter := l.limiter
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		if limiter.generation != l.generation {
			return
		}
		state := limiter.subscriptions[l.subscription]
		if limiter.globalInFlight > 0 {
			limiter.globalInFlight--
		}
		if state != nil && state.inFlight > 0 {
			state.inFlight--
		}
	})
}
