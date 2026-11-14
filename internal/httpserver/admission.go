package httpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/meter"
)

const (
	// LocalKeyHeader carries the local client key on the unpinned
	// multi-provider route (spec section 6.2).
	LocalKeyHeader        = "X-Codex-Proxy-Key"
	defaultProtectedSlots = 12
	// DefaultCountWait bounds how long one count_tokens request waits for a
	// count slot or protected slot before the local 429. Live, a Claude Code
	// /context on haiku finished native counts at about 13 per second with 8
	// in flight (31 in 2.4 s), so the largest burst seen, 86 counts, drains
	// in about 86 / 13 = 6.6 s; 30 s leaves 4.5x headroom (counts slower than
	// 2.6 s each) while still ending in the same 429 + Retry-After: 1.
	DefaultCountWait = 30 * time.Second
	// initialBodyCapacity caps the first allocation so memory tracks bytes
	// actually received, never a client's declared Content-Length.
	initialBodyCapacity = 64 << 10
)

var errBodyTooLarge = errors.New("request body too large")

// unpinnedPath reports whether path is on the multi-provider /anthropic route,
// where Authorization and x-api-key may carry real upstream Anthropic
// credentials and are never read as the local key.
func unpinnedPath(path string) bool {
	return path == "/anthropic" || strings.HasPrefix(path, "/anthropic/")
}

func withClientKey(keys keyLookup, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		var token string
		var ok bool
		if unpinnedPath(r.URL.Path) {
			token, ok = localClientKey(r.Header)
		} else {
			token, ok = pinnedClientKey(r.Header)
		}
		// The local key never travels further, whichever route consumed it.
		r.Header.Del(LocalKeyHeader)
		if !ok || keys == nil {
			writeAuthenticationError(w)
			recordAudit(r, recorder, nil, nil, http.StatusUnauthorized, meter.OriginGateway, "authentication_error", nil)
			return
		}
		if r.Context().Err() != nil {
			writeClientCanceled(w)
			recordAudit(r, recorder, nil, nil, 499, meter.OriginClient, "client_canceled", nil)
			return
		}
		record, err := keys.Lookup(r.Context(), token)
		if r.Context().Err() != nil {
			writeClientCanceled(w)
			recordAudit(r, recorder, nil, nil, 499, meter.OriginClient, "client_canceled", nil)
			return
		}
		if err != nil || record == nil {
			writeAuthenticationError(w)
			recordAudit(r, recorder, nil, nil, http.StatusUnauthorized, meter.OriginGateway, "authentication_error", nil)
			return
		}
		ctx := context.WithValue(r.Context(), clientKeyContextKey{}, record)
		if audit, ok := r.Context().Value(requestAuditContextKey{}).(*requestAudit); ok && audit != nil {
			audit.key.Store(record)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// localClientKey accepts exactly one X-Codex-Proxy-Key value with valid cdx_
// syntax. Duplicates, comma-joined values, whitespace, and control characters
// are rejected without a lookup.
func localClientKey(header http.Header) (string, bool) {
	values := header[http.CanonicalHeaderKey(LocalKeyHeader)]
	if len(values) != 1 || !localKeySyntax(values[0]) {
		return "", false
	}
	return values[0], true
}

// localKeySyntax mirrors clientkeys: "cdx_" plus 32 unpadded base64url bytes.
func localKeySyntax(value string) bool {
	if len(value) != 36 || !strings.HasPrefix(value, "cdx_") {
		return false
	}
	for i := 4; i < len(value); i++ {
		c := value[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// pinnedClientKey keeps the legacy Codex-only forms: x-api-key, else
// Authorization: Bearer.
func pinnedClientKey(header http.Header) (string, bool) {
	canonical := http.CanonicalHeaderKey("x-api-key")
	if _, present := header[canonical]; present {
		token := header.Get(canonical)
		return token, token != ""
	}
	parts := strings.Fields(header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return parts[1], parts[1] != ""
}

// admission is the protected-request gate of spec section 11.1.
//
// Every bodied protected request holds one of the slots (P, default 12)
// while its handler runs; a request that finds them all busy is a local 429
// at once, as before. count_tokens POSTs (F-203) are the exception, because
// one Claude Code /context sends 40 to 86 of them at once: live, with P = 12
// and no waiting, 19 of 50 haiku counts and 3 of 36 Codex counts got a local
// 429. A count first takes one of countSlots (K, default 8, validated K < P)
// and only then a protected slot, so counts hold at most K protected slots
// and the other P - K = 4 always remain for inference, which never waits.
// When the K count slots are busy, the count joins at most cap(countWaiters)
// (W = max_inbound_connections - P - discovery - 4 = 110 by default) FIFO
// waiters for up to countWait, and returns 499 at once if the client leaves.
// Waiting happens before any body byte is read, so a waiter retains only its
// connection's header allowance, already in the A x I envelope term, and K is
// a subset of P: the retained-buffer envelope (509.98 MiB) does not change.
// A nil countSlots keeps the old immediate behaviour for counts.
type admission struct {
	slots        chan struct{}
	countSlots   chan struct{}
	countWaiters chan struct{}
	countWait    time.Duration
}

type admissionResult int

const (
	admitted admissionResult = iota
	admissionExhausted
	admissionCanceled
)

// acquireCount takes a count slot, then a protected slot, within one
// countWait deadline; on any failure it holds nothing.
func (a *admission) acquireCount(ctx context.Context) (func(), admissionResult) {
	deadline := time.NewTimer(a.countWait)
	defer deadline.Stop()
	select {
	case a.countSlots <- struct{}{}:
	default:
		select {
		case a.countWaiters <- struct{}{}:
		default:
			return nil, admissionExhausted
		}
		select {
		case a.countSlots <- struct{}{}:
			<-a.countWaiters
		case <-ctx.Done():
			<-a.countWaiters
			return nil, admissionCanceled
		case <-deadline.C:
			<-a.countWaiters
			return nil, admissionExhausted
		}
	}
	// Counts hold at most K < P protected slots, so this waits only while
	// inference holds all of the remaining ones.
	select {
	case a.slots <- struct{}{}:
	case <-ctx.Done():
		<-a.countSlots
		return nil, admissionCanceled
	case <-deadline.C:
		<-a.countSlots
		return nil, admissionExhausted
	}
	return func() { <-a.slots; <-a.countSlots }, admitted
}

func isCountTokensPath(path string) bool {
	endpoint, ok := CanonicalAnthropicEndpoint(path)
	return ok && strings.HasSuffix(endpoint, "/v1/messages/count_tokens")
}

// withProtectedSlots admits at most cap(slots) protected requests that carry
// a body (every POST, and any other method with a body) before any body byte
// is read, and releases the slot only when the handler returns. count_tokens
// POSTs go through the bounded count wait described on admission.
func withProtectedSlots(gate *admission, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasBody := r.Body != nil && r.Body != http.NoBody
		if !isProtectedAnthropicPath(r.URL.Path) || (r.Method != http.MethodPost && !hasBody) {
			next.ServeHTTP(w, r)
			return
		}
		result := admissionExhausted
		var release func()
		if gate.countSlots != nil && r.Method == http.MethodPost && isCountTokensPath(r.URL.Path) {
			release, result = gate.acquireCount(r.Context())
		} else {
			select {
			case gate.slots <- struct{}{}:
				release, result = func() { <-gate.slots }, admitted
			default:
			}
		}
		switch result {
		case admitted:
			defer release()
		case admissionCanceled:
			writeClientCanceled(w)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), 499, meter.OriginClient, "client_canceled", nil)
			return
		default:
			w.Header().Set("Retry-After", "1")
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", "too many concurrent requests")
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), http.StatusTooManyRequests, meter.OriginGateway, "rate_limit_error", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func WithBodyLimit(limit int64, next http.Handler) http.Handler {
	return withBodyLimit(limit, nil, next)
}

// withProtectedBody reads a body only on protected paths, after the local key
// and the protected slot, so request bodies stay inside the R×P term of the
// section 11.1 envelope. No other route accepts a body (/health, /ready, and
// /providers/auth are GET-only; the mux's 404/405/301 never read one), yet
// wrapping the whole mux in withBodyLimit buffered up to max_request_body for
// every unauthenticated POST /health or unknown path: 128 connections x
// 10 MiB = 1.25 GiB against the 512 MiB ceiling. Such a request is now
// answered without buffering; net/http discards at most 256 KiB of the unread
// body and then closes the connection.
func withProtectedBody(limit int64, recorder *meter.Recorder, next http.Handler) http.Handler {
	limited := withBodyLimit(limit, recorder, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// withBodyLimit reads the body exactly once into bounded memory, attaches the
// read-only view to the context, and zeroes it when the handler returns.
func withBodyLimit(limit int64, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody && r.ContentLength <= 0 {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > limit {
			writeBodyLimitError(w, r)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		buffer, err := readBounded(r.Body, limit, r.ContentLength)
		_ = r.Body.Close()
		body := &Body{buf: buffer}
		defer body.release()
		switch {
		case errors.Is(err, errBodyTooLarge):
			writeBodyLimitError(w, r)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		case r.Context().Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			writeClientCanceled(w)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), 499, meter.OriginClient, "client_canceled", nil)
			return
		case err != nil:
			writeBodyReadError(w, r)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), http.StatusBadRequest, meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), bodyContextKey{}, body))
		// The body was consumed exactly once; downstream code reads only the
		// context BodyView.
		r.Body = http.NoBody
		next.ServeHTTP(w, r)
	})
}

// readBounded starts from at most 64 KiB (exactly the declared length plus one
// when smaller) and grows geometrically as bytes arrive, zeroing every
// abandoned buffer, so no copy of the body is left behind unzeroed.
func readBounded(reader io.Reader, limit, declared int64) ([]byte, error) {
	capacity := int64(512)
	if declared >= 0 {
		capacity = declared + 1 // one spare byte detects an over-long body
	}
	capacity = min(capacity, limit+1, initialBodyCapacity)
	buffer := make([]byte, 0, capacity)
	for {
		if len(buffer) == cap(buffer) {
			if int64(len(buffer)) > limit {
				return buffer, errBodyTooLarge
			}
			grown := make([]byte, len(buffer), min(2*int64(cap(buffer)), limit+1))
			copy(grown, buffer)
			zeroBytes(buffer[:cap(buffer)])
			buffer = grown
		}
		n, err := reader.Read(buffer[len(buffer):cap(buffer)])
		buffer = buffer[:len(buffer)+n]
		if int64(len(buffer)) > limit {
			return buffer, errBodyTooLarge
		}
		if errors.Is(err, io.EOF) {
			return buffer, nil
		}
		if err != nil {
			return buffer, err
		}
	}
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
