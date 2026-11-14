package acceptance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The live-evidence lifecycle is the only way a gateway live acceptance run
// reaches the repository. A capture stage is created by
// scripts/run-live-acceptance.sh, filled by the guarded controller with one
// closed, content-addressed record, and then verified, appended, rolled back,
// abandoned, or finalized through cmd/gateway-acceptance. Every file it reads
// or writes is a no-follow regular file with a closed schema; nothing in a
// stage or in the appended document can carry provider, terminal, prompt,
// credential, error, or free-form bytes.

const (
	LiveEvidenceDestination = "docs/PHASE0-GO-NO-GO.md"

	liveEvidenceRecordSchema  = "codex-proxy-gateway-live-evidence-v1"
	liveEvidenceControlSchema = "codex-proxy-gateway-live-control-v1"
	liveEvidenceAttemptSchema = "codex-proxy-gateway-live-attempt-v1"
	liveEvidenceAppendSchema  = "codex-proxy-gateway-live-append-v1"

	liveEvidenceStagePrefix = "codex-proxy-live-evidence."
	liveEvidenceExecPrefix  = "codex-proxy-live-exec."
	liveEvidenceControlFile = "control.json"
	liveEvidenceAttempt     = "attempt.json"
	liveEvidenceAppend      = "append.json"
	liveEvidenceScanner     = "secret-scan"

	liveEvidenceMaxStateBytes = 4096
	liveEvidenceMaxDocBytes   = 8 << 20
	liveEvidenceMaxScanner    = 256 << 20
)

var (
	liveEvidenceSuffix    = regexp.MustCompile(`^[A-Za-z0-9]{6}$`)
	liveEvidenceHex       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	liveEvidenceCommit    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	liveEvidenceFileName  = regexp.MustCompile(`^evidence-([0-9a-f]{64})\.json$`)
	liveEvidenceGoVersion = regexp.MustCompile(`^go1\.[0-9]{1,3}(\.[0-9]{1,3})?$`)
	// Any installed Claude Code build, as claudecli.InstalledVersion reports it (S116).
	liveEvidenceClaudeBuild = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,6}$`)
	liveEvidenceProAlias    = regexp.MustCompile(`^gpt-claude-pro-[a-z0-9]+(-[a-z0-9]+)*-(normal|fast)$`)
	liveEvidenceNative      = regexp.MustCompile(`^claude-[a-z0-9]+(-[a-z0-9]+)*$`)
	liveEvidenceTarget      = regexp.MustCompile(`^gpt-[a-z0-9]+([.-][a-z0-9]+)*$`)
)

// LiveEvidenceFailure is a closed, value-free lifecycle result.
type LiveEvidenceFailure string

const (
	LiveEvidenceInvalidGrammar     LiveEvidenceFailure = "invalid_grammar"
	LiveEvidenceStageInvalid       LiveEvidenceFailure = "stage_invalid"
	LiveEvidenceRecordInvalid      LiveEvidenceFailure = "record_invalid"
	LiveEvidenceAppendStateInvalid LiveEvidenceFailure = "append_state_invalid"
	LiveEvidenceDestinationInvalid LiveEvidenceFailure = "destination_invalid"
	LiveEvidenceCommitRejected     LiveEvidenceFailure = "commit_rejected"
	LiveEvidenceIOFailure          LiveEvidenceFailure = "io_failure"
	LiveEvidenceCanceled           LiveEvidenceFailure = "canceled"
)

type liveEvidenceError struct{ code LiveEvidenceFailure }

func (e *liveEvidenceError) Error() string { return "live evidence: " + string(e.code) }
func liveFail(code LiveEvidenceFailure) error {
	return &liveEvidenceError{code: code}
}
func liveEvidenceCode(err error) LiveEvidenceFailure {
	var typed *liveEvidenceError
	if errors.As(err, &typed) {
		return typed.code
	}
	return LiveEvidenceIOFailure
}

// LiveEvidenceRecord is the complete closed schema of published evidence.
// Field order is alphabetical at every level so the canonical encoding is the
// sorted-key JSON used by the existing Phase 0 evidence marker.
type LiveEvidenceRecord struct {
	Build     LiveEvidenceBuild     `json:"build"`
	Counts    LiveEvidenceCounts    `json:"counts"`
	Digests   LiveEvidenceDigests   `json:"digests"`
	Models    LiveEvidenceModels    `json:"models"`
	Scenarios LiveEvidenceScenarios `json:"scenarios"`
	Schema    string                `json:"schema"`
}

type LiveEvidenceBuild struct {
	ClaudeCodeBuild  string `json:"claude_code_build"`
	GoVersion        string `json:"go_version"`
	TestBinarySHA256 string `json:"test_binary_sha256"`
}

type LiveEvidenceCounts struct {
	CountTokens     int `json:"count_tokens"`
	Handoffs        int `json:"handoffs"`
	NativeInference int `json:"native_inference"`
	NonProCodex     int `json:"non_pro_codex"`
	ProInference    int `json:"pro_inference"`
	ToolApprovals   int `json:"tool_approvals"`
}

type LiveEvidenceDigests struct {
	ConfigSHA256  string `json:"config_sha256"`
	FixtureSHA256 string `json:"fixture_sha256"`
}

type LiveEvidenceModels struct {
	NativeModel string `json:"native_model"`
	ProAlias    string `json:"pro_alias"`
	ProTarget   string `json:"pro_target"`
}

// LiveEvidenceScenarios are the eight required spec §15.3 items (item 1 and
// item 2 each split into discovery and streaming). A record is published only
// when every one is true.
type LiveEvidenceScenarios struct {
	CodexDiscovery   bool `json:"codex_discovery"`
	CodexStream      bool `json:"codex_stream"`
	ContextCount     bool `json:"context_count"`
	EffortMapping    bool `json:"effort_mapping"`
	NativeDiscovery  bool `json:"native_discovery"`
	NativeError      bool `json:"native_error"`
	NativeStream     bool `json:"native_stream"`
	SecretScanClean  bool `json:"secret_scan_clean"`
	SwitchRoundTrip  bool `json:"switch_round_trip"`
	ToolContinuation bool `json:"tool_continuation"`
}

func (s LiveEvidenceScenarios) complete() bool {
	return s.CodexDiscovery && s.CodexStream && s.ContextCount && s.EffortMapping && s.NativeDiscovery &&
		s.NativeError && s.NativeStream && s.SecretScanClean && s.SwitchRoundTrip && s.ToolContinuation
}

func validLiveEvidenceRecord(r LiveEvidenceRecord) bool {
	countOK := func(n int) bool { return n >= 1 && n <= 1000 }
	return r.Schema == liveEvidenceRecordSchema &&
		liveEvidenceClaudeBuild.MatchString(r.Build.ClaudeCodeBuild) && liveEvidenceGoVersion.MatchString(r.Build.GoVersion) &&
		liveEvidenceHex.MatchString(r.Build.TestBinarySHA256) &&
		countOK(r.Counts.CountTokens) && countOK(r.Counts.Handoffs) && countOK(r.Counts.NativeInference) &&
		countOK(r.Counts.ProInference) && r.Counts.NonProCodex == 0 && r.Counts.ToolApprovals >= 0 && r.Counts.ToolApprovals <= 1 &&
		liveEvidenceHex.MatchString(r.Digests.ConfigSHA256) && liveEvidenceHex.MatchString(r.Digests.FixtureSHA256) &&
		len(r.Models.NativeModel) <= 128 && liveEvidenceNative.MatchString(r.Models.NativeModel) &&
		len(r.Models.ProAlias) <= 128 && liveEvidenceProAlias.MatchString(r.Models.ProAlias) &&
		len(r.Models.ProTarget) <= 128 && liveEvidenceTarget.MatchString(r.Models.ProTarget) &&
		r.Scenarios.complete()
}

// EncodeLiveEvidenceRecord returns the canonical record bytes (with a final
// newline) and their SHA-256, or a closed error for an invalid record.
func EncodeLiveEvidenceRecord(r LiveEvidenceRecord) ([]byte, string, error) {
	if !validLiveEvidenceRecord(r) {
		return nil, "", liveFail(LiveEvidenceRecordInvalid)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, "", liveFail(LiveEvidenceRecordInvalid)
	}
	body = append(body, '\n')
	sum := sha256.Sum256(body)
	return body, hex.EncodeToString(sum[:]), nil
}

// decodeCanonical accepts exactly the canonical encoding of v's closed schema:
// unknown or duplicate keys, reordering, whitespace, and trailing data all
// fail because the re-encoded bytes must match the input.
func decodeCanonical(body []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	again, err := json.Marshal(v)
	if err != nil {
		return err
	}
	again = append(again, '\n')
	if !bytes.Equal(again, body) {
		return errors.New("non-canonical")
	}
	return nil
}

func DecodeLiveEvidenceRecord(body []byte) (LiveEvidenceRecord, error) {
	var r LiveEvidenceRecord
	if len(body) > liveEvidenceMaxStateBytes || decodeCanonical(body, &r) != nil || !validLiveEvidenceRecord(r) {
		return LiveEvidenceRecord{}, liveFail(LiveEvidenceRecordInvalid)
	}
	return r, nil
}

// liveEvidenceBlock is the exact byte sequence appended to the destination.
func liveEvidenceBlock(record []byte) []byte {
	block := []byte("\n<!-- codex-proxy-gateway-live-evidence-v1 ")
	block = append(block, bytes.TrimSuffix(record, []byte("\n"))...)
	return append(block, []byte(" -->\n")...)
}

type liveEvidenceControl struct {
	ExecStage     string `json:"exec_stage"`
	ScannerDevice int64  `json:"scanner_device"`
	ScannerInode  uint64 `json:"scanner_inode"`
	ScannerSHA256 string `json:"scanner_sha256"`
	Schema        string `json:"schema"`
}

type liveEvidenceAttemptDoc struct {
	ConsumedAt string `json:"consumed_at"`
	Schema     string `json:"schema"`
}

type liveEvidenceAppendDoc struct {
	Destination    string `json:"destination"`
	EvidenceSHA256 string `json:"evidence_sha256"`
	PriorLength    int64  `json:"prior_length"`
	PriorSHA256    string `json:"prior_sha256"`
	Schema         string `json:"schema"`
}

// liveEvidenceEnv carries the injectable filesystem roots, git reader, clock,
// and fault points. Production uses /private/tmp, the physical working
// directory, the real git binary, and no faults.
type liveEvidenceEnv struct {
	stageRoot string
	repoRoot  string
	git       liveEvidenceGit
	now       func() time.Time
	fault     func(point string) error
}

func (env liveEvidenceEnv) at(point string) error {
	if env.fault == nil {
		return nil
	}
	if env.fault(point) != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return nil
}

func (env liveEvidenceEnv) validStagePath(path, prefix string) bool {
	if env.stageRoot == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != env.stageRoot {
		return false
	}
	name := filepath.Base(path)
	return strings.HasPrefix(name, prefix) && liveEvidenceSuffix.MatchString(strings.TrimPrefix(name, prefix))
}

// privateDirectoryStat proves path is a real 0700 directory owned by this user.
func privateDirectoryStat(path string) (syscall.Stat_t, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return st, liveFail(LiveEvidenceStageInvalid)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || st.Mode&0o7777 != 0o700 || int(st.Uid) != os.Geteuid() {
		return st, liveFail(LiveEvidenceStageInvalid)
	}
	return st, nil
}

// readPrivateFile reads a no-follow regular file with exactly perm, one link,
// this owner, and at most limit bytes.
func readPrivateFile(path string, perm uint32, limit int64) ([]byte, syscall.Stat_t, error) {
	var st syscall.Stat_t
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, st, liveFail(LiveEvidenceStageInvalid)
	}
	file := os.NewFile(uintptr(fd), filepath.Base(path))
	defer file.Close()
	if err := syscall.Fstat(fd, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || (perm != 0 && uint32(st.Mode&0o7777) != perm) ||
		int(st.Uid) != os.Geteuid() || st.Nlink != 1 || st.Size < 0 || st.Size > limit {
		return nil, st, liveFail(LiveEvidenceStageInvalid)
	}
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(body)) != st.Size {
		clear(body)
		return nil, st, liveFail(LiveEvidenceStageInvalid)
	}
	var after syscall.Stat_t
	if syscall.Lstat(path, &after) != nil || after.Ino != st.Ino || after.Dev != st.Dev || after.Size != st.Size {
		clear(body)
		return nil, st, liveFail(LiveEvidenceStageInvalid)
	}
	return body, st, nil
}

func syncDirectory(path string) error {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	defer syscall.Close(fd)
	if syscall.Fsync(fd) != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return nil
}

// writeTemp creates a same-directory O_EXCL temporary, writes and fsyncs body,
// and returns its path. The caller publishes it with rename or link.
func (env liveEvidenceEnv) writeTemp(dir, name string, body []byte, perm os.FileMode) (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", liveFail(LiveEvidenceIOFailure)
	}
	temp := filepath.Join(dir, "."+name+".tmp-"+hex.EncodeToString(nonce[:]))
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, perm)
	if err != nil {
		return "", liveFail(LiveEvidenceIOFailure)
	}
	fail := func() (string, error) {
		_ = file.Close()
		_ = os.Remove(temp)
		return "", liveFail(LiveEvidenceIOFailure)
	}
	if file.Chmod(perm) != nil || env.at("write") != nil {
		return fail()
	}
	if _, err := file.Write(body); err != nil {
		return fail()
	}
	if env.at("fsync") != nil || file.Sync() != nil {
		return fail()
	}
	if file.Close() != nil {
		_ = os.Remove(temp)
		return "", liveFail(LiveEvidenceIOFailure)
	}
	return temp, nil
}

// publishExclusive publishes body at dir/name only if that name does not yet
// exist (link-then-unlink), then fsyncs the directory.
func (env liveEvidenceEnv) publishExclusive(dir, name string, body []byte) error {
	temp, err := env.writeTemp(dir, name, body, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if env.at("link") != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	if err := os.Link(temp, filepath.Join(dir, name)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return liveFail(LiveEvidenceStageInvalid)
		}
		return liveFail(LiveEvidenceIOFailure)
	}
	if os.Remove(temp) != nil || env.at("fsync-dir") != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return syncDirectory(dir)
}

// replaceAtomic replaces dir/name with body through a same-directory temp,
// rename, and directory fsync.
func (env liveEvidenceEnv) replaceAtomic(dir, name string, body []byte, perm os.FileMode) error {
	temp, err := env.writeTemp(dir, name, body, perm)
	if err != nil {
		return err
	}
	if env.at("rename") != nil {
		_ = os.Remove(temp)
		return liveFail(LiveEvidenceIOFailure)
	}
	if os.Rename(temp, filepath.Join(dir, name)) != nil {
		_ = os.Remove(temp)
		return liveFail(LiveEvidenceIOFailure)
	}
	if env.at("fsync-dir") != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return syncDirectory(dir)
}

// liveStage is a verified snapshot of one capture stage.
type liveStage struct {
	path       string
	control    liveEvidenceControl
	record     []byte
	recordSHA  string
	appendDoc  *liveEvidenceAppendDoc
	hasAttempt bool
}

// loadLiveStage verifies the stage directory, its closed file set, the control
// document, and (when requireRecord) exactly one content-addressed record.
func (env liveEvidenceEnv) loadLiveStage(path string, requireRecord bool) (*liveStage, error) {
	if !env.validStagePath(path, liveEvidenceStagePrefix) {
		return nil, liveFail(LiveEvidenceInvalidGrammar)
	}
	if _, err := privateDirectoryStat(path); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil || len(entries) > 8 {
		return nil, liveFail(LiveEvidenceStageInvalid)
	}
	stage := &liveStage{path: path}
	seenControl := false
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == liveEvidenceControlFile:
			body, _, err := readPrivateFile(filepath.Join(path, name), 0o600, liveEvidenceMaxStateBytes)
			if err != nil || decodeCanonical(body, &stage.control) != nil || !env.validControl(stage.control) {
				return nil, liveFail(LiveEvidenceStageInvalid)
			}
			seenControl = true
		case name == liveEvidenceAttempt:
			body, _, err := readPrivateFile(filepath.Join(path, name), 0o600, liveEvidenceMaxStateBytes)
			var attempt liveEvidenceAttemptDoc
			if err != nil || decodeCanonical(body, &attempt) != nil || attempt.Schema != liveEvidenceAttemptSchema || !validLedgerTime(attempt.ConsumedAt) {
				return nil, liveFail(LiveEvidenceStageInvalid)
			}
			stage.hasAttempt = true
		case name == liveEvidenceAppend:
			body, _, err := readPrivateFile(filepath.Join(path, name), 0o600, liveEvidenceMaxStateBytes)
			var doc liveEvidenceAppendDoc
			if err != nil || decodeCanonical(body, &doc) != nil || doc.Schema != liveEvidenceAppendSchema || doc.Destination != LiveEvidenceDestination ||
				!liveEvidenceHex.MatchString(doc.EvidenceSHA256) || !liveEvidenceHex.MatchString(doc.PriorSHA256) || doc.PriorLength < 0 || doc.PriorLength > liveEvidenceMaxDocBytes {
				return nil, liveFail(LiveEvidenceAppendStateInvalid)
			}
			stage.appendDoc = &doc
		case liveEvidenceFileName.MatchString(name):
			if stage.record != nil {
				return nil, liveFail(LiveEvidenceStageInvalid)
			}
			body, _, err := readPrivateFile(filepath.Join(path, name), 0o600, liveEvidenceMaxStateBytes)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(body)
			if hex.EncodeToString(sum[:]) != liveEvidenceFileName.FindStringSubmatch(name)[1] {
				return nil, liveFail(LiveEvidenceRecordInvalid)
			}
			if _, err := DecodeLiveEvidenceRecord(body); err != nil {
				return nil, err
			}
			stage.record, stage.recordSHA = body, hex.EncodeToString(sum[:])
		default:
			return nil, liveFail(LiveEvidenceStageInvalid)
		}
	}
	if !seenControl || (requireRecord && (stage.record == nil || !stage.hasAttempt)) {
		return nil, liveFail(LiveEvidenceStageInvalid)
	}
	if stage.appendDoc != nil && (stage.record == nil || stage.appendDoc.EvidenceSHA256 != stage.recordSHA) {
		return nil, liveFail(LiveEvidenceAppendStateInvalid)
	}
	return stage, nil
}

func (env liveEvidenceEnv) validControl(c liveEvidenceControl) bool {
	return c.Schema == liveEvidenceControlSchema && env.validStagePath(c.ExecStage, liveEvidenceExecPrefix) &&
		liveEvidenceHex.MatchString(c.ScannerSHA256) && c.ScannerInode > 0
}

// verifyRetainedScanner proves the executable stage holds exactly the one
// retained scanner whose path, inode, device, and digest the capture wrapper
// recorded before the paid run.
func (env liveEvidenceEnv) verifyRetainedScanner(c liveEvidenceControl) error {
	if _, err := privateDirectoryStat(c.ExecStage); err != nil {
		return err
	}
	entries, err := os.ReadDir(c.ExecStage)
	if err != nil || len(entries) != 1 || entries[0].Name() != liveEvidenceScanner {
		return liveFail(LiveEvidenceStageInvalid)
	}
	scanner := filepath.Join(c.ExecStage, liveEvidenceScanner)
	body, st, err := readPrivateFile(scanner, 0o700, liveEvidenceMaxScanner)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	clear(body)
	if hex.EncodeToString(sum[:]) != c.ScannerSHA256 || uint64(st.Ino) != c.ScannerInode || int64(st.Dev) != c.ScannerDevice {
		return liveFail(LiveEvidenceStageInvalid)
	}
	return nil
}

func (env liveEvidenceEnv) verify(path string) (*liveStage, error) {
	stage, err := env.loadLiveStage(path, true)
	if err != nil {
		return nil, err
	}
	if err := env.verifyRetainedScanner(stage.control); err != nil {
		return nil, err
	}
	return stage, nil
}

// readDestination reads the evidence document relative to the repository root
// as a no-follow regular file, preserving its permission bits.
func (env liveEvidenceEnv) readDestination(dest string) ([]byte, os.FileMode, error) {
	if dest != LiveEvidenceDestination || env.repoRoot == "" {
		return nil, 0, liveFail(LiveEvidenceDestinationInvalid)
	}
	full := filepath.Join(env.repoRoot, dest)
	body, st, err := readPrivateFile(full, 0, liveEvidenceMaxDocBytes)
	if err != nil {
		return nil, 0, liveFail(LiveEvidenceDestinationInvalid)
	}
	perm := os.FileMode(st.Mode & 0o777)
	if perm&0o022 != 0 {
		return nil, 0, liveFail(LiveEvidenceDestinationInvalid)
	}
	return body, perm, nil
}

func digestHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// appendEvidence records the verified prior length/digest in the stage, then
// atomically rewrites the destination as prior+block. It is idempotent: a
// repeated call after success, or after a crash between the state write and
// the rename, converges to the same bytes.
func (env liveEvidenceEnv) appendEvidence(ctx context.Context, stagePath, dest string) error {
	stage, err := env.verify(stagePath)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return liveFail(LiveEvidenceCanceled)
	}
	current, perm, err := env.readDestination(dest)
	if err != nil {
		return err
	}
	defer clear(current)
	block := liveEvidenceBlock(stage.record)
	if stage.appendDoc == nil {
		if bytes.Contains(current, bytes.TrimSpace(block)) {
			return liveFail(LiveEvidenceDestinationInvalid)
		}
		doc := liveEvidenceAppendDoc{Destination: dest, EvidenceSHA256: stage.recordSHA, PriorLength: int64(len(current)), PriorSHA256: digestHex(current), Schema: liveEvidenceAppendSchema}
		body, err := json.Marshal(doc)
		if err != nil {
			return liveFail(LiveEvidenceIOFailure)
		}
		if err := env.publishExclusive(stagePath, liveEvidenceAppend, append(body, '\n')); err != nil {
			return err
		}
		stage.appendDoc = &doc
	}
	doc := stage.appendDoc
	switch {
	case int64(len(current)) == doc.PriorLength && digestHex(current) == doc.PriorSHA256:
		next := append(append([]byte(nil), current...), block...)
		defer clear(next)
		if int64(len(next)) > liveEvidenceMaxDocBytes {
			return liveFail(LiveEvidenceDestinationInvalid)
		}
		return env.replaceAtomic(filepath.Dir(filepath.Join(env.repoRoot, dest)), filepath.Base(dest), next, perm)
	case int64(len(current)) == doc.PriorLength+int64(len(block)) && digestHex(current[:doc.PriorLength]) == doc.PriorSHA256 && bytes.Equal(current[doc.PriorLength:], block):
		return nil
	default:
		return liveFail(LiveEvidenceDestinationInvalid)
	}
}

// rollbackAppend restores the verified prior prefix while the append is still
// uncommitted: HEAD's copy of the destination must still be the prior bytes,
// and the working file must be exactly prior+block (or already prior).
func (env liveEvidenceEnv) rollbackAppend(ctx context.Context, stagePath, dest string) error {
	stage, err := env.verify(stagePath)
	if err != nil {
		return err
	}
	if stage.appendDoc == nil || dest != stage.appendDoc.Destination {
		return liveFail(LiveEvidenceAppendStateInvalid)
	}
	doc := stage.appendDoc
	if env.git == nil {
		return liveFail(LiveEvidenceCommitRejected)
	}
	head, err := env.git.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return liveFail(LiveEvidenceCommitRejected)
	}
	committed, err := env.git.ReadBlob(ctx, head, dest, liveEvidenceMaxDocBytes)
	if err != nil || int64(len(committed)) != doc.PriorLength || digestHex(committed) != doc.PriorSHA256 {
		clear(committed)
		return liveFail(LiveEvidenceCommitRejected)
	}
	clear(committed)
	current, perm, err := env.readDestination(dest)
	if err != nil {
		return err
	}
	defer clear(current)
	block := liveEvidenceBlock(stage.record)
	switch {
	case int64(len(current)) == doc.PriorLength+int64(len(block)) && digestHex(current[:doc.PriorLength]) == doc.PriorSHA256 && bytes.Equal(current[doc.PriorLength:], block):
		if err := env.replaceAtomic(filepath.Dir(filepath.Join(env.repoRoot, dest)), filepath.Base(dest), current[:doc.PriorLength], perm); err != nil {
			return err
		}
	case int64(len(current)) == doc.PriorLength && digestHex(current) == doc.PriorSHA256:
	default:
		return liveFail(LiveEvidenceDestinationInvalid)
	}
	if env.at("remove-append") != nil || os.Remove(filepath.Join(stagePath, liveEvidenceAppend)) != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return syncDirectory(stagePath)
}

// removeStage deletes the closed stage file set, then the retained executable
// stage, then the stage directory. Only names the verifier accepted are ever
// unlinked; nothing is removed recursively.
func (env liveEvidenceEnv) removeStage(stage *liveStage) error {
	scanner := filepath.Join(stage.control.ExecStage, liveEvidenceScanner)
	if env.at("remove-scanner") != nil || os.Remove(scanner) != nil || os.Remove(stage.control.ExecStage) != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	entries, err := os.ReadDir(stage.path)
	if err != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != liveEvidenceControlFile && name != liveEvidenceAttempt && name != liveEvidenceAppend && !liveEvidenceFileName.MatchString(name) {
			return liveFail(LiveEvidenceStageInvalid)
		}
		if env.at("remove-"+name) != nil || os.Remove(filepath.Join(stage.path, name)) != nil {
			return liveFail(LiveEvidenceIOFailure)
		}
	}
	if os.Remove(stage.path) != nil {
		return liveFail(LiveEvidenceIOFailure)
	}
	return syncDirectory(env.stageRoot)
}

func (env liveEvidenceEnv) abandon(stagePath string) error {
	stage, err := env.verify(stagePath)
	if err != nil {
		return err
	}
	if stage.appendDoc != nil {
		return liveFail(LiveEvidenceAppendStateInvalid)
	}
	return env.removeStage(stage)
}

// finalize proves commit is exactly the evidence commit for this stage: its
// only parent holds the recorded prior bytes, it changes only the destination,
// and its copy is prior+block. Only then are the stage and scanner removed.
func (env liveEvidenceEnv) finalize(ctx context.Context, stagePath, commit string) error {
	stage, err := env.verify(stagePath)
	if err != nil {
		return err
	}
	if stage.appendDoc == nil {
		return liveFail(LiveEvidenceAppendStateInvalid)
	}
	if !liveEvidenceCommit.MatchString(commit) || env.git == nil {
		return liveFail(LiveEvidenceCommitRejected)
	}
	doc := stage.appendDoc
	resolved, err := env.git.ResolveCommit(ctx, commit)
	if err != nil || resolved != commit {
		return liveFail(LiveEvidenceCommitRejected)
	}
	parents, err := env.git.Parents(ctx, commit)
	if err != nil || len(parents) != 1 || !liveEvidenceCommit.MatchString(parents[0]) {
		return liveFail(LiveEvidenceCommitRejected)
	}
	changed, err := env.git.ChangedPaths(ctx, commit)
	if err != nil || !slices.Equal(changed, []string{doc.Destination}) {
		return liveFail(LiveEvidenceCommitRejected)
	}
	prior, err := env.git.ReadBlob(ctx, parents[0], doc.Destination, liveEvidenceMaxDocBytes)
	if err != nil || int64(len(prior)) != doc.PriorLength || digestHex(prior) != doc.PriorSHA256 {
		clear(prior)
		return liveFail(LiveEvidenceCommitRejected)
	}
	clear(prior)
	block := liveEvidenceBlock(stage.record)
	after, err := env.git.ReadBlob(ctx, commit, doc.Destination, liveEvidenceMaxDocBytes)
	defer clear(after)
	if err != nil || int64(len(after)) != doc.PriorLength+int64(len(block)) || digestHex(after[:doc.PriorLength]) != doc.PriorSHA256 || !bytes.Equal(after[doc.PriorLength:], block) {
		return liveFail(LiveEvidenceCommitRejected)
	}
	return env.removeStage(stage)
}

// liveEvidenceGit is the read-only git surface finalize and rollback need.
type liveEvidenceGit interface {
	ResolveCommit(ctx context.Context, rev string) (string, error)
	Parents(ctx context.Context, commit string) ([]string, error)
	ChangedPaths(ctx context.Context, commit string) ([]string, error)
	ReadBlob(ctx context.Context, commit, path string, limit int64) ([]byte, error)
}

// execGit runs only read-only plumbing commands with bounded output.
type execGit struct{ repo string }

func (g execGit) run(ctx context.Context, limit int64, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", g.repo, "--no-pager", "-c", "core.quotePath=false"}, args...)...)
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	cmd.Stdin = nil
	cmd.Stderr = io.Discard
	var out bytes.Buffer
	cmd.Stdout = &limitedBuffer{buffer: &out, limit: limit}
	if err := cmd.Run(); err != nil {
		clear(out.Bytes())
		return nil, liveFail(LiveEvidenceCommitRejected)
	}
	return out.Bytes(), nil
}

type limitedBuffer struct {
	buffer *bytes.Buffer
	limit  int64
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if int64(l.buffer.Len()+len(p)) > l.limit {
		return 0, errors.New("limit")
	}
	return l.buffer.Write(p)
}

func (g execGit) ResolveCommit(ctx context.Context, rev string) (string, error) {
	out, err := g.run(ctx, 128, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	value := strings.TrimSpace(string(out))
	if err != nil || !liveEvidenceCommit.MatchString(value) {
		return "", liveFail(LiveEvidenceCommitRejected)
	}
	return value, nil
}

func (g execGit) Parents(ctx context.Context, commit string) ([]string, error) {
	out, err := g.run(ctx, 4096, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 1 || fields[0] != commit {
		return nil, liveFail(LiveEvidenceCommitRejected)
	}
	return fields[1:], nil
}

func (g execGit) ChangedPaths(ctx context.Context, commit string) ([]string, error) {
	out, err := g.run(ctx, 1<<20, "diff-tree", "--no-commit-id", "--name-only", "-r", "--no-renames", commit)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func (g execGit) ReadBlob(ctx context.Context, commit, path string, limit int64) ([]byte, error) {
	return g.run(ctx, limit, "cat-file", "blob", commit+":"+path)
}

// RunLiveEvidenceCLI implements
// `live-evidence verify|append|rollback-append|abandon|finalize` with a closed
// flag grammar and closed one-line results.
func RunLiveEvidenceCLI(ctx context.Context, args []string, out io.Writer) int {
	repo, err := os.Getwd()
	if err != nil {
		_, _ = io.WriteString(out, string(LiveEvidenceIOFailure)+"\n")
		return 1
	}
	physical, err := filepath.EvalSymlinks(repo)
	if err != nil || physical != repo || !isRepositoryRoot(repo) {
		_, _ = io.WriteString(out, string(LiveEvidenceDestinationInvalid)+"\n")
		return 1
	}
	return runLiveEvidenceCLI(ctx, args, out, liveEvidenceEnv{stageRoot: "/private/tmp", repoRoot: repo, git: execGit{repo: repo}, now: time.Now})
}

func isRepositoryRoot(dir string) bool {
	body, _, err := readPrivateFile(filepath.Join(dir, "go.mod"), 0, 64<<10)
	defer clear(body)
	return err == nil && bytes.HasPrefix(body, []byte("module codex-proxy-for-claude\n"))
}

func runLiveEvidenceCLI(ctx context.Context, args []string, out io.Writer, env liveEvidenceEnv) (code int) {
	code = 1
	result := LiveEvidenceIOFailure
	defer func() {
		if recover() != nil {
			result, code = LiveEvidenceIOFailure, 1
		}
		_, _ = io.WriteString(out, string(result)+"\n")
	}()
	if ctx == nil || len(args) < 1 {
		result = LiveEvidenceInvalidGrammar
		return 1
	}
	flags, ok := parseLiveEvidenceFlags(args[1:])
	if !ok {
		result = LiveEvidenceInvalidGrammar
		return 1
	}
	exact := func(names ...string) bool {
		if len(flags) != len(names) {
			return false
		}
		for _, name := range names {
			if _, ok := flags[name]; !ok {
				return false
			}
		}
		return true
	}
	var success string
	switch args[0] {
	case "verify":
		if !exact("--stage") {
			result = LiveEvidenceInvalidGrammar
			return 1
		}
		_, err := env.verify(flags["--stage"])
		if err == nil {
			success = "verified"
		} else {
			result = liveEvidenceCode(err)
			return 1
		}
	case "append":
		if !exact("--stage", "--dest") {
			result = LiveEvidenceInvalidGrammar
			return 1
		}
		if err := env.appendEvidence(ctx, flags["--stage"], flags["--dest"]); err != nil {
			result = liveEvidenceCode(err)
			return 1
		}
		success = "appended"
	case "rollback-append":
		if !exact("--stage", "--dest") {
			result = LiveEvidenceInvalidGrammar
			return 1
		}
		if err := env.rollbackAppend(ctx, flags["--stage"], flags["--dest"]); err != nil {
			result = liveEvidenceCode(err)
			return 1
		}
		success = "rolled_back"
	case "abandon":
		if !exact("--stage") {
			result = LiveEvidenceInvalidGrammar
			return 1
		}
		if err := env.abandon(flags["--stage"]); err != nil {
			result = liveEvidenceCode(err)
			return 1
		}
		success = "abandoned"
	case "finalize":
		if !exact("--stage", "--evidence-commit") {
			result = LiveEvidenceInvalidGrammar
			return 1
		}
		if err := env.finalize(ctx, flags["--stage"], flags["--evidence-commit"]); err != nil {
			result = liveEvidenceCode(err)
			return 1
		}
		success = "finalized"
	default:
		result = LiveEvidenceInvalidGrammar
		return 1
	}
	result = LiveEvidenceFailure(success)
	return 0
}

func parseLiveEvidenceFlags(args []string) (map[string]string, bool) {
	if len(args)%2 != 0 || len(args) > 4 {
		return nil, false
	}
	flags := map[string]string{}
	for i := 0; i < len(args); i += 2 {
		name, value := args[i], args[i+1]
		switch name {
		case "--stage", "--dest", "--evidence-commit":
		default:
			return nil, false
		}
		if _, dup := flags[name]; dup || value == "" || strings.ContainsAny(value, "\x00\n\r=") || strings.HasPrefix(value, "-") {
			return nil, false
		}
		flags[name] = value
	}
	return flags, true
}

// publishLiveEvidenceRecord is the controller's only stage write after the
// attempt ledger. It runs strictly after every data-tree and in-memory scan
// passed and publishes one 0600 content-addressed record.
func (env liveEvidenceEnv) publishLiveEvidenceRecord(stagePath string, record LiveEvidenceRecord) (string, error) {
	stage, err := env.loadLiveStage(stagePath, false)
	if err != nil {
		return "", err
	}
	if !stage.hasAttempt || stage.record != nil || stage.appendDoc != nil {
		return "", liveFail(LiveEvidenceStageInvalid)
	}
	body, sum, err := EncodeLiveEvidenceRecord(record)
	if err != nil {
		return "", err
	}
	if err := env.publishExclusive(stagePath, "evidence-"+sum+".json", body); err != nil {
		return "", err
	}
	return sum, nil
}

// Sanitizer ------------------------------------------------------------------

// SanitizerResult is one closed line the sanitizer may emit.
const (
	sanitizerMaxLine  = 4096
	sanitizerMaxLines = 512
	sanitizerMaxBytes = 256 << 10
	sanitizerMaxDrain = 64 << 20
)

var (
	sanitizerFailLine   = regexp.MustCompile(`^--- FAIL: TestGatewayLiveAcceptance \([0-9]{1,6}\.[0-9]{2}s\)$`)
	sanitizerPassLine   = regexp.MustCompile(`^--- PASS: TestGatewayLiveAcceptance \([0-9]{1,6}\.[0-9]{2}s\)$`)
	sanitizerFailure    = regexp.MustCompile(`^    gateway_live_test\.go:[0-9]{1,5}: gateway_acceptance_failure ([a-z_]{1,64})$`)
	sanitizerFixedLines = map[string]string{
		"traceback_suppression_failed":      "bootstrap_failure traceback_suppression_failed",
		"core_dump_suppression_failed":      "bootstrap_failure core_dump_suppression_failed",
		"panic_suppressed":                  "panic_suppressed",
		"signal_quit":                       "signal_quit",
		"stderr_seal_failed":                "bootstrap_failure stderr_seal_failed",
		"testing: warning: no tests to run": "no_tests",
	}
)

// SanitizeTestOutput streams the live test binary's combined output and
// writes only closed state codes. Raw bytes are never echoed or persisted:
// each line is classified, then its buffer is zeroed. It returns 0 only for a
// single terminal PASS with no failure, unrecognized line, or overflow.
func SanitizeTestOutput(ctx context.Context, in io.Reader, out io.Writer) int {
	emitted := false
	emit := func(line string) {
		emitted = true
		_, _ = io.WriteString(out, line+"\n")
	}
	reader := bufio.NewReaderSize(in, sanitizerMaxLine+1)
	line := make([]byte, 0, sanitizerMaxLine+1)
	defer clear(line[:cap(line)])
	var total, lines, passes int
	failed, failEmitted, unrecognized, overflow, lastPass := false, false, false, false, false
	for {
		if ctx != nil && ctx.Err() != nil {
			emit("canceled")
			failed = true
			break
		}
		fragment, err := reader.ReadSlice('\n')
		total += len(fragment)
		if len(line)+len(fragment) > sanitizerMaxLine+1 || total > sanitizerMaxBytes {
			clear(fragment)
			overflow = true
			break
		}
		line = append(line, fragment...)
		clear(fragment)
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 {
			lines++
			if lines > sanitizerMaxLines {
				overflow = true
				break
			}
			text := strings.TrimSuffix(string(line), "\n")
			lastPass = false
			switch {
			case text == "PASS":
				passes++
				lastPass = true
			case text == "FAIL" || sanitizerFailLine.MatchString(text):
				if !failEmitted {
					emit("test_fail")
					failEmitted = true
				}
				failed = true
			case sanitizerPassLine.MatchString(text), text == "=== RUN   TestGatewayLiveAcceptance":
			case sanitizerFailure.MatchString(text):
				code := sanitizerFailure.FindStringSubmatch(text)[1]
				if validGatewayFailure(GatewayFailure(code)) {
					emit("gateway_failure " + code)
				} else if !unrecognized {
					emit("unrecognized_output")
					unrecognized = true
				}
				failed = true
			default:
				if fixed, ok := sanitizerFixedLines[text]; ok {
					emit(fixed)
					failed = true
				} else if !unrecognized {
					emit("unrecognized_output")
					unrecognized = true
				}
			}
			text = ""
			clear(line)
			line = line[:0]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			emit("read_failure")
			failed = true
			break
		}
	}
	if ctx != nil && ctx.Err() != nil && !failed {
		emit("canceled")
		failed = true
	}
	if overflow {
		emit("output_overflow")
		// Keep draining so the producer finishes its own cleanup instead of
		// dying on a broken pipe; nothing drained is retained.
		scratch := make([]byte, 32<<10)
		for drained := 0; drained < sanitizerMaxDrain; {
			n, err := in.Read(scratch)
			clear(scratch[:n])
			drained += n
			if err != nil {
				break
			}
		}
		clear(scratch)
	}
	if !overflow && !failed && !unrecognized && passes == 1 && lastPass {
		emit("test_pass")
		return 0
	}
	if passes > 1 {
		emit("duplicate_verdict")
	}
	if !emitted {
		emit("no_verdict")
	}
	return 1
}
