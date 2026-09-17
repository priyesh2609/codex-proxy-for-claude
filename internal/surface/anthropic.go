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
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/translate"
)

const (
	defaultMaxOutputTokens = 16_384
	modelCreatedAt         = "2026-09-17T00:00:00Z"
	subscriptionHeader     = "X-Codex-Proxy-Subscription"
	upstreamAttemptsHeader = "X-Codex-Proxy-Upstream-Attempts"
)

type FrameStream interface {
	Next() (codex.Frame, error)
	Close() error
}

type StreamResponses func(context.Context, codex.ResponsesRequest) (FrameStream, error)

type CatalogLookup func(credentials.Subscription) []codex.Model

type LocalLimiter interface {
	Available(credentials.Subscription, meter.Limits) meter.Decision
	Acquire(credentials.Subscription, meter.Limits) (*meter.Lease, meter.Decision)
}

type Dependencies struct {
	Config         config.Config
	Catalog        CatalogLookup
	Router         *router.Router
	Clients        map[credentials.Subscription]StreamResponses
	Limiter        LocalLimiter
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
	if _, ok := canonicalizeClaudeSessionID(r.Header); !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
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

func canonicalizeClaudeSessionID(header http.Header) (string, bool) {
	values := make([]string, 0, 1)
	for name, candidates := range header {
		if strings.EqualFold(name, "x-claude-code-session-id") {
			values = append(values, candidates...)
			delete(header, name)
		}
	}
	if len(values) == 0 || (len(values) == 1 && values[0] == "") {
		return "", true
	}
	if len(values) != 1 || !canonicalUUID(values[0]) {
		return "", false
	}
	canonical := strings.ToLower(values[0])
	header.Set("x-claude-code-session-id", canonical)
	return canonical, true
}

func canonicalUUID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for index, character := range []byte(value) {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return false
		}
	}
	return true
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
	requestedModel string
	actualModel    string
	diagnostics    map[string]struct{}
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	state := &messageState{status: http.StatusInternalServerError, origin: meter.OriginGateway, sessionID: r.Header.Get("x-claude-code-session-id"), subscription: cloneSubscription(pin)}
	defer h.recordMessageLog(r, key, state)
	body, err := readRequestBody(r)
	if err != nil {
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		writeError(w, state.status, state.errorType, "invalid request")
		return
	}
	request, parseDiagnostics, err := canonical.ParseAnthropic(body, state.sessionID)
	zero(body)
	if err != nil {
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		writeError(w, state.status, state.errorType, "invalid request")
		return
	}
	requestedModel := request.Model
	state.requestedModel = requestedModel
	state.addParseDiagnostics(r.Context(), parseDiagnostics)
	catalogs := h.catalogSnapshot()
	selection, found := h.selectRequestedModel(requestedModel, pin, catalogs)
	if !found {
		state.status, state.errorType = http.StatusNotFound, "not_found_error"
		writeError(w, state.status, state.errorType, "model not found")
		return
	}
	request.Model = selection.alias
	httpserver.SetRequestAlias(r.Context(), requestedModel)
	routeTargets := effortCompatibleTargets(selection.targets, request.Effort)
	if len(routeTargets) == 0 {
		state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
		writeError(w, state.status, state.errorType, "reasoning effort is not supported by the selected model")
		return
	}
	allowedTargets := targetSet(routeTargets)
	attempts := make([]router.AttemptOutcome, 0, 2)
	excluded := make(map[router.TargetID]router.UnavailableReason)
	var upstreamAttempts atomic.Int64
	maxAttempts := len(routeTargets)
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
			OverrideTargets: selection.overrideTargets, AllowedTargets: allowedTargets,
			SessionID: state.sessionID, Attempts: attempts, ExcludedTargets: excluded, CatalogSnapshot: catalogs,
			LocalEligible: func(subscription credentials.Subscription) bool {
				return h.deps.Limiter.Available(subscription, h.deps.Limits).Allowed
			},
		})
		if resolveErr != nil {
			if upstreamAttempts.Load() > 0 {
				state.origin = meter.OriginProvider
			}
			state.status = resolveStatus(resolveErr, len(attempts) > 0)
			state.errorType = resolveErrorType(resolveErr, len(attempts) > 0)
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			writeResolveOrAttemptError(w, resolveErr, len(attempts) > 0)
			return
		}
		state.subscription = subscriptionPointer(resolution.Subscription)
		state.affinityTarget = string(resolution.TargetID)
		state.actualModel = resolution.Model
		httpserver.SetRequestRoute(r.Context(), resolution.Subscription, requestedModel, resolution.Model)
		lease, decision := h.deps.Limiter.Acquire(resolution.Subscription, h.deps.Limits)
		if !decision.Allowed {
			h.deps.Router.Release(resolution.Permit)
			if pin == nil {
				excluded[resolution.TargetID] = router.UnavailableLocal
				continue
			}
			state.status, state.errorType = http.StatusTooManyRequests, "rate_limit_error"
			w.Header().Set("Retry-After", retryAfterSeconds(decision.RetryAfter))
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			writeError(w, state.status, state.errorType, "rate limit exceeded")
			return
		}

		metadata := modelMetadata(catalogs[resolution.Subscription], resolution.Model)
		pipeline := pipelineContext(resolution, key.ID, state.sessionID, selection.oneMillion, selection.serviceTier, metadata)
		translation, translateErr := translate.ToResponses(request, pipeline, h.deps.SigStore, h.deps.SignatureKey)
		if translateErr != nil {
			lease.Release()
			h.deps.Router.Release(resolution.Permit)
			state.status, state.errorType = http.StatusBadRequest, "invalid_request_error"
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			writeError(w, state.status, state.errorType, "invalid request")
			return
		}
		initialUsage := h.messageStartUsage(request, pipeline)
		if shape, shapeErr := diagnostics.SummarizeResponses(translation.Body); shapeErr == nil {
			if request.MaxOutputTokens != nil {
				shape.RequestedMaxOutputTokens = *request.MaxOutputTokens
			} else if request.MaxTokens != nil {
				shape.RequestedMaxOutputTokens = *request.MaxTokens
			}
			httpserver.SetRequestShape(r.Context(), shape)
		}
		state.promptCacheKey = translation.PromptCacheKey
		for _, diagnostic := range translation.Diagnostics {
			if diagnostic == translate.ThinkingContinuityMissDiagnostic {
				state.addDiagnostic(r.Context(), meter.DiagnosticThinkingContinuityMiss)
			}
		}
		client := h.deps.Clients[resolution.Subscription]
		if client == nil {
			zero(translation.Body)
			lease.Release()
			h.deps.Router.Release(resolution.Permit)
			state.status, state.errorType = http.StatusServiceUnavailable, "api_error"
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			writeError(w, state.status, state.errorType, "service unavailable")
			return
		}
		startedAt := time.Now()
		stream, upstreamErr := client(r.Context(), codex.ResponsesRequest{SessionID: translation.SessionID, Body: translation.Body, OnAttempt: func() { upstreamAttempts.Add(1) }})
		zero(translation.Body)
		state.upstream = true
		if upstreamErr != nil {
			lease.Release()
			if canceled(r.Context(), upstreamErr) {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
				writeError(w, state.status, state.errorType, "client canceled request")
				return
			}
			if providerErrorKind(upstreamErr) == codex.ErrorAuth {
				h.deps.Router.Release(resolution.Permit)
				if pin == nil {
					excluded[resolution.TargetID] = router.UnavailableNeedsReauth
					continue
				}
				state.origin = meter.OriginProvider
				setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
				h.writeProviderError(w, r.Context(), state, upstreamErr)
				return
			}
			outcome, retry := h.settleFailure(resolution.Permit, upstreamErr)
			willRetry := retry && pin == nil
			if usage, present := failedProviderUsage(upstreamErr); present {
				usageStatus, _, _ := providerResponse(upstreamErr)
				usageRequestID := requestID(r)
				if willRetry {
					usageRequestID = attemptUsageRequestID(usageRequestID, upstreamAttempts.Load())
				}
				if h.recordProviderUsage(r.Context(), usageRequestID, key, resolution.Subscription, requestedModel, resolution.Model, usage, nil, usageStatus) {
					state.usageRecorded = true
				}
				if !willRetry {
					state.cacheRead, state.cacheWrite = usage.CacheReadTokens, usage.CacheWriteTokens
				}
			}
			if willRetry {
				attempts = append(attempts, outcome)
				continue
			}
			state.origin = meter.OriginProvider
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			h.writeProviderError(w, r.Context(), state, upstreamErr)
			return
		}

		result := h.consumeStream(w, r, request.Stream, stream, pipeline, requestedModel, translation.ToolNames, initialUsage, startedAt, resolution.Subscription, &upstreamAttempts)
		for _, diagnostic := range result.diagnostics {
			state.addDiagnostic(r.Context(), diagnostic)
		}
		_ = stream.Close()
		lease.Release()
		if result.err != nil {
			if result.downstream {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				if !result.committed {
					setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
					writeError(w, state.status, state.errorType, "client canceled request")
				}
				return
			}
			if canceled(r.Context(), result.err) {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				if !result.committed {
					setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
					writeError(w, state.status, state.errorType, "client canceled request")
				}
				return
			}
			failure := classifiedStreamFailure(result.err)
			outcome, retry := h.settleFailure(resolution.Permit, failure)
			willRetry := retry && pin == nil && !result.committed
			if usage, present := failedProviderUsage(failure); present {
				usageStatus, _, _ := providerResponse(failure)
				usageRequestID := requestID(r)
				if willRetry {
					usageRequestID = attemptUsageRequestID(usageRequestID, upstreamAttempts.Load())
				}
				if h.recordProviderUsage(r.Context(), usageRequestID, key, resolution.Subscription, requestedModel, resolution.Model, usage, result.ttft, usageStatus) {
					state.usageRecorded = true
				}
				if !willRetry {
					state.cacheRead, state.cacheWrite = usage.CacheReadTokens, usage.CacheWriteTokens
				}
			}
			if willRetry {
				attempts = append(attempts, outcome)
				continue
			}
			elapsedMillis := time.Since(startedAt).Milliseconds()
			if elapsedMillis < 0 {
				elapsedMillis = 0
			}
			httpserver.SetRequestStreamFailure(r.Context(), diagnostics.StreamFailure{
				LastEvent: result.lastEvent, Frames: result.frames, Bytes: result.bytes,
				ElapsedMillis: elapsedMillis, Committed: result.committed,
			})
			state.origin = meter.OriginProvider
			if result.committed {
				h.recordProviderError(r.Context(), failure)
				message := "upstream stream failed"
				state.status, state.errorType, message = providerResponse(failure)
				if imageUnsupported(message) {
					state.addDiagnostic(r.Context(), meter.DiagnosticImageUnsupported)
				}
				if correlation := requestID(r); correlation != "" {
					message += " (request_id=" + correlation + ")"
				}
				writeStreamError(w, state.errorType, message)
			} else {
				setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
				h.writeProviderError(w, r.Context(), state, failure)
			}
			return
		}

		h.deps.Router.Success(resolution.Permit)
		state.status, state.origin, state.errorType = http.StatusOK, meter.OriginProvider, ""
		state.cacheRead, state.cacheWrite = result.raw.CacheReadTokens, result.raw.CacheWriteTokens
		if result.usagePresent {
			h.deps.ProviderTotals.Remember(pipeline, result.raw.InputTokens)
			if h.recordProviderUsage(r.Context(), requestID(r), key, resolution.Subscription, requestedModel, resolution.Model, result.raw, result.ttft, http.StatusOK) {
				state.usageRecorded = true
			}
		}
		return
	}
	state.status, state.errorType = http.StatusBadGateway, "api_error"
	setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
	writeError(w, state.status, state.errorType, "upstream request failed")
}

type consumeResult struct {
	raw          canonical.ProviderUsage
	usagePresent bool
	ttft         *int64
	err          error
	committed    bool
	downstream   bool
	diagnostics  []string
	lastEvent    string
	frames       int
	bytes        int
}

func (h *Handler) consumeStream(w http.ResponseWriter, r *http.Request, streaming bool, stream FrameStream, pipeline canonical.PipelineContext, requestedModel string, names translate.ToolNameMap, initialUsage canonical.Usage, started time.Time, subscription credentials.Subscription, upstreamAttempts *atomic.Int64) consumeResult {
	result := consumeResult{}
	translator := translate.NewEventTranslator(pipeline, requestedModel, names, h.deps.SigStore, h.deps.SignatureKey, translate.EventOptions{
		ScaleDiagnostics: h.deps.Scale,
		InitialUsage:     initialUsage,
		UnknownEvent: func(value string) {
			if value == translate.UnknownEventDiagnostic {
				result.diagnostics = append(result.diagnostics, meter.DiagnosticUnknownResponseEvent)
			}
		},
	})
	events := make([]canonical.Event, 0, 16)
	pendingStreamEvents := make([]canonical.Event, 0, 4)
	for {
		frame, err := stream.Next()
		if err != nil {
			result.err = err
			return result
		}
		result.lastEvent = frame.Event
		result.frames++
		result.bytes += len(frame.Data)
		if result.ttft == nil {
			millis := time.Since(started).Milliseconds()
			if millis < 0 {
				millis = 0
			}
			result.ttft = &millis
		}
		translated, err := translator.Consume(frame)
		if err != nil {
			result.err = err
			return result
		}
		for _, event := range translated {
			if event.Kind == canonical.EventMessageDelta {
				result.raw = event.RawUsage
				result.usagePresent = event.UsagePresent
			}
			events = append(events, event)
			if streaming {
				if !result.committed {
					pendingStreamEvents = append(pendingStreamEvents, event)
					if !firstOutputEvent(event) {
						continue
					}
					setEvidenceHeaders(w, subscriptionPointer(subscription), upstreamAttempts.Load())
					for _, pending := range pendingStreamEvents {
						committed, downstream, err := writeSSEEvent(w, pending)
						result.committed = result.committed || committed
						if err != nil {
							result.err = err
							result.downstream = downstream
							return result
						}
					}
					pendingStreamEvents = pendingStreamEvents[:0]
					continue
				}
				committed, downstream, err := writeSSEEvent(w, event)
				result.committed = result.committed || committed
				if err != nil {
					result.err = err
					result.downstream = downstream
					return result
				}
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
					setEvidenceHeaders(w, subscriptionPointer(subscription), upstreamAttempts.Load())
					payload := append(body, '\n')
					written, writeErr := w.Write(payload)
					result.committed = written > 0
					if writeErr == nil && written != len(payload) {
						writeErr = io.ErrShortWrite
					}
					if writeErr != nil {
						result.err = writeErr
						result.downstream = true
						return result
					}
				}
				return result
			}
		}
	}
}

func (h *Handler) messageStartUsage(request canonical.Request, pipeline canonical.PipelineContext) canonical.Usage {
	// Codex reports exact usage only in its terminal frame, while Anthropic clients
	// use message_start to initialize live context tracking. Keep this estimate
	// best-effort so a local tokenizer failure cannot block an inference request;
	// message_delta and persisted metering remain provider-exact.
	local, _, err := translate.CountLocalTokensWithDiagnostics(request, pipeline, h.deps.SigStore, h.deps.SignatureKey)
	if err != nil {
		return canonical.Usage{}
	}
	mapped := translate.MapUsage(canonical.ProviderUsage{InputTokens: local}, translate.ScaleOptions{
		OneMillion:     pipeline.OneMillionEligible,
		MaxInputTokens: pipeline.Model.MaxInputTokens,
		Diagnostics:    h.deps.Scale,
	})
	return canonical.Usage{InputTokens: mapped.Client.InputTokens}
}

func firstOutputEvent(event canonical.Event) bool {
	if event.Kind == canonical.EventMessageDelta {
		return true
	}
	return event.Kind == canonical.EventBlockDelta && (event.Text != "" || event.JSONDelta != "" || event.Signature != "")
}

func setEvidenceHeaders(w http.ResponseWriter, subscription *credentials.Subscription, upstreamAttempts int64) {
	if subscription != nil {
		w.Header().Set(subscriptionHeader, string(*subscription))
	}
	w.Header().Set(upstreamAttemptsHeader, strconv.FormatInt(upstreamAttempts, 10))
}

func writeSSEEvent(w http.ResponseWriter, event canonical.Event) (committed bool, downstream bool, err error) {
	payload, err := translate.MarshalAnthropicEvent(event)
	if err != nil {
		return false, false, err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	written, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Kind, payload)
	committed = written > 0
	if err != nil {
		return committed, true, err
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		return committed, true, err
	}
	return committed, false, nil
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
	case codex.ErrorCredentialChanged:
		h.deps.Router.Release(permit)
		return router.AttemptOutcome{}, false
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

func (h *Handler) writeProviderError(w http.ResponseWriter, ctx context.Context, state *messageState, err error) {
	status, errorType, message := providerResponse(err)
	state.status, state.errorType = status, errorType
	if provider := h.recordProviderError(ctx, err); provider != nil {
		if provider.Kind == codex.ErrorRateLimit {
			w.Header().Set("Retry-After", retryAfterSeconds(provider.RetryAfter))
		}
		if provider.Kind == codex.ErrorUpstream4xx {
			if requestID, ok := httpserver.RequestIDFromContext(ctx); ok {
				message += " (request_id=" + requestID + ")"
			}
		}
	}
	writeError(w, state.status, state.errorType, message)
	if imageUnsupported(message) {
		state.addDiagnostic(ctx, meter.DiagnosticImageUnsupported)
	}
}

func (h *Handler) recordProviderError(ctx context.Context, err error) *codex.ProviderError {
	var provider *codex.ProviderError
	if !errors.As(err, &provider) {
		return nil
	}
	httpserver.SetRequestProviderError(ctx, diagnostics.ProviderError{
		Kind: provider.Kind, Type: provider.Type, Code: provider.Code, Param: provider.Param, Message: provider.Message,
	})
	return provider
}

func providerResponse(err error) (status int, errorType, message string) {
	var provider *codex.ProviderError
	if !errors.As(err, &provider) {
		return http.StatusBadGateway, "api_error", "upstream request failed"
	}
	switch provider.Kind {
	case codex.ErrorCredentialChanged:
		return http.StatusServiceUnavailable, "api_error", "authentication state changed; retry request"
	case codex.ErrorAuth:
		return http.StatusUnauthorized, "authentication_error", "subscription authentication required"
	case codex.ErrorRateLimit:
		return http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded"
	case codex.ErrorUpstream4xx:
		message = provider.Message
		if message == "" {
			message = sanitizedProviderRejection(provider)
		}
		return http.StatusBadRequest, "invalid_request_error", message
	default:
		return http.StatusBadGateway, "api_error", "upstream request failed"
	}
}

func failedProviderUsage(err error) (canonical.ProviderUsage, bool) {
	var provider *codex.ProviderError
	if !errors.As(err, &provider) || !provider.UsagePresent {
		return canonical.ProviderUsage{}, false
	}
	return provider.Usage, true
}

func attemptUsageRequestID(base string, attempt int64) string {
	if attempt < 1 {
		attempt = 1
	}
	return base + ":attempt:" + strconv.FormatInt(attempt, 10)
}

func (h *Handler) recordProviderUsage(ctx context.Context, usageRequestID string, key *clientkeys.Record, subscription credentials.Subscription, requestedModel, actualModel string, usage canonical.ProviderUsage, ttft *int64, status int) bool {
	recordContext, cancelRecord := detachedContext(ctx)
	defer cancelRecord()
	return h.deps.Recorder.RecordUsage(recordContext, meter.UsageRow{
		RequestID: usageRequestID, User: key.User, Device: key.Device, Application: key.Application,
		Surface: meter.SurfaceAnthropic, Subscription: subscription,
		RequestedModel: requestedModel, ActualModel: actualModel, ProviderUsage: usage,
		TTFTMillis: ttft, Status: status,
	})
}

func sanitizedProviderRejection(provider *codex.ProviderError) string {
	parts := make([]string, 0, 3)
	if provider != nil && provider.Type != "" {
		parts = append(parts, "type="+provider.Type)
	}
	if provider != nil && provider.Code != "" {
		parts = append(parts, "code="+provider.Code)
	}
	if provider != nil && provider.Param != "" {
		parts = append(parts, "param="+provider.Param)
	}
	if len(parts) == 0 {
		return "upstream rejected request"
	}
	return "upstream rejected request (" + strings.Join(parts, ", ") + ")"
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
	incomingEndpoint, ok := httpserver.CanonicalAnthropicEndpoint(r.URL.Path)
	if !ok {
		return
	}
	httpserver.SetRequestOutcome(r.Context(), state.status)
	httpserver.SetRequestErrorType(r.Context(), state.errorType)
	recordContext, cancelRecord := detachedContext(r.Context())
	h.deps.Recorder.RecordRequestLog(recordContext, meter.RequestLogRow{
		RequestID: requestID(r), User: &user, Device: &device, Application: &application,
		Surface: meter.SurfaceAnthropic, Subscription: state.subscription, SessionID: sessionID,
		PromptCacheKey: promptCacheKey, CacheReadTokens: state.cacheRead, CacheWriteTokens: state.cacheWrite,
		AffinityTarget: affinity, Origin: state.origin, Status: state.status, ErrorType: errorType,
		IncomingEndpoint: incomingEndpoint, UpstreamEndpoint: upstream,
		Diagnostics: state.diagnosticList(),
	})
	cancelRecord()
	httpserver.MarkRequestLogged(r.Context())
}

func (state *messageState) addParseDiagnostics(ctx context.Context, diagnostics canonical.Diagnostics) {
	if diagnostics.DroppedDocument {
		state.addDiagnostic(ctx, meter.DiagnosticDroppedDocument)
	}
	if diagnostics.DroppedRedactedThinking {
		state.addDiagnostic(ctx, meter.DiagnosticDroppedRedactedThinking)
	}
	if diagnostics.DroppedCacheControl {
		state.addDiagnostic(ctx, meter.DiagnosticDroppedCacheControl)
	}
}

func (state *messageState) addDiagnostic(ctx context.Context, diagnostic string) {
	if state.diagnostics == nil {
		state.diagnostics = make(map[string]struct{})
	}
	state.diagnostics[diagnostic] = struct{}{}
	httpserver.AddRequestDiagnostic(ctx, diagnostic)
}

func (state *messageState) diagnosticList() []string {
	values := make([]string, 0, len(state.diagnostics))
	for value := range state.diagnostics {
		values = append(values, value)
	}
	sort.Strings(values)
	return values
}

func imageUnsupported(message string) bool {
	lower := strings.ToLower(message)
	return (strings.Contains(lower, "image input") || strings.Contains(lower, "images")) &&
		(strings.Contains(lower, "not supported") || strings.Contains(lower, "unsupported") || strings.Contains(lower, "does not support"))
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

func providerErrorKind(err error) string {
	var provider *codex.ProviderError
	if errors.As(err, &provider) {
		return provider.Kind
	}
	return ""
}

func classifiedStreamFailure(err error) error {
	var provider *codex.ProviderError
	if errors.As(err, &provider) {
		if provider.Code != "" {
			return err
		}
		copy := *provider
		copy.Code = "unclassified_stream_error"
		return &copy
	}
	var streamError interface{ Kind() string }
	if errors.As(err, &streamError) {
		code := "translator_malformed_stream"
		var coded interface{ Code() string }
		if errors.As(err, &coded) && coded.Code() != "" {
			code = coded.Code()
		}
		if streamError.Kind() == translate.StreamFailed {
			return &codex.ProviderError{Kind: codex.ErrorUpstream5xx, Code: code}
		}
		return &codex.ProviderError{Kind: codex.ErrorMalformedStream, Code: code}
	}
	return &codex.ProviderError{Kind: codex.ErrorMalformedStream, Code: "unclassified_stream_error"}
}

func subscriptionPointer(value credentials.Subscription) *credentials.Subscription {
	copy := value
	return &copy
}

func cloneSubscription(value *credentials.Subscription) *credentials.Subscription {
	if value == nil {
		return nil
	}
	copy := *value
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
	Description    string            `json:"description,omitempty"`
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
	models := h.models(pin, h.catalogSnapshot())
	writeJSON(w, http.StatusOK, struct {
		Data    []modelView `json:"data"`
		HasMore bool        `json:"has_more"`
		FirstID *string     `json:"first_id"`
		LastID  *string     `json:"last_id"`
	}{Data: models, HasMore: false, FirstID: firstModelID(models), LastID: lastModelID(models)})
}

func (h *Handler) modelDetail(w http.ResponseWriter, pin *credentials.Subscription, id string) {
	for _, model := range h.models(pin, h.catalogSnapshot()) {
		if model.ID == id {
			writeJSON(w, http.StatusOK, model)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not_found_error", "model not found")
}

func (h *Handler) models(pin *credentials.Subscription, catalogs map[credentials.Subscription][]codex.Model) []modelView {
	aliases := make([]string, 0, len(h.deps.Config.Aliases))
	for alias := range h.deps.Config.Aliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	views := make([]modelView, 0, len(aliases))
	for _, name := range aliases {
		if reservedGeneratedModelID(name) {
			continue
		}
		alias := h.deps.Config.Aliases[name]
		targets := h.filteredAliasTargets(alias, pin, catalogs)
		models := modelsForTargets(targets)
		if len(models) == 0 {
			continue
		}
		maxInput := minimumInput(models)
		if maxInput <= 0 {
			continue
		}
		view := modelView{Type: "model", ID: name, DisplayName: alias.DisplayName, CreatedAt: modelCreatedAt, Capabilities: modelCapabilities{ImageInput: everyImage(models)}}
		if view.DisplayName == "" {
			view.DisplayName = name
		}
		view.MaxInputTokens = maxInput
		view.MaxTokens = minimumOutput(models)
		views = append(views, view)
		if everyMillion(models) {
			oneMillion := view
			oneMillion.ID += "[1m]"
			oneMillion.DisplayName += " [1m]"
			oneMillion.MaxInputTokens = 1_000_000
			views = append(views, oneMillion)
		}
	}
	for _, variant := range h.generatedModelVariants(pin, catalogs) {
		views = append(views, variant.view)
	}
	return views
}

type filteredTarget struct {
	target router.Target
	id     router.TargetID
	model  codex.Model
	weight int
}

func (h *Handler) filteredAliasTargets(alias config.Alias, pin *credentials.Subscription, catalogs map[credentials.Subscription][]codex.Model) []filteredTarget {
	if len(alias.Surfaces) != 0 && !contains(alias.Surfaces, string(router.SurfaceAnthropic)) {
		return nil
	}
	configured := configuredModels(h.deps.Config)
	denied := make(map[string]struct{}, len(h.deps.Config.Denylist))
	for _, value := range h.deps.Config.Denylist {
		denied[value] = struct{}{}
	}
	var result []filteredTarget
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
		for _, live := range catalogs[target.Subscription] {
			if live.ID == target.Model {
				result = append(result, filteredTarget{target: target, id: target.ID(h.deps.Config.ModelNamespaceSeparator), model: live, weight: candidate.Weight})
				break
			}
		}
	}
	return result
}

func modelsForTargets(targets []filteredTarget) []codex.Model {
	models := make([]codex.Model, 0, len(targets))
	for _, target := range targets {
		models = append(models, target.model)
	}
	return models
}

func (h *Handler) catalogSnapshot() map[credentials.Subscription][]codex.Model {
	return map[credentials.Subscription][]codex.Model{
		credentials.Pro:        append([]codex.Model(nil), h.deps.Catalog(credentials.Pro)...),
		credentials.Enterprise: append([]codex.Model(nil), h.deps.Catalog(credentials.Enterprise)...),
	}
}

func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	var data json.RawMessage
	data, err := readRequestBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	defer zero(data)
	sessionID := r.Header.Get("x-claude-code-session-id")
	request, diagnostics, err := canonical.ParseAnthropic(data, sessionID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	requestedModel := request.Model
	addCountDiagnostics(r.Context(), diagnostics)
	catalogs := h.catalogSnapshot()
	selection, found := h.selectRequestedModel(requestedModel, pin, catalogs)
	if !found {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	request.Model = selection.alias
	httpserver.SetRequestAlias(r.Context(), requestedModel)
	preferred, _ := h.deps.Router.AffinityTarget(sessionID)
	routeTargets := effortCompatibleTargets(selection.targets, request.Effort)
	if len(routeTargets) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "reasoning effort is not supported by the selected model")
		return
	}
	chosen, ok := statelessTarget(routeTargets, preferred)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	resolution := router.Resolution{Subscription: chosen.target.Subscription, Model: chosen.target.Model}
	httpserver.SetRequestRoute(r.Context(), resolution.Subscription, requestedModel, resolution.Model)
	metadata := modelMetadata(catalogs[resolution.Subscription], resolution.Model)
	context := pipelineContext(resolution, key.ID, sessionID, selection.oneMillion, selection.serviceTier, metadata)
	local, continuityMiss, err := translate.CountLocalTokensWithDiagnostics(request, context, h.deps.SigStore, h.deps.SignatureKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return
	}
	if continuityMiss {
		httpserver.AddRequestDiagnostic(r.Context(), meter.DiagnosticThinkingContinuityMiss)
	}
	count := h.deps.ProviderTotals.Estimate(context, local, translate.ScaleOptions{OneMillion: selection.oneMillion, MaxInputTokens: metadata.MaxInputTokens, Diagnostics: h.deps.Scale})
	writeJSON(w, http.StatusOK, struct {
		InputTokens int64 `json:"input_tokens"`
	}{InputTokens: count})
}

func addCountDiagnostics(ctx context.Context, diagnostics canonical.Diagnostics) {
	if diagnostics.DroppedDocument {
		httpserver.AddRequestDiagnostic(ctx, meter.DiagnosticDroppedDocument)
	}
	if diagnostics.DroppedRedactedThinking {
		httpserver.AddRequestDiagnostic(ctx, meter.DiagnosticDroppedRedactedThinking)
	}
	if diagnostics.DroppedCacheControl {
		httpserver.AddRequestDiagnostic(ctx, meter.DiagnosticDroppedCacheControl)
	}
}

func statelessTarget(targets []filteredTarget, preferred router.TargetID) (filteredTarget, bool) {
	if preferred != "" {
		for _, target := range targets {
			if target.id == preferred {
				return target, true
			}
		}
	}
	for _, target := range targets {
		if target.weight > 0 {
			return target, true
		}
	}
	if len(targets) == 0 {
		return filteredTarget{}, false
	}
	return targets[0], true
}

func pipelineContext(resolution router.Resolution, keyID, sessionID string, oneMillion bool, serviceTier canonical.ServiceTier, metadata canonical.ModelMetadata) canonical.PipelineContext {
	cacheKey := sessionID
	if cacheKey == "" {
		digest := sha256.Sum256([]byte(keyID))
		cacheKey = "key:" + hex.EncodeToString(digest[:])[:12]
	}
	return canonical.PipelineContext{
		Subscription: string(resolution.Subscription), KeyID: keyID, DropContinuity: resolution.DropContinuity,
		PromptCacheKey: cacheKey, SessionID: sessionID, ResolvedModel: resolution.Model,
		ResolvedServiceTier: serviceTier, Model: metadata, OneMillionEligible: oneMillion,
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

func everyImage(models []codex.Model) bool {
	if len(models) == 0 {
		return false
	}
	for _, model := range models {
		if !model.SupportsImage {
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

func firstModelID(models []modelView) *string {
	if len(models) == 0 {
		return nil
	}
	value := models[0].ID
	return &value
}

func lastModelID(models []modelView) *string {
	if len(models) == 0 {
		return nil
	}
	value := models[len(models)-1].ID
	return &value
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
