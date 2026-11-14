package modelregistry_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/modelregistry"
)

// gpt6ProCatalog is the shape of the Pro catalogue the Codex CLI received on
// 2026-11-14: IDs, windows, and capability flags only. The 6.1 models have a
// 500K standard window; every model's live ceiling is 872K.
func gpt6ProCatalog() map[credentials.Subscription][]codex.Model {
	visible := func(id string, input int) codex.Model {
		return codex.Model{
			ID: id, MaxInputTokens: input, MaxContextTokens: 872_000, SupportsImage: true, Visibility: "list",
			HasFastSpeedTier: true, HasPriorityServiceTier: true,
			SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh"},
		}
	}
	return map[credentials.Subscription][]codex.Model{credentials.Pro: {
		visible("gpt-6.1-sol", 500_000),
		visible("gpt-6-astra", 272_000),
		visible("gpt-6.1-terra", 500_000),
		visible("gpt-6-sol", 272_000),
		{ID: "gpt-reserve", MaxInputTokens: 272_000, MaxContextTokens: 872_000, Visibility: "hide", HasFastSpeedTier: true},
		visible("gpt-6-luna", 272_000),
		visible("gpt-5.6-sol", 272_000),
		{ID: "codex-auto-review", MaxInputTokens: 272_000, MaxContextTokens: 872_000, Visibility: "hide", HasFastSpeedTier: true},
	}}
}

func gpt6Config() config.Config {
	return config.Config{
		ModelNamespaceSeparator: ":",
		Subscriptions:           []config.Subscription{{Name: "pro", Type: "chatgpt_codex", Models: config.Models{Auto: true}}},
	}
}

// TestGPT6FamilyIsAdvertisedFromTheLiveCatalogue proves a new model family
// needs no code or config: every visible catalogue entry becomes normal, fast,
// and extended variants, and hidden entries never do.
func TestGPT6FamilyIsAdvertisedFromTheLiveCatalogue(t *testing.T) {
	snapshot := newRegistry(t, gpt6Config(), gpt6ProCatalog()).Snapshot()
	defer snapshot.Release()

	var want []string
	for _, stem := range []string{"5-6-sol", "6-1-sol", "6-1-terra", "6-astra", "6-luna", "6-sol"} {
		for _, tier := range []string{"normal", "fast"} {
			want = append(want, "gpt-claude-pro-"+stem+"-"+tier, "gpt-claude-pro-"+stem+"-"+tier+"-extended[1m]")
		}
	}
	sort.Strings(want)
	got := rangeIDs(snapshot, pinOf(credentials.Pro))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("advertised ids:\n got %q\nwant %q", got, want)
	}
	for _, id := range got {
		if strings.Contains(id, "reserve") || strings.Contains(id, "auto-review") {
			t.Fatalf("hidden catalogue entry advertised: %s", id)
		}
	}
}

func TestGPT6AliasesRouteToTheirCatalogueModel(t *testing.T) {
	snapshot := newRegistry(t, gpt6Config(), gpt6ProCatalog()).Snapshot()
	defer snapshot.Release()
	pro := pinOf(credentials.Pro)
	for _, test := range []struct {
		requested string
		model     string
		tier      canonical.ServiceTier
	}{
		{"gpt-claude-pro-6-1-sol-normal", "gpt-6.1-sol", canonical.ServiceTierDefault},
		{"gpt-claude-pro-6-1-sol-fast", "gpt-6.1-sol", canonical.ServiceTierPriority},
		{"gpt-claude-pro-6-astra-normal", "gpt-6-astra", canonical.ServiceTierDefault},
		{"gpt-claude-pro-6-1-terra-fast-extended[1m]", "gpt-6.1-terra", canonical.ServiceTierPriority},
		{"gpt-claude-pro-6-luna-normal-extended[1m]", "gpt-6-luna", canonical.ServiceTierDefault},
		// Claude Code strips [1m] before it sends a Messages request.
		{"gpt-claude-pro-6-sol-normal-extended", "gpt-6-sol", canonical.ServiceTierDefault},
	} {
		selection, ok := snapshot.Resolve(test.requested, pro)
		if !ok || !selection.Valid() {
			t.Fatalf("%s did not resolve", test.requested)
		}
		wantTargets := []modelregistry.Target{{Subscription: credentials.Pro, ModelID: test.model, Weight: 1}}
		if !reflect.DeepEqual(selection.Targets, wantTargets) || selection.ServiceTier != test.tier {
			t.Fatalf("%s: targets=%#v tier=%q, want %#v tier=%q", test.requested, selection.Targets, selection.ServiceTier, wantTargets, test.tier)
		}
		// The window is below 1M, so no variant claims the 1M client profile.
		if selection.OneMillion {
			t.Fatalf("%s claims the 1M profile with an 872K ceiling", test.requested)
		}
	}
	for _, hidden := range []string{"gpt-claude-pro-reserve-normal", "gpt-claude-pro-codex-auto-review-normal"} {
		if _, ok := snapshot.Resolve(hidden, pro); ok {
			t.Fatalf("%s resolved but the catalogue entry is hidden", hidden)
		}
	}
}

// TestGPT6WindowsFollowTheCatalogueNotThe56Defaults: the 6.1 models advertise
// a 500K standard window and 872K extended, the others 272K and 872K.
func TestGPT6WindowsFollowTheCatalogueNotThe56Defaults(t *testing.T) {
	snapshot := newRegistry(t, gpt6Config(), gpt6ProCatalog()).Snapshot()
	defer snapshot.Release()
	type record struct {
		DisplayName    string `json:"display_name"`
		Description    string `json:"description"`
		MaxInputTokens int    `json:"max_input_tokens"`
	}
	decode := func(id string) record {
		view, ok := snapshot.Detail(id, pinOf(credentials.Pro))
		if !ok {
			t.Fatalf("%s detail missing", id)
		}
		var value record
		if err := json.Unmarshal([]byte(encoded(t, view)), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, test := range []struct {
		id      string
		name    string
		window  int
		autoCmp bool
	}{
		{"gpt-claude-pro-6-1-sol-normal", "GPT Pro 6.1 Sol · Normal · 500K", 500_000, false},
		{"gpt-claude-pro-6-1-terra-fast", "GPT Pro 6.1 Terra · Fast · 500K", 500_000, false},
		{"gpt-claude-pro-6-astra-normal", "GPT Pro 6 Astra · Normal · 272K", 272_000, false},
		{"gpt-claude-pro-6-luna-fast", "GPT Pro 6 Luna · Fast · 272K", 272_000, false},
		{"gpt-claude-pro-6-1-sol-normal-extended[1m]", "GPT Pro 6.1 Sol · Normal · Extended · 872K", 872_000, true},
		{"gpt-claude-pro-6-astra-normal-extended[1m]", "GPT Pro 6 Astra · Normal · Extended · 872K", 872_000, true},
	} {
		got := decode(test.id)
		if got.DisplayName != test.name || got.MaxInputTokens != test.window {
			t.Fatalf("%s: name=%q window=%d, want %q %d", test.id, got.DisplayName, got.MaxInputTokens, test.name, test.window)
		}
		if test.autoCmp && !strings.Contains(got.Description, "/autocompact") {
			t.Fatalf("%s extended description lacks /autocompact guidance: %q", test.id, got.Description)
		}
	}
}
