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

// Catches unsafe diagnostic interpolation and unsupported JSON-as-stream fallback.
func TestUnexpectedResponsesMediaTypeHasOnlySafeDiagnosticShape(t *testing.T) {
	for _, test := range []struct {
		name, media, body, wantMedia, wantBody, wantFields string
		status                                             int
	}{
		{"json_completed", "Application/JSON; charset=utf-8; opaque=synthetic-header", `{"id":"synthetic-response-id","status":"completed","output":[],"usage":{},"synthetic-account":"secret-dynamic-key","message":"synthetic-access"}`, "application/json", "object", "id:string,message:string,output:array,status:string,usage:object", 200},
		{"json_error", "application/problem+json", `{"error":{"code":"synthetic-code","message":"synthetic-message"},"detail":null,"type":"synthetic-type"}`, "application/problem+json", "object", "detail:null,error:object,type:string", 200},
		{"html", "text/html; opaque=synthetic-header", `<html>synthetic-access synthetic-account Bearer synthetic-token</html>`, "text/html", "non_json", "none", 200},
		{"unknown_media", "application/synthetic-account", `{"synthetic-access":"synthetic-refresh"}`, "unrecognized", "object", "none", 200},
		{"invalid_media", "application/json; invalid=\"synthetic-header", `{"error":"synthetic-message"}`, "invalid", "object", "error:string", 200},
		{"missing_media", "", `["synthetic-id"]`, "missing", "array", "none", 200},
		{"truncated_json", "application/json", `{"error":"synthetic-id"`, "application/json", "non_json", "none", 200},
		{"http_error", "application/json", `{"error":{"message":"synthetic-message"},"message":"synthetic-account"}`, "application/json", "object", "error:object,message:string", 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				body, _ := io.ReadAll(r.Body)
				if string(body) != orderedRequest || r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("outbound streaming contract changed")
				}
				w.Header().Set("Content-Type", test.media)
				w.Header().Set("X-Diagnostic", "synthetic-header")
				w.WriteHeader(test.status)
				io.WriteString(w, test.body)
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err == nil || result != nil || posts.Load() != 1 {
				t.Fatal("accepted non-SSE transport or retried")
			}
			for _, part := range []string{"HTTP status ", "media_type=" + test.wantMedia, "json_kind=" + test.wantBody, "fields=" + test.wantFields} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("missing safe diagnostic %q in %s", part, err)
				}
			}
			if strings.Contains(err.Error(), "synthetic") || strings.Contains(err.Error(), "Bearer") || strings.Contains(err.Error(), "<html>") {
				t.Fatalf("diagnostic exposed content: %s", err)
			}
		})
	}
}

func TestUnexpectedResponsesDiagnosticsRemainBoundedAndCancellable(t *testing.T) {
	for _, mode := range []string{"oversized", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				if mode == "oversized" {
					io.WriteString(w, strings.Repeat("x", 4097))
					return
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			o := testOptions(server)
			o.Limits.BodyBytes = 4096
			o.Timeout = 50 * time.Millisecond
			_, err := Capture(context.Background(), o)
			if err == nil {
				t.Fatal("accepted unexpected response")
			}
			if !strings.Contains(err.Error(), "HTTP status 200") || !strings.Contains(err.Error(), "media_type=application/json") {
				t.Fatal("missing status/media diagnostic")
			}
			if mode == "oversized" && !strings.Contains(err.Error(), "body exceeds byte limit") {
				t.Fatal("diagnostic body not bounded")
			}
			if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("diagnostic read lost cancellation: %v", err)
			}
		})
	}
}

func TestCLIUnexpectedResponsesDiagnosticOmitsAllValues(t *testing.T) {
	var posts atomic.Int32
	routeCLIToLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json; boundary=synthetic-header")
		w.Header().Set("Location", "synthetic-location")
		io.WriteString(w, `{"error":{"message":"synthetic-message","code":"synthetic-code"},"synthetic-key":"synthetic-value","id":"synthetic-id"}`)
	}))
	var out, diagnostic bytes.Buffer
	if RunCLI(context.Background(), validCLIArgs(t), &out, &diagnostic) != 1 || posts.Load() != 1 {
		t.Fatal("unexpected CLI transport acceptance or retry")
	}
	if !strings.Contains(diagnostic.String(), "media_type=application/json") || !strings.Contains(diagnostic.String(), "fields=error:object,id:string") {
		t.Fatal("CLI safe diagnostic absent")
	}
	if strings.Contains(out.String()+diagnostic.String(), "synthetic") {
		t.Fatal("CLI diagnostic emitted value or dynamic key")
	}
}

func TestSSEMediaTypeParametersRemainSupported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		io.WriteString(w, toolSSE)
	}))
	defer server.Close()
	if _, err := Capture(context.Background(), testOptions(server)); err != nil {
		t.Fatal(err)
	}
}

func TestResponsesParsesStrictSSERegardlessOfMediaType(t *testing.T) {
	for _, media := range []string{"", "application/octet-stream", "application/json"} {
		t.Run(media, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				if media == "" {
					w.Header()["Content-Type"] = nil
				} else {
					w.Header().Set("Content-Type", media)
				}
				// Larger than the diagnostic prefix limit: parser must own the stream,
				// and diagnostic capture must neither pre-read nor truncate it.
				delta, _ := json.Marshal(map[string]string{"type": "response.output_text.delta", "delta": strings.Repeat("x", 70<<10)})
				io.WriteString(w, "data: "+string(delta)+"\n\n"+toolSSE)
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err != nil {
				t.Fatal(err)
			}
			if posts.Load() != 2 || len(result.Turns) != 2 {
				t.Fatal("SSE trace not completed")
			}
			for _, turn := range result.Turns {
				actual, present := turn.ResponseHeaders["content-type"]
				if media == "" && present || media != "" && actual != media {
					t.Fatal("actual response media type was fabricated or lost")
				}
				if len(turn.SSE) != 2 {
					t.Fatal("diagnostic capture consumed SSE bytes")
				}
			}
		})
	}
}

func TestResponsesRejectsNonSSEWithoutMediaTypeBeforeSecondPOST(t *testing.T) {
	for _, body := range []string{`{"status":"completed","output":[]}`, `<html>synthetic-secret</html>`, `synthetic-garbage`, "data: {\"type\":\"response.created\"}\n\n"} {
		t.Run(body, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				w.Header()["Content-Type"] = nil
				io.WriteString(w, body)
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err == nil || result != nil || posts.Load() != 1 {
				t.Fatal("invalid stream reached second POST")
			}
			if !strings.Contains(err.Error(), "diagnostic_scope=prefix") || !strings.Contains(err.Error(), "media_type=missing") {
				t.Fatal("safe parser diagnostic missing")
			}
			if strings.Contains(err.Error(), "synthetic") {
				t.Fatal("parse failure leaked a value")
			}
		})
	}
}

func TestDiagnosticPrefixIsBoundedWithoutShortWrites(t *testing.T) {
	var prefix diagnosticPrefix
	chunk := bytes.Repeat([]byte("x"), 1024)
	for range 256 {
		n, err := prefix.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatal("diagnostic capture truncated parser input")
		}
	}
	if len(prefix.body) != 64<<10 {
		t.Fatal("diagnostic prefix storage is not capped")
	}
}
