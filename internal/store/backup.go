package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"codex-proxy-for-claude/internal/settingsbackup"
)

// Fixed, value-free maintenance results for `codex-proxy data backup` and
// `codex-proxy data restore`. None ever names a path or a value. Lock or
// source contention reuses ErrDataDirBusy.
var (
	// ErrUnsafePathOrManifest reports a non-canonical, aliased, symlinked,
	// unsupported, over-limit, or corrupt path, tree, or manifest.
	ErrUnsafePathOrManifest = errors.New("unsafe_path_or_manifest")
	// ErrIOOrFsyncFailure reports a failed read, write, fsync, or rename.
	ErrIOOrFsyncFailure = errors.New("io_or_fsync_failure")
	// ErrPreflightUnavailable reports that the open-handle preflight could not
	// prove that no legacy process holds the database.
	ErrPreflightUnavailable = errors.New("preflight_unavailable")
)

// BackupSchema is the frozen backup-manifest schema identifier.
const BackupSchema = "codex-proxy-data-backup-v1"

const (
	backupManifestName = "manifest.json"
	backupDataName     = "data"
	databaseName       = "codex-proxy.db"
	kindDirectory      = 0x44
	kindFile           = 0x46
)

type backupLimitSet struct {
	entries       int
	manifestBytes int64
	fileBytes     uint64
	totalBytes    uint64
	depth         int
	pathBytes     int
}

// backupLimits are the frozen archive limits. Package tests narrow them.
var backupLimits = backupLimitSet{
	entries:       100_000,
	manifestBytes: 32 << 20,
	fileBytes:     16 << 30,
	totalBytes:    64 << 30,
	depth:         32,
	pathBytes:     4096,
}

// backupHooks are package-test fault injection points. Production never
// sets them.
var backupHooks struct {
	beforeCopyFile func(segments []string)
	afterCopyFile  func(segments []string)
	copyLimit      func(segments []string) (int64, bool)
	afterCopy      func(stageData string)
	beforePublish  func(stageData string)
	afterStage     func(stage string)
}

// BackupEntry is one directory or regular file below the data root.
// Segments are raw path components; Size and SHA256 are zero for directories.
type BackupEntry struct {
	Directory bool
	Segments  []string
	Mode      uint32
	Size      uint64
	SHA256    [32]byte
}

// BackupManifest is the decoded backup-v1 manifest. EntryCount,
// TotalFileBytes, and TreeSHA256 are derived and verified, never trusted.
type BackupManifest struct {
	SourceSchemaVersion uint32
	SourceRootMode      uint32
	Entries             []BackupEntry
}

// BackupOptions injects the open-handle inspector; nil selects the real
// /usr/sbin/lsof runner.
type BackupOptions struct {
	Lsof settingsbackup.LsofRunner
}

// ---- manifest encoding -------------------------------------------------

func compareSegments(a, b []string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := strings.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	return len(a) - len(b)
}

func validSegment(segment string) bool {
	return len(segment) >= 1 && len(segment) <= 255 && segment != "." && segment != ".." &&
		!strings.ContainsAny(segment, "/\x00")
}

// checkEntries enforces the path grammar, order, uniqueness, and limits, and
// returns the total regular-file bytes.
func checkEntries(rootMode uint32, entries []BackupEntry) (uint64, error) {
	if rootMode&^0o777 != 0 || len(entries) > backupLimits.entries {
		return 0, ErrUnsafePathOrManifest
	}
	var total uint64
	directories := map[string]bool{"": true}
	for i, entry := range entries {
		if len(entry.Segments) == 0 || len(entry.Segments) > backupLimits.depth || entry.Mode&^0o777 != 0 {
			return 0, ErrUnsafePathOrManifest
		}
		length := len(entry.Segments) - 1
		for _, segment := range entry.Segments {
			if !validSegment(segment) {
				return 0, ErrUnsafePathOrManifest
			}
			length += len(segment)
		}
		if length > backupLimits.pathBytes {
			return 0, ErrUnsafePathOrManifest
		}
		if i > 0 && compareSegments(entries[i-1].Segments, entry.Segments) >= 0 {
			return 0, ErrUnsafePathOrManifest
		}
		if !directories[strings.Join(entry.Segments[:len(entry.Segments)-1], "/")] {
			return 0, ErrUnsafePathOrManifest
		}
		if entry.Directory {
			if entry.Size != 0 || entry.SHA256 != ([32]byte{}) {
				return 0, ErrUnsafePathOrManifest
			}
			directories[strings.Join(entry.Segments, "/")] = true
			continue
		}
		// total never exceeds totalBytes, so the subtraction cannot wrap.
		if entry.Size > backupLimits.fileBytes || entry.Size > backupLimits.totalBytes-total {
			return 0, ErrUnsafePathOrManifest
		}
		total += entry.Size
	}
	return total, nil
}

// treeSHA256 hashes the frozen binary framing.
func treeSHA256(m BackupManifest, total uint64) [32]byte {
	h := sha256.New()
	h.Write([]byte(BackupSchema + "\x00"))
	var buf [8]byte
	binary.BigEndian.PutUint32(buf[:4], m.SourceSchemaVersion)
	h.Write(buf[:4])
	binary.BigEndian.PutUint32(buf[:4], m.SourceRootMode)
	h.Write(buf[:4])
	binary.BigEndian.PutUint64(buf[:], uint64(len(m.Entries)))
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], total)
	h.Write(buf[:])
	for _, entry := range m.Entries {
		kind := byte(kindFile)
		if entry.Directory {
			kind = kindDirectory
		}
		h.Write([]byte{kind})
		binary.BigEndian.PutUint16(buf[:2], uint16(len(entry.Segments)))
		h.Write(buf[:2])
		for _, segment := range entry.Segments {
			binary.BigEndian.PutUint16(buf[:2], uint16(len(segment)))
			h.Write(buf[:2])
			h.Write([]byte(segment))
		}
		binary.BigEndian.PutUint32(buf[:4], entry.Mode)
		h.Write(buf[:4])
		binary.BigEndian.PutUint64(buf[:], entry.Size)
		h.Write(buf[:])
		h.Write(entry.SHA256[:])
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// EncodeBackupManifest renders the canonical compact manifest followed by
// exactly one LF. Values that violate the grammar or limits are rejected
// before hashing.
func EncodeBackupManifest(m BackupManifest) ([]byte, error) {
	total, err := checkEntries(m.SourceRootMode, m.Entries)
	if err != nil {
		return nil, err
	}
	tree := treeSHA256(m, total)
	var b bytes.Buffer
	b.WriteString(`{"schema":"` + BackupSchema + `","version":1,"source_schema_version":`)
	b.WriteString(strconv.FormatUint(uint64(m.SourceSchemaVersion), 10))
	b.WriteString(`,"source_root_mode":` + strconv.FormatUint(uint64(m.SourceRootMode), 10))
	b.WriteString(`,"entry_count":` + strconv.Itoa(len(m.Entries)))
	b.WriteString(`,"total_file_bytes":` + strconv.FormatUint(total, 10))
	b.WriteString(`,"tree_sha256":"` + hex.EncodeToString(tree[:]) + `","entries":[`)
	for i, entry := range m.Entries {
		if i > 0 {
			b.WriteByte(',')
		}
		kind := "file"
		if entry.Directory {
			kind = "directory"
		}
		b.WriteString(`{"kind":"` + kind + `","segments_b64":[`)
		for j, segment := range entry.Segments {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"` + base64.RawURLEncoding.EncodeToString([]byte(segment)) + `"`)
		}
		b.WriteString(`],"mode":` + strconv.FormatUint(uint64(entry.Mode), 10))
		if !entry.Directory {
			b.WriteString(`,"size":` + strconv.FormatUint(entry.Size, 10))
			b.WriteString(`,"sha256":"` + hex.EncodeToString(entry.SHA256[:]) + `"`)
		}
		b.WriteByte('}')
	}
	b.WriteString("]}\n")
	if int64(b.Len()) > backupLimits.manifestBytes {
		return nil, ErrUnsafePathOrManifest
	}
	return b.Bytes(), nil
}

type wireEntry struct {
	Kind     string   `json:"kind"`
	Segments []string `json:"segments_b64"`
	Mode     uint32   `json:"mode"`
	Size     uint64   `json:"size"`
	SHA256   string   `json:"sha256"`
}

type wireManifest struct {
	Schema         string      `json:"schema"`
	Version        uint64      `json:"version"`
	SourceSchema   uint32      `json:"source_schema_version"`
	SourceRootMode uint32      `json:"source_root_mode"`
	EntryCount     uint64      `json:"entry_count"`
	TotalFileBytes uint64      `json:"total_file_bytes"`
	TreeSHA256     string      `json:"tree_sha256"`
	Entries        []wireEntry `json:"entries"`
}

// DecodeBackupManifest accepts only bytes that re-encode identically, which
// rejects unknown, missing, reordered, duplicate, noncanonical, or trailing
// content, then verifies the counts and tree digest.
func DecodeBackupManifest(data []byte) (BackupManifest, error) {
	if int64(len(data)) > backupLimits.manifestBytes || !bytes.HasSuffix(data, []byte("}\n")) {
		return BackupManifest{}, ErrUnsafePathOrManifest
	}
	var wire wireManifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return BackupManifest{}, ErrUnsafePathOrManifest
	}
	if wire.Schema != BackupSchema || wire.Version != 1 || wire.EntryCount > uint64(backupLimits.entries) ||
		wire.EntryCount != uint64(len(wire.Entries)) {
		return BackupManifest{}, ErrUnsafePathOrManifest
	}
	m := BackupManifest{SourceSchemaVersion: wire.SourceSchema, SourceRootMode: wire.SourceRootMode}
	m.Entries = make([]BackupEntry, 0, len(wire.Entries))
	for _, w := range wire.Entries {
		entry := BackupEntry{Mode: w.Mode, Size: w.Size}
		switch w.Kind {
		case "directory":
			entry.Directory = true
		case "file":
			sum, err := hex.DecodeString(w.SHA256)
			if err != nil || len(sum) != 32 {
				return BackupManifest{}, ErrUnsafePathOrManifest
			}
			copy(entry.SHA256[:], sum)
		default:
			return BackupManifest{}, ErrUnsafePathOrManifest
		}
		if len(w.Segments) > backupLimits.depth {
			return BackupManifest{}, ErrUnsafePathOrManifest
		}
		for _, encoded := range w.Segments {
			raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
			if err != nil {
				return BackupManifest{}, ErrUnsafePathOrManifest
			}
			entry.Segments = append(entry.Segments, string(raw))
		}
		m.Entries = append(m.Entries, entry)
	}
	encoded, err := EncodeBackupManifest(m)
	if err != nil || !bytes.Equal(encoded, data) {
		return BackupManifest{}, ErrUnsafePathOrManifest
	}
	return m, nil
}

// ---- no-follow inventory ------------------------------------------------

type inventory struct {
	rootMode uint32
	entries  []BackupEntry
}

func (a inventory) equal(b inventory) bool {
	return a.rootMode == b.rootMode && slices.EqualFunc(a.entries, b.entries, func(x, y BackupEntry) bool {
		return x.Directory == y.Directory && x.Mode == y.Mode && x.Size == y.Size && x.SHA256 == y.SHA256 &&
			slices.Equal(x.Segments, y.Segments)
	})
}

var errTreeChanged = errors.New("tree changed")

const (
	dirFlags  = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	readFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
)

func readNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, ErrIOOrFsyncFailure
	}
	file := os.NewFile(uintptr(dup), "")
	defer file.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, ErrIOOrFsyncFailure
	}
	names, err := file.Readdirnames(-1)
	if err != nil {
		return nil, ErrIOOrFsyncFailure
	}
	slices.Sort(names)
	return names, nil
}

// takeInventory walks an already-opened directory without following any
// link. Only directories and regular files are accepted.
func takeInventory(root int) (inventory, error) {
	var st unix.Stat_t
	if unix.Fstat(root, &st) != nil {
		return inventory{}, ErrIOOrFsyncFailure
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0o7000 != 0 {
		return inventory{}, ErrUnsafePathOrManifest
	}
	inv := inventory{rootMode: uint32(st.Mode & 0o777)}
	var total uint64
	var walk func(fd int, prefix []string) error
	walk = func(fd int, prefix []string) error {
		names, err := readNames(fd)
		if err != nil {
			return err
		}
		for _, name := range names {
			segments := append(slices.Clone(prefix), name)
			if len(inv.entries) >= backupLimits.entries || len(segments) > backupLimits.depth ||
				len(strings.Join(segments, "/")) > backupLimits.pathBytes || !validSegment(name) {
				return ErrUnsafePathOrManifest
			}
			var named unix.Stat_t
			if err := unix.Fstatat(fd, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					return errTreeChanged
				}
				return ErrIOOrFsyncFailure
			}
			if named.Mode&0o7000 != 0 {
				return ErrUnsafePathOrManifest
			}
			switch named.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				child, err := unix.Openat(fd, name, dirFlags, 0)
				if err != nil {
					return errTreeChanged
				}
				var opened unix.Stat_t
				if unix.Fstat(child, &opened) != nil || opened.Dev != named.Dev || opened.Ino != named.Ino {
					unix.Close(child)
					return errTreeChanged
				}
				inv.entries = append(inv.entries, BackupEntry{Directory: true, Segments: segments, Mode: uint32(opened.Mode & 0o777)})
				err = walk(child, segments)
				unix.Close(child)
				if err != nil {
					return err
				}
			case unix.S_IFREG:
				entry, err := hashFile(fd, name, named)
				if err != nil {
					return err
				}
				entry.Segments = segments
				if entry.Size > backupLimits.fileBytes || entry.Size > backupLimits.totalBytes-total {
					return ErrUnsafePathOrManifest
				}
				total += entry.Size
				inv.entries = append(inv.entries, entry)
			default:
				return ErrUnsafePathOrManifest
			}
		}
		return nil
	}
	if err := walk(root, nil); err != nil {
		return inventory{}, err
	}
	slices.SortFunc(inv.entries, func(a, b BackupEntry) int { return compareSegments(a.Segments, b.Segments) })
	return inv, nil
}

func hashFile(dir int, name string, named unix.Stat_t) (BackupEntry, error) {
	fd, err := unix.Openat(dir, name, readFlags, 0)
	if err != nil {
		return BackupEntry{}, errTreeChanged
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var opened unix.Stat_t
	if unix.Fstat(fd, &opened) != nil || opened.Dev != named.Dev || opened.Ino != named.Ino ||
		opened.Mode&unix.S_IFMT != unix.S_IFREG {
		return BackupEntry{}, errTreeChanged
	}
	if uint64(opened.Size) > backupLimits.fileBytes {
		return BackupEntry{}, ErrUnsafePathOrManifest
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(file, int64(backupLimits.fileBytes)+1))
	if err != nil {
		return BackupEntry{}, ErrIOOrFsyncFailure
	}
	var after unix.Stat_t
	if unix.Fstat(fd, &after) != nil || after.Size != opened.Size || n != opened.Size ||
		after.Mode != opened.Mode {
		return BackupEntry{}, errTreeChanged
	}
	entry := BackupEntry{Mode: uint32(opened.Mode & 0o777), Size: uint64(n)}
	copy(entry.SHA256[:], h.Sum(nil))
	return entry, nil
}

// openRelative opens a directory below root one no-follow component at a time.
func openRelative(root int, segments []string) (int, error) {
	fd, err := unix.Dup(root)
	if err != nil {
		return -1, ErrIOOrFsyncFailure
	}
	for _, segment := range segments {
		next, err := unix.Openat(fd, segment, dirFlags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, errTreeChanged
		}
		fd = next
	}
	return fd, nil
}

// copyTree recreates entries from src under dst with O_EXCL/no-follow
// creation, fsyncs every file and directory, and applies recorded modes last
// (deepest first) so restrictive directory modes never block creation.
func copyTree(ctx context.Context, src, dst int, entries []BackupEntry, rootMode uint32) error {
	for _, entry := range entries {
		// An interrupted maintenance command stops between entries; the
		// caller discards the unpublished stage.
		if ctx.Err() != nil {
			return ErrIOOrFsyncFailure
		}
		parentSegments, name := entry.Segments[:len(entry.Segments)-1], entry.Segments[len(entry.Segments)-1]
		dstParent, err := openRelative(dst, parentSegments)
		if err != nil {
			return ErrIOOrFsyncFailure
		}
		err = copyEntry(src, dstParent, entry, name)
		unix.Close(dstParent)
		if err != nil {
			return err
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if !entries[i].Directory {
			continue
		}
		fd, err := openRelative(dst, entries[i].Segments)
		if err != nil {
			return ErrIOOrFsyncFailure
		}
		err = unix.Fchmod(fd, entries[i].Mode)
		if err == nil {
			err = unix.Fsync(fd)
		}
		unix.Close(fd)
		if err != nil {
			return ErrIOOrFsyncFailure
		}
	}
	if unix.Fchmod(dst, rootMode) != nil || unix.Fsync(dst) != nil {
		return ErrIOOrFsyncFailure
	}
	return nil
}

func copyEntry(src, dstParent int, entry BackupEntry, name string) error {
	if entry.Directory {
		if err := unix.Mkdirat(dstParent, name, 0o700); err != nil {
			if errors.Is(err, unix.EEXIST) {
				return ErrUnsafePathOrManifest // aliased name on the target filesystem
			}
			return ErrIOOrFsyncFailure
		}
		return nil
	}
	if hook := backupHooks.beforeCopyFile; hook != nil {
		hook(entry.Segments)
	}
	srcParent, err := openRelative(src, entry.Segments[:len(entry.Segments)-1])
	if err != nil {
		return errTreeChanged
	}
	in, err := unix.Openat(srcParent, name, readFlags, 0)
	unix.Close(srcParent)
	if err != nil {
		return errTreeChanged
	}
	input := os.NewFile(uintptr(in), name)
	defer input.Close()
	var st unix.Stat_t
	if unix.Fstat(in, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return errTreeChanged
	}
	out, err := unix.Openat(dstParent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			return ErrUnsafePathOrManifest // aliased name on the target filesystem
		}
		return ErrIOOrFsyncFailure
	}
	output := os.NewFile(uintptr(out), name)
	defer output.Close()
	limit := int64(backupLimits.fileBytes) + 1
	if hook := backupHooks.copyLimit; hook != nil {
		if n, ok := hook(entry.Segments); ok {
			limit = n
		}
	}
	if _, err := io.Copy(output, io.LimitReader(input, limit)); err != nil {
		return ErrIOOrFsyncFailure
	}
	if unix.Fchmod(out, entry.Mode) != nil || unix.Fsync(out) != nil {
		return ErrIOOrFsyncFailure
	}
	if hook := backupHooks.afterCopyFile; hook != nil {
		hook(entry.Segments)
	}
	return nil
}

// removeTree deletes a helper-owned stage or clone, first making every
// directory writable so restrictive recorded modes cannot strand it.
func removeTree(path string) {
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Type()&os.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(path)
	if parent, err := unix.Open(filepath.Dir(path), dirFlags, 0); err == nil {
		_ = unix.Fsync(parent)
		unix.Close(parent)
	}
}

// ---- canonical paths -----------------------------------------------------

func canonicalAbsolute(path string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

// canonicalExisting requires an existing, symlink-free canonical path.
func canonicalExisting(path string) bool {
	if !canonicalAbsolute(path) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == path
}

// canonicalLeaf requires a canonical path whose parent exists symlink-free.
// The leaf itself is inspected separately without following it.
func canonicalLeaf(path string) bool {
	return canonicalAbsolute(path) && canonicalExisting(filepath.Dir(path)) && validSegment(filepath.Base(path))
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

func openOwnedDir(path string) (int, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Open(path, dirFlags, 0)
	if err != nil {
		return -1, st, ErrUnsafePathOrManifest
	}
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != os.Geteuid() {
		unix.Close(fd)
		return -1, st, ErrUnsafePathOrManifest
	}
	return fd, st, nil
}

func lockError(err error) error {
	if errors.Is(err, ErrDataDirBusy) {
		return ErrDataDirBusy
	}
	return ErrUnsafePathOrManifest
}

func fsyncDir(path string) error {
	fd, err := unix.Open(path, dirFlags, 0)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(fd)
	if unix.Fsync(fd) != nil {
		return ErrIOOrFsyncFailure
	}
	return nil
}

func tempSibling(target, role string) (string, error) {
	stage, err := os.MkdirTemp(filepath.Dir(target), "."+filepath.Base(target)+"."+role+"-")
	if err != nil {
		return "", ErrIOOrFsyncFailure
	}
	if os.Chmod(stage, 0o700) != nil {
		removeTree(stage)
		return "", ErrIOOrFsyncFailure
	}
	return stage, nil
}

func translateTreeError(err error) error {
	if errors.Is(err, errTreeChanged) {
		return ErrDataDirBusy
	}
	return err
}

// ---- backup ---------------------------------------------------------------

// BackupDataDir writes a complete, stopped, permission-preserving backup of
// dataDir to the absent output directory. It holds the data-directory lock
// throughout, requires the legacy open-handle preflight to be clear, never
// opens the source or the publication stage with SQLite, and publishes by
// one same-parent atomic rename.
func BackupDataDir(ctx context.Context, dataDir, output string, options BackupOptions) (err error) {
	if !canonicalExisting(dataDir) || !canonicalLeaf(output) || within(output, dataDir) || within(dataDir, output) {
		return ErrUnsafePathOrManifest
	}
	if _, statErr := os.Lstat(output); !errors.Is(statErr, os.ErrNotExist) {
		return ErrUnsafePathOrManifest
	}
	lock, err := LockDataDir(ctx, dataDir)
	if err != nil {
		return lockError(err)
	}
	defer lock.Release()
	root, rootStat, err := openOwnedDir(dataDir)
	if err != nil {
		return err
	}
	defer unix.Close(root)

	// Darwin legacy open-handle preflight over the verified SQLite files. It
	// runs once, after the lock is held and immediately before the first
	// source read.
	var paths []string
	for i, suffix := range []string{"", "-wal", "-shm"} {
		var st unix.Stat_t
		statErr := unix.Fstatat(root, databaseName+suffix, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(statErr, unix.ENOENT) && i > 0 {
			continue
		}
		if statErr != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			return ErrUnsafePathOrManifest
		}
		paths = append(paths, filepath.Join(dataDir, databaseName+suffix))
	}
	runner := options.Lsof
	if runner == nil {
		runner = settingsbackup.ExecLsof
	}
	switch settingsbackup.OpenHandlePreflight(ctx, runner, paths, nil) {
	case settingsbackup.LsofClear:
	case settingsbackup.LsofBusy:
		return ErrDataDirBusy
	default:
		return ErrPreflightUnavailable
	}

	before, err := takeInventory(root)
	if err != nil {
		return translateTreeError(err)
	}
	if before.rootMode != uint32(rootStat.Mode&0o777) {
		return ErrDataDirBusy
	}
	stage, err := tempSibling(output, "backup-stage")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			removeTree(stage)
		}
	}()
	if hook := backupHooks.afterStage; hook != nil {
		hook(stage)
	}
	stageFD, _, err := openOwnedDir(stage)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(stageFD)
	if unix.Mkdirat(stageFD, backupDataName, 0o700) != nil {
		return ErrIOOrFsyncFailure
	}
	stageData, err := unix.Openat(stageFD, backupDataName, dirFlags, 0)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(stageData)
	if err := copyTree(ctx, root, stageData, before.entries, before.rootMode); err != nil {
		return translateTreeError(err)
	}
	stageDataPath := filepath.Join(stage, backupDataName)
	if hook := backupHooks.afterCopy; hook != nil {
		hook(stageDataPath)
	}
	after, err := takeInventory(root)
	if err != nil {
		return translateTreeError(err)
	}
	staged, err := takeInventory(stageData)
	if err != nil {
		return translateTreeError(err)
	}
	if !before.equal(after) || !before.equal(staged) {
		return ErrDataDirBusy
	}
	schema, err := cloneSchemaVersion(output, stageData, staged)
	if err != nil {
		return err
	}
	if hook := backupHooks.beforePublish; hook != nil {
		hook(stageDataPath)
	}
	final, err := takeInventory(stageData)
	if err != nil || !final.equal(staged) {
		return ErrDataDirBusy
	}
	manifest, err := EncodeBackupManifest(BackupManifest{SourceSchemaVersion: schema, SourceRootMode: staged.rootMode, Entries: staged.entries})
	if err != nil {
		return err
	}
	if err := writeManifest(stageFD, manifest); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return ErrIOOrFsyncFailure
	}
	// A re-check, not a no-replace rename: this platform-neutral file has no
	// portable RENAME_EXCL/RENAME_NOREPLACE. The lock and the documented
	// "absent output" precondition cover the remaining window.
	if _, statErr := os.Lstat(output); !errors.Is(statErr, os.ErrNotExist) {
		return ErrUnsafePathOrManifest
	}
	if unix.Rename(stage, output) != nil {
		return ErrIOOrFsyncFailure
	}
	published = true
	// The rename is visible; only its durability is unproven. A failure here
	// still reports io_or_fsync_failure, and the runbook tells the operator
	// that the output may exist and must be verified before use.
	return fsyncDir(filepath.Dir(output))
}

func writeManifest(stageFD int, manifest []byte) error {
	fd, err := unix.Openat(stageFD, backupManifestName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	file := os.NewFile(uintptr(fd), backupManifestName)
	defer file.Close()
	if unix.Fchmod(fd, 0o600) != nil {
		return ErrIOOrFsyncFailure
	}
	if _, err := file.Write(manifest); err != nil || unix.Fsync(fd) != nil || unix.Fsync(stageFD) != nil {
		return ErrIOOrFsyncFailure
	}
	return nil
}

// cloneSchemaVersion reads the migration ledger from a disposable no-follow
// clone of the verified publication stage through a read-only, query-only
// connection. Any SQLite side effect is confined to the clone, which is never
// published and is removed before returning.
func cloneSchemaVersion(output string, stageData int, staged inventory) (uint32, error) {
	clone, err := tempSibling(output, "backup-clone")
	if err != nil {
		return 0, err
	}
	defer removeTree(clone)
	cloneFD, _, err := openOwnedDir(clone)
	if err != nil {
		return 0, ErrIOOrFsyncFailure
	}
	defer unix.Close(cloneFD)
	if err := copyTree(context.Background(), stageData, cloneFD, staged.entries, 0o700); err != nil {
		return 0, translateTreeError(err)
	}
	copied, err := takeInventory(cloneFD)
	if err != nil {
		return 0, translateTreeError(err)
	}
	copied.rootMode = staged.rootMode
	if !copied.equal(staged) {
		return 0, ErrDataDirBusy
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.Join(clone, databaseName),
		RawQuery: "mode=ro&_pragma=query_only%281%29&_pragma=busy_timeout%285000%29",
	}).String()
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, ErrUnsafePathOrManifest
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	var tables int
	if err := database.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tables); err != nil {
		return 0, ErrUnsafePathOrManifest
	}
	if tables == 0 {
		return 0, nil
	}
	var version int64
	if err := database.QueryRow(`SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, ErrUnsafePathOrManifest
	}
	if version < 0 || version > math.MaxUint32 {
		return 0, ErrUnsafePathOrManifest
	}
	return uint32(version), nil
}

// ---- restore -------------------------------------------------------------

// ReadBackup verifies a published backup root and every manifest entry
// against its data tree without mutating anything.
func ReadBackup(backup string) (BackupManifest, error) {
	root, err := verifiedBackupRoot(backup)
	if err != nil {
		return BackupManifest{}, err
	}
	defer unix.Close(root)
	manifest, data, err := verifyBackupTree(root)
	if data >= 0 {
		unix.Close(data)
	}
	return manifest, err
}

func verifiedBackupRoot(backup string) (int, error) {
	if !canonicalExisting(backup) {
		return -1, ErrUnsafePathOrManifest
	}
	root, st, err := openOwnedDir(backup)
	if err != nil {
		return -1, err
	}
	if st.Mode&0o7777 != 0o700 {
		unix.Close(root)
		return -1, ErrUnsafePathOrManifest
	}
	return root, nil
}

func verifyBackupTree(root int) (BackupManifest, int, error) {
	names, err := readNames(root)
	if err != nil {
		return BackupManifest{}, -1, err
	}
	if !slices.Equal(names, []string{backupDataName, backupManifestName}) {
		return BackupManifest{}, -1, ErrUnsafePathOrManifest
	}
	fd, err := unix.Openat(root, backupManifestName, readFlags, 0)
	if err != nil {
		return BackupManifest{}, -1, ErrUnsafePathOrManifest
	}
	file := os.NewFile(uintptr(fd), backupManifestName)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 ||
		st.Nlink != 1 || int(st.Uid) != os.Geteuid() || st.Size > backupLimits.manifestBytes {
		file.Close()
		return BackupManifest{}, -1, ErrUnsafePathOrManifest
	}
	raw, err := io.ReadAll(io.LimitReader(file, backupLimits.manifestBytes+1))
	file.Close()
	if err != nil {
		return BackupManifest{}, -1, ErrIOOrFsyncFailure
	}
	manifest, err := DecodeBackupManifest(raw)
	if err != nil {
		return BackupManifest{}, -1, err
	}
	data, err := unix.Openat(root, backupDataName, dirFlags, 0)
	if err != nil {
		return BackupManifest{}, -1, ErrUnsafePathOrManifest
	}
	inv, err := takeInventory(data)
	if err != nil {
		unix.Close(data)
		if errors.Is(err, errTreeChanged) {
			return BackupManifest{}, -1, ErrUnsafePathOrManifest
		}
		return BackupManifest{}, -1, err
	}
	if !inv.equal(inventory{rootMode: manifest.SourceRootMode, entries: manifest.Entries}) {
		unix.Close(data)
		return BackupManifest{}, -1, ErrUnsafePathOrManifest
	}
	return manifest, data, nil
}

// RestoreDataDir verifies the whole backup before any mutation, then, while
// holding the target's data-directory lock from before target inspection
// through the directory rename and parent fsync, rebuilds the tree in a
// same-parent stage, re-enumerates it against the manifest byte for byte,
// and atomically installs it over an absent or empty target.
func RestoreDataDir(ctx context.Context, backup, dataDir string) error {
	if !canonicalLeaf(dataDir) || !canonicalExisting(backup) || within(dataDir, backup) || within(backup, dataDir) {
		return ErrUnsafePathOrManifest
	}
	root, err := verifiedBackupRoot(backup)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	manifest, data, err := verifyBackupTree(root)
	if err != nil {
		return err
	}
	defer unix.Close(data)
	lock, err := LockDataDir(ctx, dataDir)
	if err != nil {
		return lockError(err)
	}
	defer lock.Release()
	if err := requireAbsentOrEmpty(dataDir); err != nil {
		return err
	}
	stage, err := tempSibling(dataDir, "restore-stage")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			removeTree(stage)
		}
	}()
	stageFD, _, err := openOwnedDir(stage)
	if err != nil {
		return ErrIOOrFsyncFailure
	}
	defer unix.Close(stageFD)
	if err := copyTree(ctx, data, stageFD, manifest.Entries, manifest.SourceRootMode); err != nil {
		if errors.Is(err, errTreeChanged) {
			return ErrUnsafePathOrManifest
		}
		return err
	}
	// Exact raw-byte re-enumeration catches a filesystem that normalized or
	// folded any name during creation.
	restored, err := takeInventory(stageFD)
	if err != nil {
		return ErrUnsafePathOrManifest
	}
	if !restored.equal(inventory{rootMode: manifest.SourceRootMode, entries: manifest.Entries}) {
		return ErrUnsafePathOrManifest
	}
	if err := ctx.Err(); err != nil {
		return ErrIOOrFsyncFailure
	}
	if err := requireAbsentOrEmpty(dataDir); err != nil {
		return err
	}
	if unix.Rename(stage, dataDir) != nil {
		return ErrIOOrFsyncFailure
	}
	published = true
	return fsyncDir(filepath.Dir(dataDir))
}

func requireAbsentOrEmpty(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrUnsafePathOrManifest
	}
	fd, _, err := openOwnedDir(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	names, err := readNames(fd)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return ErrUnsafePathOrManifest
	}
	return nil
}
