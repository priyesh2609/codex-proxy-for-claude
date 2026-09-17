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
	openCount         int
	openUntil         time.Time
	halfOpenInFlight  int
	halfOpenSuccesses int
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
	strikeCount     uint64
}

func NewBreaker(options BreakerOptions) (*Breaker, error) {
	if options.StrikeThreshold < 0 || options.OpenDuration < 0 || options.HalfOpenProbes < 0 ||
		options.CloseSuccesses < 0 || options.BackoffFactor < 0 || options.MaxOpenDuration < 0 {
		return nil, errors.New("breaker options must not be negative")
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
// half-open state. Call Success, Strike, or Release for each admitted probe.
func (b *Breaker) Attempt(target TargetID) bool {
	if b == nil || target == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	circuit := b.circuits[target]
	if circuit == nil || circuit.state == CircuitClosed {
		return true
	}
	b.transition(circuit, b.now())
	if circuit.state == CircuitClosed {
		return true
	}
	if circuit.state != CircuitHalfOpen || circuit.halfOpenInFlight >= b.halfOpenProbes {
		return false
	}
	circuit.halfOpenInFlight++
	return true
}

// Release gives back an admitted half-open probe that was not sent upstream.
func (b *Breaker) Release(target TargetID) {
	if b == nil || target == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if circuit := b.circuits[target]; circuit != nil && circuit.state == CircuitHalfOpen && circuit.halfOpenInFlight > 0 {
		circuit.halfOpenInFlight--
	}
}

// Strike records a provider failure. Rate limits open immediately; server and
// transport failures open at the configured threshold, or immediately when a
// half-open probe fails.
func (b *Breaker) Strike(target TargetID, kind FailureKind, retryAfter time.Duration) {
	if b == nil || target == "" || (kind != FailureRateLimit && kind != FailureServer && kind != FailureTransport) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.strikeCount++
	c := b.circuits[target]
	if c == nil {
		c = &circuit{state: CircuitClosed}
		b.circuits[target] = c
	}
	b.transition(c, b.now())
	if c.state == CircuitHalfOpen && c.halfOpenInFlight > 0 {
		c.halfOpenInFlight--
	}
	if kind == FailureRateLimit {
		if retryAfter <= 0 {
			retryAfter = DefaultRateLimitOpen
		}
		b.open(c, kind, retryAfter)
		return
	}
	if c.state == CircuitHalfOpen || c.state == CircuitOpen {
		b.open(c, kind, b.openDuration)
		return
	}
	c.consecutive++
	c.failureKind = kind
	if c.consecutive >= b.strikeThreshold {
		b.open(c, kind, b.openDuration)
	}
}

// Success records a successful request. A closed-state success clears the
// consecutive failure count; enough half-open successes close the circuit.
func (b *Breaker) Success(target TargetID) {
	if b == nil || target == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.circuits[target]
	if c == nil {
		return
	}
	b.transition(c, b.now())
	switch c.state {
	case CircuitClosed:
		c.consecutive = 0
		c.failureKind = ""
	case CircuitHalfOpen:
		if c.halfOpenInFlight == 0 {
			return
		}
		c.halfOpenInFlight--
		c.halfOpenSuccesses++
		if c.halfOpenSuccesses >= b.closeSuccesses {
			*c = circuit{state: CircuitClosed}
		}
	}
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
	b.strikeCount = 0
}

func (b *Breaker) transition(c *circuit, now time.Time) {
	if c.state == CircuitOpen && !now.Before(c.openUntil) {
		c.state = CircuitHalfOpen
		c.halfOpenInFlight = 0
		c.halfOpenSuccesses = 0
	}
}

func (b *Breaker) open(c *circuit, kind FailureKind, base time.Duration) {
	duration := float64(base) * math.Pow(b.backoffFactor, float64(c.openCount))
	if duration > float64(b.maxOpenDuration) || math.IsInf(duration, 1) {
		duration = float64(b.maxOpenDuration)
	}
	random := b.random()
	if math.IsNaN(random) || random < 0 {
		random = 0
	} else if random > 1 {
		random = 1
	}
	duration *= 1 + ((2*random)-1)*b.jitterFraction
	if duration > float64(b.maxOpenDuration) {
		duration = float64(b.maxOpenDuration)
	}
	if duration < 0 {
		duration = 0
	}
	c.state = CircuitOpen
	c.failureKind = kind
	c.consecutive = 0
	c.openCount++
	c.openUntil = b.now().Add(time.Duration(duration))
	c.halfOpenInFlight = 0
	c.halfOpenSuccesses = 0
}
