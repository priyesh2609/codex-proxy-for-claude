package httpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"codex-proxy-for-claude/internal/meter"
)

const (
	// LocalKeyHeader carries the local client key on the unpinned
	// multi-provider route (spec section 6.2).
	LocalKeyHeader        = "X-Codex-Proxy-Key"
	defaultProtectedSlots = 12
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

// withProtectedSlots admits at most cap(slots) protected requests that carry
// a body (every POST, and any other method with a body) before any body byte
// is read, and releases the slot only when the handler returns.
func withProtectedSlots(slots chan struct{}, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasBody := r.Body != nil && r.Body != http.NoBody
		if !isProtectedAnthropicPath(r.URL.Path) || (r.Method != http.MethodPost && !hasBody) {
			next.ServeHTTP(w, r)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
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
