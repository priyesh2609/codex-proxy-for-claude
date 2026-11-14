//go:build darwin

package settingsbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// maxSnapshotPIDs bounds one KERN_PROC_ALL snapshot.
const maxSnapshotPIDs = 8192

// maxComLen is the kernel's p_comm short-name limit (MAXCOMLEN).
const maxComLen = 16

// claudeExecutables is the closed set of Claude CLI/desktop executable names.
var claudeExecutables = []string{
	"claude", "Claude", "Claude Helper", "Claude Helper (GPU)",
	"Claude Helper (Renderer)", "Claude Helper (Plugin)",
}

type procRecord struct {
	pid    int
	uid    uint32
	comm   string
	zombie bool
}

type darwinInspector struct {
	self     int
	uid      uint32
	cliPaths []string
	snapshot func() ([]procRecord, error)
	pathOf   func(pid int) (string, error)
}

// NewProcessInspector returns the Darwin process inspector. It never reads
// process arguments: only the kernel short name and, for same-uid processes,
// the kernel PID-to-executable path.
func NewProcessInspector() ProcessInspector {
	return &darwinInspector{
		self:     os.Getpid(),
		uid:      uint32(os.Getuid()),
		cliPaths: installedCLIPaths(),
		snapshot: snapshotProcesses,
		pathOf:   processPath,
	}
}

// installedCLIPaths resolves the conventional native-installer location to
// its no-symlink target. A missing install contributes nothing.
func installedCLIPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "claude"))
	if err != nil || !filepath.IsAbs(resolved) {
		return nil
	}
	return []string{resolved}
}

func (d *darwinInspector) Inspect(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrPreflightUnavailable
	}
	records, err := d.snapshot()
	if err != nil {
		return ErrPreflightUnavailable
	}
	return d.classify(records)
}

func (d *darwinInspector) classify(records []procRecord) error {
	if len(records) == 0 || len(records) > maxSnapshotPIDs {
		return ErrPreflightUnavailable
	}
	seen := make(map[int]bool, len(records))
	selfSeen := false
	for _, r := range records {
		if r.pid < 0 || seen[r.pid] {
			return ErrPreflightUnavailable
		}
		seen[r.pid] = true
	}
	for _, r := range records {
		if r.pid == 0 {
			continue // kernel_task
		}
		if r.pid == d.self {
			selfSeen = true
			continue
		}
		if r.zombie {
			continue
		}
		if shortNameMatches(r.comm) {
			return ErrSettingsWriterActive
		}
		if r.uid != d.uid {
			continue
		}
		path, err := d.pathOf(r.pid)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil || !filepath.IsAbs(path) {
			return ErrPreflightUnavailable
		}
		if d.pathMatches(path) {
			return ErrSettingsWriterActive
		}
	}
	if !selfSeen {
		return ErrPreflightUnavailable
	}
	return nil
}

func shortNameMatches(comm string) bool {
	for _, name := range claudeExecutables {
		if len(name) > maxComLen {
			name = name[:maxComLen]
		}
		if comm == name {
			return true
		}
	}
	return false
}

func (d *darwinInspector) pathMatches(path string) bool {
	for _, cli := range d.cliPaths {
		if path == cli {
			return true
		}
	}
	base := filepath.Base(path)
	known := false
	for _, name := range claudeExecutables {
		known = known || base == name
	}
	if !known {
		return false
	}
	parts := strings.Split(path, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "Claude.app" && parts[i+1] == "Contents" {
			return true
		}
	}
	return false
}

func snapshotProcesses() ([]procRecord, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	if len(procs) > maxSnapshotPIDs {
		return nil, ErrPreflightUnavailable
	}
	records := make([]procRecord, 0, len(procs))
	for i := range procs {
		p := &procs[i]
		comm := p.Proc.P_comm[:]
		if n := indexNUL(comm); n >= 0 {
			comm = comm[:n]
		}
		records = append(records, procRecord{
			pid:    int(p.Proc.P_pid),
			uid:    p.Eproc.Ucred.Uid,
			comm:   string(comm),
			zombie: p.Proc.P_stat == 5, // SZOMB
		})
	}
	return records, nil
}

func indexNUL(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}

// processPath is proc_pidpath: proc_info(PROC_INFO_CALL_PIDINFO,
// PROC_PIDPATHINFO) into a PROC_PIDPATHINFO_MAXSIZE buffer.
func processPath(pid int) (string, error) {
	const (
		callPIDInfo  = 2
		pidPathInfo  = 11
		pathInfoSize = 4 * 1024
	)
	buf := make([]byte, pathInfoSize)
	_, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, callPIDInfo, uintptr(pid), pidPathInfo, 0,
		uintptr(unsafe.Pointer(&buf[0])), pathInfoSize)
	if errno != 0 {
		return "", errno
	}
	n := indexNUL(buf)
	if n <= 0 {
		return "", ErrPreflightUnavailable
	}
	return string(buf[:n]), nil
}

// renameNoReplace atomically renames without replacing an existing target.
func renameNoReplace(fromDir int, from string, toDir int, to string) error {
	if err := unix.RenameatxNp(fromDir, from, toDir, to, unix.RENAME_EXCL); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return ErrUnsafePathOrManifest
		}
		return ErrIOOrFsyncFailure
	}
	return nil
}
