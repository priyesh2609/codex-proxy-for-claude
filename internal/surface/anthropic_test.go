package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/translate"
)

type harness struct {
	t        *testing.T
	handler  http.Handler
	token    string
	db       *store.Store
	breaker  *router.Breaker
	affinity *router.Affinity
	limiter  surface.LocalLimiter
	sigStore *translate.SigStore
	sigKey   []byte
	logs     *completionLog
}

type completionLog struct {
	mu     sync.Mutex
	events []httpserver.RequestCompletion
}

func (log *completionLog) add(event httpserver.RequestCompletion) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.events = append(log.events, event)
}

func (log *completionLog) snapshot() []httpserver.RequestCompletion {
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]httpserver.RequestCompletion(nil), log.events...)
}

func newHarness(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model) harness {
	return newHarnessWith(t, cfg, catalogs, nil)
}

func newHarnessWith(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model, clients map[credentials.Subscription]surface.StreamResponses) harness {
	return newHarnessWithLimiter(t, cfg, catalogs, clients, nil)
}

func newHarnessWithLimiter(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model, clients map[credentials.Subscription]surface.StreamResponses, injected surface.LocalLimiter) harness {
	lookup := func(subscription credentials.Subscription) []codex.Model {
		return append([]codex.Model(nil), catalogs[subscription]...)
	}
	return newHarnessWithCatalogLookup(t, cfg, lookup, clients, injected)
}

func newHarnessWithCatalogLookup(t *testing.T, cfg config.Config, lookup surface.CatalogLookup, clients map[credentials.Subscription]surface.StreamResponses, injected surface.LocalLimiter) harness {
	return newHarnessWithCatalogLookupAndStatuses(t, cfg, lookup, clients, injected, nil)
}

func newHarnessWithCatalogLookupAndStatuses(t *testing.T, cfg config.Config, lookup surface.CatalogLookup, clients map[credentials.Subscription]surface.StreamResponses, injected surface.LocalLimiter, configuredStatuses map[credentials.Subscription]string) harness {
	t.Helper()
	return newHarnessWithDependencies(t, cfg, lookup, clients, injected, configuredStatuses, nil)
}

func newHarnessWithDependencies(t *testing.T, cfg config.Config, lookup surface.CatalogLookup, clients map[credentials.Subscription]surface.StreamResponses, injected surface.LocalLimiter, configuredStatuses map[credentials.Subscription]string, mutate func(*surface.Dependencies)) harness {
	t.Helper()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	issued, err := clientkeys.New(database).Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	statuses := health.NewRegistry()
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		status := credentials.StatusOK
		if configured := configuredStatuses[subscription]; configured != "" {
			status = configured
		}
		if err := statuses.Set(string(subscription), status, string(subscription)); err != nil {
			t.Fatal(err)
		}
	}
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 100})
	if err != nil {
		t.Fatal(err)
	}
	routerInstance, err := router.New(router.Options{
		Config:  cfg,
		Catalog: router.CatalogLookup(lookup),
		AuthStatus: func(subscription credentials.Subscription) string {
			for _, status := range statuses.All() {
				if status.Name == string(subscription) {
					return status.Status
				}
			}
			return "unknown"
		},
		Breaker:  breaker,
		Affinity: affinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	sigStore, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	limiter := injected
	if limiter == nil {
		limiter = meter.NewLimiter(meter.LimiterOptions{})
	}
	sigKey := make([]byte, 32)
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	completions := &completionLog{}
	wrappedClients := make(map[credentials.Subscription]surface.StreamResponses, len(clients))
	for subscription := range clients {
		subscription := subscription
		wrappedClients[subscription] = func(ctx context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			if request.OnAttempt != nil {
				request.OnAttempt()
			}
			return clients[subscription](ctx, request)
		}
	}
	dependencies := surface.Dependencies{
		Config: cfg, Catalog: lookup,
		Router: routerInstance, Clients: wrappedClients, Limiter: limiter, Limits: limits,
		Recorder: recorder, SigStore: sigStore,
		SignatureKey: sigKey,
	}
	if mutate != nil {
		mutate(&dependencies)
	}
	anthropic, err := surface.New(dependencies)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Anthropic: anthropic, Recorder: recorder, RequestComplete: completions.add,
	})
	return harness{t: t, handler: handler, token: issued.Plaintext, db: database, breaker: breaker, affinity: affinity, limiter: limiter, sigStore: sigStore, sigKey: sigKey, logs: completions}
}

type acquireRaceLimiter struct {
	delegate *meter.Limiter
	denied   atomic.Bool
}

func (l *acquireRaceLimiter) Available(subscription credentials.Subscription, limits meter.Limits) meter.Decision {
	return l.delegate.Available(subscription, limits)
}

func (l *acquireRaceLimiter) Acquire(subscription credentials.Subscription, limits meter.Limits) (*meter.Lease, meter.Decision) {
	if subscription == credentials.Pro && l.denied.CompareAndSwap(false, true) {
		return nil, meter.Decision{RetryAfter: time.Second, Reason: meter.LimitSubscriptionConcurrency}
	}
	return l.delegate.Acquire(subscription, limits)
}

func testConfig() config.Config {
	return config.Config{
		ModelNamespaceSeparator: ":",
		Subscriptions: []config.Subscription{
			{Name: "pro", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
			{Name: "enterprise", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
		},
		Aliases: map[string]config.Alias{
			"gpt":     {DisplayName: "GPT overflow", Surfaces: []string{"anthropic"}, Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}, {Target: "enterprise:gpt-5.5", Weight: 0}}},
			"gpt-pro": {DisplayName: "GPT Pro", Surfaces: []string{"anthropic"}, Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}},
			"gpt-ent": {DisplayName: "GPT Enterprise", Surfaces: []string{"anthropic"}, Targets: []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}}},
		},
		Settings: config.Settings{MaxRequestBody: 1 << 20, AffinityIdleTTL: "1m"},
	}
}

type sliceStream struct {
	frames []codex.Frame
	err    error
	index  int
	closed bool
}

func (s *sliceStream) Next() (codex.Frame, error) {
	if s.index < len(s.frames) {
		frame := s.frames[s.index]
		s.index++
		return frame, nil
	}
	if s.err != nil {
		err := s.err
		s.err = nil
		return codex.Frame{}, err
	}
	return codex.Frame{}, io.EOF
}

func (s *sliceStream) Close() error { s.closed = true; return nil }

func textFrames(text string, input, output int64) []codex.Frame {
	return []codex.Frame{
		{Event: "response.output_item.done", Data: []byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"item_1","type":"message","content":[{"type":"output_text","text":` + strconv.Quote(text) + `}]}}`)},
		{Event: "response.completed", Data: []byte(fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":%d,"output_tokens":%d}}}`, input, output))},
	}
}

func testCatalogs() map[credentials.Subscription][]codex.Model {
	return map[credentials.Subscription][]codex.Model{
		credentials.Pro:        {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxContextTokens: 272000, SupportsImage: true}},
		credentials.Enterprise: {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxOutputTokens: 8192, MaxContextTokens: 272000, SupportsImage: true}},
	}
}

func (h harness) request(method, path string, body []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	setTestAuth(request, path, h.token)
	request.Header.Set("anthropic-version", "2023-06-01")
	if body != nil {
		request.Header.Set("content-type", "application/json")
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

// setTestAuth presents the client key the way each route family accepts it:
// the unpinned /anthropic route takes only the local proxy key header, while
// pinned /s/{subscription} routes keep x-api-key.
func setTestAuth(request *http.Request, path, token string) {
	if strings.HasPrefix(path, "/anthropic/") {
		request.Header.Set(httpserver.LocalKeyHeader, token)
		return
	}
	request.Header.Set("x-api-key", token)
}

func TestModelsAreAliasOnlyPinnedAndUseFrozenOutputFallback(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	response := h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Data []struct {
			Type           string `json:"type"`
			ID             string `json:"id"`
			MaxInputTokens int    `json:"max_input_tokens"`
			MaxTokens      int    `json:"max_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Data) != 2 || payload.Data[0].ID != "gpt" || payload.Data[1].ID != "gpt-pro" {
		t.Fatalf("models=%#v", payload.Data)
	}
	for _, model := range payload.Data {
		if model.Type != "model" || model.MaxInputTokens != 272000 || model.MaxTokens != 16384 {
			t.Fatalf("model=%#v, want numeric limits and 16384 output fallback", model)
		}
	}
}

func TestModelsExposeExactCapabilitiesAndNullEmptyPagination(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Enterprise][0].SupportsImage = false
	h := newHarness(t, testConfig(), catalogs)
	response := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Data []struct {
			ID           string `json:"id"`
			Capabilities struct {
				Batch             bool `json:"batch"`
				Citations         bool `json:"citations"`
				ImageInput        bool `json:"image_input"`
				ContextManagement struct {
					ClearThinking bool `json:"clear_thinking_20251015"`
					ClearToolUses bool `json:"clear_tool_uses_20250919"`
				} `json:"context_management"`
			} `json:"capabilities"`
		} `json:"data"`
		HasMore bool    `json:"has_more"`
		FirstID *string `json:"first_id"`
		LastID  *string `json:"last_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.FirstID == nil || payload.LastID == nil || *payload.FirstID != "gpt" || *payload.LastID != "gpt-pro" || payload.HasMore {
		t.Fatalf("pagination = first=%v last=%v has_more=%v", payload.FirstID, payload.LastID, payload.HasMore)
	}
	for _, model := range payload.Data {
		if model.Capabilities.Batch || model.Capabilities.Citations || model.Capabilities.ContextManagement.ClearThinking || model.Capabilities.ContextManagement.ClearToolUses {
			t.Fatalf("unsupported capability advertised for %s: %#v", model.ID, model.Capabilities)
		}
		if model.ID == "gpt" && model.Capabilities.ImageInput {
			t.Fatalf("overflow alias advertised image when one target is text-only: %#v", model.Capabilities)
		}
		if model.ID == "gpt-pro" && !model.Capabilities.ImageInput {
			t.Fatalf("Pro-only alias lost image capability: %#v", model.Capabilities)
		}
	}
	var raw struct {
		Data []struct {
			ID           string                     `json:"id"`
			Capabilities map[string]json.RawMessage `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, model := range raw.Data {
		if len(model.Capabilities) != 4 {
			t.Fatalf("%s capabilities keys = %#v", model.ID, model.Capabilities)
		}
		for _, key := range []string{"batch", "citations", "image_input", "context_management"} {
			if _, exists := model.Capabilities[key]; !exists {
				t.Fatalf("%s missing capability %q: %#v", model.ID, key, model.Capabilities)
			}
		}
		var contextCaps map[string]bool
		if err := json.Unmarshal(model.Capabilities["context_management"], &contextCaps); err != nil || len(contextCaps) != 2 || contextCaps["clear_thinking_20251015"] || contextCaps["clear_tool_uses_20250919"] {
			t.Fatalf("%s context management = %#v err=%v", model.ID, contextCaps, err)
		}
	}

	empty := newHarness(t, testConfig(), map[credentials.Subscription][]codex.Model{})
	emptyResponse := empty.request(http.MethodGet, "/anthropic/v1/models", nil)
	if got := strings.TrimSpace(emptyResponse.Body.String()); got != `{"data":[],"has_more":false,"first_id":null,"last_id":null}` {
		t.Fatalf("empty pagination = %s", got)
	}
}

func TestModelsSkipAliasesWithoutPositiveInputLimit(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxInputTokens = 0
	h := newHarness(t, testConfig(), catalogs)
	response := h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	if got := strings.TrimSpace(response.Body.String()); got != `{"data":[],"has_more":false,"first_id":null,"last_id":null}` {
		t.Fatalf("zero-input models = %s", got)
	}
}

func TestEachRequestUsesOneCatalogSnapshotPerSubscription(t *testing.T) {
	for _, test := range []struct {
		name    string
		method  string
		path    string
		body    []byte
		clients map[credentials.Subscription]surface.StreamResponses
	}{
		{name: "models", method: http.MethodGet, path: "/anthropic/v1/models"},
		{name: "count", method: http.MethodPost, path: "/anthropic/v1/messages/count_tokens", body: []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`)},
		{name: "messages", method: http.MethodPost, path: "/anthropic/v1/messages", body: []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`), clients: map[credentials.Subscription]surface.StreamResponses{
			credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
				return &sliceStream{frames: textFrames("ok", 1, 1)}, nil
			},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalogs := testCatalogs()
			calls := map[credentials.Subscription]int{}
			lookup := func(subscription credentials.Subscription) []codex.Model {
				calls[subscription]++
				return append([]codex.Model(nil), catalogs[subscription]...)
			}
			h := newHarnessWithCatalogLookup(t, testConfig(), lookup, test.clients, nil)
			// Construction reads each catalogue once to build the startup
			// registry snapshot; count only the request's lookups.
			if calls[credentials.Pro] != 1 || calls[credentials.Enterprise] != 1 {
				t.Fatalf("startup catalog calls=%#v, want one per subscription", calls)
			}
			clear(calls)
			response := h.request(test.method, test.path, test.body)
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if calls[credentials.Pro] != 1 || calls[credentials.Enterprise] != 1 {
				t.Fatalf("catalog calls=%#v, want one immutable snapshot per subscription", calls)
			}
		})
	}
}

func TestModelsOneMillionAdvertisementRequiresEveryFilteredTarget(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxContextTokens = 1_000_000
	h := newHarness(t, testConfig(), catalogs)
	response := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	var payload struct {
		Data []struct {
			ID             string `json:"id"`
			MaxInputTokens int    `json:"max_input_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	for _, model := range payload.Data {
		if model.ID == "gpt[1m]" || model.ID == "gpt-ent[1m]" {
			t.Fatalf("advertised ineligible one-million model: %#v", payload.Data)
		}
	}
	found := false
	for _, model := range payload.Data {
		if model.ID == "gpt-pro[1m]" {
			found = true
			if model.MaxInputTokens != 1_000_000 {
				t.Fatalf("legacy 1M max_input_tokens=%d, want 1000000", model.MaxInputTokens)
			}
		}
	}
	if !found {
		t.Fatalf("eligible pinned alias not advertised: %#v", payload.Data)
	}
}

func TestLegacyAliasesRequirePositiveAdvertisedInputWindow(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxInputTokens = 0
	catalogs[credentials.Pro][0].MaxContextTokens = 1_000_000
	var calls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			calls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	listed := h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	if strings.Contains(listed.Body.String(), `"id":"gpt-pro"`) || strings.Contains(listed.Body.String(), `"id":"gpt-pro[1m]"`) {
		t.Fatalf("zero-input legacy alias advertised: %s", listed.Body.String())
	}
	for _, model := range []string{"gpt-pro", "gpt-pro[1m]"} {
		for _, endpoint := range []string{"messages", "messages/count_tokens"} {
			response := h.request(http.MethodPost, "/s/pro/anthropic/v1/"+endpoint, []byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
			if response.Code != http.StatusNotFound {
				t.Fatalf("model=%s endpoint=%s status=%d body=%s", model, endpoint, response.Code, response.Body.String())
			}
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("zero-input 1M alias reached upstream %d times", calls.Load())
	}
}

func TestLegacyMixedKnownAndUnknownInputWindowsStayListAndSelectionConsistent(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxContextTokens = 1_000_000
	catalogs[credentials.Enterprise][0].MaxInputTokens = 0
	catalogs[credentials.Enterprise][0].MaxContextTokens = 1_000_000
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("known-window", 272000, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("unknown-window", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	listed := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	var payload struct {
		Data []struct {
			ID             string `json:"id"`
			MaxInputTokens int    `json:"max_input_tokens"`
		} `json:"data"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	limits := make(map[string]int)
	for _, model := range payload.Data {
		limits[model.ID] = model.MaxInputTokens
	}
	if limits["gpt"] != 272000 || limits["gpt[1m]"] != 1_000_000 {
		t.Fatalf("mixed known/unknown limits=%#v body=%s", limits, listed.Body.String())
	}
	if _, exists := limits["gpt-ent[1m]"]; exists {
		t.Fatalf("all-unknown Enterprise alias advertised 1M: %#v", limits)
	}

	message := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt[1m]","messages":[{"role":"user","content":"hi"}]}`))
	if message.Code != http.StatusOK || proCalls.Load() != 1 || enterpriseCalls.Load() != 0 {
		t.Fatalf("listed mixed alias was not selectable: status=%d pro=%d enterprise=%d body=%s", message.Code, proCalls.Load(), enterpriseCalls.Load(), message.Body.String())
	}
	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"gpt[1m]","messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusOK {
		t.Fatalf("listed mixed alias count=%d body=%s", count.Code, count.Body.String())
	}
}

func TestModelDetailUnknownAndCountTokensAreNativeAnthropic(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	detail := h.request(http.MethodGet, "/anthropic/v1/models/gpt-pro", nil)
	if detail.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	unknown := h.request(http.MethodGet, "/anthropic/v1/models/gpt-5.5", nil)
	if unknown.Code != http.StatusNotFound || !strings.Contains(unknown.Body.String(), `"type":"not_found_error"`) {
		t.Fatalf("unknown=%d %s", unknown.Code, unknown.Body.String())
	}
	body := []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`)
	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", body)
	if count.Code != http.StatusOK {
		t.Fatalf("count status=%d body=%s", count.Code, count.Body.String())
	}
	var counted struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(count.Body.Bytes(), &counted); err != nil || counted.InputTokens < 1 {
		t.Fatalf("count=%#v err=%v", counted, err)
	}
}

func TestRequestLogUsesCanonicalBoundedEndpointIdentifiers(t *testing.T) {
	secretTail := strings.Repeat("credential-shaped-path-tail", 64)
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("ok", 1, 1)}, nil
		},
	}
	for _, test := range []struct {
		name   string
		method string
		path   string
		body   []byte
		want   string
	}{
		{name: "messages", method: http.MethodPost, path: "/anthropic/v1/messages", body: []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`), want: "/anthropic/v1/messages"},
		{name: "count pinned", method: http.MethodPost, path: "/s/pro/anthropic/v1/messages/count_tokens", body: []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`), want: "/s/pro/anthropic/v1/messages/count_tokens"},
		{name: "models pinned", method: http.MethodGet, path: "/s/enterprise/anthropic/v1/models", want: "/s/enterprise/anthropic/v1/models"},
		{name: "model detail", method: http.MethodGet, path: "/anthropic/v1/models/" + secretTail, want: "/anthropic/v1/models/{model}"},
		{name: "unknown pinned", method: http.MethodGet, path: "/s/pro/anthropic/v1/" + secretTail, want: "/s/pro/anthropic/unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
			response := h.request(test.method, test.path, test.body)
			if response.Code < 200 || response.Code > 499 {
				t.Fatalf("unexpected status=%d body=%s", response.Code, response.Body.String())
			}
			var got string
			if err := h.db.QueryRow(`SELECT incoming_endpoint FROM request_log`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("incoming endpoint=%q, want %q", got, test.want)
			}
			if len(got) > 64 || strings.Contains(got, secretTail) {
				t.Fatalf("incoming endpoint retained an unbounded path tail: %q", got)
			}
		})
	}
}

func TestUnknownModelIsNotCopiedIntoCompletionLog(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	unknown := strings.Repeat("credential-shaped-model", 64)
	response := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+unknown+`","messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	events := h.logs.snapshot()
	if len(events) != 1 || events[0].Alias != "" || events[0].ActualModel != "" {
		t.Fatalf("completion=%#v", events)
	}
}

func TestCountTokensPersistsResolvedSubscriptionAndContinuityDiagnostic(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	body := []byte(`{"model":"gpt","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"missing-signature"}]},{"role":"user","content":"next"}]}`)
	response := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", body)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var subscription, diagnostics string
	if err := h.db.QueryRow(`SELECT subscription,diagnostics FROM request_log`).Scan(&subscription, &diagnostics); err != nil {
		t.Fatal(err)
	}
	if subscription != "pro" || diagnostics != `["thinking_continuity_miss"]` {
		t.Fatalf("subscription=%q diagnostics=%s", subscription, diagnostics)
	}
	events := h.logs.snapshot()
	if len(events) != 1 || events[0].Subscription != "pro" || len(events[0].Diagnostics) != 1 || events[0].Diagnostics[0] != "thinking_continuity_miss" {
		t.Fatalf("completion=%#v", events)
	}
}

func TestCountTokensDoesNotCreateOrRefreshSessionAffinity(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	h.affinity.Set("existing", "enterprise:gpt-5.5")
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages/count_tokens", strings.NewReader(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set(httpserver.LocalKeyHeader, h.token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-claude-code-session-id", "00000000-0000-4000-8000-000000000020")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if h.affinity.Len() != 1 {
		t.Fatalf("count_tokens mutated affinity size to %d", h.affinity.Len())
	}
	if target, ok := h.affinity.Get("existing"); !ok || target != "enterprise:gpt-5.5" {
		t.Fatalf("existing affinity changed: %q %v", target, ok)
	}
	if _, ok := h.affinity.Get("00000000-0000-4000-8000-000000000020"); ok {
		t.Fatal("count_tokens created session affinity")
	}
}

func TestCountTokensUsesExactPayloadAfterProviderUsageForSameSession(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, _ codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("ok", 123, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), testCatalogs(), clients)
	const sessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	request := func(path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		setTestAuth(req, path, h.token)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-claude-code-session-id", sessionID)
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		return response
	}
	count := func(body []byte) int64 {
		response := request("/anthropic/v1/messages/count_tokens", body)
		var payload struct {
			InputTokens int64 `json:"input_tokens"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.InputTokens
	}
	short := []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`)
	long := []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi — this payload is intentionally much longer so its exact token count differs from the short probe"}]}`)
	shortBefore := count(short)
	request("/anthropic/v1/messages", short)
	shortAfter := count(short)
	longAfter := count(long)
	if shortAfter != shortBefore {
		t.Fatalf("provider usage changed exact payload count: before=%d after=%d", shortBefore, shortAfter)
	}
	if longAfter <= shortAfter {
		t.Fatalf("payload-specific counts collapsed: short=%d long=%d", shortAfter, longAfter)
	}
}

func TestSurfaceStartsWithoutSignatureKeyAndDropsContinuitySafely(t *testing.T) {
	cfg := testConfig()
	statuses := health.NewRegistry()
	_ = statuses.Set("pro", credentials.StatusOK, "pro")
	breaker, err := router.NewBreaker(router.BreakerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affinity, err := router.NewAffinity(router.AffinityOptions{TTL: time.Minute, Capacity: 10})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := router.New(router.Options{Config: cfg, Catalog: func(subscription credentials.Subscription) []codex.Model { return testCatalogs()[subscription] }, AuthStatus: func(credentials.Subscription) string { return credentials.StatusOK }, Breaker: breaker, Affinity: affinity})
	if err != nil {
		t.Fatal(err)
	}
	sigStore, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := surface.New(surface.Dependencies{Config: cfg, Catalog: func(subscription credentials.Subscription) []codex.Model { return testCatalogs()[subscription] }, Router: routes, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Limits: limits, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}), SigStore: sigStore}); err != nil {
		t.Fatalf("missing optional signature key failed startup: %v", err)
	}
}

// The registry enforces the configured anthropic.local_catalogue_max_* limits,
// the L term the config validator charges against the retained-buffer
// envelope. It used to ignore them and always apply 4096 IDs / 5 MiB, so a
// configured 1 KiB bound still served several KiB of records.
func TestNewAppliesConfiguredLocalCatalogueLimits(t *testing.T) {
	catalogs := testCatalogs()
	start := func(mutate func(*config.Config)) error {
		cfg := testConfig()
		mutate(&cfg)
		_, err := surface.New(surface.Dependencies{
			Config:  cfg,
			Catalog: func(subscription credentials.Subscription) []codex.Model { return catalogs[subscription] },
			Router:  &router.Router{}, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Recorder: &meter.Recorder{}, SigStore: &translate.SigStore{},
		})
		return err
	}
	if err := start(func(*config.Config) {}); err != nil {
		t.Fatalf("default limits: %v", err)
	}
	if err := start(func(cfg *config.Config) { cfg.Anthropic.LocalCatalogueMaxBytes = 64 }); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("configured 64-byte catalogue limit: err=%v, want the registry byte-limit rejection", err)
	}
	if err := start(func(cfg *config.Config) { cfg.Anthropic.LocalCatalogueMaxAliases = 1 }); err == nil || !strings.Contains(err.Error(), "alias limit") {
		t.Fatalf("configured 1-alias limit: err=%v, want the registry alias-limit rejection", err)
	}
}

// countingResponse discards a response body and counts its bytes.
type countingResponse struct {
	header  http.Header
	written int64
}

func (c *countingResponse) Header() http.Header { return c.header }
func (c *countingResponse) WriteHeader(int)     {}
func (c *countingResponse) Write(p []byte) (int, error) {
	c.written += int64(len(p))
	return len(p), nil
}

// A model listing streams the registry's shared pre-encoded records, so one
// GET allocates far less than the listing itself. It used to copy the whole
// listing into a per-request buffer; GETs take no protected slot, so that
// copy multiplied with concurrent listings (plan Task 9: never clone the
// catalogue per request).
func TestListModelsStreamsWithoutPerRequestCopy(t *testing.T) {
	description := strings.Repeat("word ", 480)
	catalogs := map[credentials.Subscription][]codex.Model{}
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		for i := range 200 {
			catalogs[subscription] = append(catalogs[subscription], codex.Model{
				ID: fmt.Sprintf("gpt-list-%03d", i), Description: description, Visibility: "list",
				MaxInputTokens: 272000, MaxOutputTokens: 128000, MaxContextTokens: 272000,
			})
		}
	}
	h := newHarness(t, testConfig(), catalogs)
	get := func(w http.ResponseWriter) {
		request := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
		setTestAuth(request, "/anthropic/v1/models", h.token)
		request.Header.Set("anthropic-version", "2023-06-01")
		h.handler.ServeHTTP(w, request)
	}
	reference := httptest.NewRecorder()
	get(reference) // also builds the snapshot once
	if reference.Code != http.StatusOK || !json.Valid(reference.Body.Bytes()) || reference.Body.Len() < 512<<10 {
		t.Fatalf("listing status=%d size=%d valid=%v", reference.Code, reference.Body.Len(), json.Valid(reference.Body.Bytes()))
	}
	sink := &countingResponse{header: http.Header{}}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	get(sink)
	runtime.ReadMemStats(&after)
	if sink.written != int64(reference.Body.Len()) {
		t.Fatalf("streamed %d bytes, want the %d-byte listing", sink.written, reference.Body.Len())
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(reference.Body.Len())/4 {
		t.Fatalf("one listing allocated %d bytes for a %d-byte response: a per-request copy exists", allocated, reference.Body.Len())
	}
}
