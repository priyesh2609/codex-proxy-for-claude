package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/oauth"
)

func TestParseExactCatalogFixtures(t *testing.T) {
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		t.Run(string(subscription), func(t *testing.T) {
			path := filepath.Join("..", "..", "fixtures", "codex", string(subscription), "model-catalog.http.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fixture struct {
				Body string `json:"body_json"`
			}
			if err := json.Unmarshal(raw, &fixture); err != nil {
				t.Fatal(err)
			}
			models, err := ParseCatalog(strings.NewReader(fixture.Body))
			if err != nil {
				t.Fatal(err)
			}
			if len(models) != 6 || models[0].ID != "gpt-reserve" || models[0].MaxInputTokens != 272000 || models[0].MaxContextTokens != 872000 || models[0].MaxOutputTokens != 0 || !models[0].UseResponsesLite || models[4].UseResponsesLite || !models[0].SupportsImage {
				t.Fatalf("parsed models = %#v", models)
			}
			if subscription == credentials.Pro && models[4].DefaultReasoningLevel != "medium" {
				t.Fatalf("Pro default metadata = %#v", models[4])
			}
			if subscription == credentials.Enterprise && models[4].DefaultReasoningLevel != "xhigh" {
				t.Fatalf("Enterprise default metadata = %#v", models[4])
			}
			for _, model := range models {
				if model.MaxContextTokens >= 1_000_000 {
					t.Fatalf("catalog incorrectly exposes 1m eligibility: %#v", model)
				}
			}
		})
	}
}

func TestParseCatalogRejectsInvalidAndDuplicateModels(t *testing.T) {
	for name, body := range map[string]string{
		"blank id":       `{"models":[{"slug":"","context_window":1,"max_context_window":1}]}`,
		"duplicate id":   `{"models":[{"slug":"same","context_window":1,"max_context_window":1},{"slug":"same","context_window":1,"max_context_window":1}]}`,
		"negative input": `{"models":[{"slug":"m","context_window":-1,"max_context_window":1}]}`,
		"negative max":   `{"models":[{"slug":"m","context_window":1,"max_context_window":-1}]}`,
		"invalid json":   `{"models":`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseCatalog(strings.NewReader(body)); err == nil {
				t.Fatal("invalid catalog was accepted")
			}
		})
	}
}

func TestParseCatalogPersistsOnlyAdvertisedImageCapability(t *testing.T) {
	models, err := ParseCatalog(strings.NewReader(`{"models":[
  {"slug":"text-only","context_window":10,"max_context_window":20,"input_modalities":["text"]},
  {"slug":"vision","context_window":10,"max_context_window":20,"input_modalities":["text","image"]}
]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].SupportsImage || !models[1].SupportsImage {
		t.Fatalf("image capabilities = %#v", models)
	}
}

func TestParseCatalogRetainsLiveCapabilities(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "fixtures", "codex", "enterprise", "model-catalog.http.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Body string `json:"body_json"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	models, err := ParseCatalog(strings.NewReader(fixture.Body))
	if err != nil {
		t.Fatal(err)
	}
	var sol Model
	for _, model := range models {
		if model.ID == "gpt-5.6-sol" {
			sol = model
			break
		}
	}
	if sol.ID == "" {
		t.Fatal("gpt-5.6-sol missing from sanitized catalog fixture")
	}
	if sol.DisplayName != "GPT-5.6-Sol" || sol.Description != "Reliable agentic workhorse for everyday tasks." || sol.Visibility != "list" ||
		!reflect.DeepEqual(sol.SupportedReasoningEfforts, []string{"low", "medium", "high", "xhigh", "max", "ultra"}) ||
		sol.DefaultServiceTier != "priority" || !sol.HasPriorityServiceTier || !sol.HasFastSpeedTier || sol.SupportsExperimentalContext {
		t.Fatalf("live capabilities = %#v", sol)
	}
}

func TestParseCatalogRejectsMalformedSupportedReasoningEfforts(t *testing.T) {
	for name, body := range map[string]string{
		"blank":   `{"models":[{"slug":"m","context_window":1,"max_context_window":1,"supported_reasoning_levels":[{"effort":" "}]}]}`,
		"unknown": `{"models":[{"slug":"m","context_window":1,"max_context_window":1,"supported_reasoning_levels":[{"effort":"impossible"}]}]}`,
	} {
		t.Run("rejects "+name+" reasoning effort", func(t *testing.T) {
			if _, err := ParseCatalog(strings.NewReader(body)); err == nil {
				t.Fatalf("%s supported reasoning effort was accepted", name)
			}
		})
	}
}

func TestParseCatalogDeduplicatesSupportedReasoningEffortsInFirstSeenOrder(t *testing.T) {
	models, err := ParseCatalog(strings.NewReader(`{"models":[{"slug":"m","context_window":1,"max_context_window":1,"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"low"},{"effort":"xhigh"},{"effort":"high"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := models[0].SupportedReasoningEfforts, []string{"low", "high", "xhigh"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("supported reasoning efforts = %#v, want %#v", got, want)
	}
}

func TestCatalogReloadPreservesLiveCapabilitiesPerSubscription(t *testing.T) {
	database, _, _ := testManager(t)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	pro := Model{
		ID:                          "shared-id",
		DisplayName:                 "Pro model",
		Description:                 "Pro capability metadata.",
		Visibility:                  "list",
		SupportedReasoningEfforts:   []string{"low", "high", "low"},
		DefaultServiceTier:          "priority",
		HasPriorityServiceTier:      true,
		SupportsExperimentalContext: true,
	}
	enterprise := Model{
		ID:                        "shared-id",
		DisplayName:               "Enterprise model",
		Description:               "Enterprise capability metadata.",
		Visibility:                "hide",
		SupportedReasoningEfforts: []string{"medium", "xhigh", "ultra"},
		HasFastSpeedTier:          true,
	}
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{pro}, now); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Enterprise, []Model{enterprise}, now); err != nil {
		t.Fatal(err)
	}
	pro.SupportedReasoningEfforts = []string{"low", "high"}
	reloaded, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Models(credentials.Pro); !reflect.DeepEqual(got, []Model{pro}) {
		t.Fatalf("reloaded Pro capabilities = %#v, want %#v", got, []Model{pro})
	}
	if got := reloaded.Models(credentials.Enterprise); !reflect.DeepEqual(got, []Model{enterprise}) {
		t.Fatalf("reloaded Enterprise capabilities = %#v, want %#v", got, []Model{enterprise})
	}
}

func TestCatalogReplaceIsIsolatedPersistentAndDefensive(t *testing.T) {
	database, _, _ := testManager(t)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "pro-only", MaxInputTokens: 10, MaxContextTokens: 20, DefaultReasoningLevel: "low"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Enterprise, []Model{{ID: "ent-only", MaxInputTokens: 30, MaxContextTokens: 40, DefaultReasoningLevel: "xhigh", UseResponsesLite: true, SupportsImage: true}}, now); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "pro-new", MaxInputTokens: 50, MaxContextTokens: 60}}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := catalog.Models(credentials.Enterprise); len(got) != 1 || got[0].ID != "ent-only" || got[0].DefaultReasoningLevel != "xhigh" {
		t.Fatalf("Enterprise catalog changed with Pro replace: %#v", got)
	}
	pro := catalog.Models(credentials.Pro)
	pro[0].ID = "mutated"
	if got := catalog.Models(credentials.Pro); len(got) != 1 || got[0].ID != "pro-new" {
		t.Fatalf("catalog returned borrowed storage: %#v", got)
	}
	reloaded, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Models(credentials.Enterprise); len(got) != 1 || got[0].ID != "ent-only" || !got[0].UseResponsesLite || !got[0].SupportsImage {
		t.Fatalf("Enterprise catalog was not persisted independently: %#v", got)
	}
	if got := reloaded.Models(credentials.Subscription("missing")); got != nil {
		t.Fatalf("unknown catalog borrowed sibling data: %#v", got)
	}
}

func TestRefreshCatalogUsesCapturedHeadersBoundsAndSubscriptionMetadata(t *testing.T) {
	database, manager, secrets := testManager(t, credentials.Enterprise)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	var seen http.Header
	upstream := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		seen = request.Header.Clone()
		if request.Method != http.MethodGet || request.URL.String() != CatalogURL {
			t.Fatalf("catalog request = %s %s", request.Method, request.URL)
		}
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"models":[{"slug":"enterprise-only","context_window":10,"max_context_window":20}]}`))), nil
	})}
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	client, err := NewClient(credentials.Enterprise, refresher, ClientOptions{HTTPClient: upstream, Catalog: catalog, SessionID: func() string { return "catalog-session" }})
	if err != nil {
		t.Fatal(err)
	}
	models, err := client.RefreshCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "enterprise-only" {
		t.Fatalf("catalog = %#v", models)
	}
	if seen.Get("Authorization") != "Bearer "+secrets[credentials.Enterprise].access || seen.Get("chatgpt-account-id") != secrets[credentials.Enterprise].account {
		t.Fatal("catalog did not use Enterprise identity")
	}
	if seen.Get("session-id") != "catalog-session" || seen.Get("thread-id") != "catalog-session" || seen.Get("Content-Type") != "" {
		t.Fatalf("catalog headers = %#v", seen)
	}

	oversized := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(strings.Repeat("x", MaxCatalogBytes+1)))), nil
	})}
	boundedClient, err := NewClient(credentials.Enterprise, refresher, ClientOptions{HTTPClient: oversized, Catalog: catalog})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := boundedClient.RefreshCatalog(context.Background()); err == nil {
		t.Fatal("oversized catalog response was accepted")
	}
	if got := catalog.Models(credentials.Enterprise); len(got) != 1 || got[0].ID != "enterprise-only" {
		t.Fatalf("failed refresh destroyed last good catalog: %#v", got)
	}
}

func TestCatalogHeadersMatchBothCapturedSubscriptionsWithoutIdentityLeak(t *testing.T) {
	_, manager, secrets := testManager(t, credentials.Pro, credentials.Enterprise)
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refresh not expected")
	})}, "https://oauth.test/token")
	seen := make(map[credentials.Subscription]http.Header)
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		subscription := subscription
		client, err := NewClient(subscription, refresher, ClientOptions{
			HTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				seen[subscription] = request.Header.Clone()
				return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"models":[]}`))), nil
			})},
			SessionID: func() string { return "catalog-" + string(subscription) },
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.RefreshCatalog(context.Background()); err != nil {
			t.Fatal(err)
		}
		fixturePath := filepath.Join("..", "..", "fixtures", "codex", string(subscription), "model-catalog.http.json")
		raw, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Fatal(err)
		}
		var fixture struct {
			Request struct {
				Headers map[string]string `json:"headers"`
			} `json:"request"`
		}
		if err := json.Unmarshal(raw, &fixture); err != nil {
			t.Fatal(err)
		}
		var gotNames, wantNames []string
		for name := range seen[subscription] {
			gotNames = append(gotNames, name)
		}
		for name := range fixture.Request.Headers {
			wantNames = append(wantNames, http.CanonicalHeaderKey(name))
		}
		sort.Strings(gotNames)
		sort.Strings(wantNames)
		if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
			t.Fatalf("%s catalog header names=%v want captured=%v", subscription, gotNames, wantNames)
		}
	}
	if strings.Contains(headerText(seen[credentials.Pro]), secrets[credentials.Enterprise].access) ||
		strings.Contains(headerText(seen[credentials.Pro]), secrets[credentials.Enterprise].account) ||
		strings.Contains(headerText(seen[credentials.Enterprise]), secrets[credentials.Pro].access) ||
		strings.Contains(headerText(seen[credentials.Enterprise]), secrets[credentials.Pro].account) {
		t.Fatal("catalog request contained sibling identity")
	}
}

func TestCatalogClosedDatabaseFailsWithoutChangingMemory(t *testing.T) {
	database, _, _ := testManager(t)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	err = catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "m"}}, time.Now())
	if err == nil {
		t.Fatal("closed database replacement succeeded")
	}
	if got := catalog.Models(credentials.Pro); got != nil {
		t.Fatalf("failed persistence changed in-memory catalog: %#v", got)
	}
}

func TestCatalogPublishesConsistentVersionedPairsToSubscribers(t *testing.T) {
	database, _, _ := testManager(t)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if initial := catalog.Publication(); initial.Version != 0 || len(initial.Models) != 0 {
		t.Fatalf("initial publication=%#v", initial)
	}
	var received []CatalogPublication
	stop := catalog.Subscribe(func(publication CatalogPublication) { received = append(received, publication) })
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "pro-a", SupportedReasoningEfforts: []string{"low"}}}, now); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Enterprise, []Model{{ID: "ent-a"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "pro-a"}, {ID: "pro-a"}}, now); err == nil {
		t.Fatal("duplicate replacement accepted")
	}
	if len(received) != 2 || received[0].Version != 1 || received[1].Version != 2 {
		t.Fatalf("publications=%#v", received)
	}
	if got := received[0].Models; len(got[credentials.Pro]) != 1 || got[credentials.Enterprise] != nil {
		t.Fatalf("first publication=%#v", got)
	}
	if got := received[1].Models; got[credentials.Pro][0].ID != "pro-a" || got[credentials.Enterprise][0].ID != "ent-a" {
		t.Fatalf("second publication is not the consistent pair: %#v", got)
	}
	received[1].Models[credentials.Pro][0].SupportedReasoningEfforts[0] = "ultra"
	if got := catalog.Publication(); got.Version != 2 || got.Models[credentials.Pro][0].SupportedReasoningEfforts[0] != "low" {
		t.Fatalf("publication borrowed catalogue storage: %#v", got)
	}
	stop()
	if err := catalog.Replace(context.Background(), credentials.Enterprise, nil, now); err != nil {
		t.Fatal(err)
	}
	if len(received) != 2 || catalog.Publication().Version != 3 {
		t.Fatalf("unsubscribed callback still invoked or version not advanced: %d", len(received))
	}
}

func TestCatalogFailedReplaceDoesNotPublish(t *testing.T) {
	database, _, _ := testManager(t)
	catalog, err := NewCatalog(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	catalog.Subscribe(func(CatalogPublication) { calls++ })
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Replace(context.Background(), credentials.Pro, []Model{{ID: "m"}}, time.Now()); err == nil {
		t.Fatal("closed database replacement succeeded")
	}
	if calls != 0 || catalog.Publication().Version != 0 {
		t.Fatalf("failed replacement published: calls=%d", calls)
	}
}
