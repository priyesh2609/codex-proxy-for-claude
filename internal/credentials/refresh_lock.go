package credentials

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const refreshLockPollInterval = 10 * time.Millisecond

// WithRefreshLock serializes a subscription's token rotation across every
// process using the same data directory. The kernel releases the advisory lock
// when a process exits, while the persistent 0600 file gives every process a
// stable inode to coordinate on.
func (m *Manager) WithRefreshLock(ctx context.Context, subscription Subscription, run func() error) error {
	if err := validateSubscription(subscription); err != nil {
		return err
	}
	if run == nil {
		return errors.New("refresh lock callback unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := openRefreshLock(filepath.Join(m.dataDir, refreshLockName(subscription)))
	if err != nil {
		return err
	}
	defer file.Close()

	ticker := time.NewTicker(refreshLockPollInterval)
	defer ticker.Stop()
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return errors.New("acquire OAuth refresh lock")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	defer unix.Flock(int(file.Fd()), unix.LOCK_UN)
	if err := ctx.Err(); err != nil {
		return err
	}
	return run()
}

func refreshLockName(subscription Subscription) string {
	return fmt.Sprintf("oauth-refresh-%s.lock", subscription)
}

func openRefreshLock(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.New("open OAuth refresh lock")
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open OAuth refresh lock")
	}
	fail := func() (*os.File, error) {
		_ = file.Close()
		return nil, errors.New("OAuth refresh lock must be a regular 0600 file")
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 {
		return fail()
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode()&os.ModeSymlink != 0 ||
		after.Mode().Perm() != 0o600 || !os.SameFile(opened, after) {
		return fail()
	}
	return file, nil
}
