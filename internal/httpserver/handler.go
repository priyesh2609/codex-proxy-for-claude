package httpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/health"
)

const requestIDHeader = "X-Request-ID"

func NewHandler(statuses *health.Registry, maxRequestBody int64) http.Handler {
	return NewHandlerWithKeys(statuses, maxRequestBody, nil)
}

type HandlerOptions struct {
	Keys      keyLookup
	Anthropic http.Handler
}

type keyLookup interface {
	Lookup(context.Context, string) (*clientkeys.Record, error)
}

type clientKeyContextKey struct{}

type requestIDContextKey struct{}

func ClientKeyFromContext(ctx context.Context) (*clientkeys.Record, bool) {
	record, ok := ctx.Value(clientKeyContextKey{}).(*clientkeys.Record)
	return record, ok
}

func RequestIDFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	requestID, ok := ctx.Value(requestIDContextKey{}).(string)
	return requestID, ok && requestID != ""
}

func NewHandlerWithKeys(statuses *health.Registry, maxRequestBody int64, keys keyLookup) http.Handler {
	return NewHandlerWithOptions(statuses, maxRequestBody, HandlerOptions{Keys: keys})
}

func NewHandlerWithOptions(statuses *health.Registry, maxRequestBody int64, options HandlerOptions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if statuses.Ready() {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, struct {
			OK        bool            `json:"ok"`
			Providers []health.Status `json:"providers"`
		}{Providers: statuses.All()})
	})
	mux.HandleFunc("GET /providers/auth", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, struct {
			Providers []health.Status `json:"providers"`
		}{Providers: statuses.All()})
	})
	if options.Anthropic != nil {
		mux.Handle("/anthropic/", options.Anthropic)
		mux.Handle("/s/pro/anthropic/", options.Anthropic)
		mux.Handle("/s/enterprise/anthropic/", options.Anthropic)
	}
	return withRequestID(WithBodyLimit(maxRequestBody, withClientKey(options.Keys, mux)))
}

func withClientKey(keys keyLookup, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		token, ok := clientKeyToken(r.Header)
		if !ok || keys == nil {
			writeAuthenticationError(w)
			return
		}
		record, err := keys.Lookup(r.Context(), token)
		if err != nil || record == nil {
			writeAuthenticationError(w)
			return
		}
		ctx := context.WithValue(r.Context(), clientKeyContextKey{}, record)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isProtectedAnthropicPath(path string) bool {
	return path == "/anthropic" || strings.HasPrefix(path, "/anthropic/") ||
		path == "/s/pro/anthropic" || strings.HasPrefix(path, "/s/pro/anthropic/") ||
		path == "/s/enterprise/anthropic" || strings.HasPrefix(path, "/s/enterprise/anthropic/")
}

func clientKeyToken(header http.Header) (string, bool) {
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

func writeAuthenticationError(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		Type: "error",
		Error: struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}{Type: "authentication_error", Message: "invalid api key"},
	})
}

func WithBodyLimit(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > limit {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unable to read request body"})
			return
		}
		if int64(len(body)) > limit {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := newULID()
		r.Header.Set(requestIDHeader, requestID)
		w.Header().Set(requestIDHeader, requestID)
		ctx := context.WithValue(r.Context(), requestIDContextKey{}, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newULID() string {
	var data [16]byte
	_, _ = rand.Read(data[:])
	milliseconds := uint64(time.Now().UnixMilli())
	data[0] = byte(milliseconds >> 40)
	data[1] = byte(milliseconds >> 32)
	data[2] = byte(milliseconds >> 24)
	data[3] = byte(milliseconds >> 16)
	data[4] = byte(milliseconds >> 8)
	data[5] = byte(milliseconds)

	var encoded [26]byte
	encoded[0] = crockford[(data[0]&0xe0)>>5]
	encoded[1] = crockford[data[0]&0x1f]
	bitBuffer := uint32(data[1])
	bits := 8
	input := 2
	for output := 2; output < len(encoded); output++ {
		for bits < 5 {
			bitBuffer = (bitBuffer << 8) | uint32(data[input])
			input++
			bits += 8
		}
		bits -= 5
		encoded[output] = crockford[(bitBuffer>>bits)&0x1f]
		bitBuffer &= (1 << bits) - 1
	}
	return string(encoded[:])
}
