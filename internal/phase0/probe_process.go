package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type probeOwnership struct {
	dirs       [2]*lcDir
	removed    [2]bool
	used       bool
	supervisor *probeSupervisor
}

type probeSupervisor struct {
	mu           sync.Mutex
	events, acks *os.File
	uncertain    bool
}

func (s *probeSupervisor) call(verb string, pid int) (result error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() {
			if result != nil {
				s.uncertain = true
			}
		}()
	}
	if s == nil || s.events == nil || s.acks == nil || pid <= 1 {
		return ErrProbeRejected
	}
	switch verb {
	case "register", "close", "done", "abort":
	default:
		return ErrProbeRejected
	}
	if s.acks.SetReadDeadline(time.Now().Add(5*time.Second)) != nil {
		return ErrProbeRejected
	}
	if _, err := fmt.Fprintf(s.events, "%s %d\n", verb, pid); err != nil {
		return ErrProbeRejected
	}
	var ack [3]byte
	if _, err := io.ReadFull(s.acks, ack[:]); err != nil || string(ack[:]) != "ok\n" {
		return ErrProbeRejected
	}
	return nil
}
func (s *probeSupervisor) recoveryRequired() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uncertain
}
func (s *probeSupervisor) close() {
	if s != nil {
		if s.events != nil {
			s.events.Close()
		}
		if s.acks != nil {
			s.acks.Close()
		}
	}
}

func inheritedProbeSupervisor() (*probeSupervisor, error) {
	files := [2]*os.File{}
	for i, fd := range []int{8, 9} {
		if unix.SetNonblock(fd, true) != nil {
			return nil, ErrProbeRejected
		}
		files[i] = os.NewFile(uintptr(fd), "phase0-supervisor")
		unix.CloseOnExec(fd)
		info, err := files[i].Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			for _, f := range files {
				if f != nil {
					f.Close()
				}
			}
			return nil, ErrProbeRejected
		}
	}
	return &probeSupervisor{events: files[0], acks: files[1]}, nil
}

// This helper is selected only by a private argv[0] plus anonymous inherited
// control pipes. It never reads the key pipe or constructs credential env.
func runProbeGuardian(ctx context.Context) error {
	if syscall.Getpgrp() != os.Getpid() {
		return ErrProbeRejected
	}
	key, control, events := os.NewFile(3, "opaque-launch-key"), os.NewFile(4, "guardian-control"), os.NewFile(5, "guardian-events")
	for _, f := range []*os.File{key, control, events} {
		if f == nil {
			return ErrProbeRejected
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			return ErrProbeRejected
		}
		unix.CloseOnExec(int(f.Fd()))
	}
	var start [6]byte
	if _, err := io.ReadFull(control, start[:]); err != nil || string(start[:]) != "start\n" {
		return ErrProbeRejected
	}
	path, err := os.Executable()
	if err != nil {
		return ErrProbeRejected
	}
	child := exec.Command(path, "probe-secret-launch", "claude")
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.ExtraFiles = []*os.File{key}
	if child.Start() != nil {
		return ErrProbeRejected
	}
	key.Close()
	// The running guardian is itself the live session/group identity. Losing
	// its private parent channel closes that owned group, never a recycled PID.
	stop := func() error {
		if syscall.Getpgrp() == os.Getpid() {
			_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
		}
		return ErrProbeRejected
	}
	closed := make(chan bool, 1)
	go func() {
		var ack [7]byte
		_, err := io.ReadFull(control, ack[:])
		closed <- err == nil && string(ack[:]) == "closed\n"
	}()
	waited := make(chan error, 1)
	go func() { waited <- child.Wait() }()
	var childErr error
	select {
	case <-ctx.Done():
		return stop()
	case <-closed:
		return stop()
	case childErr = <-waited:
	}
	if _, err = events.Write([]byte("closing\n")); err != nil {
		return stop()
	}
	select {
	case <-ctx.Done():
		return stop()
	case ok := <-closed:
		if !ok {
			return stop()
		}
	}
	if childErr != nil {
		return ErrProbeRejected
	}
	return nil
}

func probeOwnedPaths(stage string) (paths [2]string, err error) {
	if !lcStagePath.MatchString(stage) {
		return paths, ErrProbeRejected
	}
	suffix := stage[len(stage)-6:]
	paths[0] = "/private/tmp/codex-proxy-phase0-native." + suffix
	paths[1] = "/private/tmp/codex-proxy-phase0-pro." + suffix
	return paths, nil
}

// The private hermetic seam creates its own dirs. Production receives held
// directory FDs from the wrapper before auth, making crash cleanup independent
// of discovering paths after the controller has died.
func newProbeOwnership(stage string) (p *probeOwnership, err error) {
	paths, err := probeOwnedPaths(stage)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			return nil, ErrProbeRejected
		}
	}
	p = &probeOwnership{}
	defer func() {
		if err != nil {
			p.destroy()
			p = nil
		}
	}()
	for i, path := range paths {
		if os.Mkdir(path, 0700) != nil {
			return p, ErrProbeRejected
		}
		p.dirs[i], err = lcOpenDir(path)
		if err != nil {
			_ = os.Remove(path)
			return p, ErrProbeRejected
		}
	}
	return p, nil
}

func (p *probeOwnership) remove(i int) error {
	if p == nil || i < 0 || i > 1 || p.dirs[i] == nil {
		return ErrProbeRejected
	}
	if p.removed[i] {
		return nil
	}
	if p.supervisor.recoveryRequired() {
		return ErrProbeRejected
	}
	dir := p.dirs[i]
	parent, err := lcOpenDir(filepath.Dir(dir.path))
	if err != nil {
		return ErrProbeRejected
	}
	defer parent.close()
	// Validate the held object, not only its pathname. Even if that pathname
	// was replaced, erase the original owned tree through its still-held FD.
	info, err := dir.file.Stat()
	if err != nil || !os.SameFile(dir.info, info) || dir.info.Mode() != info.Mode() {
		return ErrProbeRejected
	}
	pathErr := dir.check()
	// Held cleanup boundary: all destructive work below is FD-relative.
	budget := probeEraseBudget{entries: 65536, bytes: 512 << 20}
	if probeEraseDirectory(dir.fd(), 0, &budget) != nil {
		return ErrProbeRejected
	}
	var held, named unix.Stat_t
	if pathErr != nil || parent.check() != nil || unix.Fstat(dir.fd(), &held) != nil || unix.Fstatat(parent.fd(), filepath.Base(dir.path), &named, unix.AT_SYMLINK_NOFOLLOW) != nil || !probeEraseSame(held, named) || unix.Unlinkat(parent.fd(), filepath.Base(dir.path), unix.AT_REMOVEDIR) != nil || unix.Fsync(parent.fd()) != nil {
		return ErrProbeRejected
	}
	p.removed[i] = true
	return nil
}

type probeEraseBudget struct {
	entries int
	bytes   int64
}

func probeEraseSame(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Uid == b.Uid && a.Gid == b.Gid
}

// Cleanup is deliberately independent of the canceled request context. Its
// finite entry/depth/byte budgets bound work while allowing canceled phases
// to destroy their owned material. Unknown devices/hard links fail closed.
func probeEraseDirectory(fd, depth int, budget *probeEraseBudget) error {
	if depth > 32 || budget.entries <= 0 {
		return ErrProbeRejected
	}
	var directory unix.Stat_t
	if unix.Fstat(fd, &directory) != nil || directory.Mode&unix.S_IFMT != unix.S_IFDIR || directory.Uid != uint32(os.Geteuid()) {
		return ErrProbeRejected
	}
	readFD, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrProbeRejected
	}
	f := os.NewFile(uintptr(readFD), "owned-cleanup")
	defer f.Close()
	failed := false
	for {
		names, readErr := f.Readdirnames(128)
		for _, name := range names {
			budget.entries--
			if budget.entries < 0 {
				return ErrProbeRejected
			}
			if filepath.Base(name) != name || name == "." || name == ".." {
				return ErrProbeRejected
			}
			var before unix.Stat_t
			if unix.Fstatat(fd, name, &before, unix.AT_SYMLINK_NOFOLLOW) != nil || before.Uid != uint32(os.Geteuid()) {
				failed = true
				continue
			}
			kind := before.Mode & unix.S_IFMT
			if kind == unix.S_IFLNK { // Remove this owned link only; never follow it.
				var after unix.Stat_t
				if unix.Fstatat(fd, name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil || !probeEraseSame(before, after) || unix.Unlinkat(fd, name, 0) != nil {
					failed = true
				}
				continue
			}
			flags := unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
			if kind == unix.S_IFDIR {
				flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
			} else if kind != unix.S_IFREG || before.Nlink != 1 || before.Size < 0 || before.Size > 128<<20 || before.Size > budget.bytes {
				failed = true
				continue
			}
			child, openErr := unix.Openat(fd, name, flags, 0)
			if openErr != nil {
				failed = true
				continue
			}
			var opened unix.Stat_t
			valid := unix.Fstat(child, &opened) == nil && probeEraseSame(before, opened) && before.Nlink == opened.Nlink && before.Size == opened.Size
			if valid && kind == unix.S_IFDIR {
				valid = probeEraseDirectory(child, depth+1, budget) == nil
			}
			if valid && kind == unix.S_IFREG {
				budget.bytes -= opened.Size
				zero := make([]byte, 32<<10)
				wroteOK := true
				for offset := int64(0); offset < opened.Size; {
					n := int64(len(zero))
					if opened.Size-offset < n {
						n = opened.Size - offset
					}
					written, e := unix.Pwrite(child, zero[:n], offset)
					if e != nil || int64(written) != n {
						wroteOK = false
						break
					}
					offset += n
				}
				clear(zero)
				// Best-effort fsync+truncate even after a short/failed write: a
				// partial zero followed by truncation to zero length still beats
				// leaving unzeroed plaintext behind, and `wroteOK` keeps this
				// entry `failed` (never unlinked) regardless of the outcome here.
				syncedBefore := unix.Fsync(child) == nil
				truncated := unix.Ftruncate(child, 0) == nil
				syncedAfter := unix.Fsync(child) == nil
				valid = valid && wroteOK && syncedBefore && truncated && syncedAfter
			}
			var after, held unix.Stat_t
			valid = valid && unix.Fstat(child, &held) == nil && probeEraseSame(opened, held) && unix.Fstatat(fd, name, &after, unix.AT_SYMLINK_NOFOLLOW) == nil && probeEraseSame(held, after) && held.Nlink == after.Nlink
			unlinkFlag := 0
			if kind == unix.S_IFDIR {
				unlinkFlag = unix.AT_REMOVEDIR
			}
			if valid {
				valid = unix.Unlinkat(fd, name, unlinkFlag) == nil
			}
			unix.Close(child)
			if !valid {
				failed = true
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ErrProbeRejected
		}
	}
	var after unix.Stat_t
	if unix.Fstat(fd, &after) != nil || !probeEraseSame(directory, after) || unix.Fsync(fd) != nil || failed {
		return ErrProbeRejected
	}
	return nil
}
func (p *probeOwnership) destroy() {
	if p == nil {
		return
	}
	p.supervisor.close()
	for i, d := range p.dirs {
		if d != nil {
			_ = p.remove(i)
			d.close()
			p.dirs[i] = nil
		}
	}
}

func readProbeOwnership(stage string, pipe *os.File, files [3]*os.File) (owned *probeOwnership, err error) {
	err = ErrProbeRejected
	if pipe == nil {
		return nil, err
	}
	defer pipe.Close()
	defer func() {
		if err != nil {
			for _, file := range files {
				if file != nil {
					file.Close()
				}
			}
		}
	}()
	info, e := pipe.Stat()
	if e != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil, err
	}
	b, e := io.ReadAll(io.LimitReader(pipe, 1025))
	defer clear(b)
	parts := bytes.Split(b, []byte{'\n'})
	if e != nil || len(b) > 1024 || len(parts) != 3 || len(parts[2]) != 0 || !lcStageID.Match(parts[0]) || !bytes.Equal(parts[1], []byte(stage)) {
		return nil, err
	}
	paths, e := probeOwnedPaths(stage)
	if e != nil {
		return nil, err
	}
	all := []string{paths[0], paths[1], stage}
	owned = &probeOwnership{}
	for i, path := range all {
		file := files[i]
		if file == nil {
			return nil, err
		}
		unix.CloseOnExec(int(file.Fd()))
		info, e := file.Stat()
		if e != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			return nil, err
		}
		var st unix.Stat_t
		if unix.Fstat(int(file.Fd()), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 {
			return nil, err
		}
		d := &lcDir{file: file, path: path, info: info}
		if d.check() != nil {
			return nil, err
		}
		names, e := d.names()
		if e != nil || len(names) != 0 {
			return nil, err
		}
		if i < 2 {
			owned.dirs[i] = d
		} else {
			file.Close()
		}
	}
	return owned, nil
}

// PublishStartupID runs after bind, using an exclusive file in the held private
// directory. Both the CLI and cross-mode controller share this contract.
func PublishStartupID(dataDir, path string) (string, error) {
	if filepath.Dir(path) != dataDir || filepath.Clean(path) != path {
		return "", ErrProbeRejected
	}
	d, err := lcOpenDir(dataDir)
	if err != nil {
		return "", ErrProbeRejected
	}
	defer d.close()
	var st unix.Stat_t
	if unix.Fstat(d.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 {
		return "", ErrProbeRejected
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", ErrProbeRejected
	}
	id := hex.EncodeToString(nonce[:])
	fd, err := unix.Openat(d.fd(), filepath.Base(path), unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return "", ErrProbeRejected
	}
	f := os.NewFile(uintptr(fd), "startup-id")
	_, writeErr := f.WriteString(id + "\n")
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil || unix.Fsync(d.fd()) != nil || d.check() != nil {
		return "", ErrProbeRejected
	}
	return id, nil
}

type ownedOutput struct {
	mu    sync.Mutex
	bytes []byte
	limit int
}

type probeServing struct {
	options    ProbeServeOptions
	cancel     context.CancelFunc
	done       chan error
	startup    lcFile
	generation uint64
}

func (s *probeServing) start(parent context.Context) error {
	if s == nil || s.done != nil || s.options.Capability == nil {
		return ErrProbeRejected
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.done = make(chan error, 1)
	done, options := s.done, s.options
	go func() { done <- ServeProbe(ctx, options); close(done) }()
	ok := false
	defer func() {
		if !ok {
			_ = s.stop()
		}
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	client := &http.Client{Timeout: 250 * time.Millisecond, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var invalidSince time.Time
	for {
		select {
		case <-ctx.Done():
			return ErrProbeRejected
		case <-deadline.C:
			return ErrProbeRejected
		case <-s.done:
			return ErrProbeRejected
		case <-tick.C:
		}
		file, err := s.options.Capability.dir.read(filepath.Base(s.options.StartupIDFile), 0600, 1)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || len(file.data) != 33 || file.data[32] != '\n' || !lcStageID.Match(file.data[:32]) {
			// PublishStartupID creates the file and then writes its 33 bytes,
			// so a poll can land in between and see it empty (the strict
			// reader also refuses an empty file). Under load that hit about 1
			// start in 3. A file is rejected only once it has stayed invalid
			// for 250 ms, which a 33-byte write never needs.
			if invalidSince.IsZero() {
				invalidSince = time.Now()
			}
			if time.Since(invalidSince) < 250*time.Millisecond {
				continue
			}
			return ErrProbeRejected
		}
		request, err := http.NewRequestWithContext(ctx, "GET", "http://"+s.options.Listen+"/health", nil)
		if err != nil {
			return ErrProbeRejected
		}
		response, err := client.Do(request)
		if err != nil {
			continue
		}
		response.Body.Close()
		if response.StatusCode != 200 || !bytes.Equal([]byte(response.Header.Get("X-Codex-Proxy-Startup-ID")), file.data[:32]) {
			return ErrProbeRejected
		}
		s.startup = file
		s.generation++
		ok = true
		return nil
	}
}
func (s *probeServing) stop() error {
	if s == nil || s.done == nil {
		return nil
	}
	s.cancel()
	done := s.done
	s.done = nil
	s.cancel = nil
	select {
	case err := <-done:
		if err != nil {
			return ErrProbeRejected
		}
		return nil
	case <-time.After(5 * time.Second):
		return ErrProbeRejected
	}
}
func (s *probeServing) restart(ctx context.Context) error {
	if s == nil || s.options.Mode != "native" || s.generation == 0 || s.done == nil || s.stop() != nil {
		return ErrProbeRejected
	}
	old := s.options.Capability
	if old == nil || !old.used.Load() || old.dir.check() != nil {
		return ErrProbeRejected
	}
	file, err := old.dir.read(filepath.Base(s.options.StartupIDFile), 0600, 1)
	if err != nil || !os.SameFile(file.info, s.startup.info) || !bytes.Equal(file.data, s.startup.data) {
		return ErrProbeRejected
	}
	if unix.Unlinkat(old.dir.fd(), filepath.Base(s.options.StartupIDFile), 0) != nil || unix.Fsync(old.dir.fd()) != nil || old.dir.check() != nil {
		return ErrProbeRejected
	}
	s.options.Capability = &ProbeCapability{dir: old.dir, listen: old.listen, mode: old.mode, controller: old.controller, gateway: old.gateway}
	return s.start(ctx)
}

func (o *ownedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(p) > o.limit-len(o.bytes) {
		return 0, ErrProbeRejected
	}
	o.bytes = append(o.bytes, p...)
	return len(p), nil
}
func (o *ownedOutput) Destroy() { o.mu.Lock(); defer o.mu.Unlock(); clear(o.bytes); o.bytes = nil }

type processOptions struct {
	Path       string
	Args, Env  []string
	Dir        string
	Input      io.Reader
	Timeout    time.Duration
	PTY        bool
	Drive      func(context.Context, io.Writer, *ownedOutput) error
	Supervisor *probeSupervisor
}

func runOwnedProcess(parent context.Context, o processOptions, key *clientkeys.IssuedSecret) (out *ownedOutput, err error) {
	if o.PTY {
		return runPTYProcess(parent, o, key)
	}
	if key != nil {
		defer key.Destroy()
	}
	if o.Timeout <= 0 || o.Timeout > 30*time.Minute {
		return nil, ErrProbeRejected
	}
	ctx, cancel := context.WithTimeout(parent, o.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.Path, o.Args...)
	cmd.Env = o.Env
	cmd.Dir = o.Dir
	cmd.Stdin = o.Input
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out = &ownedOutput{limit: 4 << 20}
	cmd.Stdout = out
	cmd.Stderr = out
	defer func() {
		if recover() != nil {
			err = ErrProbeRejected
		}
		if err != nil {
			out.Destroy()
			out = nil
		}
	}()
	var read, write *os.File
	if key != nil {
		read, write, err = os.Pipe()
		if err != nil {
			return out, ErrProbeRejected
		}
		defer read.Close()
		defer write.Close()
		cmd.ExtraFiles = []*os.File{read}
	}
	if err = cmd.Start(); err != nil {
		return out, ErrProbeRejected
	}
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if key != nil {
		read.Close()
		_, writeErr := write.Write(key.Bytes)
		closeErr := write.Close()
		key.Destroy()
		if writeErr != nil || closeErr != nil {
			cmd.Cancel()
			cmd.Wait()
			return out, ErrProbeRejected
		}
	}
	if err = cmd.Wait(); err != nil {
		return out, ErrProbeRejected
	}
	if ctx.Err() != nil {
		return out, ErrProbeRejected
	}
	return out, nil
}
