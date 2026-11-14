package surface_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/translate"
)

func dynamicCatalogs() map[credentials.Subscription][]codex.Model {
	visible := []codex.Model{
		{ID: "gpt-5.6-sol", Description: "Most capable daily model.", Visibility: "list", MaxInputTokens: 272000, MaxOutputTokens: 128000, MaxContextTokens: 872000, SupportsImage: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max", "ultra"}, HasFastSpeedTier: true},
		{ID: "gpt-5.6-terra", Description: "Balanced model.", Visibility: "list", MaxInputTokens: 272000, MaxOutputTokens: 128000, MaxContextTokens: 872000, SupportsImage: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max", "ultra"}, HasFastSpeedTier: true},
		{ID: "gpt-5.6-luna", Description: "Fast efficient model.", Visibility: "list", MaxInputTokens: 272000, MaxOutputTokens: 128000, MaxContextTokens: 872000, SupportsImage: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, HasPriorityServiceTier: true},
		{ID: "gpt-5.5", Description: "Previous generation model.", Visibility: "list", MaxInputTokens: 272000, MaxOutputTokens: 128000, MaxContextTokens: 272000, SupportsImage: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh"}, HasFastSpeedTier: true},
		{ID: "gpt-reserve", Description: "Internal reserve.", Visibility: "hide", MaxInputTokens: 272000, MaxContextTokens: 872000, HasFastSpeedTier: true},
		{ID: "codex-auto-review", Description: "Internal review.", Visibility: "hide", MaxInputTokens: 272000, MaxContextTokens: 872000, HasFastSpeedTier: true},
	}
	clone := func() []codex.Model {
		result := make([]codex.Model, len(visible))
		copy(result, visible)
		return result
	}
	return map[credentials.Subscription][]codex.Model{
		credentials.Pro:        clone(),
		credentials.Enterprise: clone(),
	}
}

type dynamicModelPayload struct {
	Data []struct {
		ID             string `json:"id"`
		DisplayName    string `json:"display_name"`
		Description    string `json:"description"`
		MaxInputTokens int    `json:"max_input_tokens"`
		MaxTokens      int    `json:"max_tokens"`
	} `json:"data"`
}

func decodeDynamicModels(t *testing.T, responseBody []byte) dynamicModelPayload {
	t.Helper()
	var payload dynamicModelPayload
	if err := json.Unmarshal(responseBody, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func claudeModels(payload dynamicModelPayload) map[string]struct {
	DisplayName    string
	Description    string
	MaxInputTokens int
	MaxTokens      int
} {
	result := make(map[string]struct {
		DisplayName    string
		Description    string
		MaxInputTokens int
		MaxTokens      int
	})
	for _, model := range payload.Data {
		if !strings.Contains(strings.ToLower(model.ID), "claude") {
			continue
		}
		result[model.ID] = struct {
			DisplayName    string
			Description    string
			MaxInputTokens int
			MaxTokens      int
		}{model.DisplayName, model.Description, model.MaxInputTokens, model.MaxTokens}
	}
	return result
}

func TestDynamicModelsExposeAccountCatalogPermutationsToClaudeDiscovery(t *testing.T) {
	h := newHarness(t, testConfig(), dynamicCatalogs())

	bareResponse := h.request(http.MethodGet, "/anthropic/v1/models?limit=1000", nil)
	if bareResponse.Code != http.StatusOK {
		t.Fatalf("bare status=%d body=%s", bareResponse.Code, bareResponse.Body.String())
	}
	bare := claudeModels(decodeDynamicModels(t, bareResponse.Body.Bytes()))
	if len(bare) != 28 {
		t.Fatalf("Claude-discoverable models=%d (%#v), want 28", len(bare), bare)
	}
	for _, id := range []string{
		"gpt-claude-pro-5-6-sol-normal",
		"gpt-claude-pro-5-6-sol-normal-extended[1m]",
		"gpt-claude-pro-5-6-sol-fast",
		"gpt-claude-pro-5-6-sol-fast-extended[1m]",
		"gpt-claude-ent-5-5-normal",
		"gpt-claude-ent-5-5-fast",
	} {
		if _, exists := bare[id]; !exists {
			t.Fatalf("missing generated model %q in %#v", id, bare)
		}
	}
	for id := range bare {
		if !strings.Contains(strings.ToLower(id), "claude") || strings.HasPrefix(strings.ToLower(id), "claude-") {
			t.Fatalf("generated discovery ID is incompatible with Claude context override: %q", id)
		}
		if strings.Contains(id, "-long") {
			t.Fatalf("legacy long discovery ID remained advertised: %q", id)
		}
		if strings.Contains(id, "reserve") || strings.Contains(id, "auto-review") {
			t.Fatalf("hidden model was listed: %q", id)
		}
	}

	pro := claudeModels(decodeDynamicModels(t, h.request(http.MethodGet, "/s/pro/anthropic/v1/models?limit=1000", nil).Body.Bytes()))
	enterprise := claudeModels(decodeDynamicModels(t, h.request(http.MethodGet, "/s/enterprise/anthropic/v1/models?limit=1000", nil).Body.Bytes()))
	if len(pro) != 14 || len(enterprise) != 14 {
		t.Fatalf("pinned model counts: pro=%d enterprise=%d", len(pro), len(enterprise))
	}
	for id := range pro {
		if !strings.Contains(id, "-pro-") {
			t.Fatalf("Pro list contains cross-account model %q", id)
		}
	}
	for id := range enterprise {
		if !strings.Contains(id, "-ent-") {
			t.Fatalf("Enterprise list contains cross-account model %q", id)
		}
	}

	model := bare["gpt-claude-pro-5-6-sol-normal"]
	if model.DisplayName != "GPT Pro 5.6 Sol · Normal · 272K" || model.MaxInputTokens != 272000 || model.MaxTokens != 128000 {
		t.Fatalf("generated display/limits=%#v", model)
	}
	if !strings.Contains(model.Description, "Most capable daily model.") || !strings.Contains(model.Description, "Pro") || !strings.Contains(model.Description, "Normal") || !strings.Contains(model.Description, "272K") || strings.Contains(model.Description, "\n") {
		t.Fatalf("generated description=%q", model.Description)
	}

	detail := h.request(http.MethodGet, "/anthropic/v1/models/gpt-claude-pro-5-6-sol-normal", nil)
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"max_input_tokens":272000`) {
		t.Fatalf("detail=%d %s", detail.Code, detail.Body.String())
	}

	const extendedID = "gpt-claude-pro-5-6-sol-normal-extended[1m]"
	if _, folded := bare["gpt-claude-pro-5-6-sol-normal[1m]"]; folded {
		t.Fatalf("foldable extended ID remained advertised: %#v", bare)
	}
	if strings.TrimSuffix(extendedID, "[1m]") == "gpt-claude-pro-5-6-sol-normal" {
		t.Fatalf("extended discovery ID folds into the standard model: %q", extendedID)
	}
	extended := bare[extendedID]
	if extended.DisplayName != "GPT Pro 5.6 Sol · Normal · Extended · 872K" || extended.MaxInputTokens != 872000 || extended.MaxTokens != 128000 {
		t.Fatalf("generated extended display/limits=%#v", extended)
	}
	if !strings.Contains(extended.Description, "live 872K context ceiling") ||
		!strings.Contains(extended.Description, "[1m] is a Claude Code client hint") ||
		!strings.Contains(extended.Description, "/autocompact 761200") ||
		!strings.Contains(extended.Description, "effective 741200-token trigger") {
		t.Fatalf("generated extended description=%q", extended.Description)
	}
	if _, exists := bare["gpt-claude-pro-5-5-normal-extended[1m]"]; exists {
		t.Fatalf("equal input/context model exposed extended variant: %#v", bare)
	}
}

func TestLegacyGeneratedIDsRemainCallableButHidden(t *testing.T) {
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("legacy", 2, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	listed := h.request(http.MethodGet, "/anthropic/v1/models?limit=1000", nil)
	for _, legacyID := range []string{
		"claude-gpt-pro-5-6-sol-normal-long",
		"gpt-claude-pro-5-6-sol-normal-long",
		"claude-gpt-pro-5-6-sol-normal[1m]",
		"gpt-claude-pro-5-6-sol-normal[1m]",
	} {
		if strings.Contains(listed.Body.String(), legacyID) {
			t.Fatalf("legacy ID %q was advertised: %s", legacyID, listed.Body.String())
		}
		// F-101: detail resolves what Messages routes; a hidden spelling
		// returns the advertised record it routes to, never a cross-account one.
		if detail := h.request(http.MethodGet, "/anthropic/v1/models/"+url.PathEscape(legacyID), nil); detail.Code != http.StatusOK ||
			!strings.Contains(detail.Body.String(), `"id":"gpt-claude-pro-5-6-sol-normal-extended[1m]"`) || !strings.Contains(detail.Body.String(), `"max_input_tokens":872000`) {
			t.Fatalf("legacy ID %q detail=%d body=%s", legacyID, detail.Code, detail.Body.String())
		}
		if detail := h.request(http.MethodGet, "/s/enterprise/anthropic/v1/models/"+url.PathEscape(legacyID), nil); detail.Code != http.StatusNotFound {
			t.Fatalf("legacy ID %q cross-account detail=%d body=%s", legacyID, detail.Code, detail.Body.String())
		}
		response := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"`+legacyID+`","messages":[{"role":"user","content":"hi"}]}`))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "legacy") {
			t.Fatalf("legacy ID %q route=%d body=%s", legacyID, response.Code, response.Body.String())
		}
		wrongPin := h.request(http.MethodPost, "/s/enterprise/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+legacyID+`","messages":[{"role":"user","content":"hi"}]}`))
		if wrongPin.Code != http.StatusNotFound {
			t.Fatalf("legacy ID %q cross-account route=%d body=%s", legacyID, wrongPin.Code, wrongPin.Body.String())
		}
	}
	if proCalls.Load() != 4 || enterpriseCalls.Load() != 0 {
		t.Fatalf("legacy calls pro=%d enterprise=%d", proCalls.Load(), enterpriseCalls.Load())
	}
}

func TestLegacyClaudePrefixedGeneratedIDFailsClosedOnExactCollision(t *testing.T) {
	legacyID := "claude-gpt-pro-5-6-sol-normal-long"
	canonicalID := "gpt-claude-pro-5-6-sol-normal-extended[1m]"
	for _, test := range []struct {
		name      string
		configure func(*config.Config)
	}{
		{
			name: "denylist",
			configure: func(cfg *config.Config) {
				cfg.Denylist = append(cfg.Denylist, legacyID)
			},
		},
		{
			name: "alias",
			configure: func(cfg *config.Config) {
				cfg.Aliases[legacyID] = config.Alias{
					DisplayName: "legacy collision",
					Surfaces:    []string{"anthropic"},
					Targets:     []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}},
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testConfig()
			test.configure(&cfg)
			h := newHarness(t, cfg, dynamicCatalogs())
			legacy := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+legacyID+`","messages":[{"role":"user","content":"hi"}]}`))
			if legacy.Code != http.StatusNotFound {
				t.Fatalf("colliding legacy route=%d body=%s", legacy.Code, legacy.Body.String())
			}
			canonical := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+canonicalID+`","messages":[{"role":"user","content":"hi"}]}`))
			if canonical.Code != http.StatusOK {
				t.Fatalf("canonical route was suppressed=%d body=%s", canonical.Code, canonical.Body.String())
			}
		})
	}
}

func TestDynamicLongModelRoutesExactAccountTierModelAndEffort(t *testing.T) {
	var posted []byte
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			posted = append([]byte(nil), request.Body...)
			return &sliceStream{frames: textFrames("long", 2, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	id := "gpt-claude-pro-5-6-sol-fast-extended[1m]"
	wireID := "gpt-claude-pro-5-6-sol-fast-extended"
	sessionID := "00000000-0000-4000-8000-000000000872"
	requestWithSession := func(method, path string, body []byte) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		setTestAuth(request, path, h.token)
		request.Header.Set("anthropic-version", "2023-06-01")
		request.Header.Set("content-type", "application/json")
		request.Header.Set("x-claude-code-session-id", sessionID)
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}

	detail := h.request(http.MethodGet, "/s/pro/anthropic/v1/models/"+id, nil)
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"max_input_tokens":872000`) {
		t.Fatalf("long detail=%d %s", detail.Code, detail.Body.String())
	}
	response := requestWithSession(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+wireID+`","service_tier":"default","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"input_tokens":2`) {
		t.Fatalf("long response=%d %s", response.Code, response.Body.String())
	}
	var wire struct {
		Model          string `json:"model"`
		ServiceTier    string `json:"service_tier"`
		PromptCacheKey string `json:"prompt_cache_key"`
		Reasoning      struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if err := json.Unmarshal(posted, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Model != "gpt-5.6-sol" || wire.ServiceTier != "priority" || wire.PromptCacheKey != sessionID || wire.Reasoning.Effort != "max" {
		t.Fatalf("long upstream request=%#v body=%s", wire, posted)
	}
	count := requestWithSession(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusOK || !strings.Contains(count.Body.String(), `"input_tokens":2`) {
		t.Fatalf("long same-session count=%d %s", count.Code, count.Body.String())
	}
	canonicalCount := requestWithSession(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
	if canonicalCount.Code != http.StatusOK || !strings.Contains(canonicalCount.Body.String(), `"input_tokens":2`) {
		t.Fatalf("canonical extended count=%d %s", canonicalCount.Code, canonicalCount.Body.String())
	}
	if proCalls.Load() != 1 || enterpriseCalls.Load() != 0 {
		t.Fatalf("long calls pro=%d enterprise=%d", proCalls.Load(), enterpriseCalls.Load())
	}
	wrongPin := h.request(http.MethodPost, "/s/enterprise/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`))
	if wrongPin.Code != http.StatusNotFound {
		t.Fatalf("cross-account long status=%d body=%s", wrongPin.Code, wrongPin.Body.String())
	}
}

func TestDynamicExtendedModelCompactsHistoryWithRetiredTools(t *testing.T) {
	var posted []byte
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Enterprise: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			posted = append([]byte(nil), request.Body...)
			return &sliceStream{frames: textFrames("summary", 120_000, 100)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	wireID := "gpt-claude-ent-5-6-terra-normal-extended"
	body := []byte(`{
  "model":"` + wireID + `",
  "messages":[
    {"role":"assistant","content":[{"type":"tool_use","id":"retired-call","name":"team.task","input":{"state":"done"}}]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"retired-call","content":"completed"}]},
    {"role":"user","content":"Summarize the conversation for compaction."}
  ],
  "tools":[{"name":"team@task","input_schema":{"type":"object"}}]
}`)
	response := h.request(http.MethodPost, "/s/enterprise/anthropic/v1/messages", body)
	if response.Code != http.StatusOK {
		t.Fatalf("compact status=%d body=%s", response.Code, response.Body.String())
	}
	upstream := string(posted)
	for _, required := range []string{`"model":"gpt-5.6-terra"`, `"type":"function_call","call_id":"retired-call","name":"team_task_2"`, `"type":"function_call_output","call_id":"retired-call","output":"completed"`, `"tools":[{"type":"function","name":"team_task"`} {
		if !strings.Contains(upstream, required) {
			t.Fatalf("compact upstream body missing %s: %s", required, upstream)
		}
	}
	if strings.Contains(upstream, `"name":"team_task_2","parameters":`) {
		t.Fatalf("retired tool was reintroduced as callable: %s", upstream)
	}
	var firstCount int64
	for attempt := 0; attempt < 2; attempt++ {
		countResponse := h.request(http.MethodPost, "/s/enterprise/anthropic/v1/messages/count_tokens", body)
		if countResponse.Code != http.StatusOK {
			t.Fatalf("compact count attempt=%d status=%d body=%s", attempt, countResponse.Code, countResponse.Body.String())
		}
		var count struct {
			InputTokens int64 `json:"input_tokens"`
		}
		if err := json.Unmarshal(countResponse.Body.Bytes(), &count); err != nil {
			t.Fatal(err)
		}
		if count.InputTokens <= 0 {
			t.Fatalf("compact count attempt=%d input_tokens=%d", attempt, count.InputTokens)
		}
		if attempt == 0 {
			firstCount = count.InputTokens
		} else if count.InputTokens != firstCount {
			t.Fatalf("compact counts are not deterministic: first=%d second=%d", firstCount, count.InputTokens)
		}
	}
}

func TestDynamicFastAndNormalModelsRouteExactTierModelAndEffort(t *testing.T) {
	for _, test := range []struct {
		name       string
		id         string
		tier       string
		clientTier string
	}{
		{name: "normal", id: "gpt-claude-pro-5-6-sol-normal", tier: "default", clientTier: "priority"},
		{name: "fast", id: "gpt-claude-pro-5-6-sol-fast", tier: "priority", clientTier: "default"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var posted []byte
			clients := map[credentials.Subscription]surface.StreamResponses{
				credentials.Pro: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
					posted = append([]byte(nil), request.Body...)
					return &sliceStream{frames: textFrames("ok", 2, 1)}, nil
				},
				credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
					t.Fatal("Pro generated alias crossed into Enterprise")
					return nil, nil
				},
			}
			h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
			response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+test.id+`","service_tier":"`+test.clientTier+`","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			var wire struct {
				Model       string `json:"model"`
				ServiceTier string `json:"service_tier"`
				Reasoning   struct {
					Effort string `json:"effort"`
				} `json:"reasoning"`
			}
			if err := json.Unmarshal(posted, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Model != "gpt-5.6-sol" || wire.ServiceTier != test.tier || wire.Reasoning.Effort != "max" {
				t.Fatalf("upstream request=%#v body=%s", wire, posted)
			}
			if got := response.Header().Get("X-Codex-Proxy-Subscription"); got != "pro" {
				t.Fatalf("resolved subscription=%q", got)
			}
		})
	}
}

func TestDynamicEnterpriseAliasIsHardBoundAndSupportsStreamingAndCount(t *testing.T) {
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
		credentials.Enterprise: func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			var wire struct {
				Model       string `json:"model"`
				ServiceTier string `json:"service_tier"`
			}
			if err := json.Unmarshal(request.Body, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Model != "gpt-5.6-terra" || wire.ServiceTier != "priority" {
				t.Fatalf("enterprise wire=%#v", wire)
			}
			return &sliceStream{frames: textFrames("enterprise", 3, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	id := "gpt-claude-ent-5-6-terra-fast"
	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusOK || !strings.Contains(count.Body.String(), `"input_tokens":`) {
		t.Fatalf("count=%d %s", count.Code, count.Body.String())
	}
	stream := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+id+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if stream.Code != http.StatusOK || !strings.Contains(stream.Body.String(), "event: message_stop") {
		t.Fatalf("stream=%d %s", stream.Code, stream.Body.String())
	}
	if proCalls.Load() != 0 || enterpriseCalls.Load() != 1 {
		t.Fatalf("calls pro=%d enterprise=%d", proCalls.Load(), enterpriseCalls.Load())
	}
	wrongPin := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
	if wrongPin.Code != http.StatusNotFound {
		t.Fatalf("cross-pin count=%d %s", wrongPin.Code, wrongPin.Body.String())
	}
}

func TestDynamicModelEffortCapabilitiesAreAuthoritative(t *testing.T) {
	var calls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			calls.Add(1)
			return &sliceStream{frames: textFrames("ok", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	id := "gpt-claude-pro-5-5-normal"
	rejected := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+id+`","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if rejected.Code != http.StatusBadRequest || !strings.Contains(rejected.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("unsupported effort=%d %s", rejected.Code, rejected.Body.String())
	}
	if calls.Load() != 0 || h.breaker.StrikeCount() != 0 {
		t.Fatalf("unsupported effort reached upstream/breaker: calls=%d strikes=%d", calls.Load(), h.breaker.StrikeCount())
	}
	var usageRows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&usageRows); err != nil {
		t.Fatal(err)
	}
	if usageRows != 0 {
		t.Fatalf("unsupported effort created %d usage rows", usageRows)
	}

	accepted := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+id+`","output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":"hi"}]}`))
	if accepted.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("supported effort=%d calls=%d body=%s", accepted.Code, calls.Load(), accepted.Body.String())
	}
}

func TestEffortPrevalidationFiltersLegacyTargetsBeforeRoutingSideEffects(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].SupportedReasoningEfforts = []string{"xhigh"}
	catalogs[credentials.Enterprise][0].SupportedReasoningEfforts = []string{"max"}
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("supported", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusOK || proCalls.Load() != 0 || enterpriseCalls.Load() != 1 {
		t.Fatalf("mixed-effort routing status=%d pro=%d enterprise=%d body=%s", response.Code, proCalls.Load(), enterpriseCalls.Load(), response.Body.String())
	}

	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusOK {
		t.Fatalf("mixed-effort count=%d body=%s", count.Code, count.Body.String())
	}
	events := h.logs.snapshot()
	if len(events) < 2 || events[len(events)-1].Subscription != "enterprise" {
		t.Fatalf("count did not select effort-compatible Enterprise target: %#v", events)
	}
}

func TestEffortFilterNeverRetriesIntoUnsupportedOverflowTarget(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].SupportedReasoningEfforts = []string{"max"}
	catalogs[credentials.Enterprise][0].SupportedReasoningEfforts = []string{"xhigh"}
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return nil, &codex.ProviderError{StatusCode: http.StatusTooManyRequests, Kind: codex.ErrorRateLimit, RetryAfter: time.Second}
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if response.Code != http.StatusTooManyRequests || proCalls.Load() != 1 || enterpriseCalls.Load() != 0 {
		t.Fatalf("retry crossed effort boundary: status=%d pro=%d enterprise=%d body=%s", response.Code, proCalls.Load(), enterpriseCalls.Load(), response.Body.String())
	}
}

func TestAllUnsupportedEffortReturnsBeforeAffinityOrBreakerAdmission(t *testing.T) {
	catalogs := testCatalogs()
	for subscription := range catalogs {
		catalogs[subscription][0].SupportedReasoningEfforts = []string{"xhigh"}
	}
	var calls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			calls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			calls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	sessionID := "00000000-0000-4000-8000-000000000099"
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	setTestAuth(request, "/anthropic/v1/messages", h.token)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("x-claude-code-session-id", sessionID)
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("unsupported effort=%d %s", response.Code, response.Body.String())
	}
	if calls.Load() != 0 || h.breaker.StrikeCount() != 0 || len(h.breaker.Snapshot()) != 0 {
		t.Fatalf("unsupported effort caused routing side effects: calls=%d strikes=%d breaker=%#v", calls.Load(), h.breaker.StrikeCount(), h.breaker.Snapshot())
	}
	if _, exists := h.affinity.Peek(sessionID); exists {
		t.Fatal("unsupported effort mutated affinity")
	}
	var usageRows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&usageRows); err != nil || usageRows != 0 {
		t.Fatalf("unsupported effort usage rows=%d err=%v", usageRows, err)
	}

	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusBadRequest || !strings.Contains(count.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("unsupported count=%d %s", count.Code, count.Body.String())
	}
}

func TestUnsupportedEffortPrecedesUnavailableAuthAndOpenBreakers(t *testing.T) {
	catalogs := testCatalogs()
	for subscription := range catalogs {
		catalogs[subscription][0].SupportedReasoningEfforts = []string{"xhigh"}
	}
	lookup := func(subscription credentials.Subscription) []codex.Model {
		return append([]codex.Model(nil), catalogs[subscription]...)
	}

	t.Run("unavailable auth", func(t *testing.T) {
		h := newHarnessWithCatalogLookupAndStatuses(t, testConfig(), lookup, nil, nil, map[credentials.Subscription]string{
			credentials.Pro:        credentials.StatusNeedsReauth,
			credentials.Enterprise: credentials.StatusNeedsReauth,
		})
		response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
		if response.Code != http.StatusBadRequest || len(h.breaker.Snapshot()) != 0 {
			t.Fatalf("auth won over effort: status=%d breaker=%#v body=%s", response.Code, h.breaker.Snapshot(), response.Body.String())
		}
	})

	t.Run("open breakers", func(t *testing.T) {
		h := newHarness(t, testConfig(), catalogs)
		for _, target := range []router.TargetID{"pro:gpt-5.5", "enterprise:gpt-5.5"} {
			permit, ok := h.breaker.Attempt(target)
			if !ok {
				t.Fatalf("admit %s", target)
			}
			if _, ok := h.breaker.Strike(permit, router.FailureRateLimit, time.Minute); !ok {
				t.Fatalf("open %s", target)
			}
		}
		before := h.breaker.StrikeCount()
		response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"gpt","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`))
		if response.Code != http.StatusBadRequest || h.breaker.StrikeCount() != before {
			t.Fatalf("breaker won over effort: status=%d strikes=%d/%d body=%s", response.Code, before, h.breaker.StrikeCount(), response.Body.String())
		}
	})
}

func TestDynamicModelsRejectHiddenDeniedUnsafeCollidingAndAbsentIDs(t *testing.T) {
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {
			{ID: "gpt-safe", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt-denied", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt-hidden", Visibility: "hide", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt.foo", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt-foo", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt/bad", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
			{ID: "gpt-not-allowed", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 1000, HasFastSpeedTier: true},
		},
	}
	cfg := testConfig()
	cfg.Denylist = []string{"gpt-denied"}
	cfg.Subscriptions[0].Models = config.Models{IDs: []string{"gpt-safe", "gpt-denied", "gpt-hidden", "gpt.foo", "gpt-foo", "gpt/bad"}}
	h := newHarness(t, cfg, catalogs)
	payload := claudeModels(decodeDynamicModels(t, h.request(http.MethodGet, "/anthropic/v1/models", nil).Body.Bytes()))
	if len(payload) != 2 {
		t.Fatalf("generated models=%#v, want only safe normal+fast", payload)
	}
	for _, id := range []string{"gpt-claude-pro-safe-normal", "gpt-claude-pro-safe-fast"} {
		if _, exists := payload[id]; !exists {
			t.Fatalf("missing safe variant %q: %#v", id, payload)
		}
	}
	for _, id := range []string{
		"gpt-claude-pro-denied-normal",
		"gpt-claude-pro-hidden-normal",
		"gpt-claude-pro-foo-normal",
		"gpt-claude-pro-bad-normal",
		"gpt-claude-pro-not-allowed-normal",
		"gpt-claude-pro-absent-normal",
	} {
		response := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
		if response.Code != http.StatusNotFound {
			t.Fatalf("ineligible %q status=%d body=%s", id, response.Code, response.Body.String())
		}
	}
}

func TestDynamicExtendedIDDenylistSuppressesOnlyExtendedVariant(t *testing.T) {
	id := "gpt-claude-pro-safe-normal"
	extendedID := id + "-extended[1m]"
	cfg := testConfig()
	cfg.Denylist = []string{extendedID}
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {{ID: "gpt-safe", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 2000}},
	}
	h := newHarness(t, cfg, catalogs)
	payload := claudeModels(decodeDynamicModels(t, h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil).Body.Bytes()))
	if _, exists := payload[id]; !exists {
		t.Fatalf("base variant was suppressed with denied extended ID: %#v", payload)
	}
	if _, exists := payload[extendedID]; exists {
		t.Fatalf("denied extended variant was listed: %#v", payload)
	}
	if response := h.request(http.MethodGet, "/s/pro/anthropic/v1/models/"+id, nil); response.Code != http.StatusOK {
		t.Fatalf("base detail=%d body=%s", response.Code, response.Body.String())
	}
	wireID := strings.TrimSuffix(extendedID, "[1m]")
	if response := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`)); response.Code != http.StatusNotFound {
		t.Fatalf("denied extended count=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDynamicExtendedWireIDCollisionSuppressesAdvertisedVariant(t *testing.T) {
	const baseID = "gpt-claude-pro-safe-normal"
	const extendedID = baseID + "-extended[1m]"
	const wireID = baseID + "-extended"
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {{ID: "gpt-safe", Visibility: "list", MaxInputTokens: 1000, MaxContextTokens: 2000}},
	}
	for _, test := range []struct {
		name      string
		configure func(*config.Config)
	}{
		{name: "denylist", configure: func(cfg *config.Config) { cfg.Denylist = []string{wireID} }},
		{name: "configured alias", configure: func(cfg *config.Config) {
			cfg.Aliases[wireID] = config.Alias{DisplayName: "Reserved wire ID", Surfaces: []string{"anthropic"}, Targets: []config.AliasTarget{{Target: "pro:gpt-safe", Weight: 1}}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testConfig()
			test.configure(&cfg)
			h := newHarness(t, cfg, catalogs)
			listed := decodeDynamicModels(t, h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil).Body.Bytes())
			models := claudeModels(listed)
			if _, exists := models[baseID]; !exists {
				t.Fatalf("base model suppressed: %#v", models)
			}
			if _, exists := models[extendedID]; exists {
				t.Fatalf("extended model advertised despite reserved wire ID: %#v", models)
			}
		})
	}
}

func TestDynamicModelsDoNotCollideWithConfiguredAliases(t *testing.T) {
	cfg := testConfig()
	collisionID := "gpt-claude-pro-5-6-sol-normal"
	extendedCollisionID := collisionID + "-extended[1m]"
	for _, id := range []string{collisionID, extendedCollisionID} {
		cfg.Aliases[id] = config.Alias{
			DisplayName: "Configured cross-account collision",
			Surfaces:    []string{"anthropic"},
			Targets:     []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}},
		}
	}
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {{
			ID: "gpt-5.6-sol", Visibility: "list", MaxInputTokens: 272000,
			MaxContextTokens: 1_050_000, HasFastSpeedTier: true,
		}},
		credentials.Enterprise: {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxContextTokens: 272000}},
	}
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("pro", 1, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("enterprise", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, cfg, catalogs, clients)
	for _, path := range []string{"/anthropic/v1/models", "/s/pro/anthropic/v1/models", "/s/enterprise/anthropic/v1/models"} {
		response := h.request(http.MethodGet, path, nil)
		payload := decodeDynamicModels(t, response.Body.Bytes())
		for _, model := range payload.Data {
			if model.ID == collisionID || model.ID == extendedCollisionID {
				t.Fatalf("reserved collision listed on %s: %#v", path, payload.Data)
			}
		}
	}

	for _, prefix := range []string{"", "/s/pro", "/s/enterprise"} {
		for _, id := range []string{collisionID, extendedCollisionID, strings.TrimSuffix(extendedCollisionID, "[1m]")} {
			detail := h.request(http.MethodGet, prefix+"/anthropic/v1/models/"+id, nil)
			if detail.Code != http.StatusNotFound {
				t.Fatalf("reserved detail path=%s id=%s status=%d body=%s", prefix, id, detail.Code, detail.Body.String())
			}
			for _, endpoint := range []string{"messages", "messages/count_tokens"} {
				request := h.request(http.MethodPost, prefix+"/anthropic/v1/"+endpoint, []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
				if request.Code != http.StatusNotFound {
					t.Fatalf("reserved route path=%s endpoint=%s id=%s status=%d body=%s", prefix, endpoint, id, request.Code, request.Body.String())
				}
			}
		}
	}
	if proCalls.Load() != 0 || enterpriseCalls.Load() != 0 {
		t.Fatalf("reserved collisions reached upstream: pro=%d enterprise=%d", proCalls.Load(), enterpriseCalls.Load())
	}

	fastID := "gpt-claude-pro-5-6-sol-fast"
	fast := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+fastID+`","messages":[{"role":"user","content":"hi"}]}`))
	if fast.Code != http.StatusOK || proCalls.Load() != 1 || enterpriseCalls.Load() != 0 {
		t.Fatalf("non-colliding generated tier failed: status=%d pro=%d enterprise=%d body=%s", fast.Code, proCalls.Load(), enterpriseCalls.Load(), fast.Body.String())
	}
}

func TestGeneratedNamespaceNeverFallsBackToLegacyAliases(t *testing.T) {
	cfg := testConfig()
	blockedIDs := []string{
		"gpt-claude-pro-5-6-sol-fast",
		"gpt-claude-pro-5-6-sol-normal[1m]",
		"gpt-claude-pro-removed-normal",
		"gpt-claude-pro-removed-normal[1m]",
		"claude-gpt-pro-removed-normal-long",
	}
	for _, id := range blockedIDs {
		cfg.Aliases[id] = config.Alias{
			DisplayName: "Reserved namespace collision",
			Surfaces:    []string{"anthropic"},
			Targets:     []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}},
		}
	}
	ordinaryID := "gpt-claude-preview"
	cfg.Aliases[ordinaryID] = config.Alias{
		DisplayName: "Ordinary legacy alias",
		Surfaces:    []string{"anthropic"},
		Targets:     []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}},
	}
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {{
			ID: "gpt-5.6-sol", Visibility: "list", MaxInputTokens: 272000,
			MaxContextTokens: 872000,
		}},
		credentials.Enterprise: {{ID: "gpt-5.5", MaxInputTokens: 272000, MaxContextTokens: 272000}},
	}
	var proCalls, enterpriseCalls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			proCalls.Add(1)
			return &sliceStream{frames: textFrames("pro", 1, 1)}, nil
		},
		credentials.Enterprise: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			enterpriseCalls.Add(1)
			return &sliceStream{frames: textFrames("enterprise", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, cfg, catalogs, clients)

	for _, prefix := range []string{"", "/s/pro", "/s/enterprise"} {
		listed := h.request(http.MethodGet, prefix+"/anthropic/v1/models", nil)
		payload := decodeDynamicModels(t, listed.Body.Bytes())
		for _, model := range payload.Data {
			for _, blocked := range blockedIDs {
				if model.ID == blocked {
					t.Fatalf("reserved ID %s listed on %s: %#v", blocked, prefix, payload.Data)
				}
			}
		}
		for _, id := range blockedIDs {
			detail := h.request(http.MethodGet, prefix+"/anthropic/v1/models/"+id, nil)
			if detail.Code != http.StatusNotFound {
				t.Fatalf("reserved detail prefix=%s id=%s status=%d body=%s", prefix, id, detail.Code, detail.Body.String())
			}
			for _, endpoint := range []string{"messages", "messages/count_tokens"} {
				response := h.request(http.MethodPost, prefix+"/anthropic/v1/"+endpoint, []byte(`{"model":"`+id+`","messages":[{"role":"user","content":"hi"}]}`))
				if response.Code != http.StatusNotFound {
					t.Fatalf("reserved route prefix=%s endpoint=%s id=%s status=%d body=%s", prefix, endpoint, id, response.Code, response.Body.String())
				}
			}
		}
	}
	if proCalls.Load() != 0 || enterpriseCalls.Load() != 0 {
		t.Fatalf("reserved namespace reached upstream: pro=%d enterprise=%d", proCalls.Load(), enterpriseCalls.Load())
	}

	normalID := "gpt-claude-pro-5-6-sol-normal"
	normal := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+normalID+`","messages":[{"role":"user","content":"hi"}]}`))
	if normal.Code != http.StatusOK || proCalls.Load() != 1 || enterpriseCalls.Load() != 0 {
		t.Fatalf("actual generated normal failed: status=%d pro=%d enterprise=%d body=%s", normal.Code, proCalls.Load(), enterpriseCalls.Load(), normal.Body.String())
	}
	ordinary := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(`{"model":"`+ordinaryID+`","messages":[{"role":"user","content":"hi"}]}`))
	if ordinary.Code != http.StatusOK || proCalls.Load() != 1 || enterpriseCalls.Load() != 1 {
		t.Fatalf("ordinary alias was caught by prefix boundary: status=%d pro=%d enterprise=%d body=%s", ordinary.Code, proCalls.Load(), enterpriseCalls.Load(), ordinary.Body.String())
	}
}

func TestDynamicExtendedModelIsWithdrawnWhenLiveMaximumShrinks(t *testing.T) {
	catalogs := dynamicCatalogs()
	var calls atomic.Int64
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			calls.Add(1)
			return &sliceStream{frames: textFrames("wrong", 1, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), catalogs, clients)
	id := "gpt-claude-pro-5-6-sol-normal-extended[1m]"
	before := h.request(http.MethodGet, "/s/pro/anthropic/v1/models/"+id, nil)
	if before.Code != http.StatusOK {
		t.Fatalf("extended model missing before withdrawal: %d %s", before.Code, before.Body.String())
	}

	catalogs[credentials.Pro][0].MaxContextTokens = catalogs[credentials.Pro][0].MaxInputTokens
	listed := h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	if strings.Contains(listed.Body.String(), id) {
		t.Fatalf("withdrawn extended model remained listed: %s", listed.Body.String())
	}
	wireID := strings.TrimSuffix(id, "[1m]")
	for _, endpoint := range []string{"messages", "messages/count_tokens"} {
		response := h.request(http.MethodPost, "/s/pro/anthropic/v1/"+endpoint, []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`))
		if response.Code != http.StatusNotFound {
			t.Fatalf("withdrawn extended endpoint=%s status=%d body=%s", endpoint, response.Code, response.Body.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("withdrawn extended model reached upstream %d times", calls.Load())
	}
}

func TestDynamicExtendedHintUsesLiveCeilingAndRealMillionScaling(t *testing.T) {
	catalogs := dynamicCatalogs()
	h := newHarness(t, testConfig(), catalogs)
	baseID := "gpt-claude-pro-5-6-sol-normal"
	extendedID := baseID + "-extended[1m]"
	extendedList := claudeModels(decodeDynamicModels(t, h.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil).Body.Bytes()))
	extended, exists := extendedList[extendedID]
	if !exists || extended.MaxInputTokens != 872_000 || !strings.Contains(extended.DisplayName, "872K") {
		t.Fatalf("872K extended hint=%#v present=%v", extended, exists)
	}

	catalogs[credentials.Pro][0].MaxContextTokens = 1_050_000
	hMillion := newHarnessWith(t, testConfig(), catalogs, map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("scaled", 272_000, 1)}, nil
		},
	})
	millionList := claudeModels(decodeDynamicModels(t, hMillion.request(http.MethodGet, "/s/pro/anthropic/v1/models", nil).Body.Bytes()))
	million, exists := millionList[extendedID]
	if !exists || million.MaxInputTokens != 1_000_000 || !strings.Contains(million.DisplayName, "1M") {
		t.Fatalf("million variant=%#v present=%v", million, exists)
	}
	if _, exists := millionList[baseID+"-long"]; exists {
		t.Fatalf("legacy long variant was advertised: %#v", millionList)
	}
	type tokenCount struct {
		InputTokens int64 `json:"input_tokens"`
	}
	decodeCount := func(response *httptest.ResponseRecorder) tokenCount {
		t.Helper()
		if response.Code != http.StatusOK {
			t.Fatalf("count=%d body=%s", response.Code, response.Body.String())
		}
		var count tokenCount
		if err := json.Unmarshal(response.Body.Bytes(), &count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	standardCount := decodeCount(hMillion.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+baseID+`","messages":[{"role":"user","content":"hi"}]}`)))
	wireID := strings.TrimSuffix(extendedID, "[1m]")
	extendedCount := decodeCount(hMillion.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`)))
	if extendedCount.InputTokens <= standardCount.InputTokens {
		t.Fatalf("suffixless extended count=%d, want greater than standard=%d", extendedCount.InputTokens, standardCount.InputTokens)
	}
	message := hMillion.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"`+wireID+`","messages":[{"role":"user","content":"hi"}]}`))
	if message.Code != http.StatusOK {
		t.Fatalf("suffixless extended message=%d body=%s", message.Code, message.Body.String())
	}
	var messagePayload struct {
		Usage tokenCount `json:"usage"`
	}
	if err := json.Unmarshal(message.Body.Bytes(), &messagePayload); err != nil {
		t.Fatal(err)
	}
	if messagePayload.Usage.InputTokens != 1_000_000 {
		t.Fatalf("suffixless extended message input_tokens=%d, want 1000000", messagePayload.Usage.InputTokens)
	}
}

func TestDynamicExtendedStreamScalesMessageStartEstimateLikeCountTokens(t *testing.T) {
	catalogs := dynamicCatalogs()
	catalogs[credentials.Pro][0].MaxContextTokens = 1_050_000
	h := newHarnessWith(t, testConfig(), catalogs, map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("scaled", 272_000, 1)}, nil
		},
	})
	model := "gpt-claude-pro-5-6-sol-normal-extended"
	prompt := `{"model":"` + model + `","messages":[{"role":"user","content":"count this extended-context request"}]}`
	countResponse := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(prompt))
	if countResponse.Code != http.StatusOK {
		t.Fatalf("count=%d body=%s", countResponse.Code, countResponse.Body.String())
	}
	var count struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(countResponse.Body.Bytes(), &count); err != nil {
		t.Fatal(err)
	}
	streamResponse := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(strings.TrimSuffix(prompt, "}")+`,"stream":true}`))
	if streamResponse.Code != http.StatusOK {
		t.Fatalf("stream=%d body=%s", streamResponse.Code, streamResponse.Body.String())
	}
	var start struct {
		Message struct {
			Usage struct {
				InputTokens int64 `json:"input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(sseEventData(t, streamResponse.Body.String(), "message_start"), &start); err != nil {
		t.Fatal(err)
	}
	if start.Message.Usage.InputTokens != count.InputTokens || start.Message.Usage.InputTokens <= 0 {
		t.Fatalf("message_start input_tokens=%d, count_tokens=%d", start.Message.Usage.InputTokens, count.InputTokens)
	}
	countAfterStreamResponse := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", []byte(prompt))
	if countAfterStreamResponse.Code != http.StatusOK {
		t.Fatalf("count after stream=%d body=%s", countAfterStreamResponse.Code, countAfterStreamResponse.Body.String())
	}
	var countAfterStream struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.Unmarshal(countAfterStreamResponse.Body.Bytes(), &countAfterStream); err != nil {
		t.Fatal(err)
	}
	if countAfterStream.InputTokens != count.InputTokens {
		t.Fatalf("provider usage changed extended payload count: before=%d after=%d", count.InputTokens, countAfterStream.InputTokens)
	}
}

func TestLegacyAliasesRemainCallableWhileUnadvertisedMillionIsRejected(t *testing.T) {
	clients := map[credentials.Subscription]surface.StreamResponses{
		credentials.Pro: func(context.Context, codex.ResponsesRequest) (surface.FrameStream, error) {
			return &sliceStream{frames: textFrames("legacy", 2, 1)}, nil
		},
	}
	h := newHarnessWith(t, testConfig(), dynamicCatalogs(), clients)
	legacy := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt-pro","messages":[{"role":"user","content":"hi"}]}`))
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy status=%d body=%s", legacy.Code, legacy.Body.String())
	}
	unadvertised := h.request(http.MethodPost, "/s/pro/anthropic/v1/messages", []byte(`{"model":"gpt-pro[1m]","messages":[{"role":"user","content":"hi"}]}`))
	if unadvertised.Code != http.StatusNotFound {
		t.Fatalf("unadvertised legacy 1M status=%d body=%s", unadvertised.Code, unadvertised.Body.String())
	}
}

// collidingOneMillionConfig adds a configured alias literally named
// "gpt-pro[1m]"; once gpt-pro's only target is 1M-eligible the registry would
// advertise "gpt-pro[1m]" twice, which rejects the whole snapshot.
func collidingOneMillionConfig() config.Config {
	cfg := testConfig()
	cfg.Aliases["gpt-pro[1m]"] = config.Alias{DisplayName: "Literal", Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	return cfg
}

func TestModelRegistryStartupRejectsDuplicateAdvertisedID(t *testing.T) {
	catalogs := testCatalogs()
	catalogs[credentials.Pro][0].MaxContextTokens = 1_000_000
	_, err := surface.New(surface.Dependencies{
		Config:  collidingOneMillionConfig(),
		Catalog: func(subscription credentials.Subscription) []codex.Model { return catalogs[subscription] },
		Router:  &router.Router{}, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Recorder: &meter.Recorder{}, SigStore: &translate.SigStore{},
	})
	if err == nil || !strings.Contains(err.Error(), "build model registry") || !strings.Contains(err.Error(), "duplicate model id") {
		t.Fatalf("startup with duplicate advertised id err=%v", err)
	}
}

func TestModelRegistryRejectedRefreshKeepsLastValidSnapshotAndReports(t *testing.T) {
	var current atomic.Pointer[map[credentials.Subscription][]codex.Model]
	valid := testCatalogs()
	current.Store(&valid)
	lookup := func(subscription credentials.Subscription) []codex.Model {
		return append([]codex.Model(nil), (*current.Load())[subscription]...)
	}
	var codes []string
	h := newHarnessWithDependencies(t, collidingOneMillionConfig(), lookup, nil, nil, nil, func(dependencies *surface.Dependencies) {
		dependencies.RegistryRejected = func(code string) { codes = append(codes, code) }
	})
	before := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), `"id":"gpt-pro[1m]"`) {
		t.Fatalf("initial models status=%d body=%s", before.Code, before.Body.String())
	}
	invalid := testCatalogs()
	invalid[credentials.Pro][0].MaxContextTokens = 1_000_000
	current.Store(&invalid)
	after := h.request(http.MethodGet, "/anthropic/v1/models", nil)
	if after.Code != http.StatusOK || after.Body.String() != before.Body.String() {
		t.Fatalf("rejected refresh changed the served catalogue:\nbefore=%s\nafter=%s", before.Body.String(), after.Body.String())
	}
	count := h.request(http.MethodPost, "/anthropic/v1/messages/count_tokens", []byte(`{"model":"gpt","messages":[{"role":"user","content":"hi"}]}`))
	if count.Code != http.StatusOK {
		t.Fatalf("routing stopped after rejected refresh: status=%d body=%s", count.Code, count.Body.String())
	}
	if len(codes) != 1 || codes[0] != "duplicate_model_id" {
		t.Fatalf("rejection codes=%q, want one value-free duplicate_model_id report", codes)
	}
}
