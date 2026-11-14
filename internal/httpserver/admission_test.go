package httpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/health"
)

// Test keys are assembled at run time so the repository secret scanner never
// sees a whole cdx_ or sk-ant token literal.
var (
	validKey     = "cdx" + "_" + strings.Repeat("A", 32)
	unknownKey   = "cdx" + "_" + strings.Repeat("B", 32)
	upstreamAuth = "Bearer " + "sk" + "-ant-oauth-real"
	upstreamKey  = "sk" + "-ant-api-real"
)

type fakeKeys struct{ lookups int }

func (f *fakeKeys) Lookup(_ context.Context, token string) (*clientkeys.Record, error) {
	f.lookups++
	if token != validKey {
		return nil, errors.New("unknown")
	}
	return &clientkeys.Record{ID: "k", User: "u", Device: "d", Application: "a"}, nil
}

type readTrap struct{ read bool }

func (r *readTrap) Read([]byte) (int, error) { r.read = true; return 0, io.EOF }

func TestMultiProviderAuthRequiresExactlyOneLocalKeyAndStripsIt(t *testing.T) {
	cases := map[string]func(http.Header){
		"missing":       func(http.Header) {},
		"legacy x-api":  func(h http.Header) { h.Set("x-api-key", validKey) },
		"legacy bearer": func(h http.Header) { h.Set("Authorization", "Bearer "+validKey) },
		"duplicate":     func(h http.Header) { h.Add(LocalKeyHeader, validKey); h.Add(LocalKeyHeader, validKey) },
		"comma joined":  func(h http.Header) { h.Set(LocalKeyHeader, validKey+","+validKey) },
		"control":       func(h http.Header) { h.Set(LocalKeyHeader, validKey[:35]+"\x01") },
		"bad syntax":    func(h http.Header) { h.Set(LocalKeyHeader, "sk"+"-ant-"+validKey[7:]) },
		"empty":         func(h http.Header) { h.Set(LocalKeyHeader, "") },
		"unknown key":   func(h http.Header) { h.Set(LocalKeyHeader, unknownKey) },
	}
	for name, setup := range cases {
		keys := &fakeKeys{}
		trap := &readTrap{}
		handler := withClientKey(keys, nil, withBodyLimit(1024, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatalf("%s reached the handler", name)
		})))
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", trap)
		setup(request.Header)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized || trap.read {
			t.Errorf("%s: status %d, body read before auth=%v", name, response.Code, trap.read)
		}
		if name != "unknown key" && keys.lookups != 0 {
			t.Errorf("%s: malformed key reached lookup", name)
		}
	}

	var forwarded http.Header
	handler := withClientKey(&fakeKeys{}, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}"))
	request.Header.Set(LocalKeyHeader, validKey)
	request.Header.Set("Authorization", upstreamAuth)
	request.Header.Set("x-api-key", upstreamKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("valid local key status = %d", response.Code)
	}
	if forwarded.Get(LocalKeyHeader) != "" {
		t.Fatal("local key header was not removed before dispatch")
	}
	if forwarded.Get("Authorization") != upstreamAuth || forwarded.Get("x-api-key") != upstreamKey {
		t.Fatal("upstream Anthropic credentials were consumed as local auth")
	}
}

func TestPinnedAuthKeepsLegacyFormsOnly(t *testing.T) {
	for name, setup := range map[string]func(http.Header){
		"x-api-key": func(h http.Header) { h.Set("x-api-key", validKey) },
		"bearer":    func(h http.Header) { h.Set("Authorization", "Bearer "+validKey) },
	} {
		handler := withClientKey(&fakeKeys{}, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(LocalKeyHeader) != "" {
				t.Error("local key header reached a pinned handler")
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		request := httptest.NewRequest(http.MethodPost, "/s/pro/anthropic/v1/messages", strings.NewReader("{}"))
		setup(request.Header)
		request.Header.Set(LocalKeyHeader, "ignored")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Errorf("pinned %s status = %d", name, response.Code)
		}
	}
	handler := withClientKey(&fakeKeys{}, nil, http.NotFoundHandler())
	request := httptest.NewRequest(http.MethodPost, "/s/enterprise/anthropic/v1/messages", nil)
	request.Header.Set(LocalKeyHeader, validKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("pinned route accepted X-Codex-Proxy-Key alone: %d", response.Code)
	}
}

func TestProtectedSlotsReject429BeforeBodyAndReleaseOnReturn(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	slots := make(chan struct{}, 1)
	handler := withProtectedSlots(&admission{slots: slots}, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/anthropic/v1/messages" {
			close(entered)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}")))
	}()
	<-entered
	trap := &readTrap{}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", trap))
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "1" || trap.read {
		t.Fatalf("exhausted slot: status %d retry %q read %v", response.Code, response.Header().Get("Retry-After"), trap.read)
	}
	// GET discovery uses no body slot.
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("GET consumed a protected slot: %d", response.Code)
	}
	close(release)
	wg.Wait()
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/s/pro/anthropic/v1/messages/count_tokens", strings.NewReader("{}")))
	if response.Code != http.StatusNoContent || len(slots) != 0 {
		t.Fatalf("slot not released: status %d held %d", response.Code, len(slots))
	}
	// A protected non-POST request that carries a body also takes a slot.
	slots <- struct{}{}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/anthropic/v1/messages", strings.NewReader("{}")))
	<-slots
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("bodied PUT bypassed the slot gate: %d", response.Code)
	}
	func() {
		defer func() { _ = recover() }()
		withProtectedSlots(&admission{slots: slots}, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("x") })).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", nil))
	}()
	if len(slots) != 0 {
		t.Fatal("slot leaked by a panicking handler")
	}
}

// Only protected routes accept a body, read after the local key and the
// protected slot. An unauthenticated POST to any other path is answered
// without reading a byte; it used to be buffered up to max_request_body
// with no key and no slot, outside the section 11.1 R×P envelope.
func TestUnprotectedPathsNeverReadABody(t *testing.T) {
	handler := NewHandlerWithOptions(health.NewRegistry(), 1<<20, HandlerOptions{Keys: &fakeKeys{},
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if view, ok := BodyFromContext(r.Context()); !ok || view.Len() != 2 {
				t.Errorf("protected handler did not receive its body view")
			}
			w.WriteHeader(http.StatusNoContent)
		})})
	for path, want := range map[string]int{
		"/health": http.StatusMethodNotAllowed, "/ready": http.StatusMethodNotAllowed, "/nope": http.StatusNotFound,
		"/anthropicx/v1/messages": http.StatusNotFound, "/v1/messages": http.StatusNotFound,
	} {
		trap := &readTrap{}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, trap))
		if response.Code != want || trap.read {
			t.Errorf("POST %s (no key): status=%d body read=%v, want %d and no read", path, response.Code, trap.read, want)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}"))
	request.Header.Set(LocalKeyHeader, validKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("protected POST status=%d", response.Code)
	}
}

// Section 11.1 admission order on the real chain: the local key is checked
// before a protected slot is taken ("This order is never reversed"). With
// every slot held, an unknown key still gets 401, not 429, and never
// occupies a slot. Nothing tested the composed order.
func TestAdmissionChecksKeyBeforeTakingASlot(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	handler := NewHandlerWithOptions(health.NewRegistry(), 1<<20, HandlerOptions{Keys: &fakeKeys{}, ProtectedSlots: 1,
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			w.WriteHeader(http.StatusNoContent)
		})})
	done := make(chan struct{})
	go func() {
		defer close(done)
		request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}"))
		request.Header.Set(LocalKeyHeader, validKey)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	<-entered
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader("{}"))
	request.Header.Set(LocalKeyHeader, unknownKey)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	close(release)
	<-done
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key with every protected slot held: status=%d, want 401", response.Code)
	}
}
