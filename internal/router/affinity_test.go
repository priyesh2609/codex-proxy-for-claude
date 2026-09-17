package router_test

import (
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/router"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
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

func TestAffinityIdleTTLRefreshesOnRead(t *testing.T) {
	clock := newFakeClock()
	affinity, err := router.NewAffinity(router.AffinityOptions{
		TTL:      10 * time.Second,
		Capacity: 2,
		Clock:    clock.Now,
	})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}

	affinity.Set("session", "pro:gpt-5.5")
	clock.Advance(9 * time.Second)
	if got, ok := affinity.Get("session"); !ok || got != "pro:gpt-5.5" {
		t.Fatalf("Get() before idle TTL = %q, %v", got, ok)
	}
	clock.Advance(9 * time.Second)
	if got, ok := affinity.Get("session"); !ok || got != "pro:gpt-5.5" {
		t.Fatalf("Get() after refreshed idle TTL = %q, %v", got, ok)
	}
	clock.Advance(11 * time.Second)
	if _, ok := affinity.Get("session"); ok {
		t.Fatal("Get() returned an expired affinity")
	}
}

func TestAffinityPeekDoesNotRefreshIdleTTL(t *testing.T) {
	clock := newFakeClock()
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: 10 * time.Second, Capacity: 2, Clock: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	affinity.Set("session", "enterprise:gpt-5.5")
	clock.Advance(9 * time.Second)
	if got, ok := affinity.Peek("session"); !ok || got != "enterprise:gpt-5.5" {
		t.Fatalf("Peek()=%q,%v", got, ok)
	}
	clock.Advance(2 * time.Second)
	if _, ok := affinity.Peek("session"); ok {
		t.Fatal("Peek refreshed the idle TTL")
	}
}

func TestAffinityEvictsLeastRecentlyUsedAndRemainsBounded(t *testing.T) {
	clock := newFakeClock()
	affinity, err := router.NewAffinity(router.AffinityOptions{
		TTL:      time.Hour,
		Capacity: 2,
		Clock:    clock.Now,
	})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}

	affinity.Set("a", "pro:gpt-5.5")
	clock.Advance(time.Second)
	affinity.Set("b", "enterprise:gpt-5.5")
	if _, ok := affinity.Get("a"); !ok {
		t.Fatal("Get(a) missed before eviction")
	}
	affinity.Set("c", "pro:gpt-5.5")

	if _, ok := affinity.Get("b"); ok {
		t.Fatal("least-recently-used entry b was not evicted")
	}
	if got := affinity.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
}

func TestAffinityRejectsNonPositiveTTLAndClearIsComplete(t *testing.T) {
	if _, err := router.NewAffinity(router.AffinityOptions{TTL: 0, Capacity: 1}); err == nil {
		t.Fatal("NewAffinity() accepted a zero TTL")
	}
	if _, err := router.NewAffinity(router.AffinityOptions{TTL: -time.Second, Capacity: 1}); err == nil {
		t.Fatal("NewAffinity() accepted a negative TTL")
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Hour, Capacity: 1})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	affinity.Set("session", "pro:gpt-5.5")
	affinity.Reset()
	if affinity.Len() != 0 {
		t.Fatal("Reset() did not clear all entries")
	}
}

func TestAffinityLenDoesNotCountExpiredEntries(t *testing.T) {
	clock := newFakeClock()
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Second, Capacity: 2, Clock: clock.Now})
	if err != nil {
		t.Fatalf("NewAffinity() error = %v", err)
	}
	affinity.Set("a", "pro:gpt-5.5")
	affinity.Set("b", "enterprise:gpt-5.5")
	clock.Advance(time.Second)
	if got := affinity.Len(); got != 0 {
		t.Fatalf("Len() after expiry = %d, want 0", got)
	}
}

func TestAffinityRejectsUnboundedCapacity(t *testing.T) {
	if _, err := router.NewAffinity(router.AffinityOptions{TTL: time.Hour, Capacity: -1}); err == nil {
		t.Fatal("NewAffinity() accepted a negative capacity")
	}
}
