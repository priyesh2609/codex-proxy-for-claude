package acceptance

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// These tests prove the operator-facing wrapper is a thin argv-preserving
// exec of the Go helper. They never read or write a real Claude settings file.

func preimageWrapper(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../scripts/claude-settings-preimage.sh")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestClaudeSettingsPreimageWrapperIsThinExec(t *testing.T) {
	data := preimageWrapper(t)
	var code []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		code = append(code, trimmed)
	}
	want := []string{
		"set -euo pipefail",
		`exec "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)/bin/claude-settings-preimage" "$@"`,
	}
	if !strings.HasPrefix(string(data), "#!/bin/bash\n") || strings.Join(code, "\n") != strings.Join(want, "\n") {
		t.Fatalf("wrapper is not the frozen thin exec: %q", code)
	}
	forbidden := regexp.MustCompile(`\b(cp|mv|rm|ln|install|shasum|sha256sum|openssl|python3?|perl|mktemp|chmod|chown|touch|tee|rename|lsof|pgrep|ps|go run)\b|>|\.claude|settings\.json|CODEX_HOME`)
	for _, line := range code {
		if forbidden.MatchString(line) {
			t.Fatalf("wrapper contains logic outside the Go helper: %q", line)
		}
	}
}

func TestClaudeSettingsPreimageWrapperPreservesArgv(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"scripts", "bin"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "claude-settings-preimage.sh"), preimageWrapper(t), 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(root, "argv")
	fake := "#!/bin/bash\nprintf '%s\\0' \"$@\" > \"" + record + "\"\nexit 7\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "claude-settings-preimage"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"restore", "--backup", "/a b/*", "--settings", "", "line\nbreak", "--offline", "-x", "$HOME"}
	cmd := exec.Command(filepath.Join(root, "scripts", "claude-settings-preimage.sh"), args...)
	cmd.Dir = t.TempDir()
	err = cmd.Run()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 7 {
		t.Fatalf("exit status not propagated: %v", err)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte(strings.Join(args, "\x00") + "\x00"); !bytes.Equal(got, want) {
		t.Fatalf("argv changed: %q", got)
	}
}

func TestClaudeSettingsPreimageWrapperRealHelper(t *testing.T) {
	repo, err := filepath.EvalSymlinks("../..")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"scripts", "bin"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "claude-settings-preimage.sh"), preimageWrapper(t), 0o700); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(root, "bin", "claude-settings-preimage"), "./cmd/claude-settings-preimage")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	wrapper := filepath.Join(root, "scripts", "claude-settings-preimage.sh")
	for _, c := range []struct {
		args []string
		out  string
		code int
	}{
		{nil, "invalid_grammar\n", 2},
		{[]string{"capture", "--settings", "relative.json", "--backup", filepath.Join(root, "b"), "--offline"}, "unsafe_path_or_manifest\n", 3},
		{[]string{"verify", "--backup", filepath.Join(root, "absent", "b")}, "unsafe_path_or_manifest\n", 3},
	} {
		cmd := exec.Command(wrapper, c.args...)
		cmd.Dir = t.TempDir()
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if string(out) != c.out || code != c.code {
			t.Fatalf("%q: %q %d", c.args, out, code)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "b")); !os.IsNotExist(err) {
		t.Fatal("rejected capture created output")
	}
}
