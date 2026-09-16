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
		var fetched atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetched.Store(true)
			io.WriteString(w, strings.Repeat("x", 4097))
		}))
		defer server.Close()
		o := testOptions(server)
		o.Limits.BodyBytes = 4096
		if _, err := Capture(context.Background(), o); err == nil || !strings.Contains(err.Error(), "HTTP body exceeds byte limit") || !fetched.Load() {
			t.Fatalf("catalog bound was not exercised: fetched=%t error=%v", fetched.Load(), err)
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

func TestCaptureRedactsSecretKeysInCatalogAndSSE(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"models":[],"synthetic\u002daccess":"catalog"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Replace(toolSSE, `"status":"completed"`, `"status":"completed","synthetic-account":"sse"`, 1))
	}))
	defer server.Close()
	result, err := Capture(context.Background(), testOptions(server))
	if err != nil {
		t.Fatal(err)
	}
	files, err := result.Files()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"model-catalog.http.json", "responses-turn1.http.json", "responses-turn2.http.json"} {
		if bytes.Contains(files[name], []byte("synthetic-account")) || bytes.Contains(files[name], []byte("synthetic"+`\\u002daccess`)) {
			t.Fatalf("secret key escaped capture: %s", name)
		}
	}
}

func TestCaptureRecordsNonemptyContinuityEvidence(t *testing.T) {
	for _, value := range []string{`null`, `""`, `"synthetic-continuity"`} {
		t.Run(value, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, strings.ReplaceAll(toolSSE, `"synthetic-continuity"`, value))
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err != nil {
				t.Fatal(err)
			}
			files, err := result.Files()
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"capture-summary.json", "responses-turn1.http.json", "responses-turn2.http.json"} {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(files[name], &fields); err != nil {
					t.Fatal(err)
				}
				got, ok := fields["nonempty_encrypted_continuity_observed"]
				want := "false"
				if value == `"synthetic-continuity"` {
					want = "true"
				}
				if !ok || string(got) != want {
					t.Fatalf("missing/wrong continuity evidence in %s", name)
				}
			}
		})
	}
}

func TestSecondTurnValidatesAllToolResultLinkage(t *testing.T) {
	output := json.RawMessage(`[{"type":"function_call","name":"lookup","call_id":"call_one","arguments":"{}"}]`)
	for name, followup := range map[string]string{
		"missing_result":     `[{"role":"user","content":"continue"}]`,
		"missing_id":         `[{"type":"function_call_output","output":"done"}]`,
		"unknown_id":         `[{"type":"function_call_output","call_id":"call_other","output":"done"}]`,
		"escaped_unknown_id": `[{"type":"function_call_output","call_id":"call_\u006fther","output":"done"}]`,
		"duplicate_results":  `[{"type":"function_call_output","call_id":"call_one","output":"done"},{"type":"function_call_output","call_id":"${CALL_ID}","output":"again"}]`,
		"duplicate_field":    `[{"type":"function_call_output","call_id":"wrong","call_id":"call_one","output":"done"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := BuildSecondTurn([]byte(orderedRequest), output, []byte(followup)); err == nil {
				t.Fatal("accepted invalid tool linkage")
			}
		})
	}
	for _, id := range []string{`"call_one"`, `"call_\u006fne"`, `"${CALL_ID}"`, `"\u0024{CALL_ID}"`} {
		followup := `[{ "type":"function_call_output", "call_id":` + id + `, "output":"done" }]`
		got, err := BuildSecondTurn([]byte(orderedRequest), output, []byte(followup))
		if err != nil {
			t.Fatal(err)
		}
		wantID := id
		if strings.Contains(id, "CALL_ID") {
			wantID = `"call_one"`
		}
		if !bytes.Contains(got, []byte(`{ "type":"function_call_output", "call_id":`+wantID+`, "output":"done" }`)) {
			t.Fatal("substitution did not preserve decoded linkage/lexical bytes")
		}
	}
	got, err := BuildSecondTurn([]byte(orderedRequest), output, []byte(`[{"type":"function_call_output","call_\u0069d":"\u0024{CALL_ID}","output":"done"}]`))
	if err != nil || !bytes.Contains(got, []byte(`"call_\u0069d":"call_one"`)) {
		t.Fatal("decoded field-name span was not substituted")
	}
}

func TestCaptureInvalidToolResultStopsBeforeSecondPOST(t *testing.T) {
	for _, follow := range []string{`[{"type":"function_call_output","call_id":"other","output":"done"}]`, `[{"type":"function_call_output","call_id":"call_\u006fther","output":"done"}]`, `[{"role":"user","content":"continue"}]`, `[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"},{"type":"function_call_output","call_id":"${CALL_ID}","output":"again"}]`} {
		t.Run(follow, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, toolSSE)
			}))
			defer server.Close()
			o := testOptions(server)
			o.Followup = []byte(follow)
			if _, err := Capture(context.Background(), o); err == nil || posts.Load() != 1 {
				t.Fatalf("invalid linkage reached turn two: posts=%d error=%v", posts.Load(), err)
			}
		})
	}
}
