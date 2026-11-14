package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// Fixed, value-free data-directory lock results. Neither ever names a path.
var (
	// ErrDataDirBusy reports that another lock-aware server or maintenance
	// operation holds the data-directory lock.
	ErrDataDirBusy = errors.New("data_dir_busy")
	// ErrDataDirLockUnavailable reports an unsafe or unusable lock sidecar.
	ErrDataDirLockUnavailable = errors.New("data_dir_lock_unavailable")
)

// dataDirLockSuffix names the sidecar next to the data directory.
const dataDirLockSuffix = ".codex-proxy.lock"

// DataDirLock is the exclusive runtime lock over one data directory: an
// advisory flock(2) on the stable sidecar
// "<canonical-absolute-DATA_DIR>.codex-proxy.lock" in the data directory's
// canonical parent. The sidecar lives outside the replaceable data directory
// so its identity survives a data-directory rename or swap, is never removed,
// and carries no content. The kernel drops the lock when the holding process
// exits for any reason, so a leftover sidecar is never mistaken for a live
// holder. It is the sole cooperative liveness oracle between lock-aware
// servers and maintenance operations.
type DataDirLock struct {
	once sync.Once
	file *os.File
}

// DataDirLockPath returns the stable sidecar path for dataDir without
// inspecting the data directory itself, which may be absent. The parent must
// exist; it is resolved to its canonical symlink-free form.
func DataDirLockPath(dataDir string) (string, error) {
	parent, name, err := lockLocation(dataDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, name), nil
}

func lockLocation(dataDir string) (parent, name string, err error) {
	if dataDir == "" {
		return "", "", ErrDataDirLockUnavailable
	}
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return "", "", ErrDataDirLockUnavailable
	}
	base := filepath.Base(absolute)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return "", "", ErrDataDirLockUnavailable
	}
	parent, err = filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil || !filepath.IsAbs(parent) {
		return "", "", ErrDataDirLockUnavailable
	}
	return parent, base + dataDirLockSuffix, nil
}

// LockDataDir acquires the exclusive data-directory lock before anything
// inside the data directory is inspected or opened. Contention returns the
// fixed ErrDataDirBusy; an unsafe sidecar (symlink, non-regular file, wrong
// owner or mode, extra hard link) returns ErrDataDirLockUnavailable. It
// never blocks waiting for another holder.
func LockDataDir(ctx context.Context, dataDir string) (*DataDirLock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parentPath, name, err := lockLocation(dataDir)
	if err != nil {
		return nil, err
	}
	parent, err := unix.Open(parentPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrDataDirLockUnavailable
	}
	defer unix.Close(parent)
	// A sidecar replaced between open and lock is retried once; a second
	// replacement is treated as an unsafe sidecar.
	for attempt := 0; attempt < 2; attempt++ {
		lock, retry, err := lockSidecar(parent, name)
		if err != nil || !retry {
			if err == nil {
				if cerr := ctx.Err(); cerr != nil {
					lock.Release()
					return nil, cerr
				}
			}
			return lock, err
		}
	}
	return nil, ErrDataDirLockUnavailable
}

func lockSidecar(parent int, name string) (*DataDirLock, bool, error) {
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	created := true
	fd, err := unix.Openat(parent, name, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if errors.Is(err, unix.EEXIST) {
		created = false
		fd, err = unix.Openat(parent, name, flags, 0)
	}
	if err != nil {
		return nil, false, ErrDataDirLockUnavailable
	}
	keep := false
	defer func() {
		if !keep {
			_ = unix.Close(fd)
		}
	}()
	var opened unix.Stat_t
	if unix.Fstat(fd, &opened) != nil || opened.Mode&unix.S_IFMT != unix.S_IFREG ||
		int(opened.Uid) != os.Geteuid() || opened.Nlink != 1 {
		return nil, false, ErrDataDirLockUnavailable
	}
	// An existing sidecar must already be exactly 0600. Only a sidecar this
	// call just created (empty, narrowed by a restrictive umask) is
	// tightened to 0600; nothing else is ever chmodded.
	switch mode := opened.Mode & 0o7777; {
	case mode == 0o600:
	case created && opened.Size == 0 && mode&0o7177 == 0:
		if unix.Fchmod(fd, 0o600) != nil {
			return nil, false, ErrDataDirLockUnavailable
		}
	default:
		return nil, false, ErrDataDirLockUnavailable
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, false, ErrDataDirBusy
		}
		return nil, false, ErrDataDirLockUnavailable
	}
	// The lock belongs to the inode; prove the name still names it, so a
	// concurrently replaced sidecar can never yield two holders.
	var named unix.Stat_t
	if unix.Fstatat(parent, name, &named, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return nil, true, nil
	}
	if named.Dev != opened.Dev || named.Ino != opened.Ino {
		return nil, true, nil
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		return nil, false, ErrDataDirLockUnavailable
	}
	keep = true
	return &DataDirLock{file: file}, false, nil
}

// Release unlocks and closes the sidecar exactly once; later calls, calls on
// a nil lock, and concurrent calls are no-ops. The sidecar is never removed.
func (l *DataDirLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.file == nil {
			return
		}
		_ = unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
		_ = l.file.Close()
	})
}
