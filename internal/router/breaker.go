package router

import (
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"time"
)

const DefaultRateLimitOpen = 5 * time.Second

type FailureKind string

const (
	FailureRateLimit FailureKind = "rate_limit"
	FailureServer    FailureKind = "server"
	FailureTransport FailureKind = "transport"
)

type CircuitState string

const (
	CircuitClosed   CircuitState = "closed"
	CircuitOpen     CircuitState = "open"
	CircuitHalfOpen CircuitState = "half_open"
)

type BreakerOptions struct {
	StrikeThreshold int
	OpenDuration    time.Duration
	HalfOpenProbes  int
	CloseSuccesses  int
	BackoffFactor   float64
	MaxOpenDuration time.Duration
	JitterFraction  float64
	Clock           func() time.Time
	Random          func() float64
}

type CircuitSnapshot struct {
	State              CircuitState
	FailureKind        FailureKind
	ConsecutiveStrikes int
	Generation         uint64
	OpenCount          int
	OpenUntil          time.Time
	RetryAfter         time.Duration
	HalfOpenInFlight   int
	HalfOpenSuccesses  int
}

type circuit struct {
	state             CircuitState
	failureKind       FailureKind
	consecutive       int
	generation        uint64
	openCount         int
	openUntil         time.Time
	halfOpenInFlight  int
	halfOpenSuccesses int
}

// Permit is an opaque, single-use admission to one breaker generation. A
// copied permit remains the same admission and cannot be settled twice.
type Permit struct {
	owner      *Breaker
	id         uint64
	target     TargetID
	generation uint64
	probe      bool
}

func (p Permit) Target() TargetID { return p.target }

// AttemptOutcome is opaque evidence of one successfully settled provider
// failure. It remains valid for per-request exclusion until its breaker is
// reset, while a newer live breaker failure may refine its classification.
type AttemptOutcome struct {
	owner      *Breaker
	id         uint64
	epoch      uint64
	target     TargetID
	generation uint64
	kind       FailureKind
	retryUntil time.Time
}

func (o AttemptOutcome) Target() TargetID { return o.target }

type admission struct {
	target     TargetID
	generation uint64
	probe      bool
}

// Breaker maintains independent circuits for each subscription:model target.
// Its injected clock and random source make timing and jitter deterministic in
// tests without introducing process-global state.
type Breaker struct {
	mu              sync.Mutex
	strikeThreshold int
	openDuration    time.Duration
	halfOpenProbes  int
	closeSuccesses  int
	backoffFactor   float64
	maxOpenDuration time.Duration
	jitterFraction  float64
	now             func() time.Time
	random          func() float64
	circuits        map[TargetID]*circuit
	admissions      map[uint64]admission
	nextPermitID    uint64
	strikeCount     uint64
	epoch           uint64
}

func NewBreaker(options BreakerOptions) (*Breaker, error) {
	if options.StrikeThreshold < 0 || options.OpenDuration < 0 || options.HalfOpenProbes < 0 ||
		options.CloseSuccesses < 0 || options.BackoffFactor < 0 || options.MaxOpenDuration < 0 {
		return nil, errors.New("breaker options must not be negative")
	}
	if math.IsNaN(options.BackoffFactor) || math.IsInf(options.BackoffFactor, 0) ||
		math.IsNaN(options.JitterFraction) || math.IsInf(options.JitterFraction, 0) {
		return nil, errors.New("breaker factors must be finite")
	}
	if options.JitterFraction < 0 || options.JitterFraction > 1 {
		return nil, errors.New("breaker jitter fraction must be between zero and one")
	}
	if options.StrikeThreshold == 0 {
		options.StrikeThreshold = 5
	}
	if options.OpenDuration == 0 {
		options.OpenDuration = DefaultRateLimitOpen
	}
	if options.HalfOpenProbes == 0 {
		options.HalfOpenProbes = 1
	}
	if options.CloseSuccesses == 0 {
		options.CloseSuccesses = 1
	}
	if options.BackoffFactor == 0 {
		options.BackoffFactor = 2
	}
	if options.BackoffFactor < 1 {
		return nil, errors.New("breaker backoff factor must be at least one")
	}
	if options.MaxOpenDuration == 0 {
		options.MaxOpenDuration = 120 * time.Second
	}
	if options.Clock == nil {
		options.Clock = time.Now
	}
	if options.Random == nil {
		options.Random = randomFloat64
	}
	return &Breaker{
		strikeThreshold: options.StrikeThreshold,
		openDuration:    options.OpenDuration,
		halfOpenProbes:  options.HalfOpenProbes,
		closeSuccesses:  options.CloseSuccesses,
		backoffFactor:   options.BackoffFactor,
		maxOpenDuration: options.MaxOpenDuration,
		jitterFraction:  options.JitterFraction,
		now:             options.Clock,
		random:          options.Random,
		circuits:        make(map[TargetID]*circuit),
		admissions:      make(map[uint64]admission),
		epoch:           1,
	}, nil
}

func randomFloat64() float64 {
	var value [8]byte
	if _, err := cryptorand.Read(value[:]); err != nil {
		return 0.5
	}
	// Use 53 random bits so every result is exactly representable in [0, 1).
	return float64(binary.LittleEndian.Uint64(value[:])>>11) / (1 << 53)
}

// CanAttempt reports whether a request could currently be admitted without
// reserving one of the bounded half-open probe slots.
func (b *Breaker) CanAttempt(target TargetID) bool {
	if b == nil || target == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	circuit := b.circuits[target]
	if circuit == nil {
		return true
	}
	b.transition(circuit, b.now())
	return circuit.state == CircuitClosed ||
		(circuit.state == CircuitHalfOpen && circuit.halfOpenInFlight < b.halfOpenProbes)
}

// Attempt atomically admits a request, reserving a slot when the target is in
// half-open state. Every admitted permit must be settled exactly once with
// Success, Strike, or Release.
func (b *Breaker) Attempt(target TargetID) (Permit, bool) {
	if b == nil || target == "" {
		return Permit{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.circuits[target]
	if c == nil {
		c = &circuit{state: CircuitClosed}
		b.circuits[target] = c
	}
	b.transition(c, b.now())
	probe := false
	if c.state == CircuitHalfOpen {
		if c.halfOpenInFlight >= b.halfOpenProbes {
			return Permit{}, false
		}
		c.halfOpenInFlight++
		probe = true
	} else if c.state != CircuitClosed {
		return Permit{}, false
	}
	b.nextPermitID++
	if b.nextPermitID == 0 {
		b.nextPermitID++
	}
	permit := Permit{owner: b, id: b.nextPermitID, target: target, generation: c.generation, probe: probe}
	b.admissions[permit.id] = admission{target: target, generation: c.generation, probe: probe}
	return permit, true
}

// Release settles an admission that was not sent upstream and gives back its
// half-open reservation, when present.
func (b *Breaker) Release(permit Permit) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	admission, c, current := b.settle(permit)
	if !current {
		return false
	}
	if admission.probe && c.state == CircuitHalfOpen && c.halfOpenInFlight > 0 {
		c.halfOpenInFlight--
	}
	return true
}

// Strike records a provider failure. Rate limits open immediately; server and
// transport failures open at the configured threshold, or immediately when a
// half-open probe fails.
func (b *Breaker) Strike(permit Permit, kind FailureKind, retryAfter time.Duration) (AttemptOutcome, bool) {
	if b == nil || (kind != FailureRateLimit && kind != FailureServer && kind != FailureTransport) {
		return AttemptOutcome{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	admission, c, current := b.settle(permit)
	if !current {
		return AttemptOutcome{}, false
	}
	b.strikeCount++
	if admission.probe && c.state == CircuitHalfOpen && c.halfOpenInFlight > 0 {
		c.halfOpenInFlight--
	}
	if kind == FailureRateLimit {
		if retryAfter <= 0 {
			retryAfter = DefaultRateLimitOpen
		}
		b.open(c, kind, retryAfter)
		return b.outcome(permit.id, admission, c, kind), true
	}
	if c.state == CircuitHalfOpen || c.state == CircuitOpen {
		b.open(c, kind, b.openDuration)
		return b.outcome(permit.id, admission, c, kind), true
	}
	c.consecutive++
	c.failureKind = kind
	if c.consecutive >= b.strikeThreshold {
		b.open(c, kind, b.openDuration)
	}
	return b.outcome(permit.id, admission, c, kind), true
}

// Success records a successful request. A closed-state success clears the
// consecutive failure count; enough half-open successes close the circuit.
func (b *Breaker) Success(permit Permit) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	admission, c, current := b.settle(permit)
	if !current {
		return false
	}
	switch c.state {
	case CircuitClosed:
		c.consecutive = 0
		c.failureKind = ""
	case CircuitHalfOpen:
		if !admission.probe || c.halfOpenInFlight == 0 {
			return false
		}
		c.halfOpenInFlight--
		c.halfOpenSuccesses++
		if c.halfOpenSuccesses >= b.closeSuccesses {
			generation := c.generation + 1
			*c = circuit{state: CircuitClosed, generation: generation}
		}
	default:
		return false
	}
	return true
}

func (b *Breaker) IsOpen(target TargetID) bool {
	if b == nil || target == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.circuits[target]
	if c == nil {
		return false
	}
	b.transition(c, b.now())
	return c.state == CircuitOpen
}

func (b *Breaker) Snapshot() map[TargetID]CircuitSnapshot {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	snapshot := make(map[TargetID]CircuitSnapshot, len(b.circuits))
	for target, c := range b.circuits {
		b.transition(c, now)
		var retryAfter time.Duration
		if c.state == CircuitOpen && c.openUntil.After(now) {
			retryAfter = c.openUntil.Sub(now)
		}
		snapshot[target] = CircuitSnapshot{
			State:              c.state,
			FailureKind:        c.failureKind,
			ConsecutiveStrikes: c.consecutive,
			Generation:         c.generation,
			OpenCount:          c.openCount,
			OpenUntil:          c.openUntil,
			RetryAfter:         retryAfter,
			HalfOpenInFlight:   c.halfOpenInFlight,
			HalfOpenSuccesses:  c.halfOpenSuccesses,
		}
	}
	return snapshot
}

func (b *Breaker) StrikeCount() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.strikeCount
}

// Reset closes every circuit and resets cumulative diagnostic counters.
func (b *Breaker) Reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.circuits = make(map[TargetID]*circuit)
	b.admissions = make(map[uint64]admission)
	b.strikeCount = 0
	b.epoch++
	if b.epoch == 0 {
		b.epoch++
	}
}

func (b *Breaker) outcome(id uint64, admission admission, c *circuit, kind FailureKind) AttemptOutcome {
	outcome := AttemptOutcome{
		owner:      b,
		id:         id,
		epoch:      b.epoch,
		target:     admission.target,
		generation: c.generation,
		kind:       kind,
	}
	if kind == FailureRateLimit {
		outcome.retryUntil = c.openUntil
	}
	return outcome
}

// classifyOutcome validates immutable request history and then overlays any
// currently active breaker failure. A concurrent recovery cannot erase that a
// request already attempted the target, while a newer failure still wins.
func (b *Breaker) classifyOutcome(outcome AttemptOutcome) (TargetID, FailureKind, time.Duration, bool) {
	if b == nil || outcome.owner != b || outcome.id == 0 || outcome.target == "" ||
		(outcome.kind != FailureRateLimit && outcome.kind != FailureServer && outcome.kind != FailureTransport) {
		return "", "", 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if outcome.epoch != b.epoch {
		return "", "", 0, false
	}
	now := b.now()
	kind := outcome.kind
	retryAfter := remainingDuration(outcome.retryUntil, now)
	if c := b.circuits[outcome.target]; c != nil {
		b.transition(c, now)
		if c.generation >= outcome.generation &&
			(c.failureKind == FailureRateLimit || c.failureKind == FailureServer || c.failureKind == FailureTransport) {
			kind = c.failureKind
			retryAfter = 0
			if kind == FailureRateLimit && c.state == CircuitOpen {
				retryAfter = remainingDuration(c.openUntil, now)
			}
		}
	}
	return outcome.target, kind, retryAfter, true
}

func remainingDuration(until, now time.Time) time.Duration {
	if until.After(now) {
		return until.Sub(now)
	}
	return 0
}

func (b *Breaker) settle(permit Permit) (admission, *circuit, bool) {
	if permit.owner != b || permit.id == 0 {
		return admission{}, nil, false
	}
	recorded, ok := b.admissions[permit.id]
	if !ok || recorded.target != permit.target || recorded.generation != permit.generation || recorded.probe != permit.probe {
		return admission{}, nil, false
	}
	delete(b.admissions, permit.id)
	c := b.circuits[recorded.target]
	if c == nil || c.generation != recorded.generation {
		return recorded, c, false
	}
	return recorded, c, true
}

func (b *Breaker) transition(c *circuit, now time.Time) {
	if c.state == CircuitOpen && !now.Before(c.openUntil) {
		c.state = CircuitHalfOpen
		c.halfOpenInFlight = 0
		c.halfOpenSuccesses = 0
	}
}

func (b *Breaker) open(c *circuit, kind FailureKind, base time.Duration) {
	duration := boundedOpenDuration(base, b.maxOpenDuration, c.openCount, b.backoffFactor, b.jitterFraction, b.random())
	c.generation++
	c.state = CircuitOpen
	c.failureKind = kind
	c.consecutive = 0
	c.openCount++
	c.openUntil = b.now().Add(duration)
	c.halfOpenInFlight = 0
	c.halfOpenSuccesses = 0
}

func boundedOpenDuration(base, maximum time.Duration, exponent int, factor, jitterFraction, random float64) time.Duration {
	if base <= 0 || maximum <= 0 {
		return 0
	}
	duration := float64(base)
	limit := float64(maximum)
	backoff := math.Pow(factor, float64(exponent))
	if math.IsInf(backoff, 1) || duration >= limit/backoff {
		duration = limit
	} else {
		duration *= backoff
	}
	if math.IsNaN(random) || math.IsInf(random, 0) {
		random = 0.5
	} else if random < 0 {
		random = 0
	} else if random > 1 {
		random = 1
	}
	jitter := 1 + ((2*random)-1)*jitterFraction
	if jitter <= 0 {
		return 0
	}
	if duration >= limit/jitter {
		return maximum
	}
	duration *= jitter
	if duration >= limit {
		return maximum
	}
	converted := time.Duration(duration)
	if converted < 0 {
		return maximum
	}
	return converted
}
