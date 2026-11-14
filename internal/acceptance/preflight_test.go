package acceptance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
)

func TestProbeRuntimeRequiresExactBoundedLoopbackEvidence(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/health" {
			t.Errorf("preflight request = %s %s", request.Method, request.URL.Path)
		}
		writer.Header().Set(httpserver.StartupIDHeader, testStartupID)
		writer.Header().Set(httpserver.ProRPMLimitHeader, "1")
		writer.Header().Set(httpserver.ProRPMUsedHeader, "0")
		writer.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(writer, healthBody)
	}))
	defer server.Close()

	state, err := ProbeRuntime(context.Background(), server.URL, testLimits())
	if err != nil {
		t.Fatalf("ProbeRuntime: %v", err)
	}
	if state.StartupID != testStartupID || state.ProRPMLimit != 1 || state.ProRPMUsed != 0 {
		t.Fatalf("runtime state = %#v", state)
	}
}

func TestProbeRuntimeRefusesRedirectTimeoutOversizeAndAmbiguousEvidence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler http.HandlerFunc
		limits  func() Limits
		want    ErrorCode
	}{
		{
			name: "redirect",
			handler: func(writer http.ResponseWriter, request *http.Request) {
				http.Redirect(writer, request, "/health", http.StatusTemporaryRedirect)
			},
			limits: testLimits, want: ErrorRedirect,
		},
		{
			name: "timeout",
			handler: func(_ http.ResponseWriter, request *http.Request) {
				select {
				case <-request.Context().Done():
				case <-time.After(250 * time.Millisecond):
				}
			},
			limits: func() Limits { value := testLimits(); value.RequestTimeout = 20 * time.Millisecond; return value }, want: ErrorTimeout,
		},
		{
			name: "oversized body",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				_, _ = fmt.Fprint(writer, strings.Repeat("x", 1024))
			},
			limits: func() Limits { value := testLimits(); value.MaxBodyBytes = 64; return value }, want: ErrorResponse,
		},
		{
			name: "missing startup",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set(httpserver.ProRPMLimitHeader, "1")
				writer.Header().Set(httpserver.ProRPMUsedHeader, "0")
				_, _ = fmt.Fprint(writer, `{"ok":true}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
		{
			name: "duplicate used",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				writer.Header().Add(httpserver.ProRPMUsedHeader, "0")
				_, _ = fmt.Fprint(writer, `{"ok":true}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
		{
			name: "legacy body without startup id",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				_, _ = fmt.Fprint(writer, `{"ok":true}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
		{
			name: "body startup id from another process",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				_, _ = fmt.Fprint(writer, `{"ok":true,"startup_id":"`+strings.Repeat("0", 32)+`"}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
		{
			name: "uppercase body startup id",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				_, _ = fmt.Fprint(writer, `{"ok":true,"startup_id":"`+strings.ToUpper(testStartupID)+`"}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
		{
			name: "unknown body field",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				_, _ = fmt.Fprint(writer, `{"ok":true,"startup_id":"`+testStartupID+`","providers":[]}`)
			},
			limits: testLimits, want: ErrorResponse,
		},
		{
			name: "invalid counters",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				validPreflightHeaders(writer.Header())
				writer.Header().Set(httpserver.ProRPMUsedHeader, "-1")
				_, _ = fmt.Fprint(writer, `{"ok":true}`)
			},
			limits: testLimits, want: ErrorEvidence,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			defer server.Close()
			_, err := ProbeRuntime(context.Background(), server.URL, test.limits())
			assertErrorCode(t, err, test.want)
		})
	}
}

func TestProbeRuntimeMakesExactlyOneRequest(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		validPreflightHeaders(writer.Header())
		_, _ = fmt.Fprint(writer, healthBody)
	}))
	defer server.Close()
	if _, err := ProbeRuntime(context.Background(), server.URL, testLimits()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("preflight requests = %d, want 1", calls.Load())
	}
}

func validPreflightHeaders(header http.Header) {
	header.Set(httpserver.StartupIDHeader, testStartupID)
	header.Set(httpserver.ProRPMLimitHeader, "1")
	header.Set(httpserver.ProRPMUsedHeader, "0")
}

// healthBody is the exact liveness body of the serving process whose startup
// header validPreflightHeaders sets.
var healthBody = `{"ok":true,"startup_id":"` + testStartupID + `"}`

// TestStartupIDPreflightMatchesTheRealHealthHandler binds the preflight to
// the real handler: header and body carry the same startup ID.
func TestStartupIDPreflightMatchesTheRealHealthHandler(t *testing.T) {
	t.Parallel()
	evidence, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) { return meter.RPMSnapshot{Limit: 3, Used: 1}, true })
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(httpserver.NewHandlerWithOptions(health.NewRegistry(), 1024, httpserver.HandlerOptions{RuntimeEvidence: evidence}))
	defer server.Close()
	state, err := ProbeRuntime(context.Background(), server.URL, testLimits())
	if err != nil {
		t.Fatalf("ProbeRuntime: %v", err)
	}
	if state.StartupID != evidence.StartupID() || state.ProRPMLimit != 3 || state.ProRPMUsed != 1 {
		t.Fatalf("runtime state = %#v", state)
	}
}
