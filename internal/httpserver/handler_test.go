package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/store"
)

func TestRuntimeEvidenceHeadersAreLoopbackOnlySecretFreeAndProcessStable(t *testing.T) {
	var used atomic.Int64
	evidence, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) {
		return meter.RPMSnapshot{Limit: 1, Used: int(used.Load())}, true
	})
	if err != nil {
		t.Fatalf("NewRuntimeEvidence: %v", err)
	}
	if len(evidence.StartupID()) != 32 {
		t.Fatalf("startup ID length = %d", len(evidence.StartupID()))
	}
	statuses := health.NewRegistry()
	handler := httpserver.NewHandlerWithOptions(statuses, 1024, httpserver.HandlerOptions{RuntimeEvidence: evidence})

	healthRequest := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthRequest.RemoteAddr = "127.0.0.1:43210"
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, healthRequest)
	if health.Header().Get(httpserver.StartupIDHeader) != evidence.StartupID() ||
		health.Header().Get(httpserver.ProRPMLimitHeader) != "1" ||
		health.Header().Get(httpserver.ProRPMUsedHeader) != "0" {
		t.Fatalf("initial evidence headers = %#v", health.Header())
	}
	for _, forbidden := range []string{"authorization", "bearer", "account", "credential"} {
		if strings.Contains(strings.ToLower(health.Header().Get(httpserver.StartupIDHeader)), forbidden) {
			t.Fatalf("startup ID exposed forbidden material: %q", health.Header().Get(httpserver.StartupIDHeader))
		}
	}

	used.Store(1)
	secondHealthRequest := httptest.NewRequest(http.MethodGet, "/health", nil)
	secondHealthRequest.RemoteAddr = "[::1]:43211"
	secondHealth := httptest.NewRecorder()
	handler.ServeHTTP(secondHealth, secondHealthRequest)
	if secondHealth.Header().Get(httpserver.StartupIDHeader) != evidence.StartupID() || secondHealth.Header().Get(httpserver.ProRPMUsedHeader) != "1" {
		t.Fatalf("updated evidence headers = %#v", secondHealth.Header())
	}

	anthropicRequest := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	anthropicRequest.RemoteAddr = "127.0.0.1:43212"
	anthropic := httptest.NewRecorder()
	handler.ServeHTTP(anthropic, anthropicRequest)
	if anthropic.Header().Get(httpserver.StartupIDHeader) != evidence.StartupID() {
		t.Fatalf("Anthropic startup header = %q", anthropic.Header().Get(httpserver.StartupIDHeader))
	}
	if anthropic.Header().Get(httpserver.ProRPMLimitHeader) != "" || anthropic.Header().Get(httpserver.ProRPMUsedHeader) != "" {
		t.Fatalf("Anthropic response exposed limiter state: %#v", anthropic.Header())
	}

	remoteRequest := httptest.NewRequest(http.MethodGet, "/health", nil)
	remoteRequest.RemoteAddr = "192.0.2.10:43213"
	remoteRequest.Header.Set("X-Forwarded-For", "127.0.0.1")
	remote := httptest.NewRecorder()
	handler.ServeHTTP(remote, remoteRequest)
	for _, header := range []string{httpserver.StartupIDHeader, httpserver.ProRPMLimitHeader, httpserver.ProRPMUsedHeader} {
		if remote.Header().Get(header) != "" {
			t.Fatalf("non-loopback response exposed %s", header)
		}
	}

	readyRequest := httptest.NewRequest(http.MethodGet, "/ready", nil)
	readyRequest.RemoteAddr = "127.0.0.1:43214"
	ready := httptest.NewRecorder()
	handler.ServeHTTP(ready, readyRequest)
	for _, header := range []string{httpserver.StartupIDHeader, httpserver.ProRPMLimitHeader, httpserver.ProRPMUsedHeader} {
		if ready.Header().Get(header) != "" {
			t.Fatalf("non-health control response exposed %s", header)
		}
	}

	other, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) { return meter.RPMSnapshot{}, true })
	if err != nil {
		t.Fatal(err)
	}
	if other.StartupID() == evidence.StartupID() {
		t.Fatal("two serve-process evidence instances reused a startup ID")
	}
}

func TestHealthAndInitialReadiness(t *testing.T) {
	statuses := health.NewRegistry()
	handler := httpserver.NewHandler(statuses, 1024)

	healthResponse := httptest.NewRecorder()
	handler.ServeHTTP(healthResponse, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthResponse.Code != http.StatusOK || healthResponse.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("GET /health = %d %q", healthResponse.Code, healthResponse.Body.String())
	}

	readyResponse := httptest.NewRecorder()
	handler.ServeHTTP(readyResponse, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if readyResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /ready status = %d, want 503", readyResponse.Code)
	}
	var payload struct {
		OK        bool            `json:"ok"`
		Providers []health.Status `json:"providers"`
	}
	if err := json.Unmarshal(readyResponse.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.OK || len(payload.Providers) != 2 {
		t.Fatalf("GET /ready payload = %#v", payload)
	}
}

func TestAnthropicRoutesRequireClientKeyWithHeaderPriority(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithKeys(health.NewRegistry(), 1024, keys)

	for _, path := range []string{"/anthropic/v1/models", "/s/pro/anthropic/v1/messages", "/s/enterprise/anthropic/v1/models"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		assertAuthenticationError(t, response)
	}

	apiKey := httptest.NewRequest(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	apiKey.Header.Set("x-api-key", issued.Plaintext)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, apiKey)
	if response.Code == http.StatusUnauthorized {
		t.Fatal("valid x-api-key was rejected")
	}

	withBearer := httptest.NewRequest(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	withBearer.Header.Set("Authorization", "Bearer "+issued.Plaintext)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, withBearer)
	if response.Code == http.StatusUnauthorized {
		t.Fatal("valid bearer key was rejected")
	}

	priority := httptest.NewRequest(http.MethodGet, "/s/pro/anthropic/v1/models", nil)
	priority.Header.Set("x-api-key", "invalid")
	priority.Header.Set("Authorization", "Bearer "+issued.Plaintext)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, priority)
	assertAuthenticationError(t, response)
}

func TestMiddlewareRejectsMalformedUnknownAndRevokedKeysButLeavesOperationsOpen(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Revoke(context.Background(), issued.ID); err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithKeys(health.NewRegistry(), 1024, keys)

	requests := []*http.Request{
		httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil),
		httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil),
		httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil),
	}
	requests[0].Header.Set("Authorization", "Basic value")
	requests[1].Header.Set("x-api-key", "cdx_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	requests[2].Header.Set("x-api-key", issued.Plaintext)
	for _, request := range requests {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		assertAuthenticationError(t, response)
	}

	for _, path := range []string{"/health", "/ready", "/providers/auth"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code == http.StatusUnauthorized {
			t.Fatalf("operations path %s requires a client key", path)
		}
	}
}

func TestAuthenticationFailureLogsCanonicalEndpointWithoutPathTail(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{Recorder: recorder})
	secretTail := strings.Repeat("credential-shaped-path-tail", 64)
	request := httptest.NewRequest(http.MethodGet, "/s/enterprise/anthropic/v1/"+secretTail, nil)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var endpoint string
	if err := database.QueryRow(`SELECT incoming_endpoint FROM request_log`).Scan(&endpoint); err != nil {
		t.Fatal(err)
	}
	if endpoint != "/s/enterprise/anthropic/unknown" || strings.Contains(endpoint, secretTail) || len(endpoint) > 64 {
		t.Fatalf("incoming endpoint was not bounded and canonical: %q", endpoint)
	}
}

func assertAuthenticationError(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Type != "error" || payload.Error.Type != "authentication_error" || payload.Error.Message != "invalid api key" {
		t.Fatalf("unexpected authentication envelope: %#v", payload)
	}
}

func TestReadyWhenOneSubscriptionIsOK(t *testing.T) {
	statuses := health.NewRegistry()
	if err := statuses.Set("pro", "ok", "pro"); err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandler(statuses, 1024)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if response.Code != http.StatusOK || response.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("GET /ready = %d %q", response.Code, response.Body.String())
	}
}

func TestProvidersAuthReturnsBothSubscriptions(t *testing.T) {
	handler := httpserver.NewHandler(health.NewRegistry(), 1024)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/providers/auth", nil))
	var payload struct {
		Providers []health.Status `json:"providers"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || len(payload.Providers) != 2 {
		t.Fatalf("GET /providers/auth = %d %#v", response.Code, payload)
	}
}

func TestProvidersAuthIncludesInjectedOpenHalfOpenAndClosedBreakerStates(t *testing.T) {
	now := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	breaker, err := router.NewBreaker(router.BreakerOptions{Clock: func() time.Time { return now }, StrikeThreshold: 1})
	if err != nil {
		t.Fatal(err)
	}
	openTarget := router.TargetID("pro:gpt-5.5")
	halfTarget := router.TargetID("enterprise:gpt-5.5")
	for target, retry := range map[router.TargetID]time.Duration{openTarget: time.Hour, halfTarget: time.Second} {
		permit, ok := breaker.Attempt(target)
		if !ok {
			t.Fatalf("admit %s", target)
		}
		if _, ok := breaker.Strike(permit, router.FailureRateLimit, retry); !ok {
			t.Fatalf("strike %s", target)
		}
	}
	now = now.Add(2 * time.Second)
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{
		BreakerSnapshot: breaker.Snapshot,
		BreakerTargets:  []router.TargetID{openTarget, halfTarget, "pro:gpt-5.6-sol"},
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/providers/auth", nil))
	var payload struct {
		Breakers map[string]struct {
			State string `json:"state"`
		} `json:"breakers"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Breakers[string(openTarget)].State != "open" || payload.Breakers[string(halfTarget)].State != "half_open" || payload.Breakers["pro:gpt-5.6-sol"].State != "closed" {
		t.Fatalf("breakers=%#v", payload.Breakers)
	}
}

func TestRequestIDIgnoresCallerAndGeneratesFreshServerULIDs(t *testing.T) {
	handler := httpserver.NewHandler(health.NewRegistry(), 1024)

	first := requestIDResponse(t, handler, "caller-request")
	second := requestIDResponse(t, handler, "caller-request")
	if first == "caller-request" || second == "caller-request" {
		t.Fatalf("caller request ID was trusted: first=%q second=%q", first, second)
	}
	if first == second {
		t.Fatalf("two requests received the same server request ID %q", first)
	}
}

func TestRepeatedCallerRequestIDCanPersistTwoDistinctServerOutcomes(t *testing.T) {
	handler := httpserver.NewHandler(health.NewRegistry(), 1024)
	first := requestIDResponse(t, handler, "replayed-caller-id")
	second := requestIDResponse(t, handler, "replayed-caller-id")
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	recorder := meter.NewRecorder(database, meter.RecorderOptions{})
	rows := []meter.UsageRow{
		{RequestID: first, User: "u", Device: "d", Application: "a", Surface: meter.SurfaceAnthropic, Subscription: credentials.Pro, RequestedModel: "gpt", ActualModel: "first-model", ProviderUsage: canonical.ProviderUsage{InputTokens: 1}, Status: 200},
		{RequestID: second, User: "u", Device: "d", Application: "a", Surface: meter.SurfaceAnthropic, Subscription: credentials.Pro, RequestedModel: "gpt", ActualModel: "second-model", ProviderUsage: canonical.ProviderUsage{InputTokens: 2}, Status: 400},
	}
	for _, row := range rows {
		if !recorder.RecordUsage(context.Background(), row) {
			t.Fatalf("persist server request ID %q", row.RequestID)
		}
	}
	var count, distinctOutcomes int
	if err := database.QueryRowContext(context.Background(), `
SELECT count(*), count(DISTINCT actual_model || ':' || status) FROM usage_records`).Scan(&count, &distinctOutcomes); err != nil {
		t.Fatal(err)
	}
	if count != 2 || distinctOutcomes != 2 {
		t.Fatalf("persisted outcomes = rows:%d distinct:%d, want 2/2", count, distinctOutcomes)
	}
}

func requestIDResponse(t *testing.T, handler http.Handler, callerID string) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/health", nil)
	request.Header.Set("X-Request-ID", callerID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	requestID := response.Header().Get("X-Request-ID")
	if len(requestID) != 26 {
		t.Fatalf("generated request ID = %q, want 26-character ULID", requestID)
	}
	for index, character := range requestID {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", character) || (index == 0 && character > '7') {
			t.Fatalf("generated request ID = %q, want canonical ULID", requestID)
		}
	}
	return requestID
}

func TestBodyLimitRejectsOversizedRequestBeforeHandler(t *testing.T) {
	called := false
	downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	})
	handler := httpserver.WithBodyLimit(4, downstream)
	request := httptest.NewRequest(http.MethodPost, "/anything", bytes.NewBufferString("12345"))
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
	if called {
		t.Fatal("downstream handler was called for oversized body")
	}
}

type deliveredReader struct {
	reader    io.Reader
	delivered int
}

func (d *deliveredReader) Read(p []byte) (int, error) {
	n, err := d.reader.Read(p)
	d.delivered += n
	return n, err
}

// TestProtectedRoutesHandOnlyTheContextBodyViewDownstream proves that both
// pinned and unpinned protected routes read the request body from the
// connection exactly once and hand the Anthropic surface only the context
// BodyView: r.Body is http.NoBody, so no adapter can re-read or copy it.
func TestProtectedRoutesHandOnlyTheContextBodyViewDownstream(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawNoBody bool
	var viewed []byte
	surface := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawNoBody = r.Body == http.NoBody
		view, ok := httpserver.BodyFromContext(r.Context())
		if !ok {
			t.Error("protected request carries no body view")
			return
		}
		viewed, _ = io.ReadAll(view.Reader())
		w.WriteHeader(http.StatusNoContent)
	})
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{Keys: keys, Anthropic: surface})
	const payload = `{"model":"m","messages":[]}`
	for _, route := range []struct{ path, header string }{
		{"/anthropic/v1/messages", httpserver.LocalKeyHeader},
		{"/s/pro/anthropic/v1/messages", "x-api-key"},
		{"/s/enterprise/anthropic/v1/messages/count_tokens", "x-api-key"},
	} {
		sawNoBody, viewed = false, nil
		source := &deliveredReader{reader: strings.NewReader(payload)}
		request := httptest.NewRequest(http.MethodPost, route.path, source)
		request.Header.Set(route.header, issued.Plaintext)
		request.Header.Set("content-type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || !sawNoBody || string(viewed) != payload || source.delivered != len(payload) {
			t.Fatalf("%s: status=%d noBody=%v viewed=%q delivered=%d", route.path, response.Code, sawNoBody, viewed, source.delivered)
		}
	}
}

// TestGatewayMountsOnlyOnUnpinnedRoutes proves the multi-provider gateway
// serves only /anthropic/ while the hard-pinned /s/pro and /s/enterprise
// routes stay on the Codex-only handler, and that the gateway receives the
// admitted context body view and a recovery scope for its panic terminator.
func TestGatewayMountsOnlyOnUnpinnedRoutes(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	var served []string
	var terminated atomic.Int32
	mark := func(name string, panics bool) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body []byte
			if view, ok := httpserver.BodyFromContext(r.Context()); ok {
				body, _ = io.ReadAll(view.Reader())
			}
			scoped := httpserver.RegisterPanicTerminator(r.Context(), func(bool) { terminated.Add(1) })
			served = append(served, name+" "+r.Method+" "+r.URL.Path+" "+string(body)+" "+map[bool]string{true: "scoped", false: "unscoped"}[scoped])
			if panics {
				panic("gateway panic")
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	const payload = `{"model":"m"}`
	for _, tc := range []struct {
		method, path, header string
		want                 string
	}{
		{http.MethodPost, "/anthropic/v1/messages", httpserver.LocalKeyHeader, "gateway POST /anthropic/v1/messages " + payload + " scoped"},
		{http.MethodPost, "/anthropic/v1/messages/count_tokens", httpserver.LocalKeyHeader, "gateway POST /anthropic/v1/messages/count_tokens " + payload + " scoped"},
		{http.MethodGet, "/anthropic/v1/models", httpserver.LocalKeyHeader, "gateway GET /anthropic/v1/models  scoped"},
		{http.MethodPost, "/s/pro/anthropic/v1/messages", "x-api-key", "codex POST /s/pro/anthropic/v1/messages " + payload + " scoped"},
		{http.MethodGet, "/s/enterprise/anthropic/v1/models", "x-api-key", "codex GET /s/enterprise/anthropic/v1/models  scoped"},
	} {
		served = nil
		handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{
			Keys: keys, Anthropic: mark("codex", false), Gateway: mark("gateway", false)})
		var body io.Reader
		if tc.method == http.MethodPost {
			body = strings.NewReader(payload)
		}
		request := httptest.NewRequest(tc.method, tc.path, body)
		request.Header.Set(tc.header, issued.Plaintext)
		request.Header.Set("content-type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || len(served) != 1 || served[0] != tc.want {
			t.Fatalf("%s %s: status=%d served=%q want %q", tc.method, tc.path, response.Code, served, tc.want)
		}
	}

	// Gateway-only wiring never mounts the pinned routes on the gateway.
	served = nil
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{
		Keys: keys, Gateway: mark("gateway", false)})
	request := httptest.NewRequest(http.MethodPost, "/s/pro/anthropic/v1/messages", strings.NewReader(payload))
	request.Header.Set("x-api-key", issued.Plaintext)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || len(served) != 0 {
		t.Fatalf("pinned route without Codex handler: status=%d served=%q", response.Code, served)
	}

	// A precommit gateway panic is terminalized once through the registered
	// terminator and answered with the fixed 500 envelope.
	served = nil
	handler = httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{
		Keys: keys, Anthropic: mark("codex", false), Gateway: mark("gateway", true)})
	request = httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(payload))
	request.Header.Set(httpserver.LocalKeyHeader, issued.Plaintext)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || terminated.Load() != 1 ||
		!strings.Contains(response.Body.String(), `"api_error"`) {
		t.Fatalf("gateway panic: status=%d terminated=%d body=%q", response.Code, terminated.Load(), response.Body.String())
	}
}

// ---- Task 15: liveness, readiness, and the dispatch audit ----

func TestHealthBodyCarriesLoopbackStartupIDAndRejectsAnyQuery(t *testing.T) {
	evidence, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) { return meter.RPMSnapshot{}, true })
	if err != nil {
		t.Fatal(err)
	}
	if !httpserver.ValidStartupID(evidence.StartupID()) || httpserver.ValidStartupID(strings.ToUpper(evidence.StartupID())) ||
		httpserver.ValidStartupID(evidence.StartupID()[1:]) {
		t.Fatal("startup ID grammar")
	}
	readiness, err := health.NewReadiness(map[health.Component]health.Check{
		health.ComponentStorage:            func(context.Context) bool { return true },
		health.ComponentConfiguration:      func(context.Context) bool { return true },
		health.ComponentClientKeys:         func(context.Context) bool { return true },
		health.ComponentDispatcher:         func(context.Context) bool { return true },
		health.ComponentAnthropicTransport: func(context.Context) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{RuntimeEvidence: evidence, Readiness: readiness})
	get := func(target, remote string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, target, nil)
		request.RemoteAddr = remote
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := get("/health", "127.0.0.1:1234"); response.Code != http.StatusOK ||
		response.Body.String() != `{"ok":true,"startup_id":"`+evidence.StartupID()+`"}`+"\n" ||
		response.Header().Get(httpserver.StartupIDHeader) != evidence.StartupID() {
		t.Fatalf("loopback health = %d %q", response.Code, response.Body.String())
	}
	if response := get("/health", "192.0.2.10:1234"); response.Code != http.StatusOK || response.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("non-loopback health = %d %q", response.Code, response.Body.String())
	}
	for _, target := range []string{"/health?", "/health?=", "/health?x", "/health?x=1", "/ready?", "/ready?=", "/ready?verbose=1"} {
		response := get(target, "127.0.0.1:1234")
		if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "startup_id") || strings.Contains(response.Body.String(), "providers") {
			t.Fatalf("GET %s = %d %q, want local 400", target, response.Code, response.Body.String())
		}
	}
}

func TestReadinessOptionIsLocalAndProviderIndependent(t *testing.T) {
	statuses := health.NewRegistry()
	if err := statuses.Set("pro", "needs-reauth", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := statuses.Set("enterprise", "needs-reauth", ""); err != nil {
		t.Fatal(err)
	}
	var storageReady atomic.Bool
	storageReady.Store(true)
	readiness, err := health.NewReadiness(map[health.Component]health.Check{
		health.ComponentStorage:            func(context.Context) bool { return storageReady.Load() },
		health.ComponentConfiguration:      func(context.Context) bool { return true },
		health.ComponentClientKeys:         func(context.Context) bool { return true },
		health.ComponentDispatcher:         func(context.Context) bool { return true },
		health.ComponentAnthropicTransport: func(context.Context) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(statuses, 1024, httpserver.HandlerOptions{Readiness: readiness})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	want := `{"ok":true,"anthropic":{"status":"configured","auth":"per_request"},` +
		`"providers":[{"name":"pro","status":"needs-reauth","plan":"pro"},{"name":"enterprise","status":"needs-reauth"}]}` + "\n"
	if response.Code != http.StatusOK || response.Body.String() != want {
		t.Fatalf("ready with both Codex accounts needing reauth = %d %q", response.Code, response.Body.String())
	}
	storageReady.Store(false)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	want = `{"ok":false,"anthropic":{"status":"configured","auth":"per_request"},` +
		`"providers":[{"name":"pro","status":"needs-reauth","plan":"pro"},{"name":"enterprise","status":"needs-reauth"}],` +
		`"local":[{"component":"storage","status":"error"}]}` + "\n"
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != want {
		t.Fatalf("ready with failed storage = %d %q", response.Code, response.Body.String())
	}
}

// TestRequestAuditDispatchFieldsAreClosedAndAdapterReportWins proves the
// HTTP audit allowlist of the section-13 fields: only closed values survive
// into RequestCompletion, an adapter's dispatch report takes precedence
// over the terminal-event outcome, and a request that never reached
// dispatch keeps a null provider in the request log.
func TestRequestAuditDispatchFieldsAreClosedAndAdapterReportWins(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	issued, err := clientkeys.New(database).Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "a"})
	if err != nil {
		t.Fatal(err)
	}
	var completions []httpserver.RequestCompletion
	var scenario string
	gateway := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		switch scenario {
		case "closed":
			httpserver.SetRequestHandoff(ctx, "anthropic_to_openai", "generated", "none")
			httpserver.SetRequestTerminal(ctx, "stream_error", true)
			httpserver.SetRequestDispatch(ctx, httpserver.RequestDispatch{
				UpstreamRequestID: "req_ok", CommitState: "committed", TransportOutcome: "downstream_stall", ObserverOutcome: "overflow",
			})
			w.WriteHeader(http.StatusOK)
		case "invalid":
			httpserver.SetRequestHandoff(ctx, "sideways", "generated", "none")
			httpserver.SetRequestTerminal(ctx, "exploded", true)
			httpserver.SetRequestDispatch(ctx, httpserver.RequestDispatch{
				UpstreamRequestID: "req with spaces", CommitState: "maybe", TransportOutcome: "SECRET", ObserverOutcome: "x",
				CacheReadTokens: -1,
			})
			w.WriteHeader(http.StatusBadRequest)
		case "terminal only":
			httpserver.SetRequestTerminal(ctx, "upstream_error", false)
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	handler := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Gateway: gateway, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		RequestComplete: func(event httpserver.RequestCompletion) { completions = append(completions, event) },
	})
	serve := func(name string) httpserver.RequestCompletion {
		scenario = name
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{"model":"m"}`))
		request.Header.Set(httpserver.LocalKeyHeader, issued.Plaintext)
		request.Header.Set("content-type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), request)
		return completions[len(completions)-1]
	}
	got := serve("closed")
	if got.TransitionDirection != "anthropic_to_openai" || got.HandoffOutcome != "generated" || got.HandoffFailure != "none" ||
		got.TransportOutcome != "downstream_stall" || got.CommitState != "committed" || got.ObserverOutcome != "overflow" ||
		got.UpstreamRequestID != "req_ok" || got.ProviderKind != "" || got.AccountRoute != "" {
		t.Fatalf("closed completion = %+v", got)
	}
	got = serve("invalid")
	if got.TransitionDirection != "" || got.HandoffOutcome != "" || got.TransportOutcome != "" || got.CommitState != "" ||
		got.ObserverOutcome != "" || got.UpstreamRequestID != "" {
		t.Fatalf("invalid values survived: %+v", got)
	}
	got = serve("terminal only")
	if got.TransportOutcome != "upstream_error" || got.CommitState != "precommit" {
		t.Fatalf("terminal-derived completion = %+v", got)
	}
	rows, err := database.Query(`SELECT provider, account_route, subscription, cache_read_tokens FROM request_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var providerName, route, subscription *string
		var cacheRead int64
		if err := rows.Scan(&providerName, &route, &subscription, &cacheRead); err != nil {
			t.Fatal(err)
		}
		if providerName != nil || route != nil || subscription != nil || cacheRead != 0 {
			t.Fatalf("unattributed request logged a provider: %v %v %v %d", providerName, route, subscription, cacheRead)
		}
		count++
	}
	if count != 3 {
		t.Fatalf("request log rows = %d", count)
	}
}
