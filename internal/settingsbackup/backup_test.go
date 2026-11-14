package settingsbackup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func statGID(t *testing.T, path string) int {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(st.Sys().(*syscall.Stat_t).Gid)
}

// ---------------------------------------------------------------------------
// Fixtures. Every test works under a private temporary directory with
// synthetic canaries; nothing reads or writes a real Claude settings file.

const (
	priorCanary   = "SETTINGS_PRIOR_SYNTHETIC_CANARY_4b1f9e"
	currentCanary = "SETTINGS_CURRENT_SYNTHETIC_CANARY_7d20aa"
)

type fakeInspector struct {
	mu    sync.Mutex
	calls int
	busy  func(call int) error
}

func (f *fakeInspector) Inspect(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.busy != nil {
		return f.busy(f.calls)
	}
	return nil
}

func clearLsof(context.Context, string, []string) (LsofOutput, error) {
	return LsofOutput{Status: 1}, nil
}

func testEnv() Env { return Env{Inspector: &fakeInspector{}, Lsof: clearLsof} }

type fixture struct {
	t        *testing.T
	root     string
	dir      string
	settings string
	backups  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, dir: filepath.Join(root, "claude-home"), backups: filepath.Join(root, "protected")}
	f.settings = filepath.Join(f.dir, "settings.json")
	for _, dir := range []string{f.dir, f.backups} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) backup(name string) string { return filepath.Join(f.backups, name) }

func (f *fixture) setSettings(content string, mode os.FileMode) {
	f.t.Helper()
	_ = os.Remove(f.settings)
	if content == "" {
		return
	}
	if err := os.WriteFile(f.settings, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(f.settings, mode); err != nil {
		f.t.Fatal(err)
	}
}

// assertSettings checks exact bytes and mode, or absence for "".
func (f *fixture) assertSettings(content string, mode os.FileMode) {
	f.t.Helper()
	data, err := os.ReadFile(f.settings)
	if content == "" {
		if !os.IsNotExist(err) {
			f.t.Fatalf("settings should be absent: %v", err)
		}
		return
	}
	if err != nil || string(data) != content {
		f.t.Fatalf("settings bytes differ: %v", err)
	}
	st, err := os.Lstat(f.settings)
	if err != nil || st.Mode().Perm() != mode || !st.Mode().IsRegular() {
		f.t.Fatalf("settings mode %v want %v", st.Mode(), mode)
	}
}

// assertNoResidue requires the settings parent to hold only the settings
// file and the stable nonsecret path-lock sidecar.
func (f *fixture) assertNoResidue() {
	f.t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "settings.json", PathLockName(f.settings):
		default:
			f.t.Fatalf("unexpected residue %q", entry.Name())
		}
	}
	for _, dir := range []string{f.dir, f.backups} {
		f.assertNoCanaryOutside(dir)
	}
}

func (f *fixture) assertNoCanaryOutside(dir string) {
	f.t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == f.settings || filepath.Base(path) == preimageName {
			return nil
		}
		data, _ := os.ReadFile(path)
		if bytes.Contains(data, []byte(priorCanary)) || bytes.Contains(data, []byte(currentCanary)) {
			f.t.Fatalf("secret-bearing residue in %s", filepath.Base(path))
		}
		return nil
	})
}

type matrix struct {
	name         string
	prior, after string
}

var matrices = []matrix{
	{"pp", `{"env":{"K":"` + priorCanary + `"}}`, `{"env":{"K":"` + currentCanary + `"},"model":"x"}`},
	{"pa", `{"env":{"K":"` + priorCanary + `"}}`, ""},
	{"ap", "", `{"env":{"K":"` + currentCanary + `"}}`},
	{"aa", "", ""},
}

// prepare captures prior state, applies the permanent edit, and seals it.
func (f *fixture) prepare(m matrix, env Env, backup string) {
	f.t.Helper()
	f.setSettings(m.prior, 0o640)
	if err := Capture(context.Background(), env, f.settings, backup); err != nil {
		f.t.Fatalf("capture: %v", err)
	}
	f.setSettings(m.after, 0o600)
	if err := SealCurrent(context.Background(), env, f.settings, backup); err != nil {
		f.t.Fatalf("seal: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Golden manifests.

func goldenIdentities() (prior, sealed, temp identity) {
	fill := func(b byte) (out [32]byte) {
		for i := range out {
			out[i] = b
		}
		return out
	}
	prior = identity{exists: true, device: 16777232, inode: 1234567, uid: 501, gid: 20, mode: 0o600, size: 42, sha: fill(0xa1), preimage: true}
	sealed = identity{exists: true, device: 16777232, inode: 7654321, uid: 501, gid: 20, mode: 0o600, size: 57, sha: fill(0xb2)}
	temp = prior
	temp.inode, temp.preimage = 2222222, false
	return prior, sealed, temp
}

func TestClaudeSettingsPreimageBackupGoldens(t *testing.T) {
	prior, sealed, _ := goldenIdentities()
	const path = "/Users/example/.claude/settings.json"
	absent := identity{}
	cases := map[string]backupManifest{
		"backup_captured_present_v1.json": {state: stateCaptured, settingsPath: path, prior: prior},
		"backup_captured_absent_v1.json":  {state: stateCaptured, settingsPath: path, prior: absent},
		"backup_sealed_pp_v1.json":        {state: stateSealed, settingsPath: path, prior: prior, sealed: &sealed},
		"backup_sealed_pa_v1.json":        {state: stateSealed, settingsPath: path, prior: prior, sealed: &absent},
		"backup_sealed_ap_v1.json":        {state: stateSealed, settingsPath: path, prior: absent, sealed: &sealed},
		"backup_sealed_aa_v1.json":        {state: stateSealed, settingsPath: path, prior: absent, sealed: &absent},
	}
	for name, m := range cases {
		golden, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := m.encode()
		if err != nil || !bytes.Equal(encoded, golden) {
			t.Fatalf("%s: encode drift: %v\n%s", name, err, encoded)
		}
		decoded, err := decodeBackupManifest(golden)
		if err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		again, _ := decoded.encode()
		if !bytes.Equal(again, golden) {
			t.Fatalf("%s: round trip drift", name)
		}
		for i, bad := range noncanonicalVariants(golden) {
			if _, err := decodeBackupManifest(bad); err == nil {
				t.Fatalf("%s: noncanonical variant %d accepted", name, i)
			}
		}
	}
}

func TestClaudeSettingsPreimageRecoveryGoldens(t *testing.T) {
	prior, sealed, temp := goldenIdentities()
	absent := identity{}
	base := func(phase string, p, c identity, tmp, q *identity) recoveryManifest {
		m := recoveryManifest{phase: phase, backupPath: "/Users/example/claude-settings-backup",
			settingsPath: "/Users/example/.claude/settings.json", prior: p, sealed: c, temp: tmp, quarantine: q}
		for i := range m.backupDigest {
			m.backupDigest[i] = 0xc3
		}
		return m
	}
	q := sealed
	cases := map[string]recoveryManifest{
		"recovery_intent_pp_v1.json":      base(phaseIntent, prior, sealed, nil, nil),
		"recovery_prepared_pp_v1.json":    base(phasePrepared, prior, sealed, &temp, nil),
		"recovery_quarantined_pp_v1.json": base(phaseQuarantined, prior, sealed, &temp, &q),
		"recovery_published_pp_v1.json":   base(phasePublished, prior, sealed, &temp, &q),
		"recovery_intent_pa_v1.json":      base(phaseIntent, prior, absent, nil, nil),
		"recovery_prepared_pa_v1.json":    base(phasePrepared, prior, absent, &temp, nil),
		"recovery_published_pa_v1.json":   base(phasePublished, prior, absent, &temp, nil),
		"recovery_intent_ap_v1.json":      base(phaseIntent, absent, sealed, nil, nil),
		"recovery_quarantined_ap_v1.json": base(phaseQuarantined, absent, sealed, nil, &q),
	}
	for name, m := range cases {
		golden, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := m.encode()
		if err != nil || !bytes.Equal(encoded, golden) {
			t.Fatalf("%s: encode drift: %v\n%s", name, err, encoded)
		}
		if _, err := decodeRecoveryManifest(golden); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		for i, bad := range noncanonicalVariants(golden) {
			if _, err := decodeRecoveryManifest(bad); err == nil {
				t.Fatalf("%s: noncanonical variant %d accepted", name, i)
			}
		}
	}
	// Illegal matrix/phase combinations never encode.
	for _, bad := range []recoveryManifest{
		base(phasePrepared, absent, sealed, nil, nil),
		base(phaseQuarantined, prior, absent, &temp, &q),
		base(phaseIntent, absent, absent, nil, nil),
		base(phasePublished, prior, sealed, &temp, nil),
		base("done", prior, sealed, nil, nil),
	} {
		if _, err := bad.encode(); err == nil {
			t.Fatalf("illegal recovery state %s encoded", bad.phase)
		}
	}
}

func noncanonicalVariants(golden []byte) [][]byte {
	s := string(golden)
	variants := []string{
		strings.TrimSuffix(s, "\n"),
		s + "\n",
		s + "{}",
		" " + s,
		strings.Replace(s, `"version":1`, `"version":2`, 1),
		strings.Replace(s, `"version":1`, `"version":1.0`, 1),
		strings.Replace(s, `{"schema"`, `{"extra":1,"schema"`, 1),
		strings.Replace(s, `,"version":1`, `,"version":1,"version":1`, 1),
		strings.Replace(s, `"schema"`, `"Schema"`, 1),
		strings.Replace(s, `":`, `": `, 1),
		strings.ToUpper(s[:0]) + strings.Replace(s, "a1a1", "A1A1", 1),
		strings.Replace(s, `-v1"`, `-v2"`, 1),
		strings.Replace(s, `"exists":false,"device":null`, `"exists":false,"device":0`, 1),
		strings.Replace(s, `"mode":384`, `"mode":33188`, 1),
		strings.Replace(s, `"preimage":null`, `"preimage":"other.bin"`, 1),
		strings.Replace(s, `"preimage":"preimage.bin"`, `"preimage":null`, 1),
		strings.Replace(s, `"size":42`, `"size":-1`, 1),
		strings.Replace(s, `_b64":"L1`, `_b64":"L1=`, 1),
	}
	var out [][]byte
	for _, v := range variants {
		if v != s {
			out = append(out, []byte(v))
		}
	}
	return out
}

func TestClaudeSettingsPreimageNames(t *testing.T) {
	const path = "/Users/example/.claude/settings.json"
	if got := PathLockName(path); !strings.HasPrefix(got, ".codex-proxy-settings-path-lock-") || len(got) != len(".codex-proxy-settings-path-lock-")+64 {
		t.Fatalf("path lock name %q", got)
	}
	if PathLockName(path) == PathLockName(path+"x") || BackupLockName(path) == PathLockName(path) {
		t.Fatal("lock names collide")
	}
	var digest [32]byte
	n := restoreNames(path, restoreDigest(path, digest))
	for _, name := range []string{n.json, n.next, n.temp, n.quarantine} {
		if !strings.HasPrefix(name, restorePrefix(path)) {
			t.Fatalf("restore name outside namespace: %q", name)
		}
	}
	for _, bad := range []string{"", "relative", "/", "/a//b", "/a/./b", "/a/../b", "/a/b/", "/a/\x00b", "/" + strings.Repeat("x", 256)} {
		if _, _, err := splitCanonical(bad); err == nil {
			t.Fatalf("noncanonical path %q accepted", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// Open-handle preflight.

func TestOpenHandlePreflightClassification(t *testing.T) {
	paths := []string{"/data/codex-proxy.db", "/data/codex-proxy.db-wal"}
	rec := func(fields ...string) string { return strings.Join(fields, "\x00") + "\x00\n" }
	proc := rec("p123", "g123", "R1", "cclaude", "u501", "Luser")
	file := func(name string) string { return rec("f5", "au", "l ", "tREG", "n"+name) }
	cases := []struct {
		name string
		out  LsofOutput
		want LsofVerdict
	}{
		{"no handles", LsofOutput{Status: 1}, LsofClear},
		{"one handle", LsofOutput{Stdout: []byte(proc + file(paths[0]))}, LsofBusy},
		{"many handles", LsofOutput{Stdout: []byte(proc + file(paths[0]) + file(paths[1]) + rec("p9") + file(paths[1]))}, LsofBusy},
		{"status 0 empty", LsofOutput{Status: 0}, LsofUnavailable},
		{"status 0 process only", LsofOutput{Stdout: []byte(proc)}, LsofUnavailable},
		{"status 1 with output", LsofOutput{Status: 1, Stdout: []byte(proc + file(paths[0]))}, LsofUnavailable},
		{"status 1 with stderr", LsofOutput{Status: 1, Stderr: []byte("lsof: WARNING")}, LsofUnavailable},
		{"status 0 with stderr", LsofOutput{Stdout: []byte(proc + file(paths[0])), Stderr: []byte("x")}, LsofUnavailable},
		{"overflow", LsofOutput{Stdout: []byte(proc + file(paths[0])), Overflow: true}, LsofUnavailable},
		{"file before process", LsofOutput{Stdout: []byte(file(paths[0]))}, LsofUnavailable},
		{"missing n", LsofOutput{Stdout: []byte(proc + rec("f5", "tREG"))}, LsofUnavailable},
		{"duplicate n", LsofOutput{Stdout: []byte(proc + rec("f5", "n"+paths[0], "n"+paths[0]))}, LsofUnavailable},
		{"path outside argv", LsofOutput{Stdout: []byte(proc + file("/etc/passwd"))}, LsofUnavailable},
		{"invalid pid", LsofOutput{Stdout: []byte(rec("pabc") + file(paths[0]))}, LsofUnavailable},
		{"zero pid", LsofOutput{Stdout: []byte(rec("p0") + file(paths[0]))}, LsofUnavailable},
		{"empty pid", LsofOutput{Stdout: []byte(rec("p") + file(paths[0]))}, LsofUnavailable},
		{"empty record", LsofOutput{Stdout: []byte(proc + "\n" + file(paths[0]))}, LsofUnavailable},
		{"missing record newline", LsofOutput{Stdout: []byte(strings.TrimSuffix(proc+file(paths[0]), "\n"))}, LsofUnavailable},
		{"nul truncated", LsofOutput{Stdout: []byte(proc + "f5\x00n" + paths[0] + "\n")}, LsofUnavailable},
		{"embedded newline", LsofOutput{Stdout: []byte(proc + "f5\x00n/data/codex\n-proxy.db\x00\n")}, LsofUnavailable},
		{"unknown record", LsofOutput{Stdout: []byte(proc + rec("x1"))}, LsofUnavailable},
		{"empty field", LsofOutput{Stdout: []byte(proc + "f5\x00\x00n" + paths[0] + "\x00\n")}, LsofUnavailable},
	}
	for status := 2; status < 256; status++ {
		cases = append(cases, struct {
			name string
			out  LsofOutput
			want LsofVerdict
		}{fmt.Sprintf("status %d", status), LsofOutput{Status: status}, LsofUnavailable})
	}
	for _, c := range cases {
		if got := ClassifyLsof(c.out, paths, nil); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	// The caller may ignore only its own records.
	own := func(h LsofHandle) bool { return h.PID == 123 && h.Path == paths[0] }
	if ClassifyLsof(LsofOutput{Stdout: []byte(proc + file(paths[0]))}, paths, own) != LsofClear {
		t.Fatal("own record not ignored")
	}
	if ClassifyLsof(LsofOutput{Stdout: []byte(proc + file(paths[0]) + file(paths[1]))}, paths, own) != LsofBusy {
		t.Fatal("ignore widened past its own record")
	}
}

func TestOpenHandlePreflightRunnerFixtures(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	// One fixture executable, selected by the name it is invoked through, so
	// the host scans a single new file.
	fixture := filepath.Join(dir, "fixture")
	body := `#!/bin/sh
case "${0##*/}" in
clear) exit 1 ;;
busy) printf 'p42\000\nf3\000n%s\000\n' "$3" ;;
stderr) echo warn >&2; exit 1 ;;
status) exit 7 ;;
signal) kill -9 $$ ;;
overflow) head -c 1100000 /dev/zero; exit 1 ;;
truncated) printf 'p42\000\nf3\000n%s' "$3" ;;
esac
`
	if err := os.WriteFile(fixture, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	script := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.Symlink(fixture, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	target := filepath.Join(dir, "db")
	clearTool := script("clear")
	var argv []string
	record := func(ctx context.Context, tool string, args []string) (LsofOutput, error) {
		argv = append([]string{tool}, args...)
		return ExecLsof(ctx, clearTool, args)
	}
	if OpenHandlePreflight(context.Background(), record, []string{target}, nil) != LsofClear {
		t.Fatal("clear fixture not clear")
	}
	if !slices.Equal(argv, []string{LsofPath, "-F0", "--", target}) {
		t.Fatalf("argv %q", argv)
	}
	runWith := func(tool string) LsofVerdict {
		return OpenHandlePreflight(context.Background(), func(ctx context.Context, _ string, args []string) (LsofOutput, error) {
			return ExecLsof(ctx, tool, args)
		}, []string{target}, nil)
	}
	if runWith(script("busy")) != LsofBusy {
		t.Fatal("busy fixture not busy")
	}
	noexec := filepath.Join(dir, "noexec")
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tool := range map[string]string{
		"missing":    filepath.Join(dir, "absent"),
		"permission": noexec,
		"stderr":     script("stderr"),
		"status":     script("status"),
		"signal":     script("signal"),
		"overflow":   script("overflow"),
		"truncated":  script("truncated"),
	} {
		if got := runWith(tool); got != LsofUnavailable {
			t.Fatalf("%s: got %v", name, got)
		}
	}
	if OpenHandlePreflight(context.Background(), nil, []string{target}, nil) != LsofUnavailable {
		t.Fatal("nil runner not unavailable")
	}
}

// ---------------------------------------------------------------------------
// Behavior.

func TestClaudeSettingsPreimageRestoreMatrix(t *testing.T) {
	for _, m := range matrices {
		t.Run(m.name, func(t *testing.T) {
			f := newFixture(t)
			env := testEnv()
			backup := f.backup("b")
			f.prepare(m, env, backup)
			if err := Verify(context.Background(), env, backup); err != nil {
				t.Fatalf("verify: %v", err)
			}
			if err := Restore(context.Background(), env, backup, f.settings); err != nil {
				t.Fatalf("restore: %v", err)
			}
			f.assertSettings(m.prior, 0o640)
			f.assertNoResidue()
			// Restore is idempotent once prior state is in place.
			if err := Restore(context.Background(), env, backup, f.settings); err != nil {
				t.Fatalf("second restore: %v", err)
			}
			f.assertSettings(m.prior, 0o640)
			entries, _ := os.ReadDir(backup)
			want := 1
			if m.prior != "" {
				want = 2
			}
			if len(entries) != want {
				t.Fatalf("backup layout has %d entries", len(entries))
			}
		})
	}
}

func TestClaudeSettingsPreimageRestoresCapturedGroup(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil || len(groups) < 2 {
		t.Skip("needs a supplementary group")
	}
	f := newFixture(t)
	env := testEnv()
	f.setSettings(matrices[0].prior, 0o640)
	target := groups[len(groups)-1]
	if err := os.Chown(f.settings, -1, target); err != nil {
		t.Skip("cannot change group")
	}
	backup := f.backup("b")
	if err := Capture(context.Background(), env, f.settings, backup); err != nil {
		t.Fatal(err)
	}
	f.setSettings(matrices[0].after, 0o600)
	if err := SealCurrent(context.Background(), env, f.settings, backup); err != nil {
		t.Fatal(err)
	}
	if err := Restore(context.Background(), env, backup, f.settings); err != nil {
		t.Fatal(err)
	}
	gid := statGID(t, f.settings)
	if gid != target {
		t.Fatalf("gid %d want %d", gid, target)
	}
}

func TestClaudeSettingsPreimageSealAndVerifyStates(t *testing.T) {
	f := newFixture(t)
	env := testEnv()
	backup := f.backup("b")
	f.setSettings(matrices[0].prior, 0o600)
	if err := Capture(context.Background(), env, f.settings, backup); err != nil {
		t.Fatal(err)
	}
	// Capture converges on rerun with the same identity.
	if err := Capture(context.Background(), env, f.settings, backup); err != nil {
		t.Fatalf("capture rerun: %v", err)
	}
	if err := Verify(context.Background(), env, backup); !errors.Is(err, ErrBackupNotSealed) {
		t.Fatalf("captured verify: %v", err)
	}
	if err := Restore(context.Background(), env, backup, f.settings); !errors.Is(err, ErrBackupNotSealed) {
		t.Fatalf("captured restore: %v", err)
	}
	f.setSettings(matrices[0].after, 0o600)
	if err := Capture(context.Background(), env, f.settings, backup); !errors.Is(err, ErrUnsafePathOrManifest) {
		t.Fatalf("capture over different identity: %v", err)
	}
	if err := SealCurrent(context.Background(), env, f.settings, backup); err != nil {
		t.Fatal(err)
	}
	if err := SealCurrent(context.Background(), env, f.settings, backup); err != nil {
		t.Fatalf("idempotent seal: %v", err)
	}
	f.setSettings(matrices[0].after+" ", 0o600)
	if err := SealCurrent(context.Background(), env, f.settings, backup); !errors.Is(err, ErrSettingsChanged) {
		t.Fatalf("reseal over changed identity: %v", err)
	}
	// CAS: restore refuses a changed current file and touches nothing.
	if err := Restore(context.Background(), env, backup, f.settings); !errors.Is(err, ErrSettingsChanged) {
		t.Fatalf("restore over changed file: %v", err)
	}
	f.assertSettings(matrices[0].after+" ", 0o600)
	f.assertNoResidue()
}

func TestClaudeSettingsPreimageRejectsUnsafeInputs(t *testing.T) {
	ctx := context.Background()
	env := testEnv()
	f := newFixture(t)
	f.setSettings(matrices[0].prior, 0o600)
	backup := f.backup("b")
	link := filepath.Join(f.root, "link")
	if err := os.Symlink(f.dir, link); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"relative settings":   Capture(ctx, env, "settings.json", backup),
		"dotdot settings":     Capture(ctx, env, f.dir+"/../claude-home/settings.json", backup),
		"symlinked parent":    Capture(ctx, env, filepath.Join(link, "settings.json"), backup),
		"trailing slash":      Capture(ctx, env, f.settings+"/", backup),
		"relative backup":     Capture(ctx, env, f.settings, "b"),
		"missing parent":      Capture(ctx, env, f.settings, filepath.Join(f.root, "absent", "b")),
		"verify absent":       Verify(ctx, env, filepath.Join(f.backups, "absent")),
		"restore absent":      Restore(ctx, env, filepath.Join(f.backups, "absent"), f.settings),
		"abandon relative":    AbandonCapture(ctx, env, "b"),
		"seal missing backup": SealCurrent(ctx, env, f.settings, filepath.Join(f.backups, "absent")),
	} {
		if !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A symlinked or hard-linked settings leaf is never read.
	target := filepath.Join(f.root, "target.json")
	_ = os.WriteFile(target, []byte("{}"), 0o600)
	_ = os.Remove(f.settings)
	_ = os.Symlink(target, f.settings)
	if err := Capture(ctx, env, f.settings, backup); !errors.Is(err, ErrUnsafePathOrManifest) {
		t.Fatalf("symlink leaf: %v", err)
	}
	_ = os.Remove(f.settings)
	_ = os.Link(target, f.settings)
	if err := Capture(ctx, env, f.settings, backup); !errors.Is(err, ErrUnsafePathOrManifest) {
		t.Fatalf("hard link leaf: %v", err)
	}
	_ = os.Remove(f.settings)
	f.setSettings(matrices[0].prior, 0o600)
	// An existing non-backup output is a collision.
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Capture(ctx, env, f.settings, backup); !errors.Is(err, ErrUnsafePathOrManifest) {
		t.Fatalf("collision: %v", err)
	}
	_ = os.Remove(backup)
	// Layout tampering is rejected by verify.
	tamper := []func(){
		func() { _ = os.WriteFile(filepath.Join(backup, "extra"), nil, 0o600) },
		func() { _ = os.Chmod(filepath.Join(backup, preimageName), 0o644) },
		func() { _ = os.Chmod(backup, 0o755) },
		func() { _ = os.WriteFile(filepath.Join(backup, sealTempName), nil, 0o600) },
		func() {
			_ = os.Link(filepath.Join(backup, manifestName), filepath.Join(f.root, "second-link"))
		},
		func() {
			data, _ := os.ReadFile(filepath.Join(backup, preimageName))
			data[0] ^= 1
			_ = os.WriteFile(filepath.Join(backup, preimageName), data, 0o600)
		},
		func() {
			data, _ := os.ReadFile(filepath.Join(backup, manifestName))
			_ = os.WriteFile(filepath.Join(backup, manifestName), append(data, ' '), 0o600)
		},
	}
	for i, apply := range tamper {
		t.Run(fmt.Sprint("tamper", i), func(t *testing.T) {
			g := newFixture(t)
			b := g.backup("b")
			g.prepare(matrices[0], env, b)
			backup, f = b, g
			apply()
			if err := Verify(ctx, env, b); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("tamper %d: %v", i, err)
			}
			if err := Restore(ctx, env, b, g.settings); err == nil {
				t.Fatalf("tamper %d restored", i)
			}
			g.assertSettings(matrices[0].after, 0o600)
		})
	}
}

func TestClaudeSettingsPreimageOfflinePreconditions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.setSettings(matrices[0].prior, 0o600)
	backup := f.backup("b")
	busy := Env{Inspector: &fakeInspector{busy: func(int) error { return ErrSettingsWriterActive }}, Lsof: clearLsof}
	if err := Capture(ctx, busy, f.settings, backup); !errors.Is(err, ErrSettingsWriterActive) {
		t.Fatalf("inspector busy: %v", err)
	}
	unknown := Env{Inspector: &fakeInspector{busy: func(int) error { return errors.New("x") }}, Lsof: clearLsof}
	if err := Capture(ctx, unknown, f.settings, backup); !errors.Is(err, ErrPreflightUnavailable) {
		t.Fatalf("inspector failure: %v", err)
	}
	if err := Capture(ctx, Env{Lsof: clearLsof}, f.settings, backup); !errors.Is(err, ErrPreflightUnavailable) {
		t.Fatalf("nil inspector: %v", err)
	}
	var seen [][]string
	handle := Env{Inspector: &fakeInspector{}, Lsof: func(_ context.Context, _ string, argv []string) (LsofOutput, error) {
		seen = append(seen, argv)
		out := fmt.Sprintf("p%d\x00\nf3\x00n%s\x00\n", os.Getpid()+1, f.settings)
		return LsofOutput{Stdout: []byte(out)}, nil
	}}
	if err := Capture(ctx, handle, f.settings, backup); !errors.Is(err, ErrSettingsWriterActive) {
		t.Fatalf("open handle: %v", err)
	}
	if len(seen) != 1 || !slices.Equal(seen[0], []string{"-F0", "--", f.dir, f.settings}) {
		t.Fatalf("lsof argv %q", seen)
	}
	self := Env{Inspector: &fakeInspector{}, Lsof: func(_ context.Context, _ string, argv []string) (LsofOutput, error) {
		out := fmt.Sprintf("p%d\x00\nfcwd\x00n%s\x00\n", os.Getpid(), f.dir)
		return LsofOutput{Stdout: []byte(out)}, nil
	}}
	if err := Capture(ctx, self, f.settings, backup); err != nil {
		t.Fatalf("own parent handle not ignored: %v", err)
	}
	if _, err := os.Lstat(backup); err != nil {
		t.Fatal("capture not published")
	}
	// Busy stable locks fail fast.
	set, _ := openLeaf(f.settings)
	defer set.close()
	lock, err := acquireLock(set.dir, PathLockName(f.settings))
	if err != nil {
		t.Fatal(err)
	}
	if err := SealCurrent(ctx, testEnv(), f.settings, backup); !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("held path lock: %v", err)
	}
	lock.release()
}

// TestClaudeSettingsPreimageOfflineBarriers makes the offline-writer check
// fail at every barrier of a restore and proves the next clear run converges.
func TestClaudeSettingsPreimageOfflineBarriers(t *testing.T) {
	for _, m := range matrices[:3] {
		t.Run(m.name, func(t *testing.T) {
			count := func() int {
				f := newFixture(t)
				insp := &fakeInspector{}
				env := Env{Inspector: insp, Lsof: clearLsof}
				f.prepare(m, env, f.backup("b"))
				insp.calls = 0
				if err := Restore(context.Background(), env, f.backup("b"), f.settings); err != nil {
					t.Fatal(err)
				}
				return insp.calls
			}()
			for k := 1; k <= count; k++ {
				f := newFixture(t)
				f.prepare(m, testEnv(), f.backup("b"))
				insp := &fakeInspector{busy: func(call int) error {
					if call == k {
						return ErrSettingsWriterActive
					}
					return nil
				}}
				err := Restore(context.Background(), Env{Inspector: insp, Lsof: clearLsof}, f.backup("b"), f.settings)
				if !errors.Is(err, ErrSettingsWriterActive) {
					t.Fatalf("barrier %d: %v", k, err)
				}
				if err := Restore(context.Background(), testEnv(), f.backup("b"), f.settings); err != nil {
					t.Fatalf("barrier %d rerun: %v", k, err)
				}
				f.assertSettings(m.prior, 0o640)
				f.assertNoResidue()
			}
		})
	}
}

var errCrash = errors.New("injected crash")

// recordPoints runs op once and returns every boundary it crossed.
func recordPoints(op func(Env) error) ([]string, error) {
	var points []string
	env := testEnv()
	env.Fault = func(point string) error { points = append(points, point); return nil }
	err := op(env)
	return points, err
}

func crashAt(n int) Env {
	env := testEnv()
	count := 0
	env.Fault = func(string) error {
		count++
		if count == n {
			return errCrash
		}
		return nil
	}
	return env
}

func TestClaudeSettingsPreimageRestoreCrashConvergence(t *testing.T) {
	for _, m := range matrices[:3] {
		t.Run(m.name, func(t *testing.T) {
			var points []string
			{
				f := newFixture(t)
				f.prepare(m, testEnv(), f.backup("a"))
				var err error
				points, err = recordPoints(func(env Env) error { return Restore(context.Background(), env, f.backup("a"), f.settings) })
				if err != nil || len(points) < 5 {
					t.Fatalf("record: %v %d", err, len(points))
				}
			}
			durableFrom := slices.Index(points, "recovery.intent.next.write") + 1
			if durableFrom == 0 {
				t.Fatal("intent boundary missing")
			}
			for i := range points {
				f := newFixture(t)
				f.prepare(m, testEnv(), f.backup("a"))
				if err := Restore(context.Background(), crashAt(i+1), f.backup("a"), f.settings); !errors.Is(err, errCrash) {
					t.Fatalf("point %d %s: %v", i, points[i], err)
				}
				// Before intent is durable nothing was mutated: recovery by a
				// different command leaves the sealed current state.
				base, baseMode := m.prior, os.FileMode(0o640)
				if i < durableFrom {
					base, baseMode = m.after, 0o600
				}
				switch i % 3 {
				case 0: // same backup restore finishes the transaction
					if err := Restore(context.Background(), testEnv(), f.backup("a"), f.settings); err != nil {
						t.Fatalf("point %s rerun: %v", points[i], err)
					}
					f.assertSettings(m.prior, 0o640)
				case 1: // a capture first recovers, then captures the exact state
					if err := Capture(context.Background(), testEnv(), f.settings, f.backup("c")); err != nil {
						t.Fatalf("point %s capture: %v", points[i], err)
					}
					f.assertSettings(base, baseMode)
					if readManifest(t, f.backup("c")).prior.exists != (base != "") {
						t.Fatalf("point %s captured transient state", points[i])
					}
				case 2: // a cross-backup cycle: capture B, edit, seal B, restore B
					if err := Capture(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
						t.Fatalf("point %s capture B: %v", points[i], err)
					}
					f.assertSettings(base, baseMode)
					f.setSettings(`{"second":"edit"}`, 0o600)
					if err := SealCurrent(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
						t.Fatalf("point %s seal B: %v", points[i], err)
					}
					if err := Restore(context.Background(), testEnv(), f.backup("b"), f.settings); err != nil {
						t.Fatalf("point %s restore B: %v", points[i], err)
					}
					f.assertSettings(base, baseMode)
				}
				f.assertNoResidue()
			}
		})
	}
}

// TestClaudeSettingsPreimageCrossBackupRecovery crashes a backup-A restore
// after quarantine, then seals a different backup: the seal first finishes A.
func TestClaudeSettingsPreimageCrossBackupRecovery(t *testing.T) {
	f := newFixture(t)
	m := matrices[0]
	f.prepare(m, testEnv(), f.backup("a"))
	env := testEnv()
	env.Fault = func(point string) error {
		if point == "restore.publish.rename" {
			return errCrash
		}
		return nil
	}
	if err := Restore(context.Background(), env, f.backup("a"), f.settings); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.settings); !os.IsNotExist(err) {
		t.Fatal("crash point did not leave settings quarantined")
	}
	// Seal of an unrelated backup B recovers A before reading settings.
	g := f.backup("b")
	if err := Capture(context.Background(), testEnv(), f.settings, g); err != nil {
		t.Fatal(err)
	}
	f.assertSettings(m.prior, 0o640)
	if !readManifest(t, g).prior.exists {
		t.Fatal("capture observed transient absence")
	}
	f.assertNoResidue()
}

func TestClaudeSettingsPreimageCaptureAndSealCrashConvergence(t *testing.T) {
	for _, m := range matrices {
		t.Run(m.name, func(t *testing.T) {
			f0 := newFixture(t)
			f0.setSettings(m.prior, 0o640)
			points, err := recordPoints(func(env Env) error { return Capture(context.Background(), env, f0.settings, f0.backup("b")) })
			if err != nil {
				t.Fatal(err)
			}
			for i := range points {
				f := newFixture(t)
				f.setSettings(m.prior, 0o640)
				if err := Capture(context.Background(), crashAt(i+1), f.settings, f.backup("b")); !errors.Is(err, errCrash) {
					t.Fatalf("capture point %s: %v", points[i], err)
				}
				if i%2 == 0 {
					if err := AbandonCapture(context.Background(), testEnv(), f.backup("b")); err != nil {
						t.Fatalf("abandon at %s: %v", points[i], err)
					}
				}
				if err := Capture(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
					t.Fatalf("capture rerun at %s: %v", points[i], err)
				}
				if _, err := os.Lstat(filepath.Join(f.backups, CaptureStageName(f.backup("b")))); !os.IsNotExist(err) {
					t.Fatalf("stage left at %s", points[i])
				}
				f.setSettings(m.after, 0o600)
				if err := SealCurrent(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
					t.Fatal(err)
				}
				if err := Restore(context.Background(), testEnv(), f.backup("b"), f.settings); err != nil {
					t.Fatal(err)
				}
				f.assertSettings(m.prior, 0o640)
			}
			f1 := newFixture(t)
			f1.setSettings(m.prior, 0o640)
			if err := Capture(context.Background(), testEnv(), f1.settings, f1.backup("b")); err != nil {
				t.Fatal(err)
			}
			f1.setSettings(m.after, 0o600)
			sealPoints, err := recordPoints(func(env Env) error { return SealCurrent(context.Background(), env, f1.settings, f1.backup("b")) })
			if err != nil {
				t.Fatal(err)
			}
			for i := range sealPoints {
				f := newFixture(t)
				f.setSettings(m.prior, 0o640)
				if err := Capture(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
					t.Fatal(err)
				}
				f.setSettings(m.after, 0o600)
				if err := SealCurrent(context.Background(), crashAt(i+1), f.settings, f.backup("b")); !errors.Is(err, errCrash) {
					t.Fatalf("seal point %s: %v", sealPoints[i], err)
				}
				if err := SealCurrent(context.Background(), testEnv(), f.settings, f.backup("b")); err != nil {
					t.Fatalf("seal rerun at %s: %v", sealPoints[i], err)
				}
				if err := Verify(context.Background(), testEnv(), f.backup("b")); err != nil {
					t.Fatalf("verify after %s: %v", sealPoints[i], err)
				}
			}
		})
	}
}

func TestClaudeSettingsPreimageRecoveryNamespace(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.prepare(matrices[0], testEnv(), f.backup("a"))
	prefix := restorePrefix(f.settings)
	// An unknown prefixed entry blocks every operation before settings reads.
	bad := filepath.Join(f.dir, prefix+"zz")
	_ = os.WriteFile(bad, nil, 0o600)
	for _, err := range []error{
		Capture(ctx, testEnv(), f.settings, f.backup("x")),
		SealCurrent(ctx, testEnv(), f.settings, f.backup("a")),
		Restore(ctx, testEnv(), f.backup("a"), f.settings),
	} {
		if !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("unknown entry: %v", err)
		}
	}
	_ = os.Remove(bad)
	// Two transactions for the same path are ambiguous.
	a := filepath.Join(f.dir, prefix+strings.Repeat("a", 64)+".json")
	b := filepath.Join(f.dir, prefix+strings.Repeat("b", 64)+".json")
	_ = os.WriteFile(a, []byte("{}"), 0o600)
	_ = os.WriteFile(b, []byte("{}"), 0o600)
	if err := Restore(ctx, testEnv(), f.backup("a"), f.settings); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("two transactions: %v", err)
	}
	_ = os.Remove(a)
	_ = os.Remove(b)
	// A sole partial next-file with no manifest/temp/quarantine is scratch.
	env := testEnv()
	env.Fault = func(point string) error {
		if point == "recovery.intent.next.write" {
			return errCrash
		}
		return nil
	}
	if err := Restore(ctx, env, f.backup("a"), f.settings); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	if err := Restore(ctx, testEnv(), f.backup("a"), f.settings); err != nil {
		t.Fatalf("partial next recovery: %v", err)
	}
	f.assertSettings(matrices[0].prior, 0o640)
	f.assertNoResidue()
	// A wrong-mode next-file is not trusted scratch.
	g := newFixture(t)
	g.prepare(matrices[0], testEnv(), g.backup("a"))
	if err := Restore(ctx, env, g.backup("a"), g.settings); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(g.dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json.next") {
			_ = os.Chmod(filepath.Join(g.dir, e.Name()), 0o644)
		}
	}
	if err := Restore(ctx, testEnv(), g.backup("a"), g.settings); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("untrusted next: %v", err)
	}
}

func readManifest(t *testing.T, backup string) backupManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(backup, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	m, err := decodeBackupManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestClaudeSettingsPreimageResultCodes(t *testing.T) {
	cases := map[error]string{
		nil: "ok", ErrInvalidGrammar: "invalid_grammar", ErrUnsafePathOrManifest: "unsafe_path_or_manifest",
		ErrSettingsWriterActive: "settings_writer_active", ErrIOOrFsyncFailure: "io_or_fsync_failure",
		ErrPreflightUnavailable: "preflight_unavailable", ErrSettingsChanged: "settings_changed",
		errors.New(priorCanary): "internal_failure",
	}
	for err, want := range cases {
		if got, _ := Result(err); got != want {
			t.Fatalf("%v: %s", err, got)
		}
	}
}
