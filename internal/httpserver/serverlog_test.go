package httpserver

import (
	"testing"
	"time"
)

func TestServerErrorLogIsValueFreeAndRateLimited(t *testing.T) {
	now := time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC)
	type event struct {
		code       string
		suppressed int
	}
	var events []event
	logger := newServerErrorLogger(func(code string, suppressed int) { events = append(events, event{code, suppressed}) }, func() time.Time { return now })
	for range 25 {
		logger.Printf("http: TLS handshake error from 127.0.0.1: SECRET_REQUEST_BYTES %s", "Bearer cdx_x")
	}
	if len(events) != serverErrorBurst {
		t.Fatalf("emitted %d events in one minute, want %d", len(events), serverErrorBurst)
	}
	for _, e := range events {
		if e.code != serverErrorCode || e.suppressed != 0 {
			t.Fatalf("event = %+v", e)
		}
	}
	now = now.Add(serverErrorWindow)
	logger.Print("later")
	if last := events[len(events)-1]; len(events) != serverErrorBurst+1 || last.suppressed != 15 {
		t.Fatalf("after the window: %d events, last %+v; want the 15 suppressed counted once", len(events), last)
	}
	panicking := newServerErrorLogger(func(string, int) { panic("sink failure") }, nil)
	panicking.Print("x") // an optional sink failure is inert
}
