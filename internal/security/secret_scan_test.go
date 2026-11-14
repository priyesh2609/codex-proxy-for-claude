package security

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestNoSensitiveScannerInit(t *testing.T) {
	for _, path := range []string{"scanner.go", "../../cmd/secret-scan/main.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "init" {
				t.Fatal("scanner has initialization function")
			}
			if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.VAR {
				ast.Inspect(gen, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						t.Fatal("initialization call")
					}
					id, ok := sel.X.(*ast.Ident)
					if !ok || id.Name != "errors" || sel.Sel.Name != "New" {
						t.Fatal("sensitive scanner initialization")
					}
					return true
				})
			}
		}
		if strings.HasSuffix(path, "main.go") {
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" {
					first, ok := fn.Body.List[0].(*ast.IfStmt)
					if !ok {
						t.Fatal("bootstrap not first")
					}
					assign, ok := first.Init.(*ast.AssignStmt)
					if !ok {
						t.Fatal("bootstrap not first")
					}
					call, ok := assign.Rhs[0].(*ast.CallExpr)
					if !ok {
						t.Fatal("bootstrap not first")
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Bootstrap" {
						t.Fatal("bootstrap not first")
					}
				}
			}
		}
	}
}

func TestSecretScanBuildWrapperClosedEnvironmentAndCleanup(t *testing.T) {
	script, _ := filepath.Abs("../../scripts/run-secret-scan.sh")
	dir := t.TempDir()
	goTool := filepath.Join(dir, "go")
	// The compiler fixture emits a scanner that fails if caller credentials or
	// proxy configuration reach it. No real input bytes are needed by this test.
	created := filepath.Join(dir, "created-path")
	fixture := "#!/bin/sh\nprintf '%s' \"$3\" > \"" + created + "\"\n/bin/cp \"" + filepath.Join(dir, "scanner-fixture") + "\" \"$3\"\n"
	if os.WriteFile(goTool, []byte(fixture), 0700) != nil || os.WriteFile(filepath.Join(dir, "scanner-fixture"), []byte("#!/bin/sh\nif [ -n \"$OPENAI_API_KEY$HTTPS_PROXY\" ]; then printf 'detected\\n'; exit 1; fi\nprintf 'clean\\n'\n"), 0700) != nil {
		t.Fatal("fixture")
	}
	command := exec.Command("/bin/bash", script, "scan", "--repo", dir)
	command.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin", "OPENAI_API_KEY=synthetic-canary-wrapper-env", "HTTPS_PROXY=synthetic-canary-proxy")
	if out, err := command.CombinedOutput(); err != nil || string(out) != "clean\n" {
		t.Fatalf("wrapper: %v %s", err, out)
	}
	path, err := os.ReadFile(created)
	if err != nil || !strings.HasPrefix(string(path), "/private/tmp/codex-proxy-secret-scan.") {
		t.Fatal("missing owned scanner identity")
	}
	if _, err := os.Lstat(filepath.Dir(string(path))); !os.IsNotExist(err) {
		t.Fatal("scanner directory leaked")
	}
}

func TestSecretScannerCrashPrivacy(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	repo, err = filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	build := func(mode string) string {
		dir := t.TempDir()
		bin := filepath.Join(dir, "secret-scan")
		args := []string{"build", "-o", bin}
		if mode != "production" {
			source, err := os.ReadFile(filepath.Join(repo, "internal/security/scanner.go"))
			if err != nil {
				t.Fatal(err)
			}
			fault := `panic(string(b))`
			if mode == "fatal" {
				source = bytes.Replace(source, []byte("import ("), []byte("import (\n\"runtime\""), 1)
				fault = `runtime.SetFinalizer(string(b), func(){})`
			}
			needle := []byte("if err = s.ScanBytes(ctx, b); err != nil {")
			if bytes.Count(source, needle) != 1 {
				t.Fatal("overlay ownership boundary drift")
			}
			source = bytes.Replace(source, needle, append([]byte(fault+"\n"), needle...), 1)
			replacement := filepath.Join(dir, "scanner.go")
			if os.WriteFile(replacement, source, 0600) != nil {
				t.Fatal("overlay write")
			}
			overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(repo, "internal/security/scanner.go"): replacement}})
			path := filepath.Join(dir, "overlay.json")
			if os.WriteFile(path, overlay, 0600) != nil {
				t.Fatal("overlay metadata write")
			}
			args = append(args, "-overlay", path)
		}
		args = append(args, "./cmd/secret-scan")
		cmd := exec.Command("go", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("scanner test build failed: %v %s", err, out)
		}
		return bin
	}
	canary := []byte("SCANNER_" + "SYNTHETIC_CANARY_6f521bd8")
	for _, mode := range []string{"production", "panic", "fatal"} {
		bin := build(mode)
		t.Run(mode, func(t *testing.T) {
			root, _ := filepath.EvalSymlinks(t.TempDir())
			if os.WriteFile(filepath.Join(root, "fixture"), canary, 0600) != nil {
				t.Fatal("fixture write")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "scan", "--repo", root)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"GOTRACEBACK=crash"}
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatal("scanner crash did not terminate")
			}
			if bytes.Contains(out, canary) || bytes.Contains(out, []byte("goroutine ")) || bytes.Contains(out, []byte("scanner.go:")) || bytes.Contains(out, []byte("main.go:")) {
				t.Fatal("scanner crash leaked private material or stack")
			}
			if mode == "panic" && (err == nil || string(out) != "internal_failure\n") {
				t.Fatal("instrumented panic not closed")
			}
			if mode == "fatal" && (err == nil || len(out) != 0) {
				t.Fatal("instrumented runtime fatal not exercised")
			}
			if mode == "production" && (err == nil || string(out) != "detected\n") {
				t.Fatal("unmodified scanner failed canary detection")
			}
			entries, _ := os.ReadDir(cmd.Dir)
			if len(entries) != 0 {
				t.Fatal("scanner crash wrote artifact/core")
			}
		})
		if mode != "production" {
			continue
		}
		t.Run("reexec-failure", func(t *testing.T) {
			cmd := exec.Command(bin, "scan", "--repo", "/not-read")
			cmd.Env = []string{"GOTRACEBACK=crash", bootstrapMarker + "=1"}
			out, err := cmd.CombinedOutput()
			if err == nil || string(out) != "traceback_suppression_failed\n" {
				t.Fatal("unmodified bootstrap did not fail closed")
			}
		})
		for _, sig := range []syscall.Signal{syscall.SIGQUIT, syscall.SIGABRT} {
			t.Run(sig.String(), func(t *testing.T) {
				root, _ := filepath.EvalSymlinks(t.TempDir())
				payload := bytes.Repeat([]byte("closed-fixture-"), 1<<19)
				for _, name := range []string{"a", "b", "c", "d"} {
					if os.WriteFile(filepath.Join(root, name), payload, 0600) != nil {
						t.Fatal("signal fixture write")
					}
				}
				clear(payload)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bin, "scan", "--repo", root)
				cmd.Dir = t.TempDir()
				cmd.Env = []string{"GOTRACEBACK=none"}
				var out bytes.Buffer
				cmd.Stdout = &out
				cmd.Stderr = &out
				if cmd.Start() != nil {
					t.Fatal("signal fixture start")
				}
				time.Sleep(100 * time.Millisecond)
				_ = cmd.Process.Signal(sig)
				_ = cmd.Wait()
				if ctx.Err() != nil || strings.Contains(out.String(), "goroutine ") || strings.Contains(out.String(), "scanner.go:") || bytes.Contains(out.Bytes(), canary) {
					t.Fatal("unmodified signal privacy failed")
				}
				entries, _ := os.ReadDir(cmd.Dir)
				if len(entries) != 0 {
					t.Fatal("signal wrote artifact/core")
				}
			})
		}
	}
}

// makeTargetRecipes is the frozen, hermetic verification contract. Package
// lists, race flags, and counts are compared exactly; a regex that silently
// drops a required case is a contract change, not a refactor.
var makeTargetRecipes = map[string][]string{
	"fmt-check": {
		`@out="$$(mktemp)"; trap 'rm -f "$$out"' EXIT; \`,
		`git ls-files -z --cached --others --exclude-standard -- '*.go' | \`,
		`xargs -0 $(MISE) exec -- gofmt -l >"$$out"; test ! -s "$$out"`,
	},
	"vet":       {`$(GO) vet ./...`},
	"test":      {`$(GO) test -count=1 ./...`},
	"test-race": {`$(GO) test -race -count=1 ./...`},
	"test-repeat": {
		`$(GO) test -race -count=50 -timeout 60m \`,
		`./internal/contracts ./internal/transition ./internal/gateway \`,
		`./internal/anthropictransport ./internal/httpserver ./internal/modelregistry`,
	},
	"test-leaks": {
		`$(GO) test -count=20 \`,
		`./internal/contracts ./internal/transition ./internal/gateway \`,
		`./internal/anthropictransport ./internal/httpserver ./internal/phase0 \`,
		`-run 'Test(Leak|Convergence|Cancellation|CleanupAfterInjectedPanic|LimitListener|Idle|Downstream|ChildCleanup)'`,
	},
	"test-migrations": {`$(GO) test -count=1 ./internal/store -run '^TestMigration12'`},
	"test-fixtures": {
		`$(GO) test -count=1 \`,
		`./internal/phase0 ./internal/transition ./internal/gateway \`,
		`./internal/anthropictransport ./internal/surface \`,
		`-run 'Test(ProbeGatewayItems1To12|ProbeRunAggregation|MarkerGolden|Anchor|Discovery|Summary|Relay|Adapter)'`,
	},
	"secret-scan": {
		`./scripts/run-secret-scan.sh scan --repo "$$(pwd -P)"`,
		`$(GO) test -count=1 ./internal/security -run '^Test(NoDebugSurface|SecretScannerContract)$$'`,
	},
	"verify": {
		`$(MAKE) fmt-check`, `$(MAKE) vet`, `$(MAKE) test`, `$(MAKE) test-race`,
		`$(MAKE) test-repeat`, `$(MAKE) test-leaks`, `$(MAKE) test-migrations`,
		`$(MAKE) test-fixtures`, `$(MAKE) secret-scan`, `git diff --check`,
	},
}

// makeRecipes returns each target's recipe lines with the leading tab and
// continuation indentation removed.
func makeRecipes(t *testing.T, makefile string) map[string][]string {
	t.Helper()
	recipes := map[string][]string{}
	current := ""
	for _, line := range strings.Split(makefile, "\n") {
		switch {
		case strings.HasPrefix(line, "\t"):
			if current == "" {
				t.Fatalf("recipe line outside a target: %q", line)
			}
			recipes[current] = append(recipes[current], strings.TrimSpace(line))
		case line == "" || strings.HasPrefix(line, "#"):
			current = ""
		default:
			current = ""
			if name, rest, ok := strings.Cut(line, ":"); ok && !strings.ContainsAny(name, " =$.") && !strings.HasPrefix(rest, "=") && !strings.Contains(rest, "export") {
				current = name
				if _, dup := recipes[name]; dup {
					t.Fatalf("target %s defined twice", name)
				}
				recipes[name] = nil
			}
		}
	}
	return recipes
}

func TestMakeVerificationTargets(t *testing.T) {
	raw, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	recipes := makeRecipes(t, string(raw))
	for target, want := range makeTargetRecipes {
		got, ok := recipes[target]
		if !ok {
			t.Errorf("target %s is absent", target)
			continue
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("target %s recipe drifted:\n got %q\nwant %q", target, got, want)
		}
	}
	// Transitively, verify reaches only the frozen targets, and no reached
	// recipe may arm a live/paid run, touch the live port, or rewrite source.
	forbidden := []string{"liveacceptance", "run-phase0", "phase0-capture", "CODEX_PROXY_LIVE", "CODEX_PROXY_PHASE0", "ACCEPTANCE", "10001", "gofmt -w", "gofmt -s -w", "go fmt", "$(GO) fmt", "-update", "UPDATE_GOLDEN", "auth import", "codex-proxy serve", "curl", "claude "}
	seen := map[string]bool{}
	var visit func(string)
	visit = func(target string) {
		if seen[target] {
			return
		}
		seen[target] = true
		if _, frozen := makeTargetRecipes[target]; !frozen {
			t.Errorf("verification reaches unfrozen target %s", target)
		}
		for _, line := range recipes[target] {
			for _, bad := range forbidden {
				if strings.Contains(line, bad) {
					t.Errorf("target %s recipe contains forbidden %q", target, bad)
				}
			}
			if next, ok := strings.CutPrefix(line, "$(MAKE) "); ok {
				visit(strings.TrimSpace(next))
			}
		}
	}
	visit("verify")
	for target := range makeTargetRecipes {
		if !seen[target] {
			t.Errorf("verify does not run %s", target)
		}
	}
	// A variable assignment above the targets could arm a live test.
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		for _, bad := range []string{"liveacceptance", "CODEX_PROXY_LIVE", "10001"} {
			if strings.Contains(line, bad) {
				t.Errorf("Makefile line arms live acceptance: %q", line)
			}
		}
	}
}

// secretCanaries are assembled at run time so this source file never carries
// a whole credential-shaped literal of its own.
func secretCanaries() map[string][]byte {
	return map[string][]byte{
		"client-key":    []byte("cdx" + "_" + strings.Repeat("Q7", 16)),
		"anthropic-key": []byte("sk" + "-ant-" + strings.Repeat("z", 40)),
		"oauth-jwt":     []byte("ey" + "JhbGciOiJSUzI1NiJ9.ey" + "JzdWIiOiJjYW5hcnkifQ.c2lnbmF0dXJl"),
		"private-key":   []byte("-----BEGIN " + "RSA PRIVATE KEY-----"),
		"bearer":        []byte("Authorization: " + "Bearer " + strings.Repeat("k", 32)),
		"scanner":       []byte("SCANNER_" + "SYNTHETIC_CANARY_" + "a1b2c3d4"),
	}
}

// TestSecretScannerContract scans the representative artifact corpus: repo
// text and fixtures, SQLite database/WAL/SHM, diagnostics JSONL and Sentry
// payloads, bounded child output before it is zeroed, and generated test
// artifacts. Every planted auth/token/key/signature/prompt canary must be
// detected, and the same artifact without it must scan clean.
func TestSecretScannerContract(t *testing.T) {
	ctx := context.Background()
	// Prompt and signature material has no fixed shape; the controller hands
	// the scanner its exact bytes.
	prompt := []byte("prompt-canary-" + "7d0c5e1a9b")
	signature := []byte("sig-canary-" + "0f3e9a61c2")
	scanner := Scanner{Secrets: [][]byte{prompt, signature}}
	canaries := secretCanaries()
	canaries["prompt"] = prompt
	canaries["signature"] = signature

	artifacts := map[string]func(canary []byte) []byte{
		"fixtures/codex/stream.sse": func(c []byte) []byte {
			return append(append([]byte("event: response.output_text.delta\ndata: {\"delta\":\""), c...), "\"}\n\n"...)
		},
		"diagnostics/errors.jsonl": func(c []byte) []byte {
			return append(append([]byte(`{"class":"upstream_error","detail":"`), c...), "\"}\n"...)
		},
		"sentry/event.json": func(c []byte) []byte {
			return append(append([]byte(`{"exception":{"values":[{"value":"`), c...), `"}]}}`...)
		},
		"generated/test-artifact.txt": func(c []byte) []byte { return append([]byte("generated\n"), c...) },
	}
	// Credential JSON is recognized structurally only when the whole
	// artifact is JSON (an imported auth file or a Sentry event body).
	for name, body := range map[string]string{
		"credentials/auth.json": `{"tokens":{"refresh` + `_token":"synthetic-refresh"}}`,
		"sentry/envelope.json":  `{"extra":{"account` + `_id":"synthetic-account"}}`,
		"diagnostics/row.json":  `{"access` + `_token":{"value":"synthetic"}}`,
	} {
		t.Run("json/"+name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			full := filepath.Join(root, name)
			if os.MkdirAll(filepath.Dir(full), 0o700) != nil || os.WriteFile(full, []byte(`{"access`+`_token":"[REDACTED]"}`), 0o600) != nil {
				t.Fatal("corpus write")
			}
			if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != nil {
				t.Fatalf("exactly redacted credential JSON rejected: %v", err)
			}
			if os.WriteFile(full, []byte(body), 0o600) != nil {
				t.Fatal("corpus write")
			}
			if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != ErrSecretDetected {
				t.Fatalf("credential JSON not detected: %v", err)
			}
		})
	}
	for name, canary := range canaries {
		for path, render := range artifacts {
			t.Run(name+"/"+path, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				full := filepath.Join(root, path)
				if os.MkdirAll(filepath.Dir(full), 0o700) != nil {
					t.Fatal("corpus mkdir")
				}
				if os.WriteFile(full, render([]byte("closed-fixture")), 0o600) != nil {
					t.Fatal("corpus write")
				}
				if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != nil {
					t.Fatalf("clean artifact rejected: %v", err)
				}
				if os.WriteFile(full, render(canary), 0o600) != nil {
					t.Fatal("corpus write")
				}
				if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != ErrSecretDetected {
					t.Fatalf("planted canary not detected: %v", err)
				}
			})
		}
		// Bounded child output is scanned as bytes before the controller
		// zeroes it.
		output := append(append([]byte("child stdout\n"), canary...), '\n')
		if scanner.ScanBytes(ctx, output) != ErrSecretDetected {
			t.Errorf("%s: child output canary not detected", name)
		}
		clear(output)
		if err := scanner.ScanBytes(ctx, output); err != nil {
			t.Errorf("%s: zeroed child output rejected: %v", name, err)
		}
	}

	// A live WAL-mode database holds the canary in its WAL until checkpoint;
	// the database, WAL, and SHM are all scanned as raw bytes.
	t.Run("sqlite-wal-shm", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(root, "codex-proxy.db")
		db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode%28WAL%29")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`PRAGMA wal_autocheckpoint=0; CREATE TABLE request_log(detail TEXT)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO request_log VALUES ('closed')`); err != nil {
			t.Fatal(err)
		}
		if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != nil {
			t.Fatalf("clean database rejected: %v", err)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if _, err := os.Lstat(dbPath + suffix); err != nil {
				t.Fatalf("representative sqlite file %q missing", suffix)
			}
		}
		// SQLite record headers may precede text with a word byte, so the
		// boundary-checked client-key shape is not a reliable page canary;
		// unanchored token shapes and exact prompt bytes are.
		for _, canary := range [][]byte{canaries["anthropic-key"], prompt} {
			if _, err := db.Exec(`DELETE FROM request_log WHERE detail <> 'closed'`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO request_log VALUES (?)`, string(canary)); err != nil {
				t.Fatal(err)
			}
			if err := scanner.Scan(ctx, ScanOptions{Repo: root}); err != ErrSecretDetected {
				t.Fatalf("WAL canary not detected: %v", err)
			}
		}
	})
}
