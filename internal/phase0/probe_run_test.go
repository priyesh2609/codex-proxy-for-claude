package phase0

import (
	"codex-proxy-for-claude/internal/security"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type probeTrackedTransport struct {
	base  *http.Transport
	close func()
}

func (t *probeTrackedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(r)
}
func (t *probeTrackedTransport) CloseIdleConnections() { t.base.CloseIdleConnections(); t.close() }

func TestProbeRunNativeTransportClosesAfterJoinBeforeCleanup(t *testing.T) {
	for _, mode := range []string{"success", "error", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			o, hooks, _, _ := controllerFixture(t)
			var connections atomic.Int64
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"fixture":true}`) }))
			upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					connections.Add(1)
				}
				if state == http.StateClosed {
					connections.Add(-1)
				}
			}
			upstream.StartTLS()
			defer upstream.Close()
			base := upstream.Client().Transport.(*http.Transport).Clone()
			base.Proxy = nil
			base.TLSClientConfig = base.TLSClientConfig.Clone()
			base.TLSClientConfig.InsecureSkipVerify = true
			base.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
			}
			stop, joined := make(chan struct{}), make(chan struct{})
			go func() { defer close(joined); <-stop }()
			var once sync.Once
			defer func() { once.Do(func() { close(stop) }); <-joined; base.CloseIdleConnections() }()
			closed := 0
			var native *probePhase
			transport := &probeTrackedTransport{base: base, close: func() {
				closed++
				if native == nil || native.server.done != nil {
					t.Error("native client closed before server join")
				}
				if _, err := os.Stat(native.data); err != nil {
					t.Error("native client closed after data cleanup")
				}
				once.Do(func() { close(stop) })
				<-joined
			}}
			hooks.nativeHTTP = &http.Client{Transport: transport}
			drive := hooks.drive
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hooks.drive = func(ctx context.Context, p *probePhase) (*ownedOutput, error) {
				if p.mode == "native" {
					native = p
					if p.server.options.Capability.gateway.client != hooks.nativeHTTP {
						t.Fatal("native client not phase-owned")
					}
					response, err := hooks.nativeHTTP.Get(AnthropicOrigin + "/v1/models")
					if err != nil {
						return nil, err
					}
					io.Copy(io.Discard, response.Body)
					response.Body.Close()
					if mode == "error" {
						return nil, ErrProbeRejected
					}
					if mode == "cancel" {
						cancel()
						return nil, ErrProbeRejected
					}
				}
				return drive(ctx, p)
			}
			err := runProbe(ctx, o, hooks)
			if mode == "success" && err != nil || mode != "success" && err == nil {
				t.Fatal("unexpected probe result")
			}
			if closed != 1 {
				t.Fatal("native transport was not closed exactly once")
			}
			deadline := time.Now().Add(time.Second)
			for connections.Load() != 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if connections.Load() != 0 {
				t.Fatal("native provider connection survived phase")
			}
		})
	}
}

func TestSecretScanPhase0ShellUsesBoundPrebuiltScanner(t *testing.T) {
	o, _, _, _ := controllerFixture(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := "/private/tmp/codex-proxy-phase0-scanner." + o.Stage[len(o.Stage)-6:]
	// Reclaim the path from controllerFixture's own placeholder binding —
	// this test builds and binds a real secret-scan binary instead.
	if os.RemoveAll(dir) != nil || os.Remove("/private/tmp/codex-proxy-phase0-lifecycle."+dir[len(dir)-6:]) != nil {
		t.Fatal("reclaim fixture scanner")
	}
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	build := exec.Command("go", "build", "-o", binary, "./cmd/secret-scan")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test scanner: %v %s", err, output)
	}
	if os.Chmod(binary, 0700) != nil || security.PrepareScannerLifecycle(repo, o.Stage, binary) != nil || security.BindScanner(repo, o.Stage, binary) != nil {
		t.Fatal("scanner binding")
	}
	script, err := filepath.Abs("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/bash", script, "secret-scan", "--stage", o.Stage, "--repo", repo)
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "clean\n" {
		t.Fatalf("prebuilt scanner did not run: %v %q", err, output)
	}
	for _, args := range [][]string{{"--stage", "/tmp/" + filepath.Base(o.Stage), "--repo", repo}, {"--stage", o.Stage}, {"--stage", o.Stage, "--repo", "."}} {
		command = exec.Command("/bin/bash", append([]string{script, "secret-scan"}, args...)...)
		output, err = command.CombinedOutput()
		if err == nil || string(output) != "invalid_input\n" {
			t.Fatal("nonphysical or incomplete scanner arguments accepted")
		}
	}
}

func TestSecretScanPhase0ShellClosesScannerEnvironment(t *testing.T) {
	o, _, _, _ := controllerFixture(t)
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	dir := "/private/tmp/codex-proxy-phase0-scanner." + o.Stage[len(o.Stage)-6:]
	// Reclaim the path from controllerFixture's own placeholder binding —
	// this test binds its own closed-environment-detecting fixture instead.
	if os.RemoveAll(dir) != nil || os.Remove("/private/tmp/codex-proxy-phase0-lifecycle."+dir[len(dir)-6:]) != nil {
		t.Fatal("reclaim fixture scanner")
	}
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	fixture := []byte("#!/bin/sh\nif [ -n \"${PRIVATE_ENV_FIXTURE-}${HTTPS_PROXY-}${ANTHROPIC_API_KEY-}\" ]; then printf '%s\\n' detected; exit 1; fi\nprintf '%s\\n' clean\n")
	if os.WriteFile(binary, fixture, 0700) != nil || security.PrepareScannerLifecycle(repo, o.Stage, binary) != nil || security.BindScanner(repo, o.Stage, binary) != nil {
		t.Fatal("bound executable fixture")
	}
	script, _ := filepath.Abs("../../scripts/run-phase0.sh")
	command := exec.Command("/bin/bash", script, "secret-scan", "--repo", repo, "--stage", o.Stage)
	command.Env = append(os.Environ(), "PRIVATE_ENV_FIXTURE=private-canary", "HTTPS_PROXY=private-proxy", "ANTHROPIC_API_KEY=private-key")
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "clean\n" {
		t.Fatalf("scanner inherited caller environment: %v %q", err, output)
	}
}

func TestProbeRunShellCaptureRejectsBeforeAuth(t *testing.T) {
	script, err := filepath.Abs("../../scripts/run-phase0.sh")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/bash", script, "capture", "--listen", "127.0.0.1:10001", "--timeout", "30m", "--pro-auth-file", "/hermetic/nonexistent/auth.json", "--", "claude")
	output, err := command.CombinedOutput()
	if err == nil || string(output) != "invalid_input\n" {
		t.Fatalf("unsafe capture preflight: %v %q", err, output)
	}
}

func TestProbeRunShellCaptureFailureLeavesNoOwnedDirectories(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	help := filepath.Join(repo, "internal/claudecli/testdata/help-2.1.273.txt")
	child := "#!/bin/sh\ncase \"$1\" in\n--version) printf '%s\\n' '2.1.282 (Claude Code)' ;;\n--help) /bin/cat '" + help + "' ;;\n*) exit 99 ;;\nesac\n"
	if os.WriteFile(filepath.Join(fixture, "claude"), []byte(child), 0700) != nil {
		t.Fatal("fake Claude")
	}
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(fixture, "created-paths")
	goFixture := "#!/bin/sh\nprintf '%s\\n' \"$3\" >> '" + created + "'\nexec '" + goBinary + "' \"$@\"\n"
	if os.WriteFile(filepath.Join(fixture, "go"), []byte(goFixture), 0700) != nil {
		t.Fatal("compiler fixture")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	command := exec.Command("/bin/bash", filepath.Join(repo, "scripts/run-phase0.sh"), "capture", "--listen", address, "--timeout", "30m", "--pro-auth-file", filepath.Join(fixture, "absent-auth.json"), "--", "claude")
	command.Dir = repo
	command.Env = append(os.Environ(), "PATH="+fixture+":"+os.Getenv("PATH"))
	output, err := command.CombinedOutput()
	if err == nil || string(output) != "phase0_probe_rejected\n" {
		t.Fatalf("guarded capture failure: %v %q", err, output)
	}
	paths, err := os.ReadFile(created)
	if err != nil {
		t.Fatal("missing owned compiler paths")
	}
	outputs := strings.Fields(string(paths))
	if len(outputs) != 2 {
		t.Fatal("wrong compiler outputs")
	}
	scannerDir := filepath.Dir(outputs[0])
	suffix := scannerDir[len(scannerDir)-6:]
	for _, prefix := range []string{"codex-proxy-phase0.", "codex-proxy-phase0-native.", "codex-proxy-phase0-pro.", "codex-proxy-phase0-scanner.", "codex-proxy-phase0-scanner-tombstone.", "codex-proxy-phase0-lifecycle.", "codex-proxy-phase0-build."} {
		if _, err := os.Lstat("/private/tmp/" + prefix + suffix); !os.IsNotExist(err) {
			t.Fatal("owned capture directory survived")
		}
	}
}

func TestProbeRunOwnsExactToolFixtureBeforeServer(t *testing.T) {
	o, hooks, _, _ := controllerFixture(t)
	drive := hooks.drive
	hooks.drive = func(ctx context.Context, p *probePhase) (*ownedOutput, error) {
		if p.cwd == "" || p.fixture == "" || filepath.Dir(p.fixture) != p.cwd || filepath.Dir(p.cwd) != p.data {
			t.Fatal("controller tool fixture not isolated")
		}
		info, err := os.Stat(p.cwd)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatal("child cwd is not private")
		}
		content, err := os.ReadFile(p.fixture)
		if err != nil || string(content) != "PHASE0_FIXTURE_SENTINEL_7e54\n" {
			t.Fatal("nonsecret fixture unavailable")
		}
		gateway := p.server.options.Capability.gateway
		if gateway.tools == nil || gateway.tools.fixture != p.fixture || gateway.control == nil || gateway.control.generation != p.generation() {
			t.Fatal("server lacks controller-owned tool/arm policy")
		}
		return drive(ctx, p)
	}
	if err := runProbe(context.Background(), o, hooks); err != nil {
		t.Fatal(err)
	}
}

func TestProbeRunCancellationStillClassifiesChangedSource(t *testing.T) {
	o, hooks, _, _ := controllerFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hooks.drive = func(context.Context, *probePhase) (*ownedOutput, error) {
		if os.Chmod(o.ProAuthFile, 0644) != nil {
			t.Fatal("synthetic source chmod")
		}
		cancel()
		return nil, ErrProbeRejected
	}
	err := runProbe(ctx, o, hooks)
	if err == nil || err.Error() != "changed" {
		t.Fatal("cancellation bypassed final held-source verification")
	}
	entries, e := os.ReadDir(o.Stage)
	if e != nil || len(entries) != 0 {
		t.Fatal("changed-source cancellation left installable stage")
	}
}

func TestProbeRunShellDiscardLaterShell(t *testing.T) {
	f := newCompatFixture(t)
	dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("scanner dir")
	}
	t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' clean\n"), 0700) != nil || security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
		t.Fatal("bound scanner fixture")
	}
	script, _ := filepath.Abs("../../scripts/run-phase0.sh")
	command := exec.Command("/bin/bash", script, "discard", "--stage", f.stage)
	command.Dir = f.repo
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "verified\n" {
		t.Fatalf("later-shell discard: %v %q", err, output)
	}
	for _, path := range []string{f.stage, dir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("lifecycle owned directory retained")
		}
	}
}

func TestProbeRunShellLifecycleRecoveryBoundaries(t *testing.T) {
	for _, operation := range []string{"rollback", "finalize", "preinstall-reject"} {
		t.Run(operation, func(t *testing.T) {
			f := newCompatFixture(t)
			dir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
			if os.Mkdir(dir, 0700) != nil {
				t.Fatal("scanner dir")
			}
			t.Cleanup(func() { os.RemoveAll(dir); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + dir[len(dir)-6:]) })
			binary := filepath.Join(dir, "secret-scan")
			if os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' clean\n"), 0700) != nil || security.PrepareScannerLifecycle(f.repo, f.stage, binary) != nil || security.BindScanner(f.repo, f.stage, binary) != nil {
				t.Fatal("bound scanner fixture")
			}
			script, _ := filepath.Abs("../../scripts/run-phase0.sh")
			run := func(args ...string) error {
				command := exec.Command("/bin/bash", append([]string{script}, args...)...)
				command.Dir = f.repo
				output, err := command.CombinedOutput()
				if err == nil && string(output) != "verified\n" {
					t.Fatalf("nonclosed lifecycle output: %q", output)
				}
				return err
			}
			approval := f.approval
			if operation == "preinstall-reject" {
				approval = strings.Repeat("1", 40)
			}
			err := run("install", "--stage", f.stage, "--dest", testCompatPath, "--approval-commit", approval, "--expect-state-sha256", testSHA(testPending))
			// The real script uses the real clock. From the 2026-10-31T23:59:59Z
			// cutoff on, an epoch-1 install is permanently refused
			// (phase0_probe_rejected), so rollback and finalize can no longer be
			// reached end to end; the engine tests still cover them with a
			// fixed 2026-09-18 clock.
			expired := !time.Now().Before(lcCutoff)
			if operation == "preinstall-reject" || expired {
				if err == nil {
					t.Fatal("unapproved or post-cutoff install accepted")
				}
				assertState(t, f, testPending)
			} else {
				if err != nil {
					t.Fatalf("install failed: %v", err)
				}
				assertState(t, f, f.target)
				if _, err := os.Stat(filepath.Join(f.stage, "install-started.json")); err != nil {
					t.Fatal("installed checkpoint missing")
				}
				if run("discard", "--stage", f.stage) == nil {
					t.Fatal("post-marker stage discarded")
				}
				if _, err := os.Stat(binary); err != nil {
					t.Fatal("post-marker failure removed scanner")
				}
				if operation == "rollback" {
					if err := run("rollback", "--stage", f.stage, "--dest", testCompatPath, "--approval-commit", f.approval); err != nil {
						t.Fatalf("rollback failed: %v", err)
					}
					assertState(t, f, testPending)
				} else {
					if f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval) != nil {
						t.Fatal("evidence append")
					}
					testGit(t, f.repo, "add", ".")
					testGit(t, f.repo, "commit", "-qm", "fixture evidence")
					commit := testGit(t, f.repo, "rev-parse", "HEAD")
					if err := run("finalize", "--stage", f.stage, "--installed-state-sha256", testSHA(f.target), "--approval-commit", f.approval, "--evidence-commit", commit); err != nil {
						t.Fatalf("finalize failed: %v", err)
					}
				}
			}
			for _, path := range []string{f.stage, dir} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("completed/abandoned lifecycle left owned directory")
				}
			}
		})
	}
}

func controllerFixture(t *testing.T) (ProbeOptions, probeRunHooks, *[]string, *[]string) {
	t.Helper()
	f := newCompatFixture(t)
	if os.RemoveAll(f.stage) != nil || os.Mkdir(f.stage, 0700) != nil {
		t.Fatal("fresh stage")
	}
	// emitProbeStage now requires a durably bound R24 scanner lifecycle
	// journal for this exact stage identity before it will publish.
	scannerDir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(scannerDir, 0700) != nil {
		t.Fatal("scanner dir fixture")
	}
	t.Cleanup(func() {
		os.RemoveAll(scannerDir)
		os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + f.stage[len(f.stage)-6:])
	})
	scannerBinary := filepath.Join(scannerDir, "secret-scan")
	if os.WriteFile(scannerBinary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("scanner binary fixture")
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, scannerBinary) != nil || security.BindScanner(f.repo, f.stage, scannerBinary) != nil {
		t.Fatal("scanner binding fixture")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	auth := filepath.Join(dir, "source.json")
	jwt := func(claims string) string {
		return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
	}
	document := strings.Replace(syntheticAuth, "synthetic-access", jwt(fmt.Sprintf(`{"exp":%d}`, time.Now().Unix()+3600)), 1)
	document = strings.Replace(document, "synthetic-id", jwt(`{"plan_type":"pro"}`), 1)
	if os.WriteFile(auth, []byte(document), 0600) != nil {
		t.Fatal("auth fixture")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := l.Addr().String()
	l.Close()
	exchanges := matrixExchanges(t)
	var modes, dirs []string
	hooks := probeRunHooks{repo: f.repo, inspect: func(context.Context, ProbeOptions) error { return nil }, proHTTP: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "chatgpt.com" {
			t.Fatal("test provider origin drift")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-fixture","context_window":32768}]}`))}, nil
	})}, drive: func(ctx context.Context, p *probePhase) (*ownedOutput, error) {
		modes = append(modes, p.mode)
		dirs = append(dirs, p.data)
		if err := (security.Scanner{}).Scan(ctx, security.ScanOptions{Repo: p.data}); err != nil {
			t.Fatalf("phase tree scan before child: %v", err)
		}
		if p.server.generation != 1 {
			t.Fatal("driver ran without startup handshake")
		}
		for _, x := range exchanges {
			if x.Mode == p.mode {
				if err := p.observe(x); err != nil {
					return nil, err
				}
			}
		}
		p.key.Destroy()
		out := &ownedOutput{limit: 64}
		out.Write([]byte("fixture output"))
		return out, nil
	}}
	return ProbeOptions{Listen: listen, Stage: f.stage, ProAuthFile: auth, Command: []string{"claude"}, Timeout: time.Minute}, hooks, &modes, &dirs
}

func TestProbeRunControllerSequentialCleanupBeforeStage(t *testing.T) {
	o, hooks, modes, dirs := controllerFixture(t)
	err := runProbe(context.Background(), o, hooks)
	if err != nil {
		t.Fatalf("cross-mode controller failed: %v; phases=%v", err, modes)
	}
	if strings.Join(*modes, ",") != "native,pro" {
		t.Fatal("phase order drift")
	}
	for _, dir := range *dirs {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatal("owned phase tree survived capture")
		}
	}
	stage, err := lcLoadStage(context.Background(), o.Stage)
	if err != nil {
		t.Fatal("closed stage incomplete")
	}
	stage.dir.close()
}

func TestProbeRunControllerFailureDestroysOwnedMaterial(t *testing.T) {
	for _, failure := range []string{"child-error", "panic", "canceled", "canary", "source-changed", "gateway-rejected"} {
		t.Run(failure, func(t *testing.T) {
			o, hooks, _, dirs := controllerFixture(t)
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			var output *ownedOutput
			var alias []byte
			original := hooks.drive
			hooks.drive = func(ctx context.Context, p *probePhase) (*ownedOutput, error) {
				out, err := original(ctx, p)
				if err != nil {
					return out, err
				}
				output = out
				switch failure {
				case "child-error":
					return out, ErrProbeRejected
				case "panic":
					out.Destroy()
					panic("fixture-only")
				case "canceled":
					cancel()
				case "canary":
					out.Write([]byte("SCANNER_SYNTHETIC_CANARY_" + "01234567"))
					alias = out.bytes
				case "source-changed":
					if os.Chmod(o.ProAuthFile, 0644) != nil {
						t.Fatal("fixture mutation")
					}
				case "gateway-rejected":
					p.server.options.Capability.gateway.failed.Store(true)
				}
				return out, nil
			}
			if runProbe(parent, o, hooks) == nil {
				t.Fatal("failed controller emitted a stage")
			}
			if output != nil && len(output.bytes) != 0 {
				t.Fatal("owned output survived failed capture")
			}
			for _, b := range alias {
				if b != 0 {
					t.Fatal("output not zeroed")
				}
			}
			for _, dir := range *dirs {
				if _, err := os.Lstat(dir); !os.IsNotExist(err) {
					t.Fatal("owned data survived failed capture")
				}
			}
			entries, err := os.ReadDir(o.Stage)
			if err != nil || len(entries) != 0 {
				t.Fatal("failed stage is not empty")
			}
		})
	}
}

func guardedProbeOptions(t *testing.T) ProbeServeOptions {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return ProbeServeOptions{Listen: "127.0.0.1:11001", DataDir: dir, StartupIDFile: filepath.Join(dir, "startup-id"), ControllerID: "0123456789abcdef0123456789abcdef", Mode: "native", Origin: AnthropicOrigin, NoRefresh: true}
}

func TestProbeRunStageOnlyAfterCompleteProof(t *testing.T) {
	f := newCompatFixture(t)
	if err := os.RemoveAll(f.stage); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.stage, 0700); err != nil {
		t.Fatal(err)
	}
	proof, err := classifyProbe(matrixExchanges(t))
	if err != nil {
		t.Fatal(err)
	}
	for i := range proof.Items {
		invalid := proof
		invalid.Items[i] = false
		if emitProbeStage(context.Background(), f.repo, f.stage, invalid) == nil {
			t.Fatalf("item %d failure staged", i+1)
		}
		names, err := os.ReadDir(f.stage)
		if err != nil || len(names) != 0 {
			t.Fatal("failed classification wrote stage bytes")
		}
	}
	// R24: even a fully complete closed proof must not publish while no
	// durable scanner lifecycle journal is bound for this exact identity.
	if emitProbeStage(context.Background(), f.repo, f.stage, proof) == nil {
		t.Fatal("complete proof published without a bound scanner lifecycle journal")
	}
	if names, err := os.ReadDir(f.stage); err != nil || len(names) != 0 {
		t.Fatal("unbound publication attempt wrote stage bytes")
	}
	scannerDir := "/private/tmp/codex-proxy-phase0-scanner." + f.stage[len(f.stage)-6:]
	if os.Mkdir(scannerDir, 0700) != nil {
		t.Fatal("scanner dir fixture")
	}
	t.Cleanup(func() {
		os.RemoveAll(scannerDir)
		os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + f.stage[len(f.stage)-6:])
	})
	scannerBinary := filepath.Join(scannerDir, "secret-scan")
	if os.WriteFile(scannerBinary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("scanner binary fixture")
	}
	if security.PrepareScannerLifecycle(f.repo, f.stage, scannerBinary) != nil || security.BindScanner(f.repo, f.stage, scannerBinary) != nil {
		t.Fatal("scanner binding fixture")
	}
	if err = emitProbeStage(context.Background(), f.repo, f.stage, proof); err != nil {
		t.Fatalf("complete closed proof did not publish once bound: %v", err)
	}
	stage, err := lcLoadStage(context.Background(), f.stage)
	if err != nil {
		t.Fatalf("published stage fails production verification: %v", err)
	}
	defer stage.dir.close()
	names, err := os.ReadDir(f.stage)
	if err != nil || len(names) != 5 {
		t.Fatal("stage violated exact five-file grammar")
	}
}

func TestProbeRunGuard(t *testing.T) {
	valid := guardedProbeOptions(t)
	if err := ValidateProbeServe(valid); err != nil {
		t.Fatalf("controller-created guarded probe rejected: %v", err)
	}
	for name, mutate := range map[string]func(*ProbeServeOptions){
		"controller missing": func(o *ProbeServeOptions) { o.ControllerID = "" },
		"normal port":        func(o *ProbeServeOptions) { o.Listen = "127.0.0.1:10001" },
		"public":             func(o *ProbeServeOptions) { o.Listen = "0.0.0.0:11001" },
		"hostname":           func(o *ProbeServeOptions) { o.Listen = "localhost:11001" },
		"origin":             func(o *ProbeServeOptions) { o.Origin = "https://example.com" },
		"refresh":            func(o *ProbeServeOptions) { o.NoRefresh = false },
		"enterprise":         func(o *ProbeServeOptions) { o.Mode = "enterprise" },
		"startup outside":    func(o *ProbeServeOptions) { o.StartupIDFile = filepath.Join(filepath.Dir(o.DataDir), "outside") },
	} {
		t.Run(name, func(t *testing.T) {
			o := valid
			mutate(&o)
			if ValidateProbeServe(o) == nil {
				t.Fatal("unsafe probe accepted")
			}
		})
	}
	if err := os.Chmod(valid.DataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if ValidateProbeServe(valid) == nil {
		t.Fatal("nonprivate directory accepted")
	}
}

func TestProbeRunOneShotControllerCapability(t *testing.T) {
	o := guardedProbeOptions(t)
	cap, err := newProbeCapability(o)
	if err != nil {
		t.Fatalf("fresh controller capability rejected: %v", err)
	}
	defer cap.dir.close()
	wrong := o
	wrong.Mode = "pro"
	if cap.consume(wrong) == nil {
		t.Fatal("cross-mode capability accepted")
	}
	if err = cap.consume(o); err != nil {
		t.Fatal("exact controller capability rejected")
	}
	if cap.consume(o) == nil {
		t.Fatal("controller capability replay accepted")
	}
	if (*ProbeCapability)(nil).consume(o) == nil {
		t.Fatal("external caller obtained probe authority")
	}
	if err = os.WriteFile(filepath.Join(o.DataDir, "stale"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = newProbeCapability(o); err == nil {
		t.Fatal("nonfresh data directory obtained capability")
	}
}
