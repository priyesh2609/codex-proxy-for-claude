package httpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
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
	RuntimeEvidence *RuntimeEvidence
	BreakerSnapshot func() map[router.TargetID]router.CircuitSnapshot
	BreakerTargets  []router.TargetID
	RequestComplete func(RequestCompletion)
}

// RequestCompletion is a bounded, secret-free event emitted exactly once for
// each protected Anthropic request after the handler returns.
type RequestCompletion struct {
	RequestID    string                    `json:"request_id"`
	Subscription string                    `json:"subscription,omitempty"`
	Alias        string                    `json:"alias,omitempty"`
	ActualModel  string                    `json:"actual_model,omitempty"`
	Status       int                       `json:"status"`
	ErrorType    string                    `json:"error_type,omitempty"`
	Diagnostics  []string                  `json:"diagnostics,omitempty"`
	Provider     diagnostics.ProviderError `json:"provider,omitempty"`
	Stream       diagnostics.StreamFailure `json:"stream,omitempty"`
	Shape        diagnostics.RequestShape  `json:"request_shape,omitempty"`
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

	mu           sync.Mutex
	subscription string
	alias        string
	actualModel  string
	status       int
	errorType    string
	provider     diagnostics.ProviderError
	stream       diagnostics.StreamFailure
	shape        diagnostics.RequestShape
	diagnostics  map[string]struct{}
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

func SetRequestRoute(ctx context.Context, subscription credentials.Subscription, alias, actualModel string) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.subscription = string(subscription)
	audit.alias = alias
	audit.actualModel = actualModel
	audit.mu.Unlock()
}

func SetRequestAlias(ctx context.Context, alias string) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.alias = alias
	audit.mu.Unlock()
}

func AddRequestDiagnostic(ctx context.Context, diagnostic string) {
	if !allowedDiagnostic(diagnostic) {
		return
	}
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	if audit.diagnostics == nil {
		audit.diagnostics = make(map[string]struct{})
	}
	audit.diagnostics[diagnostic] = struct{}{}
	audit.mu.Unlock()
}

func SetRequestOutcome(ctx context.Context, status int) {
	if status < 100 || status > 599 {
		return
	}
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.status = status
	audit.mu.Unlock()
}

func SetRequestErrorType(ctx context.Context, errorType string) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.errorType = errorType
	audit.mu.Unlock()
}

func SetRequestProviderError(ctx context.Context, provider diagnostics.ProviderError) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.provider = provider
	audit.mu.Unlock()
}

func SetRequestStreamFailure(ctx context.Context, stream diagnostics.StreamFailure) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.stream = stream
	audit.mu.Unlock()
}

func SetRequestShape(ctx context.Context, shape diagnostics.RequestShape) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.shape = cloneRequestShape(shape)
	audit.mu.Unlock()
}

func requestAuditFromContext(ctx context.Context) *requestAudit {
	if ctx == nil {
		return nil
	}
	audit, _ := ctx.Value(requestAuditContextKey{}).(*requestAudit)
	return audit
}

func allowedDiagnostic(value string) bool {
	switch value {
	case meter.DiagnosticDroppedDocument, meter.DiagnosticDroppedRedactedThinking,
		meter.DiagnosticDroppedCacheControl, meter.DiagnosticThinkingContinuityMiss,
		meter.DiagnosticUnknownResponseEvent, meter.DiagnosticImageUnsupported:
		return true
	default:
		return false
	}
}

func auditSnapshot(ctx context.Context) RequestCompletion {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return RequestCompletion{}
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	diagnostics := make([]string, 0, len(audit.diagnostics))
	for value := range audit.diagnostics {
		diagnostics = append(diagnostics, value)
	}
	sort.Strings(diagnostics)
	return RequestCompletion{
		Subscription: audit.subscription, Alias: audit.alias, ActualModel: audit.actualModel,
		Status: audit.status, ErrorType: audit.errorType, Diagnostics: diagnostics,
		Provider: audit.provider, Stream: audit.stream, Shape: cloneRequestShape(audit.shape),
	}
}

func cloneRequestShape(shape diagnostics.RequestShape) diagnostics.RequestShape {
	shape.TopLevelKeys = append([]string(nil), shape.TopLevelKeys...)
	shape.ToolNames = append([]string(nil), shape.ToolNames...)
	shape.MissingRequired = append([]string(nil), shape.MissingRequired...)
	if shape.InputTypes != nil {
		inputTypes := make(map[string]int, len(shape.InputTypes))
		for name, count := range shape.InputTypes {
			inputTypes[name] = count
		}
		shape.InputTypes = inputTypes
	}
	return shape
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
	chain = withAuditFallback(options.Recorder, options.RequestComplete, chain)
	return withRuntimeEvidence(options.RuntimeEvidence, withRequestID(chain))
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
	_, ok := CanonicalAnthropicEndpoint(path)
	return ok
}

// CanonicalAnthropicEndpoint returns a bounded route identifier for protected
// Anthropic paths. Dynamic model identifiers and unknown path tails are never
// retained in request logs.
func CanonicalAnthropicEndpoint(path string) (string, bool) {
	for _, base := range []string{"/anthropic", "/s/pro/anthropic", "/s/enterprise/anthropic"} {
		if path == base {
			return base + "/unknown", true
		}
		rest, ok := strings.CutPrefix(path, base+"/")
		if !ok {
			continue
		}
		switch {
		case rest == "v1/messages":
			return base + "/v1/messages", true
		case rest == "v1/messages/count_tokens":
			return base + "/v1/messages/count_tokens", true
		case rest == "v1/models":
			return base + "/v1/models", true
		case strings.HasPrefix(rest, "v1/models/"):
			return base + "/v1/models/{model}", true
		default:
			return base + "/unknown", true
		}
	}
	return "", false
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
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil {
			if r.Context().Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				zeroBytes(body)
				writeClientCanceled(w)
				recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), 499, meter.OriginClient, "client_canceled", nil)
				return
			}
			zeroBytes(body)
			writeBodyReadError(w, r)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), http.StatusBadRequest, meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		if r.Context().Err() != nil {
			zeroBytes(body)
			writeClientCanceled(w)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), 499, meter.OriginClient, "client_canceled", nil)
			return
		}
		if int64(len(body)) > limit {
			zeroBytes(body)
			writeBodyLimitError(w, r)
			recordAudit(r, recorder, clientKey(r), pathSubscription(r.URL.Path), bodyLimitStatus(r), meter.OriginGateway, "invalid_request_error", nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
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

func withAuditFallback(recorder *meter.Recorder, complete func(RequestCompletion), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isProtectedAnthropicPath(r.URL.Path) || (recorder == nil && complete == nil) {
			next.ServeHTTP(w, r)
			return
		}
		capture := &auditResponseWriter{ResponseWriter: w}
		next.ServeHTTP(capture, r)
		status := capture.status
		if status == 0 {
			status = http.StatusOK
		}
		if !RequestLogged(r.Context()) {
			errorType := auditErrorType(status)
			recordAudit(r, recorder, clientKeyOrAudit(r), resolvedAuditSubscription(r), status, meter.OriginGateway, errorType, nil)
		}
		if complete == nil {
			return
		}
		event := auditSnapshot(r.Context())
		event.RequestID, _ = RequestIDFromContext(r.Context())
		if event.Status == 0 {
			event.Status = status
		}
		if event.ErrorType == "" && event.Status >= 400 {
			event.ErrorType = auditErrorType(event.Status)
		}
		if event.Subscription == "" {
			if subscription := pathSubscription(r.URL.Path); subscription != nil {
				event.Subscription = string(*subscription)
			}
		}
		func() {
			defer func() { _ = recover() }()
			complete(event)
		}()
	})
}

func resolvedAuditSubscription(r *http.Request) *credentials.Subscription {
	if subscription := pathSubscription(r.URL.Path); subscription != nil {
		return subscription
	}
	switch auditSnapshot(r.Context()).Subscription {
	case string(credentials.Pro):
		subscription := credentials.Pro
		return &subscription
	case string(credentials.Enterprise):
		subscription := credentials.Enterprise
		return &subscription
	default:
		return nil
	}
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
	incomingEndpoint, protected := CanonicalAnthropicEndpoint(r.URL.Path)
	if recorder == nil || RequestLogged(r.Context()) || !protected {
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
	diagnostics := auditSnapshot(r.Context()).Diagnostics
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
	defer cancel()
	recorder.RecordRequestLog(ctx, meter.RequestLogRow{
		RequestID: requestID, User: user, Device: device, Application: application,
		Surface: meter.SurfaceAnthropic, Subscription: subscription, Origin: origin,
		Status: status, ErrorType: errorPointer, IncomingEndpoint: incomingEndpoint, UpstreamEndpoint: upstream,
		Diagnostics: diagnostics,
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
