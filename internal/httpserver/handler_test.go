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
