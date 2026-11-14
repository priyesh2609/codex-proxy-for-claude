//go:build darwin || linux

package security

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTracebackRuntimeObservableEnvironment(t *testing.T) {
	if mode := os.Getenv("TRACEBACK_STATE_HELPER"); mode != "" {
		if mode == "launch" {
			// os/exec deduplicates Env, so use Exec to exercise the real runtime's
			// first-key semantics before os.Environ normalizes duplicate keys.
			env := []string{"TRACEBACK_STATE_HELPER=child"}
			switch os.Getenv("TRACEBACK_STATE_CASE") {
			case "strong-first":
				env = append(env, "GOTRACEBACK=all", "GOTRACEBACK=none")
			case "none-first":
				env = append(env, "GOTRACEBACK=none", "GOTRACEBACK=all")
			case "bad-child":
				env = append(env, bootstrapMarker+"=1", "GOTRACEBACK=all", "GOTRACEBACK=none")
			case "valid-child":
				env = append(env, bootstrapMarker+"=1", "GOTRACEBACK=none")
			case "absent":
			}
			executable, err := os.Executable()
			if err != nil {
				os.Exit(12)
			}
			if syscall.Exec(executable, os.Args, env) != nil {
				os.Exit(13)
			}
			os.Exit(14)
		}
		if failure := Bootstrap(); failure != "" {
			fmt.Fprintln(os.Stdout, failure)
			os.Exit(1)
		}
		if os.Getenv("GOTRACEBACK") != "none" {
			os.Exit(15)
		}
		fmt.Fprintf(os.Stdout, "guard_ok marker=%s\n", os.Getenv(bootstrapMarker))
		os.Exit(0)
	}
	for name, want := range map[string]string{"absent": "guard_ok marker=1\n", "strong-first": "guard_ok marker=1\n", "none-first": "guard_ok marker=\n", "valid-child": "guard_ok marker=1\n", "bad-child": "traceback_suppression_failed\n"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTracebackRuntimeObservableEnvironment$")
			cmd.Env = []string{"TRACEBACK_STATE_HELPER=launch", "TRACEBACK_STATE_CASE=" + name}
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			if string(out) != want || (name == "bad-child") != (err != nil) {
				t.Fatalf("observable environment %v %q", err, out)
			}
		})
	}
}

func fakeBootstrap(t *testing.T) (bootstrapOps, *[]string) {
	t.Helper()
	calls := []string{}
	ops := bootstrapOps{
		executable: func() (string, error) { calls = append(calls, "executable"); return "/absolute/executable", nil },
		exec: func(string, []string, []string) error {
			calls = append(calls, "exec")
			return errors.New("private-os-error")
		},
		traceback: func(s string) {
			if s != "none" {
				t.Fatal(s)
			}
			calls = append(calls, "traceback")
		},
		setlimit: func(r int, l *syscall.Rlimit) error {
			if r != syscall.RLIMIT_CORE || l.Cur != 0 || l.Max != 0 {
				t.Fatal("wrong limit")
			}
			calls = append(calls, "set")
			return nil
		},
		getlimit: func(r int, l *syscall.Rlimit) error { calls = append(calls, "get"); *l = syscall.Rlimit{}; return nil },
	}
	return ops, &calls
}

func TestTracebackReexecExactEnvironmentAndArguments(t *testing.T) {
	for _, env := range [][]string{{"SAFE=canary"}, {"GOTRACEBACK=all"}, {"GOTRACEBACK=none", "GOTRACEBACK=all"}} {
		ops, calls := fakeBootstrap(t)
		argv := []string{"private-argv", "a b", ""}
		ops.exec = func(path string, args, environment []string) error {
			*calls = append(*calls, "exec")
			if path != "/absolute/executable" || !reflect.DeepEqual(args, argv) {
				t.Fatal("executable/argv changed")
			}
			var trace, marker int
			for _, s := range environment {
				if strings.HasPrefix(s, "GOTRACEBACK=") {
					trace++
					if s != "GOTRACEBACK=none" {
						t.Fatal(s)
					}
				}
				if strings.HasPrefix(s, bootstrapMarker+"=") {
					marker++
					if s != bootstrapMarker+"=1" {
						t.Fatal(s)
					}
				}
			}
			if trace != 1 || marker != 1 {
				t.Fatal(environment)
			}
			if len(env) == 1 && env[0] == "SAFE=canary" && environment[0] != "SAFE=canary" {
				t.Fatal("unrelated environment lost")
			}
			return errors.New("private exec error")
		}
		if code := bootstrap(env, argv, ops); code != FailureTracebackSuppression {
			t.Fatal(code)
		}
		if !reflect.DeepEqual(*calls, []string{"executable", "exec"}) {
			t.Fatal(*calls)
		}
	}
}

func TestMainBootstrapRealCommandsFailBeforeRunner(t *testing.T) {
	for _, name := range []string{"codex-proxy", "phase0-capture"} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), name)
			build := exec.Command("go", "build", "-o", bin, "./cmd/"+name)
			build.Dir = "../.."
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build %v %s", err, out)
			}
			arg := "version"
			if name == "phase0-capture" {
				arg = "--help"
			}
			for _, badMarker := range []bool{false, true} {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				cmd := exec.CommandContext(ctx, bin, arg)
				cmd.Dir = t.TempDir()
				cmd.Env = []string{"GOTRACEBACK=all", "PRIVACY_CANARY=command-private-canary", "CONFIG_PATH=" + filepath.Join(cmd.Dir, "nonexistent-private-config"), "DATA_DIR=" + cmd.Dir}
				if badMarker {
					cmd.Env = append(cmd.Env, bootstrapMarker+"=1")
				}
				out, err := cmd.CombinedOutput()
				cancel()
				if badMarker {
					if err == nil || string(out) != "traceback_suppression_failed\n" {
						t.Fatalf("bootstrap failure output %v %q", err, out)
					}
				} else {
					if err != nil || len(out) == 0 || strings.Contains(string(out), "private-canary") {
						t.Fatalf("command regression %v %q", err, out)
					}
				}
				files, err := os.ReadDir(cmd.Dir)
				if err != nil || len(files) != 0 {
					t.Fatalf("command wrote artifacts %v %v", files, err)
				}
			}
		})
	}
}

func TestTracebackRejectsBadMarkersAndExecFailures(t *testing.T) {
	for _, env := range [][]string{{bootstrapMarker + "=bad", "GOTRACEBACK=none"}, {bootstrapMarker + "=1"}, {bootstrapMarker + "=1", "GOTRACEBACK=all"}, {bootstrapMarker + "=1", "GOTRACEBACK=none", bootstrapMarker + "=1"}, {bootstrapMarker + "=1", "GOTRACEBACK=none", "GOTRACEBACK=none"}} {
		ops, calls := fakeBootstrap(t)
		if got := bootstrap(env, nil, ops); got != FailureTracebackSuppression {
			t.Fatal(got)
		}
		if len(*calls) != 0 {
			t.Fatal(*calls)
		}
	}
	for _, bad := range []string{"error", "relative"} {
		ops, _ := fakeBootstrap(t)
		ops.executable = func() (string, error) {
			if bad == "error" {
				return "", errors.New("canary")
			}
			return "relative", nil
		}
		if bootstrap(nil, nil, ops) != FailureTracebackSuppression {
			t.Fatal(bad)
		}
	}
}

func TestCoreTracebackAndVerifiedZeroLimits(t *testing.T) {
	for _, env := range [][]string{{"GOTRACEBACK=none"}, {"GOTRACEBACK=none", bootstrapMarker + "=1"}} {
		ops, calls := fakeBootstrap(t)
		if code := bootstrap(env, nil, ops); code != "" {
			t.Fatal(code)
		}
		if !reflect.DeepEqual(*calls, []string{"traceback", "set", "get"}) {
			t.Fatal(*calls)
		}
	}
	for _, failure := range []string{"set", "get", "soft", "hard"} {
		t.Run(failure, func(t *testing.T) {
			ops, _ := fakeBootstrap(t)
			if failure == "set" {
				ops.setlimit = func(int, *syscall.Rlimit) error { return errors.New("canary") }
			} else {
				ops.getlimit = func(_ int, l *syscall.Rlimit) error {
					switch failure {
					case "get":
						return errors.New("canary")
					case "soft":
						l.Cur = 1
					case "hard":
						l.Max = 1
					}
					return nil
				}
			}
			if bootstrap([]string{"GOTRACEBACK=none"}, nil, ops) != FailureCoreSuppression {
				t.Fatal("guard accepted")
			}
		})
	}
}

func TestCrashPrivacy(t *testing.T) {
	// A standalone executable permits a real runtime deadlock, unlike the testing harness.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, ".privacy-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	source := `package main
import("codex-proxy-for-claude/internal/security";"fmt";"os";"runtime";"syscall")
func main(){if c:=security.Bootstrap();c!=""{fmt.Fprintln(os.Stderr,c);os.Exit(1)};var r syscall.Rlimit;if syscall.Getrlimit(syscall.RLIMIT_CORE,&r)!=nil||r.Cur!=0||r.Max!=0{os.Exit(9)};secret:=os.Getenv("PRIVACY_CANARY");switch os.Args[1]{case "panic":defer runtime.KeepAlive(secret);panic("fixed_panic");case "deadlock":defer runtime.KeepAlive(secret);select{}}}
`
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "probe")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	for mode, want := range map[string]string{"panic": "panic: fixed_panic\n", "deadlock": "fatal error: all goroutines are asleep - deadlock!\n"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, mode, "argv-private-canary")
			cmd.Env = []string{"GOTRACEBACK=crash", "PRIVACY_CANARY=environment-private-canary"}
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil {
				t.Fatalf("crash err %v context %v", err, ctx.Err())
			}
			if string(out) != want {
				t.Fatalf("unexpected crash output: %q", out)
			}
			files, err := os.ReadDir(cmd.Dir)
			if err != nil || len(files) != 0 {
				t.Fatalf("crash artifacts: %v %v", files, err)
			}
		})
	}
}

func TestPanicBoundaryWritesOnlyTheFixedLine(t *testing.T) {
	for name, run := range map[string]func() int{
		"string": func() int { panic("private-panic-canary") },
		"error":  func() int { panic(errors.New("private-error-canary")) },
		"nil-deref": func() int {
			var values map[string]*int
			return *values["private-map-canary"]
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if code := PanicBoundary(&out, run); code != 2 || out.String() != "panic_suppressed\n" {
				t.Fatalf("boundary %d %q", code, out.String())
			}
		})
	}
	var out bytes.Buffer
	if code := PanicBoundary(&out, func() int { return 7 }); code != 7 || out.Len() != 0 {
		t.Fatalf("pass-through %d %q", code, out.String())
	}
	if code := PanicBoundary(&out, nil); code != 2 || out.Len() != 0 {
		t.Fatalf("nil runner %d %q", code, out.String())
	}
	if code := PanicBoundary(nil, func() int { panic("private") }); code != 2 {
		t.Fatalf("nil writer %d", code)
	}
}

// TestLiveEntrypointsBootstrapFirst proves both live acceptance processes run
// the shared pre-secret bootstrap as their first statement, before any flag,
// stdin, auth, or goroutine work, and that neither package can do work in an
// initializer before that entry point.
func TestLiveEntrypointsBootstrapFirst(t *testing.T) {
	firstIsBootstrap := func(t *testing.T, name string, body *ast.BlockStmt) {
		t.Helper()
		if body == nil || len(body.List) == 0 {
			t.Fatalf("%s has no body", name)
		}
		first, ok := body.List[0].(*ast.IfStmt)
		if !ok {
			t.Fatalf("%s: bootstrap is not the first statement", name)
		}
		assign, ok := first.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			t.Fatalf("%s: missing bootstrap assignment", name)
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			t.Fatalf("%s: bootstrap must be called without argument evaluation", name)
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "Bootstrap" {
			t.Fatalf("%s: first call is not Bootstrap", name)
		}
		if qualifier, ok := selector.X.(*ast.Ident); !ok || qualifier.Name != "security" {
			t.Fatalf("%s: first call is not security.Bootstrap", name)
		}
	}
	noInitializerWork := func(t *testing.T, name string, file *ast.File) {
		t.Helper()
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "init" {
					t.Errorf("%s declares init", name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if value, ok := spec.(*ast.ValueSpec); ok {
						for _, expr := range value.Values {
							ast.Inspect(expr, func(n ast.Node) bool {
								if _, ok := n.(*ast.FuncLit); ok {
									return false
								}
								if call, ok := n.(*ast.CallExpr); ok {
									// A []byte(...) conversion of a literal is pure.
									if _, ok := call.Fun.(*ast.ArrayType); ok {
										return true
									}
									if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
										if pkg, ok := selector.X.(*ast.Ident); ok && (pkg.Name == "regexp" || pkg.Name == "errors") {
											return true
										}
									}
									t.Errorf("%s package initializer calls a function", name)
								}
								return true
							})
						}
					}
				}
			}
		}
	}
	callOrder := func(body []ast.Stmt) []string {
		var calls []string
		for _, stmt := range body {
			ast.Inspect(stmt, func(n ast.Node) bool {
				if _, ok := n.(*ast.FuncLit); ok {
					return false
				}
				if c, ok := n.(*ast.CallExpr); ok {
					switch f := c.Fun.(type) {
					case *ast.Ident:
						calls = append(calls, f.Name)
					case *ast.SelectorExpr:
						calls = append(calls, f.Sel.Name)
					}
				}
				return true
			})
		}
		return calls
	}
	ordered := func(t *testing.T, name string, calls []string, want ...string) {
		t.Helper()
		last := -1
		for _, needed := range want {
			index := -1
			for i := last + 1; i < len(calls); i++ {
				if calls[i] == needed {
					index = i
					break
				}
			}
			if index < 0 {
				t.Fatalf("%s call order %v lacks %s after position %d", name, calls, needed, last)
			}
			last = index
		}
	}

	fset := token.NewFileSet()
	packages, err := parser.ParseDir(fset, "../../cmd/gateway-acceptance", func(info os.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg := packages["main"]
	if pkg == nil {
		t.Fatal("gateway-acceptance main package missing")
	}
	var main *ast.FuncDecl
	for name, file := range pkg.Files {
		noInitializerWork(t, name, file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" {
				main = fn
			}
		}
	}
	if main == nil {
		t.Fatal("gateway-acceptance main missing")
	}
	firstIsBootstrap(t, "gateway-acceptance main", main.Body)
	for _, stmt := range main.Body.List[1:] {
		if _, ok := stmt.(*ast.DeferStmt); ok {
			t.Fatal("gateway-acceptance main relies on deferred cleanup")
		}
	}
	ordered(t, "gateway-acceptance main", callOrder(main.Body.List[1:]), "NotifyContext", "InstallSIGQUIT", "PanicBoundary", "stopQuit", "stopSignals", "Exit")

	testMainFile, err := parser.ParseFile(fset, "../acceptance/live_testmain_test.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	if len(testMainFile.Comments) == 0 || testMainFile.Comments[0].List[0].Text != "//go:build liveacceptance" {
		t.Fatal("live TestMain is not confined to the liveacceptance build")
	}
	var testMain *ast.FuncDecl
	for _, decl := range testMainFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "TestMain" {
			testMain = fn
		}
	}
	if testMain == nil {
		t.Fatal("live TestMain missing")
	}
	firstIsBootstrap(t, "live TestMain", testMain.Body)
	ordered(t, "live TestMain", callOrder(testMain.Body.List[1:]), "NotifyContext", "InstallSIGQUIT", "PanicBoundary", "stopQuit", "stopSignals", "Exit")

	// No acceptance package file (ordinary, test, or live-tagged) may do work
	// in an initializer before TestMain or main.
	acceptanceFiles, err := filepath.Glob("../acceptance/*.go")
	if err != nil || len(acceptanceFiles) == 0 {
		t.Fatal("acceptance sources missing")
	}
	for _, path := range acceptanceFiles {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		noInitializerWork(t, path, file)
	}
}
