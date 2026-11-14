package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/store"
)

func TestPanicRecoveryPrecommitWritesFixed500AndTerminatesOnce(t *testing.T) {
	var calls []bool
	handler := withRecovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		RegisterPanicTerminator(r.Context(), func(committed bool) { calls = append(calls, committed) })
		w.Header().Set("Content-Length", "999")
		w.Header().Set("anthropic-ratelimit-requests-remaining", "7")
		panic("SECRET_PANIC_VALUE sk-ant-canary")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil))
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "SECRET") ||
		!strings.Contains(response.Body.String(), `"api_error"`) {
		t.Fatalf("precommit panic response = %d %q", response.Code, response.Body.String())
	}
	if len(calls) != 1 || calls[0] {
		t.Fatalf("terminator calls = %v, want one precommit call", calls)
	}
	if response.Header().Get("anthropic-ratelimit-requests-remaining") != "" || response.Header().Get("Content-Length") == "999" {
		t.Fatalf("stale handler headers survived the fixed 500: %v", response.Header())
	}
}

func TestPanicRecoveryPostcommitAbortsWithoutFabricatedBytes(t *testing.T) {
	var calls []bool
	handler := withRecovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		RegisterPanicTerminator(r.Context(), func(committed bool) { calls = append(calls, committed) })
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: partial\n\n"))
		panic("after commit")
	}))
	response := httptest.NewRecorder()
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("post-commit panic re-raised %v, want http.ErrAbortHandler", recovered)
			}
		}()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil))
	}()
	if response.Body.String() != "data: partial\n\n" {
		t.Fatalf("post-commit bytes were fabricated: %q", response.Body.String())
	}
	if len(calls) != 1 || !calls[0] {
		t.Fatalf("terminator calls = %v, want one committed call", calls)
	}
}

func TestPanicRecoveryOverRealServerNeverLogsValue(t *testing.T) {
	var logged []string
	server := httptest.NewUnstartedServer(withRecovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("SECRET_PANIC_VALUE")
	})))
	server.Config.ErrorLog = newServerErrorLogger(func(code string, _ int) { logged = append(logged, code) }, nil)
	server.Start()
	defer server.Close()
	response, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d", response.StatusCode)
	}
	for _, entry := range logged {
		if entry != serverErrorCode {
			t.Fatalf("server log carried %q", entry)
		}
	}
}

func TestPanicRecoveryPostcommitPanicIsStillAudited(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithOptions(health.NewRegistry(), 1024, HandlerOptions{
		Keys: keys, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ping\n\n"))
			panic("after commit")
		}),
	})
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	request.Header.Set(LocalKeyHeader, issued.Plaintext)
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	var rows, status int
	if err := database.QueryRow(`SELECT count(*), coalesce(max(status), 0) FROM request_log`).Scan(&rows, &status); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || status != http.StatusOK {
		t.Fatalf("post-commit panic audit rows=%d status=%d, want 1 row at 200", rows, status)
	}

	// The same chain accepts X-Codex-Proxy-Key on the unpinned route and
	// refuses the legacy x-api-key there.
	ok := NewHandlerWithOptions(health.NewRegistry(), 1024, HandlerOptions{Keys: keys, Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})})
	for header, want := range map[string]int{LocalKeyHeader: http.StatusNoContent, "x-api-key": http.StatusUnauthorized} {
		request := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
		request.Header.Set(header, issued.Plaintext)
		response := httptest.NewRecorder()
		ok.ServeHTTP(response, request)
		if response.Code != want {
			t.Errorf("unpinned %s status = %d, want %d", header, response.Code, want)
		}
	}
}

// Relays rely on http.ResponseController reaching the real connection
// through every middleware wrapper (per-write deadlines, post-commit abort).
func TestPanicRecoveryResponseControllerReachesConnectionThroughChain(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	deadlineErr := make(chan error, 1)
	server := httptest.NewServer(NewHandlerWithOptions(health.NewRegistry(), 1024, HandlerOptions{
		Keys: keys, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			deadlineErr <- http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
			w.WriteHeader(http.StatusNoContent)
		}),
	}))
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/anthropic/v1/messages", strings.NewReader(`{}`))
	request.Header.Set(LocalKeyHeader, issued.Plaintext)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if err := <-deadlineErr; err != nil {
		t.Fatalf("SetWriteDeadline through the middleware chain = %v", err)
	}
}

type failingFlushWriter struct{ *httptest.ResponseRecorder }

func (failingFlushWriter) FlushError() error { return errors.New("downstream gone") }

func TestPanicRecoveryCommitTrackerPropagatesFlushError(t *testing.T) {
	handler := withRecovery(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err == nil {
			t.Error("downstream flush failure was swallowed by the commit tracker")
		}
	}))
	handler.ServeHTTP(failingFlushWriter{httptest.NewRecorder()}, httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil))
}

// The precommit fixed 500 drops what the panicking handler added but keeps
// the gateway's X-Request-ID, so the response still names its request_log
// row. Before, every header was deleted and the 500 carried no request ID.
func TestPanicRecoveryPrecommitKeepsGatewayRequestID(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithOptions(health.NewRegistry(), 1024, HandlerOptions{
		Keys: keys, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "999")
			w.Header().Set("anthropic-ratelimit-requests-remaining", "7")
			w.Header().Set(requestIDHeader, "handler-overwrite")
			panic("before commit")
		}),
	})
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	request.Header.Set(LocalKeyHeader, issued.Plaintext)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var logged string
	if err := database.QueryRow(`SELECT request_id FROM request_log`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusInternalServerError || response.Header().Get(requestIDHeader) != logged {
		t.Fatalf("precommit 500: status=%d X-Request-ID=%q, request_log request_id=%q",
			response.Code, response.Header().Get(requestIDHeader), logged)
	}
	if response.Header().Get("Content-Length") == "999" || response.Header().Get("anthropic-ratelimit-requests-remaining") != "" {
		t.Fatalf("handler headers survived the fixed 500: %v", response.Header())
	}
}

// RequestCompletion is emitted exactly once per protected request, including
// a post-commit panic that aborts the connection. That path used to record
// the audit row and re-panic before the completion, so the runtime log never
// saw a mid-stream panic.
func TestPanicRecoveryPostcommitPanicStillEmitsOneCompletion(t *testing.T) {
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	var events []RequestCompletion
	handler := NewHandlerWithOptions(health.NewRegistry(), 1024, HandlerOptions{
		Keys: keys, Recorder: meter.NewRecorder(database, meter.RecorderOptions{}),
		RequestComplete: func(event RequestCompletion) { events = append(events, event) },
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ping\n\n"))
			panic("after commit")
		}),
	})
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(`{}`))
	request.Header.Set(LocalKeyHeader, issued.Plaintext)
	response := httptest.NewRecorder()
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
			}
		}()
		handler.ServeHTTP(response, request)
	}()
	if len(events) != 1 || events[0].Status != http.StatusOK || events[0].ErrorType != "api_error" ||
		events[0].RequestID == "" || events[0].RequestID != response.Header().Get(requestIDHeader) {
		t.Fatalf("post-commit panic completions = %+v, want one 200/api_error event for request %q", events, response.Header().Get(requestIDHeader))
	}
}
