package phase0

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// lcDir pins every operation to a physical no-follow directory. Reopening the
// entire path at each boundary detects renamed ancestors as well as the leaf.
type lcDir struct {
	file *os.File
	path string
	info os.FileInfo
}
type lcFile struct {
	data []byte
	info os.FileInfo
}

func lcOpenDir(path string) (*lcDir, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, lcInvalid
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, lcInvalid
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		next, e := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if e != nil {
			return nil, lcInvalid
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), path)
	info, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, lcInvalid
	}
	return &lcDir{f, path, info}, nil
}
func (d *lcDir) close()  { _ = d.file.Close() }
func (d *lcDir) fd() int { return int(d.file.Fd()) }
func (d *lcDir) check() error {
	n, e := lcOpenDir(d.path)
	if e != nil {
		return lcInvalid
	}
	defer n.close()
	if !os.SameFile(d.info, n.info) || d.info.Mode() != n.info.Mode() {
		return lcInvalid
	}
	return nil
}
func (d *lcDir) read(name string, mode os.FileMode, links uint64) (lcFile, error) {
	if filepath.Base(name) != name || name == "." || name == ".." {
		return lcFile{}, lcInvalid
	}
	var before unix.Stat_t
	if e := unix.Fstatat(d.fd(), name, &before, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		return lcFile{}, e
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Mode&07000 != 0 || before.Uid != uint32(os.Geteuid()) || uint64(before.Nlink) > links || before.Nlink < 1 || before.Size < 0 || before.Size > lcMaxFile {
		return lcFile{}, lcInvalid
	}
	if mode != 0 && os.FileMode(before.Mode&0777) != mode {
		return lcFile{}, lcInvalid
	}
	fd, e := unix.Openat(d.fd(), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if e != nil {
		return lcFile{}, e
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return lcFile{}, lcInvalid
	}
	var opened unix.Stat_t
	if unix.Fstat(fd, &opened) != nil || before.Dev != opened.Dev || before.Ino != opened.Ino || before.Mode != opened.Mode || before.Uid != opened.Uid || before.Nlink != opened.Nlink || before.Size != opened.Size {
		return lcFile{}, lcInvalid
	}
	b, e := io.ReadAll(io.LimitReader(f, lcMaxFile+1))
	if e != nil || len(b) > lcMaxFile || int64(len(b)) != opened.Size {
		return lcFile{}, lcInvalid
	}
	var after unix.Stat_t
	if unix.Fstatat(d.fd(), name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil || opened.Dev != after.Dev || opened.Ino != after.Ino || opened.Size != after.Size || opened.Mode != after.Mode || opened.Nlink != after.Nlink || opened.Uid != after.Uid {
		return lcFile{}, lcInvalid
	}
	return lcFile{b, info}, nil
}

func lcCheckLinkPair(d *lcDir, n string) error {
	var st unix.Stat_t
	if unix.Fstatat(d.fd(), n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return lcInvalid
	}
	if st.Nlink == 1 {
		return nil
	}
	if st.Nlink != 2 {
		return lcInvalid
	}
	other := lcTemp(n)
	if lcIsTemp(n) {
		other = strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp")
	}
	var pair unix.Stat_t
	if unix.Fstatat(d.fd(), other, &pair, unix.AT_SYMLINK_NOFOLLOW) != nil || pair.Dev != st.Dev || pair.Ino != st.Ino || pair.Nlink != 2 || pair.Mode&unix.S_IFMT != unix.S_IFREG {
		return lcInvalid
	}
	return nil
}
func (d *lcDir) names() ([]string, error) {
	fd, e := unix.Openat(d.fd(), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), d.path)
	defer f.Close()
	names, e := f.Readdirnames(-1)
	sort.Strings(names)
	return names, e
}
func lcFlock(ctx context.Context, f *os.File) error {
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		e := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if e == nil {
			return nil
		}
		if !errors.Is(e, unix.EAGAIN) && !errors.Is(e, unix.EWOULDBLOCK) && !errors.Is(e, unix.EINTR) {
			return lcInvalid
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func lcLock(ctx context.Context, dir *lcDir) (*os.File, error) {
	const name = "codex-proxy-phase0.lock"
	fd, e := unix.Openat(dir.fd(), name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		return nil, lcInvalid
	}
	f := os.NewFile(uintptr(fd), name)
	fail := func() (*os.File, error) { f.Close(); return nil, lcInvalid }
	info, e := f.Stat()
	if e != nil {
		return fail()
	}
	r, e := dir.read(name, 0600, 1)
	if e != nil || !os.SameFile(info, r.info) {
		return fail()
	}
	if e = lcFlock(ctx, f); e != nil {
		f.Close()
		return nil, e
	}
	r, e = dir.read(name, 0600, 1)
	if e != nil || !os.SameFile(info, r.info) || dir.check() != nil {
		return fail()
	}
	return f, nil
}

// All mutations have before/after fault boundaries. The same boundary runs
// revalidation in production; tests inject failures or rename races there.
type lcWriter struct {
	engine   *legacyCompatEngine
	guard    func() error
	observed map[*lcDir]map[string]lcFile
	mode     os.FileMode
}

func (w *lcWriter) watch(d *lcDir, names []string) error {
	if w.observed == nil {
		w.observed = map[*lcDir]map[string]lcFile{}
	}
	files := map[string]lcFile{}
	for _, n := range names {
		f, e := d.read(n, 0, 2)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		files[n] = f
	}
	w.observed[d] = files
	return nil
}
func (w lcWriter) note(d *lcDir, name string) error {
	files, ok := w.observed[d]
	if !ok {
		return nil
	}
	f, e := d.read(name, 0, 2)
	if errors.Is(e, os.ErrNotExist) {
		delete(files, name)
		return nil
	}
	if e != nil {
		return e
	}
	files[name] = f
	return nil
}

func (w lcWriter) point(p string) error {
	if w.engine.fault != nil {
		if e := w.engine.fault(p); e != nil {
			return e
		}
	}
	return w.check()
}

// check revalidates the held operation snapshots without introducing a new
// mutation boundary (or invoking a test fault during initial validation).
func (w lcWriter) check() error {
	for d, files := range w.observed {
		if d.check() != nil {
			return lcInvalid
		}
		for n, old := range files {
			f, e := d.read(n, 0, 2)
			if e != nil || !os.SameFile(old.info, f.info) || old.info.Mode() != f.info.Mode() || !bytes.Equal(old.data, f.data) || lcCheckLinkPair(d, n) != nil {
				return lcInvalid
			}
		}
		if filepath.Base(d.path) == "compatibility" {
			names, e := d.names()
			if e != nil || len(names) != len(files) {
				return lcInvalid
			}
			for _, n := range names {
				if _, ok := files[n]; !ok {
					return lcInvalid
				}
			}
		}
	}
	if w.guard != nil {
		return w.guard()
	}
	return nil
}
func (w lcWriter) sync(d *lcDir) error {
	if e := w.point("before-directory-fsync"); e != nil {
		return e
	}
	if d.check() != nil {
		return lcInvalid
	}
	if e := d.file.Sync(); e != nil {
		return e
	}
	return w.point("after-directory-fsync")
}
func (w lcWriter) unlink(d *lcDir, name string, temp bool) error {
	label := "unlink"
	if temp {
		label = "temp-unlink"
	}
	if e := w.point("before-" + label); e != nil {
		return e
	}
	if d.check() != nil {
		return lcInvalid
	}
	if _, e := d.read(name, 0, 2); e != nil {
		return e
	}
	if e := unix.Unlinkat(d.fd(), name, 0); e != nil {
		return e
	}
	if e := w.note(d, name); e != nil {
		return e
	}
	if e := w.point("after-" + label); e != nil {
		return e
	}
	return w.sync(d)
}
func lcTemp(name string) string { return ".phase0-" + name + ".tmp" }
func (w lcWriter) publish(d *lcDir, name string, b []byte, replace bool) error {
	tmp := lcTemp(name)
	if _, e := d.read(tmp, 0, 2); e == nil {
		if e = w.unlink(d, tmp, true); e != nil {
			return e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return lcInvalid
	}
	if e := w.point("before-write"); e != nil {
		return e
	}
	if d.check() != nil {
		return lcInvalid
	}
	fd, e := unix.Openat(d.fd(), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(fd), tmp)
	defer f.Close()
	if n, e := f.Write(b); e != nil || n != len(b) {
		return lcInvalid
	}
	if w.mode != 0 && w.mode != 0600 {
		if e = f.Chmod(w.mode); e != nil {
			return e
		}
	}
	if e = w.note(d, tmp); e != nil {
		return e
	}
	if e = w.point("after-write"); e != nil {
		return e
	}
	if e = w.point("before-file-fsync"); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = w.point("after-file-fsync"); e != nil {
		return e
	}
	mode := w.mode
	if mode == 0 {
		mode = 0600
	}
	r, e := d.read(tmp, mode, 1)
	info, se := f.Stat()
	if e != nil || se != nil || !bytes.Equal(r.data, b) || !os.SameFile(info, r.info) {
		return lcInvalid
	}
	if replace {
		if e = w.point("before-manifest-rename"); e != nil {
			return e
		}
		r, e = d.read(tmp, mode, 1)
		if e != nil || !bytes.Equal(r.data, b) || !os.SameFile(info, r.info) || d.check() != nil {
			return lcInvalid
		}
		if e = unix.Renameat(d.fd(), tmp, d.fd(), name); e != nil {
			return e
		}
		if e = w.note(d, tmp); e != nil {
			return e
		}
		if e = w.note(d, name); e != nil {
			return e
		}
		if e = w.point("after-manifest-rename"); e != nil {
			return e
		}
		return w.sync(d)
	}
	if e = w.point("before-link"); e != nil {
		return e
	}
	if d.check() != nil {
		return lcInvalid
	}
	r, e = d.read(tmp, mode, 1)
	if e != nil || !bytes.Equal(r.data, b) || !os.SameFile(info, r.info) {
		return lcInvalid
	}
	if e = unix.Linkat(d.fd(), tmp, d.fd(), name, 0); e != nil {
		if !errors.Is(e, unix.EEXIST) {
			return e
		}
		r, re := d.read(name, 0600, 1)
		if re != nil || !bytes.Equal(r.data, b) {
			return lcInvalid
		}
		existing, oe := unix.Openat(d.fd(), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oe != nil {
			return oe
		}
		sf := os.NewFile(uintptr(existing), name)
		si, se := sf.Stat()
		if se != nil || !os.SameFile(si, r.info) {
			sf.Close()
			return lcInvalid
		}
		if e = w.point("before-file-fsync"); e != nil {
			sf.Close()
			return e
		}
		e = sf.Sync()
		sf.Close()
		if e != nil {
			return e
		}
		if e = w.point("after-file-fsync"); e != nil {
			return e
		}
	}
	if e = w.note(d, name); e != nil {
		return e
	}
	if e = w.point("after-link"); e != nil {
		return e
	}
	if e = w.sync(d); e != nil {
		return e
	}
	return w.unlink(d, tmp, true)
}

// lcSnapshot is immutable data already read through verified file descriptors.
// It deliberately does not expose physical security through a generic fs.FS.
type lcSnapshot map[string][]byte
type lcMemoryFile struct {
	*bytes.Reader
	name string
	size int64
}
type lcMemoryInfo struct {
	name string
	size int64
}

func (i lcMemoryInfo) Name() string                { return i.name }
func (i lcMemoryInfo) Size() int64                 { return i.size }
func (i lcMemoryInfo) Mode() fs.FileMode           { return 0600 }
func (i lcMemoryInfo) ModTime() time.Time          { return time.Time{} }
func (i lcMemoryInfo) IsDir() bool                 { return false }
func (i lcMemoryInfo) Sys() any                    { return nil }
func (f *lcMemoryFile) Stat() (fs.FileInfo, error) { return lcMemoryInfo{f.name, f.size}, nil }
func (f *lcMemoryFile) Close() error               { return nil }
func (s lcSnapshot) Open(name string) (fs.File, error) {
	b, ok := s[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &lcMemoryFile{bytes.NewReader(b), name, int64(len(b))}, nil
}
func (s lcSnapshot) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, os.ErrNotExist
	}
	var out []fs.DirEntry
	for n, b := range s {
		out = append(out, fs.FileInfoToDirEntry(lcMemoryInfo{n, int64(len(b))}))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}
