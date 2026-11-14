package security

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

type Scanner struct{ Secrets [][]byte }
type ScanOptions struct{ Repo, Stage, Compat string }

type scannerIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Mode   uint32 `json:"mode"`
	Owner  uint32 `json:"owner"`
}
type scannerBinding struct {
	Binary          scannerIdentity `json:"binary"`
	BinarySHA       string          `json:"binary_sha256"`
	BindingIdentity scannerIdentity `json:"binding_identity"`
	Guardian        scannerGuardian `json:"guardian"`
	NativeIdentity  scannerIdentity `json:"native_identity"`
	ProIdentity     scannerIdentity `json:"pro_identity"`
	Repo            string          `json:"repo"`
	RepoIdentity    scannerIdentity `json:"repo_identity"`
	ScannerIdentity scannerIdentity `json:"scanner_identity"`
	Schema          string          `json:"schema"`
	Stage           string          `json:"stage"`
	StageIdentity   scannerIdentity `json:"stage_identity"`
	Suffix          string          `json:"suffix"`
}

type scannerGuardian struct {
	Active      string `json:"active"`
	EUID        string `json:"euid"`
	KernelBirth string `json:"kernel_birth"`
	PGID        string `json:"pgid"`
	PID         string `json:"pid"`
}

func inactiveScannerGuardian() scannerGuardian {
	return scannerGuardian{"0", "0000000000", "00000000000000000000:00000000000000000000", "0000000000", "0000000000"}
}
func scannerPhaseIdentity(stage, mode string, fallback scannerIdentity) (scannerIdentity, error) {
	path := "/private/tmp/codex-proxy-phase0-" + mode + "." + stage[len(stage)-6:]
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		if fallback != (scannerIdentity{}) && (fallback.Mode != syscall.S_IFDIR|0700 || fallback.Owner != uint32(os.Geteuid()) || fallback.Inode == 0) {
			return scannerIdentity{}, ErrScanRejected
		}
		return fallback, nil
	} else if err != nil {
		return scannerIdentity{}, ErrScanRejected
	}
	return scannerIdentityAt(path, true, 0700)
}

func scannerIdentityAt(path string, directory bool, mode uint32) (scannerIdentity, error) {
	var st syscall.Stat_t
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path || !filepath.IsAbs(path) || filepath.Clean(path) != path || syscall.Lstat(path, &st) != nil {
		return scannerIdentity{}, ErrScanRejected
	}
	kind := uint32(syscall.S_IFREG)
	if directory {
		kind = syscall.S_IFDIR
	}
	if uint32(st.Mode)&syscall.S_IFMT != kind || st.Uid != uint32(os.Geteuid()) || mode != 0 && uint32(st.Mode)&07777 != mode || !directory && st.Nlink != 1 {
		return scannerIdentity{}, ErrScanRejected
	}
	return scannerIdentity{uint64(st.Dev), uint64(st.Ino), uint32(st.Mode), st.Uid}, nil
}

func currentScannerBinding(repo, stage, binary string, removed ...scannerIdentity) (scannerBinding, error) {
	var b scannerBinding
	if !regexp.MustCompile(`^/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}$`).MatchString(stage) {
		return b, ErrScanRejected
	}
	suffix := stage[len(stage)-6:]
	if binary != "/private/tmp/codex-proxy-phase0-scanner."+suffix+"/secret-scan" {
		return b, ErrScanRejected
	}
	var err error
	b.ScannerIdentity, err = scannerIdentityAt(filepath.Dir(binary), true, 0700)
	if err != nil {
		return b, err
	}
	if _, err = os.Lstat(filepath.Join(filepath.Dir(binary), "binding.json")); err == nil {
		b.BindingIdentity, err = scannerIdentityAt(filepath.Join(filepath.Dir(binary), "binding.json"), false, 0600)
		if err != nil {
			return b, err
		}
	} else if !os.IsNotExist(err) {
		return b, ErrScanRejected
	}
	b.Binary, err = scannerIdentityAt(binary, false, 0700)
	if err != nil {
		return b, err
	}
	b.RepoIdentity, err = scannerIdentityAt(repo, true, 0)
	if err != nil {
		return b, err
	}
	if len(removed) == 1 {
		if _, err = os.Lstat(stage); !os.IsNotExist(err) || removed[0].Mode != syscall.S_IFDIR|0700 || removed[0].Owner != uint32(os.Geteuid()) || removed[0].Inode == 0 {
			return b, ErrScanRejected
		}
		b.StageIdentity = removed[0]
	} else {
		b.StageIdentity, err = scannerIdentityAt(stage, true, 0700)
		if err != nil {
			return b, err
		}
	}
	f, err := os.OpenFile(binary, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return b, ErrScanIO
	}
	defer f.Close()
	var st syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &st) != nil || uint64(st.Ino) != b.Binary.Inode || uint64(st.Dev) != b.Binary.Device || st.Size < 1 || st.Size > 256<<20 {
		return b, ErrScanRejected
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, 256<<20+1))
	if err != nil || n != st.Size {
		return b, ErrScanIO
	}
	after, err := scannerIdentityAt(binary, false, 0700)
	if err != nil || after != b.Binary {
		return b, ErrScanRejected
	}
	b.BinarySHA = hex.EncodeToString(hash.Sum(nil))
	b.Repo = repo
	b.Stage = stage
	b.Schema = "codex-proxy/phase0-scanner-binding/v1"
	b.Suffix = suffix
	b.Guardian = inactiveScannerGuardian()
	b.NativeIdentity, err = scannerPhaseIdentity(stage, "native", scannerIdentity{})
	if err != nil {
		return b, err
	}
	b.ProIdentity, err = scannerPhaseIdentity(stage, "pro", scannerIdentity{})
	if err != nil {
		return b, err
	}
	return b, nil
}

func ValidateScannerBinding(repo, stage, binary string) error {
	return validateScannerBinding(repo, stage, binary, false)
}

func validateScannerBinding(repo, stage, binary string, removed bool) error {
	dir := filepath.Dir(binary)
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 2 || names[0].Name() != "binding.json" || names[1].Name() != "secret-scan" {
		return ErrScanRejected
	}
	path := filepath.Join(dir, "binding.json")
	id, err := scannerIdentityAt(path, false, 0600)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ErrScanIO
	}
	defer f.Close()
	var st syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &st) != nil || uint64(st.Ino) != id.Inode || uint64(st.Dev) != id.Device || st.Size < 1 || st.Size > 8192 {
		return ErrScanRejected
	}
	b, err := io.ReadAll(io.LimitReader(f, 8193))
	defer clear(b)
	if err != nil {
		return ErrScanIO
	}
	var saved scannerBinding
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&saved) != nil {
		return ErrScanRejected
	}
	var expected scannerBinding
	if removed {
		expected, err = currentScannerBinding(repo, stage, binary, saved.StageIdentity)
	} else {
		expected, err = currentScannerBinding(repo, stage, binary)
	}
	if err != nil {
		return err
	}
	expected.NativeIdentity, err = scannerPhaseIdentity(stage, "native", saved.NativeIdentity)
	if err != nil {
		return err
	}
	expected.ProIdentity, err = scannerPhaseIdentity(stage, "pro", saved.ProIdentity)
	if err != nil {
		return err
	}
	canonical, err := json.Marshal(expected)
	if err != nil {
		return ErrScanInternal
	}
	canonical = append(canonical, '\n')
	if !bytes.Equal(b, canonical) {
		return ErrScanRejected
	}
	after, err := scannerIdentityAt(path, false, 0600)
	if err != nil || after != id {
		return ErrScanRejected
	}
	return nil
}

// ValidateRemovedStageScannerBinding is only for a lifecycle cleanup recovery
// after the lifecycle verifier proves that the stage has already been removed.
func ValidateRemovedStageScannerBinding(repo, stage, binary string) error {
	return validateScannerBinding(repo, stage, binary, true)
}

// ValidateScannerTeardownRecord grants only completion of a prior deletion;
// callers must independently prove lifecycle stage removal before using it.
func ValidateScannerTeardownRecord(repo, stage, binary string) error {
	if !regexp.MustCompile(`^/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}$`).MatchString(stage) {
		return ErrScanRejected
	}
	suffix := stage[len(stage)-6:]
	if binary != "/private/tmp/codex-proxy-phase0-scanner."+suffix+"/secret-scan" {
		return ErrScanRejected
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		return ErrScanRejected
	}
	if _, err := os.Lstat(binary); !os.IsNotExist(err) {
		return ErrScanRejected
	}
	dir := filepath.Dir(binary)
	names, err := os.ReadDir(dir)
	if err != nil || len(names) != 1 || names[0].Name() != "binding.json" {
		return ErrScanRejected
	}
	path := filepath.Join(dir, "binding.json")
	id, err := scannerIdentityAt(path, false, 0600)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ErrScanIO
	}
	defer f.Close()
	var opened syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &opened) != nil || uint64(opened.Dev) != id.Device || uint64(opened.Ino) != id.Inode || opened.Size < 1 || opened.Size > 8192 {
		return ErrScanRejected
	}
	content, err := io.ReadAll(io.LimitReader(f, 8193))
	defer clear(content)
	if err != nil || len(content) > 8192 {
		return ErrScanIO
	}
	var saved scannerBinding
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&saved) != nil {
		return ErrScanRejected
	}
	if saved.Guardian != inactiveScannerGuardian() {
		return ErrScanRejected
	}
	if saved.Binary.Mode != syscall.S_IFREG|0700 || saved.Binary.Owner != uint32(os.Geteuid()) || saved.Binary.Inode == 0 || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(saved.BinarySHA) || saved.StageIdentity.Mode != syscall.S_IFDIR|0700 || saved.StageIdentity.Owner != uint32(os.Geteuid()) || saved.StageIdentity.Inode == 0 {
		return ErrScanRejected
	}
	expected := saved
	expected.Repo = repo
	expected.Stage = stage
	expected.Suffix = suffix
	expected.Schema = "codex-proxy/phase0-scanner-binding/v1"
	expected.BindingIdentity = id
	expected.NativeIdentity, err = scannerPhaseIdentity(stage, "native", saved.NativeIdentity)
	if err != nil {
		return err
	}
	expected.ProIdentity, err = scannerPhaseIdentity(stage, "pro", saved.ProIdentity)
	if err != nil {
		return err
	}
	expected.RepoIdentity, err = scannerIdentityAt(repo, true, 0)
	if err != nil {
		return err
	}
	expected.ScannerIdentity, err = scannerIdentityAt(dir, true, 0700)
	if err != nil {
		return err
	}
	if expected.Binary.Device != expected.ScannerIdentity.Device {
		return ErrScanRejected
	}
	canonical, err := json.Marshal(expected)
	if err != nil {
		return ErrScanInternal
	}
	canonical = append(canonical, '\n')
	if !bytes.Equal(canonical, content) {
		return ErrScanRejected
	}
	after, err := scannerIdentityAt(path, false, 0600)
	if err != nil || after != id {
		return ErrScanRejected
	}
	return nil
}

var ErrScanRejected = errors.New("invalid_input")
var ErrSecretDetected = errors.New("detected")
var ErrScanIO = errors.New("io_failure")
var ErrScanCanceled = errors.New("canceled")
var ErrScanInternal = errors.New("internal_failure")

// R24 durable Phase 0 lifecycle journal. A separate sibling record binds the
// physical repo/stage/scanner/binary/binding identities and moves through a
// closed, idempotent, durably-fsynced state machine so a crash between
// scanner binding and teardown never leaves an ambiguous shape that could be
// mistaken for a historical unbound Task 1 stage.
type ScannerLifecycleState string

const (
	ScannerPreparing    ScannerLifecycleState = "preparing"
	ScannerBound        ScannerLifecycleState = "bound"
	ScannerScanPassed   ScannerLifecycleState = "scan_passed"
	ScannerStageRemoved ScannerLifecycleState = "stage_removed"
	ScannerTombstoned   ScannerLifecycleState = "scanner_tombstoned"
)

const scannerLifecycleSchema = "codex-proxy/phase0-scanner-lifecycle/v1"

// ErrScannerRecoveryRequired means an operation refused to guess: the caller
// must resolve the ambiguous on-disk shape by hand before retrying. It never
// accompanies a destructive action.
var ErrScannerRecoveryRequired = errors.New("recovery_required")

type scannerLifecycleRecord struct {
	Schema          string                `json:"schema"`
	Suffix          string                `json:"suffix"`
	Repo            string                `json:"repo"`
	Stage           string                `json:"stage"`
	Binary          string                `json:"binary"`
	State           ScannerLifecycleState `json:"state"`
	JournalIdentity scannerIdentity       `json:"journal_identity"`
	RepoIdentity    scannerIdentity       `json:"repo_identity"`
	StageIdentity   scannerIdentity       `json:"stage_identity"`
	ScannerIdentity scannerIdentity       `json:"scanner_identity"`
	BinaryIdentity  scannerIdentity       `json:"binary_identity"`
	BinarySHA       string                `json:"binary_sha256"`
	BindingIdentity scannerIdentity       `json:"binding_identity"`
}

func scannerLifecycleSuffix(stage string) (string, error) {
	if !regexp.MustCompile(`^/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}$`).MatchString(stage) {
		return "", ErrScanRejected
	}
	return stage[len(stage)-6:], nil
}

func scannerLifecycleJournalPath(suffix string) string {
	return "/private/tmp/codex-proxy-phase0-lifecycle." + suffix
}

func scannerLifecycleTombstonePath(suffix string) string {
	return "/private/tmp/codex-proxy-phase0-scanner-tombstone." + suffix
}

func scannerLifecycleFault(fault func(string) error, name string) error {
	if fault == nil {
		return nil
	}
	return fault(name)
}

// scannerBinaryDigest holds the identity+SHA-256 computation shared by the
// live binding path and the tombstoned-copy re-validation path.
func scannerBinaryDigest(path string) (scannerIdentity, string, error) {
	id, err := scannerIdentityAt(path, false, 0700)
	if err != nil {
		return scannerIdentity{}, "", err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return id, "", ErrScanIO
	}
	defer f.Close()
	var st syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &st) != nil || uint64(st.Ino) != id.Inode || uint64(st.Dev) != id.Device || st.Size < 1 || st.Size > 256<<20 {
		return id, "", ErrScanRejected
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, 256<<20+1))
	if err != nil || n != st.Size {
		return id, "", ErrScanIO
	}
	after, err := scannerIdentityAt(path, false, 0700)
	if err != nil || after != id {
		return id, "", ErrScanRejected
	}
	return id, hex.EncodeToString(hash.Sum(nil)), nil
}

// expectedScannerLifecycleRecord re-derives the canonical record a valid
// journal must contain for the given target state, cross-checking live
// filesystem identity wherever the referenced object is still expected to
// exist and falling back to the frozen prior value once it is not. Any
// substitution, drift, or premature/missing removal fails closed here.
func expectedScannerLifecycleRecord(repo, stage, binary string, state ScannerLifecycleState, journalIdentity, priorStage, priorScanner, priorBinary, priorBinding scannerIdentity, priorSHA string) (scannerLifecycleRecord, error) {
	suffix, err := scannerLifecycleSuffix(stage)
	if err != nil {
		return scannerLifecycleRecord{}, err
	}
	rec := scannerLifecycleRecord{
		Schema:          scannerLifecycleSchema,
		Suffix:          suffix,
		Repo:            repo,
		Stage:           stage,
		Binary:          binary,
		State:           state,
		JournalIdentity: journalIdentity,
	}
	rec.RepoIdentity, err = scannerIdentityAt(repo, true, 0)
	if err != nil {
		return rec, err
	}
	scannerDir := filepath.Dir(binary)
	switch state {
	case ScannerPreparing:
		// Nothing else is created yet; every other identity stays zero.
	case ScannerBound, ScannerScanPassed:
		if rec.StageIdentity, err = scannerIdentityAt(stage, true, 0700); err != nil {
			return rec, err
		}
		if rec.ScannerIdentity, err = scannerIdentityAt(scannerDir, true, 0700); err != nil {
			return rec, err
		}
		if rec.BinaryIdentity, rec.BinarySHA, err = scannerBinaryDigest(binary); err != nil {
			return rec, err
		}
		if rec.BindingIdentity, err = scannerIdentityAt(filepath.Join(scannerDir, "binding.json"), false, 0600); err != nil {
			return rec, err
		}
	case ScannerStageRemoved:
		if _, e := os.Lstat(stage); !os.IsNotExist(e) {
			return rec, ErrScanRejected
		}
		rec.StageIdentity = priorStage
		if rec.ScannerIdentity, err = scannerIdentityAt(scannerDir, true, 0700); err != nil {
			return rec, err
		}
		if rec.BinaryIdentity, rec.BinarySHA, err = scannerBinaryDigest(binary); err != nil {
			return rec, err
		}
		if rec.BindingIdentity, err = scannerIdentityAt(filepath.Join(scannerDir, "binding.json"), false, 0600); err != nil {
			return rec, err
		}
	case ScannerTombstoned:
		if _, e := os.Lstat(stage); !os.IsNotExist(e) {
			return rec, ErrScanRejected
		}
		if _, e := os.Lstat(scannerDir); !os.IsNotExist(e) {
			return rec, ErrScanRejected
		}
		tombstone := scannerLifecycleTombstonePath(suffix)
		rec.StageIdentity = priorStage
		if rec.ScannerIdentity, err = scannerIdentityAt(tombstone, true, 0700); err != nil {
			return rec, err
		}
		if rec.ScannerIdentity != priorScanner {
			return rec, ErrScanRejected
		}
		names, e := os.ReadDir(tombstone)
		if e != nil || len(names) != 2 || names[0].Name() != "binding.json" || names[1].Name() != "secret-scan" {
			return rec, ErrScanRejected
		}
		if rec.BinaryIdentity, rec.BinarySHA, err = scannerBinaryDigest(filepath.Join(tombstone, "secret-scan")); err != nil {
			return rec, err
		}
		if rec.BinaryIdentity != priorBinary || rec.BinarySHA != priorSHA {
			return rec, ErrScanRejected
		}
		if rec.BindingIdentity, err = scannerIdentityAt(filepath.Join(tombstone, "binding.json"), false, 0600); err != nil {
			return rec, err
		}
		if rec.BindingIdentity != priorBinding {
			return rec, ErrScanRejected
		}
	default:
		return rec, ErrScanRejected
	}
	return rec, nil
}

// rewriteScannerLifecycle durably publishes rec as the new journal content
// via create-pending -> fsync -> atomic rename -> parent fsync, invoking
// fault at each named boundary so callers can prove every step is replayable.
func rewriteScannerLifecycle(stage string, rec scannerLifecycleRecord, fault func(string) error) error {
	suffix, err := scannerLifecycleSuffix(stage)
	if err != nil {
		return err
	}
	journalPath := scannerLifecycleJournalPath(suffix)
	pendingPath := journalPath + ".pending"
	_ = os.Remove(pendingPath)
	if e := scannerLifecycleFault(fault, "before-journal-write"); e != nil {
		return e
	}
	f, err := os.OpenFile(pendingPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return ErrScanIO
	}
	var pst syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &pst) != nil {
		f.Close()
		_ = os.Remove(pendingPath)
		return ErrScanIO
	}
	rec.JournalIdentity = scannerIdentity{uint64(pst.Dev), uint64(pst.Ino), uint32(pst.Mode), pst.Uid}
	content, err := json.Marshal(rec)
	if err != nil {
		f.Close()
		_ = os.Remove(pendingPath)
		return ErrScanInternal
	}
	content = append(content, '\n')
	_, writeErr := f.Write(content)
	if writeErr != nil {
		f.Close()
		_ = os.Remove(pendingPath)
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "before-journal-file-fsync"); e != nil {
		// Simulated crash: leave the pending file exactly as a real crash
		// would (only close our own fd so the long-lived test process does
		// not leak it); the next call's leading cleanup self-heals it.
		f.Close()
		return e
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil || closeErr != nil {
		_ = os.Remove(pendingPath)
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "before-journal-rename"); e != nil {
		return e
	}
	if os.Rename(pendingPath, journalPath) != nil {
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "after-journal-rename"); e != nil {
		return e
	}
	if e := scannerLifecycleFault(fault, "before-journal-parent-fsync"); e != nil {
		return e
	}
	parent, err := os.Open("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	defer parent.Close()
	if parent.Sync() != nil {
		return ErrScanIO
	}
	return nil
}

// parseScannerLifecycle reads and self-validates the journal (identity,
// schema, closed state enum) without cross-checking live filesystem state
// for the referenced scanner/stage objects. Recovery code that must reason
// about a partially-applied transition uses this narrower parse; ordinary
// callers use readScannerLifecycle below.
func parseScannerLifecycle(repo, stage, binary string) (scannerLifecycleRecord, error) {
	var rec scannerLifecycleRecord
	suffix, err := scannerLifecycleSuffix(stage)
	if err != nil {
		return rec, err
	}
	expectedBinary := "/private/tmp/codex-proxy-phase0-scanner." + suffix + "/secret-scan"
	if binary != expectedBinary {
		return rec, ErrScanRejected
	}
	path := scannerLifecycleJournalPath(suffix)
	id, err := scannerIdentityAt(path, false, 0600)
	if err != nil {
		return rec, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return rec, ErrScanIO
	}
	defer f.Close()
	var st syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &st) != nil || uint64(st.Ino) != id.Inode || uint64(st.Dev) != id.Device || st.Size < 1 || st.Size > 8192 {
		return rec, ErrScanRejected
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(raw) > 8192 {
		return rec, ErrScanIO
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rec) != nil {
		return scannerLifecycleRecord{}, ErrScanRejected
	}
	switch rec.State {
	case ScannerPreparing, ScannerBound, ScannerScanPassed, ScannerStageRemoved, ScannerTombstoned:
	default:
		return scannerLifecycleRecord{}, ErrScanRejected
	}
	if rec.JournalIdentity != id || rec.Repo != repo || rec.Stage != stage || rec.Binary != binary || rec.Suffix != suffix || rec.Schema != scannerLifecycleSchema {
		return scannerLifecycleRecord{}, ErrScanRejected
	}
	after, err := scannerIdentityAt(path, false, 0600)
	if err != nil || after != id {
		return scannerLifecycleRecord{}, ErrScanRejected
	}
	return rec, nil
}

// readScannerLifecycle additionally requires the record to exactly match a
// fresh canonical re-derivation of live filesystem state for its state.
func readScannerLifecycle(repo, stage, binary string) (scannerLifecycleRecord, error) {
	rec, err := parseScannerLifecycle(repo, stage, binary)
	if err != nil {
		return rec, err
	}
	if rec.State == ScannerBound || rec.State == ScannerScanPassed || rec.State == ScannerStageRemoved {
		names, e := os.ReadDir(filepath.Dir(binary))
		if e != nil || len(names) != 2 || names[0].Name() != "binding.json" || names[1].Name() != "secret-scan" {
			return rec, ErrScanRejected
		}
	}
	expected, err := expectedScannerLifecycleRecord(repo, stage, binary, rec.State, rec.JournalIdentity, rec.StageIdentity, rec.ScannerIdentity, rec.BinaryIdentity, rec.BindingIdentity, rec.BinarySHA)
	if err != nil {
		return rec, err
	}
	canonical, err := json.Marshal(expected)
	if err != nil {
		return rec, ErrScanInternal
	}
	canonical = append(canonical, '\n')
	raw, err := os.ReadFile(scannerLifecycleJournalPath(rec.Suffix))
	if err != nil {
		return rec, ErrScanIO
	}
	if !bytes.Equal(canonical, raw) {
		return rec, ErrScanRejected
	}
	return rec, nil
}

// ReadScannerLifecycle reports the durable, fully-validated lifecycle state
// for the exact repo/stage/binary identity, or an error if no valid journal
// is held for it (including simple absence, which is never treated as an
// implicit historical-unbound state by this function's callers).
func ReadScannerLifecycle(repo, stage, binary string) (ScannerLifecycleState, error) {
	rec, err := readScannerLifecycle(repo, stage, binary)
	if err != nil {
		return "", err
	}
	return rec.State, nil
}

// PrepareScannerLifecycle creates the journal in its initial preparing state
// before the scanner directory, binary, or binding exist. It must run before
// BindScanner and before any Task 3 stage publication.
func PrepareScannerLifecycle(repo, stage, binary string) error {
	suffix, err := scannerLifecycleSuffix(stage)
	if err != nil {
		return err
	}
	expectedBinary := "/private/tmp/codex-proxy-phase0-scanner." + suffix + "/secret-scan"
	if binary != expectedBinary {
		return ErrScanRejected
	}
	journalPath := scannerLifecycleJournalPath(suffix)
	if _, e := os.Lstat(journalPath); !os.IsNotExist(e) {
		return ErrScanRejected
	}
	if _, e := os.Lstat(journalPath + ".pending"); !os.IsNotExist(e) {
		return ErrScanRejected
	}
	rec := scannerLifecycleRecord{
		Schema: scannerLifecycleSchema,
		Suffix: suffix,
		Repo:   repo,
		Stage:  stage,
		Binary: binary,
		State:  ScannerPreparing,
	}
	if rec.RepoIdentity, err = scannerIdentityAt(repo, true, 0); err != nil {
		return err
	}
	if err = rewriteScannerLifecycle(stage, rec, nil); err != nil {
		return err
	}
	_, err = readScannerLifecycle(repo, stage, binary)
	return err
}

func lstatExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func scannerFilesIdentical(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, ErrScanIO
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, ErrScanIO
	}
	if os.SameFile(sa, sb) {
		return true, nil
	}
	if sa.Size() != sb.Size() || sa.Size() > 8192 {
		return false, nil
	}
	ca, err := os.ReadFile(a)
	if err != nil {
		return false, ErrScanIO
	}
	cb, err := os.ReadFile(b)
	if err != nil {
		return false, ErrScanIO
	}
	return bytes.Equal(ca, cb), nil
}

// publishScannerBindingPending performs the atomic pending -> binding.json
// rename plus scanner-directory fsync, replacing the old link/unlink publish.
func publishScannerBindingPending(scannerDir string, b scannerBinding, fault func(string) error) error {
	dir, err := os.OpenRoot(scannerDir)
	if err != nil {
		return ErrScanIO
	}
	defer dir.Close()
	f, err := dir.OpenFile(".binding.pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return ErrScanIO
	}
	var pending syscall.Stat_t
	if syscall.Fstat(int(f.Fd()), &pending) != nil {
		f.Close()
		_ = dir.Remove(".binding.pending")
		return ErrScanIO
	}
	b.BindingIdentity = scannerIdentity{uint64(pending.Dev), uint64(pending.Ino), uint32(pending.Mode), pending.Uid}
	content, err := json.Marshal(b)
	if err != nil {
		f.Close()
		_ = dir.Remove(".binding.pending")
		return ErrScanInternal
	}
	content = append(content, '\n')
	_, writeErr := f.Write(content)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = dir.Remove(".binding.pending")
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "before-binding-rename"); e != nil {
		// Simulated crash: leave .binding.pending in place, matching what a
		// real crash at this exact point would leave for reconciliation.
		return e
	}
	if dir.Rename(".binding.pending", "binding.json") != nil {
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "after-binding-rename"); e != nil {
		return e
	}
	return nil
}

// bindScanner publishes binding.json (reconciling only the exact crash
// shapes below) and then transitions the journal preparing -> bound. It is
// the enhanced form of the original hardlink-based BindScanner.
func bindScanner(repo, stage, binary string, fault func(string) error) error {
	current, err := readScannerLifecycle(repo, stage, binary)
	if err != nil {
		return err
	}
	if current.State == ScannerBound {
		if ValidateScannerBinding(repo, stage, binary) != nil {
			return ErrScanRejected
		}
		return nil
	}
	if current.State != ScannerPreparing {
		return ErrScanRejected
	}

	// currentScannerBinding is deliberately NOT called here: while a stale
	// binding.json is still hardlinked to .binding.pending (the
	// equivalent-both crash shape), its Nlink is transiently 2, which
	// scannerIdentityAt correctly rejects. It is only safe to inspect a live
	// binding.json once the pending/binding reconciliation below has run.
	scannerDir := filepath.Dir(binary)
	names, err := os.ReadDir(scannerDir)
	if err != nil {
		return ErrScanRejected
	}
	hasBinary := false
	for _, n := range names {
		switch n.Name() {
		case "secret-scan":
			hasBinary = true
		case ".binding.pending", "binding.json":
			// Reconciled explicitly below.
		default:
			return ErrScanRejected
		}
	}
	if !hasBinary {
		return ErrScanRejected
	}
	pendingPath := filepath.Join(scannerDir, ".binding.pending")
	bindingPath := filepath.Join(scannerDir, "binding.json")
	pendingExists, bindingExists := lstatExists(pendingPath), lstatExists(bindingPath)

	switch {
	case !pendingExists && !bindingExists:
		if len(names) != 1 || names[0].Name() != "secret-scan" {
			return ErrScanRejected
		}
		b, berr := currentScannerBinding(repo, stage, binary)
		if berr != nil {
			return berr
		}
		if err = publishScannerBindingPending(scannerDir, b, fault); err != nil {
			return err
		}
	case pendingExists && !bindingExists:
		if os.Remove(pendingPath) != nil {
			return ErrScanIO
		}
		b, berr := currentScannerBinding(repo, stage, binary)
		if berr != nil {
			return berr
		}
		if err = publishScannerBindingPending(scannerDir, b, fault); err != nil {
			return err
		}
	case !pendingExists && bindingExists:
		// Interrupted after the rename already completed; binding.json is
		// already authoritative, validated below.
	case pendingExists && bindingExists:
		identical, ierr := scannerFilesIdentical(pendingPath, bindingPath)
		if ierr != nil {
			return ierr
		}
		if !identical {
			return ErrScanRejected
		}
		if os.Remove(pendingPath) != nil {
			return ErrScanIO
		}
	}

	parent, err := os.Open(scannerDir)
	if err != nil {
		return ErrScanIO
	}
	syncErr := parent.Sync()
	parent.Close()
	if syncErr != nil {
		return ErrScanIO
	}
	if ValidateScannerBinding(repo, stage, binary) != nil {
		return ErrScanRejected
	}

	next, err := expectedScannerLifecycleRecord(repo, stage, binary, ScannerBound, current.JournalIdentity, scannerIdentity{}, scannerIdentity{}, scannerIdentity{}, scannerIdentity{}, "")
	if err != nil {
		return err
	}
	if err = rewriteScannerLifecycle(stage, next, fault); err != nil {
		return err
	}
	final, err := readScannerLifecycle(repo, stage, binary)
	if err != nil || final.State != ScannerBound {
		return ErrScanRejected
	}
	return nil
}

// BindScanner is the production, non-fault-injected entrypoint.
func BindScanner(repo, stage, binary string) error {
	return bindScanner(repo, stage, binary, nil)
}

// transitionScannerLifecycle intentionally reads the CURRENT record with the
// lighter parseScannerLifecycle (self-consistency only), not the strict
// live-cross-validating readScannerLifecycle: for example the scan_passed ->
// stage_removed transition is called exactly because the stage has just been
// removed, so validating the *current* scan_passed record against live state
// (which still expects the stage to exist) would wrongly reject the call.
// expectedScannerLifecycleRecord below independently enforces every live
// precondition the TARGET state actually requires.
func transitionScannerLifecycle(repo, stage, binary string, from, to ScannerLifecycleState, fault func(string) error) error {
	current, err := parseScannerLifecycle(repo, stage, binary)
	if err != nil {
		return err
	}
	if current.State == to {
		return nil
	}
	if current.State != from {
		return ErrScanRejected
	}
	next, err := expectedScannerLifecycleRecord(repo, stage, binary, to, current.JournalIdentity, current.StageIdentity, current.ScannerIdentity, current.BinaryIdentity, current.BindingIdentity, current.BinarySHA)
	if err != nil {
		return err
	}
	return rewriteScannerLifecycle(stage, next, fault)
}

func markScannerScanPassed(repo, stage, binary string, fault func(string) error) error {
	return transitionScannerLifecycle(repo, stage, binary, ScannerBound, ScannerScanPassed, fault)
}

// MarkScannerScanPassed records that the mandatory final bound scan
// succeeded, before any stage removal proceeds.
func MarkScannerScanPassed(repo, stage, binary string) error {
	return markScannerScanPassed(repo, stage, binary, nil)
}

// MarkScannerStageRemoved requires scan_passed and that the stage has
// already been removed from disk by the Task 1 lifecycle call.
func MarkScannerStageRemoved(repo, stage, binary string) error {
	return transitionScannerLifecycle(repo, stage, binary, ScannerScanPassed, ScannerStageRemoved, nil)
}

// tombstoneScanner atomically renames the whole still-bound scanner
// directory to its sibling tombstone path, tolerating a retry after the
// rename already completed but before the journal recorded it.
func tombstoneScanner(repo, stage, binary string, fault func(string) error) error {
	parsed, err := parseScannerLifecycle(repo, stage, binary)
	if err != nil {
		return err
	}
	if parsed.State == ScannerTombstoned {
		if _, err = readScannerLifecycle(repo, stage, binary); err != nil {
			return err
		}
		return nil
	}
	if parsed.State != ScannerStageRemoved {
		return ErrScanRejected
	}
	scannerDir := filepath.Dir(binary)
	tombstone := scannerLifecycleTombstonePath(parsed.Suffix)
	alreadyRenamed := false
	if sid, serr := scannerIdentityAt(scannerDir, true, 0700); serr == nil {
		if sid != parsed.ScannerIdentity {
			return ErrScanRejected
		}
		if _, err = readScannerLifecycle(repo, stage, binary); err != nil {
			return err
		}
	} else if _, terr := os.Lstat(scannerDir); os.IsNotExist(terr) {
		tid, terr2 := scannerIdentityAt(tombstone, true, 0700)
		if terr2 != nil || tid != parsed.ScannerIdentity {
			return ErrScanRejected
		}
		alreadyRenamed = true
	} else {
		return ErrScanRejected
	}

	if !alreadyRenamed {
		if e := scannerLifecycleFault(fault, "before-tombstone-rename"); e != nil {
			return e
		}
		tmpRoot, rerr := os.OpenRoot("/private/tmp")
		if rerr != nil {
			return ErrScanIO
		}
		rerr = tmpRoot.Rename(filepath.Base(scannerDir), filepath.Base(tombstone))
		tmpRoot.Close()
		if rerr != nil {
			return ErrScanIO
		}
		if e := scannerLifecycleFault(fault, "after-tombstone-rename"); e != nil {
			return e
		}
	}
	if e := scannerLifecycleFault(fault, "before-tombstone-parent-fsync"); e != nil {
		return e
	}
	parent, err := os.Open("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	syncErr := parent.Sync()
	parent.Close()
	if syncErr != nil {
		return ErrScanIO
	}
	next, err := expectedScannerLifecycleRecord(repo, stage, binary, ScannerTombstoned, parsed.JournalIdentity, parsed.StageIdentity, parsed.ScannerIdentity, parsed.BinaryIdentity, parsed.BindingIdentity, parsed.BinarySHA)
	if err != nil {
		return err
	}
	return rewriteScannerLifecycle(stage, next, fault)
}

// TombstoneScanner is the production, non-fault-injected entrypoint.
func TombstoneScanner(repo, stage, binary string) error {
	return tombstoneScanner(repo, stage, binary, nil)
}

// finalizeScannerLifecycle deletes the tombstone's contents through held,
// FD-relative, no-follow operations, then the tombstone directory, then the
// journal itself last, fsyncing the parent after each removal. Each unlink
// is independently skippable so a retry after a partial teardown is safe.
func finalizeScannerLifecycle(repo, stage, binary string, fault func(string) error) error {
	suffix, serr := scannerLifecycleSuffix(stage)
	if serr != nil {
		return serr
	}
	journalPath := scannerLifecycleJournalPath(suffix)
	tombstone := scannerLifecycleTombstonePath(suffix)
	if _, jerr := os.Lstat(journalPath); os.IsNotExist(jerr) {
		// A retry after the journal's own unlink already completed (the
		// final destructive step) is a clean, idempotent no-op — unless a
		// tombstone somehow still exists, which is never a shape this
		// sequence can produce and must fail closed instead of guessing.
		if _, terr := os.Lstat(tombstone); os.IsNotExist(terr) {
			return nil
		}
		return ErrScanRejected
	}
	parsed, err := parseScannerLifecycle(repo, stage, binary)
	if err != nil {
		return err
	}
	if parsed.State != ScannerTombstoned {
		return ErrScanRejected
	}
	// Every step below is independently skippable: a retry after a prior
	// call already completed some of them (up to and including removing the
	// tombstone directory itself) must still finish the remainder.
	if _, lerr := os.Lstat(tombstone); lerr == nil {
		tid, terr := scannerIdentityAt(tombstone, true, 0700)
		if terr != nil || tid != parsed.ScannerIdentity {
			return ErrScanRejected
		}
		dir, derr := os.OpenRoot(tombstone)
		if derr != nil {
			return ErrScanIO
		}
		names, nerr := os.ReadDir(tombstone)
		if nerr != nil {
			dir.Close()
			return ErrScanRejected
		}
		hasBinding, hasBinary := false, false
		for _, n := range names {
			switch n.Name() {
			case "binding.json":
				hasBinding = true
			case "secret-scan":
				hasBinary = true
			default:
				dir.Close()
				return ErrScanRejected
			}
		}
		if hasBinding {
			id, e := scannerIdentityAt(filepath.Join(tombstone, "binding.json"), false, 0600)
			if e != nil || id != parsed.BindingIdentity {
				dir.Close()
				return ErrScanRejected
			}
		}
		if hasBinary {
			id, e := scannerIdentityAt(filepath.Join(tombstone, "secret-scan"), false, 0700)
			if e != nil || id != parsed.BinaryIdentity {
				dir.Close()
				return ErrScanRejected
			}
		}
		if hasBinding {
			if e := scannerLifecycleFault(fault, "before-tombstone-unlink-binding"); e != nil {
				dir.Close()
				return e
			}
			if dir.Remove("binding.json") != nil {
				dir.Close()
				return ErrScanIO
			}
		}
		if hasBinary {
			if e := scannerLifecycleFault(fault, "before-tombstone-unlink-secret-scan"); e != nil {
				dir.Close()
				return e
			}
			if dir.Remove("secret-scan") != nil {
				dir.Close()
				return ErrScanIO
			}
		}
		dir.Close()
		if e := scannerLifecycleFault(fault, "before-tombstone-rmdir"); e != nil {
			return e
		}
		tmpRoot, terr2 := os.OpenRoot("/private/tmp")
		if terr2 != nil {
			return ErrScanIO
		}
		rerr := tmpRoot.Remove(filepath.Base(tombstone))
		tmpRoot.Close()
		if rerr != nil {
			return ErrScanIO
		}
		if e := scannerLifecycleFault(fault, "before-tombstone-rmdir-parent-fsync"); e != nil {
			return e
		}
	} else if !os.IsNotExist(lerr) {
		return ErrScanRejected
	}
	parent, err := os.Open("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	syncErr := parent.Sync()
	parent.Close()
	if syncErr != nil {
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "before-journal-unlink"); e != nil {
		return e
	}
	jid, err := scannerIdentityAt(journalPath, false, 0600)
	if err != nil || jid != parsed.JournalIdentity {
		return ErrScanRejected
	}
	tmpRoot2, err := os.OpenRoot("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	rerr2 := tmpRoot2.Remove(filepath.Base(journalPath))
	tmpRoot2.Close()
	if rerr2 != nil {
		return ErrScanIO
	}
	if e := scannerLifecycleFault(fault, "before-journal-unlink-parent-fsync"); e != nil {
		return e
	}
	parent2, err := os.Open("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	syncErr2 := parent2.Sync()
	parent2.Close()
	if syncErr2 != nil {
		return ErrScanIO
	}
	return nil
}

// FinalizeScannerLifecycle is the production, non-fault-injected entrypoint.
func FinalizeScannerLifecycle(repo, stage, binary string) error {
	return finalizeScannerLifecycle(repo, stage, binary, nil)
}

// AbandonScannerPreparation removes a preparing-state journal that never
// progressed to bound, but only when every referenced path is genuinely
// still absent; otherwise it leaves the journal in place and asks for manual
// recovery rather than guessing.
func AbandonScannerPreparation(repo, stage, binary string) error {
	parsed, err := parseScannerLifecycle(repo, stage, binary)
	if err != nil {
		return err
	}
	if parsed.State != ScannerPreparing {
		return ErrScannerRecoveryRequired
	}
	suffix := parsed.Suffix
	for _, p := range []string{
		stage,
		filepath.Dir(binary),
		scannerLifecycleTombstonePath(suffix),
		"/private/tmp/codex-proxy-phase0-native." + suffix,
		"/private/tmp/codex-proxy-phase0-pro." + suffix,
	} {
		if _, e := os.Lstat(p); !os.IsNotExist(e) {
			return ErrScannerRecoveryRequired
		}
	}
	journalPath := scannerLifecycleJournalPath(suffix)
	jid, err := scannerIdentityAt(journalPath, false, 0600)
	if err != nil || jid != parsed.JournalIdentity {
		return ErrScannerRecoveryRequired
	}
	tmpRoot, err := os.OpenRoot("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	rerr := tmpRoot.Remove(filepath.Base(journalPath))
	tmpRoot.Close()
	if rerr != nil {
		return ErrScanIO
	}
	parent, err := os.Open("/private/tmp")
	if err != nil {
		return ErrScanIO
	}
	syncErr := parent.Sync()
	parent.Close()
	if syncErr != nil {
		return ErrScanIO
	}
	return nil
}

// ScanBytes borrows memory from its owner. It retains no bytes or matches.
func (s Scanner) ScanBytes(ctx context.Context, b []byte) error {
	if ctx.Err() != nil {
		return ErrScanCanceled
	}
	if len(b) > 16<<20 {
		return ErrScanRejected
	}
	for _, secret := range s.Secrets {
		if len(secret) > 0 && bytes.Contains(b, secret) {
			return ErrSecretDetected
		}
	}
	word := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
	}
	for _, at := range regexp.MustCompile(`cdx_[A-Za-z0-9_-]{32}`).FindAllIndex(b, -1) {
		if (at[0] == 0 || !word(b[at[0]-1])) && (at[1] == len(b) || !word(b[at[1]])) {
			return ErrSecretDetected
		}
	}
	for _, pattern := range []string{`sk-ant-[A-Za-z0-9_-]{20,}`, `eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`, `SCANNER_SYNTHETIC_CANARY_[a-f0-9]{8,}`, `-----BEGIN [A-Z ]*PRIVATE KEY-----`, `(?i)\b(?:authorization:\s*bearer|api[_-]?key\s*=)\s*[A-Za-z0-9_-]{20,}`} {
		matched, err := regexp.Match(pattern, b)
		if err != nil {
			return ErrScanRejected
		}
		if matched {
			return ErrSecretDetected
		}
	}
	if json.Valid(b) {
		// Lexical views avoid decoding credentials into immutable Go strings.
		for i := 0; i < len(b); i++ {
			if b[i] != '"' {
				continue
			}
			start := i
			i++
			for b[i] != '"' {
				if b[i] == '\\' {
					i++
				}
				i++
			}
			key := b[start : i+1]
			next := i + 1
			for next < len(b) && bytes.ContainsRune([]byte(" \r\n\t"), rune(b[next])) {
				next++
			}
			if next >= len(b) || b[next] != ':' {
				continue
			}
			if bytes.ContainsRune(key, '\\') {
				return ErrScanRejected
			}
			credential := false
			for _, name := range []string{`"access_token"`, `"refresh_token"`, `"id_token"`, `"api_key"`, `"openai_api_key"`, `"account_id"`} {
				credential = credential || bytes.EqualFold(key, []byte(name))
			}
			if !credential {
				continue
			}
			next++
			for bytes.ContainsRune([]byte(" \r\n\t"), rune(b[next])) {
				next++
			}
			if bytes.HasPrefix(b[next:], []byte("null")) || bytes.HasPrefix(b[next:], []byte(`""`)) || bytes.HasPrefix(b[next:], []byte(`"[REDACTED]"`)) {
				continue
			}
			return ErrSecretDetected
		}
	}
	return nil
}

func (s Scanner) Scan(ctx context.Context, o ScanOptions) (err error) {
	defer func() {
		if recover() != nil {
			err = ErrScanInternal
		}
	}()
	if o.Repo == "" {
		return ErrScanRejected
	}
	for index, path := range []string{o.Repo, o.Stage, o.Compat} {
		if path == "" {
			continue
		}
		if err = s.scanTree(ctx, path, index == 0); err != nil {
			return err
		}
	}
	return nil
}

func (s Scanner) scanTree(ctx context.Context, path string, sourceFixtures bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrScanRejected
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path {
		return ErrScanRejected
	}
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() {
		return ErrScanRejected
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return ErrScanRejected
	}
	defer root.Close()
	total := int64(0)
	err = boundedScannerWalk(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ErrScanCanceled
		}
		if walkErr != nil {
			return ErrScanIO
		}
		if entry.IsDir() {
			if name == ".git" || name == ".superpowers" {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return ErrScanRejected
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > 16<<20 {
			return ErrScanRejected
		}
		total += info.Size()
		if total > 256<<20 {
			return ErrScanRejected
		}
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return ErrScanRejected
		}
		return func() error {
			defer f.Close()
			current, err := f.Stat()
			if err != nil || !current.Mode().IsRegular() || !os.SameFile(info, current) || current.Size() != info.Size() {
				return ErrScanRejected
			}
			b, err := io.ReadAll(io.LimitReader(f, 16<<20+1))
			defer clear(b)
			if err != nil || int64(len(b)) != info.Size() {
				return ErrScanRejected
			}
			if sourceFixtures {
				maskFrozenScannerFixture(name, b)
			}
			if err = s.ScanBytes(ctx, b); err != nil {
				return err
			}
			current, err = root.Lstat(name)
			if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
				return ErrScanRejected
			}
			return nil
		}()
	})
	if err != nil {
		return err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		return ErrScanRejected
	}
	physical, err = filepath.EvalSymlinks(path)
	if err != nil || physical != path || strings.HasPrefix(path, "/tmp/") || strings.HasPrefix(path, "/var/") {
		return ErrScanRejected
	}
	return nil
}

// Task-3 review ruling R20: these public fixture spans predate the scanner.
// Neither file names alone nor a test-directory pattern grant an exception.
// Any whole-file drift disables the mask; Task 16 can mechanically split the
// literals and remove this content-addressed compatibility table.
func maskFrozenScannerFixture(name string, b []byte) {
	type span struct {
		name, sha      string
		offset, length int
	}
	for _, s := range []span{
		{"internal/acceptance/controller_test.go", "98452a535b9a929644ba704524c3fb422339a15ba7947cc51f02f4ce7e0bd01c", 160, 36},
		{"internal/httpserver/handler_test.go", "6df98ab4147ba15cbb7b8deaaea1107c506523174f4f4c80f1002088267edf79", 7757, 36},
		{"internal/phase0/redact_test.go", "8d35d11ee93b818851673d9e7d67cdbfb8e427481f4af6cc9b63aad8777fc56c", 1781, 53},
	} {
		if name != s.name || s.offset < 0 || s.length < 1 || s.offset+s.length > len(b) {
			continue
		}
		digest := sha256.Sum256(b)
		if hex.EncodeToString(digest[:]) == s.sha {
			clear(b[s.offset : s.offset+s.length])
		}
	}
}

// Directory batches, recursion depth, entry count and file bytes all have
// independent limits. WalkDir's whole-directory allocation is not used here.
func boundedScannerWalk(root *os.Root, visit fs.WalkDirFunc) error {
	count := 0
	var walk func(string, int) error
	walk = func(name string, depth int) error {
		count++
		if depth > 64 || count > 32768 {
			return ErrScanRejected
		}
		info, err := root.Lstat(name)
		if err != nil {
			return ErrScanIO
		}
		err = visit(name, fs.FileInfoToDirEntry(info), nil)
		if err == fs.SkipDir && info.IsDir() {
			return nil
		}
		if err != nil || !info.IsDir() {
			return err
		}
		dir, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return ErrScanIO
		}
		defer dir.Close()
		opened, err := dir.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return ErrScanRejected
		}
		for {
			entries, readErr := dir.ReadDir(128)
			for _, entry := range entries {
				if err = walk(filepath.Join(name, entry.Name()), depth+1); err != nil {
					return err
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return ErrScanIO
			}
		}
		after, err := root.Lstat(name)
		if err != nil || !os.SameFile(opened, after) {
			return ErrScanRejected
		}
		return nil
	}
	return walk(".", 0)
}
