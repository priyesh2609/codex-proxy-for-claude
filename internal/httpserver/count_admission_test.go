package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCountBurstWaitsWithoutStarvingInference pins F-203 at the default
// numbers: 12 protected slots, 8 of them usable by count_tokens, 110 count
// waiters. Live, one Claude Code /context sent 50 count_tokens at once on
// haiku and 19 got a local 429 "too many concurrent requests" because every
// count took a protected slot or was refused at once. Here 3 inference
// requests hold their slots, 86 counts arrive together (the largest burst
// seen), and a 4th inference request arrives mid-burst: every count is
// answered 200 after a bounded FIFO wait, never more than 8 counts hold slots,
// and the inference request is admitted at once because counts can never take
// the last 12 - 8 = 4 slots.
func TestCountBurstWaitsWithoutStarvingInference(t *testing.T) {
	gate := &admission{
		slots:        make(chan struct{}, 12),
		countSlots:   make(chan struct{}, 8),
		countWaiters: make(chan struct{}, 110),
		countWait:    10 * time.Second,
	}
	var counts, peakCounts, total, peakTotal atomic.Int64
	peak := func(current int64, max *atomic.Int64) {
		for {
			seen := max.Load()
			if current <= seen || max.CompareAndSwap(seen, current) {
				return
			}
		}
	}
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	handler := withProtectedSlots(gate, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peak(total.Add(1), &peakTotal)
		defer total.Add(-1)
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			peak(counts.Add(1), &peakCounts)
			time.Sleep(3 * time.Millisecond)
			counts.Add(-1)
		} else {
			entered <- struct{}{}
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))
	serve := func(path string) int {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
		return response.Code
	}
	var inference sync.WaitGroup
	inferenceCodes := make(chan int, 4)
	startInference := func() {
		inference.Add(1)
		go func() { defer inference.Done(); inferenceCodes <- serve("/anthropic/v1/messages") }()
	}
	for range 3 {
		startInference()
		<-entered
	}
	var burst sync.WaitGroup
	codes := make(chan int, 86)
	for index := range 86 {
		path := "/anthropic/v1/messages/count_tokens"
		if index%3 == 0 {
			path = "/s/pro/anthropic/v1/messages/count_tokens"
		}
		burst.Add(1)
		go func() { defer burst.Done(); codes <- serve(path) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for counts.Load() < 8 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	startInference()
	select {
	case <-entered:
	case code := <-inferenceCodes:
		t.Fatalf("inference arriving mid-burst was refused with %d", code)
	case <-time.After(2 * time.Second):
		t.Fatal("inference arriving mid-burst was not admitted")
	}
	burst.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("a count in the 86-request burst got %d", code)
		}
	}
	close(release)
	inference.Wait()
	close(inferenceCodes)
	for code := range inferenceCodes {
		if code != http.StatusOK {
			t.Fatalf("inference got %d", code)
		}
	}
	if peakCounts.Load() > 8 || peakTotal.Load() > 12 {
		t.Fatalf("peak counts %d (limit 8), peak protected %d (limit 12)", peakCounts.Load(), peakTotal.Load())
	}
	if len(gate.slots) != 0 || len(gate.countSlots) != 0 || len(gate.countWaiters) != 0 {
		t.Fatalf("leaked slots %d/%d/%d", len(gate.slots), len(gate.countSlots), len(gate.countWaiters))
	}
}

// TestCountWaitIsBoundedAndCancelAware: the wait never reads the body, ends
// with the same local 429 + Retry-After: 1 as before once the bound passes,
// answers 499 at once when the client goes away, and a count beyond the waiter
// cap is refused at once instead of queueing.
func TestCountWaitIsBoundedAndCancelAware(t *testing.T) {
	gate := &admission{
		slots:        make(chan struct{}, 4),
		countSlots:   make(chan struct{}, 1),
		countWaiters: make(chan struct{}, 1),
		countWait:    80 * time.Millisecond,
	}
	held, release := make(chan struct{}), make(chan struct{})
	handler := withProtectedSlots(gate, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Hold") != "" {
			close(held)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))
	go func() {
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader("{}"))
		request.Header.Set("X-Hold", "1")
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	<-held

	trap := &readTrap{}
	started := time.Now()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", trap))
	if waited := time.Since(started); response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" || trap.read || waited < 80*time.Millisecond {
		t.Fatalf("bounded wait: status %d retry %q read %v after %s", response.Code, response.Header().Get("Retry-After"), trap.read, waited)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan int)
	go func() {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader("{}")).WithContext(ctx))
		waiting <- recorder.Code
	}()
	for len(gate.countWaiters) == 0 {
		time.Sleep(time.Millisecond)
	}
	// The single waiter place is taken: the next count is refused at once.
	started = time.Now()
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader("{}")))
	if response.Code != http.StatusTooManyRequests || time.Since(started) > 40*time.Millisecond {
		t.Fatalf("waiter cap: status %d after %s", response.Code, time.Since(started))
	}
	cancel()
	if code := <-waiting; code != 499 {
		t.Fatalf("canceled waiter answered %d", code)
	}
	close(release)
	for len(gate.countSlots) != 0 || len(gate.slots) != 0 {
		time.Sleep(time.Millisecond)
	}
	if len(gate.countWaiters) != 0 {
		t.Fatalf("waiter place leaked")
	}
	// Non-count requests keep the immediate answer: no waiting for them.
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}")))
	if response.Code != http.StatusOK {
		t.Fatalf("inference status %d", response.Code)
	}
}
