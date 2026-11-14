package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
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
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
)

const requestIDHeader = "X-Request-ID"

func NewHandler(statuses *health.Registry, maxRequestBody int64) http.Handler {
	return NewHandlerWithKeys(statuses, maxRequestBody, nil)
}

type HandlerOptions struct {
	Keys keyLookup
	// Anthropic serves every protected route. It receives each protected
	// request after the single bounded outer body read: r.Body is
	// http.NoBody and BodyFromContext is the only source of the body, so
	// pinned and unpinned adapters never re-read or copy it wholesale.
	Anthropic http.Handler
	// Gateway, when set, serves only the unpinned /anthropic/ routes (the
	// provider-neutral multi-provider surface). It receives the same
	// admitted request and context body view as Anthropic. The hard-pinned
	// /s/pro and /s/enterprise routes always stay on Anthropic (Codex-only).
	Gateway         http.Handler
	Recorder        *meter.Recorder
	RuntimeEvidence *RuntimeEvidence
	BreakerSnapshot func() map[router.TargetID]router.CircuitSnapshot
	BreakerTargets  []router.TargetID
	RequestComplete func(RequestCompletion)
	// ProtectedSlots bounds concurrently admitted protected POST requests;
	// zero selects the configuration default.
	ProtectedSlots int
	// CountSlots (settings.count_request_slots, K < ProtectedSlots) is how
	// many protected slots count_tokens requests may hold at once;
	// CountWaiters bounds the count requests waiting for one, each for at most
	// CountWait (zero: DefaultCountWait). Zero CountSlots keeps the old
	// immediate 429 for counts. See admission.
	CountSlots   int
	CountWaiters int
	CountWait    time.Duration
	// Readiness, when set, selects the provider-independent local readiness
	// contract of spec section 11.2 for GET /ready. A handler built without
	// it keeps the legacy Codex-account readiness answer; the composed
	// runtime always sets it.
	Readiness *health.Readiness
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

	// Closed section-13 dispatch fields. Each is empty unless a valid value
	// of its closed vocabulary was recorded for this request.
	ProviderKind        diagnostics.ProviderKind        `json:"provider_kind,omitempty"`
	AccountRoute        diagnostics.AccountRoute        `json:"account_route,omitempty"`
	TransitionDirection diagnostics.TransitionDirection `json:"transition_direction,omitempty"`
	HandoffOutcome      diagnostics.HandoffOutcome      `json:"handoff_outcome,omitempty"`
	HandoffFailure      diagnostics.HandoffFailure      `json:"handoff_failure,omitempty"`
	UpstreamRequestID   string                          `json:"upstream_request_id,omitempty"`
	CommitState         diagnostics.CommitState         `json:"commit_state,omitempty"`
	TransportOutcome    diagnostics.TransportOutcome    `json:"transport_outcome,omitempty"`
	ObserverOutcome     diagnostics.ObserverOutcome     `json:"observer_outcome,omitempty"`
}

// RequestDispatch is one adapter's value-free transport report for the
// current request. Invalid or empty fields are ignored.
type RequestDispatch struct {
	UpstreamRequestID string
	CommitState       diagnostics.CommitState
	TransportOutcome  diagnostics.TransportOutcome
	ObserverOutcome   diagnostics.ObserverOutcome
	// Upstream is true when the request reached the provider endpoint, which
	// the request log then records as its canonical upstream endpoint.
	Upstream         bool
	CacheReadTokens  int64
	CacheWriteTokens int64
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

	// attributed is set once the request reached provider dispatch; before
	// that the request log carries a null provider, account route, and
	// subscription (spec section 12).
	attributed   bool
	binding      provider.Binding
	direction    diagnostics.TransitionDirection
	handoff      diagnostics.HandoffOutcome
	handoffFail  diagnostics.HandoffFailure
	dispatch     RequestDispatch
	dispatchSet  bool
	terminal     diagnostics.TransportOutcome
	terminalPost bool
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

// SetRequestAttribution records the provider binding a request was
// dispatched to. Only a valid binding is recorded; the request log then
// attributes the row to that provider, account route, and subscription.
func SetRequestAttribution(ctx context.Context, binding provider.Binding) {
	if !binding.Valid() {
		return
	}
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	audit.mu.Lock()
	audit.attributed, audit.binding = true, binding
	audit.alias, audit.actualModel = binding.RequestedModel, binding.ActualModel
	if binding.Provider == provider.KindOpenAI {
		audit.subscription = string(binding.Subscription)
	}
	audit.mu.Unlock()
}

// SetRequestHandoff records the closed transition diagnostic. Values outside
// the section-13 vocabularies are dropped.
func SetRequestHandoff(ctx context.Context, direction diagnostics.TransitionDirection,
	outcome diagnostics.HandoffOutcome, failure diagnostics.HandoffFailure) {
	audit := requestAuditFromContext(ctx)
	if audit == nil || !direction.Valid() || !outcome.Valid() || !failure.Valid() {
		return
	}
	audit.mu.Lock()
	audit.direction, audit.handoff, audit.handoffFail = direction, outcome, failure
	audit.mu.Unlock()
}

// SetRequestDispatch records an adapter's transport report; each field is
// kept only when it is valid. It takes precedence over the transport
// outcome derived from the terminal observer event.
func SetRequestDispatch(ctx context.Context, report RequestDispatch) {
	audit := requestAuditFromContext(ctx)
	if audit == nil {
		return
	}
	if !provider.ValidUpstreamRequestID(report.UpstreamRequestID) {
		report.UpstreamRequestID = ""
	}
	if !report.CommitState.Valid() {
		report.CommitState = ""
	}
	if !report.TransportOutcome.Valid() {
		report.TransportOutcome = ""
	}
	if !report.ObserverOutcome.Valid() {
		report.ObserverOutcome = ""
	}
	if report.CacheReadTokens < 0 || report.CacheWriteTokens < 0 {
		report.CacheReadTokens, report.CacheWriteTokens = 0, 0
	}
	audit.mu.Lock()
	audit.dispatch, audit.dispatchSet = report, true
	audit.mu.Unlock()
}

// SetRequestTerminal records the transport outcome and commitment state
// derived from the single terminal observer event of one inference. An
// adapter's own dispatch report (SetRequestDispatch) takes precedence.
func SetRequestTerminal(ctx context.Context, outcome diagnostics.TransportOutcome, committed bool) {
	audit := requestAuditFromContext(ctx)
	if audit == nil || !outcome.Valid() {
		return
	}
	audit.mu.Lock()
	audit.terminal, audit.terminalPost = outcome, committed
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
		meter.DiagnosticUnknownResponseEvent, meter.DiagnosticImageUnsupported,
		meter.DiagnosticDroppedSystemBlock:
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
	codes := make([]string, 0, len(audit.diagnostics))
	for value := range audit.diagnostics {
		codes = append(codes, value)
	}
	sort.Strings(codes)
	event := RequestCompletion{
		Subscription: audit.subscription, Alias: audit.alias, ActualModel: audit.actualModel,
		Status: audit.status, ErrorType: audit.errorType, Diagnostics: codes,
		Provider: audit.provider, Stream: audit.stream, Shape: cloneRequestShape(audit.shape),
		TransitionDirection: audit.direction, HandoffOutcome: audit.handoff, HandoffFailure: audit.handoffFail,
	}
	if providerKind, route, ok := audit.attributionLocked(); ok {
		event.ProviderKind, event.AccountRoute = diagnostics.ProviderKind(providerKind), diagnostics.AccountRoute(route)
	}
	if audit.terminal != "" {
		event.TransportOutcome = audit.terminal
		event.CommitState = diagnostics.CommitPrecommit
		if audit.terminalPost {
			event.CommitState = diagnostics.CommitCommitted
		}
	}
	if audit.dispatchSet {
		event.UpstreamRequestID = audit.dispatch.UpstreamRequestID
		event.ObserverOutcome = audit.dispatch.ObserverOutcome
		if audit.dispatch.TransportOutcome != "" {
			event.TransportOutcome = audit.dispatch.TransportOutcome
		}
		if audit.dispatch.CommitState != "" {
			event.CommitState = audit.dispatch.CommitState
		}
	}
	return event
}

// attributionLocked returns the provider and account route the request was
// dispatched to: an explicit binding, or the Codex subscription a pinned or
// Codex route resolved. The caller holds audit.mu.
func (audit *requestAudit) attributionLocked() (meter.Provider, meter.AccountRoute, bool) {
	if audit.attributed {
		return meter.Provider(audit.binding.Provider), meter.AccountRoute(audit.binding.AccountRoute), true
	}
	switch audit.subscription {
	case string(credentials.Pro), string(credentials.Enterprise):
		return meter.ProviderOpenAI, meter.AccountRoute(audit.subscription), true
	}
	return "", "", false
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
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if controlQueryPresent(r) {
			writeControlQueryError(w)
			return
		}
		// Liveness. The startup ID is generated once per process after the
		// listener is bound and, like its header, is given only to a
		// loopback peer.
		writeJSON(w, http.StatusOK, options.RuntimeEvidence.healthBody(r.RemoteAddr))
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		if controlQueryPresent(r) {
			writeControlQueryError(w)
			return
		}
		if options.Readiness != nil {
			report := options.Readiness.Evaluate(r.Context(), statuses)
			status := http.StatusOK
			if !report.OK {
				status = http.StatusServiceUnavailable
			}
			writeJSON(w, status, report)
			return
		}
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
	unpinned := options.Anthropic
	if options.Gateway != nil {
		unpinned = options.Gateway
	}
	if unpinned != nil {
		mux.Handle("/anthropic/", unpinned)
	}
	if options.Anthropic != nil {
		mux.Handle("/s/pro/anthropic/", options.Anthropic)
		mux.Handle("/s/enterprise/anthropic/", options.Anthropic)
	}
	slots := options.ProtectedSlots
	if slots <= 0 {
		slots = defaultProtectedSlots
	}
	// Admission order (spec section 11.1): local key, then one protected slot,
	// then the single bounded body read, whose context view is the only body
	// the Anthropic handler sees. Recovery sits inside the audit
	// fallback so a precommit panic is audited as its fixed 500.
	chain := withProtectedBody(maxRequestBody, options.Recorder, mux)
	gate := &admission{slots: make(chan struct{}, slots)}
	if options.CountSlots > 0 && options.CountSlots < slots {
		gate.countSlots = make(chan struct{}, options.CountSlots)
		gate.countWaiters = make(chan struct{}, max(options.CountWaiters, 0))
		gate.countWait = options.CountWait
		if gate.countWait <= 0 {
			gate.countWait = DefaultCountWait
		}
	}
	chain = withProtectedSlots(gate, options.Recorder, chain)
	chain = withClientKey(options.Keys, options.Recorder, chain)
	chain = withRecovery(chain)
	chain = withAuditFallback(options.Recorder, options.RequestComplete, chain)
	return withRuntimeEvidence(options.RuntimeEvidence, withRequestID(chain))
}

// controlQueryPresent reports any query delimiter in a health or readiness
// request target: a bare "?", an empty key or value, and any key are all
// rejected (spec section 5).
func controlQueryPresent(r *http.Request) bool {
	return r.URL.ForceQuery || r.URL.RawQuery != ""
}

func writeControlQueryError(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "query parameters are not supported"})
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

// Unwrap exposes the underlying writer to http.ResponseController so relays
// can set per-write deadlines and abort a committed response through the
// audit wrapper.
func (w *auditResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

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
		// A post-commit panic unwinds as http.ErrAbortHandler from recovery;
		// audit it (as its committed status) and emit its completion before
		// letting it abort the connection, so every protected request still
		// gets one row and exactly one RequestCompletion.
		defer func() {
			if recovered := recover(); recovered != nil {
				status := capture.status
				if status == 0 {
					status = http.StatusInternalServerError
				}
				if !RequestLogged(r.Context()) {
					recordAudit(r, recorder, clientKeyOrAudit(r), resolvedAuditSubscription(r), status, meter.OriginGateway, "api_error", nil)
				}
				emitRequestCompletion(r, complete, status, "api_error")
				panic(recovered)
			}
		}()
		next.ServeHTTP(capture, r)
		status := capture.status
		if status == 0 {
			status = http.StatusOK
		}
		if !RequestLogged(r.Context()) {
			errorType := auditErrorType(status)
			recordAudit(r, recorder, clientKeyOrAudit(r), resolvedAuditSubscription(r), status, meter.OriginGateway, errorType, nil)
		}
		emitRequestCompletion(r, complete, status, "")
	})
}

// emitRequestCompletion delivers the request's single RequestCompletion. A
// panicking consumer never changes the response. fallbackErrorType names a
// failure the audit did not record (api_error for a post-commit panic, whose
// committed status can be 200); otherwise a 4xx/5xx status maps to its type.
func emitRequestCompletion(r *http.Request, complete func(RequestCompletion), status int, fallbackErrorType string) {
	if complete == nil {
		return
	}
	event := auditSnapshot(r.Context())
	event.RequestID, _ = RequestIDFromContext(r.Context())
	if event.Status == 0 {
		event.Status = status
	}
	if event.ErrorType == "" {
		event.ErrorType = fallbackErrorType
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
	row := meter.RequestLogRow{
		RequestID: requestID, User: user, Device: device, Application: application,
		Surface: meter.SurfaceAnthropic, Origin: origin,
		Status: status, ErrorType: errorPointer, IncomingEndpoint: incomingEndpoint, UpstreamEndpoint: upstream,
		Diagnostics: auditSnapshot(r.Context()).Diagnostics, RequestKind: meter.KindInference,
	}
	attributeRequestLog(r, &row, key != nil, subscription)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
	defer cancel()
	recorder.RecordRequestLog(ctx, row)
	MarkRequestLogged(r.Context())
}

// attributeRequestLog sets the provider-aware attribution of one audit row.
//
// Pre-dispatch attribution is route-dependent by design. A hard-pinned
// /s/<pin>/anthropic request can only ever reach that Codex subscription,
// so an authenticated failure before dispatch there (say a 429 slot refusal
// on /s/pro/...) is recorded as openai/pro, exactly as migration 12
// backfilled every legacy row that carried a subscription. An unpinned
// /anthropic request has no provider until the gateway routes and
// dispatches it, so the same 429 there, or a 400 model-scan failure, is
// recorded with a null provider, account route, and subscription. An
// unauthenticated row (no client identity) is always all-null: it never
// reached dispatch. Once dispatched, the recorded binding wins: a native
// Anthropic request becomes anthropic/active-oauth with a null subscription
// and the provider endpoint it reached.
func attributeRequestLog(r *http.Request, row *meter.RequestLogRow, identified bool, subscription *credentials.Subscription) {
	if !identified {
		return
	}
	audit := requestAuditFromContext(r.Context())
	if subscription == nil && audit != nil {
		audit.mu.Lock()
		attributed, binding, dispatch, dispatched := audit.attributed, audit.binding, audit.dispatch, audit.dispatchSet
		audit.mu.Unlock()
		if attributed && binding.Provider == provider.KindAnthropic {
			providerKind, route := meter.ProviderAnthropic, meter.RouteActiveOAuth
			row.Provider, row.AccountRoute = &providerKind, &route
			if dispatched {
				row.CacheReadTokens, row.CacheWriteTokens = dispatch.CacheReadTokens, dispatch.CacheWriteTokens
				if dispatch.Upstream {
					if endpoint, ok := nativeUpstreamEndpoint(row.IncomingEndpoint); ok {
						row.UpstreamEndpoint = &endpoint
					}
				}
				switch {
				case dispatch.TransportOutcome == diagnostics.TransportClientCanceled:
					row.Origin = meter.OriginClient
				case dispatch.Upstream:
					row.Origin = meter.OriginProvider
				}
			}
			return
		}
		if attributed && binding.Provider == provider.KindOpenAI {
			subscription = &binding.Subscription
		}
	}
	if subscription == nil {
		return
	}
	providerKind, route := meter.ProviderOpenAI, meter.AccountRoute(*subscription)
	value := *subscription
	row.Subscription, row.Provider, row.AccountRoute = &value, &providerKind, &route
}

// nativeUpstreamEndpoint maps a canonical unpinned endpoint to the canonical
// Anthropic endpoint it is relayed to.
func nativeUpstreamEndpoint(incoming string) (string, bool) {
	switch incoming {
	case "/anthropic/v1/messages":
		return "https://api.anthropic.com/v1/messages", true
	case "/anthropic/v1/messages/count_tokens":
		return "https://api.anthropic.com/v1/messages/count_tokens", true
	case "/anthropic/v1/models":
		return "https://api.anthropic.com/v1/models", true
	case "/anthropic/v1/models/{model}":
		return "https://api.anthropic.com/v1/models/{model}", true
	}
	return "", false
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

// NewRequestID returns a fresh server-generated ULID in the same form as
// every inbound request ID; handoff usage rows use it as their own
// internal request ID.
func NewRequestID() string { return newULID() }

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
