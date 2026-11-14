package surface

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/translate"
)

const (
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
	Config       config.Config
	Catalog      CatalogLookup
	Router       *router.Router
	Clients      map[credentials.Subscription]StreamResponses
	Limiter      LocalLimiter
	Limits       meter.Limits
	Recorder     *meter.Recorder
	SigStore     *translate.SigStore
	SignatureKey []byte
	Scale        *translate.ScaleDiagnostics
	// RegistryRejected, when set, receives the value-free code of every
	// rejected model-registry refresh; the last valid snapshot keeps serving.
	RegistryRejected func(code string)
}

type Handler struct {
	deps     Dependencies
	registry *modelregistry.CatalogRegistry
	// markers mints and resolves cdxp1 thinking markers for the unpinned
	// Codex adapter; nil when the persistent signature key is unavailable,
	// in which case NewCodexAdapter refuses to construct.
	markers *translate.ThinkingMarkers
}

func New(dependencies Dependencies) (*Handler, error) {
	if dependencies.Catalog == nil || dependencies.Router == nil || dependencies.Limiter == nil || dependencies.Recorder == nil || dependencies.SigStore == nil {
		return nil, errors.New("anthropic surface dependencies unavailable")
	}
	// The configured local-catalogue limits are the L term the config
	// validator charges against the 512 MiB envelope (spec section 8: the
	// registry permits at most the configured alias and record limits);
	// zero values select the registry defaults.
	registry, err := modelregistry.NewConfiguredRegistry(dependencies.Config, modelregistry.Limits{
		MaxAliases:      dependencies.Config.Anthropic.LocalCatalogueMaxAliases,
		MaxEncodedBytes: int(dependencies.Config.Anthropic.LocalCatalogueMaxBytes),
	})
	if err != nil {
		return nil, err
	}
	// Startup builds the first snapshot from the live catalogues and fails
	// loudly rather than serving an empty registry.
	if err := registry.Publish(map[credentials.Subscription][]codex.Model{
		credentials.Pro:        dependencies.Catalog(credentials.Pro),
		credentials.Enterprise: dependencies.Catalog(credentials.Enterprise),
	}); err != nil {
		return nil, fmt.Errorf("build model registry: %w", err)
	}
	markers, _ := translate.NewThinkingMarkers(dependencies.SignatureKey, nil)
	return &Handler{deps: dependencies, registry: registry, markers: markers}, nil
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

	// Adapter-mode fields (nil call for the pinned legacy handler).
	call           *codexCall
	stream         bool
	failure        provider.FailureClass
	upstreamStatus int
	lastFailure    provider.FailureClass
	lastStatus     int
	post           provider.PostCommitOutcome
}

// codexCall carries the gateway-supplied inputs of one unpinned Codex
// adapter call. It is call-scoped and never retained.
type codexCall struct {
	selection *modelregistry.Selection
	target    string
	usage     CodexUsageReporter
}

// cloneRequestBody takes the single caller-owned copy of the outer bounded
// body view. The caller zeroes it as soon as it has been parsed.
func cloneRequestBody(view provider.BodyView) []byte {
	if view == nil || view.Len() == 0 {
		return nil
	}
	return view.Clone()
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	view, _ := httpserver.BodyFromContext(r.Context())
	h.serveMessages(w, r, key, pin, view, nil)
}

// serveMessages is the shared Codex inference core. The pinned handler calls
// it with a nil call and its own writer; the unpinned adapter calls it with
// the gateway selection and a commit-gated writer, so one observer spans the
// whole safe-retry loop. It reads the request only from the borrowed body
// view, through exactly one clone that is zeroed right after parsing.
func (h *Handler) serveMessages(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription, view provider.BodyView, call *codexCall) {
	state := &messageState{status: http.StatusInternalServerError, origin: meter.OriginGateway, sessionID: r.Header.Get("x-claude-code-session-id"), subscription: cloneSubscription(pin), call: call}
	gate, _ := w.(*gatedWriter)
	if gate != nil {
		gate.state = state
	}
	// Local and buffered responses reach the connection when net/http
	// finishes the request after this handler returns; give that final
	// write a fresh deadline rather than one left over from a long stream.
	defer armCodexWrite(w)
	defer func() {
		// In adapter mode the logged status is the gate's actual wire
		// result, not the core's view of a refused commit or rejection.
		if gate != nil {
			gate.reconcile(state)
		}
		h.recordMessageLog(r, key, state)
	}()
	body := cloneRequestBody(view)
	if body == nil {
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
	state.stream = request.Stream
	if call != nil {
		// Only the unpinned adapter mints cdxp1 markers; pinned routes keep
		// their legacy 64-hex continuity input unchanged.
		h.resolveThinkingMarkers(&request)
	}
	requestedModel := request.Model
	state.requestedModel = requestedModel
	state.addParseDiagnostics(r.Context(), parseDiagnostics)
	snapshot := h.acquireSnapshot()
	defer snapshot.Release()
	catalogs := snapshot.Catalogs()
	var selection requestedModelSelection
	var found bool
	if call != nil {
		if call.target != requestedModel {
			state.failure = provider.FailureTranslation
			state.status, state.errorType = http.StatusInternalServerError, "api_error"
			writeError(w, state.status, state.errorType, "internal error")
			return
		}
		selection, found = h.adaptSelection(snapshot, *call.selection, requestedModel), true
	} else {
		selection, found = h.selectRequestedModel(snapshot, requestedModel, pin)
	}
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
			if len(attempts) > 0 {
				state.failure, state.upstreamStatus = state.lastFailure, state.lastStatus
			}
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
				if h.recordProviderUsage(r.Context(), state, usageRequestID, key, resolution.Subscription, requestedModel, resolution.Model, usage, nil, usageStatus) {
					state.usageRecorded = true
				}
				if !willRetry {
					state.cacheRead, state.cacheWrite = usage.CacheReadTokens, usage.CacheWriteTokens
				}
			}
			if willRetry {
				state.lastFailure, state.lastStatus = providerFailure(upstreamErr)
				attempts = append(attempts, outcome)
				continue
			}
			state.origin = meter.OriginProvider
			setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
			h.writeProviderError(w, r.Context(), state, upstreamErr)
			return
		}

		if gate, ok := w.(*gatedWriter); ok {
			gate.bind(requestedModel, resolution.Model, resolution.Subscription)
		}
		var markers *translate.ThinkingMarkers
		if call != nil {
			markers = h.markers
		}
		result := h.consumeStream(w, r, request.Stream, stream, pipeline, requestedModel, translation.ToolNames, initialUsage, startedAt, resolution.Subscription, &upstreamAttempts, markers)
		for _, diagnostic := range result.diagnostics {
			state.addDiagnostic(r.Context(), diagnostic)
		}
		_ = stream.Close()
		lease.Release()
		if result.err != nil {
			if result.downstream {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				state.post = provider.PostClientCanceled
				if errors.Is(result.err, os.ErrDeadlineExceeded) {
					state.post = provider.PostDownstreamStall
				}
				if !result.committed {
					setEvidenceHeaders(w, state.subscription, upstreamAttempts.Load())
					writeError(w, state.status, state.errorType, "client canceled request")
				}
				return
			}
			if canceled(r.Context(), result.err) {
				h.deps.Router.Release(resolution.Permit)
				state.status, state.origin, state.errorType = 499, meter.OriginClient, "client_canceled"
				state.post = provider.PostClientCanceled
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
				if h.recordProviderUsage(r.Context(), state, usageRequestID, key, resolution.Subscription, requestedModel, resolution.Model, usage, result.ttft, usageStatus) {
					state.usageRecorded = true
				}
				if !willRetry {
					state.cacheRead, state.cacheWrite = usage.CacheReadTokens, usage.CacheWriteTokens
				}
			}
			if willRetry {
				state.lastFailure, state.lastStatus = providerFailure(failure)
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
				state.post = provider.PostStreamFailure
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
		state.post = provider.PostComplete
		state.cacheRead, state.cacheWrite = result.raw.CacheReadTokens, result.raw.CacheWriteTokens
		if result.usagePresent {
			if h.recordProviderUsage(r.Context(), state, requestID(r), key, resolution.Subscription, requestedModel, resolution.Model, result.raw, result.ttft, http.StatusOK) {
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

func (h *Handler) consumeStream(w http.ResponseWriter, r *http.Request, streaming bool, stream FrameStream, pipeline canonical.PipelineContext, requestedModel string, names translate.ToolNameMap, initialUsage canonical.Usage, started time.Time, subscription credentials.Subscription, upstreamAttempts *atomic.Int64, markers *translate.ThinkingMarkers) consumeResult {
	result := consumeResult{}
	translator := translate.NewEventTranslator(pipeline, requestedModel, names, h.deps.SigStore, h.deps.SignatureKey, translate.EventOptions{
		ScaleDiagnostics: h.deps.Scale,
		InitialUsage:     initialUsage,
		Markers:          markers,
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
			if !streaming {
				// Only the buffered path reduces events; a stream writes each
				// one as it arrives and must not retain them all until the end.
				events = append(events, event)
			}
			if streaming {
				if !result.committed {
					pendingStreamEvents = append(pendingStreamEvents, event)
					if !firstOutputEvent(event) {
						continue
					}
					setEvidenceHeaders(w, subscriptionPointer(subscription), upstreamAttempts.Load())
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("Connection", "keep-alive")
					// The downstream commitment is always an explicit
					// WriteHeader, never an implicit first body write.
					w.WriteHeader(http.StatusOK)
					result.committed = true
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
					w.WriteHeader(http.StatusOK)
					result.committed = true
					deadline := armCodexWrite(w)
					written, writeErr := w.Write(payload)
					if writeErr == nil && written != len(payload) {
						writeErr = io.ErrShortWrite
					}
					if writeErr != nil {
						result.err = codexWriteError(writeErr, deadline)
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

// codexWriteTimeout is the fixed per-write deadline of the Codex
// surface paths (pinned routes, the bare overflow route, and CodexAdapter),
// matching the native relay's anthropic.downstream_write_timeout default
// without reading that key. It is re-armed before every downstream write and
// flush, so a client that stops reading cannot hold the subscription's
// protected slot or the upstream past it.
const codexWriteTimeout = 30 * time.Second

// codexDownstreamWriteTimeout holds codexWriteTimeout; tests
// shorten it.
var codexDownstreamWriteTimeout atomic.Int64

func init() { codexDownstreamWriteTimeout.Store(int64(codexWriteTimeout)) }

// armCodexWrite re-arms the per-write deadline on w and returns it. A writer
// without deadline support (only a test recorder: every httpserver wrapper
// unwraps to the connection) runs without one.
func armCodexWrite(w http.ResponseWriter) time.Time {
	deadline := time.Now().Add(time.Duration(codexDownstreamWriteTimeout.Load()))
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	return deadline
}

// codexWriteError reports a write or flush failure at or after its deadline
// as os.ErrDeadlineExceeded, however the connection layer wrapped it.
func codexWriteError(err error, deadline time.Time) error {
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	return err
}

func writeSSEEvent(w http.ResponseWriter, event canonical.Event) (committed bool, downstream bool, err error) {
	payload, err := translate.MarshalAnthropicEvent(event)
	if err != nil {
		return false, false, err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	deadline := armCodexWrite(w)
	written, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Kind, payload)
	committed = written > 0
	if err != nil {
		return committed, true, codexWriteError(err, deadline)
	}
	deadline = armCodexWrite(w)
	if err := http.NewResponseController(w).Flush(); err != nil {
		return committed, true, codexWriteError(err, deadline)
	}
	return committed, false, nil
}

func writeStreamError(w http.ResponseWriter, errorType, message string) {
	payload, _ := json.Marshal(errorEnvelope{Type: "error", Error: errorDetail{Type: errorType, Message: message}})
	armCodexWrite(w)
	_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload)
	if flusher, ok := w.(http.Flusher); ok {
		armCodexWrite(w)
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
	state.failure, state.upstreamStatus = providerFailure(err)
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

func (h *Handler) recordProviderUsage(ctx context.Context, state *messageState, usageRequestID string, key *clientkeys.Record, subscription credentials.Subscription, requestedModel, actualModel string, usage canonical.ProviderUsage, ttft *int64, status int) bool {
	if state.call != nil {
		return state.call.report(ctx, usageRequestID, subscription, requestedModel, actualModel, usage, ttft, status)
	}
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
	if diagnostics.DroppedSystemBlock {
		state.addDiagnostic(ctx, meter.DiagnosticDroppedSystemBlock)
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

// listModels writes the registry's pre-encoded records in ascending raw ID
// order inside the Anthropic list envelope, byte-for-byte what encoding the
// equivalent struct with json.Encoder produces.
//
// The records are immutable shared bytes, so they are streamed to the client
// rather than copied into a per-request buffer (plan Task 9: never clone the
// catalogue per request). A GET takes no protected slot, so buffering let 128
// concurrent listings of a 5 MiB catalogue hold about 768 MiB. A first pass
// counts the records and names the first and last IDs; every record write
// that can fail runs there, before anything is committed.
func (h *Handler) listModels(w http.ResponseWriter, pin *credentials.Subscription) {
	snapshot := h.acquireSnapshot()
	defer snapshot.Release()
	var firstID, lastID string
	count := 0
	var writeErr error
	snapshot.Range(pin, func(model modelregistry.ModelView) bool {
		if writeErr = model.WriteJSON(io.Discard); writeErr != nil {
			return false
		}
		if count == 0 {
			firstID = model.ID()
		}
		lastID = model.ID()
		count++
		return true
	})
	if writeErr != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, `{"data":[`); err != nil {
		return
	}
	written := 0
	snapshot.Range(pin, func(model modelregistry.ModelView) bool {
		if written > 0 {
			if _, writeErr = io.WriteString(w, ","); writeErr != nil {
				return false
			}
		}
		if writeErr = model.WriteJSON(w); writeErr != nil {
			return false
		}
		written++
		return true
	})
	if writeErr != nil {
		return // committed and the client is gone: nothing more can be sent
	}
	var tail bytes.Buffer
	tail.WriteString(`],"has_more":false,"first_id":`)
	writeNullableID(&tail, firstID, count)
	tail.WriteString(`,"last_id":`)
	writeNullableID(&tail, lastID, count)
	tail.WriteString("}\n")
	_, _ = w.Write(tail.Bytes())
}

func writeNullableID(body *bytes.Buffer, id string, count int) {
	if count == 0 {
		body.WriteString("null")
		return
	}
	encoded, _ := json.Marshal(id)
	body.Write(encoded)
}

func (h *Handler) modelDetail(w http.ResponseWriter, pin *credentials.Subscription, id string) {
	snapshot := h.acquireSnapshot()
	defer snapshot.Release()
	model, ok := snapshot.Detail(id, pin)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return
	}
	var body bytes.Buffer
	if err := model.WriteJSON(&body); err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "internal error")
		return
	}
	body.WriteByte('\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body.Bytes())
}

func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription) {
	view, _ := httpserver.BodyFromContext(r.Context())
	h.countCore(w, r, key, pin, view, nil)
}

// countCore is the exact-payload local estimator shared by the pinned
// handler and the unpinned CodexCounter. It reads only the borrowed body
// view through one clone zeroed before return, acquires no provider
// capacity, and returns the status it wrote.
func (h *Handler) countCore(w http.ResponseWriter, r *http.Request, key *clientkeys.Record, pin *credentials.Subscription, view provider.BodyView, preselected *modelregistry.Selection) int {
	data := cloneRequestBody(view)
	defer zero(data)
	if data == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return http.StatusBadRequest
	}
	sessionID := r.Header.Get("x-claude-code-session-id")
	request, diagnostics, err := canonical.ParseAnthropic(data, sessionID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return http.StatusBadRequest
	}
	if preselected != nil {
		h.resolveThinkingMarkers(&request) // unpinned CodexCounter only
	}
	requestedModel := request.Model
	addCountDiagnostics(r.Context(), diagnostics)
	snapshot := h.acquireSnapshot()
	defer snapshot.Release()
	catalogs := snapshot.Catalogs()
	var selection requestedModelSelection
	found := false
	if preselected != nil {
		if preselected.RequestedID != requestedModel {
			// A gateway selection for a different model than the body names
			// is a contract failure, answered like the Messages adapter and
			// the counter's own guard (a fixed 500), never as a client-facing
			// 404 "model not found" for a model the gateway just selected.
			writeError(w, http.StatusInternalServerError, "api_error", "internal error")
			return http.StatusInternalServerError
		}
		selection, found = h.adaptSelection(snapshot, *preselected, requestedModel), true
	} else {
		selection, found = h.selectRequestedModel(snapshot, requestedModel, pin)
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return http.StatusNotFound
	}
	request.Model = selection.alias
	httpserver.SetRequestAlias(r.Context(), requestedModel)
	preferred, _ := h.deps.Router.AffinityTarget(sessionID)
	routeTargets := effortCompatibleTargets(selection.targets, request.Effort)
	if len(routeTargets) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "reasoning effort is not supported by the selected model")
		return http.StatusBadRequest
	}
	chosen, ok := statelessTarget(routeTargets, preferred)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found_error", "model not found")
		return http.StatusNotFound
	}
	resolution := router.Resolution{Subscription: chosen.target.Subscription, Model: chosen.target.Model}
	httpserver.SetRequestRoute(r.Context(), resolution.Subscription, requestedModel, resolution.Model)
	metadata := modelMetadata(catalogs[resolution.Subscription], resolution.Model)
	context := pipelineContext(resolution, key.ID, sessionID, selection.oneMillion, selection.serviceTier, metadata)
	local, continuityMiss, err := translate.CountLocalTokensWithDiagnostics(request, context, h.deps.SigStore, h.deps.SignatureKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return http.StatusBadRequest
	}
	if continuityMiss {
		httpserver.AddRequestDiagnostic(r.Context(), meter.DiagnosticThinkingContinuityMiss)
	}
	count := translate.MapUsage(canonical.ProviderUsage{InputTokens: local}, translate.ScaleOptions{
		OneMillion: selection.oneMillion, MaxInputTokens: metadata.MaxInputTokens, Diagnostics: h.deps.Scale,
	}).Client.InputTokens
	writeJSON(w, http.StatusOK, struct {
		InputTokens int64 `json:"input_tokens"`
	}{InputTokens: count})
	return http.StatusOK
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
	if diagnostics.DroppedSystemBlock {
		httpserver.AddRequestDiagnostic(ctx, meter.DiagnosticDroppedSystemBlock)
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
			return canonical.ModelMetadata{MaxInputTokens: int64(model.MaxInputTokens), MaxOutputTokens: int64(model.MaxOutputTokens), MaxContextTokens: int64(model.MaxContextTokens), ResponsesLite: model.UseResponsesLite, ReasoningEfforts: model.SupportedReasoningEfforts, ImageInputUnsupported: !model.SupportsImage}
		}
	}
	return canonical.ModelMetadata{}
}

// resolveThinkingMarkers maps every cdxp1 thinking marker to the
// continuity-store signature it keys, so the existing continuity lookup
// (which enforces subscription and overflow drop) runs unchanged. An
// unverified or unbound marker becomes a continuity miss; the legacy 64-hex
// form passes through as a compatibility input.
func (h *Handler) resolveThinkingMarkers(request *canonical.Request) {
	for m := range request.Messages {
		parts := request.Messages[m].Parts
		for p := range parts {
			if parts[p].Kind != canonical.PartReasoning || !strings.HasPrefix(parts[p].Signature, "cdxp1.") {
				continue
			}
			resolved := h.markers.Resolve(parts[p].Signature, string(credentials.Pro))
			if resolved == "" {
				resolved = h.markers.Resolve(parts[p].Signature, string(credentials.Enterprise))
			}
			parts[p].Signature = resolved
		}
	}
}

// providerFailure classifies a pre-acceptance Codex failure for the commit
// observer and returns the upstream HTTP status when one existed.
func providerFailure(err error) (provider.FailureClass, int) {
	var providerErr *codex.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.StatusCode > 0 {
			return provider.FailureUpstreamStatus, providerErr.StatusCode
		}
		if providerErr.Kind == codex.ErrorMalformedStream {
			return provider.FailureTranslation, 0
		}
	}
	return provider.FailureTransport, 0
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
