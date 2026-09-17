package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	limiter  *meter.Limiter
	sigStore *translate.SigStore
	sigKey   []byte
}

func newHarness(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model) harness {
	return newHarnessWith(t, cfg, catalogs, nil)
}

func newHarnessWith(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model, clients map[credentials.Subscription]surface.StreamResponses) harness {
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
		if err := statuses.Set(string(subscription), credentials.StatusOK, string(subscription)); err != nil {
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
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return append([]codex.Model(nil), catalogs[subscription]...)
		},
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
	providerTotals, err := translate.NewProviderTotalCache(time.Minute, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	limiter := meter.NewLimiter(meter.LimiterOptions{})
	sigKey := make([]byte, 32)
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	anthropic, err := surface.New(surface.Dependencies{
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return append([]codex.Model(nil), catalogs[subscription]...)
		},
		Router: routerInstance, Clients: clients, Limiter: limiter, Limits: limits,
		Recorder: recorder, SigStore: sigStore,
		SignatureKey: sigKey, ProviderTotals: providerTotals,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Anthropic: anthropic, Recorder: recorder,
	})
	return harness{t: t, handler: handler, token: issued.Plaintext, db: database, breaker: breaker, limiter: limiter, sigStore: sigStore, sigKey: sigKey}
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
		credentials.Pro:        {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxContextTokens: 272000}},
		credentials.Enterprise: {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxOutputTokens: 8192, MaxContextTokens: 272000}},
	}
}

func (h harness) request(method, path string, body []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("x-api-key", h.token)
	request.Header.Set("anthropic-version", "2023-06-01")
	if body != nil {
		request.Header.Set("content-type", "application/json")
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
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

func TestModelsOneMillionAdvertisementRequiresEveryFilteredTarget(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxContextTokens = 1_000_000
	h := newHarness(t, testConfig(), catalogs)
	response := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	var payload struct {
		Data []struct {
			ID string `json:"id"`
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
		found = found || model.ID == "gpt-pro[1m]"
	}
	if !found {
		t.Fatalf("eligible pinned alias not advertised: %#v", payload.Data)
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
	totals, err := translate.NewProviderTotalCache(time.Minute, 10, nil)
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
	if _, err := surface.New(surface.Dependencies{Config: cfg, Catalog: func(subscription credentials.Subscription) []codex.Model { return testCatalogs()[subscription] }, Router: routes, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Limits: limits, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}), SigStore: sigStore, ProviderTotals: totals}); err != nil {
		t.Fatalf("missing optional signature key failed startup: %v", err)
	}
}
