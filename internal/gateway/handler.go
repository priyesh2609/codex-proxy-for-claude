package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// Unpinned multi-provider endpoints (spec §5). Routing matches the escaped
// request path, so an encoded spelling of a fixed endpoint is unknown.
const (
	pathMessages = "/anthropic/v1/messages"
	pathCount    = "/anthropic/v1/messages/count_tokens"
	pathModels   = "/anthropic/v1/models"
	prefixModel  = "/anthropic/v1/models/"
)

// DefaultMaxModelListBytes bounds the complete merged model-list response.
const DefaultMaxModelListBytes = 8 << 20

// Config wires the gateway. Every dependency is an interface or an injected
// function, so the gateway never imports httpserver, cli, surface, or
// anthropictransport (TestImportDAG).
type Config struct {
	Registry      modelregistry.Registry
	Coordinator   transition.Coordinator
	Native, Codex Adapter
	Discovery     NativeDiscovery
	Detail        NativeModelDetail
	NativeCounter ProviderCounter
	CodexCounter  ProviderCounter
	// NativeHeaders builds the closed internal Anthropic header view for one
	// request; the view is call-scoped and handed to the coordinator.
	NativeHeaders func(*http.Request) transition.NativeHeaderView
	// Body returns the outer-owned bounded body view (httpserver.BodyFromContext).
	Body func(context.Context) (provider.BodyView, bool)
	// ClientKeyID returns the authenticated local client-key ID.
	ClientKeyID func(context.Context) (string, bool)
	// RequestID returns the server-generated request ID.
	RequestID func(context.Context) (string, bool)
	// RegisterPanicTerminator installs the request's outer-recovery callback
	// (httpserver.RegisterPanicTerminator).
	RegisterPanicTerminator func(context.Context, func(responseCommitted bool)) bool
	// Diagnose receives closed, value-free diagnostic codes. Optional.
	Diagnose func(context.Context, string)
	// MaxModelListBytes bounds the merged model list; zero selects the default.
	MaxModelListBytes int
}

// Handler is the provider-neutral unpinned gateway surface.
type Handler struct {
	cfg Config
}

// New validates cfg. Every dependency except Diagnose is required.
func New(cfg Config) (*Handler, error) {
	if cfg.Registry == nil || cfg.Coordinator == nil || cfg.Native == nil || cfg.Codex == nil ||
		cfg.Discovery == nil || cfg.Detail == nil || cfg.NativeCounter == nil || cfg.CodexCounter == nil ||
		cfg.NativeHeaders == nil || cfg.Body == nil || cfg.ClientKeyID == nil || cfg.RequestID == nil ||
		cfg.RegisterPanicTerminator == nil || cfg.MaxModelListBytes < 0 {
		return nil, provider.Error("gateway_config_incomplete")
	}
	if cfg.MaxModelListBytes == 0 {
		cfg.MaxModelListBytes = DefaultMaxModelListBytes
	}
	return &Handler{cfg: cfg}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch {
	case path == pathMessages:
		if allowOnly(w, r, http.MethodPost) {
			h.serveMessages(w, r)
		}
	case path == pathCount:
		if allowOnly(w, r, http.MethodPost) {
			h.serveCount(w, r)
		}
	case path == pathModels:
		if allowOnly(w, r, http.MethodGet) {
			h.serveModels(w, r)
		}
	case strings.HasPrefix(path, prefixModel) && len(path) > len(prefixModel) && !strings.Contains(path[len(prefixModel):], "/"):
		if allowOnly(w, r, http.MethodGet) {
			h.serveModelDetail(w, r, path[len(prefixModel):])
		}
	default:
		writeError(w, http.StatusNotFound, "not_found_error", "not found")
	}
}

// allowOnly answers a recognized endpoint's unsupported method with 405 and
// the exact Allow header.
func allowOnly(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
	return false
}

// dispatch is one admitted POST request: its borrowed outer body, strict
// root model, and canonical session (empty selects the stateless branch).
type dispatch struct {
	body      provider.BodyView
	model     string
	sessionID string
	clientKey string
	requestID string
}

// admit applies the local POST rules in a fixed order: trailers (400),
// Content-Type ambiguity (400), media type (415), content encoding (415),
// body and strict root model (400), session header (400), and the
// authenticated key/request IDs. It writes the local error itself.
func (h *Handler) admit(w http.ResponseWriter, r *http.Request) (dispatch, bool) {
	if len(r.Trailer) > 0 || len(r.Header.Values("Trailer")) > 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request trailers are not supported")
		return dispatch{}, false
	}
	contentTypes := r.Header.Values("Content-Type")
	if len(contentTypes) > 1 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "ambiguous content-type")
		return dispatch{}, false
	}
	if len(contentTypes) != 1 || !jsonMediaType(contentTypes[0]) {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "content-type must be application/json")
		return dispatch{}, false
	}
	if encodings := r.Header.Values("Content-Encoding"); len(encodings) > 1 ||
		(len(encodings) == 1 && !strings.EqualFold(encodings[0], "identity")) {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported content-encoding")
		return dispatch{}, false
	}
	body, ok := h.cfg.Body(r.Context())
	if !ok || body == nil || body.Len() == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request body is required")
		return dispatch{}, false
	}
	model, ok := scanRootModel(body.Reader())
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request must be one JSON object with exactly one valid string model")
		return dispatch{}, false
	}
	sessionID, ok := sessionFromHeader(r.Header)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid x-claude-code-session-id")
		return dispatch{}, false
	}
	if sessionID != "" {
		// One canonical value for every consumer (F-103): the session key,
		// the Codex adapter's prompt_cache_key/session-id/thread-id, the
		// native forward, and the request log all read this header.
		for name := range r.Header {
			if strings.EqualFold(name, "X-Claude-Code-Session-Id") {
				delete(r.Header, name)
			}
		}
		r.Header.Set("X-Claude-Code-Session-Id", sessionID)
	}
	clientKey, keyOK := h.cfg.ClientKeyID(r.Context())
	requestID, idOK := h.cfg.RequestID(r.Context())
	if !keyOK || clientKey == "" || !idOK || requestID == "" {
		writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
		return dispatch{}, false
	}
	return dispatch{body: body, model: model, sessionID: sessionID, clientKey: clientKey, requestID: requestID}, true
}

// jsonMediaType accepts application/json with at most one charset=utf-8
// parameter, compared case-insensitively.
func jsonMediaType(value string) bool {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || mediaType != "application/json" || len(params) > 1 {
		return false
	}
	charset, ok := params["charset"]
	return len(params) == 0 || ok && strings.EqualFold(charset, "utf-8")
}

// route resolves the provider target against the one request snapshot. An
// exact Codex alias (advertised or callable compatibility form) wins; every
// other valid model ID goes to Anthropic unchanged. The returned selection
// borrows snapshot memory and is valid only until Snapshot.Release.
func route(snapshot modelregistry.Snapshot, model string) (transition.Target, *modelregistry.Selection) {
	if selection, ok := snapshot.Resolve(model, nil); ok {
		return transition.Target{Provider: provider.KindOpenAI, RequestedModel: model,
			SelectionFingerprint: selection.Fingerprint}, &selection
	}
	return transition.Target{Provider: provider.KindAnthropic, RequestedModel: model}, nil
}

func (h *Handler) prepareInput(r *http.Request, d dispatch, target transition.Target) transition.PrepareInput {
	sessionID := d.sessionID
	if sessionID != "" && !transition.InvalidAgentHeader(r.Header) && !hasHistory(r.Context(), d.body) {
		sessionID = ""
	}
	return transition.PrepareInput{
		ClientKeyID: d.clientKey, SessionID: sessionID, ParentRequestID: d.requestID,
		Target: target, Request: r, Body: d.body, NativeHeaders: h.cfg.NativeHeaders(r),
	}
}

// writeCoordinatorError maps a PrepareInference/ProjectForCount failure,
// always before any upstream dispatch. Session-gate waiter overflow and a
// fully referenced session store are a local 429 with Retry-After: 1; a request-shape or fixed
// protocol-limit violation is a local 400. Cancellation writes nothing: the
// client is gone.
func writeCoordinatorError(ctx context.Context, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, transition.ErrLegacyThinkingProvenanceUnavailable):
		writeErrorCode(w, http.StatusConflict, "invalid_request_error", string(transition.ErrLegacyThinkingProvenanceUnavailable),
			"thinking provenance is unavailable; start a fresh conversation")
	case errors.Is(err, transition.ErrSessionBusy), errors.Is(err, transition.ErrSessionCapacity):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "session is busy; retry shortly")
	case transition.IsRequestInvalid(err):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request exceeds a fixed protocol limit or is malformed")
	case ctx.Err() != nil:
		// The client went away: nothing is written. A context error from a
		// coordinator while the request context is live is an ordinary 500.
	default:
		writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
	}
}

// serveMessages dispatches one inference. Absent session and present session
// take the same single PrepareInference call: an empty SessionID is the
// coordinator's explicit stateless branch, which touches no store.
//
// Release order is fixed by defer order: PreparedRequest.Release, then
// Snapshot.Release, then (after return) the outer body invalidation.
func (h *Handler) serveMessages(w http.ResponseWriter, r *http.Request) {
	d, ok := h.admit(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	snapshot := h.cfg.Registry.Snapshot()
	defer snapshot.Release()
	target, selection := route(snapshot, d.model)
	adapter := h.cfg.Native
	if target.Provider == provider.KindOpenAI {
		adapter = h.cfg.Codex
	}
	// An absent session (d.sessionID == "") is the explicit stateless
	// branch: the same single PrepareInference call with an empty SessionID,
	// for which the coordinator uses its stateless projector and touches no
	// store, gate, pin, or transition state.
	prepared, err := h.cfg.Coordinator.PrepareInference(ctx, h.prepareInput(r, d, target))
	if err != nil || prepared == nil {
		if err == nil {
			err = provider.Error("gateway_prepare_nil")
		}
		writeCoordinatorError(ctx, w, err)
		return
	}
	defer prepared.Release()
	h.serveAdapter(w, r, adapter, prepared, target, selection)
}

// serveAdapter runs the adapter with a tracking observer and owns every
// terminal callback other than the adapter's single CommitResponse/Reject:
// Finished for an accepted outcome, and exactly one TerminateInternalPanic
// for an invalid outcome or a panic, always before the deferred releases.
func (h *Handler) serveAdapter(w http.ResponseWriter, r *http.Request, adapter Adapter,
	prepared transition.PreparedRequest, target transition.Target, selection *modelregistry.Selection) {
	observer := prepared.Observer()
	terminator := &panicTerminator{observer: observer}
	h.cfg.RegisterPanicTerminator(r.Context(), terminator.terminate)
	gatewayHeaders := w.Header().Clone()
	writer := &commitWriter{ResponseWriter: w}
	tracker := newTrackingObserver(observer)

	valid := func() (valid bool) {
		defer func() {
			if recovered := recover(); recovered != nil {
				terminator.terminate(writer.committed.Load())
				panic(recovered)
			}
		}()
		outcome := adapter.Serve(r.Context(), writer, r, prepared.Body(), target, selection, tracker)
		tracker.close()
		if !tracker.pairs(outcome) {
			return false
		}
		if outcome.Accepted {
			observer.Finished(outcome.PostCommit)
		}
		// The observer is terminal: a later panic (e.g. in a deferred
		// Release) must not reach TerminateInternalPanic.
		terminator.disarm()
		return true
	}()
	if valid {
		return
	}
	committed := writer.committed.Load()
	terminator.terminate(committed)
	h.diagnose(r.Context(), "gateway_invalid_outcome")
	if committed {
		panic(http.ErrAbortHandler)
	}
	header := w.Header()
	clear(header)
	for name, values := range gatewayHeaders {
		header[name] = values
	}
	writeError(w, http.StatusInternalServerError, "api_error", "internal server error")
}

func (h *Handler) diagnose(ctx context.Context, code string) {
	if h.cfg.Diagnose != nil {
		h.cfg.Diagnose(ctx, code)
	}
}

// ---- strict session scanner ----

// sessionFromHeader returns the canonical x-claude-code-session-id, or "" when
// absent (the stateless branch). A present header must be exactly one value
// across every spelling of the name, and that value, with ASCII A-F
// lowercased, must be a canonical RFC UUID: version 1-8, variant 8|9|a|b.
// The returned value is always lowercase.
func sessionFromHeader(header http.Header) (string, bool) {
	var values []string
	for name, vs := range header {
		if strings.EqualFold(name, "X-Claude-Code-Session-Id") {
			values = append(values, vs...)
		}
	}
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	// F-103: `claude -p --session-id "$(uuidgen)"` on macOS sends
	// 028C1814-F661-404B-9E8D-B368DF7A5033; it was a local 400 that Claude
	// Code retried 6 times. Like v1, the gateway now lowercases A-F (ASCII
	// only, so no other character can turn into a hex digit) and applies the
	// unchanged canonical check to the result: 028c1814-f661-404b-9e8d-
	// b368df7a5033 is served, while a wrong shape, version, or variant in
	// either case is still a 400.
	lowered := asciiLower(values[0])
	if !canonicalSessionID(lowered) {
		return "", false
	}
	return lowered, true
}

func asciiLower(v string) string {
	b := []byte(v)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func canonicalSessionID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return v[14] >= '1' && v[14] <= '8' && strings.IndexByte("89ab", v[19]) >= 0
}

// ---- strict root model scanner ----

const (
	maxJSONDepth = 10000
	// maxModelRaw bounds the captured raw model string: 512 bytes, each at
	// most a six-byte escape.
	maxModelRaw = 6 * provider.MaxModelIDBytes
	maxKeyRaw   = 64
)

// scanRootModel validates that r holds exactly one complete JSON object with
// no trailing data, and returns its single root "model" string. Nested
// "model" members are ordinary data. It streams the borrowed view through a
// small buffer and never copies the body.
func scanRootModel(r io.Reader) (string, bool) {
	s := &jsonScanner{r: bufio.NewReaderSize(r, 16<<10)}
	c, ok := s.skipWS()
	if !ok || c != '{' {
		return "", false
	}
	var model string
	seen := false
	c, ok = s.skipWS()
	if !ok {
		return "", false
	}
	if c != '}' {
		for {
			if c != '"' {
				return "", false
			}
			key, overflow, ok := s.str(maxKeyRaw)
			if !ok {
				return "", false
			}
			if c, ok = s.skipWS(); !ok || c != ':' {
				return "", false
			}
			if c, ok = s.skipWS(); !ok {
				return "", false
			}
			if !overflow && decodedEquals(key, "model") {
				if seen || c != '"' {
					return "", false
				}
				seen = true
				raw, overflow, ok := s.str(maxModelRaw)
				if !ok || overflow {
					return "", false
				}
				if model, ok = decodeModel(raw); !ok {
					return "", false
				}
			} else if !s.value(c, 1) {
				return "", false
			}
			if c, ok = s.skipWS(); !ok {
				return "", false
			}
			if c == '}' {
				break
			}
			if c != ',' {
				return "", false
			}
			if c, ok = s.skipWS(); !ok {
				return "", false
			}
		}
	}
	if _, more := s.skipWS(); more || s.err != nil {
		return "", false
	}
	return model, seen
}

func decodedEquals(raw []byte, want string) bool {
	if !strings.Contains(string(raw), `\`) {
		return string(raw) == want
	}
	var decoded string
	return json.Unmarshal(append(append([]byte{'"'}, raw...), '"'), &decoded) == nil && decoded == want
}

func decodeModel(raw []byte) (string, bool) {
	if !utf8.Valid(raw) {
		return "", false
	}
	model := string(raw)
	if strings.Contains(model, `\`) {
		model = ""
		if json.Unmarshal(append(append([]byte{'"'}, raw...), '"'), &model) != nil {
			return "", false
		}
	}
	return model, provider.ValidModelID(model)
}

type jsonScanner struct {
	r   *bufio.Reader
	err error
}

func (s *jsonScanner) next() (byte, bool) {
	c, err := s.r.ReadByte()
	if err != nil {
		if err != io.EOF {
			s.err = err
		}
		return 0, false
	}
	return c, true
}

func (s *jsonScanner) skipWS() (byte, bool) {
	for {
		c, ok := s.next()
		if !ok {
			return 0, false
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c, true
		}
	}
}

// str consumes a string whose opening quote was read, validating escapes and
// rejecting raw control bytes. It captures at most limit raw bytes and
// reports overflow beyond that.
func (s *jsonScanner) str(limit int) (raw []byte, overflow, ok bool) {
	capture := func(c byte) {
		if len(raw) < limit {
			raw = append(raw, c)
		} else {
			overflow = true
		}
	}
	for {
		c, ok := s.next()
		if !ok || c < 0x20 {
			return nil, false, false
		}
		if c == '"' {
			return raw, overflow, true
		}
		capture(c)
		if c != '\\' {
			continue
		}
		e, ok := s.next()
		if !ok {
			return nil, false, false
		}
		capture(e)
		switch e {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			for range 4 {
				h, ok := s.next()
				if !ok || !isHex(h) {
					return nil, false, false
				}
				capture(h)
			}
		default:
			return nil, false, false
		}
	}
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// value validates one JSON value whose first byte c was already read.
func (s *jsonScanner) value(c byte, depth int) bool {
	if depth > maxJSONDepth {
		return false
	}
	switch {
	case c == '{':
		return s.container('}', depth, true)
	case c == '[':
		return s.container(']', depth, false)
	case c == '"':
		_, _, ok := s.str(0)
		return ok
	case c == 't':
		return s.literal("rue")
	case c == 'f':
		return s.literal("alse")
	case c == 'n':
		return s.literal("ull")
	case c == '-' || c >= '0' && c <= '9':
		return s.number(c)
	}
	return false
}

func (s *jsonScanner) container(end byte, depth int, object bool) bool {
	c, ok := s.skipWS()
	if !ok {
		return false
	}
	if c == end {
		return true
	}
	for {
		if object {
			if c != '"' {
				return false
			}
			if _, _, ok := s.str(0); !ok {
				return false
			}
			if c, ok = s.skipWS(); !ok || c != ':' {
				return false
			}
			if c, ok = s.skipWS(); !ok {
				return false
			}
		}
		if !s.value(c, depth+1) {
			return false
		}
		if c, ok = s.skipWS(); !ok {
			return false
		}
		if c == end {
			return true
		}
		if c != ',' {
			return false
		}
		if c, ok = s.skipWS(); !ok {
			return false
		}
	}
}

func (s *jsonScanner) literal(rest string) bool {
	for i := 0; i < len(rest); i++ {
		if c, ok := s.next(); !ok || c != rest[i] {
			return false
		}
	}
	return true
}

// number validates -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)? and leaves
// the first byte after it unread.
func (s *jsonScanner) number(c byte) bool {
	if c == '-' {
		var ok bool
		if c, ok = s.next(); !ok {
			return false
		}
	}
	switch {
	case c == '0':
	case c >= '1' && c <= '9':
		s.digits()
	default:
		return false
	}
	c, ok := s.next()
	if !ok {
		return s.err == nil
	}
	if c == '.' {
		if !s.digits() {
			return false
		}
		if c, ok = s.next(); !ok {
			return s.err == nil
		}
	}
	if c == 'e' || c == 'E' {
		if c, ok = s.next(); !ok {
			return false
		}
		if c != '+' && c != '-' {
			_ = s.r.UnreadByte()
		}
		return s.digits()
	}
	_ = s.r.UnreadByte()
	return true
}

// digits consumes [0-9]+ and reports whether at least one was present.
func (s *jsonScanner) digits() bool {
	n := 0
	for {
		c, ok := s.next()
		if !ok {
			return n > 0
		}
		if c < '0' || c > '9' {
			_ = s.r.UnreadByte()
			return n > 0
		}
		n++
	}
}

// ---- local Anthropic-compatible errors ----

func writeError(w http.ResponseWriter, status int, errorType, message string) {
	writeErrorCode(w, status, errorType, "", message)
}

func writeErrorCode(w http.ResponseWriter, status int, errorType, code, message string) {
	type detail struct {
		Type    string `json:"type"`
		Code    string `json:"code,omitempty"`
		Message string `json:"message"`
	}
	body, _ := json.Marshal(struct {
		Type  string `json:"type"`
		Error detail `json:"error"`
	}{Type: "error", Error: detail{Type: errorType, Code: code, Message: message}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// hasHistory reports whether the body holds an assistant message or tools.
// A request with neither (a client background call such as the quota probe,
// /model check, or title generation) takes the stateless branch and never
// initializes or moves the session binding (spec amendment S114). A scan
// error keeps the session ID so the coordinator reports it as before.
func hasHistory(ctx context.Context, body provider.BodyView) bool {
	ok, err := transition.NeedsSession(ctx, body, new(transition.Scratch))
	return err != nil || ok
}
