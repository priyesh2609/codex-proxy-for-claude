package httpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
)

const requestIDHeader = "X-Request-ID"

func NewHandler(statuses *health.Registry, maxRequestBody int64) http.Handler {
	return NewHandlerWithKeys(statuses, maxRequestBody, nil)
}

type HandlerOptions struct {
	Keys            keyLookup
	Anthropic       http.Handler
	Recorder        *meter.Recorder
	BreakerSnapshot func() map[router.TargetID]router.CircuitSnapshot
	BreakerTargets  []router.TargetID
}

type keyLookup interface {
	Lookup(context.Context, string) (*clientkeys.Record, error)
}

type clientKeyContextKey struct{}

type requestIDContextKey struct{}
type requestAuditContextKey struct{}

type requestAudit struct {
	logged atomic.Bool
	key    atomic.Pointer[clientkeys.Record]
}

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

func MarkRequestLogged(ctx context.Context) {
	if ctx == nil {
		return
	}
	if audit, ok := ctx.Value(requestAuditContextKey{}).(*requestAudit); ok && audit != nil {
		audit.logged.Store(true)
	}
}

func RequestLogged(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	audit, ok := ctx.Value(requestAuditContextKey{}).(*requestAudit)
	return ok && audit != nil && audit.logged.Load()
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
		breakers := make(map[string]struct {
			State router.CircuitState `json:"state"`
		}, len(options.BreakerTargets))
		for _, target := range options.BreakerTargets {
			breakers[string(target)] = struct {
				State router.CircuitState `json:"state"`
			}{State: router.CircuitClosed}
		}
		if options.BreakerSnapshot != nil {
			for target, snapshot := range options.BreakerSnapshot() {
				breakers[string(target)] = struct {
					State router.CircuitState `json:"state"`
				}{State: snapshot.State}
			}
		}
		writeJSON(w, http.StatusOK, struct {
			Providers []health.Status `json:"providers"`
			Breakers  any             `json:"breakers"`
		}{Providers: statuses.All(), Breakers: breakers})
	})
	if options.Anthropic != nil {
		mux.Handle("/anthropic/", options.Anthropic)
		mux.Handle("/s/pro/anthropic/", options.Anthropic)
		mux.Handle("/s/enterprise/anthropic/", options.Anthropic)
	}
	chain := withBodyLimit(maxRequestBody, options.Recorder, mux)
	chain = withClientKey(options.Keys, options.Recorder, chain)
	chain = withAuditFallback(options.Recorder, chain)
	return withRequestID(chain)
}

func withClientKey(keys keyLookup, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		token, ok := clientKeyToken(r.Header)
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

func writeClientCanceled(w http.ResponseWriter) {
	writeJSON(w, 499, struct {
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
		}{Type: "client_canceled", Message: "client canceled request"},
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
	return withBodyLimit(limit, nil, next)
}

func withBodyLimit(limit int64, recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > limit {
			writeBodyLimitError(w, r)
			recordAudit(r, recorder, clientKey(r), nil, bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil {
			writeBodyReadError(w, r)
			recordAudit(r, recorder, clientKey(r), nil, http.StatusBadRequest, meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		if int64(len(body)) > limit {
			writeBodyLimitError(w, r)
			recordAudit(r, recorder, clientKey(r), nil, bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

func writeBodyLimitError(w http.ResponseWriter, r *http.Request) {
	if isProtectedAnthropicPath(r.URL.Path) {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "request body too large")
		return
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
}

func writeBodyReadError(w http.ResponseWriter, r *http.Request) {
	if isProtectedAnthropicPath(r.URL.Path) {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "unable to read request body")
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unable to read request body"})
}

func bodyLimitStatus(r *http.Request) int {
	if isProtectedAnthropicPath(r.URL.Path) {
		return http.StatusBadRequest
	}
	return http.StatusRequestEntityTooLarge
}

func writeAnthropicError(w http.ResponseWriter, status int, errorType, message string) {
	writeJSON(w, status, struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}{Type: "error", Error: struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{Type: errorType, Message: message}})
}

type auditResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *auditResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

func (w *auditResponseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *auditResponseWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
		return nil
	}
	return http.ErrNotSupported
}

func withAuditFallback(recorder *meter.Recorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) || recorder == nil {
			next.ServeHTTP(w, r)
			return
		}
		capture := &auditResponseWriter{ResponseWriter: w}
		next.ServeHTTP(capture, r)
		if RequestLogged(r.Context()) {
			return
		}
		status := capture.status
		if status == 0 {
			status = http.StatusOK
		}
		errorType := auditErrorType(status)
		recordAudit(r, recorder, clientKeyOrAudit(r), pathSubscription(r.URL.Path), status, meter.OriginGateway, errorType, nil)
	})
}

func auditErrorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 499:
		return "client_canceled"
	default:
		if status >= 400 {
			return "api_error"
		}
		return ""
	}
}

func clientKey(r *http.Request) *clientkeys.Record {
	record, _ := ClientKeyFromContext(r.Context())
	return record
}

func clientKeyOrAudit(r *http.Request) *clientkeys.Record {
	if record := clientKey(r); record != nil {
		return record
	}
	if audit, ok := r.Context().Value(requestAuditContextKey{}).(*requestAudit); ok && audit != nil {
		return audit.key.Load()
	}
	return nil
}

func pathSubscription(path string) *credentials.Subscription {
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		if strings.HasPrefix(path, "/s/"+string(subscription)+"/anthropic") {
			copy := subscription
			return &copy
		}
	}
	return nil
}

func recordAudit(r *http.Request, recorder *meter.Recorder, key *clientkeys.Record, subscription *credentials.Subscription, status int, origin meter.LogOrigin, errorType string, upstream *string) {
	if recorder == nil || RequestLogged(r.Context()) || !isProtectedAnthropicPath(r.URL.Path) {
		return
	}
	var user, device, application *string
	if key != nil {
		userValue, deviceValue, applicationValue := key.User, key.Device, key.Application
		user, device, application = &userValue, &deviceValue, &applicationValue
	}
	var errorPointer *string
	if errorType != "" {
		errorValue := errorType
		errorPointer = &errorValue
	}
	requestID, _ := RequestIDFromContext(r.Context())
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
	defer cancel()
	recorder.RecordRequestLog(ctx, meter.RequestLogRow{
		RequestID: requestID, User: user, Device: device, Application: application,
		Surface: meter.SurfaceAnthropic, Subscription: subscription, Origin: origin,
		Status: status, ErrorType: errorPointer, IncomingEndpoint: r.URL.Path, UpstreamEndpoint: upstream,
	})
	MarkRequestLogged(r.Context())
}

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := newULID()
		r.Header.Set(requestIDHeader, requestID)
		w.Header().Set(requestIDHeader, requestID)
		ctx := context.WithValue(r.Context(), requestIDContextKey{}, requestID)
		ctx = context.WithValue(ctx, requestAuditContextKey{}, &requestAudit{})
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
