package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/settingsbackup"
	"codex-proxy-for-claude/internal/store"
)

func dataLsof(status int) settingsbackup.LsofRunner {
	return func(context.Context, string, []string) (settingsbackup.LsofOutput, error) {
		return settingsbackup.LsofOutput{Status: status}, nil
	}
}

func runData(t *testing.T, options cli.Options, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), append([]string{"data"}, args...), &stdout, &stderr, options)
	return code, stdout.String(), stderr.String()
}

// stoppedCLIDataDir returns a canonical stopped data directory holding a
// current store, keys, and diagnostics.
func stoppedCLIDataDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	database, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = database.Close()
	for name, content := range map[string]string{"credentials.key": "c", "signature.key": "s"} {
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "diagnostics"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

func TestDataBackupCLIGrammarIsLiteral(t *testing.T) {
	secret := "/private/tmp/secret-canary-path"
	for _, args := range [][]string{
		nil,
		{"backup"},
		{"backup", secret, secret},
		{"backup", "--data-dir", secret},
		{"backup", "--output", secret, "--data-dir", secret},
		{"backup", "--data-dir=" + secret, "--output=" + secret},
		{"backup", "--data-dir", secret, "--output", secret, "--extra"},
		{"backup", "--data-dir", "", "--output", secret},
		{"restore", "--data-dir", secret, "--backup", secret},
		{"restore", "--backup", secret, "--output", secret},
		{"verify", "--backup", secret, "--data-dir", secret},
	} {
		code, stdout, stderr := runData(t, cli.Options{}, args...)
		if code != 2 || stdout != "" || stderr != "invalid_grammar\n" {
			t.Fatalf("%q: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestDataBackupAndDataRestoreCLIExitsAreFixed(t *testing.T) {
	dataDir := stoppedCLIDataDir(t)
	parent := filepath.Dir(dataDir)
	backup := filepath.Join(parent, "backup")
	clear := cli.Options{DataLsof: dataLsof(1)}
	assertExit := func(code int, stdout, stderr string, wantCode int, wantOut, wantErr string) {
		t.Helper()
		if code != wantCode || stdout != wantOut || stderr != wantErr {
			t.Fatalf("code=%d stdout=%q stderr=%q; want %d %q %q", code, stdout, stderr, wantCode, wantOut, wantErr)
		}
		if strings.Contains(stdout+stderr, parent) {
			t.Fatal("output named a path")
		}
	}

	code, stdout, stderr := runData(t, cli.Options{DataLsof: dataLsof(2)}, "backup", "--data-dir", dataDir, "--output", backup)
	assertExit(code, stdout, stderr, 6, "", "preflight_unavailable\n")

	lock, err := store.LockDataDir(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runData(t, clear, "backup", "--data-dir", dataDir, "--output", backup)
	assertExit(code, stdout, stderr, 4, "", "data_dir_busy\n")
	lock.Release()

	code, stdout, stderr = runData(t, clear, "backup", "--data-dir", dataDir, "--output", filepath.Join(dataDir, "inside"))
	assertExit(code, stdout, stderr, 3, "", "unsafe_path_or_manifest\n")

	code, stdout, stderr = runData(t, clear, "backup", "--data-dir", dataDir, "--output", backup)
	assertExit(code, stdout, stderr, 0, "backup_complete\n", "")

	code, stdout, stderr = runData(t, clear, "backup", "--data-dir", dataDir, "--output", backup)
	assertExit(code, stdout, stderr, 3, "", "unsafe_path_or_manifest\n")

	target := filepath.Join(parent, "restored")
	code, stdout, stderr = runData(t, clear, "restore", "--backup", backup, "--data-dir", target)
	assertExit(code, stdout, stderr, 0, "restore_complete\n", "")

	code, stdout, stderr = runData(t, clear, "restore", "--backup", backup, "--data-dir", target)
	assertExit(code, stdout, stderr, 3, "", "unsafe_path_or_manifest\n")

	// A target parent the process cannot write fails with the fixed I/O
	// result once the (pre-created) lock sidecar is held.
	locked := filepath.Join(parent, "readonly")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "data.codex-proxy.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if os.Geteuid() != 0 {
		code, stdout, stderr = runData(t, clear, "restore", "--backup", backup, "--data-dir", filepath.Join(locked, "data"))
		assertExit(code, stdout, stderr, 5, "", "io_or_fsync_failure\n")
	}
}
