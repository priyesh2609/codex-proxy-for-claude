// Package settingsbackup implements the protected, offline Claude Code
// settings preimage protocol and the bounded open-handle preflight shared with
// the stopped data-directory backup. It never prints settings values.
package settingsbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Fixed, value-free results. None ever names a path, digest, or value.
var (
	// ErrPreflightUnavailable reports that liveness could not be proven.
	ErrPreflightUnavailable = errors.New("preflight_unavailable")
	// ErrSettingsWriterActive reports a live Claude process or open handle.
	ErrSettingsWriterActive = errors.New("settings_writer_active")
	// ErrInvalidGrammar reports a rejected command line.
	ErrInvalidGrammar = errors.New("invalid_grammar")
	// ErrUnsafePathOrManifest reports an unsafe path, object, or manifest.
	ErrUnsafePathOrManifest = errors.New("unsafe_path_or_manifest")
	// ErrRecoveryBlocked reports an ambiguous or conflicting transaction.
	ErrRecoveryBlocked = errors.New("recovery_blocked")
	// ErrBackupNotSealed reports a captured backup offered for restore.
	ErrBackupNotSealed = errors.New("backup_not_sealed")
	// ErrMaintenanceBusy reports another helper holding a stable lock.
	ErrMaintenanceBusy = errors.New("maintenance_busy")
	// ErrIOOrFsyncFailure reports a failed read, write, rename, or fsync.
	ErrIOOrFsyncFailure = errors.New("io_or_fsync_failure")
	// ErrSettingsChanged reports a compare-and-swap identity mismatch.
	ErrSettingsChanged = errors.New("settings_changed")
	// ErrCanceled reports cancellation at a maintenance boundary.
	ErrCanceled = errors.New("canceled")
	// ErrInternalFailure is the closed result for anything unexpected.
	ErrInternalFailure = errors.New("internal_failure")
)

// Result maps an operation error to its fixed stdout code and exit status.
func Result(err error) (string, int) {
	if err == nil {
		return "ok", 0
	}
	for _, known := range []struct {
		err  error
		exit int
	}{
		{ErrInvalidGrammar, 2},
		{ErrUnsafePathOrManifest, 3}, {ErrRecoveryBlocked, 3}, {ErrBackupNotSealed, 3},
		{ErrSettingsWriterActive, 4}, {ErrMaintenanceBusy, 4},
		{ErrIOOrFsyncFailure, 5},
		{ErrPreflightUnavailable, 6},
		{ErrSettingsChanged, 7},
		{ErrCanceled, 1},
	} {
		if errors.Is(err, known.err) {
			return known.err.Error(), known.exit
		}
	}
	return ErrInternalFailure.Error(), 1
}

// LsofPath is the only open-handle inspector the preflight ever executes.
const LsofPath = "/usr/sbin/lsof"

// LsofStreamCap bounds each captured lsof stream.
const LsofStreamCap = 1 << 20

// LsofOutput is one bounded lsof execution. Overflow is set when either
// stream exceeded LsofStreamCap; the captured bytes are then incomplete.
type LsofOutput struct {
	Stdout   []byte
	Stderr   []byte
	Status   int
	Overflow bool
}

// LsofRunner executes the fixed tool with argv and returns its bounded
// output. A non-nil error means the tool was missing, unexecutable, or did
// not exit normally.
type LsofRunner func(ctx context.Context, tool string, argv []string) (LsofOutput, error)

// LsofHandle is one parsed file record and the process that owns it.
type LsofHandle struct {
	PID  int
	Path string
}

// LsofVerdict is the closed preflight classification.
type LsofVerdict int

const (
	// LsofUnavailable means no liveness claim can be made.
	LsofUnavailable LsofVerdict = iota
	// LsofClear means no process holds any verified path.
	LsofClear
	// LsofBusy means at least one non-ignored process holds a verified path.
	LsofBusy
)

var errMalformedLsof = errors.New("malformed")

// ParseLsofF0 parses canonical `lsof -F0` output. Every record ends in LF;
// every field is one non-NUL/non-LF ASCII tag byte, a payload without NUL or
// LF, and a terminating NUL. A process record starts with `p` and a nonempty
// decimal PID; each file record starts with `f`, follows a process, and has
// exactly one `n` field whose bytes equal one verified argv path. Empty input
// has no records.
func ParseLsofF0(stdout []byte, verified map[string]bool) ([]LsofHandle, error) {
	var handles []LsofHandle
	pid := 0
	for len(stdout) > 0 {
		end := bytes.IndexByte(stdout, '\n')
		if end < 0 {
			return nil, errMalformedLsof
		}
		record := stdout[:end]
		stdout = stdout[end+1:]
		if len(record) == 0 {
			return nil, errMalformedLsof
		}
		var fields [][]byte
		for len(record) > 0 {
			nul := bytes.IndexByte(record, 0)
			if nul < 1 {
				return nil, errMalformedLsof
			}
			field := record[:nul]
			if tag := field[0]; tag >= 0x80 {
				return nil, errMalformedLsof
			}
			fields = append(fields, field)
			record = record[nul+1:]
		}
		switch fields[0][0] {
		case 'p':
			value := fields[0][1:]
			if len(value) == 0 || len(value) > 10 {
				return nil, errMalformedLsof
			}
			for _, c := range value {
				if c < '0' || c > '9' {
					return nil, errMalformedLsof
				}
			}
			parsed, err := strconv.Atoi(string(value))
			if err != nil || parsed <= 0 {
				return nil, errMalformedLsof
			}
			for _, field := range fields[1:] {
				if field[0] == 'p' || field[0] == 'f' || field[0] == 'n' {
					return nil, errMalformedLsof
				}
			}
			pid = parsed
		case 'f':
			if pid == 0 {
				return nil, errMalformedLsof
			}
			name := -1
			for i, field := range fields[1:] {
				switch field[0] {
				case 'n':
					if name >= 0 {
						return nil, errMalformedLsof
					}
					name = i + 1
				case 'p', 'f':
					return nil, errMalformedLsof
				}
			}
			if name < 0 {
				return nil, errMalformedLsof
			}
			path := string(fields[name][1:])
			if !verified[path] {
				return nil, errMalformedLsof
			}
			handles = append(handles, LsofHandle{PID: pid, Path: path})
		default:
			return nil, errMalformedLsof
		}
	}
	return handles, nil
}

// ClassifyLsof applies the closed status/stream table. ignore may exempt
// only the caller's own verified handles; it is never consulted for a
// malformed stream.
func ClassifyLsof(out LsofOutput, paths []string, ignore func(LsofHandle) bool) LsofVerdict {
	if out.Overflow || len(out.Stderr) != 0 {
		return LsofUnavailable
	}
	switch out.Status {
	case 1:
		if len(out.Stdout) == 0 {
			return LsofClear
		}
		return LsofUnavailable
	case 0:
		verified := make(map[string]bool, len(paths))
		for _, path := range paths {
			verified[path] = true
		}
		handles, err := ParseLsofF0(out.Stdout, verified)
		if err != nil || len(handles) == 0 {
			return LsofUnavailable
		}
		for _, handle := range handles {
			if ignore == nil || !ignore(handle) {
				return LsofBusy
			}
		}
		return LsofClear
	default:
		return LsofUnavailable
	}
}

// OpenHandlePreflight runs `lsof -F0 --` over the already-verified paths and
// classifies the result. No best-effort fallback exists.
func OpenHandlePreflight(ctx context.Context, run LsofRunner, paths []string, ignore func(LsofHandle) bool) LsofVerdict {
	if run == nil || len(paths) == 0 {
		return LsofUnavailable
	}
	argv := append([]string{"-F0", "--"}, paths...)
	out, err := run(ctx, LsofPath, argv)
	if err != nil {
		return LsofUnavailable
	}
	return ClassifyLsof(out, paths, ignore)
}

// ExecLsof is the production LsofRunner: a closed environment, no stdin, and
// each stream capped at LsofStreamCap.
func ExecLsof(ctx context.Context, tool string, argv []string) (LsofOutput, error) {
	cmd := exec.CommandContext(ctx, tool, argv...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	stdout := &cappedBuffer{limit: LsofStreamCap}
	stderr := &cappedBuffer{limit: LsofStreamCap}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	out := LsofOutput{Stdout: stdout.bytes(), Stderr: stderr.bytes(), Overflow: stdout.overflow() || stderr.overflow()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		out.Status = 0
	case errors.As(err, &exitErr) && exitErr.Exited():
		out.Status = exitErr.ExitCode()
	default:
		return LsofOutput{}, ErrPreflightUnavailable
	}
	return out, nil
}

type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := b.limit - b.buf.Len()
	if len(p) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *cappedBuffer) overflow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.over
}

var _ io.Writer = (*cappedBuffer)(nil)

// ---------------------------------------------------------------------------
// Offline maintenance environment.

// ProcessInspector reports whether any Claude process that could write the
// settings file is alive. It returns nil when none is, ErrSettingsWriterActive
// on a match, and ErrPreflightUnavailable when liveness cannot be proven. The
// only production implementation is Darwin's; every other platform returns
// the fixed unavailable result.
type ProcessInspector interface {
	Inspect(ctx context.Context) error
}

// Env carries the injected process inspector, lsof runner, and an optional
// fault hook. Fault is test-only: a non-nil return at a named boundary aborts
// the operation exactly there, as a killed process would, with no cleanup.
type Env struct {
	Inspector ProcessInspector
	Lsof      LsofRunner
	Fault     func(point string) error
}

// DefaultEnv is the production environment.
func DefaultEnv() Env {
	return Env{Inspector: NewProcessInspector(), Lsof: ExecLsof}
}

// Protocol limits and closed names.
const (
	maxSettingsBytes = 8 << 20
	maxManifestBytes = 64 << 10
	maxPathBytes     = 4096

	backupSchema   = "codex-proxy-claude-settings-backup-v1"
	recoverySchema = "codex-proxy-claude-settings-recovery-v1"
	manifestName   = "backup.json"
	preimageName   = "preimage.bin"
	sealTempName   = "backup.json.seal-v1.tmp"

	stateCaptured = "captured"
	stateSealed   = "sealed"

	phaseIntent      = "intent"
	phasePrepared    = "prepared"
	phaseQuarantined = "current_quarantined"
	phasePublished   = "prior_published"
)

func domainDigest(domain string, parts ...string) string {
	h := sha256.New()
	h.Write([]byte(domain))
	for _, part := range parts {
		h.Write([]byte{0})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PathLockName is the stable same-parent settings-path lock sidecar name.
func PathLockName(settingsPath string) string {
	return ".codex-proxy-settings-path-lock-" + domainDigest("codex-proxy-settings-path-lock-v1", settingsPath)
}

// BackupLockName is the stable backup-path lock sidecar name, created in the
// backup's canonical parent.
func BackupLockName(backupPath string) string {
	return ".codex-proxy-settings-backup-lock-" + domainDigest("codex-proxy-settings-backup-lock-v1", backupPath)
}

// CaptureStageName is the deterministic capture publication stage sibling.
func CaptureStageName(backupPath string) string {
	return ".codex-proxy-settings-capture-" + domainDigest("codex-proxy-settings-backup-lock-v1", backupPath)
}

func restorePrefix(settingsPath string) string {
	return ".codex-proxy-settings-restore-" + domainDigest("codex-proxy-settings-path-lock-v1", settingsPath) + "-"
}

// restoreDigest is R: SHA-256 over the domain, the raw settings path, and the
// lowercase-hex SHA-256 of the sealed backup.json bytes.
func restoreDigest(settingsPath string, manifestDigest [32]byte) string {
	return domainDigest("codex-proxy-settings-restore-v1", settingsPath, hex.EncodeToString(manifestDigest[:]))
}

type txnNames struct{ json, next, temp, quarantine string }

func restoreNames(settingsPath, r string) txnNames {
	base := restorePrefix(settingsPath) + r
	return txnNames{base + ".json", base + ".json.next", base + ".temp", base + ".quarantine"}
}

// ---------------------------------------------------------------------------
// Canonical paths and directory descriptors.

// splitCanonical accepts only an already-canonical absolute path: no empty,
// ".", or ".." component, no NUL, no trailing slash, and a nonempty leaf.
func splitCanonical(path string) (parent, leaf string, err error) {
	if len(path) < 2 || len(path) > maxPathBytes || path[0] != '/' || strings.IndexByte(path, 0) >= 0 {
		return "", "", ErrUnsafePathOrManifest
	}
	parts := strings.Split(path[1:], "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return "", "", ErrUnsafePathOrManifest
		}
	}
	leaf = parts[len(parts)-1]
	parent = "/" + strings.Join(parts[:len(parts)-1], "/")
	return parent, leaf, nil
}

// leafRef is a possibly absent leaf under a parent opened component by
// component without following any symlink.
type leafRef struct {
	path, parentPath, leaf string
	dir                    int
	dirStat                unix.Stat_t
}

func openLeaf(path string) (*leafRef, error) {
	parent, leaf, err := splitCanonical(path)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrUnsafePathOrManifest
	}
	if parent != "/" {
		for _, part := range strings.Split(parent[1:], "/") {
			next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			_ = unix.Close(fd)
			if err != nil {
				return nil, ErrUnsafePathOrManifest
			}
			fd = next
		}
	}
	ref := &leafRef{path: path, parentPath: parent, leaf: leaf, dir: fd}
	if unix.Fstat(fd, &ref.dirStat) != nil {
		_ = unix.Close(fd)
		return nil, ErrUnsafePathOrManifest
	}
	return ref, nil
}

func (r *leafRef) close() {
	if r != nil && r.dir >= 0 {
		_ = unix.Close(r.dir)
		r.dir = -1
	}
}

func listDir(dir int) ([]string, error) {
	fd, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrIOOrFsyncFailure
	}
	f := os.NewFile(uintptr(fd), "dir")
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, ErrIOOrFsyncFailure
	}
	return names, nil
}

func lstatAt(dir int, name string) (unix.Stat_t, bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return st, false, nil
	}
	if err != nil {
		return st, false, ErrUnsafePathOrManifest
	}
	return st, true, nil
}

func isReg(st *unix.Stat_t) bool  { return uint32(st.Mode)&unix.S_IFMT == unix.S_IFREG }
func isDir(st *unix.Stat_t) bool  { return uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR }
func perm(st *unix.Stat_t) uint32 { return uint32(st.Mode) & 0o7777 }

// ---------------------------------------------------------------------------
// Stable locks.

type heldLock struct{ fd int }

func acquireLock(dir int, name string) (*heldLock, error) {
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	for attempt := 0; attempt < 2; attempt++ {
		created := true
		fd, err := unix.Openat(dir, name, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
		if errors.Is(err, unix.EEXIST) {
			created = false
			fd, err = unix.Openat(dir, name, flags, 0)
		}
		if err != nil {
			return nil, ErrUnsafePathOrManifest
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || !isReg(&st) || int(st.Uid) != os.Geteuid() || uint64(st.Nlink) != 1 {
			_ = unix.Close(fd)
			return nil, ErrUnsafePathOrManifest
		}
		switch mode := perm(&st); {
		case mode == 0o600:
		case created && st.Size == 0 && mode&0o7177 == 0:
			if unix.Fchmod(fd, 0o600) != nil {
				_ = unix.Close(fd)
				return nil, ErrUnsafePathOrManifest
			}
		default:
			_ = unix.Close(fd)
			return nil, ErrUnsafePathOrManifest
		}
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = unix.Close(fd)
			if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
				return nil, ErrMaintenanceBusy
			}
			return nil, ErrUnsafePathOrManifest
		}
		named, ok, err := lstatAt(dir, name)
		if err == nil && ok && named.Dev == st.Dev && named.Ino == st.Ino {
			return &heldLock{fd: fd}, nil
		}
		_ = unix.Close(fd)
	}
	return nil, ErrUnsafePathOrManifest
}

func (l *heldLock) release() {
	if l != nil && l.fd >= 0 {
		_ = unix.Flock(l.fd, unix.LOCK_UN)
		_ = unix.Close(l.fd)
		l.fd = -1
	}
}

// ---------------------------------------------------------------------------
// Identities.

type identity struct {
	exists   bool
	device   uint64
	inode    uint64
	uid, gid uint32
	mode     uint32
	size     int64
	sha      [32]byte
	preimage bool
}

// same compares every recorded field except the preimage reference.
func (a identity) same(b identity) bool {
	if a.exists != b.exists {
		return false
	}
	return !a.exists || (a.device == b.device && a.inode == b.inode && a.sameContent(b))
}

// sameContent compares owner, mode, size, and digest, not the inode.
func (a identity) sameContent(b identity) bool {
	if a.exists != b.exists {
		return false
	}
	return !a.exists || (a.uid == b.uid && a.gid == b.gid && a.mode == b.mode && a.size == b.size && a.sha == b.sha)
}

func (a identity) withPreimage(on bool) identity {
	a.preimage = on && a.exists
	return a
}

// readLeaf reads a no-follow, link-count-one regular file of at most limit
// bytes. An absent leaf is a zero identity. The returned bytes are nil unless
// keep is set; callers zero kept bytes after use.
func readLeaf(dir int, name string, limit int64, keep bool) (identity, []byte, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return identity{}, nil, nil
	}
	if err != nil {
		return identity{}, nil, ErrUnsafePathOrManifest
	}
	defer unix.Close(fd)
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil {
		return identity{}, nil, ErrIOOrFsyncFailure
	}
	if !isReg(&before) || uint64(before.Nlink) != 1 || perm(&before)&^0o777 != 0 || before.Size < 0 || before.Size > limit {
		return identity{}, nil, ErrUnsafePathOrManifest
	}
	data := make([]byte, before.Size+1)
	n := 0
	for n < len(data) {
		m, err := unix.Read(fd, data[n:])
		if err != nil {
			clear(data)
			return identity{}, nil, ErrIOOrFsyncFailure
		}
		if m == 0 {
			break
		}
		n += m
	}
	var after unix.Stat_t
	if int64(n) != before.Size || unix.Fstat(fd, &after) != nil || after.Size != before.Size ||
		after.Mtim != before.Mtim || after.Ctim != before.Ctim || after.Ino != before.Ino {
		clear(data)
		return identity{}, nil, ErrSettingsChanged
	}
	data = data[:n]
	id := identity{exists: true, device: uint64(before.Dev), inode: uint64(before.Ino), uid: before.Uid, gid: before.Gid,
		mode: perm(&before), size: before.Size, sha: sha256.Sum256(data)}
	if !keep {
		clear(data)
		data = nil
	}
	return id, data, nil
}

// ---------------------------------------------------------------------------
// Canonical manifests.

func appendIdentity(b []byte, id identity) []byte {
	if !id.exists {
		return append(b, `{"exists":false,"device":null,"inode":null,"uid":null,"gid":null,"mode":null,"size":null,"sha256":null,"preimage":null}`...)
	}
	b = append(b, `{"exists":true,"device":`...)
	b = strconv.AppendUint(b, id.device, 10)
	b = append(b, `,"inode":`...)
	b = strconv.AppendUint(b, id.inode, 10)
	b = append(b, `,"uid":`...)
	b = strconv.AppendUint(b, uint64(id.uid), 10)
	b = append(b, `,"gid":`...)
	b = strconv.AppendUint(b, uint64(id.gid), 10)
	b = append(b, `,"mode":`...)
	b = strconv.AppendUint(b, uint64(id.mode), 10)
	b = append(b, `,"size":`...)
	b = strconv.AppendInt(b, id.size, 10)
	b = append(b, `,"sha256":"`...)
	b = hex.AppendEncode(b, id.sha[:])
	if id.preimage {
		return append(b, `","preimage":"`+preimageName+`"}`...)
	}
	return append(b, `","preimage":null}`...)
}

func appendString(b []byte, key, value string) []byte {
	return append(append(append(b, `"`+key+`":"`...), value...), '"')
}

type identityWire struct {
	Exists   *bool   `json:"exists"`
	Device   *uint64 `json:"device"`
	Inode    *uint64 `json:"inode"`
	UID      *uint32 `json:"uid"`
	GID      *uint32 `json:"gid"`
	Mode     *uint32 `json:"mode"`
	Size     *int64  `json:"size"`
	SHA256   *string `json:"sha256"`
	Preimage *string `json:"preimage"`
}

func decodeIdentity(raw json.RawMessage) (identity, error) {
	var w identityWire
	if json.Unmarshal(raw, &w) != nil || w.Exists == nil {
		return identity{}, ErrUnsafePathOrManifest
	}
	if !*w.Exists {
		if w.Device != nil || w.Inode != nil || w.UID != nil || w.GID != nil || w.Mode != nil || w.Size != nil || w.SHA256 != nil || w.Preimage != nil {
			return identity{}, ErrUnsafePathOrManifest
		}
		return identity{}, nil
	}
	if w.Device == nil || w.Inode == nil || w.UID == nil || w.GID == nil || w.Mode == nil || w.Size == nil || w.SHA256 == nil ||
		*w.Mode > 0o777 || *w.Size < 0 || *w.Size > maxSettingsBytes || len(*w.SHA256) != 64 {
		return identity{}, ErrUnsafePathOrManifest
	}
	id := identity{exists: true, device: *w.Device, inode: *w.Inode, uid: *w.UID, gid: *w.GID, mode: *w.Mode, size: *w.Size}
	if n, err := hex.Decode(id.sha[:], []byte(*w.SHA256)); err != nil || n != 32 {
		return identity{}, ErrUnsafePathOrManifest
	}
	if w.Preimage != nil {
		if *w.Preimage != preimageName {
			return identity{}, ErrUnsafePathOrManifest
		}
		id.preimage = true
	}
	return id, nil
}

func encodePath(path string) string { return base64.RawURLEncoding.EncodeToString([]byte(path)) }

func decodePath(value *string) (string, error) {
	if value == nil {
		return "", ErrUnsafePathOrManifest
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(*value)
	if err != nil {
		return "", ErrUnsafePathOrManifest
	}
	if _, _, err := splitCanonical(string(raw)); err != nil {
		return "", err
	}
	return string(raw), nil
}

// backupManifest is backup.json v1.
type backupManifest struct {
	state        string
	settingsPath string
	prior        identity
	sealed       *identity
}

func (m backupManifest) encode() ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	b := []byte(`{"schema":"` + backupSchema + `","version":1,`)
	b = appendString(b, "state", m.state)
	b = append(b, ',')
	b = appendString(b, "settings_path_b64", encodePath(m.settingsPath))
	b = append(b, `,"prior":`...)
	b = appendIdentity(b, m.prior)
	b = append(b, `,"sealed_current":`...)
	if m.sealed == nil {
		b = append(b, "null"...)
	} else {
		b = appendIdentity(b, *m.sealed)
	}
	return append(b, "}\n"...), nil
}

func (m backupManifest) validate() error {
	if _, _, err := splitCanonical(m.settingsPath); err != nil {
		return err
	}
	if m.prior.preimage != m.prior.exists {
		return ErrUnsafePathOrManifest
	}
	switch m.state {
	case stateCaptured:
		if m.sealed != nil {
			return ErrUnsafePathOrManifest
		}
	case stateSealed:
		if m.sealed == nil || m.sealed.preimage {
			return ErrUnsafePathOrManifest
		}
	default:
		return ErrUnsafePathOrManifest
	}
	return nil
}

type backupWire struct {
	Schema        *string         `json:"schema"`
	Version       *int            `json:"version"`
	State         *string         `json:"state"`
	SettingsPath  *string         `json:"settings_path_b64"`
	Prior         json.RawMessage `json:"prior"`
	SealedCurrent json.RawMessage `json:"sealed_current"`
}

func decodeBackupManifest(data []byte) (backupManifest, error) {
	var w backupWire
	if len(data) == 0 || len(data) > maxManifestBytes || json.Unmarshal(data, &w) != nil ||
		w.Schema == nil || *w.Schema != backupSchema || w.Version == nil || *w.Version != 1 || w.State == nil ||
		w.Prior == nil || w.SealedCurrent == nil {
		return backupManifest{}, ErrUnsafePathOrManifest
	}
	var m backupManifest
	var err error
	m.state = *w.State
	if m.settingsPath, err = decodePath(w.SettingsPath); err != nil {
		return backupManifest{}, ErrUnsafePathOrManifest
	}
	if m.prior, err = decodeIdentity(w.Prior); err != nil {
		return backupManifest{}, err
	}
	if string(w.SealedCurrent) != "null" {
		sealed, err := decodeIdentity(w.SealedCurrent)
		if err != nil {
			return backupManifest{}, err
		}
		m.sealed = &sealed
	}
	again, err := m.encode()
	if err != nil || !bytes.Equal(again, data) {
		return backupManifest{}, ErrUnsafePathOrManifest
	}
	return m, nil
}

// recoveryManifest is the restore transaction's durable intent.
type recoveryManifest struct {
	phase        string
	backupPath   string
	backupDigest [32]byte
	settingsPath string
	prior        identity
	sealed       identity
	temp         *identity
	quarantine   *identity
}

func (m recoveryManifest) validate() error {
	if _, _, err := splitCanonical(m.backupPath); err != nil {
		return err
	}
	if _, _, err := splitCanonical(m.settingsPath); err != nil {
		return err
	}
	if m.prior.preimage != m.prior.exists || m.sealed.preimage {
		return ErrUnsafePathOrManifest
	}
	for _, id := range []*identity{m.temp, m.quarantine} {
		if id != nil && (!id.exists || id.preimage) {
			return ErrUnsafePathOrManifest
		}
	}
	if m.temp != nil && !m.temp.sameContent(m.prior) {
		return ErrUnsafePathOrManifest
	}
	if m.quarantine != nil && !m.quarantine.same(m.sealed) {
		return ErrUnsafePathOrManifest
	}
	t, q := m.temp != nil, m.quarantine != nil
	pp, pa, ap := m.prior.exists && m.sealed.exists, m.prior.exists && !m.sealed.exists, !m.prior.exists && m.sealed.exists
	legal := false
	switch m.phase {
	case phaseIntent:
		legal = (pp || pa || ap) && !t && !q
	case phasePrepared:
		legal = (pp || pa) && t && !q
	case phaseQuarantined:
		legal = (pp && t && q) || (ap && !t && q)
	case phasePublished:
		legal = (pp && t && q) || (pa && t && !q)
	}
	if !legal {
		return ErrUnsafePathOrManifest
	}
	return nil
}

func (m recoveryManifest) encode() ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	b := []byte(`{"schema":"` + recoverySchema + `","version":1,`)
	b = appendString(b, "phase", m.phase)
	b = append(b, ',')
	b = appendString(b, "backup_path_b64", encodePath(m.backupPath))
	b = append(b, ',')
	b = appendString(b, "backup_manifest_sha256", hex.EncodeToString(m.backupDigest[:]))
	b = append(b, ',')
	b = appendString(b, "settings_path_b64", encodePath(m.settingsPath))
	b = append(b, `,"prior":`...)
	b = appendIdentity(b, m.prior)
	b = append(b, `,"sealed_current":`...)
	b = appendIdentity(b, m.sealed)
	for _, field := range []struct {
		key string
		id  *identity
	}{{"temp", m.temp}, {"quarantine", m.quarantine}} {
		b = append(b, `,"`+field.key+`":`...)
		if field.id == nil {
			b = append(b, "null"...)
		} else {
			b = appendIdentity(b, *field.id)
		}
	}
	return append(b, "}\n"...), nil
}

type recoveryWire struct {
	Schema       *string         `json:"schema"`
	Version      *int            `json:"version"`
	Phase        *string         `json:"phase"`
	BackupPath   *string         `json:"backup_path_b64"`
	BackupDigest *string         `json:"backup_manifest_sha256"`
	SettingsPath *string         `json:"settings_path_b64"`
	Prior        json.RawMessage `json:"prior"`
	Sealed       json.RawMessage `json:"sealed_current"`
	Temp         json.RawMessage `json:"temp"`
	Quarantine   json.RawMessage `json:"quarantine"`
}

func decodeRecoveryManifest(data []byte) (recoveryManifest, error) {
	var w recoveryWire
	if len(data) == 0 || len(data) > maxManifestBytes || json.Unmarshal(data, &w) != nil ||
		w.Schema == nil || *w.Schema != recoverySchema || w.Version == nil || *w.Version != 1 || w.Phase == nil ||
		w.BackupDigest == nil || len(*w.BackupDigest) != 64 || w.Prior == nil || w.Sealed == nil || w.Temp == nil || w.Quarantine == nil {
		return recoveryManifest{}, ErrUnsafePathOrManifest
	}
	m := recoveryManifest{phase: *w.Phase}
	var err error
	if m.backupPath, err = decodePath(w.BackupPath); err != nil {
		return recoveryManifest{}, ErrUnsafePathOrManifest
	}
	if m.settingsPath, err = decodePath(w.SettingsPath); err != nil {
		return recoveryManifest{}, ErrUnsafePathOrManifest
	}
	if n, err := hex.Decode(m.backupDigest[:], []byte(*w.BackupDigest)); err != nil || n != 32 {
		return recoveryManifest{}, ErrUnsafePathOrManifest
	}
	if m.prior, err = decodeIdentity(w.Prior); err != nil {
		return recoveryManifest{}, err
	}
	if m.sealed, err = decodeIdentity(w.Sealed); err != nil {
		return recoveryManifest{}, err
	}
	for _, field := range []struct {
		raw json.RawMessage
		dst **identity
	}{{w.Temp, &m.temp}, {w.Quarantine, &m.quarantine}} {
		if string(field.raw) == "null" {
			continue
		}
		id, err := decodeIdentity(field.raw)
		if err != nil {
			return recoveryManifest{}, err
		}
		*field.dst = &id
	}
	again, err := m.encode()
	if err != nil || !bytes.Equal(again, data) {
		return recoveryManifest{}, ErrUnsafePathOrManifest
	}
	return m, nil
}

// ---------------------------------------------------------------------------
// Sessions, boundaries, and durable writes.

type session struct {
	ctx  context.Context
	env  Env
	self int
}

func newSession(ctx context.Context, env Env) *session {
	if ctx == nil {
		ctx = context.Background()
	}
	return &session{ctx: ctx, env: env, self: os.Getpid()}
}

// boundary is every crash/fault point: cancellation is observed here, and the
// test hook may abort exactly here.
func (s *session) boundary(point string) error {
	if s.ctx.Err() != nil {
		return ErrCanceled
	}
	if s.env.Fault != nil {
		if err := s.env.Fault(point); err != nil {
			return err
		}
	}
	return nil
}

// offline runs the process inspector and the bounded lsof check over the
// settings parent and, when present, the settings file. Only this process's
// own records for the parent directory are ignored.
func (s *session) offline(set *leafRef) error {
	if err := s.boundary("offline"); err != nil {
		return err
	}
	if s.env.Inspector == nil {
		return ErrPreflightUnavailable
	}
	switch err := s.env.Inspector.Inspect(s.ctx); {
	case err == nil:
	case errors.Is(err, ErrSettingsWriterActive):
		return ErrSettingsWriterActive
	default:
		return ErrPreflightUnavailable
	}
	paths := []string{set.parentPath}
	st, ok, err := lstatAt(set.dir, set.leaf)
	if err != nil {
		return err
	}
	if ok {
		if !isReg(&st) {
			return ErrUnsafePathOrManifest
		}
		paths = append(paths, set.path)
	}
	own := func(h LsofHandle) bool { return h.PID == s.self && h.Path == set.parentPath }
	switch OpenHandlePreflight(s.ctx, s.env.Lsof, paths, own) {
	case LsofClear:
		return nil
	case LsofBusy:
		return ErrSettingsWriterActive
	default:
		return ErrPreflightUnavailable
	}
}

func fsyncDir(fd int) error {
	if unix.Fsync(fd) != nil {
		return ErrIOOrFsyncFailure
	}
	return nil
}

// writeNew creates name exclusively (0600, no-follow), writes data with a
// partial-write boundary, fsyncs, applies post, fsyncs again, and closes.
func (s *session) writeNew(dir int, name string, data []byte, label string, post func(fd int) error) error {
	if err := s.boundary(label + ".open"); err != nil {
		return err
	}
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(fd)
	if unix.Fchmod(fd, 0o600) != nil {
		return ErrIOOrFsyncFailure
	}
	half := len(data) / 2
	if err := writeAll(fd, data[:half]); err != nil {
		return err
	}
	if err := s.boundary(label + ".write"); err != nil {
		return err
	}
	if err := writeAll(fd, data[half:]); err != nil {
		return err
	}
	if err := s.boundary(label + ".fsync"); err != nil {
		return err
	}
	if unix.Fsync(fd) != nil {
		return ErrIOOrFsyncFailure
	}
	if post != nil {
		if err := post(fd); err != nil {
			return err
		}
		if unix.Fsync(fd) != nil {
			return ErrIOOrFsyncFailure
		}
	}
	return nil
}

func writeAll(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if err != nil || n <= 0 {
			return ErrIOOrFsyncFailure
		}
		data = data[n:]
	}
	return nil
}

// trustedScratchFile verifies a closed-name scratch file by metadata alone:
// current uid, an allowed mode, regular, link count one, and the parent's
// device. Its bytes are never parsed.
func trustedScratchFile(dir int, dirStat *unix.Stat_t, name string, modes ...uint32) (bool, error) {
	st, ok, err := lstatAt(dir, name)
	if err != nil || !ok {
		return false, err
	}
	if !isReg(&st) || int(st.Uid) != os.Geteuid() || uint64(st.Nlink) != 1 || st.Dev != dirStat.Dev {
		return false, ErrRecoveryBlocked
	}
	for _, mode := range modes {
		if perm(&st) == mode {
			return true, nil
		}
	}
	return false, ErrRecoveryBlocked
}

func (s *session) unlink(dir int, name, label string) error {
	if err := s.boundary(label + ".unlink"); err != nil {
		return err
	}
	if err := unix.Unlinkat(dir, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return ErrIOOrFsyncFailure
	}
	return nil
}

func (s *session) syncDir(dir int, label string) error {
	if err := s.boundary(label + ".dirsync"); err != nil {
		return err
	}
	return fsyncDir(dir)
}

// ---------------------------------------------------------------------------
// Protected backup directory.

type backupDir struct {
	ref      *leafRef
	fd       int
	manifest backupManifest
	raw      []byte
	digest   [32]byte
}

func (b *backupDir) close() {
	if b != nil && b.fd >= 0 {
		_ = unix.Close(b.fd)
		b.fd = -1
	}
}

// openBackupDir validates the exact persistent layout: one 0700 directory
// with 0600 backup.json and, only for a present prior, 0600 preimage.bin.
// allowSealTemp tolerates (never parses) a leftover seal temp.
func openBackupDir(ref *leafRef, allowSealTemp bool) (*backupDir, error) {
	fd, err := unix.Openat(ref.dir, ref.leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrUnsafePathOrManifest
	}
	b := &backupDir{ref: ref, fd: fd}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !isDir(&st) || int(st.Uid) != os.Geteuid() || perm(&st) != 0o700 {
		b.close()
		return nil, ErrUnsafePathOrManifest
	}
	names, err := listDir(fd)
	if err != nil {
		b.close()
		return nil, err
	}
	seen := map[string]bool{}
	for _, name := range names {
		switch name {
		case manifestName, preimageName:
		case sealTempName:
			if !allowSealTemp {
				b.close()
				return nil, ErrUnsafePathOrManifest
			}
		default:
			b.close()
			return nil, ErrUnsafePathOrManifest
		}
		seen[name] = true
	}
	for _, name := range []string{manifestName, preimageName} {
		if !seen[name] {
			continue
		}
		fst, _, err := lstatAt(fd, name)
		if err != nil || !isReg(&fst) || perm(&fst) != 0o600 || int(fst.Uid) != os.Geteuid() || uint64(fst.Nlink) != 1 {
			b.close()
			return nil, ErrUnsafePathOrManifest
		}
	}
	id, raw, err := readLeaf(fd, manifestName, maxManifestBytes, true)
	if err != nil || !id.exists {
		b.close()
		return nil, ErrUnsafePathOrManifest
	}
	if b.manifest, err = decodeBackupManifest(raw); err != nil {
		b.close()
		return nil, err
	}
	b.raw, b.digest = raw, id.sha
	if seen[preimageName] != b.manifest.prior.exists {
		b.close()
		return nil, ErrUnsafePathOrManifest
	}
	if b.manifest.prior.exists {
		pid, _, err := readLeaf(fd, preimageName, maxSettingsBytes, false)
		if err != nil || pid.size != b.manifest.prior.size || pid.sha != b.manifest.prior.sha {
			b.close()
			return nil, ErrUnsafePathOrManifest
		}
	}
	return b, nil
}

// preimage returns the verified prior bytes; the caller zeroes them.
func (b *backupDir) preimage() ([]byte, error) {
	if !b.manifest.prior.exists {
		return nil, nil
	}
	id, data, err := readLeaf(b.fd, preimageName, maxSettingsBytes, true)
	if err != nil || id.size != b.manifest.prior.size || id.sha != b.manifest.prior.sha {
		clear(data)
		return nil, ErrUnsafePathOrManifest
	}
	return data, nil
}

// removeTrustedStage removes a partial capture stage by metadata only.
func (s *session) removeTrustedStage(parent *leafRef, name string) error {
	fd, err := unix.Openat(parent.dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrUnsafePathOrManifest
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !isDir(&st) || int(st.Uid) != os.Geteuid() || perm(&st) != 0o700 || st.Dev != parent.dirStat.Dev {
		return ErrUnsafePathOrManifest
	}
	names, err := listDir(fd)
	if err != nil {
		return err
	}
	for _, child := range names {
		if child != manifestName && child != preimageName {
			return ErrUnsafePathOrManifest
		}
		if ok, err := trustedScratchFile(fd, &st, child, 0o600); !ok || err != nil {
			return ErrUnsafePathOrManifest
		}
	}
	for _, child := range names {
		if err := s.unlink(fd, child, "stage.child"); err != nil {
			return err
		}
	}
	if err := s.syncDir(fd, "stage.child"); err != nil {
		return err
	}
	if err := s.boundary("stage.rmdir"); err != nil {
		return err
	}
	if unix.Unlinkat(parent.dir, name, unix.AT_REMOVEDIR) != nil {
		return ErrIOOrFsyncFailure
	}
	return s.syncDir(parent.dir, "stage.parent")
}

// ---------------------------------------------------------------------------
// Operations.

type settingsHold struct {
	set  *leafRef
	lock *heldLock
}

func (h *settingsHold) close() {
	h.lock.release()
	h.set.close()
}

// holdSettings opens the settings parent and acquires the stable path lock,
// then recovers any prior same-path restore transaction. It returns the
// recovered transaction's backup path and digest when one was finished.
func (s *session) holdSettings(settingsPath string) (*settingsHold, *recoveryManifest, error) {
	set, err := openLeaf(settingsPath)
	if err != nil {
		return nil, nil, err
	}
	lock, err := acquireLock(set.dir, PathLockName(settingsPath))
	if err != nil {
		set.close()
		return nil, nil, err
	}
	h := &settingsHold{set: set, lock: lock}
	recovered, err := s.recoverPending(set)
	if err != nil {
		h.close()
		return nil, nil, err
	}
	return h, recovered, nil
}

type backupHold struct {
	ref  *leafRef
	lock *heldLock
}

func (h *backupHold) close() {
	h.lock.release()
	h.ref.close()
}

func holdBackup(backupPath string) (*backupHold, error) {
	ref, err := openLeaf(backupPath)
	if err != nil {
		return nil, err
	}
	lock, err := acquireLock(ref.dir, BackupLockName(backupPath))
	if err != nil {
		ref.close()
		return nil, err
	}
	return &backupHold{ref: ref, lock: lock}, nil
}

// Capture records the exact prior settings identity and bytes in a new
// protected backup directory.
func Capture(ctx context.Context, env Env, settingsPath, backupPath string) error {
	s := newSession(ctx, env)
	hold, _, err := s.holdSettings(settingsPath)
	if err != nil {
		return err
	}
	defer hold.close()
	set := hold.set
	if err := s.offline(set); err != nil {
		return err
	}
	bh, err := holdBackup(backupPath)
	if err != nil {
		return err
	}
	defer bh.close()
	bk := bh.ref
	current, data, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, true)
	defer clear(data)
	if err != nil {
		return err
	}
	stage := CaptureStageName(backupPath)
	if _, present, err := lstatAt(bk.dir, bk.leaf); err != nil {
		return err
	} else if present {
		existing, err := openBackupDir(bk, false)
		if err != nil {
			return err
		}
		m := existing.manifest
		existing.close()
		if m.state != stateCaptured || m.settingsPath != settingsPath || !m.prior.same(current) {
			return ErrUnsafePathOrManifest
		}
		if _, stale, err := lstatAt(bk.dir, stage); err != nil || stale {
			return ErrUnsafePathOrManifest
		}
		return s.offline(set)
	}
	if _, stale, err := lstatAt(bk.dir, stage); err != nil {
		return err
	} else if stale {
		if err := s.removeTrustedStage(bk, stage); err != nil {
			return err
		}
	}
	manifest, err := backupManifest{state: stateCaptured, settingsPath: settingsPath, prior: current.withPreimage(true)}.encode()
	if err != nil {
		return err
	}
	if err := s.boundary("capture.stage.mkdir"); err != nil {
		return err
	}
	if unix.Mkdirat(bk.dir, stage, 0o700) != nil {
		return ErrIOOrFsyncFailure
	}
	stageFD, err := unix.Openat(bk.dir, stage, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(stageFD)
	if unix.Fchmod(stageFD, 0o700) != nil {
		return ErrIOOrFsyncFailure
	}
	if current.exists {
		if err := s.writeNew(stageFD, preimageName, data, "capture.preimage", nil); err != nil {
			return err
		}
	}
	if err := s.writeNew(stageFD, manifestName, manifest, "capture.manifest", nil); err != nil {
		return err
	}
	if err := s.syncDir(stageFD, "capture.stage"); err != nil {
		return err
	}
	if again, _, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, false); err != nil || !again.same(current) {
		if err := s.removeTrustedStage(bk, stage); err != nil {
			return err
		}
		return ErrSettingsChanged
	}
	if err := s.offline(set); err != nil {
		return err
	}
	if err := s.boundary("capture.publish.rename"); err != nil {
		return err
	}
	if err := renameNoReplace(bk.dir, stage, bk.dir, bk.leaf); err != nil {
		return err
	}
	if err := s.syncDir(bk.dir, "capture.publish"); err != nil {
		return err
	}
	return s.offline(set)
}

// AbandonCapture removes only a verified partial capture stage for the
// output path; it never touches a published backup or settings.
func AbandonCapture(ctx context.Context, env Env, backupPath string) error {
	s := newSession(ctx, env)
	bh, err := holdBackup(backupPath)
	if err != nil {
		return err
	}
	defer bh.close()
	stage := CaptureStageName(backupPath)
	if _, present, err := lstatAt(bh.ref.dir, stage); err != nil || !present {
		return err
	}
	return s.removeTrustedStage(bh.ref, stage)
}

// Verify accepts only a canonical sealed backup with the exact layout.
func Verify(ctx context.Context, env Env, backupPath string) error {
	s := newSession(ctx, env)
	if err := s.boundary("verify"); err != nil {
		return err
	}
	bh, err := holdBackup(backupPath)
	if err != nil {
		return err
	}
	defer bh.close()
	b, err := openBackupDir(bh.ref, false)
	if err != nil {
		return err
	}
	defer b.close()
	if b.manifest.state != stateSealed {
		return ErrBackupNotSealed
	}
	return nil
}

// SealCurrent records the current post-edit settings identity as the
// restore compare-and-swap expectation.
func SealCurrent(ctx context.Context, env Env, settingsPath, backupPath string) error {
	s := newSession(ctx, env)
	hold, _, err := s.holdSettings(settingsPath)
	if err != nil {
		return err
	}
	defer hold.close()
	set := hold.set
	if err := s.offline(set); err != nil {
		return err
	}
	bh, err := holdBackup(backupPath)
	if err != nil {
		return err
	}
	defer bh.close()
	b, err := openBackupDir(bh.ref, true)
	if err != nil {
		return err
	}
	defer b.close()
	if b.manifest.settingsPath != settingsPath {
		return ErrUnsafePathOrManifest
	}
	var dirStat unix.Stat_t
	if unix.Fstat(b.fd, &dirStat) != nil {
		return ErrIOOrFsyncFailure
	}
	if ok, err := trustedScratchFile(b.fd, &dirStat, sealTempName, 0o600); err != nil {
		return ErrUnsafePathOrManifest
	} else if ok {
		if err := s.unlink(b.fd, sealTempName, "seal.scratch"); err != nil {
			return err
		}
		if err := s.syncDir(b.fd, "seal.scratch"); err != nil {
			return err
		}
	}
	current, _, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, false)
	if err != nil {
		return err
	}
	if b.manifest.state == stateSealed {
		if !b.manifest.sealed.same(current) {
			return ErrSettingsChanged
		}
		return s.offline(set)
	}
	sealed := current.withPreimage(false)
	next := b.manifest
	next.state, next.sealed = stateSealed, &sealed
	encoded, err := next.encode()
	if err != nil {
		return err
	}
	if err := s.writeNew(b.fd, sealTempName, encoded, "seal.temp", nil); err != nil {
		return err
	}
	if _, written, err := readLeaf(b.fd, sealTempName, maxManifestBytes, true); err != nil || !bytes.Equal(written, encoded) {
		return ErrIOOrFsyncFailure
	}
	if again, _, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, false); err != nil || !again.same(current) {
		if err := s.unlink(b.fd, sealTempName, "seal.abort"); err != nil {
			return err
		}
		_ = s.syncDir(b.fd, "seal.abort")
		return ErrSettingsChanged
	}
	if err := s.boundary("seal.rename"); err != nil {
		return err
	}
	if unix.Renameat(b.fd, sealTempName, b.fd, manifestName) != nil {
		return ErrIOOrFsyncFailure
	}
	if err := s.syncDir(b.fd, "seal"); err != nil {
		return err
	}
	return s.offline(set)
}

// Restore reinstates the exact captured prior bytes or prior absence using
// the sealed identity as its compare-and-swap expectation.
func Restore(ctx context.Context, env Env, backupPath, settingsPath string) error {
	s := newSession(ctx, env)
	hold, recovered, err := s.holdSettings(settingsPath)
	if err != nil {
		return err
	}
	defer hold.close()
	set := hold.set
	bh, err := holdBackup(backupPath)
	if err != nil {
		return err
	}
	defer bh.close()
	b, err := openBackupDir(bh.ref, false)
	if err != nil {
		return err
	}
	defer b.close()
	if b.manifest.state != stateSealed {
		return ErrBackupNotSealed
	}
	if b.manifest.settingsPath != settingsPath {
		return ErrUnsafePathOrManifest
	}
	if recovered != nil && recovered.backupPath == backupPath && recovered.backupDigest == b.digest {
		return s.offline(set)
	}
	if err := s.offline(set); err != nil {
		return err
	}
	current, _, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, false)
	if err != nil {
		return err
	}
	prior, sealed := b.manifest.prior, *b.manifest.sealed
	if !current.same(sealed) {
		if current.sameContent(prior) {
			return s.offline(set)
		}
		return ErrSettingsChanged
	}
	if !prior.exists && !sealed.exists {
		return s.offline(set)
	}
	t := &txn{s: s, set: set, backup: b,
		m:     recoveryManifest{phase: phaseIntent, backupPath: backupPath, backupDigest: b.digest, settingsPath: settingsPath, prior: prior, sealed: sealed},
		names: restoreNames(settingsPath, restoreDigest(settingsPath, b.digest))}
	if err := t.advance(t.m, true); err != nil {
		return err
	}
	return t.rollForward()
}

// ---------------------------------------------------------------------------
// Restore transactions and recovery.

type txn struct {
	s      *session
	set    *leafRef
	m      recoveryManifest
	names  txnNames
	backup *backupDir
	bref   *leafRef // the recorded backup, already locked by the caller
}

type observed struct{ settings, temp, quarantine identity }

func (t *txn) observe() (observed, error) {
	var o observed
	var err error
	if o.settings, _, err = readLeaf(t.set.dir, t.set.leaf, maxSettingsBytes, false); err != nil {
		return o, ErrRecoveryBlocked
	}
	if o.temp, _, err = readLeaf(t.set.dir, t.names.temp, maxSettingsBytes, false); err != nil {
		return o, ErrRecoveryBlocked
	}
	if o.quarantine, _, err = readLeaf(t.set.dir, t.names.quarantine, maxSettingsBytes, false); err != nil {
		return o, ErrRecoveryBlocked
	}
	return o, nil
}

// advance durably writes next as .json.next, renames it over .json, and
// fsyncs the parent.
func (t *txn) advance(next recoveryManifest, first bool) error {
	encoded, err := next.encode()
	if err != nil {
		return err
	}
	label := "recovery." + next.phase
	if err := t.s.writeNew(t.set.dir, t.names.next, encoded, label+".next", nil); err != nil {
		return err
	}
	if err := t.s.syncDir(t.set.dir, label+".next"); err != nil {
		return err
	}
	if err := t.s.boundary(label + ".rename"); err != nil {
		return err
	}
	if first {
		if err := renameNoReplace(t.set.dir, t.names.next, t.set.dir, t.names.json); err != nil {
			return err
		}
	} else if unix.Renameat(t.set.dir, t.names.next, t.set.dir, t.names.json) != nil {
		return ErrIOOrFsyncFailure
	}
	if err := t.s.syncDir(t.set.dir, label); err != nil {
		return err
	}
	t.m = next
	return nil
}

func (t *txn) with(phase string, temp, quarantine *identity) recoveryManifest {
	next := t.m
	next.phase, next.temp, next.quarantine = phase, temp, quarantine
	return next
}

// casMutation reruns the offline-writer check and revalidates the expected
// settings identity immediately before a settings rename.
func (t *txn) casMutation(expected identity) error {
	if err := t.s.offline(t.set); err != nil {
		return err
	}
	current, _, err := readLeaf(t.set.dir, t.set.leaf, maxSettingsBytes, false)
	if err != nil {
		return err
	}
	if !current.same(expected) {
		return ErrSettingsChanged
	}
	return nil
}

func (t *txn) loadBackup() error {
	if t.backup != nil {
		return nil
	}
	if t.bref == nil {
		return ErrRecoveryBlocked
	}
	b, err := openBackupDir(t.bref, false)
	if err != nil {
		return ErrRecoveryBlocked
	}
	m := b.manifest
	if b.digest != t.m.backupDigest || m.state != stateSealed || m.settingsPath != t.m.settingsPath ||
		!m.prior.same(t.m.prior) || !m.sealed.same(t.m.sealed) {
		b.close()
		return ErrRecoveryBlocked
	}
	t.backup = b
	return nil
}

func (t *txn) buildTemp() (identity, error) {
	if err := t.loadBackup(); err != nil {
		return identity{}, err
	}
	data, err := t.backup.preimage()
	defer clear(data)
	if err != nil {
		return identity{}, ErrRecoveryBlocked
	}
	prior := t.m.prior
	post := func(fd int) error {
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			return ErrIOOrFsyncFailure
		}
		if st.Uid != prior.uid || st.Gid != prior.gid {
			if unix.Fchown(fd, int(prior.uid), int(prior.gid)) != nil {
				return ErrIOOrFsyncFailure
			}
		}
		if unix.Fchmod(fd, prior.mode) != nil {
			return ErrIOOrFsyncFailure
		}
		return nil
	}
	if err := t.s.writeNew(t.set.dir, t.names.temp, data, "restore.temp", post); err != nil {
		return identity{}, err
	}
	built, _, err := readLeaf(t.set.dir, t.names.temp, maxSettingsBytes, false)
	if err != nil || !built.sameContent(prior) {
		return identity{}, ErrIOOrFsyncFailure
	}
	return built, nil
}

// abort discards a transaction that never mutated settings: the CAS or the
// offline precondition failed before the first settings rename.
func (t *txn) abort(cause error) error {
	if o, err := t.observe(); err != nil {
		return err
	} else if o.temp.exists && (t.m.temp == nil || !o.temp.same(*t.m.temp)) {
		if ok, err := trustedScratchFile(t.set.dir, &t.set.dirStat, t.names.temp, 0o600, t.m.prior.mode); err != nil || !ok {
			return ErrRecoveryBlocked
		}
	}
	for _, name := range []string{t.names.temp, t.names.next, t.names.json} {
		if err := t.s.unlink(t.set.dir, name, "abort"); err != nil {
			return err
		}
	}
	if err := t.s.syncDir(t.set.dir, "abort"); err != nil {
		return err
	}
	return cause
}

// cleanup runs only after prior state is durable.
func (t *txn) cleanup() error {
	if err := t.s.unlink(t.set.dir, t.names.temp, "cleanup.temp"); err != nil {
		return err
	}
	if err := t.s.unlink(t.set.dir, t.names.quarantine, "cleanup.quarantine"); err != nil {
		return err
	}
	if err := t.s.syncDir(t.set.dir, "cleanup.artifacts"); err != nil {
		return err
	}
	if err := t.s.unlink(t.set.dir, t.names.json, "cleanup.manifest"); err != nil {
		return err
	}
	if err := t.s.syncDir(t.set.dir, "cleanup.manifest"); err != nil {
		return err
	}
	return t.s.offline(t.set)
}

// rollForward deterministically finishes the transaction from its durable
// phase plus observed identities. A crash gap between a filesystem mutation
// and its phase advance is recognized only by the recorded identities.
func (t *txn) rollForward() error {
	defer func() {
		if t.backup != nil {
			t.backup.close()
		}
	}()
	for step := 0; step < 8; step++ {
		o, err := t.observe()
		if err != nil {
			return err
		}
		prior, sealed := t.m.prior, t.m.sealed
		matchTemp := t.m.temp != nil && o.temp.same(*t.m.temp)
		switch t.m.phase {
		case phaseIntent:
			if prior.exists {
				if o.quarantine.exists {
					return ErrRecoveryBlocked
				}
				if !o.settings.same(sealed) {
					return t.abort(ErrSettingsChanged)
				}
				if o.temp.exists {
					if ok, err := trustedScratchFile(t.set.dir, &t.set.dirStat, t.names.temp, 0o600, prior.mode); err != nil || !ok {
						return ErrRecoveryBlocked
					}
					if err := t.s.unlink(t.set.dir, t.names.temp, "intent.scratch"); err != nil {
						return err
					}
					if err := t.s.syncDir(t.set.dir, "intent.scratch"); err != nil {
						return err
					}
				}
				built, err := t.buildTemp()
				if err != nil {
					return err
				}
				if err := t.advance(t.with(phasePrepared, &built, nil), false); err != nil {
					return err
				}
				continue
			}
			if o.temp.exists {
				return ErrRecoveryBlocked
			}
			switch {
			case o.settings.same(sealed) && !o.quarantine.exists:
				if err := t.casMutation(sealed); err != nil {
					if errors.Is(err, ErrSettingsChanged) {
						return t.abort(err)
					}
					return err
				}
				if err := t.quarantine(); err != nil {
					return err
				}
			case !o.settings.exists && o.quarantine.same(sealed):
			case !o.quarantine.exists:
				return t.abort(ErrSettingsChanged)
			default:
				return ErrRecoveryBlocked
			}
			q := sealed
			if err := t.advance(t.with(phaseQuarantined, nil, &q), false); err != nil {
				return err
			}
		case phasePrepared:
			if sealed.exists { // prior present, current present
				switch {
				case matchTemp && o.settings.same(sealed) && !o.quarantine.exists:
					if err := t.casMutation(sealed); err != nil {
						if errors.Is(err, ErrSettingsChanged) {
							return t.abort(err)
						}
						return err
					}
					if err := t.quarantine(); err != nil {
						return err
					}
				case matchTemp && !o.settings.exists && o.quarantine.same(sealed):
				case matchTemp && !o.quarantine.exists:
					return t.abort(ErrSettingsChanged)
				default:
					return ErrRecoveryBlocked
				}
				q := sealed
				if err := t.advance(t.with(phaseQuarantined, t.m.temp, &q), false); err != nil {
					return err
				}
				continue
			}
			switch { // prior present, current absent
			case matchTemp && !o.settings.exists:
				if err := t.casMutation(identity{}); err != nil {
					if errors.Is(err, ErrSettingsChanged) {
						return t.abort(err)
					}
					return err
				}
				if err := t.publish(); err != nil {
					return err
				}
			case !o.temp.exists && o.settings.same(*t.m.temp):
			case matchTemp:
				return t.abort(ErrSettingsChanged)
			default:
				return ErrRecoveryBlocked
			}
			if err := t.advance(t.with(phasePublished, t.m.temp, nil), false); err != nil {
				return err
			}
		case phaseQuarantined:
			if !prior.exists {
				if o.settings.exists || o.temp.exists || (o.quarantine.exists && !o.quarantine.same(sealed)) {
					return ErrRecoveryBlocked
				}
				return t.cleanup()
			}
			if !o.quarantine.same(sealed) {
				return ErrRecoveryBlocked
			}
			switch {
			case matchTemp && !o.settings.exists:
				if err := t.casMutation(identity{}); err != nil {
					return err
				}
				if err := t.publish(); err != nil {
					return err
				}
			case !o.temp.exists && o.settings.same(*t.m.temp):
			default:
				return ErrRecoveryBlocked
			}
			if err := t.advance(t.with(phasePublished, t.m.temp, t.m.quarantine), false); err != nil {
				return err
			}
		case phasePublished:
			if !o.settings.same(*t.m.temp) || o.temp.exists ||
				(o.quarantine.exists && (t.m.quarantine == nil || !o.quarantine.same(*t.m.quarantine))) {
				return ErrRecoveryBlocked
			}
			return t.cleanup()
		default:
			return ErrRecoveryBlocked
		}
	}
	return ErrRecoveryBlocked
}

func (t *txn) quarantine() error {
	if err := t.s.boundary("restore.quarantine.rename"); err != nil {
		return err
	}
	if err := renameNoReplace(t.set.dir, t.set.leaf, t.set.dir, t.names.quarantine); err != nil {
		return err
	}
	return t.s.syncDir(t.set.dir, "restore.quarantine")
}

func (t *txn) publish() error {
	if err := t.s.boundary("restore.publish.rename"); err != nil {
		return err
	}
	if err := renameNoReplace(t.set.dir, t.names.temp, t.set.dir, t.set.leaf); err != nil {
		return err
	}
	return t.s.syncDir(t.set.dir, "restore.publish")
}

// recoverPending classifies the same-path restore namespace under the held
// path lock and finishes at most one transaction before new work starts.
func (s *session) recoverPending(set *leafRef) (*recoveryManifest, error) {
	names, err := listDir(set.dir)
	if err != nil {
		return nil, err
	}
	prefix := restorePrefix(set.path)
	var r string
	present := map[string]bool{}
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := name[len(prefix):]
		if len(rest) < 64 {
			return nil, ErrRecoveryBlocked
		}
		digest, suffix := rest[:64], rest[64:]
		if _, err := hex.DecodeString(digest); err != nil || strings.ToLower(digest) != digest {
			return nil, ErrRecoveryBlocked
		}
		switch suffix {
		case ".json", ".json.next", ".temp", ".quarantine":
		default:
			return nil, ErrRecoveryBlocked
		}
		if r != "" && r != digest {
			return nil, ErrRecoveryBlocked
		}
		r = digest
		present[suffix] = true
	}
	if r == "" {
		return nil, nil
	}
	n := restoreNames(set.path, r)
	t := &txn{s: s, set: set, names: n}
	if !present[".json"] {
		if !present[".json.next"] || present[".temp"] || present[".quarantine"] {
			return nil, ErrRecoveryBlocked
		}
		if ok, err := trustedScratchFile(set.dir, &set.dirStat, n.next, 0o600); err != nil || !ok {
			return nil, ErrRecoveryBlocked
		}
		_, raw, err := readLeaf(set.dir, n.next, maxManifestBytes, true)
		if err != nil {
			return nil, ErrRecoveryBlocked
		}
		m, err := decodeRecoveryManifest(raw)
		if err != nil {
			// Intent precedes temp: with no manifest, temp, or quarantine the
			// helper cannot have mutated settings, so partial bytes are moot.
			if err := s.unlink(set.dir, n.next, "reconcile.partial"); err != nil {
				return nil, err
			}
			return nil, s.syncDir(set.dir, "reconcile.partial")
		}
		current, _, err := readLeaf(set.dir, set.leaf, maxSettingsBytes, false)
		if err != nil || m.phase != phaseIntent || m.settingsPath != set.path ||
			restoreDigest(set.path, m.backupDigest) != r || !current.same(m.sealed) {
			return nil, ErrRecoveryBlocked
		}
		if err := s.boundary("reconcile.promote.rename"); err != nil {
			return nil, err
		}
		if err := renameNoReplace(set.dir, n.next, set.dir, n.json); err != nil {
			return nil, err
		}
		if err := s.syncDir(set.dir, "reconcile.promote"); err != nil {
			return nil, err
		}
		present[".json.next"] = false
	}
	_, raw, err := readLeaf(set.dir, n.json, maxManifestBytes, true)
	if err != nil {
		return nil, ErrRecoveryBlocked
	}
	m, err := decodeRecoveryManifest(raw)
	if err != nil || m.settingsPath != set.path || restoreDigest(set.path, m.backupDigest) != r {
		return nil, ErrRecoveryBlocked
	}
	t.m = m
	if present[".json.next"] {
		if err := t.reconcileNext(); err != nil {
			return nil, err
		}
	}
	// The recorded backup lock is taken (after the path lock) even when the
	// current command named a different backup.
	bh, err := holdBackup(t.m.backupPath)
	if err != nil {
		return nil, ErrRecoveryBlocked
	}
	defer bh.close()
	t.bref = bh.ref
	if err := t.rollForward(); err != nil {
		return nil, err
	}
	done := t.m
	return &done, nil
}

// reconcileNext promotes a canonical exact legal successor whose observed
// identities match, and otherwise removes a trusted-scratch next file so the
// durable manifest plus observed identities rebuild it.
func (t *txn) reconcileNext() error {
	if ok, err := trustedScratchFile(t.set.dir, &t.set.dirStat, t.names.next, 0o600); err != nil || !ok {
		return ErrRecoveryBlocked
	}
	_, raw, err := readLeaf(t.set.dir, t.names.next, maxManifestBytes, true)
	if err == nil {
		if next, err := decodeRecoveryManifest(raw); err == nil && t.legalSuccessor(next) {
			if err := t.s.boundary("reconcile.next.rename"); err != nil {
				return err
			}
			if unix.Renameat(t.set.dir, t.names.next, t.set.dir, t.names.json) != nil {
				return ErrIOOrFsyncFailure
			}
			if err := t.s.syncDir(t.set.dir, "reconcile.next"); err != nil {
				return err
			}
			t.m = next
			return nil
		}
	}
	if err := t.s.unlink(t.set.dir, t.names.next, "reconcile.stale"); err != nil {
		return err
	}
	return t.s.syncDir(t.set.dir, "reconcile.stale")
}

func (t *txn) legalSuccessor(next recoveryManifest) bool {
	cur := t.m
	if next.backupPath != cur.backupPath || next.backupDigest != cur.backupDigest || next.settingsPath != cur.settingsPath ||
		!next.prior.same(cur.prior) || next.prior.preimage != cur.prior.preimage || !next.sealed.same(cur.sealed) {
		return false
	}
	o, err := t.observe()
	if err != nil {
		return false
	}
	switch {
	case cur.phase == phaseIntent && next.phase == phasePrepared:
		return o.temp.same(*next.temp) && o.settings.same(cur.sealed) && !o.quarantine.exists
	case cur.phase == phaseIntent && next.phase == phaseQuarantined && !cur.prior.exists:
		return !o.settings.exists && o.quarantine.same(cur.sealed)
	case cur.phase == phasePrepared && next.phase == phaseQuarantined:
		return cur.temp != nil && next.temp != nil && next.temp.same(*cur.temp) && o.temp.same(*cur.temp) &&
			!o.settings.exists && o.quarantine.same(cur.sealed)
	case (cur.phase == phasePrepared || cur.phase == phaseQuarantined) && next.phase == phasePublished:
		return cur.temp != nil && next.temp != nil && next.temp.same(*cur.temp) && !o.temp.exists &&
			o.settings.same(*cur.temp) && ((cur.quarantine == nil) == (next.quarantine == nil))
	}
	return false
}
