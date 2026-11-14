package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"codex-proxy-for-claude/internal/settingsbackup"
)

const backupHelperEnv = "CODEX_PROXY_BACKUP_HOLD_OPEN"

func backupTemp(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func clearLsof(context.Context, string, []string) (settingsbackup.LsofOutput, error) {
	return settingsbackup.LsofOutput{Status: 1}, nil
}

func clearOptions() BackupOptions { return BackupOptions{Lsof: clearLsof} }

func narrowLimits(t *testing.T, change func(*backupLimitSet)) {
	t.Helper()
	saved := backupLimits
	change(&backupLimits)
	t.Cleanup(func() { backupLimits = saved })
}

func setHook[T any](t *testing.T, slot *T, value T) {
	t.Helper()
	*slot = value
	t.Cleanup(func() { var zero T; *slot = zero })
}

// stoppedDataDir builds a stopped data directory at schema version n (12
// means a fresh current store) with WAL/SHM, 0600 keys, and diagnostics.
func stoppedDataDir(t *testing.T, n int) string {
	t.Helper()
	dataDir := filepath.Join(backupTemp(t), "data")
	if n == 12 {
		database, err := Open(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		dir, db := legacyDatabase(t, n)
		insertLegacyUsage(t, db, "req-1", "pro", 42)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir, dataDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		path := filepath.Join(dataDir, databaseName+suffix)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			mustWrite(t, path, nil, 0o600)
		}
	}
	mustWrite(t, filepath.Join(dataDir, "credentials.key"), bytes.Repeat([]byte{7}, 32), 0o600)
	mustWrite(t, filepath.Join(dataDir, "signature.key"), bytes.Repeat([]byte{9}, 32), 0o600)
	if err := os.Mkdir(filepath.Join(dataDir, "diagnostics"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dataDir, "diagnostics", "errors.jsonl"), []byte("{\"code\":\"x\"}\n"), 0o600)
	if err := os.Mkdir(filepath.Join(dataDir, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dataDir, "odd\tname ü"), []byte("raw"), 0o640)
	return dataDir
}

func mustWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func inventoryOf(t *testing.T, dir string) inventory {
	t.Helper()
	fd, err := unix.Open(dir, dirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	inv, err := takeInventory(fd)
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func ledgerOf(t *testing.T, dataDir string) []int {
	t.Helper()
	// Read through a disposable copy so the assertion itself never opens the
	// data directory with SQLite.
	clone := filepath.Join(backupTemp(t), "clone")
	if err := os.Mkdir(clone, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(filepath.Join(dataDir, databaseName+suffix))
		if err == nil {
			mustWrite(t, filepath.Join(clone, databaseName+suffix), data, 0o600)
		}
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(clone, databaseName), RawQuery: "mode=ro&_pragma=query_only%281%29"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func assertNoResidue(t *testing.T, parent string, allowed ...string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !slices.Contains(allowed, entry.Name()) {
			t.Fatalf("unexpected residue %q", entry.Name())
		}
	}
}

func goldenManifest() BackupManifest {
	file := func(segments []string, mode uint32, content string) BackupEntry {
		return BackupEntry{Segments: segments, Mode: mode, Size: uint64(len(content)), SHA256: sha256.Sum256([]byte(content))}
	}
	return BackupManifest{
		SourceSchemaVersion: 11,
		SourceRootMode:      0o700,
		Entries: []BackupEntry{
			file([]string{"codex-proxy.db"}, 0o600, "db"),
			file([]string{"codex-proxy.db-shm"}, 0o600, ""),
			file([]string{"codex-proxy.db-wal"}, 0o600, "wal"),
			file([]string{"credentials.key"}, 0o600, "key"),
			{Directory: true, Segments: []string{"diagnostics"}, Mode: 0o700},
			file([]string{"diagnostics", "errors.jsonl"}, 0o600, "{}\n"),
			{Directory: true, Segments: []string{"empty"}, Mode: 0o750},
		},
	}
}

func TestDataBackupManifestGolden(t *testing.T) {
	golden, err := os.ReadFile("testdata/backup_manifest_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeBackupManifest(goldenManifest())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, golden) {
		t.Fatalf("manifest drifted from golden:\n%s\n%s", encoded, golden)
	}
	decoded, err := DecodeBackupManifest(golden)
	if err != nil {
		t.Fatal(err)
	}
	again, err := EncodeBackupManifest(decoded)
	if err != nil || !bytes.Equal(again, golden) {
		t.Fatal("round trip changed manifest")
	}
	if !strings.HasPrefix(string(golden), `{"schema":"codex-proxy-data-backup-v1","version":1,"source_schema_version":11,"source_root_mode":448,"entry_count":7,"total_file_bytes":11,"tree_sha256":"`) {
		t.Fatal("root key order drifted")
	}
}

func TestDataBackupManifestRejectsMalformed(t *testing.T) {
	golden, err := os.ReadFile("testdata/backup_manifest_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	g := string(golden)
	replace := func(old, new string) string {
		if !strings.Contains(g, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(g, old, new, 1)
	}
	cases := map[string]string{
		"missing_lf":       strings.TrimSuffix(g, "\n"),
		"extra_lf":         g + "\n",
		"trailing_json":    g + "{}\n",
		"leading_space":    " " + g,
		"unknown_field":    replace(`"version":1,`, `"version":1,"extra":0,`),
		"duplicate_key":    replace(`"version":1,`, `"version":1,"version":1,`),
		"reordered_keys":   replace(`"schema":"codex-proxy-data-backup-v1","version":1`, `"version":1,"schema":"codex-proxy-data-backup-v1"`),
		"missing_key":      replace(`"source_root_mode":448,`, ``),
		"wrong_schema":     replace(`codex-proxy-data-backup-v1`, `codex-proxy-data-backup-v2`),
		"unknown_version":  replace(`"version":1`, `"version":2`),
		"float_version":    replace(`"version":1`, `"version":1.0`),
		"entry_count":      replace(`"entry_count":7`, `"entry_count":6`),
		"total_bytes":      replace(`"total_file_bytes":11`, `"total_file_bytes":12`),
		"uppercase_hex":    replace(`"tree_sha256":"`, `"tree_sha256":"`) + "",
		"tree_digest":      g[:strings.Index(g, `"tree_sha256":"`)+15] + "0" + g[strings.Index(g, `"tree_sha256":"`)+16:],
		"padded_b64":       replace(`"ZW1wdHk"`, `"ZW1wdHk="`),
		"std_b64":          replace(`"segments_b64":["ZW1wdHk"]`, `"segments_b64":["ZW1wdHk","a+b"]`),
		"escaped_string":   replace(`"kind":"directory"`, `"kind":"director`+"\\"+`u0079"`),
		"unknown_kind":     replace(`"kind":"directory"`, `"kind":"symlink"`),
		"dir_with_size":    replace(`"ZW1wdHk"],"mode":488}`, `"ZW1wdHk"],"mode":488,"size":0}`),
		"negative_mode":    replace(`"mode":488`, `"mode":-488`),
		"setuid_mode":      replace(`"mode":488`, `"mode":2536`),
		"file_missing_sha": replace(`"size":3,"sha256":"`, `"size":3,"sha":"`),
		"whitespace":       replace(`"version":1`, `"version": 1`),
	}
	for name, input := range cases {
		if name == "uppercase_hex" {
			i := strings.Index(g, `"tree_sha256":"`) + 15
			input = g[:i] + strings.ToUpper(g[i:i+64]) + g[i+64:]
			if input == g {
				continue
			}
		}
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeBackupManifest([]byte(input)); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("accepted malformed manifest: %v", err)
			}
		})
	}
}

func TestDataBackupManifestPathGrammarAndLimits(t *testing.T) {
	base := goldenManifest()
	file := func(segments ...string) BackupEntry {
		return BackupEntry{Segments: segments, Mode: 0o600, SHA256: sha256.Sum256(nil)}
	}
	deep := make([]string, 33)
	for i := range deep {
		deep[i] = "d"
	}
	long := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		long = append(long, strings.Repeat("x", 250))
	}
	cases := map[string][]BackupEntry{
		"dot":            {file(".")},
		"dotdot":         {file("..")},
		"slash":          {file("a/b")},
		"nul":            {file("a\x00b")},
		"empty_segment":  {file("")},
		"no_segments":    {{Mode: 0o600}},
		"long_segment":   {file(strings.Repeat("x", 256))},
		"depth":          {file(deep...)},
		"path_bytes":     {file(long...)},
		"unsorted":       {file("b"), file("a")},
		"duplicate":      {file("a"), file("a")},
		"missing_parent": {file("a", "b")},
		"file_parent":    {file("a"), file("a", "b")},
		"prefix_order":   {{Directory: true, Segments: []string{"a"}, Mode: 0o700}, file("a", "b"), file("a")},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := EncodeBackupManifest(BackupManifest{SourceRootMode: 0o700, Entries: entries}); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("accepted %s: %v", name, err)
			}
		})
	}
	// Raw, non-UTF-8 and control bytes are preserved exactly, and a shorter
	// equal prefix sorts first under unsigned-byte order.
	raw := BackupManifest{SourceRootMode: 0o700, Entries: []BackupEntry{
		{Directory: true, Segments: []string{"a"}, Mode: 0o700},
		file("a", "\xff\x01"),
		file("a-"),
		file("\xc3\xa9"),
		file("e\xcc\x81"),
	}}
	slices.SortFunc(raw.Entries, func(a, b BackupEntry) int { return compareSegments(a.Segments, b.Segments) })
	encoded, err := EncodeBackupManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeBackupManifest(encoded)
	if err != nil || len(decoded.Entries) != 5 || decoded.Entries[1].Segments[1] != "\xff\x01" {
		t.Fatalf("raw names not preserved: %v", err)
	}
	t.Run("entry_limit", func(t *testing.T) {
		narrowLimits(t, func(l *backupLimitSet) { l.entries = 6 })
		if _, err := EncodeBackupManifest(base); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatal("entry limit")
		}
	})
	t.Run("file_limit", func(t *testing.T) {
		narrowLimits(t, func(l *backupLimitSet) { l.fileBytes = 2 })
		if _, err := EncodeBackupManifest(base); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatal("file limit")
		}
	})
	t.Run("total_limit", func(t *testing.T) {
		narrowLimits(t, func(l *backupLimitSet) { l.totalBytes = 10 })
		if _, err := EncodeBackupManifest(base); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatal("total limit")
		}
	})
	t.Run("total_overflow", func(t *testing.T) {
		huge := BackupManifest{SourceRootMode: 0o700, Entries: []BackupEntry{
			{Segments: []string{"a"}, Mode: 0o600, Size: 1 << 63},
			{Segments: []string{"b"}, Mode: 0o600, Size: 1 << 63},
		}}
		narrowLimits(t, func(l *backupLimitSet) { l.fileBytes, l.totalBytes = 1<<64-1, 1<<64-1 })
		if _, err := EncodeBackupManifest(huge); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatal("overflow accepted")
		}
	})
	t.Run("manifest_bytes", func(t *testing.T) {
		narrowLimits(t, func(l *backupLimitSet) { l.manifestBytes = 100 })
		if _, err := EncodeBackupManifest(base); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatal("manifest byte limit")
		}
	})
	t.Run("tree_limit", func(t *testing.T) {
		dataDir := stoppedDataDir(t, 12)
		narrowLimits(t, func(l *backupLimitSet) { l.entries = 3 })
		output := filepath.Join(filepath.Dir(dataDir), "backup")
		if err := BackupDataDir(context.Background(), dataDir, output, clearOptions()); !errors.Is(err, ErrUnsafePathOrManifest) {
			t.Fatalf("over-limit tree: %v", err)
		}
		assertNoResidue(t, filepath.Dir(dataDir), "data", "data.codex-proxy.lock")
	})
}

func TestDataBackupRoundTripPreservesEverything(t *testing.T) {
	dataDir := stoppedDataDir(t, 12)
	parent := filepath.Dir(dataDir)
	before := inventoryOf(t, dataDir)
	ledgerBefore := ledgerOf(t, dataDir)
	var argv []string
	options := BackupOptions{Lsof: func(ctx context.Context, tool string, args []string) (settingsbackup.LsofOutput, error) {
		if tool != "/usr/sbin/lsof" {
			t.Errorf("tool = %q", tool)
		}
		argv = args
		return settingsbackup.LsofOutput{Status: 1}, nil
	}}
	output := filepath.Join(parent, "backup")
	if err := BackupDataDir(context.Background(), dataDir, output, options); err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"-F0", "--", filepath.Join(dataDir, "codex-proxy.db"), filepath.Join(dataDir, "codex-proxy.db-wal"), filepath.Join(dataDir, "codex-proxy.db-shm")}
	if !slices.Equal(argv, wantArgv) {
		t.Fatalf("lsof argv = %q", argv)
	}
	if !inventoryOf(t, dataDir).equal(before) || !slices.Equal(ledgerOf(t, dataDir), ledgerBefore) {
		t.Fatal("backup changed the source")
	}
	assertNoResidue(t, parent, "data", "data.codex-proxy.lock", "backup")
	names, _ := os.ReadDir(output)
	if len(names) != 2 || names[0].Name() != "data" || names[1].Name() != "manifest.json" {
		t.Fatalf("backup root = %v", names)
	}
	info, _ := os.Lstat(output)
	manifestInfo, _ := os.Lstat(filepath.Join(output, "manifest.json"))
	if info.Mode().Perm() != 0o700 || manifestInfo.Mode().Perm() != 0o600 || !manifestInfo.Mode().IsRegular() {
		t.Fatal("backup modes")
	}
	if !inventoryOf(t, filepath.Join(output, "data")).equal(before) {
		t.Fatal("published data differs from source")
	}
	manifest, err := ReadBackup(output)
	if err != nil || manifest.SourceSchemaVersion != 12 || manifest.SourceRootMode != 0o700 {
		t.Fatalf("manifest: %v %+v", err, manifest.SourceSchemaVersion)
	}
	if slices.ContainsFunc(manifest.Entries, func(e BackupEntry) bool { return strings.Contains(e.Segments[0], "lock") }) {
		t.Fatal("lock sidecar archived")
	}
	// The prior binary still opens the untouched original.
	database, err := Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = database.Close()

	target := filepath.Join(backupTemp(t), "restored")
	if err := RestoreDataDir(context.Background(), output, target); err != nil {
		t.Fatal(err)
	}
	if !inventoryOf(t, target).equal(before) {
		t.Fatal("restore is not byte and mode identical")
	}
	assertNoResidue(t, filepath.Dir(target), "restored", "restored.codex-proxy.lock")
	// An existing empty target is also accepted.
	empty := filepath.Join(backupTemp(t), "empty-target")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RestoreDataDir(context.Background(), output, empty); err != nil {
		t.Fatal(err)
	}
	if !inventoryOf(t, empty).equal(before) {
		t.Fatal("restore into empty directory differs")
	}
}

func TestDataBackupRejectsUnsafeInputsBeforeCopying(t *testing.T) {
	ctx := context.Background()
	t.Run("paths", func(t *testing.T) {
		dataDir := stoppedDataDir(t, 12)
		parent := filepath.Dir(dataDir)
		link := filepath.Join(parent, "link")
		if err := os.Symlink(dataDir, link); err != nil {
			t.Fatal(err)
		}
		for name, pair := range map[string][2]string{
			"relative_source":  {"data", filepath.Join(parent, "b")},
			"relative_output":  {dataDir, "b"},
			"unclean_output":   {dataDir, parent + "/x/../b"},
			"symlinked_source": {link, filepath.Join(parent, "b")},
			"output_inside":    {dataDir, filepath.Join(dataDir, "b")},
			"output_is_source": {dataDir, dataDir},
			"output_exists":    {dataDir, link},
			"missing_parent":   {dataDir, filepath.Join(parent, "none", "b")},
		} {
			if err := BackupDataDir(ctx, pair[0], pair[1], clearOptions()); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		assertNoResidue(t, parent, "data", "link", "data.codex-proxy.lock")
	})
	for name, plant := range map[string]func(t *testing.T, dataDir string){
		"symlink_in_tree": func(t *testing.T, dataDir string) {
			if err := os.Symlink("/etc/hosts", filepath.Join(dataDir, "diagnostics", "link")); err != nil {
				t.Fatal(err)
			}
		},
		"fifo_in_tree": func(t *testing.T, dataDir string) {
			if err := unix.Mkfifo(filepath.Join(dataDir, "fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"missing_database": func(t *testing.T, dataDir string) {
			if err := os.Remove(filepath.Join(dataDir, databaseName)); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked_wal": func(t *testing.T, dataDir string) {
			path := filepath.Join(dataDir, databaseName+"-wal")
			_ = os.Remove(path)
			if err := os.Symlink(filepath.Join(dataDir, "credentials.key"), path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := stoppedDataDir(t, 12)
			plant(t, dataDir)
			parent := filepath.Dir(dataDir)
			if err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "backup"), clearOptions()); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("got %v", err)
			}
			assertNoResidue(t, parent, "data", "data.codex-proxy.lock")
		})
	}
	t.Run("lock_held", func(t *testing.T) {
		dataDir := stoppedDataDir(t, 12)
		lock, err := LockDataDir(ctx, dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		if err := BackupDataDir(ctx, dataDir, filepath.Join(filepath.Dir(dataDir), "backup"), clearOptions()); !errors.Is(err, ErrDataDirBusy) {
			t.Fatalf("got %v", err)
		}
		assertNoResidue(t, filepath.Dir(dataDir), "data", "data.codex-proxy.lock")
	})
	for name, tc := range map[string]struct {
		out  settingsbackup.LsofOutput
		err  error
		want error
	}{
		"handle_open":     {out: settingsbackup.LsofOutput{Status: 0, Stdout: []byte("p42\x00\nf5\x00n%DB%\x00\n")}, want: ErrDataDirBusy},
		"malformed":       {out: settingsbackup.LsofOutput{Status: 0, Stdout: []byte("p42\x00\nf5\x00n%DB%")}, want: ErrPreflightUnavailable},
		"empty_status_0":  {out: settingsbackup.LsofOutput{Status: 0}, want: ErrPreflightUnavailable},
		"stderr":          {out: settingsbackup.LsofOutput{Status: 1, Stderr: []byte("warning")}, want: ErrPreflightUnavailable},
		"output_status_1": {out: settingsbackup.LsofOutput{Status: 1, Stdout: []byte("p1\x00\n")}, want: ErrPreflightUnavailable},
		"status_2":        {out: settingsbackup.LsofOutput{Status: 2}, want: ErrPreflightUnavailable},
		"overflow":        {out: settingsbackup.LsofOutput{Status: 1, Overflow: true}, want: ErrPreflightUnavailable},
		"missing_tool":    {err: settingsbackup.ErrPreflightUnavailable, want: ErrPreflightUnavailable},
	} {
		t.Run("lsof_"+name, func(t *testing.T) {
			dataDir := stoppedDataDir(t, 12)
			db := filepath.Join(dataDir, databaseName)
			run := func(context.Context, string, []string) (settingsbackup.LsofOutput, error) {
				out := tc.out
				out.Stdout = bytes.ReplaceAll(out.Stdout, []byte("%DB%"), []byte(db))
				return out, tc.err
			}
			parent := filepath.Dir(dataDir)
			if err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "backup"), BackupOptions{Lsof: run}); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			assertNoResidue(t, parent, "data", "data.codex-proxy.lock")
		})
	}
}

func TestDataBackupRejectsRacesAndTornCopies(t *testing.T) {
	ctx := context.Background()
	isKey := func(segments []string) bool { return len(segments) == 1 && segments[0] == "credentials.key" }
	cases := map[string]func(t *testing.T, dataDir string){
		"source_a_b_a": func(t *testing.T, dataDir string) {
			key := filepath.Join(dataDir, "credentials.key")
			original, _ := os.ReadFile(key)
			setHook(t, &backupHooks.beforeCopyFile, func(segments []string) {
				if isKey(segments) {
					mustWrite(t, key, bytes.Repeat([]byte{1}, len(original)), 0o600)
				}
			})
			setHook(t, &backupHooks.afterCopyFile, func(segments []string) {
				if isKey(segments) {
					mustWrite(t, key, original, 0o600)
				}
			})
		},
		"source_changed": func(t *testing.T, dataDir string) {
			setHook(t, &backupHooks.afterCopyFile, func(segments []string) {
				if isKey(segments) {
					mustWrite(t, filepath.Join(dataDir, "late"), []byte("x"), 0o600)
				}
			})
		},
		"staged_shm_mutation": func(t *testing.T, dataDir string) {
			setHook(t, &backupHooks.afterCopy, func(stageData string) {
				mustWrite(t, filepath.Join(stageData, databaseName+"-shm"), []byte("changed"), 0o600)
			})
		},
		"stage_changed_before_publish": func(t *testing.T, dataDir string) {
			setHook(t, &backupHooks.beforePublish, func(stageData string) {
				mustWrite(t, filepath.Join(stageData, "diagnostics", "errors.jsonl"), []byte("tampered\n"), 0o600)
			})
		},
		"torn_copy": func(t *testing.T, dataDir string) {
			setHook(t, &backupHooks.copyLimit, func(segments []string) (int64, bool) {
				return 3, isKey(segments)
			})
		},
	}
	for name, arm := range cases {
		t.Run(name, func(t *testing.T) {
			dataDir := stoppedDataDir(t, 12)
			arm(t, dataDir)
			parent := filepath.Dir(dataDir)
			err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "backup"), clearOptions())
			if !errors.Is(err, ErrDataDirBusy) {
				t.Fatalf("got %v", err)
			}
			allowed := []string{"data", "data.codex-proxy.lock"}
			assertNoResidue(t, parent, allowed...)
		})
	}
}

// TestDataBackupHelperHoldOpen is the child side of the legacy open-handle
// test: a non-locking process holding the database open. It does nothing
// unless armed.
func TestDataBackupHelperHoldOpen(t *testing.T) {
	path := os.Getenv(backupHelperEnv)
	if path == "" {
		return
	}
	// Like a legacy SQLite process, hold the database and both sidecars.
	var files []*os.File
	for _, suffix := range []string{"", "-wal", "-shm"} {
		file, err := os.Open(path + suffix)
		if err != nil {
			os.Exit(3)
		}
		files = append(files, file)
	}
	_, _ = os.Stdout.WriteString("open\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	for _, file := range files {
		_ = file.Close()
	}
	os.Exit(0)
}

func TestDataBackupLegacyOpenHandleRefusesBeforeCopying(t *testing.T) {
	if _, err := os.Stat(settingsbackup.LsofPath); err != nil {
		t.Skip("lsof unavailable on this platform")
	}
	ctx := context.Background()
	dataDir := stoppedDataDir(t, 11)
	parent := filepath.Dir(dataDir)
	// With nothing open the real preflight is clear.
	if err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "clear"), BackupOptions{}); err != nil {
		t.Fatalf("real lsof clear preflight: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDataBackupHelperHoldOpen$", "-test.count=1")
	cmd.Env = append(os.Environ(), backupHelperEnv+"="+filepath.Join(dataDir, databaseName))
	stdout, _ := cmd.StdoutPipe()
	stdin, _ := cmd.StdinPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Wait() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "open\n" {
		t.Fatalf("helper: %q %v", line, err)
	}
	copied := false
	setHook(t, &backupHooks.beforeCopyFile, func([]string) { copied = true })
	if err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "backup"), BackupOptions{}); !errors.Is(err, ErrDataDirBusy) {
		t.Fatalf("legacy handle: %v", err)
	}
	if copied {
		t.Fatal("copied while a legacy handle was open")
	}
	assertNoResidue(t, parent, "data", "data.codex-proxy.lock", "clear")
}

func makeBackup(t *testing.T) (string, inventory) {
	t.Helper()
	dataDir := stoppedDataDir(t, 12)
	output := filepath.Join(filepath.Dir(dataDir), "backup")
	if err := BackupDataDir(context.Background(), dataDir, output, clearOptions()); err != nil {
		t.Fatal(err)
	}
	return output, inventoryOf(t, dataDir)
}

func TestDataRestoreVerifiesBeforeMutation(t *testing.T) {
	ctx := context.Background()
	corruptions := map[string]func(t *testing.T, backup string){
		"flipped_byte": func(t *testing.T, backup string) {
			mustWrite(t, filepath.Join(backup, "data", "credentials.key"), bytes.Repeat([]byte{8}, 32), 0o600)
		},
		"extra_entry": func(t *testing.T, backup string) {
			mustWrite(t, filepath.Join(backup, "data", "extra"), nil, 0o600)
		},
		"missing_entry": func(t *testing.T, backup string) {
			if err := os.Remove(filepath.Join(backup, "data", "signature.key")); err != nil {
				t.Fatal(err)
			}
		},
		"partial_file": func(t *testing.T, backup string) {
			if err := os.Truncate(filepath.Join(backup, "data", "signature.key"), 5); err != nil {
				t.Fatal(err)
			}
		},
		"mode_changed": func(t *testing.T, backup string) {
			if err := os.Chmod(filepath.Join(backup, "data", "signature.key"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"domain_mixed": func(t *testing.T, backup string) {
			mustWrite(t, filepath.Join(backup, "settings.json"), []byte("{}"), 0o600)
		},
		"symlink_entry": func(t *testing.T, backup string) {
			if err := os.Symlink("/etc/hosts", filepath.Join(backup, "data", "empty", "link")); err != nil {
				t.Fatal(err)
			}
		},
		"manifest_mode": func(t *testing.T, backup string) {
			if err := os.Chmod(filepath.Join(backup, "manifest.json"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"manifest_hardlink": func(t *testing.T, backup string) {
			if err := os.Link(filepath.Join(backup, "manifest.json"), filepath.Join(filepath.Dir(backup), "second")); err != nil {
				t.Fatal(err)
			}
		},
		"manifest_noncanonical": func(t *testing.T, backup string) {
			path := filepath.Join(backup, "manifest.json")
			raw, _ := os.ReadFile(path)
			mustWrite(t, path, append(raw, '\n'), 0o600)
		},
		"root_mode": func(t *testing.T, backup string) {
			if err := os.Chmod(backup, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, corrupt := range corruptions {
		t.Run(name, func(t *testing.T) {
			backup, _ := makeBackup(t)
			corrupt(t, backup)
			target := filepath.Join(backupTemp(t), "target")
			if err := RestoreDataDir(ctx, backup, target); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("got %v", err)
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("target mutated")
			}
			assertNoResidue(t, filepath.Dir(target))
		})
	}
	t.Run("destinations", func(t *testing.T) {
		backup, _ := makeBackup(t)
		root := backupTemp(t)
		nonempty := filepath.Join(root, "nonempty")
		if err := os.Mkdir(nonempty, 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(nonempty, "keep"), []byte("x"), 0o600)
		link := filepath.Join(root, "link")
		if err := os.Symlink(root, link); err != nil {
			t.Fatal(err)
		}
		for name, target := range map[string]string{
			"nonempty": nonempty, "symlink": link, "relative": "target",
			"inside_backup": filepath.Join(backup, "data", "x"), "unclean": root + "/a/../b",
		} {
			if err := RestoreDataDir(ctx, backup, target); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if data, _ := os.ReadFile(filepath.Join(nonempty, "keep")); string(data) != "x" {
			t.Fatal("nonempty target mutated")
		}
	})
	t.Run("live_target", func(t *testing.T) {
		backup, _ := makeBackup(t)
		target := filepath.Join(backupTemp(t), "target")
		lock, err := LockDataDir(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		if err := RestoreDataDir(ctx, backup, target); !errors.Is(err, ErrDataDirBusy) {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("target mutated")
		}
	})
}

// caseInsensitive reports whether dir aliases names that differ only in case.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	mustWrite(t, filepath.Join(dir, "Probe"), nil, 0o600)
	defer os.Remove(filepath.Join(dir, "Probe"))
	_, err := os.Lstat(filepath.Join(dir, "probe"))
	return err == nil
}

func TestDataRestoreDetectsAliasedNamesBeforePublication(t *testing.T) {
	src := backupTemp(t)
	if !caseInsensitive(t, src) {
		t.Skip("filesystem does not alias case; collision cannot occur")
	}
	mustWrite(t, filepath.Join(src, "a"), []byte("x"), 0o600)
	sum := sha256.Sum256([]byte("x"))
	for name, entries := range map[string][]BackupEntry{
		"case_file": {{Segments: []string{"A"}, Mode: 0o600, Size: 1, SHA256: sum}, {Segments: []string{"a"}, Mode: 0o600, Size: 1, SHA256: sum}},
		"case_dir":  {{Directory: true, Segments: []string{"D"}, Mode: 0o700}, {Directory: true, Segments: []string{"d"}, Mode: 0o700}},
	} {
		t.Run(name, func(t *testing.T) {
			dst := backupTemp(t)
			srcFD, _ := unix.Open(src, dirFlags, 0)
			dstFD, _ := unix.Open(dst, dirFlags, 0)
			defer unix.Close(srcFD)
			defer unix.Close(dstFD)
			if err := copyTree(context.Background(), srcFD, dstFD, entries, 0o700); !errors.Is(err, ErrUnsafePathOrManifest) {
				t.Fatalf("collision not detected: %v", err)
			}
		})
	}
}

func TestDataBackupNeverOpensSourceWithSQLite(t *testing.T) {
	// The only SQLite DSN in backup.go is the read-only, query-only clone.
	source, err := os.ReadFile("backup.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	if strings.Count(text, "sql.Open(") != 1 || !strings.Contains(text, `mode=ro&_pragma=query_only%281%29`) ||
		strings.Contains(text, "Open(dataDir)") || strings.Contains(text, "journal_mode") {
		t.Fatal("backup may open a write-capable SQLite connection")
	}
}

// LegacyFixtureEnv arms TestDataBackupLegacyFixtureWriter, which the
// acceptance runbook contract runs as a subprocess to obtain a stopped
// version-11 database written by the real migrations 1..11.
const legacyFixtureEnv = "CODEX_PROXY_BACKUP_LEGACY_FIXTURE_DIR"

func TestDataBackupLegacyFixtureWriter(t *testing.T) {
	dir := os.Getenv(legacyFixtureEnv)
	if dir == "" {
		return
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, databaseName)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode%28WAL%29&_pragma=busy_timeout%285000%29")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, migrationLedgerDDL)
	for _, item := range migrations[:11] {
		mustExec(t, db, item.sql)
		mustExec(t, db, `INSERT INTO schema_migrations(version, name) VALUES (?, ?)`, item.version, item.name)
	}
	insertLegacyUsage(t, db, "req-legacy", "pro", 7)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); errors.Is(err, os.ErrNotExist) {
			mustWrite(t, path+suffix, nil, 0o600)
		}
		if err := os.Chmod(path+suffix, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDataBackupCanceledDuringCopyPublishesNothing(t *testing.T) {
	for _, point := range []string{"copy", "publish"} {
		t.Run(point, func(t *testing.T) {
			dataDir := stoppedDataDir(t, 12)
			parent := filepath.Dir(dataDir)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if point == "copy" {
				setHook(t, &backupHooks.beforeCopyFile, func([]string) { cancel() })
			} else {
				setHook(t, &backupHooks.beforePublish, func(string) { cancel() })
			}
			err := BackupDataDir(ctx, dataDir, filepath.Join(parent, "backup"), clearOptions())
			if !errors.Is(err, ErrIOOrFsyncFailure) {
				t.Fatalf("canceled backup returned %v", err)
			}
			assertNoResidue(t, parent, "data", "data.codex-proxy.lock")
		})
	}
}
