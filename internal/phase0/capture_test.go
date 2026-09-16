package phase0

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const orderedRequest = `{ "model":"synthetic-model", "instructions":"test", "input":[{"role":"user","content":"start"}], "store":false,"stream":true,"reasoning":{"effort":"medium","summary":"auto"}, "include":["reasoning.encrypted_content"], "prompt_cache_key":"synthetic-session" }`
const toolSSE = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"encrypted_content\":\"synthetic-continuity\"},{\"type\":\"function_call\",\"name\":\"lookup\",\"call_id\":\"call_synthetic\",\"arguments\":\"{}\"}],\"usage\":{\"input_tokens\":12,\"output_tokens\":3,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n"

func testOptions(server *httptest.Server) Options {
	auth, _ := ParseAuth([]byte(syntheticAuth))
	return Options{Subscription: "pro", Auth: auth, ResponsesURL: server.URL + "/responses", CatalogURL: server.URL + "/models?client_version=test", Request: []byte(orderedRequest), Followup: []byte(`[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"},{"role":"user","content":"continue"}]`), SessionID: "synthetic-session", Headers: http.Header{"Originator": []string{"phase0-test"}, "Openai-Beta": []string{"responses=experimental"}, "Version": []string{"test"}, "User-Agent": []string{"phase0-test"}}, Client: server.Client(), Limits: DefaultLimits(), Timeout: time.Second, AllowLoopback: true}
}

// Catches reordered request bytes, credential crossover, lost continuity and absent tool results.
func TestCaptureTwoTurnsAndRedactedDeterministicFixtures(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-access" || r.Header.Get("Chatgpt-Account-Id") != "synthetic-account" {
			t.Error("incorrect auth identity")
		}
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[{"slug":"synthetic-model","context_window":12345}]}`)
			return
		}
		if r.Method != "POST" || r.Header.Get("Session-Id") != "synthetic-session" || r.Header.Get("Thread-Id") != "synthetic-session" {
			t.Error("wrong method or session")
		}
		b, _ := io.ReadAll(r.Body)
		turn := calls.Add(1)
		if turn == 1 && string(b) != orderedRequest {
			t.Error("request bytes changed")
		}
		if turn == 2 {
			if !bytes.Contains(b, []byte(`"encrypted_content":"synthetic-continuity"`)) || !bytes.Contains(b, []byte(`"call_id":"call_synthetic","output":"done"`)) {
				t.Error("lost continuity or tool linkage")
			}
			if !bytes.HasPrefix(b, []byte(`{ "model":"synthetic-model", "instructions":"test", "input":`)) || !bytes.HasSuffix(b, []byte(` "prompt_cache_key":"synthetic-session" }`)) {
				t.Error("reordered surrounding fields")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "synthetic-cookie")
		io.WriteString(w, toolSSE)
	}))
	defer server.Close()
	result, err := Capture(context.Background(), testOptions(server))
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(result.Turns) != 2 {
		t.Fatal("wrong inference count")
	}
	first, err := result.Files()
	if err != nil {
		t.Fatal(err)
	}
	second, err := result.Files()
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range first {
		if !bytes.Equal(b, second[name]) {
			t.Error("nondeterministic serialization")
		}
		if !json.Valid(b) {
			t.Error("invalid fixture JSON")
		}
		for _, secret := range []string{"synthetic-access", "synthetic-refresh", "synthetic-id", "synthetic-account", "synthetic-cookie", "synthetic-continuity", "synthetic-session"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("secret escaped in %s: %s", name, secret)
			}
		}
	}
	var fixture Fixture
	if err := json.Unmarshal(first["responses-turn1.http.json"], &fixture); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(orderedRequest, "synthetic-session", "[REDACTED_SESSION_ID]", 1)
	if fixture.Request.BodyJSON != want {
		t.Fatalf("body JSON formatting not preserved: %q", fixture.Request.BodyJSON)
	}
	if fixture.Request.Headers["authorization"] == "" || fixture.Request.Headers["chatgpt-account-id"] == "" {
		t.Fatal("load-bearing header names lost")
	}
	if !bytes.Contains(first["capture-summary.json"], []byte("not_attempted/source_immutable")) {
		t.Fatal("refresh outcome absent")
	}
}

func TestCaptureStopsOnHTTPFailureAndRedactsDiagnostics(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(401)
		io.WriteString(w, `{"access_token":"synthetic-access","workspace_id":"workspace-secret","encrypted_content":"secret-continuity","message":"workspace-secret Bearer extra-secret"}`)
	}))
	defer server.Close()
	_, err := Capture(context.Background(), testOptions(server))
	if err == nil || calls.Load() != 1 {
		t.Fatal("HTTP error not fail closed")
	}
	for _, secret := range []string{"synthetic-access", "workspace-secret", "secret-continuity", "extra-secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("error diagnostic leaks")
		}
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatal("status omitted")
	}
}

func TestCaptureBoundsBodiesAndCancelsBlockedNetwork(t *testing.T) {
	t.Run("oversized_catalog", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, strings.Repeat("x", 128)) }))
		defer server.Close()
		o := testOptions(server)
		o.Limits.BodyBytes = 64
		if _, err := Capture(context.Background(), o); err == nil {
			t.Fatal("accepted oversized catalog")
		}
	})
	for _, mode := range []string{"deadline", "cancellation", "SSE_deadline"} {
		t.Run(mode, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "SSE_deadline" && r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				if mode == "SSE_deadline" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				entered <- struct{}{}
				<-r.Context().Done()
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := testOptions(server)
			o.Timeout = 50 * time.Millisecond
			if mode == "cancellation" {
				go func() { <-entered; cancel() }()
			}
			_, err := Capture(ctx, o)
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("not context error: %v", err)
			}
		})
	}
}

func TestCaptureRefusesCredentialOverridesAndRedirects(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/steal", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	for _, key := range []string{"Authorization", "Chatgpt-Account-Id", "Cookie", "Proxy-Authorization"} {
		o := testOptions(server)
		o.Headers.Set(key, "synthetic-secret")
		if _, err := Capture(context.Background(), o); err == nil {
			t.Fatal("accepted credential header")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("contacted server before validation")
	}
	if _, err := Capture(context.Background(), testOptions(server)); err == nil || calls.Load() != 1 {
		t.Fatal("followed redirect")
	}
}

func TestBuildSecondTurnRejectsMissingOrAmbiguousToolCalls(t *testing.T) {
	for _, output := range []string{`[]`, `[{"type":"function_call","call_id":"one"},{"type":"function_call","call_id":"two"}]`} {
		if _, err := BuildSecondTurn([]byte(orderedRequest), json.RawMessage(output), []byte(`[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"}]`)); err == nil {
			t.Fatal("accepted missing/ambiguous tool call")
		}
	}
	if _, err := BuildSecondTurn([]byte(orderedRequest), json.RawMessage(`[]`), []byte(`[{"role":"user","content":"continue"}]`)); err != nil {
		t.Fatal(err)
	}
}

func TestSecondTurnErrorCannotEchoEarlierContinuityOrCookie(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		if posts.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Set-Cookie", "auth_cookie=secret-cookie-value; Path=/; HttpOnly")
			io.WriteString(w, toolSSE)
			return
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"message":"echo synthetic-continuity secret-cookie-value"}`)
	}))
	defer server.Close()
	_, err := Capture(context.Background(), testOptions(server))
	if err == nil {
		t.Fatal("accepted failure")
	}
	if strings.Contains(err.Error(), "synthetic-continuity") || strings.Contains(err.Error(), "secret-cookie-value") {
		t.Fatalf("prior response secret leaked: %s", err)
	}
}

func TestCacheKeyRelationshipSurvivesRedaction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, toolSSE)
	}))
	defer server.Close()
	o := testOptions(server)
	o.Request = bytes.ReplaceAll(o.Request, []byte(`"prompt_cache_key":"synthetic-session"`), []byte(`"prompt_cache_key":"pro:synthetic-session"`))
	result, err := Capture(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	files, err := result.Files()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(files["capture-summary.json"], []byte(`"prompt_cache_key_relation": "subscription_prefixed_session"`)) {
		t.Fatal("redaction erased cache-key relationship")
	}
}
