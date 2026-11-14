package main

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
	"sync"
	"syscall"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/settingsbackup"
)

const canary = "SETTINGS_" + "SYNTHETIC_CANARY_91c3e0"

type clearInspector struct{}

func (clearInspector) Inspect(context.Context) error { return nil }

type panicInspector struct{}

func (panicInspector) Inspect(context.Context) error { panic(canary) }

func clearEnv() settingsbackup.Env {
	return settingsbackup.Env{Inspector: clearInspector{}, Lsof: func(context.Context, string, []string) (settingsbackup.LsofOutput, error) {
		return settingsbackup.LsofOutput{Status: 1}, nil
	}}
}

type fixture struct{ dir, settings, backup string }

func newFixture(t *testing.T) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{dir: filepath.Join(root, "claude-home"), backup: filepath.Join(root, "protected", "b")}
	f.settings = filepath.Join(f.dir, "settings.json")
	for _, dir := range []string{f.dir, filepath.Dir(f.backup)} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.settings, []byte(`{"env":{"K":"`+canary+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func runArgs(t *testing.T, env settingsbackup.Env, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), args, &out, env)
	if bytes.Contains(out.Bytes(), []byte(canary)) {
		t.Fatal("output leaked settings bytes")
	}
	return out.String(), code
}

func TestClaudeSettingsPreimageGrammar(t *testing.T) {
	f := newFixture(t)
	bad := [][]string{
		nil,
		{"help"},
		{"capture"},
		{"capture", "--settings", f.settings, "--backup", f.backup},
		{"capture", "--backup", f.backup, "--settings", f.settings, "--offline"},
		{"capture", "--settings=" + f.settings, "--backup", f.backup, "--offline"},
		{"capture", "--settings", f.settings, "--backup", f.backup, "--offline", "--offline"},
		{"capture", "--settings", f.settings, "--backup", f.backup, "--offline", "extra"},
		{"capture", "--settings", "", "--backup", f.backup, "--offline"},
		{"abandon-capture", "--backup", f.backup, "--offline"},
		{"verify", f.backup},
		{"verify", "--backup"},
		{"seal-current", "--settings", f.settings, "--backup", f.backup},
		{"restore", "--settings", f.settings, "--backup", f.backup, "--offline"},
		{"restore", "--backup", f.backup, "--settings", f.settings},
		{"-capture", "--settings", f.settings, "--backup", f.backup, "--offline"},
	}
	for _, args := range bad {
		if out, code := runArgs(t, clearEnv(), args...); out != "invalid_grammar\n" || code != 2 {
			t.Fatalf("%q: %q %d", args, out, code)
		}
	}
	if _, err := os.Lstat(f.backup); !os.IsNotExist(err) {
		t.Fatal("rejected grammar touched the backup path")
	}
}

func TestClaudeSettingsPreimageCommandLifecycle(t *testing.T) {
	f := newFixture(t)
	env := clearEnv()
	steps := []struct {
		args []string
		out  string
		code int
	}{
		{[]string{"verify", "--backup", f.backup}, "unsafe_path_or_manifest\n", 3},
		{[]string{"capture", "--settings", f.settings, "--backup", f.backup, "--offline"}, "ok\n", 0},
		{[]string{"verify", "--backup", f.backup}, "backup_not_sealed\n", 3},
		{[]string{"restore", "--backup", f.backup, "--settings", f.settings, "--offline"}, "backup_not_sealed\n", 3},
		{[]string{"abandon-capture", "--backup", f.backup}, "ok\n", 0},
	}
	for _, s := range steps {
		if out, code := runArgs(t, env, s.args...); out != s.out || code != s.code {
			t.Fatalf("%q: %q %d", s.args, out, code)
		}
	}
	if err := os.WriteFile(f.settings, []byte(`{"edited":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		args []string
		out  string
		code int
	}{
		{[]string{"seal-current", "--settings", f.settings, "--backup", f.backup, "--offline"}, "ok\n", 0},
		{[]string{"verify", "--backup", f.backup}, "ok\n", 0},
		{[]string{"restore", "--backup", f.backup, "--settings", f.settings, "--offline"}, "ok\n", 0},
	} {
		if out, code := runArgs(t, env, s.args...); out != s.out || code != s.code {
			t.Fatalf("%q: %q %d", s.args, out, code)
		}
	}
	if data, _ := os.ReadFile(f.settings); !bytes.Contains(data, []byte(canary)) {
		t.Fatal("prior bytes not restored")
	}
	busy := settingsbackup.Env{Inspector: panicInspector{}, Lsof: clearEnv().Lsof}
	if out, code := runArgs(t, busy, "seal-current", "--settings", f.settings, "--backup", f.backup, "--offline"); out != "internal_failure\n" || code != 1 {
		t.Fatalf("top-level panic: %q %d", out, code)
	}
}

func TestClaudeSettingsPreimageBootstrapFirst(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "init" {
			t.Fatal("helper has an init function")
		}
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" {
			continue
		}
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
		if !ok || sel.Sel.Name != "Bootstrap" || sel.X.(*ast.Ident).Name != "security" {
			t.Fatal("bootstrap not first")
		}
		return
	}
	t.Fatal("main not found")
}

// ---------------------------------------------------------------------------
// Crash privacy subprocess matrix.

var (
	buildOnce sync.Map // mode -> *builtBinary
	buildDirs sync.Map // private build directories removed after the run
)

func TestMain(m *testing.M) {
	code := m.Run()
	buildDirs.Range(func(key, _ any) bool {
		_ = os.RemoveAll(key.(string))
		return true
	})
	os.Exit(code)
}

type builtBinary struct {
	once sync.Once
	path string
	err  string
}

type overlayEdit struct{ file, needle, replacement string }

// overlays instrument copies of the real sources; production is unmodified.
var overlays = map[string][]overlayEdit{
	"production": nil,
	"panic": {
		{"internal/settingsbackup/backup.go", "func (s *session) offline(set *leafRef) error {", "func (s *session) offline(set *leafRef) error {\nif set != nil { return nil }"},
		{"internal/settingsbackup/backup.go", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)\n\tif err == nil { panic(string(data)) }"},
	},
	"fatal": {
		{"internal/settingsbackup/backup.go", "import (", "import (\n\t\"runtime\""},
		{"internal/settingsbackup/backup.go", "func (s *session) offline(set *leafRef) error {", "func (s *session) offline(set *leafRef) error {\nif set != nil { return nil }"},
		{"internal/settingsbackup/backup.go", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)\n\tif err == nil { runtime.SetFinalizer(string(data), func() {}) }"},
	},
	"sigquit": {
		{"internal/settingsbackup/backup.go", "func (s *session) offline(set *leafRef) error {", "func (s *session) offline(set *leafRef) error {\nif set != nil { return nil }"},
		{"internal/settingsbackup/backup.go", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)", "current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)\n\tdefer clear(data)\n\tos.WriteFile(set.parentPath+\"/reached\", nil, 0o600)\n\t<-s.ctx.Done()"},
	},
	"rlimit": {
		{"cmd/claude-settings-preimage/main.go", "code := run(ctx, os.Args[1:], os.Stdout, settingsbackup.DefaultEnv())", "var lim syscall.Rlimit\n\tif syscall.Getrlimit(syscall.RLIMIT_CORE, &lim) != nil || lim.Cur != 0 || lim.Max != 0 {\n\t\tfmt.Fprintln(os.Stdout, \"core_limit_nonzero\")\n\t}\n\tcode := run(ctx, os.Args[1:], os.Stdout, settingsbackup.DefaultEnv())"},
	},
	"execfail": {
		{"internal/security/bootstrap_unix.go", "_ = ops.exec(executable, args, sanitized)", "_ = ops.exec(executable+\".absent\", args, sanitized)"},
	},
}

func binary(t *testing.T, mode string) string {
	t.Helper()
	value, _ := buildOnce.LoadOrStore(mode, &builtBinary{})
	b := value.(*builtBinary)
	b.once.Do(func() {
		repo, err := filepath.Abs("../..")
		if err == nil {
			repo, err = filepath.EvalSymlinks(repo)
		}
		if err != nil {
			b.err = "repo"
			return
		}
		dir, err := os.MkdirTemp("", "claude-settings-preimage-test.")
		if err != nil {
			b.err = "tempdir"
			return
		}
		buildDirs.Store(dir, true)
		b.path = filepath.Join(dir, "claude-settings-preimage")
		args := []string{"build", "-o", b.path}
		replace := map[string]string{}
		for i, edit := range overlays[mode] {
			source := filepath.Join(repo, edit.file)
			current := replace[source]
			var data []byte
			if current != "" {
				data, err = os.ReadFile(current)
			} else {
				data, err = os.ReadFile(source)
			}
			if err != nil || bytes.Count(data, []byte(edit.needle)) != 1 {
				b.err = "overlay ownership boundary drift: " + edit.needle
				return
			}
			data = bytes.Replace(data, []byte(edit.needle), []byte(edit.replacement), 1)
			out := filepath.Join(dir, filepath.Base(edit.file)+".overlay"+string(rune('a'+i)))
			if os.WriteFile(out, data, 0o600) != nil {
				b.err = "overlay write"
				return
			}
			replace[source] = out
		}
		if len(replace) > 0 {
			meta, _ := json.Marshal(map[string]any{"Replace": replace})
			path := filepath.Join(dir, "overlay.json")
			if os.WriteFile(path, meta, 0o600) != nil {
				b.err = "overlay metadata"
				return
			}
			args = append(args, "-overlay", path)
		}
		cmd := exec.Command("go", append(args, "./cmd/claude-settings-preimage")...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			b.err = "build: " + string(out)
		}
	})
	if b.err != "" {
		t.Fatal(b.err)
	}
	return b.path
}

type result struct {
	out  []byte
	code int
}

// start runs the helper with a raw environment (duplicates preserved) in an
// empty working directory that must stay empty (no core, no artifact).
func start(t *testing.T, bin string, env []string, args []string, signal func(*os.Process)) result {
	t.Helper()
	cwd := t.TempDir()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	proc, err := os.StartProcess(bin, append([]string{bin}, args...), &os.ProcAttr{Dir: cwd, Env: env, Files: []*os.File{devnull, w, w}})
	_ = w.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.Bytes()
	}()
	if signal != nil {
		signal(proc)
	}
	timer := time.AfterFunc(20*time.Second, func() { _ = proc.Kill() })
	state, err := proc.Wait()
	timer.Stop()
	out := <-done
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte(canary)) || bytes.Contains(out, []byte("goroutine ")) || bytes.Contains(out, []byte(".go:")) {
		t.Fatalf("helper leaked private material or stack: %q", out)
	}
	if entries, _ := os.ReadDir(cwd); len(entries) != 0 {
		t.Fatal("helper wrote an artifact or core")
	}
	return result{out: out, code: state.ExitCode()}
}

func TestClaudeSettingsPreimageCrashPrivacy(t *testing.T) {
	capture := func(f fixture) []string {
		return []string{"capture", "--settings", f.settings, "--backup", f.backup, "--offline"}
	}
	t.Run("production", func(t *testing.T) {
		bin := binary(t, "production")
		f := newFixture(t)
		res := start(t, bin, []string{"GOTRACEBACK=crash"}, capture(f), nil)
		switch string(res.out) {
		case "ok\n", "settings_writer_active\n", "preflight_unavailable\n":
		default:
			t.Fatalf("production result %q", res.out)
		}
	})
	t.Run("reexec-matrix", func(t *testing.T) {
		bin := binary(t, "production")
		const marker = "_CODEX_PROXY_PRIVACY_REEXEC"
		cases := []struct {
			env  []string
			want string
			code int
		}{
			{nil, "invalid_grammar\n", 2},
			{[]string{"GOTRACEBACK=none"}, "invalid_grammar\n", 2},
			{[]string{"GOTRACEBACK=nonee"}, "invalid_grammar\n", 2},
			{[]string{"GOTRACEBACK=none", "GOTRACEBACK=crash"}, "invalid_grammar\n", 2},
			{[]string{"GOTRACEBACK=crash", marker + "=1"}, "traceback_suppression_failed\n", 1},
			{[]string{"GOTRACEBACK=none", marker + "=2"}, "traceback_suppression_failed\n", 1},
			// Go normalizes a repeated raw key to its first value before
			// bootstrap sees it (see security.Bootstrap); a repeated marker or
			// traceback is therefore judged by its first occurrence.
			{[]string{"GOTRACEBACK=crash", "GOTRACEBACK=none", marker + "=1"}, "traceback_suppression_failed\n", 1},
			{[]string{"GOTRACEBACK=none", marker + "=2", marker + "=1"}, "traceback_suppression_failed\n", 1},
			{[]string{"GOTRACEBACK=none", marker + "=1", marker + "=2"}, "invalid_grammar\n", 2},
		}
		for _, c := range cases {
			res := start(t, bin, c.env, nil, nil)
			if string(res.out) != c.want || res.code != c.code {
				t.Fatalf("env %q: %q %d", c.env, res.out, res.code)
			}
		}
	})
	t.Run("exec-failure", func(t *testing.T) {
		res := start(t, binary(t, "execfail"), []string{"GOTRACEBACK=crash"}, []string{"verify", "--backup", "/not-read"}, nil)
		if string(res.out) != "traceback_suppression_failed\n" || res.code != 1 {
			t.Fatalf("exec failure: %q %d", res.out, res.code)
		}
	})
	t.Run("core-limit", func(t *testing.T) {
		res := start(t, binary(t, "rlimit"), []string{"GOTRACEBACK=crash"}, nil, nil)
		if string(res.out) != "invalid_grammar\n" || res.code != 2 {
			t.Fatalf("core limit not verified zero: %q %d", res.out, res.code)
		}
	})
	t.Run("panic", func(t *testing.T) {
		f := newFixture(t)
		res := start(t, binary(t, "panic"), []string{"GOTRACEBACK=crash"}, capture(f), nil)
		if string(res.out) != "internal_failure\n" || res.code != 1 {
			t.Fatalf("panic: %q %d", res.out, res.code)
		}
		assertNoPublication(t, f)
	})
	t.Run("runtime-fatal", func(t *testing.T) {
		f := newFixture(t)
		res := start(t, binary(t, "fatal"), []string{"GOTRACEBACK=crash"}, capture(f), nil)
		if len(res.out) != 0 || res.code == 0 {
			t.Fatalf("runtime fatal: %q %d", res.out, res.code)
		}
		assertNoPublication(t, f)
	})
	t.Run("sigquit", func(t *testing.T) {
		f := newFixture(t)
		res := start(t, binary(t, "sigquit"), []string{"GOTRACEBACK=crash"}, capture(f), func(p *os.Process) {
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Lstat(filepath.Join(f.dir, "reached")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			_ = p.Signal(syscall.SIGQUIT)
		})
		if string(res.out) != "signal_quit\ncanceled\n" || res.code != 1 {
			t.Fatalf("sigquit: %q %d", res.out, res.code)
		}
		assertNoPublication(t, f)
	})
}

func assertNoPublication(t *testing.T, f fixture) {
	t.Helper()
	if _, err := os.Lstat(f.backup); !os.IsNotExist(err) {
		t.Fatal("crashed capture published a backup")
	}
	entries, _ := os.ReadDir(filepath.Dir(f.backup))
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".codex-proxy-settings-backup-lock-") {
			t.Fatalf("crash left %q", entry.Name())
		}
	}
}
