package security

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
)

func TestMainBootstrapAndExplicitCleanupOrdering(t *testing.T) {
	for _, name := range []string{"codex-proxy", "phase0-capture"} {
		packages, err := parser.ParseDir(token.NewFileSet(), filepath.Join("../../cmd", name), func(info os.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
		if err != nil {
			t.Fatal(err)
		}
		pkg := packages["main"]
		if pkg == nil {
			t.Fatal("main package missing")
		}
		f := ast.MergePackageFiles(pkg, 0)
		for _, decl := range f.Decls {
			if g, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range g.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok {
						for _, expr := range v.Values {
							ast.Inspect(expr, func(n ast.Node) bool {
								if _, ok := n.(*ast.CallExpr); ok {
									t.Errorf("%s pre-bootstrap initializer", name)
								}
								return true
							})
						}
					}
				}
			}
		}
		var main *ast.FuncDecl
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "init" {
				t.Fatalf("%s has pre-bootstrap init", name)
			}
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "main" {
				main = fn
			}
		}
		if main == nil || len(main.Body.List) == 0 {
			t.Fatal("missing main")
		}
		first, ok := main.Body.List[0].(*ast.IfStmt)
		if !ok {
			t.Fatalf("%s bootstrap is not first statement", name)
		}
		init, ok := first.Init.(*ast.AssignStmt)
		if !ok || len(init.Rhs) != 1 {
			t.Fatal("missing bootstrap assignment")
		}
		call, ok := init.Rhs[0].(*ast.CallExpr)
		if !ok {
			t.Fatal("missing call")
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Bootstrap" {
			t.Fatal("first call is not Bootstrap")
		}
		qualifier, ok := sel.X.(*ast.Ident)
		if !ok || qualifier.Name != "security" || len(call.Args) != 0 {
			t.Fatal("first call must be security.Bootstrap without argument evaluation")
		}
		var calls []string
		for _, stmt := range main.Body.List[1:] {
			if _, ok := stmt.(*ast.DeferStmt); ok {
				t.Fatal("main relies on deferred cleanup")
			}
			ast.Inspect(stmt, func(n ast.Node) bool {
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
		joined := strings.Join(calls, ",")
		last := -1
		runner := "Run"
		if name == "phase0-capture" {
			runner = "RunCLI"
		}
		for _, needed := range []string{"NotifyContext", "InstallSIGQUIT", runner, "stopQuit", "stopSignals", "Exit"} {
			idx := -1
			for i, c := range calls {
				if c == needed {
					idx = i
				}
			}
			if idx <= last {
				t.Fatalf("%s ordering %s", name, joined)
			}
			last = idx
		}
	}
}

func TestNoDebugSurfaceRuntimeEndpoints(t *testing.T) {
	handler := httpserver.NewHandler(health.NewRegistry(), 1024)
	for _, route := range []string{"/debug", "/debug/pprof/", "/debug/pprof/goroutine", "/debug/pprof/heap", "/debug/pprof/profile", "/debug/pprof/trace", "/stack", "/heap", "/goroutine", "/profile", "/trace", "/dump"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, route, nil))
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s: %d", route, recorder.Code)
		}
	}
}

func TestNoDebugSurface(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "./cmd/codex-proxy", "./cmd/phase0-capture")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep == "net/http/pprof" || dep == "runtime/pprof" || dep == "runtime/trace" {
			t.Fatalf("debug dependency %s", dep)
		}
	}
	err = filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != "../.." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, e := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if e != nil {
			return e
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "DefaultServeMux" {
				t.Errorf("default mux in %s", path)
			}
			if s, ok := n.(*ast.SelectorExpr); ok {
				switch s.Sel.Name {
				case "Stack", "PrintStack", "WriteHeapDump", "StartCPUProfile", "MemProfile", "GoroutineProfile":
					t.Errorf("stack/profile/dump call in %s", path)
				}
			}
			if c, ok := n.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && (s.Sel.Name == "Handle" || s.Sel.Name == "HandleFunc") {
					for _, a := range c.Args {
						if lit, ok := a.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							v, _ := strconv.Unquote(lit.Value)
							for _, bad := range []string{"/debug", "pprof", "stack", "heap", "goroutine", "profile", "trace", "dump"} {
								if strings.Contains(strings.ToLower(v), bad) {
									t.Errorf("debug route in %s", path)
								}
							}
						}
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
