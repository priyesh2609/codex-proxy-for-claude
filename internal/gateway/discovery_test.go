package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

const localOnly = `{"data":[{"id":"claude-codex-alias","type":"model"},{"id":"claude-z","type":"model"}],"has_more":false,"first_id":"claude-codex-alias","last_id":"claude-z"}`

func nativeResult(catalog *fakeCatalog) func() provider.DiscoveryResult {
	return func() provider.DiscoveryResult {
		return provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityAcquired, Catalog: catalog}
	}
}

func assertListResponse(t *testing.T, label string, got result, body string) {
	t.Helper()
	if got.Code != 200 || got.Body.String() != body {
		t.Fatalf("%s: status=%d body=%s\nwant %s", label, got.Code, got.Body.String(), body)
	}
	names := make([]string, 0, len(got.Header()))
	for name := range got.Header() {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"Cache-Control", "Content-Length", "Content-Type"}) ||
		got.Header().Get("Content-Type") != "application/json" || got.Header().Get("Cache-Control") != "no-store" ||
		got.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Fatalf("%s: headers %v", label, got.Header())
	}
}

func TestDiscoveryLimitNormalizationAndQueryRejection(t *testing.T) {
	for _, query := range []string{"", "?", "?limit=1000"} {
		x := newHarness(t)
		assertListResponse(t, query, x.get("/anthropic/v1/models"+query), localOnly)
		if x.discovery.calls != 1 {
			t.Fatalf("%q: discovery calls=%d", query, x.discovery.calls)
		}
	}
	for _, query := range []string{"limit=100", "limit=01000", "limit=1000&limit=1000", "limit=", "limit",
		"after_id=claude-a", "before_id=claude-a", "limit=1000&after_id=x", "foo=1", "limit=1000&", "&limit=1000",
		"limit=%zz", "limit=1000;x=1", "LIMIT=1000"} {
		x := newHarness(t)
		got := x.get("/anthropic/v1/models?" + query)
		if got.Code != 400 || !strings.Contains(got.Body.String(), "invalid_request_error") {
			t.Errorf("%q: status=%d body=%q", query, got.Code, got.Body.String())
		}
		if x.discovery.calls != 0 || x.registry.acquired.Load() != 0 {
			t.Errorf("%q: dispatched", query)
		}
	}
}

func TestDiscoveryMergesSortsAndOmitsCollisions(t *testing.T) {
	x := newHarness(t)
	catalog := &fakeCatalog{log: x.log, records: [][2]string{
		{"a-native", `{"id":"a-native","display_name":"A"}`},
		{"claude-b", `{"type":"model","id":"claude-b","extra":{"k":[1]}}`},
		{"claude-callable", `{"id":"claude-callable"}`},
		{codexAlias, `{"id":"claude-codex-alias","native":true}`},
		{"claude-zz", `{"id":"claude-zz"}`},
		{"é-native", `{"id":"é-native"}`},
	}}
	x.discovery.result = nativeResult(catalog)
	got := x.get("/anthropic/v1/models?limit=1000")
	want := `{"data":[{"id":"a-native","display_name":"A"},{"type":"model","id":"claude-b","extra":{"k":[1]}},` +
		`{"id":"claude-codex-alias","type":"model"},{"id":"claude-z","type":"model"},{"id":"claude-zz"},{"id":"é-native"}],` +
		`"has_more":false,"first_id":"a-native","last_id":"é-native"}`
	assertListResponse(t, "merge", got, want)
	if !slices.Equal(x.diagnostics, []string{diagnosticModelCollision, diagnosticModelCollision}) {
		t.Fatalf("collision diagnostics %q", x.diagnostics)
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "discovery", "catalog.release", "snapshot.release", "body.invalidate")
}

func TestDiscoveryLocalOnlyFallback(t *testing.T) {
	type tc struct {
		name   string
		result func(*harness) (func() provider.DiscoveryResult, *fakeCatalog)
		max    int
	}
	native := func(records ...[2]string) func(*harness) (func() provider.DiscoveryResult, *fakeCatalog) {
		return func(x *harness) (func() provider.DiscoveryResult, *fakeCatalog) {
			catalog := &fakeCatalog{log: x.log, records: records}
			return nativeResult(catalog), catalog
		}
	}
	plain := func(r provider.DiscoveryResult) func(*harness) (func() provider.DiscoveryResult, *fakeCatalog) {
		return func(*harness) (func() provider.DiscoveryResult, *fakeCatalog) {
			return func() provider.DiscoveryResult { return r }, nil
		}
	}
	for _, c := range []tc{
		{name: "exhausted", result: plain(provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted})},
		{name: "upstream failure", result: plain(provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityAcquired})},
		{name: "invalid native without catalog", result: plain(provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityAcquired})},
		{name: "invalid status", result: plain(provider.DiscoveryResult{Status: "bogus", Capacity: provider.CapacityAcquired})},
		{name: "invalid result carrying catalog", result: func(x *harness) (func() provider.DiscoveryResult, *fakeCatalog) {
			catalog := &fakeCatalog{log: x.log, records: [][2]string{{"a", `{"id":"a"}`}}}
			return func() provider.DiscoveryResult {
				return provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityAcquired, Catalog: catalog}
			}, catalog
		}},
		{name: "unsorted native", result: native([2]string{"b", `{"id":"b"}`}, [2]string{"a", `{"id":"a"}`})},
		{name: "duplicate native", result: native([2]string{"a", `{"id":"a"}`}, [2]string{"a", `{"id":"a"}`})},
		{name: "invalid native id", result: native([2]string{"a\x01", `{"id":"a"}`})},
		{name: "empty native record", result: native([2]string{"a", ``})},
		{name: "merged overflow", result: native([2]string{"a", `{"id":"a","pad":"` + strings.Repeat("x", 200) + `"}`}), max: len(localOnly) + 50},
	} {
		x := newHarness(t)
		x.maxList = c.max
		result, catalog := c.result(x)
		x.discovery.result = result
		assertListResponse(t, c.name, x.get("/anthropic/v1/models"), localOnly)
		if catalog != nil && catalog.released.Load() != 1 {
			t.Fatalf("%s: catalog released %d times", c.name, catalog.released.Load())
		}
		if x.log.count("snapshot.release") != 1 || x.log.count("catalog.use-after-release") != 0 {
			t.Fatalf("%s: events %q", c.name, x.log.list())
		}
	}
}

func TestDiscoveryEmptyAndCanceled(t *testing.T) {
	x := newHarness(t)
	x.registry.records = nil
	assertListResponse(t, "empty", x.get("/anthropic/v1/models"), `{"data":[],"has_more":false,"first_id":null,"last_id":null}`)

	canceled := func() provider.DiscoveryResult {
		return provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: provider.CapacityCanceled}
	}
	// Canceled discovery on a live request serves local-only, never empty.
	x = newHarness(t)
	x.discovery.result = canceled
	assertListResponse(t, "canceled live", x.get("/anthropic/v1/models"), localOnly)

	x = newHarness(t)
	x.discovery.result = canceled
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := x.do(ctx, httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil), "")
	if got.Body.Len() != 0 || len(got.Header()) != 0 {
		t.Fatalf("canceled discovery wrote status=%d headers=%v body=%q", got.Code, got.Header(), got.Body.String())
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "discovery", "snapshot.release", "body.invalidate")
}

func TestDiscoveryLocalOnlyIsBounded(t *testing.T) {
	x := newHarness(t)
	x.maxList = len(localOnly) - 1
	got := x.get("/anthropic/v1/models")
	if got.Code != 500 || strings.Contains(got.Body.String(), "claude-z") {
		t.Fatalf("oversized local-only list: status=%d body=%q", got.Code, got.Body.String())
	}
	x = newHarness(t)
	x.maxList = len(localOnly)
	assertListResponse(t, "exact bound", x.get("/anthropic/v1/models"), localOnly)
}

func TestRegistryReleaseOnDiscoveryPanic(t *testing.T) {
	x := newHarness(t)
	x.discovery.panics = true
	if got := x.get("/anthropic/v1/models"); got.panicked == nil {
		t.Fatal("discovery panic swallowed")
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "discovery", "snapshot.release", "body.invalidate")
}

func TestModelDetailLocalAliasAndNativePassthrough(t *testing.T) {
	x := newHarness(t)
	got := x.get("/anthropic/v1/models/claude-z")
	if got.Code != 200 || got.Body.String() != `{"id":"claude-z","type":"model"}` ||
		got.Header().Get("Content-Type") != "application/json" || got.Header().Get("Content-Length") != "32" {
		t.Fatalf("local detail status=%d headers=%v body=%q", got.Code, got.Header(), got.Body.String())
	}
	assertEvents(t, x.log.list(), "snapshot.acquire", "snapshot.release", "body.invalidate")

	for _, query := range []string{"?beta=true", "?x"} {
		x = newHarness(t)
		if got := x.get("/anthropic/v1/models/claude-z" + query); got.Code != 400 || len(x.detail.models) != 0 {
			t.Fatalf("local detail with query %q status=%d", query, got.Code)
		}
	}

	x = newHarness(t)
	if got := x.get("/anthropic/v1/models/claude-callable"); got.Code != 404 || len(x.detail.models) != 0 {
		t.Fatalf("callable non-advertised alias status=%d natives=%q", got.Code, x.detail.models)
	}

	for path, model := range map[string]string{
		"/anthropic/v1/models/claude-sonnet-9?beta=true": "claude-sonnet-9",
		"/anthropic/v1/models/claude%20x%25y":            "claude x%y",
		"/anthropic/v1/models/claude-%C3%A9":             "claude-é",
	} {
		x = newHarness(t)
		got := x.get(path)
		if got.Code != http.StatusTeapot || !slices.Equal(x.detail.models, []string{model}) {
			t.Fatalf("%s: status=%d models=%q", path, got.Code, x.detail.models)
		}
		assertEvents(t, x.log.list(), "snapshot.acquire", "detail.native", "snapshot.release", "body.invalidate")
	}
}

func TestModelDetailSegmentDecoding(t *testing.T) {
	for _, segment := range []string{".", "..", "%2E", "%2e%2E", "a%2Fb", "a%5Cb", "a%00", "a%01", "a%7F", "%20", "a%C2%85"} {
		x := newHarness(t)
		got := x.get("/anthropic/v1/models/" + segment)
		if got.Code != 400 || len(x.detail.models) != 0 || x.registry.acquired.Load() != 0 {
			t.Errorf("%q: status=%d natives=%q", segment, got.Code, x.detail.models)
		}
	}
	// Escapes net/http would refuse to parse are still rejected, and
	// decoding happens exactly once.
	for segment, want := range map[string]string{"%zz": "", "%2": "", "a%": "", "%2525": "%25", "b%2541": "b%41"} {
		model, ok := decodeModelSegment(segment)
		if ok != (want != "") || model != want {
			t.Errorf("decode %q = (%q, %v), want %q", segment, model, ok, want)
		}
	}
}
