package transition

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

// Fixed store rejections. Both map to a local 429 with Retry-After: 1 before
// any upstream dispatch.
const (
	// ErrSessionBusy: the session gate already has its maximum queued waiters.
	ErrSessionBusy provider.Error = "session_busy"
	// ErrSessionCapacity: every session entry is referenced, so a new
	// stateful session cannot be tracked (it is never run untracked).
	ErrSessionCapacity provider.Error = "session_capacity_exhausted"
)

// sessionKey is the transition identity: local client-key ID plus the
// canonical x-claude-code-session-id plus the validated
// X-Claude-Code-Agent-Id ("" for the main thread, spec amendment S115). No
// OAuth or account identity is part of it.
type sessionKey struct{ clientKey, session, agent string }

// bridgeBuf is one validated handoff document. buf is the owned summary
// buffer transferred from the generator; doc is the validated sub-slice.
// reserved is the byte count charged to the store for it.
type bridgeBuf struct {
	buf      []byte
	doc      []byte
	anchor   Anchor
	reserved int64
}

func (b *bridgeBuf) zero() {
	clear(b.buf)
	b.buf, b.doc = nil, nil
}

// pendingTransition is the not-yet-accepted handoff for one exact transition
// key. candidate nil is the explicit none.
type pendingTransition struct {
	key        [32]byte
	generation uint64
	candidate  *bridgeBuf
}

// sessionState is the committed binding, generation, active bridge (active
// or suspended; suspension is decided per request by the anchor), and the
// pending transition.
type sessionState struct {
	bound      bool
	binding    provider.Binding
	generation uint64
	bridge     *bridgeBuf
	pending    *pendingTransition
}

type waiter struct {
	ready   chan struct{}
	granted bool
}

// entry is one session. Structural fields (refs, gate, LRU, lastUsed) are
// guarded by store.mu. Transition state st is guarded by mu, the per-session
// transition lock; the lock order is always entry.mu before store.mu.
// Every accessor of st holds a pin (refs), so an entry is never evicted
// while its state is in use.
type entry struct {
	key      sessionKey
	elem     *list.Element
	refs     int // pins: gate holder, queued waiters, and count snapshots
	held     bool
	waiters  []*waiter
	lastUsed time.Time

	mu sync.Mutex
	st sessionState
}

type storeLimits struct {
	maxEntries int
	maxBytes   int64
	ttl        time.Duration
	maxWaiters int
}

// store is the bounded in-memory session table: at most maxEntries entries
// and maxBytes of bridge plus candidate storage, sliding idle TTL, and LRU
// eviction that never selects a referenced entry.
type store struct {
	limits storeLimits
	now    func() time.Time

	mu      sync.Mutex
	entries map[sessionKey]*entry
	lru     *list.List // front is most recently used
	bytes   int64      // active bridges plus pending candidate reservations

	ops atomic.Int64 // every store entry point; tests prove the stateless branch never touches it
}

func newStore(limits storeLimits, now func() time.Time) *store {
	return &store{limits: limits, now: now, entries: make(map[sessionKey]*entry), lru: list.New()}
}

func (s *store) expiredLocked(e *entry, now time.Time) bool {
	return e.refs == 0 && now.Sub(e.lastUsed) > s.limits.ttl
}

// evictLocked removes an unreferenced entry and zeroes its state. The
// caller holds s.mu; no one holds e.mu because e has no pin.
func (s *store) evictLocked(e *entry) {
	if e.refs != 0 {
		panic("transition: evicting a referenced entry")
	}
	if b := e.st.bridge; b != nil {
		s.bytes -= b.reserved
		b.zero()
	}
	if p := e.st.pending; p != nil && p.candidate != nil {
		s.bytes -= p.candidate.reserved
		p.candidate.zero()
	}
	e.st = sessionState{}
	s.lru.Remove(e.elem)
	delete(s.entries, e.key)
}

// sweepExpiredLocked evicts every unreferenced entry whose sliding TTL has
// passed. The LRU list is ordered by lastUsed (only touchLocked changes
// either), so the walk from the back stops at the first unexpired entry;
// referenced entries are skipped, never evicted.
func (s *store) sweepExpiredLocked(now time.Time) {
	for el := s.lru.Back(); el != nil; {
		e, prev := el.Value.(*entry), el.Prev()
		if now.Sub(e.lastUsed) <= s.limits.ttl {
			return
		}
		if e.refs == 0 {
			s.evictLocked(e)
		}
		el = prev
	}
}

// evictOneLocked evicts the least recently used unreferenced entry other
// than keep and reports whether it found one.
func (s *store) evictOneLocked(keep *entry) bool {
	for el := s.lru.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); e != keep && e.refs == 0 {
			s.evictLocked(e)
			return true
		}
	}
	return false
}

// acquire pins the session entry (creating it if needed) and takes its
// inference gate, queueing as one of at most maxWaiters waiters. On return
// without error the caller owns one pin and the gate; it must call
// releaseGate and unpin exactly once each.
func (s *store) acquire(ctx context.Context, key sessionKey) (*entry, error) {
	s.ops.Add(1)
	s.mu.Lock()
	now := s.now()
	s.sweepExpiredLocked(now)
	e := s.entries[key]
	if e != nil && s.expiredLocked(e, now) {
		s.evictLocked(e)
		e = nil
	}
	if e == nil {
		for len(s.entries) >= s.limits.maxEntries {
			if !s.evictOneLocked(nil) {
				s.mu.Unlock()
				return nil, ErrSessionCapacity
			}
		}
		e = &entry{key: key, lastUsed: now}
		e.elem = s.lru.PushFront(e)
		s.entries[key] = e
	}
	if !e.held {
		e.held = true
		e.refs++
		s.touchLocked(e, now)
		s.mu.Unlock()
		return e, nil
	}
	if len(e.waiters) >= s.limits.maxWaiters {
		s.mu.Unlock()
		return nil, ErrSessionBusy
	}
	w := &waiter{ready: make(chan struct{})}
	e.waiters = append(e.waiters, w)
	e.refs++
	s.touchLocked(e, now)
	s.mu.Unlock()

	select {
	case <-w.ready:
		return e, nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	if w.granted {
		// The gate was handed over concurrently: pass it on.
		s.mu.Unlock()
		s.releaseGate(e)
	} else {
		for i, q := range e.waiters {
			if q == w {
				e.waiters = append(e.waiters[:i], e.waiters[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}
	s.unpin(e, false)
	return nil, ctx.Err()
}

func (s *store) touchLocked(e *entry, now time.Time) {
	e.lastUsed = now
	s.lru.MoveToFront(e.elem)
}

// releaseGate hands the gate to the oldest waiter, or frees it.
func (s *store) releaseGate(e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(e.waiters) > 0 {
		w := e.waiters[0]
		e.waiters[0] = nil
		e.waiters = e.waiters[1:]
		w.granted = true
		close(w.ready)
		return
	}
	e.held = false
}

// unpin drops one pin. An inference release refreshes the sliding TTL and
// LRU position; a count snapshot (touch=false) never does.
func (s *store) unpin(e *entry, touch bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.refs--
	if e.refs < 0 {
		panic("transition: negative pin count")
	}
	if touch {
		s.touchLocked(e, s.now())
	}
}

// pinExisting pins an existing, unexpired entry for a count snapshot without
// creating it or changing its TTL or LRU position. It returns nil when there
// is no live entry.
func (s *store) pinExisting(key sessionKey) *entry {
	s.ops.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil || s.expiredLocked(e, s.now()) {
		return nil
	}
	e.refs++
	return e
}

// reserve charges n bytes, evicting only unreferenced LRU entries. It
// reports false, charging nothing, when referenced entries occupy the bound.
func (s *store) reserve(n int64, self *entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > s.limits.maxBytes {
		return false
	}
	for s.bytes+n > s.limits.maxBytes {
		if !s.evictOneLocked(self) {
			return false
		}
	}
	s.bytes += n
	return true
}

// release returns n reserved bytes.
func (s *store) release(n int64) {
	s.mu.Lock()
	s.bytes -= n
	if s.bytes < 0 {
		s.mu.Unlock()
		panic("transition: negative reservation")
	}
	s.mu.Unlock()
}
