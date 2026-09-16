package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/store"
)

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

	withAPIKey := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
	withAPIKey.Header.Set("x-api-key", issued.Plaintext)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, withAPIKey)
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

	priority := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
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

func TestRequestIDPreservesIncomingAndGeneratesMissing(t *testing.T) {
	handler := httpserver.NewHandler(health.NewRegistry(), 1024)

	incoming := httptest.NewRequest(http.MethodGet, "/health", nil)
	incoming.Header.Set("X-Request-ID", "caller-request")
	incomingResponse := httptest.NewRecorder()
	handler.ServeHTTP(incomingResponse, incoming)
	if got := incomingResponse.Header().Get("X-Request-ID"); got != "caller-request" {
		t.Fatalf("incoming request id = %q", got)
	}

	generatedResponse := httptest.NewRecorder()
	handler.ServeHTTP(generatedResponse, httptest.NewRequest(http.MethodGet, "/health", nil))
	if got := generatedResponse.Header().Get("X-Request-ID"); len(got) != 26 {
		t.Fatalf("generated request id = %q, want 26-character ULID", got)
	}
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
