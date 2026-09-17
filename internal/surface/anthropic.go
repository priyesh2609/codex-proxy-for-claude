package surface

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/translate"
)

const (
	defaultMaxOutputTokens = 16_384
	modelCreatedAt         = "2026-09-17T00:00:00Z"
)

type FrameStream interface {
	Next() (codex.Frame, error)
	Close() error
}

type StreamResponses func(context.Context, codex.ResponsesRequest) (FrameStream, error)

type CatalogLookup func(credentials.Subscription) []codex.Model

type Dependencies struct {
	Config         config.Config
	Catalog        CatalogLookup
	Router         *router.Router
	Clients        map[credentials.Subscription]StreamResponses
	Limiter        *meter.Limiter
	Limits         meter.Limits
	Recorder       *meter.Recorder
	SigStore       *translate.SigStore
	SignatureKey   []byte
	ProviderTotals *translate.ProviderTotalCache
	Scale          *translate.ScaleDiagnostics
}

type Handler struct {
	deps Dependencies
}

func New(dependencies Dependencies) (*Handler, error) {
	if dependencies.Catalog == nil || dependencies.Router == nil || dependencies.Limiter == nil || dependencies.Recorder == nil || dependencies.SigStore == nil || dependencies.ProviderTotals == nil {
		return nil, errors.New("anthropic surface dependencies unavailable")
	}
	return &Handler{deps: dependencies}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pathSubscription, endpoint, ok := parseEndpoint(r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found_error", "endpoint not found")
		return
	}
	key, ok := httpserver.ClientKeyFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid api key")
		return
	}
	switch {
	case r.Method == http.MethodGet && endpoint == "models":
		h.listModels(w, pathSubscription)
	case r.Method == http.MethodGet && strings.HasPrefix(endpoint, "models/"):
		h.modelDetail(w, pathSubscription, strings.TrimPrefix(endpoint, "models/"))
	case r.Method == http.MethodPost && endpoint == "messages/count_tokens":
		h.countTokens(w, r, key, pathSubscription)
	case r.Method == http.MethodPost && endpoint == "messages":
		h.messages(w, r, key, pathSubscription)
	default:
		writeError(w, http.StatusNotFound, "not_found_error", "endpoint not found")
	}
}

type messageState struct {
	status         int
	origin         meter.LogOrigin
	errorType      string
	subscription   *credentials.Subscription
	sessionID      string
	promptCacheKey string
	affinityTarget string
	cacheRead      int64
	cacheWrite     int64
	upstream       bool
	usageRecorded  bool
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	state := &messageState{status: http.StatusInternalServerError, origin: meter.OriginGateway, sessionID: r.Header.Get("x-claude-code-session-id")}
	defer h.recordMessageLog(r, key, state)
	body, err := readRequestBody(r)
	if err != nil {
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		writeError(w, state.status, state.errorType, "invalid request")
		return
	}
	request, _, err := canonical.ParseAnthropic(body, state.sessionID)
	zero(body)
	if err != nil {
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		writeError(w, state.status, state.errorType, "invalid request")
		return
	}
	requestedModel := request.Model
	request.Model = strings.TrimSuffix(request.Model, "[1m]")
	oneMillion := strings.HasSuffix(requestedModel, "[1m]")
	attempts := make([]router.AttemptOutcome, 0, 2)
	maxAttempts := h.aliasAttemptLimit(request.Model)
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for iteration := 0; iteration < maxAttempts+1; iteration++ {
		if err := r.Context().Err(); err != nil {
			state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
			writeError(w, state.status, state.errorType, "client canceled request")
			return
		}
		resolution, resolveErr := h.deps.Router.Resolve(router.Request{
			Alias: request.Model, Surface: router.SurfaceAnthropic, PathSubscription: pin,
			SessionID: state.sessionID, Attempts: attempts,
			LocalEligible: func(subscription credentials.Subscription) bool {
				return h.deps.Limiter.Available(subscription, h.deps.Limits).Allowed
			},
		})
		if resolveErr != nil {
			state.status = resolveStatus(resolveErr, len(attempts) > 0)
			state.errorType = resolveErrorType(resolveErr, len(attempts) > 0)
			writeResolveOrAttemptError(w, resolveErr, len(attempts) > 0)
			return
		}
		state.subscription = subscriptionPointer(resolution.Subscription)
		state.affinityTarget = string(resolution.TargetID)
		lease, decision := h.deps.Limiter.Acquire(resolution.Subscription, h.deps.Limits)
		if !decision.Allowed {
			h.deps.Router.Release(resolution.Permit)
			if pin == nil {
				continue
			}
			state.status, state.errorType = http.StatusTooManyRequests, "rate_limit_error"
			w.Header().Set("Retry-After", retryAfterSeconds(decision.RetryAfter))
			writeError(w, state.status, state.errorType, "rate limit exceeded")
			return
		}

		metadata := modelMetadata(h.deps.Catalog(resolution.Subscription), resolution.Model)
		pipeline := pipelineContext(resolution, key.ID, state.sessionID, oneMillion, metadata)
		translation, translateErr := translate.ToResponses(request, pipeline, h.deps.SigStore, h.deps.SignatureKey)
		if translateErr != nil {
			lease.Release()
			h.deps.Router.Release(resolution.Permit)
			state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
			writeError(w, state.status, state.errorType, "invalid request")
			return
		}
		state.promptCacheKey = translation.PromptCacheKey
		client := h.deps.Clients[resolution.Subscription]
		if client == nil {
			zero(translation.Body)
			lease.Release()
			h.deps.Router.Release(resolution.Permit)
			state.status, state.errorType = http.StatusServiceUnavailable, "api_error"
			writeError(w, state.status, state.errorType, "service unavailable")
			return
		}
		startedAt := time.Now()
		stream, upstreamErr := client(r.Context(), codex.ResponsesRequest{SessionID: translation.SessionID, Body: translation.Body})
		zero(translation.Body)
		state.upstream = true
		if upstreamErr != nil {
			lease.Release()
			if canceled(r.Context(), upstreamErr) {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				writeError(w, state.status, state.errorType, "client canceled request")
				return
			}
			outcome, retry := h.settleFailure(resolution.Permit, upstreamErr)
			if retry && pin == nil {
				attempts = append(attempts, outcome)
				continue
			}
			state.origin = meter.OriginProvider
			h.writeProviderError(w, state, upstreamErr)
			return
		}

		result := h.consumeStream(w, r, request.Stream, stream, pipeline, requestedModel, translation.ToolNames, startedAt)
		_ = stream.Close()
		lease.Release()
		if result.err != nil {
			if canceled(r.Context(), result.err) {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				if !result.committed {
					writeError(w, state.status, state.errorType, "client canceled request")
				}
				return
			}
			failure := result.err
			if !isProviderFailure(failure) {
				failure = &codex.ProviderError{Kind: codex.ErrorMalformedStream}
			}
			outcome, retry := h.settleFailure(resolution.Permit, failure)
			if retry && pin == nil && !result.committed {
				attempts = append(attempts, outcome)
				continue
			}
			state.origin, state.status, state.errorType = meter.OriginProvider, http.StatusBadGateway, "api_error"
			if result.committed {
				writeStreamError(w, "api_error", "upstream stream failed")
			} else {
				writeError(w, state.status, state.errorType, "upstream request failed")
			}
			return
		}

		h.deps.Router.Success(resolution.Permit)
		state.status, state.origin, state.errorType = http.StatusOK, meter.OriginProvider, ""
		state.cacheRead, state.cacheWrite = result.raw.CacheReadTokens, result.raw.CacheWriteTokens
		h.deps.ProviderTotals.Remember(pipeline, result.raw.InputTokens)
		recordContext, cancelRecord := detachedContext(r.Context())
		if h.deps.Recorder.RecordUsage(recordContext, meter.UsageRow{
			RequestID: requestID(r), User: key.User, Device: key.Device, Application: key.Application,
			Surface: meter.SurfaceAnthropic, Subscription: resolution.Subscription,
			RequestedModel: requestedModel, ActualModel: resolution.Model, ProviderUsage: result.raw,
			TTFTMillis: result.ttft, Status: http.StatusOK,
		}) {
			state.usageRecorded = true
		}
		cancelRecord()
		return
	}
	state.status, state.errorType = http.StatusBadGateway, "api_error"
	writeError(w, state.status, state.errorType, "upstream request failed")
}

type consumeResult struct {
	raw       canonical.ProviderUsage
	ttft      *int64
	err       error
	committed bool
}

func (h *Handler) consumeStream(w http.ResponseWriter, r *http.Request, streaming bool, stream FrameStream, pipeline canonical.PipelineContext, requestedModel string, names translate.ToolNameMap, started time.Time) consumeResult {
	translator := translate.NewEventTranslator(pipeline, requestedModel, names, h.deps.SigStore, h.deps.SignatureKey, translate.EventOptions{ScaleDiagnostics: h.deps.Scale})
	events := make([]canonical.Event, 0, 16)
	result := consumeResult{}
	for {
		frame, err := stream.Next()
		if err != nil {
			result.err = err
			return result
		}
		translated, err := translator.Consume(frame)
		if err != nil {
			result.err = err
			return result
		}
		for _, event := range translated {
			if result.ttft == nil {
				millis := time.Since(started).Milliseconds()
				if millis < 0 {
					millis = 0
				}
				result.ttft = &millis
			}
			if event.Kind == canonical.EventMessageDelta {
				result.raw = event.RawUsage
			}
			events = append(events, event)
			if streaming {
				if err := writeSSEEvent(w, event); err != nil {
					result.err = err
					return result
				}
				result.committed = true
			}
			if event.Kind == canonical.EventMessageStop {
				if err := translator.Finish(); err != nil {
					result.err = err
					return result
				}
				if !streaming {
					body, err := translate.ReduceAnthropic(events)
					if err != nil {
						result.err = err
						return result
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, err = w.Write(append(body, '\n'))
					if err != nil {
						result.err = err
						return result
					}
					result.committed = true
				}
				return result
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, event canonical.Event) error {
	payload, err := translate.MarshalAnthropicEvent(event)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Kind, payload); err != nil {
		return err
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

func writeStreamError(w http.ResponseWriter, errorType, message string) {
	payload, _ := json.Marshal(errorEnvelope{Type: "error", Error: errorDetail{Type: errorType, Message: message}})
	_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (h *Handler) settleFailure(permit router.Permit, err error) (router.AttemptOutcome, bool) {
	var provider *codex.ProviderError
	if !errors.As(err, &provider) {
		return h.deps.Router.Strike(permit, router.FailureTransport, 0)
	}
	switch provider.Kind {
	case codex.ErrorRateLimit:
		return h.deps.Router.Strike(permit, router.FailureRateLimit, provider.RetryAfter)
	case codex.ErrorUpstream5xx:
		return h.deps.Router.Strike(permit, router.FailureServer, 0)
	case codex.ErrorTransport, codex.ErrorMalformedStream:
		return h.deps.Router.Strike(permit, router.FailureTransport, 0)
	default:
		h.deps.Router.Release(permit)
		return router.AttemptOutcome{}, false
	}
}

func (h *Handler) writeProviderError(w http.ResponseWriter, state *messageState, err error) {
	var provider *codex.ProviderError
	if !errors.As(err, &provider) {
		state.status, state.errorType = http.StatusBadGateway, "api_error"
		writeError(w, state.status, state.errorType, "upstream request failed")
		return
	}
	switch provider.Kind {
	case codex.ErrorAuth:
		state.status, state.errorType = http.StatusUnauthorized, "authentication_error"
		writeError(w, state.status, state.errorType, "subscription authentication required")
	case codex.ErrorRateLimit:
		state.status, state.errorType = http.StatusTooManyRequests, "rate_limit_error"
		w.Header().Set("Retry-After", retryAfterSeconds(provider.RetryAfter))
		writeError(w, state.status, state.errorType, "rate limit exceeded")
	case codex.ErrorUpstream4xx:
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		message := provider.Message
		if message == "" {
			message = "upstream rejected request"
		}
		writeError(w, state.status, state.errorType, message)
	default:
		state.status, state.errorType = http.StatusBadGateway, "api_error"
		writeError(w, state.status, state.errorType, "upstream request failed")
	}
}

func (h *Handler) aliasAttemptLimit(alias string) int {
	return len(h.deps.Config.Aliases[alias].Targets)
}

func (h *Handler) recordMessageLog(r *http.Request, key *clientkeys.Record, state *messageState) {
	if h.deps.Recorder == nil {
		return
	}
	user, device, application := key.User, key.Device, key.Application
	var errorType, promptCacheKey, sessionID, affinity, upstream *string
	if state.errorType != "" {
		errorType = &state.errorType
	}
	if state.promptCacheKey != "" {
		promptCacheKey = &state.promptCacheKey
	}
	if state.sessionID != "" {
		sessionID = &state.sessionID
	}
	if state.affinityTarget != "" {
		affinity = &state.affinityTarget
	}
	if state.upstream {
		value := codex.ResponsesURL
		upstream = &value
	}
	recordContext, cancelRecord := detachedContext(r.Context())
	h.deps.Recorder.RecordRequestLog(recordContext, meter.RequestLogRow{
		RequestID: requestID(r), User: &user, Device: &device, Application: &application,
		Surface: meter.SurfaceAnthropic, Subscription: state.subscription, SessionID: sessionID,
		PromptCacheKey: promptCacheKey, CacheReadTokens: state.cacheRead, CacheWriteTokens: state.cacheWrite,
		AffinityTarget: affinity, Origin: state.origin, Status: state.status, ErrorType: errorType,
		IncomingEndpoint: r.URL.Path, UpstreamEndpoint: upstream,
	})
	cancelRecord()
	httpserver.MarkRequestLogged(r.Context())
}

func detachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	return context.WithTimeout(detached, time.Second)
}

func requestID(r *http.Request) string {
	value, _ := httpserver.RequestIDFromContext(r.Context())
	return value
}

func canceled(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isProviderFailure(err error) bool {
	var provider *codex.ProviderError
	return errors.As(err, &provider)
}

func subscriptionPointer(value credentials.Subscription) *credentials.Subscription {
	copy := value
	return &copy
}

func resolveStatus(err error, attempted bool) int {
	var routeError *router.ResolveError
	if !errors.As(err, &routeError) {
		return http.StatusServiceUnavailable
	}
	switch routeError.Code {
	case router.ErrorNotFound:
		return http.StatusNotFound
	case router.ErrorAuthentication:
		return http.StatusUnauthorized
	case router.ErrorExhausted429:
		return http.StatusTooManyRequests
	default:
		if attempted {
			return http.StatusBadGateway
		}
		return http.StatusServiceUnavailable
	}
}

func resolveErrorType(err error, attempted bool) string {
	status := resolveStatus(err, attempted)
	switch status {
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

func writeResolveOrAttemptError(w http.ResponseWriter, err error, attempted bool) {
	if !attempted {
		writeResolveError(w, err)
		return
	}
	var routeError *router.ResolveError
	if errors.As(err, &routeError) && routeError.Code == router.ErrorExhausted429 {
		if routeError.RetryAfter > 0 {
			w.Header().Set("Retry-After", retryAfterSeconds(routeError.RetryAfter))
		}
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
		return
	}
	writeError(w, http.StatusBadGateway, "api_error", "upstream request failed")
}

func zero(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func parseEndpoint(path string) (*credentials.Subscription, string, bool) {
	if rest, ok := strings.CutPrefix(path, "/anthropic/v1/"); ok && rest != "" {
		return nil, rest, true
	}
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		prefix := "/s/" + string(subscription) + "/anthropic/v1/"
		if rest, ok := strings.CutPrefix(path, prefix); ok && rest != "" {
			value := subscription
			return &value, rest, true
		}
	}
	return nil, "", false
}

type modelView struct {
	Type           string            `json:"type"`
	ID             string            `json:"id"`
	DisplayName    string            `json:"display_name"`
	CreatedAt      string            `json:"created_at"`
	MaxInputTokens int               `json:"max_input_tokens"`
	MaxTokens      int               `json:"max_tokens"`
	Capabilities   modelCapabilities `json:"capabilities"`
}

type modelCapabilities struct {
	Batch             bool                  `json:"batch"`
	Citations         bool                  `json:"citations"`
	ImageInput        bool                  `json:"image_input"`
	ContextManagement contextManagementCaps `json:"context_management"`
}

type contextManagementCaps struct {
	ClearThinking20251015 bool `json:"clear_thinking_20251015"`
	ClearToolUses20250919 bool `json:"clear_tool_uses_20250919"`
}

func (h *Handler) listModels(w http.ResponseWriter, pin *credentials.Subscription) {
	models := h.models(pin)
	writeJSON(w, http.StatusOK, struct {
		Data    []modelView `json:"data"`
		HasMore bool        `json:"has_more"`
		FirstID string      `json:"first_id,omitempty"`
		LastID  string      `json:"last_id,omitempty"`
	}{Data: models, HasMore: false, FirstID: firstModelID(models), LastID: lastModelID(models)})
}

func (h *Handler) modelDetail(w http.ResponseWriter, pin *credentials.Subscription, id string) {
	for _, model := range h.models(pin) {
		if model.ID == id {
			writeJSON(w, http.StatusOK, model)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found_error", "model not found")
}

func (h *Handler) models(pin *credentials.Subscription) []modelView {
	aliases := make([]string, 0, len(h.deps.Config.Aliases))
	for alias := range h.deps.Config.Aliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	views := make([]modelView, 0, len(aliases))
	for _, name := range aliases {
		alias := h.deps.Config.Aliases[name]
		models := h.filteredAliasModels(alias, pin)
		if len(models) == 0 {
			continue
		}
		view := modelView{Type: "model", ID: name, DisplayName: alias.DisplayName, CreatedAt: modelCreatedAt, Capabilities: modelCapabilities{ImageInput: true}}
		if view.DisplayName == "" {
			view.DisplayName = name
		}
		view.MaxInputTokens = minimumInput(models)
		view.MaxTokens = minimumOutput(models)
		views = append(views, view)
		if everyMillion(models) {
			oneMillion := view
			oneMillion.ID += "[1m]"
			oneMillion.DisplayName += " [1m]"
			views = append(views, oneMillion)
		}
	}
	return views
}

func (h *Handler) filteredAliasModels(alias config.Alias, pin *credentials.Subscription) []codex.Model {
	if len(alias.Surfaces) != 0 && !contains(alias.Surfaces, string(router.SurfaceAnthropic)) {
		return nil
	}
	configured := configuredModels(h.deps.Config)
	denied := make(map[string]struct{}, len(h.deps.Config.Denylist))
	for _, value := range h.deps.Config.Denylist {
		denied[value] = struct{}{}
	}
	var result []codex.Model
	for _, candidate := range alias.Targets {
		target, err := router.ParseTarget(candidate.Target, h.deps.Config.ModelNamespaceSeparator)
		if err != nil || (pin != nil && target.Subscription != *pin) {
			continue
		}
		if _, blocked := denied[target.Model]; blocked {
			continue
		}
		if _, blocked := denied[candidate.Target]; blocked {
			continue
		}
		models, exists := configured[target.Subscription]
		if !exists || (!models.Auto && !contains(models.IDs, target.Model)) {
			continue
		}
		for _, live := range h.deps.Catalog(target.Subscription) {
			if live.ID == target.Model {
				result = append(result, live)
				break
			}
		}
	}
	return result
}

func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	var data json.RawMessage
	data, err := readRequestBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	sessionID := r.Header.Get("x-claude-code-session-id")
	request, _, err := canonical.ParseAnthropic(data, sessionID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	requestedModel := request.Model
	request.Model = strings.TrimSuffix(request.Model, "[1m]")
	resolution, err := h.deps.Router.Resolve(router.Request{Alias: request.Model, Surface: router.SurfaceAnthropic, PathSubscription: pin, SessionID: sessionID})
	if err != nil {
		writeResolveError(w, err)
		return
	}
	h.deps.Router.Release(resolution.Permit)
	metadata := modelMetadata(h.deps.Catalog(resolution.Subscription), resolution.Model)
	context := pipelineContext(resolution, key.ID, sessionID, strings.HasSuffix(requestedModel, "[1m]"), metadata)
	local, err := translate.CountLocalTokensWithContext(request, context, h.deps.SigStore, h.deps.SignatureKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	count := h.deps.ProviderTotals.Estimate(context, local, translate.ScaleOptions{RequestedModel: requestedModel, Eligible: strings.HasSuffix(requestedModel, "[1m]"), MaxInputTokens: metadata.MaxInputTokens, Diagnostics: h.deps.Scale})
	writeJSON(w, http.StatusOK, struct {
		InputTokens int64 `json:"input_tokens"`
	}{InputTokens: count})
}

func pipelineContext(resolution router.Resolution, keyID, sessionID string, oneMillion bool, metadata canonical.ModelMetadata) canonical.PipelineContext {
	cacheKey := sessionID
	if cacheKey == "" {
		digest := sha256.Sum256([]byte(keyID))
		cacheKey = "key:" + hex.EncodeToString(digest[:])[:12]
	}
	return canonical.PipelineContext{
		Subscription: string(resolution.Subscription), KeyID: keyID, DropContinuity: resolution.DropContinuity,
		PromptCacheKey: cacheKey, SessionID: sessionID, ResolvedModel: resolution.Model,
		Model: metadata, OneMillionEligible: oneMillion,
	}
}

func modelMetadata(models []codex.Model, id string) canonical.ModelMetadata {
	for _, model := range models {
		if model.ID == id {
			return canonical.ModelMetadata{MaxInputTokens: int64(model.MaxInputTokens), MaxOutputTokens: int64(model.MaxOutputTokens), MaxContextTokens: int64(model.MaxContextTokens), ResponsesLite: model.UseResponsesLite}
		}
	}
	return canonical.ModelMetadata{}
}

func configuredModels(cfg config.Config) map[credentials.Subscription]config.Models {
	result := make(map[credentials.Subscription]config.Models, len(cfg.Subscriptions))
	for _, subscription := range cfg.Subscriptions {
		result[credentials.Subscription(subscription.Name)] = subscription.Models
	}
	return result
}

func minimumInput(models []codex.Model) int {
	minimum := 0
	for _, model := range models {
		if model.MaxInputTokens > 0 && (minimum == 0 || model.MaxInputTokens < minimum) {
			minimum = model.MaxInputTokens
		}
	}
	return minimum
}

func minimumOutput(models []codex.Model) int {
	minimum := 0
	for _, model := range models {
		value := model.MaxOutputTokens
		if value <= 0 {
			value = defaultMaxOutputTokens
		}
		if minimum == 0 || value < minimum {
			minimum = value
		}
	}
	return minimum
}

func everyMillion(models []codex.Model) bool {
	if len(models) == 0 {
		return false
	}
	for _, model := range models {
		if model.MaxContextTokens < 1_000_000 {
			return false
		}
	}
	return true
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func firstModelID(models []modelView) string {
	if len(models) == 0 {
		return ""
	}
	return models[0].ID
}

func lastModelID(models []modelView) string {
	if len(models) == 0 {
		return ""
	}
	return models[len(models)-1].ID
}

func readRequestBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

func writeResolveError(w http.ResponseWriter, err error) {
	var routeError *router.ResolveError
	if !errors.As(err, &routeError) {
		writeError(w, http.StatusServiceUnavailable, "api_error", "service unavailable")
		return
	}
	switch routeError.Code {
	case router.ErrorNotFound:
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
	case router.ErrorAuthentication:
		writeError(w, http.StatusUnauthorized, "authentication_error", "subscription authentication required")
	case router.ErrorExhausted429:
		if routeError.RetryAfter > 0 {
			w.Header().Set("Retry-After", retryAfterSeconds(routeError.RetryAfter))
		}
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
	default:
		writeError(w, http.StatusServiceUnavailable, "api_error", "service unavailable")
	}
}

func retryAfterSeconds(duration time.Duration) string {
	seconds := int64(duration / time.Second)
	if duration%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		seconds = 1
	}
	return strconv.FormatInt(seconds, 10)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
