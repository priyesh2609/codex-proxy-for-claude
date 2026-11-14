package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// taggedTestMainPresent is set by the liveacceptance TestMain before m.Run;
// in an ordinary build it stays false.
var taggedTestMainPresent bool

// Crash-canary selectors understood only by the tagged TestMain; both are
// refused whenever the run is armed.
const (
	liveCrashCanaryEnv = "CODEX_PROXY_LIVE_CRASH_CANARY"
	liveCrashSecretEnv = "CODEX_PROXY_LIVE_CRASH_SECRET"
)

var liveTaggedFiles = []string{"gateway_live_test.go", "live_test.go", "live_testmain_test.go"}

// liveEnvironmentAllowlist is every environment variable a live entry point
// may read, by constant name or exact literal.
var liveEnvironmentAllowlist = map[string]bool{
	"GatewayArmingEnv": true, "GatewayProAuthFileEnv": true, "GatewayEvidenceStageEnv": true, "GatewayRoleEnv": true,
	"liveCrashCanaryEnv": true, "liveCrashSecretEnv": true,
	`"GOTRACEBACK"`: true, `"_CODEX_PROXY_PRIVACY_REEXEC"`: true, `"PATH"`: true, `"HOME"`: true,
}

// forbiddenLiveLiteral rejects any string literal that could select an
// Enterprise route or credential, the bare overflow alias, the normal port, or
// (outside the refusal guard itself) an unsafe Claude flag.
func forbiddenLiveLiteral(value string, refusalGuard bool) bool {
	lower := strings.ToLower(value)
	switch value {
	case "gpt", "gpt-ent", "enterprise", "Enterprise":
		return true
	}
	for _, fragment := range []string{"/s/", "gpt-ent", "gpt-claude-ent", "claude-gpt-ent", "enterprise:", "enterprise_auth", "enterprise-auth", "10001", "auth.json", "/.codex", "/.claude"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	if refusalGuard {
		return false
	}
	for _, fragment := range []string{"--bare", "dangerously-skip-permissions", "bypasspermissions", ".claude", "settings.json", "settings.local.json"} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

// liveRefusalGuards are the only functions allowed to name unsafe Claude
// flags or the global Claude settings files: the flag refusal and the
// settings preimage. restore and writeRestoredFile write only the paths that
// preimage recorded, and only for a model-only change (S115).
var liveRefusalGuards = map[string]bool{"validateClaudeCommand": true, "snapshotClaudeSettings": true}

// routeLiteral admits only the unpinned multi-provider route, health, the
// scripted slash commands, and fixed OS paths.
func routeLiteral(value string) bool {
	if !strings.HasPrefix(value, "/") || value == "/" {
		return true
	}
	for _, prefix := range []string{"/anthropic", "/health", "/model ", "/model", "/context", "/exit", "/private/tmp", "/dev/"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

type liveSource struct {
	name   string
	file   *ast.File
	tagged bool
}

func parseLiveSources(t *testing.T) []liveSource {
	t.Helper()
	fset := token.NewFileSet()
	var sources []liveSource
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, body, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		tagged := bytes.HasPrefix(body, []byte("//go:build liveacceptance\n"))
		for _, group := range file.Comments {
			if group.Pos() >= file.Package {
				break
			}
			for _, comment := range group.List {
				if strings.HasPrefix(comment.Text, "//go:build") && strings.Contains(comment.Text, "liveacceptance") && !(tagged && comment.Text == "//go:build liveacceptance") {
					t.Fatalf("%s uses a non-exact liveacceptance constraint", name)
				}
			}
		}
		if tagged || !strings.HasSuffix(name, "_test.go") {
			sources = append(sources, liveSource{name: name, file: file, tagged: tagged})
		}
	}
	body, err := os.ReadFile("../../cmd/gateway-acceptance/main.go")
	if err != nil {
		t.Fatal(err)
	}
	file, err := parser.ParseFile(fset, "cmd/gateway-acceptance/main.go", body, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	return append(sources, liveSource{name: "cmd/gateway-acceptance/main.go", file: file})
}

// TestLiveSurfaceHasNoEnterpriseOrOverflow enumerates, from the ordinary
// build, every live-tagged file and test, every environment read, and every
// string and integer literal reachable from the live entry point, the
// production acceptance package, and cmd/gateway-acceptance, and rejects any
// executable Enterprise route/auth path, bare overflow selector, port 10001,
// or unsafe Claude flag.
func TestLiveSurfaceHasNoEnterpriseOrOverflow(t *testing.T) {
	sources := parseLiveSources(t)
	var tagged, tests []string
	for _, source := range sources {
		if !source.tagged {
			continue
		}
		tagged = append(tagged, source.name)
		for _, decl := range source.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" {
				tests = append(tests, fn.Name.Name)
			}
		}
	}
	sort.Strings(tagged)
	if !slices.Equal(tagged, liveTaggedFiles) {
		t.Fatalf("live-tagged files = %v, want %v", tagged, liveTaggedFiles)
	}
	if !slices.Equal(tests, []string{"TestGatewayLiveAcceptance"}) {
		t.Fatalf("live-tagged tests = %v; TestGatewayLiveAcceptance must be the sole live entry point", tests)
	}

	var armingReads []string
	for _, source := range sources {
		var stack []ast.Node
		guard := ""
		ast.Inspect(source.file, func(node ast.Node) bool {
			if node == nil {
				if _, ok := stack[len(stack)-1].(*ast.FuncDecl); ok {
					guard = ""
				}
				stack = stack[:len(stack)-1]
				return true
			}
			parent := ast.Node(nil)
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			stack = append(stack, node)
			if fn, ok := node.(*ast.FuncDecl); ok {
				guard = fn.Name.Name
			}
			switch n := node.(type) {
			case *ast.BasicLit:
				switch n.Kind {
				case token.STRING:
					value, err := strconv.Unquote(n.Value)
					if err != nil {
						t.Errorf("%s: unparsable literal %s", source.name, n.Value)
						return true
					}
					if forbiddenLiveLiteral(value, liveRefusalGuards[guard]) {
						t.Errorf("%s: forbidden live literal %q", source.name, value)
					}
					if !routeLiteral(value) {
						t.Errorf("%s: unexpected route or path literal %q", source.name, value)
					}
				case token.INT:
					if n.Value == "10001" {
						binary, ok := parent.(*ast.BinaryExpr)
						if !ok || (binary.Op != token.EQL && binary.Op != token.NEQ) {
							t.Errorf("%s: port 10001 used outside a refusal comparison", source.name)
						}
					}
				}
			case *ast.CallExpr:
				selector, ok := n.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := selector.X.(*ast.Ident)
				if !ok || pkg.Name != "os" {
					return true
				}
				switch selector.Sel.Name {
				case "Setenv", "Unsetenv", "Clearenv":
					t.Errorf("%s: live surface mutates the process environment", source.name)
				case "Getenv", "LookupEnv":
					if len(n.Args) != 1 {
						t.Errorf("%s: malformed environment read", source.name)
						return true
					}
					var name string
					switch arg := n.Args[0].(type) {
					case *ast.Ident:
						name = arg.Name
					case *ast.BasicLit:
						name = arg.Value
					default:
						t.Errorf("%s: computed environment variable name", source.name)
						return true
					}
					if !liveEnvironmentAllowlist[name] {
						t.Errorf("%s: environment read %s is not an allowlisted arming or runtime input", source.name, name)
					}
					if source.tagged {
						armingReads = append(armingReads, name)
					}
				}
			}
			return true
		})
	}
	sort.Strings(armingReads)
	armingReads = slices.Compact(armingReads)
	if want := []string{`"GOTRACEBACK"`, `"_CODEX_PROXY_PRIVACY_REEXEC"`, "GatewayArmingEnv", "GatewayEvidenceStageEnv", "GatewayProAuthFileEnv", "GatewayRoleEnv", "liveCrashCanaryEnv", "liveCrashSecretEnv"}; !slices.Equal(armingReads, want) {
		t.Fatalf("live arming inputs = %v, want %v", armingReads, want)
	}
	for name, want := range map[string]string{GatewayArmingEnv: "CODEX_PROXY_GATEWAY_ACCEPTANCE", GatewayProAuthFileEnv: "CODEX_PROXY_PRO_AUTH_FILE", GatewayEvidenceStageEnv: "CODEX_PROXY_LIVE_EVIDENCE_STAGE"} {
		if name != want {
			t.Fatalf("arming variable renamed: %s", name)
		}
	}

	// The reused Phase 0 launcher argv never weakens permissions or auth.
	body, err := os.ReadFile("../phase0/secret_env.go")
	if err != nil {
		t.Fatal(err)
	}
	argv := regexp.MustCompile(`var probeClaudeArgv = \[\]string\{([^}]*)\}`).FindSubmatch(body)
	if argv == nil {
		t.Fatal("launcher argv not found")
	}
	for _, literal := range regexp.MustCompile(`"[^"]*"`).FindAll(argv[1], -1) {
		if forbiddenLiveLiteral(string(literal), false) || bytes.Contains(bytes.ToLower(literal), []byte("bypass")) || bytes.Contains(literal, []byte("--bare")) {
			t.Fatalf("launcher argv carries unsafe flag %s", literal)
		}
	}
}

// TestLiveRunnerIsOnlyTheIsolatedGatewayHarness proves the old historical
// dispatch and Pro diagnostic are gone rather than coexisting.
func TestLiveRunnerIsOnlyTheIsolatedGatewayHarness(t *testing.T) {
	t.Parallel()
	for _, name := range liveTaggedFiles {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"TestLiveAcceptance(", "TestLiveProPinnedDiagnostic", "RunArmed", "ConsumeArm", "RunEnterprise", "RunOverflow", "runPinned", "CODEX_PROXY_ACCEPTANCE_", "t.Skip"} {
			if strings.Contains(string(body), forbidden) {
				t.Fatalf("%s still contains %q", name, forbidden)
			}
		}
	}
}

// liveTestBinary returns a liveacceptance-tagged test binary: this process
// when it was built with the tag, otherwise a fresh unarmed compile.
func liveTestBinary(t *testing.T) string {
	t.Helper()
	if taggedTestMainPresent {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		return executable
	}
	binary := filepath.Join(t.TempDir(), "gateway-live.test")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-tags=liveacceptance", "-o", binary, ".")
	cmd.Env = withoutArming(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile live test binary: %v %s", err, out)
	}
	return binary
}

func withoutArming(environ []string) []string {
	var out []string
	for _, entry := range environ {
		if strings.HasPrefix(entry, GatewayArmingEnv+"=") || strings.HasPrefix(entry, GatewayProAuthFileEnv+"=") || strings.HasPrefix(entry, GatewayEvidenceStageEnv+"=") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// TestLiveCrashPrivacy runs the real tagged binary through its TestMain
// bootstrap: one GOTRACEBACK=none re-exec, a verified zero core limit, and
// fixed panic, fatal, and SIGQUIT output with no stack, no core file, and no
// raw canary byte, both raw and after the sanitizer.
func TestLiveCrashPrivacy(t *testing.T) {
	binary := liveTestBinary(t)
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	canary := "LIVE-CRASH-CANARY-" + hex.EncodeToString(random)
	type expectation struct {
		exact string
		code  int
	}
	cases := map[string]expectation{
		"limits":          {exact: "crash_canary limits_ok\n", code: 0},
		"panic":           {exact: "panic_suppressed\n", code: 2},
		"goroutine-panic": {exact: "", code: 2},
		"fatal":           {exact: "", code: 2},
		"sigquit":         {exact: "crash_canary ready\nsignal_quit\n", code: 3},
	}
	for mode, want := range cases {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			cmd := exec.CommandContext(ctx, binary, "-test.run=^$")
			cmd.Env = []string{liveCrashCanaryEnv + "=" + mode, liveCrashSecretEnv + "=" + canary, "GOTRACEBACK=crash"}
			cmd.Dir = dir
			out := &lockedBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if mode == "sigquit" {
				for !strings.Contains(out.String(), "crash_canary ready\n") {
					if ctx.Err() != nil {
						t.Fatal("canary never became ready")
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
					t.Fatal(err)
				}
			}
			err := cmd.Wait()
			code := 0
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			raw := out.String()
			if code != want.code {
				t.Fatalf("exit %d, want %d: %q", code, want.code, raw)
			}
			if raw != want.exact {
				t.Fatalf("output %q, want %q", raw, want.exact)
			}
			if strings.Contains(raw, canary) || strings.Contains(raw, "goroutine ") || strings.Contains(raw, ".go:") {
				t.Fatalf("crash output exposes canary or stack: %q", raw)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("crash left artifacts (core?) %v %v", files, err)
			}
			var sanitized bytes.Buffer
			status := SanitizeTestOutput(context.Background(), strings.NewReader(raw), &sanitized)
			if status == 0 || strings.Contains(sanitized.String(), canary) {
				t.Fatalf("sanitizer passed or leaked: %d %q", status, sanitized.String())
			}
		})
	}
	// The canary selector is refused outright when the run is armed.
	cmd := exec.Command(binary, "-test.run=^$")
	cmd.Env = []string{liveCrashCanaryEnv + "=limits", GatewayArmingEnv + "=1"}
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(out) != 0 {
		t.Fatalf("armed canary %v %q", err, out)
	}
}

// TestLiveRunnerIsUnreachableUnarmed runs the real tagged binary's sole live
// test without the exact arming value: it fails with the closed code before
// any stage, auth file, or process work, and never skips.
func TestLiveRunnerIsUnreachableUnarmed(t *testing.T) {
	binary := liveTestBinary(t)
	for _, arming := range []string{"", "0", "true", " 1", "1 "} {
		cmd := exec.Command(binary, "-test.run=^TestGatewayLiveAcceptance$", "-test.count=1")
		cmd.Env = []string{GatewayProAuthFileEnv + "=/nonexistent/source", GatewayEvidenceStageEnv + "=/nonexistent/stage"}
		if arming != "" {
			cmd.Env = append(cmd.Env, GatewayArmingEnv+"="+arming)
		}
		cmd.Dir = t.TempDir()
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("unarmed %q live test passed", arming)
		}
		var sanitized bytes.Buffer
		if SanitizeTestOutput(context.Background(), bytes.NewReader(out), &sanitized) == 0 ||
			!strings.Contains(sanitized.String(), "gateway_failure "+string(GatewayArmingRejected)) || strings.Contains(sanitized.String(), "unrecognized_output") {
			t.Fatalf("unarmed %q output %q sanitized %q", arming, out, sanitized.String())
		}
	}
}

// TestLiveAcceptanceWrapperContract statically checks the capture wrapper:
// strict mode, a phase-aware trap installed before any stage exists, three
// verified pre-built binaries, and exactly one paid pipeline that runs only
// TestGatewayLiveAcceptance straight into the sanitizer.
func TestLiveAcceptanceWrapperContract(t *testing.T) {
	body, err := os.ReadFile("../../scripts/run-live-acceptance.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(body)
	lines := strings.Split(script, "\n")
	if lines[0] != "#!/bin/bash" || lines[1] != "set -euo pipefail" {
		t.Fatal("wrapper must start with bash strict mode")
	}
	pipeline := `  CODEX_PROXY_GATEWAY_ACCEPTANCE=1 \
  CODEX_PROXY_PRO_AUTH_FILE="$gateway_auth_file" \
  CODEX_PROXY_LIVE_EVIDENCE_STAGE="$gateway_live_stage_dir" \
  GOTRACEBACK=none "$gateway_live_test_bin" \
    -test.run '^TestGatewayLiveAcceptance$' -test.count=1 -test.timeout=45m 2>&1 | \
  GOTRACEBACK=none "$gateway_sanitizer_bin" sanitize-test-output >&2
`
	if strings.Count(script, pipeline) != 1 {
		t.Fatal("wrapper does not contain exactly one literal paid pipeline")
	}
	for _, needle := range []string{"CODEX_PROXY_GATEWAY_ACCEPTANCE=", "CODEX_PROXY_PRO_AUTH_FILE=", "CODEX_PROXY_LIVE_EVIDENCE_STAGE=", "-test.run", "$gateway_live_test_bin\" \\"} {
		if strings.Count(script, needle) != 1 {
			t.Fatalf("wrapper uses %q outside the single paid pipeline", needle)
		}
	}
	lower := strings.ToLower(script)
	for _, forbidden := range []string{"10001", "enterprise", "gpt-ent", "/s/", "--bare", "dangerously", "bypasspermissions", "anthropic_api_key", "anthropic_auth_token", "go run ./cmd/gateway-acceptance live-evidence append", "eval ", "sh -c", "bash -c", "sudo", "curl", "wget", "/.claude", "settings.json"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("wrapper contains forbidden %q", forbidden)
		}
	}
	if regexp.MustCompile(`(?m)^\s*(gpt|model)\b`).MatchString(script) {
		t.Fatal("wrapper selects a model")
	}
	paid := strings.Index(script, pipeline)
	for _, before := range []string{"trap gateway_cleanup EXIT INT TERM HUP", "mktemp -d /private/tmp/codex-proxy-live-evidence.XXXXXX", "go test -c -tags=liveacceptance", "gateway_verify_binary \"$gateway_exec_stage_dir/gateway-live.test\"", "gateway_verify_binary \"$gateway_exec_stage_dir/gateway-acceptance\"", "gateway_verify_binary \"$gateway_exec_stage_dir/secret-scan\"", "gateway_phase=paid"} {
		at := strings.Index(script, before)
		if at < 0 || at > paid {
			t.Fatalf("wrapper lacks %q before the paid pipeline", before)
		}
	}
	if strings.Index(script, "trap gateway_cleanup") > strings.Index(script, "mktemp -d") {
		t.Fatal("cleanup trap is installed after the stage exists")
	}
	if !strings.Contains(script, `if [[ "$gateway_phase" != retained ]]; then`) {
		t.Fatal("cleanup is not phase-aware")
	}
	// The paid pipeline itself holds no toolchain, shell parser, or
	// unverified binary.
	for _, forbidden := range []string{"go test", "go run", "go build", "mise", "bash", " sh ", "env "} {
		if strings.Contains(pipeline, forbidden) {
			t.Fatalf("paid pipeline contains %q", forbidden)
		}
	}
	after := script[paid+len(pipeline):]
	if !strings.Contains(after, `gateway_phase=retained`) || strings.Index(after, "gateway_scan ") > strings.Index(after, "gateway_phase=retained") {
		t.Fatal("stage is retained before its scans")
	}
	syntax := exec.Command("bash", "-n", "../../scripts/run-live-acceptance.sh")
	if out, err := syntax.CombinedOutput(); err != nil {
		t.Fatalf("wrapper syntax: %v %s", err, out)
	}
	// Malformed invocations fail on grammar before any stage, compile, or
	// auth access.
	for _, args := range [][]string{{}, {"bogus"}, {"capture"}, {"capture", "--pro-auth-file", "relative/auth"}, {"capture", "--pro-auth-file"}, {"secret-scan", "--stage", "x"}} {
		cmd := exec.Command("../../scripts/run-live-acceptance.sh", args...)
		cmd.Env = withoutArming(os.Environ())
		out, err := cmd.CombinedOutput()
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 2 || string(out) != "run-live-acceptance: invalid_grammar\n" {
			t.Fatalf("wrapper %v: %v %q", args, err, out)
		}
	}
}

// lockedBuffer is a bytes.Buffer safe for a child's writer goroutine and a
// polling reader.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
