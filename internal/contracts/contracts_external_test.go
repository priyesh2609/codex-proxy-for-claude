// Package contracts_test is the external contract gate. It began as the
// compile-only gate frozen before parallel implementation lanes (every
// concrete implementation asserted against the shared interfaces, the exact
// interface and struct shapes, leaf validation, and the import DAG); Task 15
// adds TestFinalConcreteContracts, which composes the final concrete
// constructors exactly as the runtime does, and TestCleanupAfterInjectedPanic.
package contracts_test

import (
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/anthropictransport"
	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/gateway"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/transition"
	"codex-proxy-for-claude/internal/translate"
)

var (
	_ provider.BodyView = (*httpserver.Body)(nil)

	_ modelregistry.Registry = (*modelregistry.CatalogRegistry)(nil)
	_ modelregistry.Snapshot = (*modelregistry.CatalogSnapshot)(nil)

	_ gateway.Adapter           = (*anthropictransport.Adapter)(nil)
	_ gateway.Adapter           = (*surface.CodexAdapter)(nil)
	_ gateway.NativeDiscovery   = (*anthropictransport.Models)(nil)
	_ gateway.NativeModelDetail = (*anthropictransport.Models)(nil)
	_ gateway.ProviderCounter   = (*anthropictransport.Counter)(nil)
	_ gateway.ProviderCounter   = (*surface.CodexCounter)(nil)
	_ provider.NativeCatalog    = (*anthropictransport.Catalog)(nil)

	_ transition.SummaryGenerator   = (*anthropictransport.SummaryGenerator)(nil)
	_ transition.SummaryGenerator   = (*surface.CodexSummaryGenerator)(nil)
	_ transition.Coordinator        = (*transition.SessionCoordinator)(nil)
	_ transition.StatelessProjector = (*transition.Stateless)(nil)
)

func TestContractsInterfaceMethodSets(t *testing.T) {
	cases := []struct {
		iface any
		want  []string
	}{
		{(*provider.BodyView)(nil), []string{
			"Clone func() []uint8", "Len func() int", "Reader func() io.Reader",
		}},
		{(*provider.Observer)(nil), []string{
			"CommitResponse func(provider.Binding, provider.DownstreamCommit) provider.AcceptanceResult",
			"Finished func(provider.PostCommitOutcome)",
			"Reject func(provider.FailureClass) provider.RejectionResult",
			"TerminateInternalPanic func(bool) provider.PanicTermination",
		}},
		{(*provider.CapacityToken)(nil), []string{"Release func()"}},
		{(*provider.CapacityPool)(nil), []string{
			"Acquire func(context.Context) (provider.CapacityToken, provider.CapacityResult)",
		}},
		{(*provider.NativeCatalog)(nil), []string{
			"Len func() int", "Range func(func([]uint8, []uint8) bool)", "Release func()",
		}},
		{(*modelregistry.ModelView)(nil), []string{"ID func() string", "WriteJSON func(io.Writer) error"}},
		{(*modelregistry.Registry)(nil), []string{"Snapshot func() modelregistry.Snapshot"}},
		{(*modelregistry.Snapshot)(nil), []string{
			"Detail func(string, *credentials.Subscription) (modelregistry.ModelView, bool)",
			"Range func(*credentials.Subscription, func(modelregistry.ModelView) bool)",
			"Release func()",
			"Resolve func(string, *credentials.Subscription) (modelregistry.Selection, bool)",
		}},
		{(*transition.NativeHeaderView)(nil), []string{"Apply func(http.Header) error"}},
		{(*transition.SummaryGenerator)(nil), []string{
			"Generate func(context.Context, transition.SummaryInput) (transition.SummaryResult, error)",
		}},
		{(*transition.PreparedRequest)(nil), []string{
			"Body func() provider.BodyView", "Observer func() provider.Observer", "Release func()",
		}},
		{(*transition.CountProjection)(nil), []string{"Body func() provider.BodyView", "Release func()"}},
		{(*transition.Coordinator)(nil), []string{
			"PrepareInference func(context.Context, transition.PrepareInput) (transition.PreparedRequest, error)",
			"ProjectForCount func(context.Context, transition.PrepareInput) (transition.CountProjection, error)",
		}},
		{(*transition.StatelessProjection)(nil), []string{"Body func() provider.BodyView", "Release func()"}},
		{(*transition.StatelessProjector)(nil), []string{
			"Project func(context.Context, provider.BodyView, provider.Kind) (transition.StatelessProjection, error)",
		}},
		{(*gateway.Adapter)(nil), []string{
			"Serve func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView, transition.Target, *modelregistry.Selection, provider.Observer) provider.Outcome",
		}},
		{(*gateway.NativeDiscovery)(nil), []string{
			"Discover func(context.Context, *http.Request) provider.DiscoveryResult",
		}},
		{(*gateway.NativeModelDetail)(nil), []string{
			"ServeDetail func(context.Context, http.ResponseWriter, *http.Request, string) provider.RelayResult",
		}},
		{(*gateway.ProviderCounter)(nil), []string{
			"Count func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView, transition.Target, *modelregistry.Selection) provider.RelayResult",
		}},
	}
	for _, tc := range cases {
		typ := reflect.TypeOf(tc.iface).Elem()
		var got []string
		for i := range typ.NumMethod() {
			method := typ.Method(i)
			got = append(got, method.Name+" "+method.Type.String())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s methods:\n got %q\nwant %q", typ, got, tc.want)
		}
	}
}

func TestContractsStructShapes(t *testing.T) {
	cases := []struct {
		value any
		want  []string
	}{
		{provider.Binding{}, []string{
			"Provider provider.Kind", "RequestedModel string", "ActualModel string",
			"AccountRoute provider.AccountRoute", "Subscription credentials.Subscription",
		}},
		{provider.UsageObservation{}, []string{
			"Input int64", "Output int64", "CacheRead int64", "CacheWrite int64", "Reasoning int64",
			"TTFTMillis *int64", "Status int", "UpstreamRequestID string",
		}},
		{provider.Outcome{}, []string{
			"Accepted bool", "Status int", "Stream bool", "Failure provider.FailureClass",
			"PostCommit provider.PostCommitOutcome",
		}},
		{provider.DownstreamCommit{}, []string{"WriteHeader func()", "Committed func() bool"}},
		{provider.DiscoveryResult{}, []string{
			"Status provider.DiscoveryStatus", "Capacity provider.CapacityResult", "Catalog provider.NativeCatalog",
		}},
		{provider.RelayResult{}, []string{"Outcome provider.RelayOutcome", "Capacity provider.CapacityResult", "Status int"}},
		{modelregistry.Target{}, []string{"Subscription credentials.Subscription", "ModelID string", "Weight int"}},
		{modelregistry.Selection{}, []string{
			"RequestedID string", "CanonicalAlias string", "Targets []modelregistry.Target",
			"ServiceTier canonical.ServiceTier", "OneMillion bool", "Fingerprint [32]uint8",
		}},
		{transition.SummaryInput{}, []string{
			"Source provider.Binding", "ParentRequestID string", "Conversation provider.BodyView",
			"PriorBridge []uint8", "NativeHeaders transition.NativeHeaderView",
			"MaxRequestBytes int", "MaxResponseBytes int", "MaxContentBytes int",
		}},
		{transition.SummaryResult{}, []string{"Body []uint8", "Usage *provider.UsageObservation"}},
		{transition.Target{}, []string{"Provider provider.Kind", "RequestedModel string", "SelectionFingerprint [32]uint8"}},
		{transition.PrepareInput{}, []string{
			"ClientKeyID string", "SessionID string", "ParentRequestID string", "Target transition.Target",
			"Request *http.Request", "Body provider.BodyView", "NativeHeaders transition.NativeHeaderView",
		}},
	}
	for _, tc := range cases {
		typ := reflect.TypeOf(tc.value)
		var got []string
		for i := range typ.NumField() {
			field := typ.Field(i)
			got = append(got, field.Name+" "+field.Type.String())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s fields:\n got %q\nwant %q", typ, got, tc.want)
		}
	}
}

type fakeBody struct{}

func (fakeBody) Len() int          { return 0 }
func (fakeBody) Reader() io.Reader { return strings.NewReader("") }
func (fakeBody) Clone() []byte     { return nil }

type fakeHeaders struct{}

func (fakeHeaders) Apply(http.Header) error { return nil }

func TestContractsTransitionValidation(t *testing.T) {
	fingerprint := [32]byte{1}
	targets := map[string]struct {
		target transition.Target
		want   bool
	}{
		"openai":                {transition.Target{Provider: provider.KindOpenAI, RequestedModel: "gpt-claude-pro-5-5", SelectionFingerprint: fingerprint}, true},
		"anthropic":             {transition.Target{Provider: provider.KindAnthropic, RequestedModel: "claude-opus-4-1"}, true},
		"openai no fingerprint": {transition.Target{Provider: provider.KindOpenAI, RequestedModel: "gpt-claude-pro-5-5"}, false},
		"anthropic fingerprint": {transition.Target{Provider: provider.KindAnthropic, RequestedModel: "claude", SelectionFingerprint: fingerprint}, false},
		"no model":              {transition.Target{Provider: provider.KindAnthropic}, false},
		"zero":                  {transition.Target{}, false},
	}
	for name, tc := range targets {
		if got := tc.target.Valid(); got != tc.want {
			t.Errorf("Target %s Valid() = %v, want %v", name, got, tc.want)
		}
	}

	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil)
	prepare := transition.PrepareInput{
		ClientKeyID: "key", ParentRequestID: "req", Request: request, Body: fakeBody{}, NativeHeaders: fakeHeaders{},
		Target: targets["anthropic"].target,
	}
	if !prepare.Valid() {
		t.Fatal("stateless PrepareInput rejected")
	}
	for name, mutate := range map[string]func(*transition.PrepareInput){
		"no client key": func(p *transition.PrepareInput) { p.ClientKeyID = "" },
		"no parent":     func(p *transition.PrepareInput) { p.ParentRequestID = "" },
		"no request":    func(p *transition.PrepareInput) { p.Request = nil },
		"no body":       func(p *transition.PrepareInput) { p.Body = nil },
		"no headers":    func(p *transition.PrepareInput) { p.NativeHeaders = nil },
		"bad target":    func(p *transition.PrepareInput) { p.Target = transition.Target{} },
	} {
		value := prepare
		mutate(&value)
		if value.Valid() {
			t.Errorf("PrepareInput with %s accepted", name)
		}
	}
	if (transition.PrepareInput{}).Valid() {
		t.Fatal("zero PrepareInput accepted")
	}

	anthropicSource := provider.Binding{Provider: provider.KindAnthropic, RequestedModel: "claude", ActualModel: "claude", AccountRoute: provider.RouteActiveOAuth}
	summary := transition.SummaryInput{
		Source: anthropicSource, ParentRequestID: "req", Conversation: fakeBody{}, NativeHeaders: fakeHeaders{},
		MaxRequestBytes: 65 << 20, MaxResponseBytes: 1 << 20, MaxContentBytes: 64 << 10,
	}
	if !summary.Valid() {
		t.Fatal("maximal Anthropic SummaryInput rejected")
	}
	codexSource := provider.Binding{Provider: provider.KindOpenAI, RequestedModel: "gpt", ActualModel: "gpt", AccountRoute: provider.RoutePro, Subscription: credentials.Pro}
	for name, mutate := range map[string]func(*transition.SummaryInput){
		"bad source":              func(s *transition.SummaryInput) { s.Source = provider.Binding{} },
		"no parent":               func(s *transition.SummaryInput) { s.ParentRequestID = "" },
		"no conversation":         func(s *transition.SummaryInput) { s.Conversation = nil },
		"anthropic no headers":    func(s *transition.SummaryInput) { s.NativeHeaders = nil },
		"codex with headers":      func(s *transition.SummaryInput) { s.Source = codexSource },
		"request over":            func(s *transition.SummaryInput) { s.MaxRequestBytes = 65<<20 + 1 },
		"response over":           func(s *transition.SummaryInput) { s.MaxResponseBytes = 1<<20 + 1 },
		"content over":            func(s *transition.SummaryInput) { s.MaxContentBytes = 64<<10 + 1 },
		"content equals response": func(s *transition.SummaryInput) { s.MaxResponseBytes = s.MaxContentBytes },
		"zero request":            func(s *transition.SummaryInput) { s.MaxRequestBytes = 0 },
	} {
		value := summary
		mutate(&value)
		if value.Valid() {
			t.Errorf("SummaryInput with %s accepted", name)
		}
	}
	codexSummary := summary
	codexSummary.Source, codexSummary.NativeHeaders = codexSource, nil
	if !codexSummary.Valid() {
		t.Fatal("Codex-source SummaryInput without native headers rejected")
	}
	if (transition.SummaryInput{}).Valid() {
		t.Fatal("zero SummaryInput accepted")
	}
	bad := provider.UsageObservation{}
	if (transition.SummaryResult{Usage: &bad}).Valid() || !(transition.SummaryResult{}).Valid() {
		t.Fatal("SummaryResult usage validation is wrong")
	}
	if transition.ErrLegacyThinkingProvenanceUnavailable.Error() != "legacy_thinking_provenance_unavailable" {
		t.Fatal("legacy provenance rejection code changed")
	}
}

func TestContractsSelectionValidation(t *testing.T) {
	valid := modelregistry.Selection{
		RequestedID: "gpt-claude-pro-5-5[1m]", CanonicalAlias: "gpt-claude-pro-5-5",
		Targets:     []modelregistry.Target{{Subscription: credentials.Pro, ModelID: "gpt-5.5", Weight: 1}},
		ServiceTier: canonical.ServiceTierPriority, OneMillion: true, Fingerprint: [32]byte{9},
	}
	if !valid.Valid() {
		t.Fatal("valid selection rejected")
	}
	many := make([]modelregistry.Target, modelregistry.MaxTargetsPerAlias+1)
	for i := range many {
		many[i] = valid.Targets[0]
	}
	for name, mutate := range map[string]func(*modelregistry.Selection){
		"no requested":   func(s *modelregistry.Selection) { s.RequestedID = "" },
		"no alias":       func(s *modelregistry.Selection) { s.CanonicalAlias = "" },
		"no targets":     func(s *modelregistry.Selection) { s.Targets = nil },
		"65 targets":     func(s *modelregistry.Selection) { s.Targets = many },
		"bad tier":       func(s *modelregistry.Selection) { s.ServiceTier = "flex" },
		"no fingerprint": func(s *modelregistry.Selection) { s.Fingerprint = [32]byte{} },
		"bad target subscription": func(s *modelregistry.Selection) {
			s.Targets = []modelregistry.Target{{Subscription: "max", ModelID: "gpt", Weight: 1}}
		},
		"negative weight": func(s *modelregistry.Selection) {
			s.Targets = []modelregistry.Target{{Subscription: credentials.Enterprise, ModelID: "gpt", Weight: -1}}
		},
	} {
		value := valid
		mutate(&value)
		if value.Valid() {
			t.Errorf("Selection with %s accepted", name)
		}
	}
	if (modelregistry.Selection{}).Valid() || (modelregistry.Target{}).Valid() {
		t.Fatal("zero selection or target accepted")
	}
	// Weight 0 is the documented standby class (README aliases.<name>.targets[].weight).
	standby := valid
	standby.Targets = []modelregistry.Target{valid.Targets[0], {Subscription: credentials.Enterprise, ModelID: "gpt-5.5", Weight: 0}}
	if !standby.Valid() {
		t.Fatal("selection with a weight-0 standby target rejected")
	}
}

const module = "codex-proxy-for-claude/internal/"

// dagRules lists, per importing package, the internal packages it must never
// import directly. Arrows in the frozen DAG mean "may be imported by"; these
// are the edges it forbids.
var dagRules = map[string][]string{
	"provider":           {"anthropictransport", "cli", "gateway", "httpserver", "modelregistry", "surface", "transition"},
	"modelregistry":      {"anthropictransport", "cli", "gateway", "httpserver", "surface", "transition"},
	"transition":         {"anthropictransport", "cli", "codex", "gateway", "httpserver", "modelregistry", "surface"},
	"gateway":            {"anthropictransport", "cli", "httpserver", "surface"},
	"anthropictransport": {"cli", "codex", "credentials", "gateway", "oauth", "router", "surface", "translate"},
	"surface":            {"anthropictransport", "gateway"},
}

// allowedImporters limits who may import a composition-only package.
var allowedImporters = map[string][]string{
	"anthropictransport": {"cli"},
	"gateway":            {"cli"},
}

// fileRules forbid edges for a single primary-owned file whose package has
// wider legitimate dependencies.
var fileRules = map[string][]string{
	"httpserver/body.go": {"anthropictransport", "gateway", "modelregistry", "surface", "transition"},
}

func TestImportDAG(t *testing.T) {
	root := filepath.Join("..")
	imports := map[string]map[string]bool{}
	fileImports := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		// Subpackages inherit their top-level package's rules.
		pkg, _, _ := strings.Cut(filepath.ToSlash(filepath.Dir(relative)), "/")
		if imports[pkg] == nil {
			imports[pkg] = map[string]bool{}
		}
		for _, spec := range file.Imports {
			value, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if target, ok := strings.CutPrefix(value, module); ok {
				target, _, _ = strings.Cut(target, "/")
				if target == pkg {
					continue // a package's own subtree is not an edge
				}
				imports[pkg][target] = true
				fileImports[relative] = append(fileImports[relative], target)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range []string{"provider", "modelregistry", "transition", "gateway", "anthropictransport", "surface", "httpserver"} {
		if imports[pkg] == nil {
			t.Fatalf("package %s has no non-test files", pkg)
		}
	}
	for pkg, forbidden := range dagRules {
		for _, target := range forbidden {
			if imports[pkg][target] {
				t.Errorf("forbidden import edge %s -> %s", pkg, target)
			}
		}
	}
	for target, allowed := range allowedImporters {
		for pkg, set := range imports {
			if set[target] && !slices.Contains(allowed, pkg) {
				t.Errorf("forbidden import edge %s -> %s (only %v may import it)", pkg, target, allowed)
			}
		}
	}
	for file, forbidden := range fileRules {
		if _, ok := fileImports[file]; !ok {
			if _, err := os.Stat(filepath.Join(root, file)); err != nil {
				t.Fatalf("file rule target %s: %v", file, err)
			}
		}
		for _, target := range fileImports[file] {
			if slices.Contains(forbidden, target) {
				t.Errorf("forbidden import edge %s -> %s", file, target)
			}
		}
	}
	if got := sortedKeys(imports["provider"]); !slices.Equal(got, []string{"credentials"}) {
		t.Errorf("provider internal imports = %v, want [credentials]", got)
	}
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// TestFinalConcreteContracts composes every final concrete constructor the
// runtime composes (no upstream call is made) and asserts the contracts
// between them: each concrete value satisfies its shared interface, every
// constructor refuses incomplete wiring, the gateway and the Codex adapter
// share one registry, native operations get distinct normal and discovery
// pools, the coordinator stops cleanly, and the composed handler is ready.
func TestFinalConcreteContracts(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`model_namespace_separator: ":"
subscriptions:
  - name: pro
    type: chatgpt_codex
    plan: pro
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases:
  gpt-pro:
    display_name: GPT Pro
    targets: ["pro:gpt-5.5"]
    surfaces: [anthropic]
denylist: []
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if retained, err := cfg.RetainedBufferBytes(); err != nil || retained > 512<<20 {
		t.Fatalf("retained envelope = %d, %v", retained, err)
	}
	lock, err := store.LockDataDir(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if again, err := store.LockDataDir(context.Background(), dir); again != nil || !errors.Is(err, store.ErrDataDirBusy) {
		t.Fatalf("second runtime lock = %v", err)
	}
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	catalog := func(credentials.Subscription) []codex.Model {
		return []codex.Model{{ID: "gpt-5.5", MaxInputTokens: 272000, MaxContextTokens: 272000}}
	}
	routes, err := router.New(router.Options{Config: cfg, Catalog: catalog, AuthStatus: func(credentials.Subscription) string { return "ok" }})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sigStore, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	signatureKey := bytes.Repeat([]byte{0x5a}, translate.GatewaySignatureKeyBytes)
	dependencies := surface.Dependencies{
		Config: cfg, Catalog: catalog, Router: routes, Clients: map[credentials.Subscription]surface.StreamResponses{},
		Limiter: meter.NewLimiter(meter.LimiterOptions{}), Limits: limits, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		SigStore: sigStore, SignatureKey: signatureKey,
	}
	codexSurface, err := surface.New(dependencies)
	if err != nil {
		t.Fatal(err)
	}
	var codexAdapter gateway.Adapter
	if codexAdapter, err = surface.NewCodexAdapter(codexSurface, nil); err != nil {
		t.Fatal(err)
	}
	keyless := dependencies
	keyless.SignatureKey = nil
	if unkeyed, err := surface.New(keyless); err != nil {
		t.Fatal(err)
	} else if adapter, err := surface.NewCodexAdapter(unkeyed, nil); err == nil || adapter != nil {
		t.Fatal("Codex adapter constructed without the persistent signature key")
	}
	var registry modelregistry.Registry = codexSurface.Registry()
	snapshot := registry.Snapshot()
	if selection, ok := snapshot.Resolve("gpt-pro", nil); !ok || !selection.Valid() {
		t.Fatal("the shared registry does not resolve the configured alias")
	}
	snapshot.Release()

	options, err := anthropictransport.OptionsFromConfig(cfg.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	client, err := anthropictransport.NewClient(options)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	discoveryPool, nativePool, handoffPool := &countingPool{}, &countingPool{}, &countingPool{}
	if _, err := anthropictransport.NewNativeWithOptions(client, nativePool, nativePool, anthropictransport.NativeOptions{}); err == nil {
		t.Fatal("native wiring accepted one pool for discovery and normal calls")
	}
	native, err := anthropictransport.NewNativeWithOptions(client, discoveryPool, nativePool, anthropictransport.NativeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var (
		_ gateway.Adapter               = native.Adapter
		_ gateway.NativeDiscovery       = native.Models
		_ gateway.NativeModelDetail     = native.Models
		_ gateway.ProviderCounter       = native.Counter
		_ gateway.ProviderCounter       = surface.NewCodexCounter(codexSurface)
		_ transition.SummaryGenerator   = native.Summary
		_ transition.SummaryGenerator   = surface.NewCodexSummaryGenerator(codexSurface)
		_ transition.NativeHeaderView   = anthropictransport.NewNativeHeaderView(httptest.NewRequest(http.MethodGet, "/", nil))
		_ provider.BodyView             = (*httpserver.Body)(nil)
		_ modelregistry.Snapshot        = (*modelregistry.CatalogSnapshot)(nil)
		_ transition.StatelessProjector = (*transition.Stateless)(nil)
	)

	policy, err := transition.EmbeddedPolicy()
	if err != nil || !policy.Valid() {
		t.Fatalf("embedded policy: %v", err)
	}
	anchorKey, err := transition.NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	coordinatorConfig := transition.CoordinatorConfig{
		Stateless: transition.NewStateless(policy, signatureKey), Policy: policy, MarkerKey: signatureKey, AnchorKey: anchorKey,
		Summaries: map[provider.Kind]transition.SummaryGenerator{
			provider.KindAnthropic: native.Summary, provider.KindOpenAI: surface.NewCodexSummaryGenerator(codexSurface),
		},
		Handoff: handoffPool, RecordSummaryUsage: func(context.Context, transition.SummaryUsage) {},
		Limits: transition.DefaultLimits(),
	}
	incomplete := coordinatorConfig
	incomplete.Summaries = map[provider.Kind]transition.SummaryGenerator{provider.KindAnthropic: native.Summary}
	if _, err := transition.NewSessionCoordinator(incomplete); !errors.Is(err, transition.ErrCoordinatorConfig) {
		t.Fatalf("coordinator without a Codex summary generator = %v", err)
	}
	coordinator, err := transition.NewSessionCoordinator(coordinatorConfig)
	if err != nil {
		t.Fatal(err)
	}
	var _ transition.Coordinator = coordinator
	gatewayConfig := gateway.Config{
		Registry: registry, Coordinator: coordinator, Native: native.Adapter, Codex: codexAdapter,
		Discovery: native.Models, Detail: native.Models, NativeCounter: native.Counter, CodexCounter: surface.NewCodexCounter(codexSurface),
		NativeHeaders: anthropictransport.NewNativeHeaderView, Body: httpserver.BodyFromContext,
		ClientKeyID: func(ctx context.Context) (string, bool) {
			record, ok := httpserver.ClientKeyFromContext(ctx)
			return record.ID, ok
		},
		RequestID: httpserver.RequestIDFromContext, RegisterPanicTerminator: httpserver.RegisterPanicTerminator,
	}
	missing := gatewayConfig
	missing.Detail = nil
	if _, err := gateway.New(missing); err == nil {
		t.Fatal("gateway accepted incomplete wiring")
	}
	gw, err := gateway.New(gatewayConfig)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(context.Context) bool { return true }
	readiness, err := health.NewReadiness(map[health.Component]health.Check{
		health.ComponentStorage: ok, health.ComponentConfiguration: ok, health.ComponentClientKeys: ok,
		health.ComponentDispatcher: ok, health.ComponentAnthropicTransport: ok,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Anthropic: codexSurface, Gateway: gw, Readiness: readiness,
		ProtectedSlots: cfg.Settings.ProtectedRequestSlots,
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Body.String(), `{"ok":true,"anthropic":{"status":"configured","auth":"per_request"}`) {
		t.Fatalf("composed readiness = %d %q", response.Code, response.Body.String())
	}
	// Terminal diagnostics are closed over every terminal event.
	for _, failure := range []provider.FailureClass{provider.FailureUpstreamStatus, provider.FailureTransport, provider.FailureTranslation,
		provider.FailureCanceled, provider.FailureAcceptanceConflict, provider.FailureCommitInvariant, provider.FailureInternalPanic} {
		if outcome, _, valid := gateway.TerminalTransport(transition.TerminalEvent{Failure: failure}); !valid || !outcome.Valid() {
			t.Fatalf("terminal %s unmapped", failure)
		}
	}
	if err := coordinator.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.PrepareInference(context.Background(), transition.PrepareInput{}); !errors.Is(err, transition.ErrCoordinatorClosed) {
		t.Fatalf("prepare after close = %v", err)
	}
	if nativePool.out.Load() != 0 || discoveryPool.out.Load() != 0 || handoffPool.out.Load() != 0 {
		t.Fatal("construction acquired provider capacity")
	}
}
