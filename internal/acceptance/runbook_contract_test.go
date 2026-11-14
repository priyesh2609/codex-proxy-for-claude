package acceptance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/settingsbackup"
	"codex-proxy-for-claude/internal/store"
)

// The literal operator commands in docs/OPERATIONS.md "## Data backup and
// restore". The runbook contract executes exactly this grammar.
const (
	runbookBackupLine  = `./bin/codex-proxy data backup --data-dir '<absolute-data-dir>' --output '<absolute-new-backup-dir>'`
	runbookRestoreLine = `./bin/codex-proxy data restore --backup '<absolute-backup-dir>' --data-dir '<absolute-empty-target-dir>'`
)

// runbookArgs turns a documented command line into argv after the binary,
// substituting each single-quoted <placeholder>.
func runbookArgs(t *testing.T, line string, values map[string]string) []string {
	t.Helper()
	fields := strings.Fields(strings.TrimPrefix(line, "./bin/codex-proxy "))
	for i, field := range fields {
		if strings.HasPrefix(field, "'<") && strings.HasSuffix(field, ">'") {
			value, ok := values[strings.Trim(field, "'")]
			if !ok {
				t.Fatalf("unmapped placeholder %s", field)
			}
			fields[i] = value
		}
	}
	return fields
}

type treeFile struct {
	mode fs.FileMode
	sum  [32]byte
}

// snapshot records every path, mode, and content digest below root.
func snapshot(t *testing.T, root string) map[string]treeFile {
	t.Helper()
	out := map[string]treeFile{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		entry := treeFile{mode: info.Mode()}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entry.sum = sha256.Sum256(data)
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameSnapshot(a, b map[string]treeFile) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// priorVersionOpener stands in for the pre-v12 binary: it only ever reads a
// disposable copy and refuses any directory already migrated to 12.
type priorVersionOpener struct{ opened []string }

func (o *priorVersionOpener) schema(t *testing.T, dataDir string) (int, int) {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "clone")
	if err := os.Mkdir(clone, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if data, err := os.ReadFile(filepath.Join(dataDir, "codex-proxy.db"+suffix)); err == nil {
			if err := os.WriteFile(filepath.Join(clone, "codex-proxy.db"+suffix), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(clone, "codex-proxy.db"), RawQuery: "mode=ro&_pragma=query_only%281%29"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, rows int
	if err := db.QueryRow(`SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM usage_records WHERE request_id = 'req-legacy'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return version, rows
}

func (o *priorVersionOpener) open(t *testing.T, dataDir string) {
	t.Helper()
	if version, rows := o.schema(t, dataDir); version != 11 || rows != 1 {
		t.Fatalf("prior-version opener given schema %d with %d legacy rows", version, rows)
	}
	o.opened = append(o.opened, dataDir)
}

func TestStoppedBackupRestoreContract(t *testing.T) {
	operations, err := os.ReadFile("../../docs/OPERATIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{runbookBackupLine, runbookRestoreLine} {
		if !bytes.Contains(operations, []byte(line)) {
			t.Fatalf("docs/OPERATIONS.md lacks the literal runbook command %q", line)
		}
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	// A stopped version-11 directory written by the real migrations 1..11.
	writer := exec.Command("go", "test", "./internal/store", "-run", "^TestDataBackupLegacyFixtureWriter$", "-count=1")
	writer.Dir = "../.."
	writer.Env = append(os.Environ(), "CODEX_PROXY_BACKUP_LEGACY_FIXTURE_DIR="+dataDir)
	if out, err := writer.CombinedOutput(); err != nil {
		t.Fatalf("legacy fixture: %v %s", err, out)
	}
	for name, content := range map[string]string{"credentials.key": "credential-key-fixture", "signature.key": "signature-key-fixture"} {
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "diagnostics"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "diagnostics", "errors.jsonl"), []byte("{\"code\":\"fixture\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := snapshot(t, dataDir)
	for _, name := range []string{"codex-proxy.db", "codex-proxy.db-wal", "codex-proxy.db-shm"} {
		if _, ok := original[name]; !ok {
			t.Fatalf("fixture lacks %s", name)
		}
	}
	opener := &priorVersionOpener{}

	backup := filepath.Join(root, "backup-pre-v12")
	options := cli.Options{DataLsof: func(context.Context, string, []string) (settingsbackup.LsofOutput, error) {
		return settingsbackup.LsofOutput{Status: 1}, nil
	}}
	run := func(line string, values map[string]string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.RunWithOptions(context.Background(), append([]string{}, runbookArgs(t, line, values)...), &stdout, &stderr, options)
		return code, stdout.String(), stderr.String()
	}
	backupValues := map[string]string{"<absolute-data-dir>": dataDir, "<absolute-new-backup-dir>": backup}

	// A running lock-aware server or second maintenance process holds the
	// data-directory lock: backup refuses before creating anything.
	server, err := store.LockDataDir(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(runbookBackupLine, backupValues); code != 4 || stderr != "data_dir_busy\n" {
		t.Fatalf("backup against a live holder: %d %q", code, stderr)
	}
	server.Release()
	if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused backup created output")
	}

	if code, stdout, stderr := run(runbookBackupLine, backupValues); code != 0 || stdout != "backup_complete\n" || stderr != "" {
		t.Fatalf("backup: %d %q %q", code, stdout, stderr)
	}
	if !sameSnapshot(snapshot(t, dataDir), original) {
		t.Fatal("backup changed the stopped source")
	}
	manifest, err := store.ReadBackup(backup)
	if err != nil || manifest.SourceSchemaVersion != 11 || manifest.SourceRootMode != 0o700 {
		t.Fatalf("manifest: %v", err)
	}
	if !sameSnapshot(snapshot(t, filepath.Join(backup, "data")), original) {
		t.Fatal("backup is not the complete directory")
	}
	if _, err := os.Lstat(filepath.Join(backup, "data", "data.codex-proxy.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lock sidecar archived")
	}

	// Upgrade: the forward-only migration 12 runs on the original.
	upgraded, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = upgraded.Close()
	if version, _ := opener.schema(t, dataDir); version != 12 {
		t.Fatalf("upgrade left schema %d", version)
	}

	// Rollback: stop, set the v12 directory aside (never handing it to the
	// prior-version opener), and restore the pre-v12 backup in its place.
	if err := os.Rename(dataDir, filepath.Join(root, "data-v12-retained")); err != nil {
		t.Fatal(err)
	}
	restoreValues := map[string]string{"<absolute-backup-dir>": backup, "<absolute-empty-target-dir>": dataDir}
	maintenance, err := store.LockDataDir(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(runbookRestoreLine, restoreValues); code != 4 || stderr != "data_dir_busy\n" {
		t.Fatalf("restore against a live holder: %d %q", code, stderr)
	}
	maintenance.Release()
	if _, err := os.Lstat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused restore mutated the destination")
	}
	if code, stdout, stderr := run(runbookRestoreLine, restoreValues); code != 0 || stdout != "restore_complete\n" || stderr != "" {
		t.Fatalf("restore: %d %q %q", code, stdout, stderr)
	}
	if !sameSnapshot(snapshot(t, dataDir), original) {
		t.Fatal("restore is not byte, mode, and tree identical to the pre-v12 directory")
	}
	opener.open(t, dataDir)
	if len(opener.opened) != 1 || opener.opened[0] != dataDir {
		t.Fatal("prior-version opener was given another directory")
	}

	// Corrupted, partial, domain-mixed, or live-target restores fail before
	// any destination mutation.
	for name, damage := range map[string]func(){
		"domain_mixed": func() {
			_ = os.WriteFile(filepath.Join(backup, "config.yaml"), []byte("x"), 0o600)
		},
		"corrupted": func() {
			_ = os.Remove(filepath.Join(backup, "config.yaml"))
			_ = os.WriteFile(filepath.Join(backup, "data", "signature.key"), []byte("signature-key-fixturX"), 0o600)
		},
		"partial": func() {
			_ = os.Remove(filepath.Join(backup, "data", "diagnostics", "errors.jsonl"))
		},
	} {
		damage()
		target := filepath.Join(root, "target-"+name)
		code, _, stderr := run(runbookRestoreLine, map[string]string{"<absolute-backup-dir>": backup, "<absolute-empty-target-dir>": target})
		if code != 3 || stderr != "unsafe_path_or_manifest\n" {
			t.Fatalf("%s restore: %d %q", name, code, stderr)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s restore mutated the destination", name)
		}
	}
}
