package httpserver

import (
	"log"
	"sync"
	"time"
)

const (
	serverErrorCode        = "http_server_error"
	serverErrorBurst       = 10
	serverErrorWindow      = time.Minute
	serverErrorSuppressMax = 1 << 20
)

// ServerErrorSink receives only the fixed http_server_error code and the
// number of events suppressed since the last emission.
type ServerErrorSink func(code string, suppressed int)

// serverErrorLog discards net/http's free-form text, which can echo request
// bytes, and emits at most ten fixed events per rolling minute. A suppressed
// count is reported with the next emitted event; a burst followed by silence
// is therefore never reported, which the bounded policy accepts.
type serverErrorLog struct {
	mu         sync.Mutex
	sink       ServerErrorSink
	now        func() time.Time
	emitted    []time.Time
	suppressed int
}

func (l *serverErrorLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	now := l.now()
	kept := l.emitted[:0]
	for _, at := range l.emitted {
		if now.Sub(at) < serverErrorWindow {
			kept = append(kept, at)
		}
	}
	l.emitted = kept
	if len(l.emitted) >= serverErrorBurst {
		if l.suppressed < serverErrorSuppressMax {
			l.suppressed++
		}
		l.mu.Unlock()
		return len(p), nil
	}
	l.emitted = append(l.emitted, now)
	suppressed := l.suppressed
	l.suppressed = 0
	sink := l.sink
	l.mu.Unlock()
	if sink != nil {
		func() {
			defer func() { _ = recover() }()
			sink(serverErrorCode, suppressed)
		}()
	}
	return len(p), nil
}

func newServerErrorLogger(sink ServerErrorSink, now func() time.Time) *log.Logger {
	if now == nil {
		now = time.Now
	}
	return log.New(&serverErrorLog{sink: sink, now: now}, "", 0)
}
