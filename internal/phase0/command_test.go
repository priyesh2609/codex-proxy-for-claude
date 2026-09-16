package phase0

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFixtureWritesAreRestrictiveAndRejectUnsafeTargets(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "new", "pro")
	files := map[string][]byte{"responses-turn1.http.json": []byte(`{"safe":true}`), "responses-turn2.http.json": []byte(`{"safe":true}`)}
	if err := writeFiles(out, files); err != nil {
		t.Fatal(err)
	}
	dir, _ := os.Stat(out)
	if dir.Mode().Perm() != 0700 {
		t.Fatal("unsafe directory mode")
	}
	for name, want := range files {
		path := filepath.Join(out, name)
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("incorrect persisted bytes")
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0600 {
			t.Fatal("unsafe file mode")
		}
	}
	if err := writeFiles(out, files); err == nil {
		t.Fatal("overwrote existing capture")
	}
	linked := filepath.Join(base, "linked")
	if err := os.Symlink(filepath.Join(base, "new"), linked); err != nil {
		t.Fatal(err)
	}
	if err := writeFiles(filepath.Join(linked, "escape"), files); err == nil {
		t.Fatal("followed directory symlink")
	}
	if err := writeFiles(filepath.Join(base, "bad"), map[string][]byte{"../escape.json": []byte(`{}`)}); err == nil {
		t.Fatal("accepted traversal filename")
	}
	if _, err := os.Stat(filepath.Join(base, "bad")); !os.IsNotExist(err) {
		t.Fatal("partially published failed capture")
	}
}

type loopbackTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt loopbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	endpoint := *req.URL
	endpoint.Scheme = rt.target.Scheme
	endpoint.Host = rt.target.Host
	copy.URL = &endpoint
	return rt.base.RoundTrip(copy)
}

func routeCLIToLoopback(t *testing.T, handler http.Handler) {
	t.Helper()
	server := httptest.NewServer(handler)
	target, _ := url.Parse(server.URL)
	original := http.DefaultTransport
	http.DefaultTransport = loopbackTransport{target, original}
	t.Cleanup(func() { http.DefaultTransport = original; server.Close() })
}

func validCLIArgs(t *testing.T) []string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"source.json": syntheticAuth, "request.json": orderedRequest, "followup.json": `[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"}]`} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"--subscription", "pro", "--auth-file", filepath.Join(base, "source.json"), "--catalog-url", "https://chatgpt.com/backend-api/models", "--responses-url", "https://chatgpt.com/backend-api/responses", "--request-file", filepath.Join(base, "request.json"), "--followup-file", filepath.Join(base, "followup.json"), "--output-dir", filepath.Join(base, "output"), "--session-id", "test-session"}
}

func setCLIArg(args []string, name, value string) {
	for i := 0; i < len(args)-1; i += 2 {
		if args[i] == name {
			args[i+1] = value
			return
		}
	}
	panic("test flag not present")
}

func TestCLIRejectsKnownAuthSecretsInOtherwiseValidInputs(t *testing.T) {
	for _, secret := range []string{"synthetic-access", "synthetic-refresh", "synthetic-id", "synthetic-account"} {
		for _, location := range []string{"header", "session", "catalog", "responses", "request_path", "followup_path", "output_path", "body_value", "body_key", "followup_body"} {
			t.Run(secret+"/"+location, func(t *testing.T) {
				var calls atomic.Int32
				routeCLIToLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(401)
					io.WriteString(w, `{"error":"unexpected network"}`)
				}))
				args := validCLIArgs(t)
				var base string
				for i := 0; i < len(args)-1; i += 2 {
					if args[i] == "--auth-file" {
						base = filepath.Dir(args[i+1])
					}
				}
				switch location {
				case "header":
					args = append(args, "--header", "originator=prefix-"+secret+"-suffix")
				case "session":
					setCLIArg(args, "--session-id", "prefix-"+secret)
				case "catalog":
					setCLIArg(args, "--catalog-url", "https://chatgpt.com/backend-api/models?client_version="+strings.ReplaceAll(secret, "-", "%2d"))
				case "responses":
					setCLIArg(args, "--responses-url", "https://chatgpt.com/backend-api/responses/"+secret)
				case "request_path":
					path := filepath.Join(base, secret)
					if err := os.WriteFile(path, []byte(orderedRequest), 0600); err != nil {
						t.Fatal(err)
					}
					setCLIArg(args, "--request-file", path)
				case "followup_path":
					path := filepath.Join(base, secret)
					if err := os.WriteFile(path, []byte(`[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"}]`), 0600); err != nil {
						t.Fatal(err)
					}
					setCLIArg(args, "--followup-file", path)
				case "output_path":
					setCLIArg(args, "--output-dir", filepath.Join(base, secret, "output"))
				case "body_value", "body_key", "followup_body":
					flagName := "--request-file"
					body := strings.Replace(orderedRequest, `"start"`, `"prefix-`+strings.ReplaceAll(secret, "-", `\u002d`)+`"`, 1)
					if location == "body_key" {
						body = strings.Replace(orderedRequest, `"instructions"`, `"`+strings.ReplaceAll(secret, "-", `\u002d`)+`"`, 1)
					}
					if location == "followup_body" {
						flagName = "--followup-file"
						body = `[{"role":"user","content":"` + secret + `"}]`
					}
					for i := 0; i < len(args)-1; i += 2 {
						if args[i] == flagName {
							if err := os.WriteFile(args[i+1], []byte(body), 0600); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				var out, diagnostic bytes.Buffer
				if RunCLI(context.Background(), args, &out, &diagnostic) == 0 {
					t.Fatal("accepted opaque credential material")
				}
				if calls.Load() != 0 || !strings.Contains(diagnostic.String(), "credential material is prohibited") {
					t.Fatalf("did not reject before network: calls=%d diagnostic=%s", calls.Load(), diagnostic.String())
				}
				if strings.Contains(out.String()+diagnostic.String(), secret) {
					t.Fatal("rejection leaked opaque credential")
				}
				if location == "output_path" {
					if _, err := os.Stat(filepath.Join(base, secret)); !os.IsNotExist(err) {
						t.Fatal("created a credential-bearing output path before rejection")
					}
				}
			})
		}
	}
}

func TestCLICompleteHeaderValidationAndHTTPErrorKeyRedaction(t *testing.T) {
	for _, name := range []string{"Authorization", "Chatgpt-Account-Id", "Cookie"} {
		t.Run(name, func(t *testing.T) {
			args := append(validCLIArgs(t), "--header", name+"=synthetic-secret")
			var out, diagnostic bytes.Buffer
			if RunCLI(context.Background(), args, &out, &diagnostic) == 0 || !strings.Contains(diagnostic.String(), "unsupported custom capture header") {
				t.Fatal("credential header branch not exercised")
			}
		})
	}
	for _, body := range []string{`{"synthetic-access":"invalid"}`, `{"synthetic\u002daccount":"invalid"}`, `{"synthetic-access":"invalid","synthetic-account":"invalid"}`} {
		t.Run(body, func(t *testing.T) {
			var calls atomic.Int32
			routeCLIToLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(401)
				io.WriteString(w, body)
			}))
			var out, diagnostic bytes.Buffer
			if RunCLI(context.Background(), validCLIArgs(t), &out, &diagnostic) == 0 || calls.Load() != 1 || !strings.Contains(diagnostic.String(), "HTTP status 401") {
				t.Fatal("HTTP error did not reach CLI")
			}
			if strings.Contains(out.String()+diagnostic.String(), "synthetic") {
				t.Fatalf("HTTP error key leaked to CLI: %s", diagnostic.String())
			}
		})
	}
}

func TestCLICompleteCapturePublishesOnlyRedactedFixtures(t *testing.T) {
	var requests atomic.Int32
	routeCLIToLoopback(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/backend-api/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, toolSSE)
	}))
	args := validCLIArgs(t)
	var out, diagnostic bytes.Buffer
	if RunCLI(context.Background(), args, &out, &diagnostic) != 0 || requests.Load() != 3 {
		t.Fatalf("valid capture failed: requests=%d diagnostic=%s", requests.Load(), diagnostic.String())
	}
	var output string
	for i := 0; i < len(args)-1; i += 2 {
		if args[i] == "--output-dir" {
			output = args[i+1]
		}
	}
	entries, err := os.ReadDir(output)
	if err != nil || len(entries) != 4 {
		t.Fatal("capture did not atomically publish four fixtures")
	}
	for _, entry := range entries {
		b, err := os.ReadFile(filepath.Join(output, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"synthetic-access", "synthetic-refresh", "synthetic-id", "synthetic-account", "synthetic-continuity", "synthetic-session", "test-session"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Fatal("CLI fixture leaked synthetic secret")
			}
		}
	}
}

func TestCLIRejectsSecretsAndErrorsWithoutEchoingInputs(t *testing.T) {
	for _, args := range [][]string{
		{"--header", "Authorization=Bearer synthetic-secret"},
		{"--header", "Cookie=synthetic-secret"},
		{"--timeout", "synthetic-secret"},
		{"--auth-file", "/synthetic-private-path", "--subscription", "pro"},
		{"--unknown-synthetic-secret"},
	} {
		var out, diagnostic bytes.Buffer
		if RunCLI(context.Background(), args, &out, &diagnostic) == 0 {
			t.Fatal("accepted invalid arguments")
		}
		if strings.Contains(out.String()+diagnostic.String(), "synthetic-") {
			t.Fatal("CLI echoed sensitive input")
		}
	}
	var out, diagnostic bytes.Buffer
	if RunCLI(context.Background(), []string{"--help"}, &out, &diagnostic) != 0 || !strings.Contains(out.String(), "--subscription") {
		t.Fatal("help unavailable")
	}
}
