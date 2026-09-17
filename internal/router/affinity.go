package router

import (
	"container/list"
	"errors"
	"sync"
	"time"
)

const DefaultAffinityCapacity = 4096

type AffinityOptions struct {
	TTL      time.Duration
	Capacity int
	Clock    func() time.Time
}

type affinityEntry struct {
	sessionID  string
	target     TargetID
	lastAccess time.Time
}

// Affinity is a concurrency-safe, idle-TTL LRU mapping from a client session
// to its most recently selected multi-target route.
type Affinity struct {
	mu       sync.Mutex
	ttl      time.Duration
	capacity int
	now      func() time.Time
	entries  map[string]*list.Element
	lru      *list.List
}

func NewAffinity(options AffinityOptions) (*Affinity, error) {
	if options.TTL <= 0 {
		return nil, errors.New("affinity TTL must be positive")
	}
	if options.Capacity < 0 {
		return nil, errors.New("affinity capacity must not be negative")
	}
	if options.Capacity == 0 {
		options.Capacity = DefaultAffinityCapacity
	}
	if options.Clock == nil {
		options.Clock = time.Now
	}
	return &Affinity{
		ttl:      options.TTL,
		capacity: options.Capacity,
		now:      options.Clock,
		entries:  make(map[string]*list.Element, options.Capacity),
		lru:      list.New(),
	}, nil
}

func (a *Affinity) Get(sessionID string) (TargetID, bool) {
	if a == nil || sessionID == "" {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.pruneExpired(now)
	element, ok := a.entries[sessionID]
	if !ok {
		return "", false
	}
	entry := element.Value.(*affinityEntry)
	entry.lastAccess = now
	a.lru.MoveToFront(element)
	return entry.target, true
}

// Peek returns the current target without extending its idle lifetime or
// changing LRU order. It is intended for stateless advisory operations such as
// token counting.
func (a *Affinity) Peek(sessionID string) (TargetID, bool) {
	if a == nil || sessionID == "" {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.pruneExpired(now)
	element, ok := a.entries[sessionID]
	if !ok {
		return "", false
	}
	return element.Value.(*affinityEntry).target, true
}

func (a *Affinity) Set(sessionID string, target TargetID) {
	if a == nil || sessionID == "" || target == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.pruneExpired(now)
	if element, ok := a.entries[sessionID]; ok {
		entry := element.Value.(*affinityEntry)
		entry.target = target
		entry.lastAccess = now
		a.lru.MoveToFront(element)
		return
	}
	element := a.lru.PushFront(&affinityEntry{sessionID: sessionID, target: target, lastAccess: now})
	a.entries[sessionID] = element
	for len(a.entries) > a.capacity {
		a.remove(a.lru.Back())
	}
}

func (a *Affinity) Clear(sessionID string) {
	if a == nil || sessionID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if element, ok := a.entries[sessionID]; ok {
		a.remove(element)
	}
}

func (a *Affinity) Len() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneExpired(a.now())
	return len(a.entries)
}

// Reset removes every session mapping while preserving the configured bounds.
func (a *Affinity) Reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = make(map[string]*list.Element, a.capacity)
	a.lru.Init()
}

func (a *Affinity) remove(element *list.Element) {
	if element == nil {
		return
	}
	entry := element.Value.(*affinityEntry)
	delete(a.entries, entry.sessionID)
	a.lru.Remove(element)
}

func (a *Affinity) pruneExpired(now time.Time) {
	for {
		element := a.lru.Back()
		if element == nil {
			return
		}
		entry := element.Value.(*affinityEntry)
		if now.Before(entry.lastAccess.Add(a.ttl)) {
			return
		}
		a.remove(element)
	}
}
