//go:build darwin

package settingsbackup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestClaudeSettingsPreimageProcessClassification(t *testing.T) {
	paths := map[int]string{}
	d := &darwinInspector{self: 10, uid: 501, cliPaths: []string{"/opt/cli/claude-bin"}, pathOf: func(pid int) (string, error) {
		if p, ok := paths[pid]; ok {
			return p, nil
		}
		return "", unix.ESRCH
	}}
	self := procRecord{pid: 10, uid: 501, comm: "claude-settings-"}
	cases := []struct {
		name string
		rec  procRecord
		path string
		want error
	}{
		{"cli short name", procRecord{pid: 20, uid: 501, comm: "claude"}, "/x/claude", ErrSettingsWriterActive},
		{"desktop short name", procRecord{pid: 20, uid: 502, comm: "Claude"}, "", ErrSettingsWriterActive},
		{"helper", procRecord{pid: 20, uid: 502, comm: "Claude Helper"}, "", ErrSettingsWriterActive},
		{"helper gpu truncated", procRecord{pid: 20, uid: 502, comm: "Claude Helper (G"}, "", ErrSettingsWriterActive},
		{"helper renderer truncated", procRecord{pid: 20, uid: 502, comm: "Claude Helper (R"}, "", ErrSettingsWriterActive},
		{"helper plugin truncated", procRecord{pid: 20, uid: 502, comm: "Claude Helper (P"}, "", ErrSettingsWriterActive},
		{"installed cli path", procRecord{pid: 20, uid: 501, comm: "node"}, "/opt/cli/claude-bin", ErrSettingsWriterActive},
		{"app bundle path", procRecord{pid: 20, uid: 501, comm: "renamed"}, "/Applications/Claude.app/Contents/Frameworks/Claude Helper (Plugin)", ErrSettingsWriterActive},
		{"bundle wrong basename", procRecord{pid: 20, uid: 501, comm: "crashpad"}, "/Applications/Claude.app/Contents/MacOS/crashpad", nil},
		{"repository path with claude", procRecord{pid: 20, uid: 501, comm: "go"}, "/src/codex-proxy-for-claude/bin/go", nil},
		{"helper binary", procRecord{pid: 20, uid: 501, comm: "claude-settings-"}, "/repo/bin/claude-settings-preimage", nil},
		{"non-consecutive bundle", procRecord{pid: 20, uid: 501, comm: "x"}, "/Claude.app/x/Contents/Claude", nil},
		{"zombie", procRecord{pid: 20, uid: 501, comm: "claude", zombie: true}, "", nil},
		{"vanished", procRecord{pid: 21, uid: 501, comm: "bash"}, "", nil},
		{"other uid unresolved", procRecord{pid: 22, uid: 0, comm: "launchd"}, "", nil},
	}
	for _, c := range cases {
		clear(paths)
		if c.path != "" {
			paths[c.rec.pid] = c.path
		}
		if got := d.classify([]procRecord{self, c.rec}); !errors.Is(got, c.want) && !(got == nil && c.want == nil) {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	unavailable := [][]procRecord{
		nil,
		{self, self},
		{{pid: 20, uid: 501, comm: "bash"}},
		{self, {pid: -1}},
	}
	big := make([]procRecord, maxSnapshotPIDs+1)
	for i := range big {
		big[i] = procRecord{pid: i + 100}
	}
	unavailable = append(unavailable, big)
	for i, records := range unavailable {
		if got := d.classify(records); !errors.Is(got, ErrPreflightUnavailable) {
			t.Fatalf("unavailable case %d: %v", i, got)
		}
	}
	d.pathOf = func(int) (string, error) { return "", unix.EPERM }
	if got := d.classify([]procRecord{self, {pid: 30, uid: 501, comm: "bash"}}); !errors.Is(got, ErrPreflightUnavailable) {
		t.Fatalf("path failure: %v", got)
	}
}

// TestClaudeSettingsPreimageProcessSubprocesses runs real fixture processes
// through the real KERN_PROC_ALL snapshot and PID-path API, restricted to the
// fixtures so unrelated live processes on the host never affect the result.
func TestClaudeSettingsPreimageProcessSubprocesses(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Apple platform binaries refuse to run once copied, so the fixture is a
	// freshly built Go sleeper copied under each executable name.
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "go.mod"), []byte("module sleeper\n\ngo 1.21\n"), 0o600)
	_ = os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(30 * time.Second) }\n"), 0o600)
	build := exec.Command("go", "build", "-o", filepath.Join(root, "sleeper"), ".")
	build.Dir = src
	build.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sleeper: %v %s", err, out)
	}
	sleep, err := os.ReadFile(filepath.Join(root, "sleeper"))
	if err != nil {
		t.Fatal(err)
	}
	install := func(rel string) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, sleep, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cli := install("cli/installed-cli")
	cases := []struct {
		rel  string
		args []string
		want error
	}{
		{"bin/claude", nil, ErrSettingsWriterActive},
		{"bin/Claude Helper (GPU)", nil, ErrSettingsWriterActive},
		{"x/Claude.app/Contents/MacOS/Claude Helper (Renderer)", nil, ErrSettingsWriterActive},
		{"cli/installed-cli", nil, ErrSettingsWriterActive},
		{"claude/sleep", nil, nil},
		{"bin/claude-settings-preimage", nil, nil},
		{"bin/sleep", []string{"claude"}, nil},
		{"y/Claude.app/Contents/MacOS/sleep", nil, nil},
	}
	for _, c := range cases {
		path := cli
		if c.rel != "cli/installed-cli" {
			path = install(c.rel)
		}
		cmd := exec.Command(path, append([]string{"30"}, c.args...)...)
		if c.args != nil {
			cmd = exec.Command(path, "30")
			cmd.Args = append(cmd.Args, c.args...)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("%s: start: %v", c.rel, err)
		}
		pid := cmd.Process.Pid
		var got error
		deadline := time.Now().Add(5 * time.Second)
		for {
			records, err := snapshotProcesses()
			if err != nil {
				t.Fatal(err)
			}
			var mine []procRecord
			found := false
			for _, r := range records {
				if r.pid == os.Getpid() || r.pid == pid {
					mine = append(mine, r)
					found = found || r.pid == pid
				}
			}
			d := &darwinInspector{self: os.Getpid(), uid: uint32(os.Getuid()), cliPaths: []string{cli}, pathOf: processPath}
			got = d.classify(mine)
			// exec replaces the forked image asynchronously; retry until the
			// fixture's own executable name is visible.
			if found && (got != nil || c.want == nil) {
				if p, err := processPath(pid); err == nil && p == path {
					break
				}
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if !errors.Is(got, c.want) && !(got == nil && c.want == nil) {
			t.Fatalf("%s: got %v want %v", c.rel, got, c.want)
		}
		// After exit and reaping the fixture is no longer a writer.
		records, err := snapshotProcesses()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			if r.pid == pid && !r.zombie {
				t.Fatalf("%s: reaped fixture still listed", c.rel)
			}
		}
	}
	// The production inspector returns one of the closed results.
	if err := NewProcessInspector().Inspect(context.Background()); err != nil &&
		!errors.Is(err, ErrSettingsWriterActive) && !errors.Is(err, ErrPreflightUnavailable) {
		t.Fatalf("production inspector: %v", err)
	}
	if p, err := processPath(os.Getpid()); err != nil || !filepath.IsAbs(p) {
		t.Fatalf("own path: %v", err)
	}
}
