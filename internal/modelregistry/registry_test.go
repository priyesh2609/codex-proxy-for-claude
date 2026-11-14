package modelregistry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/modelregistry"
)

func pinOf(subscription credentials.Subscription) *credentials.Subscription { return &subscription }

func testConfig() config.Config {
	return config.Config{
		ModelNamespaceSeparator: ":",
		Subscriptions: []config.Subscription{
			{Name: "pro", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
			{Name: "enterprise", Type: "chatgpt_codex", Models: config.Models{Auto: true}},
		},
		Aliases: map[string]config.Alias{
			"gpt":     {DisplayName: "GPT overflow", Surfaces: []string{"anthropic"}, Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}, {Target: "enterprise:gpt-5.5", Weight: 0}}},
			"gpt-pro": {DisplayName: "GPT Pro", Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}},
			"zeta":    {Targets: []config.AliasTarget{{Target: "enterprise:gpt-5.5", Weight: 1}}},
		},
	}
}

func testCatalogs() map[credentials.Subscription][]codex.Model {
	return map[credentials.Subscription][]codex.Model{
		credentials.Pro: {{
			ID: "gpt-5.5", MaxInputTokens: 272_000, MaxContextTokens: 1_000_000, SupportsImage: true,
			Visibility: "list", HasFastSpeedTier: true, Description: "Frontier   model",
			SupportedReasoningEfforts: []string{"low", "high"}, UseResponsesLite: true,
		}},
		credentials.Enterprise: {{
			ID: "gpt-5.5", MaxInputTokens: 272_000, MaxOutputTokens: 8192, MaxContextTokens: 400_000, Visibility: "list",
		}},
	}
}

func newRegistry(t *testing.T, cfg config.Config, catalogs map[credentials.Subscription][]codex.Model) *modelregistry.CatalogRegistry {
	t.Helper()
	registry, err := modelregistry.NewConfiguredRegistry(cfg, modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Publish(catalogs); err != nil {
		t.Fatal(err)
	}
	return registry
}

func rangeIDs(snapshot modelregistry.Snapshot, pin *credentials.Subscription) []string {
	var ids []string
	snapshot.Range(pin, func(view modelregistry.ModelView) bool {
		ids = append(ids, view.ID())
		return true
	})
	return ids
}

func encoded(t *testing.T, view modelregistry.ModelView) string {
	t.Helper()
	var buffer bytes.Buffer
	if err := view.WriteJSON(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}

func TestRangeYieldsExactSortedIDsPerPin(t *testing.T) {
	snapshot := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer snapshot.Release()
	want := map[string][]string{
		"unpinned": {
			"gpt",
			"gpt-claude-ent-5-5-normal", "gpt-claude-ent-5-5-normal-extended[1m]",
			"gpt-claude-pro-5-5-fast", "gpt-claude-pro-5-5-fast-extended[1m]",
			"gpt-claude-pro-5-5-normal", "gpt-claude-pro-5-5-normal-extended[1m]",
			"gpt-pro", "gpt-pro[1m]", "zeta",
		},
		"pro": {
			"gpt",
			"gpt-claude-pro-5-5-fast", "gpt-claude-pro-5-5-fast-extended[1m]",
			"gpt-claude-pro-5-5-normal", "gpt-claude-pro-5-5-normal-extended[1m]",
			"gpt-pro", "gpt-pro[1m]", "gpt[1m]",
		},
		"enterprise": {
			"gpt", "gpt-claude-ent-5-5-normal", "gpt-claude-ent-5-5-normal-extended[1m]", "zeta",
		},
	}
	pins := map[string]*credentials.Subscription{"unpinned": nil, "pro": pinOf(credentials.Pro), "enterprise": pinOf(credentials.Enterprise)}
	for name, pin := range pins {
		got := rangeIDs(snapshot, pin)
		if !reflect.DeepEqual(got, want[name]) {
			t.Fatalf("%s ids=%q want %q", name, got, want[name])
		}
		if !sort.StringsAreSorted(got) {
			t.Fatalf("%s ids not in raw byte order: %q", name, got)
		}
	}
	count := 0
	snapshot.Range(nil, func(modelregistry.ModelView) bool { count++; return count < 2 })
	if count != 2 {
		t.Fatalf("range ignored early stop: %d", count)
	}
}

func TestSnapshotPreEncodesExactMetadataRecords(t *testing.T) {
	snapshot := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer snapshot.Release()
	view, ok := snapshot.Detail("gpt-pro", nil)
	if !ok {
		t.Fatal("gpt-pro detail missing")
	}
	const want = `{"type":"model","id":"gpt-pro","display_name":"GPT Pro","created_at":"2026-09-17T00:00:00Z","max_input_tokens":272000,"max_tokens":16384,"capabilities":{"batch":false,"citations":false,"image_input":true,"context_management":{"clear_thinking_20251015":false,"clear_tool_uses_20250919":false}}}`
	if got := encoded(t, view); got != want {
		t.Fatalf("record=%s\nwant  %s", got, want)
	}
	oneMillion, ok := snapshot.Detail("gpt-pro[1m]", nil)
	if !ok || !strings.Contains(encoded(t, oneMillion), `"display_name":"GPT Pro [1m]"`) || !strings.Contains(encoded(t, oneMillion), `"max_input_tokens":1000000`) {
		t.Fatalf("gpt-pro[1m] record wrong: %v", ok)
	}
	zeta, _ := snapshot.Detail("zeta", nil)
	if !strings.Contains(encoded(t, zeta), `"display_name":"zeta"`) || !strings.Contains(encoded(t, zeta), `"max_tokens":8192`) || !strings.Contains(encoded(t, zeta), `"image_input":false`) {
		t.Fatalf("zeta record=%s", encoded(t, zeta))
	}

	type record struct {
		DisplayName    string `json:"display_name"`
		Description    string `json:"description"`
		MaxInputTokens int    `json:"max_input_tokens"`
		MaxTokens      int    `json:"max_tokens"`
	}
	decode := func(id string) record {
		view, ok := snapshot.Detail(id, nil)
		if !ok {
			t.Fatalf("%s detail missing", id)
		}
		var value record
		if err := json.Unmarshal([]byte(encoded(t, view)), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if got := decode("gpt-claude-pro-5-5-fast"); got != (record{
		DisplayName: "GPT Pro 5.5 · Fast · 272K", Description: "Frontier model Routes to Pro using Fast mode with a 272K input window.",
		MaxInputTokens: 272_000, MaxTokens: 16_384,
	}) {
		t.Fatalf("fast record=%#v", got)
	}
	if got := decode("gpt-claude-pro-5-5-normal-extended[1m]"); got.DisplayName != "GPT Pro 5.5 · Normal · Extended · 1M" || got.MaxInputTokens != 1_000_000 ||
		got.Description != "Frontier model Routes to Pro using Normal extended mode with a 1M input window." {
		t.Fatalf("1M extended record=%#v", got)
	}
	ent := decode("gpt-claude-ent-5-5-normal-extended[1m]")
	if ent.MaxInputTokens != 400_000 || ent.MaxTokens != 8192 || ent.DisplayName != "GPT Enterprise 5.5 · Normal · Extended · 400K" ||
		!strings.Contains(ent.Description, "Routes to Enterprise using Normal mode with the live 400K context ceiling.") ||
		!strings.Contains(ent.Description, "run /autocompact 360000 for an effective 340000-token trigger") {
		t.Fatalf("live-ceiling extended record=%#v", ent)
	}
}

func TestResolveConfiguredGeneratedAndOneMillionSelections(t *testing.T) {
	snapshot := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer snapshot.Release()
	pro, ent := pinOf(credentials.Pro), pinOf(credentials.Enterprise)
	for _, test := range []struct {
		requested string
		pin       *credentials.Subscription
		alias     string
		targets   []modelregistry.Target
		tier      canonical.ServiceTier
		million   bool
	}{
		{"gpt", nil, "gpt", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}, {credentials.Enterprise, "gpt-5.5", 0}}, "", false},
		{"gpt", ent, "gpt", []modelregistry.Target{{credentials.Enterprise, "gpt-5.5", 0}}, "", false},
		{"gpt[1m]", pro, "gpt", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}}, "", true},
		{"gpt-pro[1m]", nil, "gpt-pro", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}}, "", true},
		{"gpt-claude-pro-5-5-normal", nil, "gpt-claude-pro-5-5-normal", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}}, canonical.ServiceTierDefault, false},
		{"gpt-claude-pro-5-5-fast", pro, "gpt-claude-pro-5-5-fast", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}}, canonical.ServiceTierPriority, false},
		{"gpt-claude-pro-5-5-fast-extended[1m]", nil, "gpt-claude-pro-5-5-fast-extended[1m]", []modelregistry.Target{{credentials.Pro, "gpt-5.5", 1}}, canonical.ServiceTierPriority, true},
		{"gpt-claude-ent-5-5-normal-extended[1m]", ent, "gpt-claude-ent-5-5-normal-extended[1m]", []modelregistry.Target{{credentials.Enterprise, "gpt-5.5", 1}}, canonical.ServiceTierDefault, false},
	} {
		selection, ok := snapshot.Resolve(test.requested, test.pin)
		if !ok {
			t.Fatalf("%s pin=%v not resolved", test.requested, test.pin)
		}
		if selection.RequestedID != test.requested || selection.CanonicalAlias != test.alias || !reflect.DeepEqual(selection.Targets, test.targets) ||
			selection.ServiceTier != test.tier || selection.OneMillion != test.million || !selection.Valid() {
			t.Fatalf("%s selection=%#v", test.requested, selection)
		}
	}
	for _, test := range []struct {
		requested string
		pin       *credentials.Subscription
	}{
		{"gpt[1m]", nil}, {"zeta[1m]", nil}, {"zeta", pro}, {"gpt-claude-pro-5-5-fast", ent}, {"missing", nil}, {"", nil},
	} {
		if selection, ok := snapshot.Resolve(test.requested, test.pin); ok {
			t.Fatalf("%q pin=%v unexpectedly resolved: %#v", test.requested, test.pin, selection)
		}
	}
	if model, ok := snapshot.(*modelregistry.CatalogSnapshot).Model(credentials.Pro, "gpt-5.5"); !ok || !reflect.DeepEqual(model.SupportedReasoningEfforts, []string{"low", "high"}) || !model.UseResponsesLite {
		t.Fatalf("model lookup=%#v %v", model, ok)
	}
}

func TestCompatibilityFormsResolveButStayHidden(t *testing.T) {
	snapshot := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer snapshot.Release()
	for requested, canonicalID := range map[string]string{
		"claude-gpt-pro-5-5-fast":              "gpt-claude-pro-5-5-fast",
		"claude-gpt-pro-5-5-fast-extended[1m]": "gpt-claude-pro-5-5-fast-extended[1m]",
		"gpt-claude-pro-5-5-normal-long":       "gpt-claude-pro-5-5-normal-extended[1m]",
		"claude-gpt-pro-5-5-normal-long":       "gpt-claude-pro-5-5-normal-extended[1m]",
		"gpt-claude-pro-5-5-normal[1m]":        "gpt-claude-pro-5-5-normal-extended[1m]",
		"claude-gpt-pro-5-5-normal[1m]":        "gpt-claude-pro-5-5-normal-extended[1m]",
		"gpt-claude-pro-5-5-normal-extended":   "gpt-claude-pro-5-5-normal-extended[1m]",
		"claude-gpt-ent-5-5-normal-extended":   "gpt-claude-ent-5-5-normal-extended[1m]",
	} {
		selection, ok := snapshot.Resolve(requested, nil)
		if !ok || selection.RequestedID != requested || selection.CanonicalAlias != canonicalID || !modelregistry.IsGeneratedID(selection.CanonicalAlias) {
			t.Fatalf("%s selection=%#v ok=%v", requested, selection, ok)
		}
		canonicalSelection, _ := snapshot.Resolve(canonicalID, nil)
		if selection.ServiceTier != canonicalSelection.ServiceTier || selection.OneMillion != canonicalSelection.OneMillion || !reflect.DeepEqual(selection.Targets, canonicalSelection.Targets) {
			t.Fatalf("%s diverges from %s", requested, canonicalID)
		}
		// F-101: detail resolves exactly what Messages routes. A hidden
		// spelling returns the advertised record it routes to (its id is the
		// canonical one, as Anthropic's detail does for an alias), so
		// GET .../models/gpt-claude-pro-5-5-normal-extended (the ID Claude
		// sends after stripping [1m]) is 200 with the extended record instead
		// of 404 while Messages and count_tokens accept the same ID.
		detail, ok := snapshot.Detail(requested, nil)
		canonicalDetail, _ := snapshot.Detail(canonicalID, nil)
		if !ok || detail.ID() != canonicalID || detail != canonicalDetail {
			t.Fatalf("hidden compatibility form %s detail=%v ok=%v", requested, detail, ok)
		}
	}
	if _, ok := snapshot.Detail("claude-gpt-pro-5-5-fast", pinOf(credentials.Enterprise)); ok {
		t.Fatal("compatibility form detail crossed the enterprise pin")
	}
	if detail, ok := snapshot.Detail("claude-gpt-pro-5-5-fast", pinOf(credentials.Pro)); !ok || detail.ID() != "gpt-claude-pro-5-5-fast" {
		t.Fatalf("pinned compatibility form detail=%v ok=%v", detail, ok)
	}
	for _, id := range rangeIDs(snapshot, nil) {
		if strings.HasPrefix(id, "claude-gpt-") || strings.HasSuffix(id, "-long") {
			t.Fatalf("compatibility form advertised: %s", id)
		}
	}
	if _, ok := snapshot.Resolve("claude-gpt-pro-5-5-fast", pinOf(credentials.Enterprise)); ok {
		t.Fatal("compatibility form crossed the enterprise pin")
	}
	if modelregistry.IsGeneratedID("gpt") || !modelregistry.IsGeneratedID("gpt-claude-ent-x") {
		t.Fatal("generated ID classification wrong")
	}
}

func TestCompatibilityCollisionsDenylistAndReservedAliases(t *testing.T) {
	cfg := testConfig()
	cfg.Aliases["claude-gpt-pro-5-5-fast"] = config.Alias{Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	cfg.Aliases["gpt-claude-pro-5-5-normal"] = config.Alias{Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	cfg.Aliases["gpt-claude-pro-custom"] = config.Alias{Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	cfg.Denylist = []string{"gpt-claude-pro-5-5-fast-extended[1m]", "gpt-claude-pro-5-5-normal-long"}
	snapshot := newRegistry(t, cfg, testCatalogs()).Snapshot()
	defer snapshot.Release()
	ids := strings.Join(rangeIDs(snapshot, nil), ",")
	for _, hidden := range []string{"gpt-claude-pro-5-5-normal,", "gpt-claude-pro-5-5-fast-extended[1m]", "gpt-claude-pro-custom", "claude-gpt-pro-5-5-fast"} {
		if strings.Contains(ids+",", hidden) {
			t.Fatalf("blocked id %s advertised: %s", hidden, ids)
		}
	}
	for _, requested := range []string{
		"claude-gpt-pro-5-5-fast",        // compatibility form collides with a configured alias
		"gpt-claude-pro-5-5-normal",      // generated id collides with a configured alias
		"gpt-claude-pro-custom",          // reserved configured alias is never callable
		"gpt-claude-pro-5-5-fast-long",   // canonical target is denied
		"gpt-claude-pro-5-5-normal-long", // compatibility form itself is denied
	} {
		if _, ok := snapshot.Resolve(requested, nil); ok {
			t.Fatalf("%s resolved", requested)
		}
		if detail, ok := snapshot.Detail(requested, nil); ok {
			t.Fatalf("%s not routable but has detail %s", requested, detail.ID())
		}
	}
	// A blocked base tier suppresses its extended form too, exactly as before.
	if _, ok := snapshot.Resolve("gpt-claude-pro-5-5-normal-extended[1m]", nil); ok {
		t.Fatal("extended form of a blocked tier resolved")
	}
	if _, ok := snapshot.Resolve("gpt-claude-pro-5-5-fast", nil); !ok {
		t.Fatal("unblocked fast tier missing")
	}

	denied := testConfig()
	denied.Denylist = []string{"pro:gpt-5.5"}
	deniedSnapshot := newRegistry(t, denied, testCatalogs()).Snapshot()
	defer deniedSnapshot.Release()
	if got := rangeIDs(deniedSnapshot, pinOf(credentials.Pro)); len(got) != 0 {
		t.Fatalf("denied target still listed: %q", got)
	}
}

func TestCompatibilityGeneratedEligibilityRules(t *testing.T) {
	catalogs := map[credentials.Subscription][]codex.Model{
		credentials.Pro: {
			{ID: "gpt-5.5", MaxInputTokens: 1000, Visibility: "list"},
			{ID: "gpt_5-5", MaxInputTokens: 1000, Visibility: "list"}, // stem collision
			{ID: "hidden", MaxInputTokens: 1000, Visibility: "hide"},
			{ID: "empty", Visibility: "list"},
			{ID: "odd/model", MaxInputTokens: 1000, Visibility: "list"},
			{ID: "Codex-Mini", MaxInputTokens: 1000, HasPriorityServiceTier: true, Visibility: "list"},
		},
	}
	cfg := testConfig()
	cfg.Aliases = map[string]config.Alias{}
	cfg.Subscriptions[1].Models = config.Models{IDs: []string{"only-this"}}
	snapshot := newRegistry(t, cfg, catalogs).Snapshot()
	defer snapshot.Release()
	want := []string{"gpt-claude-pro-codex-mini-fast", "gpt-claude-pro-codex-mini-normal"}
	if got := rangeIDs(snapshot, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("ids=%q want %q", got, want)
	}
}

func TestSnapshotFingerprintIsStableAndRoutingSensitive(t *testing.T) {
	first := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer first.Release()
	second := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer second.Release()
	seen := map[[32]byte]string{}
	for _, probe := range []struct {
		id  string
		pin *credentials.Subscription
	}{
		{"gpt", nil}, {"gpt", pinOf(credentials.Pro)}, {"gpt-pro", nil}, {"gpt-pro[1m]", nil},
		{"gpt-claude-pro-5-5-normal", nil}, {"gpt-claude-pro-5-5-fast", nil}, {"gpt-claude-pro-5-5-fast-extended[1m]", nil},
	} {
		a, okA := first.Resolve(probe.id, probe.pin)
		b, okB := second.Resolve(probe.id, probe.pin)
		if !okA || !okB || a.Fingerprint == [32]byte{} || a.Fingerprint != b.Fingerprint {
			t.Fatalf("%s fingerprint unstable or zero", probe.id)
		}
		key := fmt.Sprintf("%s/%v", probe.id, probe.pin != nil)
		if other, exists := seen[a.Fingerprint]; exists {
			t.Fatalf("%s and %s share a fingerprint", key, other)
		}
		seen[a.Fingerprint] = key
	}
}

func TestDetailResolveParity(t *testing.T) {
	snapshot := newRegistry(t, testConfig(), testCatalogs()).Snapshot()
	defer snapshot.Release()
	for _, pin := range []*credentials.Subscription{nil, pinOf(credentials.Pro), pinOf(credentials.Enterprise)} {
		snapshot.Range(pin, func(view modelregistry.ModelView) bool {
			detail, ok := snapshot.Detail(view.ID(), pin)
			if !ok || encoded(t, detail) != encoded(t, view) {
				t.Fatalf("%s detail diverges from range", view.ID())
			}
			if _, ok := snapshot.Resolve(view.ID(), pin); !ok {
				t.Fatalf("advertised %s is not callable", view.ID())
			}
			return true
		})
	}
	if _, ok := snapshot.Detail("zeta", pinOf(credentials.Pro)); ok {
		t.Fatal("detail crossed the pin")
	}
}

func TestLimitsRejectWholeSnapshot(t *testing.T) {
	tooManyTargets := testConfig()
	targets := make([]config.AliasTarget, modelregistry.MaxTargetsPerAlias+1)
	for i := range targets {
		targets[i] = config.AliasTarget{Target: "pro:gpt-5.5", Weight: 1}
	}
	tooManyTargets.Aliases["wide"] = config.Alias{Targets: targets}
	if _, err := modelregistry.NewConfiguredRegistry(tooManyTargets, modelregistry.Limits{}); err == nil {
		t.Fatal("alias with 65 targets accepted")
	}
	badAlias := testConfig()
	badAlias.Aliases["bad\x01alias"] = config.Alias{Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	if _, err := modelregistry.NewConfiguredRegistry(badAlias, modelregistry.Limits{}); err == nil {
		t.Fatal("control-byte alias accepted")
	}
	longDeny := testConfig()
	longDeny.Denylist = make([]string, 8193)
	for i := range longDeny.Denylist {
		longDeny.Denylist[i] = fmt.Sprintf("d%d", i)
	}
	if _, err := modelregistry.NewConfiguredRegistry(longDeny, modelregistry.Limits{}); err == nil {
		t.Fatal("oversized denylist accepted")
	}

	for name, limits := range map[string]modelregistry.Limits{
		"aliases": {MaxAliases: 5},
		"bytes":   {MaxEncodedBytes: 1024},
	} {
		registry, err := modelregistry.NewConfiguredRegistry(testConfig(), limits)
		if err != nil {
			t.Fatal(err)
		}
		if err := registry.Publish(testCatalogs()); err == nil {
			t.Fatalf("%s limit not enforced", name)
		}
		snapshot := registry.Snapshot()
		if got := rangeIDs(snapshot, nil); len(got) != 0 {
			t.Fatalf("%s: rejected snapshot partially published: %q", name, got)
		}
		snapshot.Release()
	}
	registry := newRegistry(t, testConfig(), testCatalogs())
	invalid := testCatalogs()
	invalid[credentials.Enterprise][0].ID = "gpt\x7f5"
	if err := registry.Publish(invalid); err == nil {
		t.Fatal("control-byte catalogue model accepted")
	}
	oversized := testCatalogs()
	oversized[credentials.Pro][0].ID = strings.Repeat("g", 513)
	if err := registry.Publish(oversized); err == nil {
		t.Fatal("513-byte model id accepted")
	}
	snapshot := registry.Snapshot()
	defer snapshot.Release()
	if len(rangeIDs(snapshot, nil)) != 10 {
		t.Fatal("rejected publication replaced the last valid snapshot")
	}
}

func TestRefreshIsAtomicAndBorrowedSnapshotsStayImmutable(t *testing.T) {
	registry := newRegistry(t, testConfig(), testCatalogs())
	old := registry.Snapshot()
	oldIDs := rangeIDs(old, nil)
	oldSelection, _ := old.Resolve("gpt", nil)

	next := testCatalogs()
	next[credentials.Enterprise] = nil
	if err := registry.Publish(next); err != nil {
		t.Fatal(err)
	}
	if got := rangeIDs(old, nil); !reflect.DeepEqual(got, oldIDs) {
		t.Fatalf("borrowed snapshot changed: %q", got)
	}
	if selection, _ := old.Resolve("gpt", nil); !reflect.DeepEqual(selection, oldSelection) {
		t.Fatal("borrowed selection changed")
	}
	old.Release()

	fresh := registry.Snapshot()
	defer fresh.Release()
	if _, ok := fresh.Resolve("zeta", nil); ok {
		t.Fatal("new snapshot still routes to the removed catalogue")
	}
	selection, _ := fresh.Resolve("gpt", nil)
	if len(selection.Targets) != 1 || selection.Fingerprint == oldSelection.Fingerprint {
		t.Fatalf("refreshed selection=%#v", selection)
	}

	// Publishing mutates nothing the caller still owns and vice versa.
	next[credentials.Pro][0].SupportedReasoningEfforts[0] = "ultra"
	if model, _ := fresh.(*modelregistry.CatalogSnapshot).Model(credentials.Pro, "gpt-5.5"); model.SupportedReasoningEfforts[0] != "low" {
		t.Fatal("snapshot aliases caller catalogue memory")
	}
}

func TestRefreshObserveOnlyRebuildsOnChangedInputs(t *testing.T) {
	registry, err := modelregistry.NewConfiguredRegistry(testConfig(), modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := registry.Observe(testCatalogs())
	generation := first.Generation()
	first.Release()
	second, _ := registry.Observe(testCatalogs())
	if second.Generation() != generation || len(rangeIDs(second, nil)) != 10 {
		t.Fatalf("unchanged inputs rebuilt: %d -> %d", generation, second.Generation())
	}
	if models := second.Catalogs()[credentials.Pro]; len(models) != 1 || models[0].ID != "gpt-5.5" {
		t.Fatalf("snapshot catalogues=%#v", second.Catalogs())
	}
	second.Release()
	changed := testCatalogs()
	changed[credentials.Pro][0].HasFastSpeedTier = false
	third, _ := registry.Observe(changed)
	defer third.Release()
	if third.Generation() == generation {
		t.Fatal("changed inputs not republished")
	}
	if _, ok := third.Resolve("gpt-claude-pro-5-5-fast", nil); ok {
		t.Fatal("stale fast tier survived refresh")
	}
	invalid := testCatalogs()
	invalid[credentials.Pro][0].ID = "bad\x00"
	fallback, err := registry.Observe(invalid)
	defer fallback.Release()
	if fallback.Generation() != third.Generation() {
		t.Fatal("invalid observation replaced the last valid snapshot")
	}
	if modelregistry.RejectionCode(err) != "invalid_model_id" || registry.Rejections() != 1 {
		t.Fatalf("rejection not reported: %v count=%d", err, registry.Rejections())
	}
	again, err := registry.Observe(invalid)
	again.Release()
	if err != nil || registry.Rejections() != 1 {
		t.Fatalf("same rejected inputs rebuilt or re-reported: %v", err)
	}
}

type fakeSource struct {
	mu          sync.Mutex
	publication codex.CatalogPublication
	subscribers []func(codex.CatalogPublication)
}

func (f *fakeSource) Publication() codex.CatalogPublication {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.publication
}

func (f *fakeSource) Subscribe(fn func(codex.CatalogPublication)) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribers = append(f.subscribers, fn)
	index := len(f.subscribers) - 1
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.subscribers[index] = nil
	}
}

func (f *fakeSource) publish(models map[credentials.Subscription][]codex.Model) {
	f.mu.Lock()
	f.publication = codex.CatalogPublication{Version: f.publication.Version + 1, Models: models}
	publication := f.publication
	subscribers := append([]func(codex.CatalogPublication){}, f.subscribers...)
	f.mu.Unlock()
	for _, subscriber := range subscribers {
		if subscriber != nil {
			subscriber(publication)
		}
	}
}

func TestRefreshFollowsCatalogPublications(t *testing.T) {
	source := &fakeSource{publication: codex.CatalogPublication{Version: 1, Models: testCatalogs()}}
	registry, err := modelregistry.NewConfiguredRegistry(testConfig(), modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	var followRejections []string
	stop, err := registry.Follow(source, func(err error) { followRejections = append(followRejections, modelregistry.RejectionCode(err)) })
	if err != nil {
		t.Fatal(err)
	}
	snapshot := registry.Snapshot()
	if len(rangeIDs(snapshot, nil)) != 10 {
		t.Fatal("initial publication not applied")
	}
	snapshot.Release()
	proOnly := testCatalogs()
	delete(proOnly, credentials.Enterprise)
	source.publish(proOnly)
	snapshot = registry.Snapshot()
	if _, ok := snapshot.Resolve("zeta", nil); ok {
		t.Fatal("followed publication not applied")
	}
	snapshot.Release()
	broken := testCatalogs()
	broken[credentials.Enterprise][0].ID = "x\x01"
	source.publish(broken)
	snapshot = registry.Snapshot()
	if _, ok := snapshot.Resolve("gpt-pro", nil); !ok {
		t.Fatal("invalid publication dropped the last valid snapshot")
	}
	if _, ok := snapshot.Resolve("zeta", nil); ok {
		t.Fatal("invalid publication partially applied")
	}
	if len(followRejections) != 1 || followRejections[0] != "invalid_model_id" {
		t.Fatalf("follow rejection not reported: %q", followRejections)
	}
	snapshot.Release()
	stop()
	source.publish(testCatalogs())
	snapshot = registry.Snapshot()
	defer snapshot.Release()
	if _, ok := snapshot.Resolve("zeta", nil); ok {
		t.Fatal("stopped follower still applied a publication")
	}
}

func TestSnapshotReleaseExactlyOnce(t *testing.T) {
	registry := newRegistry(t, testConfig(), testCatalogs())
	snapshot := registry.Snapshot()
	snapshot.Release()
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", name)
			}
		}()
		fn()
	}
	mustPanic("second release", snapshot.Release)
	mustPanic("resolve after release", func() { snapshot.Resolve("gpt", nil) })
	mustPanic("range after release", func() { snapshot.Range(nil, func(modelregistry.ModelView) bool { return true }) })
	mustPanic("detail after release", func() { snapshot.Detail("gpt", nil) })
	empty := new(modelregistry.CatalogRegistry).Snapshot()
	if _, ok := empty.Resolve("gpt", nil); ok || len(rangeIDs(empty, nil)) != 0 {
		t.Fatal("unconfigured registry is not empty")
	}
	empty.Release()
}

type countingRegistry struct {
	inner    modelregistry.Registry
	acquired atomic.Int64
	released atomic.Int64
}

type countingSnapshot struct {
	modelregistry.Snapshot
	owner *countingRegistry
}

func (s countingSnapshot) Release() {
	s.owner.released.Add(1)
	s.Snapshot.Release()
}

func (r *countingRegistry) Snapshot() modelregistry.Snapshot {
	r.acquired.Add(1)
	return countingSnapshot{Snapshot: r.inner.Snapshot(), owner: r}
}

func TestSnapshotUseReleasesExactlyOnceOnEveryPath(t *testing.T) {
	boom := errors.New("boom")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name    string
		ctx     context.Context
		fn      func(context.Context, modelregistry.Snapshot) error
		wantErr error
		panics  bool
		called  bool
	}{
		{name: "callback", ctx: context.Background(), fn: func(_ context.Context, s modelregistry.Snapshot) error {
			if _, ok := s.Resolve("gpt", nil); !ok {
				return errors.New("not resolved")
			}
			return nil
		}, called: true},
		{name: "error", ctx: context.Background(), fn: func(context.Context, modelregistry.Snapshot) error { return boom }, wantErr: boom, called: true},
		{name: "cancel", ctx: canceled, fn: func(context.Context, modelregistry.Snapshot) error { return nil }, wantErr: context.Canceled},
		{name: "panic", ctx: context.Background(), fn: func(context.Context, modelregistry.Snapshot) error { panic("adapter") }, panics: true, called: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := &countingRegistry{inner: newRegistry(t, testConfig(), testCatalogs())}
			called := false
			fn := func(ctx context.Context, snapshot modelregistry.Snapshot) error {
				called = true
				return test.fn(ctx, snapshot)
			}
			func() {
				defer func() {
					if recovered := recover(); (recovered != nil) != test.panics {
						t.Fatalf("panic=%v", recovered)
					}
				}()
				if err := modelregistry.Use(test.ctx, registry, fn); !errors.Is(err, test.wantErr) {
					t.Fatalf("err=%v want %v", err, test.wantErr)
				}
			}()
			if called != test.called {
				t.Fatalf("called=%v", called)
			}
			if registry.acquired.Load() != 1 || registry.released.Load() != 1 {
				t.Fatalf("acquired=%d released=%d", registry.acquired.Load(), registry.released.Load())
			}
		})
	}
}

func TestSnapshotConcurrentReadersDuringRefresh(t *testing.T) {
	registry := newRegistry(t, testConfig(), testCatalogs())
	alternate := testCatalogs()
	alternate[credentials.Enterprise] = nil
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snapshot := registry.Snapshot()
				ids := rangeIDs(snapshot, nil)
				if len(ids) != 10 && len(ids) != 8 {
					t.Errorf("torn snapshot: %q", ids)
				}
				for _, id := range ids {
					if _, ok := snapshot.Resolve(id, nil); !ok {
						t.Errorf("advertised %s not callable in same snapshot", id)
					}
				}
				snapshot.Release()
			}
		}()
	}
	for i := 0; i < 50; i++ {
		catalogs := testCatalogs()
		if i%2 == 0 {
			catalogs = alternate
		}
		if err := registry.Publish(catalogs); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestRefreshFollowIgnoresStaleVersionZeroAfterNewerPublication(t *testing.T) {
	registry, err := modelregistry.NewConfiguredRegistry(testConfig(), modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	proOnly := testCatalogs()
	delete(proOnly, credentials.Enterprise)
	// The subscription delivers v1 before the initial read, which then
	// observes a stale v0 (e.g. a source whose snapshot lags its feed).
	source := &staleSource{initial: codex.CatalogPublication{Version: 0, Models: proOnly},
		early: codex.CatalogPublication{Version: 1, Models: testCatalogs()}}
	if _, err := registry.Follow(source, nil); err != nil {
		t.Fatal(err)
	}
	snapshot := registry.Snapshot()
	defer snapshot.Release()
	if _, ok := snapshot.Resolve("zeta", nil); !ok {
		t.Fatal("stale version 0 replaced the newer version 1 publication")
	}
}

type staleSource struct{ initial, early codex.CatalogPublication }

func (s *staleSource) Publication() codex.CatalogPublication { return s.initial }

func (s *staleSource) Subscribe(fn func(codex.CatalogPublication)) func() {
	fn(s.early)
	return func() {}
}

func TestLimitsRejectDuplicateAdvertisedIDAtStartup(t *testing.T) {
	cfg := testConfig()
	cfg.Aliases["gpt-pro[1m]"] = config.Alias{Targets: []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}}
	registry, err := modelregistry.NewConfiguredRegistry(cfg, modelregistry.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	err = registry.Publish(testCatalogs())
	if modelregistry.RejectionCode(err) != "duplicate_model_id" || !strings.Contains(err.Error(), "duplicate model id") {
		t.Fatalf("gpt-pro + gpt-pro[1m] collision err=%v", err)
	}
}
