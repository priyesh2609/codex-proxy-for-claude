package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	t       *testing.T
	handler http.Handler
	token   string
	db      *store.Store
}

func newHarness(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model) harness {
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
	anthropic, err := surface.New(surface.Dependencies{
		Config: cfg,
		Catalog: func(subscription credentials.Subscription) []codex.Model {
			return append([]codex.Model(nil), catalogs[subscription]...)
		},
		Router: routerInstance, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Limits: limits,
		Recorder: meter.NewRecorder(database, meter.RecorderOptions{}), SigStore: sigStore,
		SignatureKey: make([]byte, 32), ProviderTotals: providerTotals,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Anthropic: anthropic,
	})
	return harness{t: t, handler: handler, token: issued.Plaintext, db: database}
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
