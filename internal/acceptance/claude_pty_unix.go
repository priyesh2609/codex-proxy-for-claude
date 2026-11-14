//go:build darwin || linux

package acceptance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"codex-proxy-for-claude/internal/security"
)

// The bounded PTY driver runs one interactive child (plain `claude` behind the
// Phase 0 closed-environment launcher in live use, a fake child in tests) in
// its own session and process group. Terminal bytes live only in one bounded
// in-memory buffer that is scanned for secrets and zeroed; nothing is ever
// written to disk or echoed.

var errClaudePTY = errors.New("claude_pty_rejected")

// claudeTiming bounds every wait. Quiet is the idle period that follows the
// prompt marker; SubmitGap separates text from the submitting CR so the
// client does not treat the line as a paste.
type claudeTiming struct {
	Quiet, SubmitGap, Poll, Step, Exit time.Duration
}

func defaultClaudeTiming() claudeTiming {
	return claudeTiming{Quiet: time.Second, SubmitGap: 200 * time.Millisecond, Poll: 10 * time.Millisecond, Step: 6 * time.Minute, Exit: 20 * time.Second}
}

func (t claudeTiming) valid() bool {
	return t.Quiet > 0 && t.SubmitGap > 0 && t.Poll > 0 && t.Step > 0 && t.Exit > 0 &&
		t.Quiet <= time.Minute && t.SubmitGap <= 10*time.Second && t.Poll <= time.Second && t.Step <= 30*time.Minute && t.Exit <= 5*time.Minute
}

type ptyOptions struct {
	Path        string
	Args        []string
	Env         []string
	Dir         string
	Key         []byte // borrowed; written once to the child's fd 3 pipe
	OutputLimit int
	Timing      claudeTiming
}

// Claude Code 2.1.282 draws its idle input prompt as U+276F followed by a
// no-break space; "> " remains for the legacy prompt shape.
var claudePromptMarkers = [][]byte{[]byte("❯ "), []byte("> ")}

// Permission prompts are the only interactive surface the driver may answer,
// and only once, for the single synthetic workspace action.
var claudePermissionMarkers = [][]byte{[]byte("do you want to"), []byte("permission required"), []byte("allow this tool"), []byte("approve this action")}

var claudeForbiddenOutput = [][]byte{[]byte("hook error"), []byte("mcp server"), []byte("update available"), []byte("trust this folder"), []byte("invalid api key"), []byte("please run /login")}

// validateClaudeCommand rejects any launch that would weaken authentication
// or permissions before a process exists.
func validateClaudeCommand(args, env []string) error {
	for _, arg := range args {
		lower := strings.ToLower(arg)
		if lower == "--bare" || strings.HasPrefix(lower, "--bare=") || strings.Contains(lower, "dangerously-skip-permissions") ||
			strings.Contains(lower, "bypasspermissions") || strings.ContainsAny(arg, "\x00\r\n") {
			return errClaudePTY
		}
	}
	seen := map[string]bool{}
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || seen[key] || strings.ContainsAny(entry, "\x00\r\n") {
			return errClaudePTY
		}
		seen[key] = true
		switch key {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_CUSTOM_HEADERS":
			// The local key travels only through the fd-3 pipe; the launcher
			// alone places it into the exec'd client environment.
			return errClaudePTY
		}
	}
	return nil
}

type ptySession struct {
	cmd     *exec.Cmd
	master  *os.File
	cancel  context.CancelFunc
	timing  claudeTiming
	limit   int
	mu      sync.Mutex
	output  []byte
	overrun bool
	cursor  int

	waited  chan struct{}
	waitErr error
	drained chan struct{}

	approvalName []byte
	approvals    int
	closeOnce    sync.Once
	closeErr     error
}

// startClaudePTY starts the child with the PTY as its controlling terminal in
// a new session. The optional key is written to a pipe on fd 3 and the write
// end closed before any terminal interaction.
func startClaudePTY(parent context.Context, o ptyOptions) (session *ptySession, err error) {
	if parent == nil || parent.Err() != nil || o.Path == "" || o.Dir == "" || !o.Timing.valid() || o.OutputLimit <= 0 || o.OutputLimit > 16<<20 {
		return nil, errClaudePTY
	}
	if err := validateClaudeCommand(o.Args, o.Env); err != nil {
		return nil, err
	}
	master, slave, err := openClaudePTY()
	if err != nil {
		return nil, errClaudePTY
	}
	defer slave.Close()
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.Command(o.Path, o.Args...)
	cmd.Env = append([]string(nil), o.Env...)
	cmd.Dir = o.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var keyRead, keyWrite *os.File
	if o.Key != nil {
		if keyRead, keyWrite, err = os.Pipe(); err != nil {
			cancel()
			master.Close()
			return nil, errClaudePTY
		}
		cmd.ExtraFiles = []*os.File{keyRead}
	}
	closePipes := func() {
		if keyRead != nil {
			keyRead.Close()
			keyWrite.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		cancel()
		closePipes()
		master.Close()
		return nil, errClaudePTY
	}
	s := &ptySession{cmd: cmd, master: master, cancel: cancel, timing: o.Timing, limit: o.OutputLimit, waited: make(chan struct{}), drained: make(chan struct{})}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.waited)
	}()
	go s.drain()
	go func() {
		select {
		case <-ctx.Done():
			s.killGroup()
		case <-s.waited:
		}
	}()
	if keyRead != nil {
		keyRead.Close()
		_, werr := keyWrite.Write(o.Key)
		cerr := keyWrite.Close()
		if werr != nil || cerr != nil {
			_ = s.Close()
			s.Destroy()
			return nil, errClaudePTY
		}
	}
	return s, nil
}

func (s *ptySession) drain() {
	defer close(s.drained)
	chunk := make([]byte, 32<<10)
	defer clear(chunk)
	for {
		n, err := s.master.Read(chunk)
		if n > 0 {
			s.mu.Lock()
			if len(s.output)+n > s.limit {
				s.overrun = true
				s.mu.Unlock()
				clear(chunk[:n])
				s.cancel()
				return
			}
			s.output = append(s.output, chunk[:n]...)
			s.mu.Unlock()
			clear(chunk[:n])
		}
		if err != nil {
			return
		}
	}
}

func (s *ptySession) killGroup() {
	if s.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	_ = s.cmd.Process.Kill()
}

func (s *ptySession) exited() bool {
	select {
	case <-s.waited:
		return true
	default:
		return false
	}
}

func containsAny(view []byte, markers [][]byte) bool {
	for _, marker := range markers {
		if bytes.Contains(view, marker) {
			return true
		}
	}
	return false
}

// observe inspects the unread view under the lock. It answers at most one
// permission prompt naming the armed workspace fixture and rejects every
// other prompt or forbidden output.
func (s *ptySession) observe() (view []byte, err error) {
	if s.overrun {
		return nil, errClaudePTY
	}
	if s.cursor < 0 || s.cursor > len(s.output) {
		return nil, errClaudePTY
	}
	view = s.output[s.cursor:]
	lower := bytes.ToLower(view)
	defer clear(lower)
	if containsAny(lower, claudeForbiddenOutput) {
		return nil, errClaudePTY
	}
	if containsAny(lower, claudePermissionMarkers) {
		if s.approvalName == nil || s.approvals != 0 || !bytes.Contains(view, s.approvalName) {
			return nil, errClaudePTY
		}
		s.approvals++
		s.cursor = len(s.output)
		// Enter accepts the highlighted default ("Yes") for this one action.
		if _, err := s.master.Write([]byte("\r")); err != nil {
			return nil, errClaudePTY
		}
		return nil, nil
	}
	return view, nil
}

// WaitFor advances the cursor past the first occurrence of marker in output
// produced after the cursor.
func (s *ptySession) WaitFor(ctx context.Context, marker []byte) error {
	if ctx == nil || len(marker) == 0 {
		return errClaudePTY
	}
	deadline := time.NewTimer(s.timing.Step)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		view, err := s.observe()
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if at := bytes.Index(view, marker); at >= 0 {
			s.cursor += at + len(marker)
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		if s.exited() {
			return errClaudePTY
		}
		select {
		case <-ctx.Done():
			return errClaudePTY
		case <-deadline.C:
			return errClaudePTY
		case <-time.After(s.timing.Poll):
		}
	}
}

// WaitIdle waits for a prompt marker followed by a quiet terminal.
func (s *ptySession) WaitIdle(ctx context.Context) error {
	if ctx == nil {
		return errClaudePTY
	}
	deadline := time.NewTimer(s.timing.Step)
	defer deadline.Stop()
	prompted := false
	size, since := -1, time.Now()
	for {
		s.mu.Lock()
		view, err := s.observe()
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if !prompted {
			best := -1
			width := 0
			for _, marker := range claudePromptMarkers {
				if at := bytes.Index(view, marker); at >= 0 && (best < 0 || at < best) {
					best, width = at, len(marker)
				}
			}
			if best >= 0 {
				prompted = true
				s.cursor += best + width
				size, since = len(s.output), time.Now()
			}
		} else if len(s.output) != size {
			size, since = len(s.output), time.Now()
		} else if time.Since(since) >= s.timing.Quiet {
			s.cursor = len(s.output)
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		if s.exited() {
			return errClaudePTY
		}
		select {
		case <-ctx.Done():
			return errClaudePTY
		case <-deadline.C:
			return errClaudePTY
		case <-time.After(s.timing.Poll):
		}
	}
}

// TypeLine clears the input line, types text, pauses, then submits. Text and
// submit are separate writes because one burst ending in CR is treated by the
// client as a paste.
func (s *ptySession) TypeLine(ctx context.Context, line string) error {
	if ctx == nil || strings.ContainsAny(line, "\x00\r\n\x03\x04\x1b") || len(line) > 4096 || s.exited() {
		return errClaudePTY
	}
	for _, part := range []string{"\x15", line, "\r"} {
		if _, err := io.WriteString(s.master, part); err != nil {
			return errClaudePTY
		}
		if part == "\r" {
			return nil
		}
		select {
		case <-ctx.Done():
			return errClaudePTY
		case <-time.After(s.timing.SubmitGap):
		}
	}
	return nil
}

// AllowApproval arms the single permission approval for a prompt naming name.
func (s *ptySession) AllowApproval(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "" {
		s.approvalName = nil
		return
	}
	s.approvalName = []byte(name)
}

func (s *ptySession) Approvals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.approvals
}

// Close waits a bounded time for the child to exit after /exit, then kills
// the whole process group, reaps the child, and joins the reader. It reports
// success only for a clean, unforced zero exit without overflow.
func (s *ptySession) Close() error {
	s.closeOnce.Do(func() {
		forced := false
		select {
		case <-s.waited:
		case <-time.After(s.timing.Exit):
			forced = true
		}
		s.killGroup()
		s.cancel()
		<-s.waited
		_ = s.master.Close()
		<-s.drained
		s.mu.Lock()
		overrun := s.overrun
		s.mu.Unlock()
		if forced || overrun || s.waitErr != nil {
			s.closeErr = errClaudePTY
		}
		// The group may have survived its leader; it must be gone now.
		if s.cmd.Process != nil {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	return s.closeErr
}

// ScanOutput scans the complete bounded capture while it is still held.
func (s *ptySession) ScanOutput(ctx context.Context, scanner security.Scanner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanner.ScanBytes(ctx, s.output)
}

func (s *ptySession) Destroy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.output[:cap(s.output)])
	s.output = nil
	clear(s.approvalName)
}

func openClaudePTY() (*os.File, *os.File, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, errClaudePTY
	}
	master := os.NewFile(uintptr(fd), "acceptance-pty")
	ok := false
	defer func() {
		if !ok {
			master.Close()
		}
	}()
	var name string
	switch runtime.GOOS {
	case "darwin":
		var path [128]byte
		// TIOCPTYGNAME, TIOCPTYGRANT, TIOCPTYUNLK
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), 0x40807453, uintptr(unsafe.Pointer(&path[0])))
		if e != 0 {
			return nil, nil, errClaudePTY
		}
		for _, request := range []uintptr{0x20007454, 0x20007452} {
			if _, _, e = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, 0); e != 0 {
				return nil, nil, errClaudePTY
			}
		}
		for i, c := range path {
			if c == 0 {
				name = string(path[:i])
				break
			}
		}
	case "linux":
		if unix.IoctlSetPointerInt(fd, 0x40045431, 0) != nil {
			return nil, nil, errClaudePTY
		}
		n, err := unix.IoctlGetInt(fd, 0x80045430)
		if err != nil {
			return nil, nil, errClaudePTY
		}
		name = "/dev/pts/" + strconv.Itoa(n)
	default:
		return nil, nil, errClaudePTY
	}
	if name == "" {
		return nil, nil, errClaudePTY
	}
	slaveFD, err := unix.Open(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, errClaudePTY
	}
	ok = true
	return master, os.NewFile(uintptr(slaveFD), "acceptance-pty-slave"), nil
}
