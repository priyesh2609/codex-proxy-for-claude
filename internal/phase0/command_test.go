package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/security"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProbeRunLifecycleScannerBlocksThenRemovesAfterDiscard(t *testing.T) {
	f := newCompatFixture(t)
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner fixture")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	controller := filepath.Join(t.TempDir(), "phase0-capture")
	for target, pkg := range map[string]string{binary: "./cmd/secret-scan", controller: "./cmd/phase0-capture"} {
		build := exec.Command("go", "build", "-o", target, pkg)
		build.Dir = "../.."
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build lifecycle fixture: %v %s", err, output)
		}
		if os.Chmod(target, 0700) != nil {
			t.Fatal("executable mode")
		}
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("scanner bind")
	}
	secret := filepath.Join(f.repo, "canary")
	if os.WriteFile(secret, []byte("cdx_"+strings.Repeat("Z", 32)), 0600) != nil {
		t.Fatal("fixture canary")
	}
	run := func() error {
		command := exec.Command(controller, "legacy-compat-stage-discard", "--stage", f.stage)
		command.Dir = f.repo
		return command.Run()
	}
	if run() == nil {
		t.Fatal("scanner detection did not block lifecycle deletion")
	}
	if _, err := os.Stat(filepath.Join(f.stage, "stage.json")); err != nil {
		t.Fatal("scan failure lost stage")
	}
	if _, err := os.Stat(binary); err != nil {
		t.Fatal("scan failure lost scanner")
	}
	if os.Remove(secret) != nil {
		t.Fatal("canary cleanup")
	}
	if err := run(); err != nil {
		t.Fatalf("clean discard failed: %v", err)
	}
	if _, err := os.Stat(f.stage); !os.IsNotExist(err) {
		t.Fatal("stage survives discard")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("bound scanner survives final successful scan/discard")
	}
}

func TestProbeRunLifecycleScannerPartialDiscardRecovery(t *testing.T) {
	f := newCompatFixture(t)
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public removed executable fixture"), 0700) != nil || security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("binding")
	}
	// Simulate the precise crash boundary after independent Task1 discard and
	// the already-authorized executable unlink, before binding unlink.
	if f.run("legacy-compat-stage-discard", "--stage", f.stage) != nil || os.Remove(binary) != nil {
		t.Fatal("partial teardown fixture")
	}
	controller := filepath.Join(t.TempDir(), "phase0-capture")
	build := exec.Command("go", "build", "-o", controller, "./cmd/phase0-capture")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	command := exec.Command(controller, "legacy-compat-stage-discard", "--stage", f.stage)
	command.Dir = f.repo
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("later shell teardown recovery: %v %s", err, output)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("partial scanner teardown not completed")
	}
}

// TestProbeRunLifecycleScannerTombstoneRecovery covers the R24 shape:
// TombstoneScanner already renamed the whole scanner directory away and
// recorded scanner_tombstoned, but a crash occurred before
// FinalizeScannerLifecycle removed the tombstone and journal. A later
// legacy-compat-stage-discard/finalize invocation, run purely because the
// scanner directory is now absent, must finish that teardown.
func TestProbeRunLifecycleScannerTombstoneRecovery(t *testing.T) {
	f := newCompatFixture(t)
	suffix := f.stage[len(f.stage)-6:]
	dir := "/private/tmp/codex-proxy-phase0-scanner." + suffix
	tombstone := "/private/tmp/codex-proxy-phase0-scanner-tombstone." + suffix
	journal := "/private/tmp/codex-proxy-phase0-lifecycle." + suffix
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.RemoveAll(tombstone); os.Remove(journal) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("binary fixture")
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("binding")
	}
	if security.MarkScannerScanPassed(f.repo, f.stage, binary) != nil {
		t.Fatal("scan_passed fixture")
	}
	// Independent Task 1 discard removes the plain stage, exactly like the
	// production sequence does before MarkScannerStageRemoved/Tombstone run.
	if f.run("legacy-compat-stage-discard", "--stage", f.stage) != nil {
		t.Fatal("stage discard fixture")
	}
	if security.MarkScannerStageRemoved(f.repo, f.stage, binary) != nil {
		t.Fatal("stage_removed fixture")
	}
	if security.TombstoneScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("tombstone fixture")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("tombstone fixture did not rename the scanner directory away")
	}
	controller := filepath.Join(t.TempDir(), "phase0-capture")
	build := exec.Command("go", "build", "-o", controller, "./cmd/phase0-capture")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	command := exec.Command(controller, "legacy-compat-stage-discard", "--stage", f.stage)
	command.Dir = f.repo
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("later shell tombstone recovery: %v %s", err, output)
	}
	for _, path := range []string{tombstone, journal} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("final lifecycle artifact survived: %s", path)
		}
	}
}

// TestProbeRunLifecycleRejectsUnbackedJournalOrTombstone proves the scanner
// directory being absent is never on its own read as a historical unbound
// Task 1 stage when a journal or tombstone for the same suffix is present in
// a shape that does not permit completion (e.g. a stage that has not really
// been removed yet, or a journal not yet in scanner_tombstoned).
func TestProbeRunLifecycleRejectsUnbackedJournalOrTombstone(t *testing.T) {
	f := newCompatFixture(t)
	suffix := f.stage[len(f.stage)-6:]
	dir := "/private/tmp/codex-proxy-phase0-scanner." + suffix
	journal := "/private/tmp/codex-proxy-phase0-lifecycle." + suffix
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove(journal) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("binary fixture")
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil {
		t.Fatal("prepare fixture")
	}
	// Journal exists but is still only "preparing"; the stage itself is
	// still present. Neither condition permits the tombstone-recovery path,
	// and the scanner directory being present at all means this test never
	// even reaches that branch — remove it to exercise the branch directly.
	if os.RemoveAll(dir) != nil {
		t.Fatal("remove scanner dir fixture")
	}
	controller := filepath.Join(t.TempDir(), "phase0-capture")
	build := exec.Command("go", "build", "-o", controller, "./cmd/phase0-capture")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	command := exec.Command(controller, "legacy-compat-stage-discard", "--stage", f.stage)
	command.Dir = f.repo
	if command.Run() == nil {
		t.Fatal("preparing-only journal with an absent scanner directory was accepted")
	}
}

func TestLegacyCompatCLIClosedDispatch(t *testing.T) {
	for _, verb := range []string{"legacy-compat", "legacy-compat-install", "legacy-compat-reprobe", "legacy-compat-disable", "legacy-compat-evidence-append", "legacy-compat-evidence-rollback-append", "legacy-compat-install-rollback", "legacy-compat-stage-discard", "legacy-compat-stage-finalize"} {
		var out, diagnostic bytes.Buffer
		code := RunCLI(context.Background(), []string{verb, "--auth-file", "untrusted-do-not-echo", "--stage", "untrusted-do-not-echo"}, &out, &diagnostic)
		if code != 1 || out.Len() != 0 || diagnostic.String() != "legacy compatibility operation rejected\n" {
			t.Fatalf("closed dispatch %s: %d %q %q", verb, code, out.String(), diagnostic.String())
		}
	}
}

// TestProbeScannerBindIsRetryableAfterPrepareOnlyCrash covers the exact
// crash window between a successful PrepareScannerLifecycle and the
// BindScanner call that follows it inside the "probe-scanner-bind" CLI
// handler: a retried invocation of the same command must still succeed
// rather than being rejected because the journal is already "preparing".
func TestProbeScannerBindIsRetryableAfterPrepareOnlyCrash(t *testing.T) {
	f := newCompatFixture(t)
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("binary fixture")
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil {
		t.Fatal("prepare fixture")
	}
	if state, err := security.ReadScannerLifecycle(f.repo, f.stage, binary); err != nil || state != security.ScannerPreparing {
		t.Fatalf("fixture not left in preparing state: %q %v", state, err)
	}
	var out, diagnostic bytes.Buffer
	if code := RunCLI(context.Background(), []string{"probe-scanner-bind", "--repo", f.repo, "--stage", f.stage, "--binary", binary}, &out, &diagnostic); code != 0 || out.String() != "bound\n" {
		t.Fatalf("retry after prepare-only crash was rejected: code=%d out=%q diagnostic=%q", code, out.String(), diagnostic.String())
	}
	if state, err := security.ReadScannerLifecycle(f.repo, f.stage, binary); err != nil || state != security.ScannerBound {
		t.Fatalf("bound state=%q err=%v", state, err)
	}
}

func TestProbeRunCLIClosedArguments(t *testing.T) {
	for _, args := range [][]string{{"probe-run"}, {"probe-run", "--listen", "127.0.0.1:10001", "--stage", "untrusted-do-not-echo", "--pro-auth-file", "untrusted-do-not-echo", "--", "claude"}, {"probe-run", "--listen", "127.0.0.1:11001", "--timeout", "31m", "--", "claude"}, {"probe-run", "--unknown", "untrusted-do-not-echo"}, {"probe-scanner-bind", "--repo", "untrusted-do-not-echo"}} {
		var out, diagnostic bytes.Buffer
		if code := RunCLI(context.Background(), args, &out, &diagnostic); code != 1 || out.Len() != 0 || diagnostic.String() != "phase0_probe_rejected\n" {
			t.Fatal("probe argument error escaped closed command boundary")
		}
	}
}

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
