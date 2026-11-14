package security

import (
	"bytes"
	"context"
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
