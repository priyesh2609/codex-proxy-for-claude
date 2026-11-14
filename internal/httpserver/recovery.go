package httpserver

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
)

type panicTerminatorKey struct{}

// panicTerminator holds the single internal-panic callback for one request,
// such as a prepared observer's TerminateInternalPanic.
type panicTerminator struct {
	mu   sync.Mutex
	fn   func(responseCommitted bool)
	done bool
}

// RegisterPanicTerminator installs the request's panic-termination callback.
// Recovery invokes it at most once with the tracked commit state. It reports
// false when the request has no recovery scope.
func RegisterPanicTerminator(ctx context.Context, fn func(responseCommitted bool)) bool {
	slot, ok := ctx.Value(panicTerminatorKey{}).(*panicTerminator)
	if !ok || slot == nil {
		return false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	slot.fn = fn
	return true
}

func (slot *panicTerminator) terminate(committed bool) {
	slot.mu.Lock()
	fn, done := slot.fn, slot.done
	slot.done = true
	slot.mu.Unlock()
	if fn == nil || done {
		return
	}
	func() {
		defer func() { _ = recover() }()
		fn(committed)
	}()
}

// commitTracker records whether the downstream response was committed.
type commitTracker struct {
	http.ResponseWriter
	committed atomic.Bool
}

func (w *commitTracker) WriteHeader(status int) {
	w.committed.Store(true)
	w.ResponseWriter.WriteHeader(status)
}

func (w *commitTracker) Write(data []byte) (int, error) {
	w.committed.Store(true)
	return w.ResponseWriter.Write(data)
}

func (w *commitTracker) Flush() {
	w.committed.Store(true)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// FlushError reports a failed downstream flush instead of swallowing it, so a
// stream whose client write fails is not treated as complete.
func (w *commitTracker) FlushError() error {
	w.committed.Store(true)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *commitTracker) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withRecovery terminalizes a handler panic without ever formatting the
// recovered value or recording a stack: before commitment it writes one fixed
// 500 envelope, after commitment it aborts the connection. A registered
// terminator runs exactly once with the commit state first.
func withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tracker := &commitTracker{ResponseWriter: w}
		slot := &panicTerminator{}
		// Headers already set on entry are gateway-owned (X-Request-ID and
		// the startup evidence). The fixed 500 keeps them, so it still
		// matches its request_log row and RequestCompletion, and drops only
		// what the panicking handler added, such as a copied upstream
		// Content-Length. Clone deep-copies, so a handler that rewrote one
		// of them in place is reverted too.
		gatewayHeaders := w.Header().Clone()
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			committed := tracker.committed.Load()
			slot.terminate(committed)
			if committed || recovered == http.ErrAbortHandler {
				panic(http.ErrAbortHandler)
			}
			header := tracker.Header()
			clear(header)
			for name, values := range gatewayHeaders {
				header[name] = values
			}
			writeAnthropicError(tracker, http.StatusInternalServerError, "api_error", "internal server error")
		}()
		next.ServeHTTP(tracker, r.WithContext(context.WithValue(r.Context(), panicTerminatorKey{}, slot)))
	})
}
