package store_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/store"
)

const lockHelperEnv = "CODEX_PROXY_TEST_DATADIR_LOCK_HELPER"

// canonicalTempDir returns a canonical (symlink-free) private temporary
// directory: macOS places t.TempDir under the /var -> /private/var symlink.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustLock(t *testing.T, dataDir string) *store.DataDirLock {
	t.Helper()
	lock, err := store.LockDataDir(context.Background(), dataDir)
	if err != nil || lock == nil {
		t.Fatalf("exclusive acquisition failed: %v", err)
	}
	return lock
}

func assertBusy(t *testing.T, dataDir string) {
	t.Helper()
	lock, err := store.LockDataDir(context.Background(), dataDir)
	if lock != nil || !errors.Is(err, store.ErrDataDirBusy) || err.Error() != "data_dir_busy" {
		if lock != nil {
			lock.Release()
		}
		t.Fatalf("second acquisition = %v, want the fixed data_dir_busy", err)
	}
}

func TestDataDirLockPathIsStableSameParentSidecar(t *testing.T) {
	parent := canonicalTempDir(t)
	dataDir := filepath.Join(parent, "data")
	got, err := store.DataDirLockPath(dataDir)
	if err != nil || got != dataDir+".codex-proxy.lock" {
		t.Fatalf("lock path = %q, %v", got, err)
	}
	// The data directory itself is never inspected: it may be absent.
	if _, err := os.Lstat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("computing the lock path created the data directory")
	}
	// A symlinked parent resolves to the canonical parent.
	link := filepath.Join(canonicalTempDir(t), "parent-link")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	viaLink, err := store.DataDirLockPath(filepath.Join(link, "data", ".", ""))
	if err != nil || viaLink != got {
		t.Fatalf("symlinked-parent lock path = %q, %v; want %q", viaLink, err, got)
	}
	for _, bad := range []string{"", "/", filepath.Join(parent, "missing-parent", "data")} {
		if path, err := store.DataDirLockPath(bad); !errors.Is(err, store.ErrDataDirLockUnavailable) || path != "" {
			t.Fatalf("DataDirLockPath(%q) = %q, %v", bad, path, err)
		}
	}
}

func TestDataDirLockExclusiveOwnerOnlyAndReacquirable(t *testing.T) {
	dataDir := filepath.Join(canonicalTempDir(t), "data")
	lock := mustLock(t, dataDir)
	info, err := os.Lstat(dataDir + ".codex-proxy.lock")
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("sidecar = %v, %v; want a regular 0600 file", info, err)
	}
	if _, err := os.Lstat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the lock inspected or created the target directory")
	}
	assertBusy(t, dataDir)
	assertBusy(t, dataDir+string(filepath.Separator))
	lock.Release()
	again := mustLock(t, dataDir)
	again.Release()
	// The sidecar is a stable identity: it is never removed.
	if after, err := os.Lstat(dataDir + ".codex-proxy.lock"); err != nil || !os.SameFile(info, after) {
		t.Fatal("lock sidecar identity changed across release")
	}
}

func TestDataDirLockStaleMetadataIsNotTrusted(t *testing.T) {
	dataDir := filepath.Join(canonicalTempDir(t), "data")
	// A sidecar left behind by a dead holder, with arbitrary content, holds
	// no kernel lock and is acquired normally without being rewritten.
	if err := os.WriteFile(dataDir+".codex-proxy.lock", []byte("pid=1 stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := mustLock(t, dataDir)
	defer lock.Release()
	if data, err := os.ReadFile(dataDir + ".codex-proxy.lock"); err != nil || string(data) != "pid=1 stale\n" {
		t.Fatalf("stale sidecar content changed: %q %v", data, err)
	}
}

func TestDataDirLockRejectsUnsafeSidecars(t *testing.T) {
	parent := canonicalTempDir(t)
	victim := filepath.Join(parent, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(path string) error{
		"symlink":   func(path string) error { return os.Symlink(victim, path) },
		"directory": func(path string) error { return os.Mkdir(path, 0o700) },
		"wide mode": func(path string) error { return os.WriteFile(path, nil, 0o644) },
		// An existing (not just created) empty sidecar with a narrower mode
		// is never chmodded: it fails closed.
		"narrow mode": func(path string) error { return os.WriteFile(path, nil, 0o400) },
		"fifo":        func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"hard link":   func(path string) error { return os.Link(victim, path) },
	}
	for name, create := range cases {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(parent, strings.ReplaceAll(name, " ", "-"))
			if err := create(dataDir + ".codex-proxy.lock"); err != nil {
				t.Fatal(err)
			}
			modes := map[string]os.FileMode{"wide mode": 0o644, "narrow mode": 0o400}
			if mode, ok := modes[name]; ok {
				if err := os.Chmod(dataDir+".codex-proxy.lock", mode); err != nil {
					t.Fatal(err)
				}
			}
			lock, err := store.LockDataDir(context.Background(), dataDir)
			if lock != nil || !errors.Is(err, store.ErrDataDirLockUnavailable) || err.Error() != "data_dir_lock_unavailable" {
				if lock != nil {
					lock.Release()
				}
				t.Fatalf("unsafe %s sidecar accepted: %v", name, err)
			}
			if name == "narrow mode" {
				if info, err := os.Stat(dataDir + ".codex-proxy.lock"); err != nil || info.Mode().Perm() != 0o400 {
					t.Fatal("an existing sidecar's mode was changed")
				}
			}
		})
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "keep" {
		t.Fatal("a symlinked sidecar was followed")
	}
	if info, err := os.Stat(victim); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("a sidecar target mode changed")
	}
}

func TestDataDirLockCanceledContextHoldsNothing(t *testing.T) {
	dataDir := filepath.Join(canonicalTempDir(t), "data")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lock, err := store.LockDataDir(ctx, dataDir)
	if lock != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition = %v", err)
	}
	mustLock(t, dataDir).Release()
}

func TestDataDirLockReleasedExactlyOnceIncludingPanic(t *testing.T) {
	dataDir := filepath.Join(canonicalTempDir(t), "data")
	func() {
		defer func() { _ = recover() }()
		lock := mustLock(t, dataDir)
		defer lock.Release()
		panic("injected")
	}()
	first := mustLock(t, dataDir)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); first.Release() }()
	}
	wg.Wait()
	second := mustLock(t, dataDir)
	// A stale handle's repeated Release never frees a later holder.
	first.Release()
	assertBusy(t, dataDir)
	second.Release()
	var nilLock *store.DataDirLock
	nilLock.Release()
}

func TestDataDirLockBarrieredAcrossDirectorySwap(t *testing.T) {
	parent := canonicalTempDir(t)
	dataDir := filepath.Join(parent, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	holder := mustLock(t, dataDir)
	defer holder.Release()
	child := startLockHelper(t, dataDir)
	if got := child.result(t); got != "busy" {
		t.Fatalf("second process before swap = %q, want busy", got)
	}
	// During the swap the directory name is briefly absent.
	if err := os.Rename(dataDir, filepath.Join(parent, "data.old")); err != nil {
		t.Fatal(err)
	}
	assertBusy(t, dataDir)
	if got := startLockHelper(t, dataDir).result(t); got != "busy" {
		t.Fatalf("second process during swap = %q, want busy", got)
	}
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := startLockHelper(t, dataDir).result(t); got != "busy" {
		t.Fatalf("second process after swap = %q, want busy", got)
	}
	assertBusy(t, dataDir)
}

func TestDataDirLockLiveHolderAndAbnormalChildDeath(t *testing.T) {
	dataDir := filepath.Join(canonicalTempDir(t), "data")
	child := startLockHelper(t, dataDir)
	if got := child.result(t); got != "locked" {
		t.Fatalf("child acquisition = %q", got)
	}
	assertBusy(t, dataDir)
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.cmd.Wait()
	// The kernel released the dead holder's lock; its sidecar remains.
	mustLock(t, dataDir).Release()
}

// TestDataDirLockHelperProcess is the child side of the process tests. It
// does nothing unless the parent test armed it.
func TestDataDirLockHelperProcess(t *testing.T) {
	dataDir := os.Getenv(lockHelperEnv)
	if dataDir == "" {
		return
	}
	lock, err := store.LockDataDir(context.Background(), dataDir)
	switch {
	case errors.Is(err, store.ErrDataDirBusy):
		_, _ = os.Stdout.WriteString("busy\n")
		os.Exit(0)
	case err != nil:
		_, _ = os.Stdout.WriteString("error\n")
		os.Exit(0)
	}
	_, _ = os.Stdout.WriteString("locked\n")
	_, _ = io.Copy(io.Discard, os.Stdin) // hold until the parent closes stdin or kills us
	lock.Release()
	os.Exit(0)
}

type lockHelper struct {
	cmd   *exec.Cmd
	lines *bufio.Reader
	stdin io.WriteCloser
}

func startLockHelper(t *testing.T, dataDir string) *lockHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDataDirLockHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+dataDir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &lockHelper{cmd: cmd, lines: bufio.NewReader(stdout), stdin: stdin}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return h
}

func (h *lockHelper) result(t *testing.T) string {
	t.Helper()
	type read struct {
		line string
		err  error
	}
	got := make(chan read, 1)
	go func() {
		line, err := h.lines.ReadString('\n')
		got <- read{strings.TrimSpace(line), err}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("helper output: %v", r.err)
		}
		return r.line
	case <-time.After(20 * time.Second):
		t.Fatal("lock helper did not report")
		return ""
	}
}
