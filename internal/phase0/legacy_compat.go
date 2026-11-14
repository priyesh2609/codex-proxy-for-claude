package phase0

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/transition"
	"golang.org/x/sys/unix"
)

type legacyCompatEngine struct {
	repo  string
	now   func() time.Time
	fault func(string) error
}

func isLegacyCompatVerb(s string) bool {
	switch s {
	case "legacy-compat", "legacy-compat-install", "legacy-compat-reprobe", "legacy-compat-disable", "legacy-compat-evidence-append", "legacy-compat-evidence-rollback-append", "legacy-compat-install-rollback", "legacy-compat-stage-discard", "legacy-compat-stage-finalize":
		return true
	}
	return false
}
func runLegacyCompat(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	if err := (&legacyCompatEngine{}).run(ctx, args); err != nil {
		fmt.Fprintln(diagnostic, "legacy compatibility operation rejected")
		return 1
	}
	fmt.Fprintln(out, "Legacy compatibility operation verified.")
	return 0
}

const lcMaxFile = 8 << 20
const lcCompat = "internal/transition/compatibility"
const lcEvidence = "docs/PHASE0-GO-NO-GO.md"
const lcLedger = "docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl"

var lcInvalid = errors.New("legacy compatibility operation rejected")
var lcHex = regexp.MustCompile(`^[0-9a-f]{64}$`)
var lcCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
var lcStagePath = regexp.MustCompile(`^/private/tmp/codex-proxy-phase0\.[A-Za-z0-9_-]{6}$`)
var lcContentName = regexp.MustCompile(`^(fixture|record)-[0-9a-f]{64}\.json$`)
var lcStageID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var lcCutoff = time.Date(2026, 10, 31, 23, 59, 59, 0, time.UTC)
var lcDisabled = []byte("{\"schema\":\"codex-proxy/legacy-thinking-state/v1\",\"state\":\"legacy_disabled\"}\n")

type lcManifest struct {
	PrefixLength int64  `json:"evidence_prefix_length"`
	PrefixSHA    string `json:"evidence_prefix_sha256"`
	Fixture      string `json:"fixture_sha256"`
	Operation    string `json:"operation"`
	Inventory    string `json:"prior_inventory_sha256"`
	Record       string `json:"record_sha256"`
	Schema       string `json:"schema"`
	ID           string `json:"stage_id"`
	State        string `json:"state_sha256"`
}
type lcInventoryEntry struct {
	Kind string   `json:"kind"`
	Mode uint32   `json:"mode"`
	Path []string `json:"path_segments_b64"`
	SHA  string   `json:"sha256"`
	Size int64    `json:"size"`
}
type lcInventory struct {
	Entries []lcInventoryEntry `json:"entries"`
	Schema  string             `json:"schema"`
}
type lcPriorState struct {
	Schema  string `json:"schema"`
	Bytes   string `json:"state_bytes_b64"`
	Present bool   `json:"state_present"`
	SHA     string `json:"state_sha256"`
}
type lcInstallControl struct {
	Approval  string `json:"approval_commit"`
	Inventory string `json:"prior_inventory_sha256"`
	Schema    string `json:"schema"`
	Manifest  string `json:"stage_manifest_sha256"`
	Target    string `json:"target_state_sha256"`
}
type lcAppendControl struct {
	Approval string `json:"approval_commit"`
	Record   string `json:"evidence_record_sha256"`
	Length   int64  `json:"prefix_length"`
	Prefix   string `json:"prefix_sha256"`
	Schema   string `json:"schema"`
	Manifest string `json:"stage_manifest_sha256"`
}
type lcPreApproval struct {
	Kind     string `json:"kind"`
	Result   string `json:"result"`
	Reviewer string `json:"reviewer"`
	Rubric   string `json:"rubric_sha256"`
	Schema   string `json:"schema"`
	Task3    string `json:"task3_commit"`
}
type lcApproval struct {
	PrefixLength int64  `json:"evidence_prefix_length"`
	PrefixSHA    string `json:"evidence_prefix_sha256"`
	Fixture      string `json:"fixture_sha256"`
	Kind         string `json:"kind"`
	Inventory    string `json:"prior_inventory_sha256"`
	Record       string `json:"record_sha256"`
	Result       string `json:"result"`
	Reviewer     string `json:"reviewer"`
	Rubric       string `json:"rubric_sha256"`
	Schema       string `json:"schema"`
	ID           string `json:"stage_id"`
	Manifest     string `json:"stage_manifest_sha256"`
	State        string `json:"state_sha256"`
	Task3        string `json:"task3_commit"`
}
type lcEvidenceRecord struct {
	Approval string   `json:"approval_commit"`
	Approved bool     `json:"approved"`
	Build    string   `json:"claude_code_build"`
	Fixture  string   `json:"fixture_sha256"`
	Models   []string `json:"native_model_ids"`
	Record   string   `json:"record_sha256"`
	Schema   string   `json:"schema"`
	ID       string   `json:"stage_id"`
	State    string   `json:"state_sha256"`
}

func lcSHA(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func lcCanonical(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return nil
	}
	data := b.Bytes()
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] == '\\' && i+1 < len(data) {
			if data[i+1] == '\\' {
				out = append(out, data[i], data[i+1])
				i++
				continue
			}
			if bytes.HasPrefix(data[i:], []byte(`\u2028`)) {
				out = append(out, []byte("\u2028")...)
				i += 5
				continue
			}
			if bytes.HasPrefix(data[i:], []byte(`\u2029`)) {
				out = append(out, []byte("\u2029")...)
				i += 5
				continue
			}
		}
		out = append(out, data[i])
	}
	return out
}
func lcDecode(b []byte, v any) error {
	if !utf8.Valid(b) || json.Unmarshal(b, v) != nil || !bytes.Equal(b, lcCanonical(v)) {
		return lcInvalid
	}
	return nil
}
func lcArtifact(n string, b []byte) bool {
	return lcContentName.MatchString(n) && strings.HasSuffix(n, "-"+lcSHA(b)+".json")
}
func lcInventoryName(x lcInventoryEntry) (string, error) {
	if x.Kind != "regular" || x.Mode > 0777 || len(x.Path) != 1 || !lcHex.MatchString(x.SHA) || x.Size < 0 || x.Size > lcMaxFile {
		return "", lcInvalid
	}
	b, e := base64.RawURLEncoding.Strict().DecodeString(x.Path[0])
	n := string(b)
	if e != nil || base64.RawURLEncoding.EncodeToString(b) != x.Path[0] || (n != "state.json" && !lcContentName.MatchString(n)) {
		return "", lcInvalid
	}
	return n, nil
}
func lcValidateInventory(i lcInventory) error {
	if i.Schema != "codex-proxy/phase0-prior-inventory/v1" || i.Entries == nil || len(i.Entries) > 3 {
		return lcInvalid
	}
	last := ""
	for _, x := range i.Entries {
		if _, e := lcInventoryName(x); e != nil || x.Path[0] <= last {
			return lcInvalid
		}
		last = x.Path[0]
	}
	return nil
}

type lcStage struct {
	dir        *lcDir
	manifest   lcManifest
	inventory  lcInventory
	files      map[string]lcFile
	target     lcSnapshot
	policy     transition.Policy
	virtual    map[string]bool // reconstructed only for commit-proven finalize recovery
	publishing string
}

func lcIsControl(n string) bool {
	return n == "prior-install-state.json" || n == "install-started.json" || n == "evidence-append.json"
}
func lcIsTemp(n string) bool {
	if !strings.HasPrefix(n, ".phase0-") || !strings.HasSuffix(n, ".tmp") {
		return false
	}
	target := strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp")
	return target == "state.json" || target == "PHASE0-GO-NO-GO.md" || lcContentName.MatchString(target) || lcIsControl(target)
}
func lcIsDestinationTemp(n string) bool {
	if !lcIsTemp(n) {
		return false
	}
	target := strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp")
	return target == "state.json" || lcContentName.MatchString(target)
}
func lcLoadStage(ctx context.Context, path string) (*lcStage, error) {
	if !lcStagePath.MatchString(path) {
		return nil, lcInvalid
	}
	d, e := lcOpenDir(path)
	if e != nil {
		return nil, e
	}
	fail := func() (*lcStage, error) { d.close(); return nil, lcInvalid }
	var st unix.Stat_t
	if unix.Fstat(d.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 || st.Nlink < 2 {
		return fail()
	}
	if lcFlock(ctx, d.file) != nil {
		return fail()
	}
	s := &lcStage{dir: d, files: map[string]lcFile{}, target: lcSnapshot{}}
	names, e := d.names()
	if e != nil {
		return fail()
	}
	for _, n := range names {
		if n != "stage.json" && n != "prior-inventory.json" && n != "state.json" && !lcContentName.MatchString(n) && !lcIsControl(n) && !(lcIsTemp(n) && lcIsControl(strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp"))) {
			return fail()
		}
		links := uint64(1)
		if lcIsControl(n) || lcIsTemp(n) {
			links = 2
		}
		f, e := d.read(n, 0600, links)
		if e != nil {
			return fail()
		}
		if lcCheckLinkPair(d, n) != nil {
			return fail()
		}
		if lcIsTemp(n) {
			continue
		}
		s.files[n] = f
		if n == "state.json" || lcContentName.MatchString(n) {
			s.target[n] = f.data
		}
	}
	if lcDecode(s.files["stage.json"].data, &s.manifest) != nil || lcDecode(s.files["prior-inventory.json"].data, &s.inventory) != nil || lcValidateInventory(s.inventory) != nil {
		return fail()
	}
	m := s.manifest
	if m.Schema != "codex-proxy/phase0-stage/v1" || !lcStageID.MatchString(m.ID) || (m.Operation != "install" && m.Operation != "reprobe") || m.PrefixLength < 0 || m.PrefixLength > lcMaxFile || !lcHex.MatchString(m.PrefixSHA) || lcSHA(s.files["prior-inventory.json"].data) != m.Inventory || lcSHA(s.target["state.json"]) != m.State {
		return fail()
	}
	s.policy, e = transition.ValidateCompatibilityFS(s.target)
	if e != nil || s.policy.State() != transition.LegacyStateEpoch1 || s.policy.FixtureSHA256() != m.Fixture || s.policy.RecordSHA256() != m.Record {
		return fail()
	}
	if e = s.validateControls(); e != nil {
		return fail()
	}
	if e = s.guard(); e != nil {
		return fail()
	}
	return s, nil
}
func (s *lcStage) validateControls() error {
	if f, ok := s.files["prior-install-state.json"]; ok {
		var p lcPriorState
		if lcDecode(f.data, &p) != nil || p.Schema != "codex-proxy/phase0-prior-install-state/v1" {
			return lcInvalid
		}
		b, e := base64.RawURLEncoding.Strict().DecodeString(p.Bytes)
		if e != nil || base64.RawURLEncoding.EncodeToString(b) != p.Bytes {
			return lcInvalid
		}
		found := false
		for _, x := range s.inventory.Entries {
			n, _ := lcInventoryName(x)
			if n == "state.json" {
				found = true
				if !p.Present || x.SHA != p.SHA || lcSHA(b) != p.SHA || int64(len(b)) != x.Size {
					return lcInvalid
				}
			}
		}
		if !found && (p.Present || p.SHA != "" || p.Bytes != "") {
			return lcInvalid
		}
	}
	if f, ok := s.files["install-started.json"]; ok {
		var c lcInstallControl
		if lcDecode(f.data, &c) != nil || c.Schema != "codex-proxy/phase0-install-started/v1" || !lcCommit.MatchString(c.Approval) || c.Inventory != s.manifest.Inventory || c.Manifest != lcSHA(s.files["stage.json"].data) || c.Target != s.manifest.State || s.files["prior-install-state.json"].data == nil {
			return lcInvalid
		}
	}
	if f, ok := s.files["evidence-append.json"]; ok {
		var c lcAppendControl
		if lcDecode(f.data, &c) != nil || c.Schema != "codex-proxy/phase0-evidence-append/v1" || !lcCommit.MatchString(c.Approval) || !lcHex.MatchString(c.Record) || c.Length != s.manifest.PrefixLength || c.Prefix != s.manifest.PrefixSHA || c.Manifest != lcSHA(s.files["stage.json"].data) || s.files["install-started.json"].data == nil {
			return lcInvalid
		}
	}
	return nil
}
func (s *lcStage) guard() error {
	if s.dir == nil {
		return nil
	}
	if s.dir.check() != nil {
		return lcInvalid
	}
	var st unix.Stat_t
	if unix.Fstat(s.dir.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 {
		return lcInvalid
	}
	for n, old := range s.files {
		if s.virtual[n] {
			continue
		}
		links := uint64(1)
		if lcIsControl(n) {
			links = 2
		}
		f, e := s.dir.read(n, 0600, links)
		if e != nil || !os.SameFile(old.info, f.info) || !bytes.Equal(old.data, f.data) {
			return lcInvalid
		}
		if lcCheckLinkPair(s.dir, n) != nil {
			return lcInvalid
		}
	}
	names, e := s.dir.names()
	if e != nil {
		return e
	}
	for _, n := range names {
		if _, ok := s.files[n]; !ok && n != s.publishing && !(lcIsTemp(n) && lcIsControl(strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp"))) {
			return lcInvalid
		}
	}
	return nil
}
func (s *lcStage) control(w lcWriter, n string, v any) error {
	s.publishing = n
	defer func() { s.publishing = "" }()
	b := lcCanonical(v)
	if old, ok := s.files[n]; ok {
		if !bytes.Equal(old.data, b) {
			return lcInvalid
		}
		if _, err := s.dir.read(lcTemp(n), 0600, 2); err == nil {
			if err = w.unlink(s.dir, lcTemp(n), true); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return lcInvalid
		}
		return nil
	}
	if e := w.publish(s.dir, n, b, false); e != nil {
		return e
	}
	f, e := s.dir.read(n, 0600, 1)
	if e != nil {
		return e
	}
	s.files[n] = f
	return s.validateControls()
}
func (e *legacyCompatEngine) git(ctx context.Context, args ...string) ([]byte, error) {
	a := append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false"}, args...)
	c := exec.CommandContext(ctx, "git", a...)
	c.Dir = e.repo
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			c.Env = append(c.Env, v)
		}
	}
	c.Env = append(c.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0")
	b, err := c.Output()
	if err != nil || len(b) > lcMaxFile {
		return nil, lcInvalid
	}
	return b, nil
}
func (e *legacyCompatEngine) blob(ctx context.Context, commit, path string) ([]byte, error) {
	if !lcCommit.MatchString(commit) {
		return nil, lcInvalid
	}
	return e.git(ctx, "show", commit+":"+path)
}
func (e *legacyCompatEngine) resolve(ctx context.Context, commit string) error {
	if !lcCommit.MatchString(commit) {
		return lcInvalid
	}
	b, err := e.git(ctx, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil || strings.TrimSpace(string(b)) != commit {
		return lcInvalid
	}
	_, err = e.git(ctx, "merge-base", "--is-ancestor", commit, "HEAD")
	return err
}
func (e *legacyCompatEngine) approval(ctx context.Context, commit string, s *lcStage) (lcApproval, error) {
	if e.resolve(ctx, commit) != nil {
		return lcApproval{}, errors.New("approval commit invalid")
	}
	b, err := e.blob(ctx, commit, lcLedger)
	if err != nil || len(b) == 0 || b[len(b)-1] != '\n' {
		return lcApproval{}, lcInvalid
	}
	parents, err := e.git(ctx, "rev-list", "--parents", "-n", "1", commit)
	parts := strings.Fields(string(parents))
	if err != nil || len(parts) != 2 {
		return lcApproval{}, lcInvalid
	}
	parent := parts[1]
	previous, pe := e.blob(ctx, parent, lcLedger)
	if pe == nil {
		if len(previous) >= len(b) || !bytes.HasPrefix(b, previous) {
			return lcApproval{}, lcInvalid
		}
	} else {
		listing, le := e.git(ctx, "ls-tree", "--name-only", parent, "--", lcLedger)
		if le != nil || len(listing) != 0 {
			return lcApproval{}, lcInvalid
		}
	}
	changed, err := e.git(ctx, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", parent, commit)
	if err != nil {
		return lcApproval{}, lcInvalid
	}
	hasLedger := false
	for _, path := range bytes.Split(bytes.TrimSuffix(changed, []byte{0}), []byte{0}) {
		switch string(path) {
		case lcLedger:
			hasLedger = true
		case "docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md":
		default:
			return lcApproval{}, lcInvalid
		}
	}
	if !hasLedger {
		return lcApproval{}, lcInvalid
	}
	d, err := lcOpenDir(filepath.Join(e.repo, filepath.Dir(lcLedger)))
	if err != nil {
		return lcApproval{}, err
	}
	f, err := d.read(filepath.Base(lcLedger), 0, 1)
	d.close()
	if err != nil || !bytes.Equal(f.data, b) {
		return lcApproval{}, errors.New("approval working ledger differs")
	}
	var pre lcPreApproval
	var last lcApproval
	lastKind := ""
	seen := false
	for _, line := range bytes.Split(b[:len(b)-1], []byte{'\n'}) {
		line = append(slices.Clone(line), '\n')
		var kind struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(line, &kind) != nil {
			return lcApproval{}, lcInvalid
		}
		lastKind = kind.Kind
		switch kind.Kind {
		case "protocol-security":
			if lcDecode(line, &pre) != nil || pre.Schema != "codex-proxy/phase0-approval/v1" || pre.Result != "approved" || pre.Reviewer == "" || !lcHex.MatchString(pre.Rubric) || !lcCommit.MatchString(pre.Task3) {
				return lcApproval{}, errors.New("prelive approval invalid")
			}
			seen = true
		case "stage":
			var a lcApproval
			if lcDecode(line, &a) != nil || !seen || a.Schema != pre.Schema || a.Result != "approved" || a.Reviewer == "" || a.Rubric != pre.Rubric || a.Task3 != pre.Task3 {
				return lcApproval{}, errors.New("stage approval invalid")
			}
			last = a
		default:
			return lcApproval{}, lcInvalid
		}
	}
	if lastKind != "stage" || last.Kind != "stage" || !lcHex.MatchString(last.State) || !lcHex.MatchString(last.Fixture) || !lcHex.MatchString(last.Record) || !lcStageID.MatchString(last.ID) || !lcHex.MatchString(last.Manifest) || !lcHex.MatchString(last.Inventory) || !lcHex.MatchString(last.PrefixSHA) || last.PrefixLength < 0 || last.PrefixLength > lcMaxFile {
		return lcApproval{}, lcInvalid
	}
	if e.resolve(ctx, last.Task3) != nil {
		return lcApproval{}, lcInvalid
	}
	if _, err = e.git(ctx, "merge-base", "--is-ancestor", last.Task3, commit); err != nil {
		return lcApproval{}, lcInvalid
	}
	if s != nil {
		m := s.manifest
		if last.PrefixLength != m.PrefixLength || last.PrefixSHA != m.PrefixSHA || last.Fixture != m.Fixture || last.Record != m.Record || last.State != m.State || last.Inventory != m.Inventory || last.ID != m.ID || last.Manifest != lcSHA(s.files["stage.json"].data) {
			return lcApproval{}, lcInvalid
		}
		if err = e.gitInventory(ctx, commit, s.inventory); err != nil {
			return lcApproval{}, errors.New("approval git inventory differs")
		}
		if e.gitInventory(ctx, parent, s.inventory) != nil {
			return lcApproval{}, lcInvalid
		}
		prefix, err := e.blob(ctx, commit, lcEvidence)
		if err != nil || int64(len(prefix)) != m.PrefixLength || lcSHA(prefix) != m.PrefixSHA {
			return lcApproval{}, lcInvalid
		}
		parentPrefix, err := e.blob(ctx, parent, lcEvidence)
		if err != nil || !bytes.Equal(parentPrefix, prefix) {
			return lcApproval{}, lcInvalid
		}
	}
	return last, nil
}
func (e *legacyCompatEngine) gitInventory(ctx context.Context, commit string, inv lcInventory) error {
	b, err := e.git(ctx, "ls-tree", "-rz", "--name-only", commit, "--", lcCompat)
	if err != nil {
		return err
	}
	names := bytes.Split(bytes.TrimSuffix(b, []byte{0}), []byte{0})
	if len(b) == 0 {
		names = nil
	}
	if len(names) != len(inv.Entries) {
		return lcInvalid
	}
	for _, x := range inv.Entries {
		n, _ := lcInventoryName(x)
		path := lcCompat + "/" + n
		found := false
		for _, v := range names {
			if string(v) == path {
				found = true
			}
		}
		if !found {
			return lcInvalid
		}
		data, err := e.blob(ctx, commit, path)
		if err != nil || lcSHA(data) != x.SHA || int64(len(data)) != x.Size {
			return lcInvalid
		}
		mode, err := e.git(ctx, "ls-tree", commit, "--", path)
		if err != nil || !bytes.HasPrefix(mode, []byte("100644 blob ")) {
			return lcInvalid
		}
	}
	return nil
}

type lcRequest struct {
	verb, stage, dest, approval, evidence, expected, installed string
	verify, preinstall, requireTarget                          bool
}

func lcParse(args []string) (lcRequest, error) {
	r := lcRequest{}
	if len(args) == 0 || !isLegacyCompatVerb(args[0]) {
		return r, lcInvalid
	}
	r.verb = args[0]
	seen := map[string]bool{}
	for i := 1; i < len(args); i++ {
		k := args[i]
		if seen[k] {
			return r, lcInvalid
		}
		seen[k] = true
		switch k {
		case "--verify":
			r.verify = true
		case "--verify-preinstall":
			r.preinstall = true
		case "--require-installed-target":
			r.requireTarget = true
		default:
			if i+1 >= len(args) {
				return r, lcInvalid
			}
			i++
			v := args[i]
			switch k {
			case "--stage":
				r.stage = v
			case "--dest":
				r.dest = v
			case "--approval-commit":
				r.approval = v
			case "--evidence-commit":
				r.evidence = v
			case "--expect-state-sha256":
				r.expected = v
			case "--installed-state-sha256":
				r.installed = v
			default:
				return r, lcInvalid
			}
		}
	}
	allowed := map[string]bool{}
	allow := func(keys ...string) {
		for _, k := range keys {
			allowed[k] = true
		}
	}
	switch r.verb {
	case "legacy-compat":
		allow("--stage", "--dest", "--approval-commit", "--verify", "--verify-preinstall", "--require-installed-target")
		if r.verify == r.preinstall || (r.stage == "" && r.dest == "") || r.preinstall && (r.stage == "" || r.dest == "") || r.requireTarget && (r.approval == "" || r.dest == "") {
			return r, lcInvalid
		}
	case "legacy-compat-install", "legacy-compat-reprobe":
		allow("--stage", "--dest", "--approval-commit", "--expect-state-sha256")
		if r.stage == "" || r.dest == "" || !lcCommit.MatchString(r.approval) || !lcHex.MatchString(r.expected) {
			return r, lcInvalid
		}
	case "legacy-compat-disable":
		allow("--dest", "--expect-state-sha256")
		if r.dest == "" || !lcHex.MatchString(r.expected) {
			return r, lcInvalid
		}
	case "legacy-compat-evidence-append":
		allow("--stage", "--dest", "--approval-commit")
		if r.stage == "" || r.dest == "" || !lcCommit.MatchString(r.approval) {
			return r, lcInvalid
		}
	case "legacy-compat-evidence-rollback-append":
		allow("--stage", "--dest")
		if r.stage == "" || r.dest == "" {
			return r, lcInvalid
		}
	case "legacy-compat-install-rollback":
		allow("--stage", "--dest", "--approval-commit")
		if r.stage == "" || r.dest == "" || !lcCommit.MatchString(r.approval) {
			return r, lcInvalid
		}
	case "legacy-compat-stage-discard":
		allow("--stage")
		if r.stage == "" {
			return r, lcInvalid
		}
	case "legacy-compat-stage-finalize":
		allow("--stage", "--installed-state-sha256", "--approval-commit", "--evidence-commit")
		if r.stage == "" || !lcHex.MatchString(r.installed) || !lcCommit.MatchString(r.approval) || !lcCommit.MatchString(r.evidence) {
			return r, lcInvalid
		}
	}
	for k := range seen {
		if !allowed[k] {
			return r, lcInvalid
		}
	}
	if r.approval != "" && !lcCommit.MatchString(r.approval) {
		return r, lcInvalid
	}
	return r, nil
}
func (e *legacyCompatEngine) run(ctx context.Context, args []string) error {
	r, err := lcParse(args)
	if err != nil {
		return err
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.repo == "" {
		e.repo, err = os.Getwd()
		if err != nil {
			return lcInvalid
		}
	}
	root, err := lcOpenDir(e.repo)
	if err != nil {
		return err
	}
	defer root.close()
	b, err := e.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(string(b)) != e.repo {
		return lcInvalid
	}
	b, err = e.git(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	gitDir, err := lcOpenDir(strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}
	defer gitDir.close()
	// The directory lock coordinates read-only verification without creating a
	// file. Publishers additionally hold the frozen stable 0600 lock inode.
	if err = lcFlock(ctx, gitDir.file); err != nil {
		return err
	}
	var lock *os.File
	var lockInfo os.FileInfo
	if r.verb != "legacy-compat" {
		lock, err = lcLock(ctx, gitDir)
		if err != nil {
			return err
		}
		defer lock.Close()
		lockInfo, err = lock.Stat()
		if err != nil {
			return lcInvalid
		}
	}
	if r.dest != "" {
		wanted := lcCompat
		if strings.Contains(r.verb, "evidence-") {
			wanted = lcEvidence
		}
		if r.dest == wanted {
			r.dest = filepath.Join(e.repo, wanted)
		}
		if r.dest != filepath.Join(e.repo, wanted) {
			return lcInvalid
		}
	}
	var s *lcStage
	if r.stage != "" {
		if r.verb == "legacy-compat-stage-finalize" {
			s, err = e.loadFinalizeStage(ctx, r)
		} else {
			s, err = lcLoadStage(ctx, r.stage)
		}
		if err != nil {
			if r.verb == "legacy-compat-stage-discard" {
				if !lcStagePath.MatchString(r.stage) {
					return lcInvalid
				}
				if _, se := os.Lstat(r.stage); errors.Is(se, os.ErrNotExist) {
					return nil
				}
				s, err = e.loadDiscardStage(ctx, r.stage)
			}
			if r.verb == "legacy-compat-stage-finalize" {
				s, err = e.loadFinalizeStage(ctx, r)
			}
			if err != nil {
				return err
			}
		}
		if s.dir != nil {
			defer s.dir.close()
		}
	}
	var ledgerDir *lcDir
	var ledgerFile lcFile
	if r.approval != "" || (s != nil && s.files["install-started.json"].data != nil) {
		ledgerDir, err = lcOpenDir(filepath.Join(e.repo, filepath.Dir(lcLedger)))
		if err != nil {
			return err
		}
		defer ledgerDir.close()
		ledgerFile, err = ledgerDir.read(filepath.Base(lcLedger), 0, 1)
		if err != nil {
			return err
		}
	}
	guard := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if root.check() != nil || gitDir.check() != nil {
			return lcInvalid
		}
		if lock != nil {
			lockEntry, err := gitDir.read("codex-proxy-phase0.lock", 0600, 1)
			if err != nil || !os.SameFile(lockInfo, lockEntry.info) {
				return lcInvalid
			}
		}
		if ledgerDir != nil {
			if ledgerDir.check() != nil {
				return lcInvalid
			}
			current, err := ledgerDir.read(filepath.Base(lcLedger), 0, 1)
			if err != nil || !os.SameFile(ledgerFile.info, current.info) || !bytes.Equal(ledgerFile.data, current.data) {
				return lcInvalid
			}
		}
		if s != nil {
			return s.guard()
		}
		return nil
	}
	w := lcWriter{engine: e, guard: guard}
	switch r.verb {
	case "legacy-compat":
		if r.preinstall {
			return e.verifyPrior(s, r.dest)
		}
		if s != nil && r.dest == "" {
			return guard()
		}
		p, data, err := lcVerifyPath(r.dest)
		if err != nil {
			return err
		}
		if r.requireTarget {
			a, err := e.approval(ctx, r.approval, s)
			if err != nil || lcSHA(data["state.json"]) != a.State || p.RecordSHA256() != a.Record || p.FixtureSHA256() != a.Fixture {
				return lcInvalid
			}
		}
		return guard()
	case "legacy-compat-install", "legacy-compat-reprobe":
		return e.install(ctx, w, s, r)
	case "legacy-compat-disable":
		return e.disable(ctx, w, r)
	case "legacy-compat-evidence-append", "legacy-compat-evidence-rollback-append":
		return e.appendEvidence(ctx, w, s, r)
	case "legacy-compat-install-rollback":
		return e.rollbackInstall(ctx, w, s, r)
	case "legacy-compat-stage-discard":
		// This also covers partial-discard recovery after install-started has
		// already been unlinked. An empty stage has no remaining authority to bind.
		if s.manifest.ID != "" {
			if err = e.bindBeforeEvidenceCommit(ctx, &w, s); err != nil {
				return err
			}
		}
		if s.files["install-started.json"].data != nil {
			if e.verifyPrior(s, filepath.Join(e.repo, lcCompat)) != nil {
				return lcInvalid
			}
			if e.requirePrefix(s) != nil {
				return lcInvalid
			}
		}
		return e.removeStage(w, s)
	case "legacy-compat-stage-finalize":
		installed, err := e.requireInstalled(&w, s)
		if err != nil {
			return err
		}
		defer installed.close()
		if err = e.finalize(ctx, s, r); err != nil {
			return err
		}
		return e.removeStage(w, s)
	}
	return lcInvalid
}

func lcCurrentInventory(d *lcDir) (lcInventory, error) {
	data, err := lcReadDestination(d)
	if err != nil {
		return lcInventory{}, err
	}
	inv := lcInventory{Entries: []lcInventoryEntry{}, Schema: "codex-proxy/phase0-prior-inventory/v1"}
	for n, b := range data {
		if lcIsTemp(n) {
			return lcInventory{}, lcInvalid
		}
		f, err := d.read(n, 0, 1)
		if err != nil {
			return lcInventory{}, err
		}
		inv.Entries = append(inv.Entries, lcInventoryEntry{"regular", uint32(f.info.Mode().Perm()), []string{base64.RawURLEncoding.EncodeToString([]byte(n))}, lcSHA(b), int64(len(b))})
	}
	sort.Slice(inv.Entries, func(i, j int) bool { return inv.Entries[i].Path[0] < inv.Entries[j].Path[0] })
	return inv, nil
}

// Discard can resume a partially unlinked closed stage. Its surviving manifest
// still binds every remaining byte, and the current destination must already
// equal the exact pre-install inventory. The manifest is always removed last.
func (e *legacyCompatEngine) loadDiscardStage(ctx context.Context, path string) (*lcStage, error) {
	d, err := lcOpenDir(path)
	if err != nil {
		return nil, err
	}
	fail := func() (*lcStage, error) { d.close(); return nil, lcInvalid }
	var st unix.Stat_t
	if unix.Fstat(d.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 || lcFlock(ctx, d.file) != nil {
		return fail()
	}
	s := &lcStage{dir: d, files: map[string]lcFile{}, target: lcSnapshot{}}
	names, err := d.names()
	if err != nil {
		return fail()
	}
	if len(names) == 0 {
		return s, nil
	}
	for _, n := range names {
		if n != "stage.json" && n != "prior-inventory.json" && n != "state.json" && !lcContentName.MatchString(n) && !lcIsControl(n) {
			return fail()
		}
		f, err := d.read(n, 0600, 1)
		if err != nil {
			return fail()
		}
		s.files[n] = f
	}
	if lcDecode(s.files["stage.json"].data, &s.manifest) != nil || s.manifest.Schema != "codex-proxy/phase0-stage/v1" || (s.manifest.Operation != "install" && s.manifest.Operation != "reprobe") || !lcStageID.MatchString(s.manifest.ID) || !lcHex.MatchString(s.manifest.State) || !lcHex.MatchString(s.manifest.Fixture) || !lcHex.MatchString(s.manifest.Record) {
		return fail()
	}
	dest, err := lcOpenDir(filepath.Join(e.repo, lcCompat))
	if err != nil {
		return fail()
	}
	s.inventory, err = lcCurrentInventory(dest)
	dest.close()
	if err != nil || lcSHA(lcCanonical(s.inventory)) != s.manifest.Inventory || e.requirePrefix(s) != nil || e.beforeEvidenceCommit(ctx, s) != nil {
		return fail()
	}
	for n, f := range s.files {
		switch {
		case n == "stage.json":
		case n == "prior-inventory.json":
			if !bytes.Equal(f.data, lcCanonical(s.inventory)) {
				return fail()
			}
		case n == "state.json":
			if lcSHA(f.data) != s.manifest.State {
				return fail()
			}
		case lcContentName.MatchString(n):
			if !lcArtifact(n, f.data) || (n != "fixture-"+s.manifest.Fixture+".json" && n != "record-"+s.manifest.Record+".json") {
				return fail()
			}
		case lcIsControl(n):
			var v any
			switch n {
			case "prior-install-state.json":
				v = &lcPriorState{}
			case "install-started.json":
				v = &lcInstallControl{}
			case "evidence-append.json":
				v = &lcAppendControl{}
			}
			if lcDecode(f.data, v) != nil {
				return fail()
			}
		}
	}
	if s.validateControls() != nil {
		return fail()
	}
	return s, nil
}
func lcReadDestination(d *lcDir) (lcSnapshot, error) {
	names, err := d.names()
	if err != nil {
		return nil, err
	}
	files := lcSnapshot{}
	infos := map[string]os.FileInfo{}
	for _, n := range names {
		if n != "state.json" && !lcContentName.MatchString(n) && !lcIsDestinationTemp(n) {
			return nil, lcInvalid
		}
		links := uint64(1)
		if lcContentName.MatchString(n) || lcIsTemp(n) {
			links = 2
		}
		f, err := d.read(n, 0, links)
		if err != nil {
			return nil, err
		}
		if f.info.Mode().Perm() != 0600 && f.info.Mode().Perm() != 0644 {
			return nil, lcInvalid
		}
		if lcContentName.MatchString(n) && !lcArtifact(n, f.data) {
			return nil, lcInvalid
		}
		files[n] = f.data
		infos[n] = f.info
	}
	for n := range files {
		var st unix.Stat_t
		if unix.Fstatat(d.fd(), n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			return nil, lcInvalid
		}
		if st.Nlink == 2 {
			other := lcTemp(n)
			if lcIsTemp(n) {
				other = strings.TrimSuffix(strings.TrimPrefix(n, ".phase0-"), ".tmp")
			}
			if infos[other] == nil || !os.SameFile(infos[n], infos[other]) {
				return nil, lcInvalid
			}
		}
	}
	return files, nil
}
func lcReferenced(data lcSnapshot) (lcSnapshot, error) {
	var state struct {
		Fixture string `json:"fixture"`
		Record  string `json:"record"`
	}
	if json.Unmarshal(data["state.json"], &state) != nil {
		return nil, lcInvalid
	}
	out := lcSnapshot{"state.json": data["state.json"]}
	for _, n := range []string{state.Fixture, state.Record} {
		if n != "" {
			b, ok := data[n]
			if !ok {
				return nil, lcInvalid
			}
			out[n] = b
		}
	}
	return out, nil
}
func lcVerifyPath(path string) (transition.Policy, lcSnapshot, error) {
	d, e := lcOpenDir(path)
	if e != nil {
		return transition.Policy{}, nil, e
	}
	defer d.close()
	data, e := lcReadDestination(d)
	if e != nil {
		return transition.Policy{}, nil, e
	}
	p, e := transition.ValidateCompatibilityFS(data)
	if e == nil {
		e = d.check()
	}
	return p, data, e
}
func lcMatchInventory(d *lcDir, inv lcInventory, allow lcSnapshot) error {
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	for _, x := range inv.Entries {
		n, _ := lcInventoryName(x)
		f, err := d.read(n, os.FileMode(x.Mode), 1)
		if err != nil || f.info.Mode().Perm() != os.FileMode(x.Mode) || lcSHA(f.data) != x.SHA || int64(len(f.data)) != x.Size {
			return lcInvalid
		}
		delete(data, n)
	}
	for n, b := range data {
		if lcIsTemp(n) {
			continue
		}
		if target, ok := allow[n]; !ok || !bytes.Equal(b, target) {
			return lcInvalid
		}
	}
	return nil
}
func (e *legacyCompatEngine) verifyPrior(s *lcStage, path string) error {
	d, err := lcOpenDir(path)
	if err != nil {
		return err
	}
	defer d.close()
	if err = lcMatchInventory(d, s.inventory, nil); err != nil {
		return err
	}
	names, err := d.names()
	if err != nil || len(names) != len(s.inventory.Entries) {
		return lcInvalid
	}
	return s.guard()
}
func (e *legacyCompatEngine) install(ctx context.Context, w lcWriter, s *lcStage, r lcRequest) error {
	if s == nil || s.manifest.Operation != strings.TrimPrefix(r.verb, "legacy-compat-") {
		return lcInvalid
	}
	if _, err := e.approval(ctx, r.approval, s); err != nil {
		return err
	}
	d, err := lcOpenDir(r.dest)
	if err != nil {
		return err
	}
	defer d.close()
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	names, err := d.names()
	if err != nil {
		return err
	}
	if err = w.watch(d, names); err != nil {
		return err
	}
	current := lcSHA(data["state.json"])
	target := s.manifest.State
	if current != target {
		if current != r.expected || !e.now().Before(lcCutoff) {
			return lcInvalid
		}
		old, err := lcReferenced(data)
		if err != nil {
			return err
		}
		p, err := transition.ValidateCompatibilityFS(old)
		if err != nil || p.State() == transition.LegacyStateDisabled {
			return lcInvalid
		}
		if (r.verb == "legacy-compat-install" && p.State() != transition.LegacyStatePending) || (r.verb == "legacy-compat-reprobe" && p.State() != transition.LegacyStateEpoch1) {
			return lcInvalid
		}
		if err = lcMatchInventory(d, s.inventory, s.target); err != nil {
			return err
		}
		if s.files["install-started.json"].data == nil {
			if _, err := e.git(ctx, "diff", "--cached", "--no-ext-diff", "--no-textconv", "--quiet", "HEAD", "--", lcCompat); err != nil {
				return lcInvalid
			}
			diff, err := e.git(ctx, "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--", lcCompat)
			if err != nil || len(diff) != 0 {
				return lcInvalid
			}
		}
	} else {
		ref, err := lcReferenced(data)
		if err != nil {
			return err
		}
		if _, err = transition.ValidateCompatibilityFS(ref); err != nil {
			return err
		}
		if s.files["install-started.json"].data == nil {
			return lcInvalid
		}
	}
	prior := lcPriorState{Schema: "codex-proxy/phase0-prior-install-state/v1"}
	for _, x := range s.inventory.Entries {
		n, _ := lcInventoryName(x)
		if n == "state.json" {
			b, err := e.blob(ctx, r.approval, lcCompat+"/state.json")
			if err != nil || lcSHA(b) != x.SHA {
				return lcInvalid
			}
			prior.Present = true
			prior.Bytes = base64.RawURLEncoding.EncodeToString(b)
			prior.SHA = x.SHA
		}
	}
	if err = s.control(w, "prior-install-state.json", prior); err != nil {
		return err
	}
	if err = s.control(w, "install-started.json", lcInstallControl{r.approval, s.manifest.Inventory, "codex-proxy/phase0-install-started/v1", lcSHA(s.files["stage.json"].data), target}); err != nil {
		return err
	}
	// The approval proof is repeated at the first destination mutation, while
	// all stage identity descriptors and the repository lock remain held.
	if _, err = e.approval(ctx, r.approval, s); err != nil {
		return err
	}
	if err = w.guard(); err != nil {
		return err
	}
	if err = e.cleanTemps(w, d); err != nil {
		return err
	}
	if current != target {
		names := make([]string, 0, 2)
		for n := range s.target {
			if n != "state.json" {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			if err = w.publish(d, n, s.target[n], false); err != nil {
				return err
			}
		}
		if err = w.publish(d, "state.json", s.target["state.json"], true); err != nil {
			return err
		}
	}
	if err = e.cleanStale(w, d, s.target); err != nil {
		return err
	}
	_, final, err := lcVerifyPath(r.dest)
	if err != nil || lcSHA(final["state.json"]) != target {
		return lcInvalid
	}
	return w.guard()
}
func (e *legacyCompatEngine) cleanTemps(w lcWriter, d *lcDir) error {
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	names := make([]string, 0)
	for n := range data {
		if lcIsTemp(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if err = w.unlink(d, n, true); err != nil {
			return err
		}
	}
	return nil
}
func (e *legacyCompatEngine) cleanStale(w lcWriter, d *lcDir, target lcSnapshot) error {
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	for n, b := range target {
		if !bytes.Equal(data[n], b) {
			return lcInvalid
		}
	}
	names := make([]string, 0)
	for n, b := range data {
		if _, ok := target[n]; ok {
			continue
		}
		if !lcArtifact(n, b) {
			return lcInvalid
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err = w.unlink(d, n, false); err != nil {
			return err
		}
	}
	return w.sync(d)
}
func (e *legacyCompatEngine) disable(ctx context.Context, w lcWriter, r lcRequest) error {
	if e.now().Before(lcCutoff) {
		return lcInvalid
	}
	d, err := lcOpenDir(r.dest)
	if err != nil {
		return err
	}
	defer d.close()
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	names, err := d.names()
	if err != nil {
		return err
	}
	if err = w.watch(d, names); err != nil {
		return err
	}
	if !bytes.Equal(data["state.json"], lcDisabled) {
		if lcSHA(data["state.json"]) != r.expected {
			return lcInvalid
		}
		ref, err := lcReferenced(data)
		if err != nil {
			return err
		}
		p, err := transition.ValidateCompatibilityFS(ref)
		if err != nil || (p.State() != transition.LegacyStatePending && p.State() != transition.LegacyStateEpoch1) {
			return lcInvalid
		}
		for n := range data {
			if _, ok := ref[n]; !ok && !lcIsTemp(n) {
				return lcInvalid
			}
		}
		if _, err := e.git(ctx, "diff", "--cached", "--no-ext-diff", "--no-textconv", "--quiet", "HEAD", "--", lcCompat); err != nil {
			return lcInvalid
		}
		diff, err := e.git(ctx, "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--", lcCompat)
		if err != nil || len(diff) != 0 {
			return lcInvalid
		}
		if err = e.cleanTemps(w, d); err != nil {
			return err
		}
		if err = w.publish(d, "state.json", lcDisabled, true); err != nil {
			return err
		}
	}
	if err = e.cleanTemps(w, d); err != nil {
		return err
	}
	if err = e.cleanStale(w, d, lcSnapshot{"state.json": lcDisabled}); err != nil {
		return err
	}
	_, _, err = lcVerifyPath(r.dest)
	return err
}
func lcInstallApproval(s *lcStage) (string, error) {
	var c lcInstallControl
	if lcDecode(s.files["install-started.json"].data, &c) != nil {
		return "", lcInvalid
	}
	return c.Approval, nil
}
func (e *legacyCompatEngine) evidenceBytes(s *lcStage, approval string) ([]byte, error) {
	var f struct {
		Build  string   `json:"claude_code_build"`
		Models []string `json:"native_model_ids"`
	}
	if json.Unmarshal(s.target["fixture-"+s.manifest.Fixture+".json"], &f) != nil {
		return nil, lcInvalid
	}
	record := lcEvidenceRecord{Approval: approval, Approved: true, Build: f.Build, Fixture: s.manifest.Fixture, Models: f.Models, Record: s.manifest.Record, Schema: "codex-proxy/phase0-evidence/v1", ID: s.manifest.ID, State: s.manifest.State}
	return append(append([]byte("\n<!-- codex-proxy-phase0-evidence-v1 "), bytes.TrimSuffix(lcCanonical(record), []byte{'\n'})...), []byte(" -->\n")...), nil
}
func (e *legacyCompatEngine) requireInstalled(w *lcWriter, s *lcStage) (*lcDir, error) {
	d, err := lcOpenDir(filepath.Join(e.repo, lcCompat))
	if err != nil {
		return nil, err
	}
	fail := func() (*lcDir, error) { d.close(); return nil, lcInvalid }
	names, err := d.names()
	if err != nil || w.watch(d, names) != nil {
		return fail()
	}
	// Validate the snapshot whose descriptor identities the writer retains, not
	// a separately reopened path whose files could change before watch begins.
	data, err := lcReadDestination(d)
	if err != nil {
		return fail()
	}
	if _, err = transition.ValidateCompatibilityFS(data); err != nil || lcSHA(data["state.json"]) != s.manifest.State {
		return fail()
	}
	if w.check() != nil {
		return fail()
	}
	return d, nil
}
func (e *legacyCompatEngine) requirePrefix(s *lcStage) error {
	d, err := lcOpenDir(filepath.Join(e.repo, filepath.Dir(lcEvidence)))
	if err != nil {
		return err
	}
	defer d.close()
	f, err := d.read(filepath.Base(lcEvidence), 0, 1)
	if err != nil || int64(len(f.data)) != s.manifest.PrefixLength || lcSHA(f.data) != s.manifest.PrefixSHA {
		return lcInvalid
	}
	return nil
}
func (e *legacyCompatEngine) beforeEvidenceCommit(ctx context.Context, s *lcStage) error {
	head, err := e.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	return e.beforeEvidenceCommitAt(ctx, s, strings.TrimSpace(string(head)))
}

func (e *legacyCompatEngine) beforeEvidenceCommitAt(ctx context.Context, s *lcStage, head string) error {
	// Stage IDs are controller-generated identities. Once this identity has
	// appeared in committed evidence, reverting the document cannot reopen the
	// pre-commit rollback authority.
	history, err := e.git(ctx, "log", "-1", "--format=%H", "-S", `"stage_id":"`+s.manifest.ID+`"`, head, "--", lcEvidence)
	if err != nil || len(bytes.TrimSpace(history)) != 0 {
		return lcInvalid
	}
	b, err := e.blob(ctx, head, lcEvidence)
	if err != nil || int64(len(b)) != s.manifest.PrefixLength || lcSHA(b) != s.manifest.PrefixSHA {
		return lcInvalid
	}
	return nil
}

// Git does not participate in our cooperative directory lock. Pin the resolved
// commit used for authorization and revalidate it at every writer boundary,
// including immediately before the authoritative rename or stage unlink.
func (e *legacyCompatEngine) bindBeforeEvidenceCommit(ctx context.Context, w *lcWriter, s *lcStage) error {
	head, err := e.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err = e.beforeEvidenceCommitAt(ctx, s, strings.TrimSpace(string(head))); err != nil {
		return err
	}
	previous := w.guard
	w.guard = func() error {
		if previous != nil {
			if err := previous(); err != nil {
				return err
			}
		}
		current, err := e.git(ctx, "rev-parse", "HEAD")
		if err != nil || !bytes.Equal(current, head) {
			return lcInvalid
		}
		return nil
	}
	return w.check()
}
func (e *legacyCompatEngine) appendEvidence(ctx context.Context, w lcWriter, s *lcStage, r lcRequest) error {
	approval, err := lcInstallApproval(s)
	if err != nil {
		return err
	}
	if r.approval != "" && r.approval != approval {
		return lcInvalid
	}
	if _, err = e.approval(ctx, approval, s); err != nil {
		return err
	}
	if err = e.bindBeforeEvidenceCommit(ctx, &w, s); err != nil {
		return err
	}
	prefix, err := e.blob(ctx, approval, lcEvidence)
	if err != nil {
		return err
	}
	record, err := e.evidenceBytes(s, approval)
	if err != nil {
		return err
	}
	combined := append(slices.Clone(prefix), record...)
	d, err := lcOpenDir(filepath.Dir(r.dest))
	if err != nil {
		return err
	}
	defer d.close()
	name := filepath.Base(r.dest)
	f, err := d.read(name, 0, 1)
	if err != nil {
		return err
	}
	if err = w.watch(d, []string{name, lcTemp(name)}); err != nil {
		return err
	}
	rollback := r.verb == "legacy-compat-evidence-rollback-append"
	control := lcAppendControl{approval, lcSHA(record), int64(len(prefix)), lcSHA(prefix), "codex-proxy/phase0-evidence-append/v1", lcSHA(s.files["stage.json"].data)}
	if !bytes.Equal(f.data, prefix) && !bytes.Equal(f.data, combined) {
		return lcInvalid
	}
	if rollback {
		if s.files["evidence-append.json"].data == nil {
			if bytes.Equal(f.data, prefix) {
				return e.cleanEvidenceTemp(w, d, name)
			}
			return lcInvalid
		}
		if !bytes.Equal(s.files["evidence-append.json"].data, lcCanonical(control)) {
			return lcInvalid
		}
		if bytes.Equal(f.data, prefix) {
			return e.cleanEvidenceTemp(w, d, name)
		}
	} else {
		installed, err := e.requireInstalled(&w, s)
		if err != nil {
			return err
		}
		defer installed.close()
		if err = s.control(w, "evidence-append.json", control); err != nil {
			return err
		}
		if bytes.Equal(f.data, combined) {
			return e.cleanEvidenceTemp(w, d, name)
		}
	}
	if err = e.cleanEvidenceTemp(w, d, name); err != nil {
		return err
	}
	if rollback {
		return w.publish(d, name, prefix, true)
	}
	return w.publish(d, name, combined, true)
}
func (e *legacyCompatEngine) cleanEvidenceTemp(w lcWriter, d *lcDir, name string) error {
	if _, err := d.read(lcTemp(name), 0600, 1); errors.Is(err, os.ErrNotExist) {
		// A completed rename may be the last durable action of a crashed
		// attempt. Revalidate and fsync even when its temporary name is absent.
		return w.sync(d)
	} else if err != nil {
		return err
	}
	return w.unlink(d, lcTemp(name), true)
}
func (e *legacyCompatEngine) rollbackInstall(ctx context.Context, w lcWriter, s *lcStage, r lcRequest) error {
	approval, err := lcInstallApproval(s)
	if err != nil || approval != r.approval {
		return lcInvalid
	}
	if _, err = e.approval(ctx, approval, s); err != nil {
		return err
	}
	if err = e.bindBeforeEvidenceCommit(ctx, &w, s); err != nil {
		return err
	}
	if err = e.requirePrefix(s); err != nil {
		return err
	}
	d, err := lcOpenDir(r.dest)
	if err != nil {
		return err
	}
	defer d.close()
	data, err := lcReadDestination(d)
	if err != nil {
		return err
	}
	names, err := d.names()
	if err != nil {
		return err
	}
	if err = w.watch(d, names); err != nil {
		return err
	}
	prior := lcSnapshot{}
	for _, x := range s.inventory.Entries {
		n, _ := lcInventoryName(x)
		b, err := e.blob(ctx, approval, lcCompat+"/"+n)
		if err != nil || lcSHA(b) != x.SHA {
			return lcInvalid
		}
		prior[n] = b
	}
	current := data["state.json"]
	if !bytes.Equal(current, prior["state.json"]) && !bytes.Equal(current, s.target["state.json"]) {
		return lcInvalid
	}
	for n, b := range data {
		if lcIsTemp(n) {
			continue
		}
		if n == "state.json" {
			continue
		}
		if !bytes.Equal(b, prior[n]) && !bytes.Equal(b, s.target[n]) {
			return lcInvalid
		}
	}
	if err = e.cleanTemps(w, d); err != nil {
		return err
	}
	for _, x := range s.inventory.Entries {
		n, _ := lcInventoryName(x)
		if n == "state.json" {
			continue
		}
		if existing, ok := data[n]; !ok {
			itemWriter := w
			itemWriter.mode = os.FileMode(x.Mode)
			if err = itemWriter.publish(d, n, prior[n], false); err != nil {
				return err
			}
		} else if !bytes.Equal(existing, prior[n]) {
			return lcInvalid
		}
	}
	if !bytes.Equal(current, prior["state.json"]) {
		if len(prior["state.json"]) == 0 {
			return lcInvalid
		}
		stateWriter := w
		for _, x := range s.inventory.Entries {
			n, _ := lcInventoryName(x)
			if n == "state.json" {
				stateWriter.mode = os.FileMode(x.Mode)
			}
		}
		if err = stateWriter.publish(d, "state.json", prior["state.json"], true); err != nil {
			return err
		}
	}
	if err = e.cleanStale(w, d, prior); err != nil {
		return err
	}
	return e.verifyPrior(s, r.dest)
}
func (e *legacyCompatEngine) finalize(ctx context.Context, s *lcStage, r lcRequest) error {
	if r.installed != s.manifest.State {
		return lcInvalid
	}
	approval, err := lcInstallApproval(s)
	if err != nil || approval != r.approval {
		return lcInvalid
	}
	if _, err = e.approval(ctx, approval, s); err != nil {
		return err
	}
	if e.resolve(ctx, r.evidence) != nil {
		return lcInvalid
	}
	parents, err := e.git(ctx, "rev-list", "--parents", "-n", "1", r.evidence)
	fields := strings.Fields(string(parents))
	if err != nil || len(fields) != 2 {
		return lcInvalid
	}
	parent := fields[1]
	if _, err = e.git(ctx, "merge-base", "--is-ancestor", approval, parent); err != nil {
		return lcInvalid
	}
	if e.gitInventory(ctx, parent, s.inventory) != nil {
		return lcInvalid
	}
	prefix, err := e.blob(ctx, parent, lcEvidence)
	if err != nil || lcSHA(prefix) != s.manifest.PrefixSHA || int64(len(prefix)) != s.manifest.PrefixLength {
		return lcInvalid
	}
	record, err := e.evidenceBytes(s, approval)
	if err != nil {
		return err
	}
	combined := append(slices.Clone(prefix), record...)
	var control lcAppendControl
	if lcDecode(s.files["evidence-append.json"].data, &control) != nil || control.Record != lcSHA(record) || control.Approval != approval {
		return lcInvalid
	}
	evidence, err := e.blob(ctx, r.evidence, lcEvidence)
	if err != nil || !bytes.Equal(evidence, combined) {
		return lcInvalid
	}
	mode, err := e.git(ctx, "ls-tree", r.evidence, "--", lcEvidence)
	if err != nil || !bytes.HasPrefix(mode, []byte("100644 blob ")) {
		return lcInvalid
	}
	d, err := lcOpenDir(filepath.Join(e.repo, filepath.Dir(lcEvidence)))
	if err != nil {
		return err
	}
	current, err := d.read(filepath.Base(lcEvidence), 0, 1)
	d.close()
	if err != nil || !bytes.Equal(current.data, combined) {
		return lcInvalid
	}
	want := map[string]bool{lcEvidence: true}
	prior := map[string]string{}
	for _, x := range s.inventory.Entries {
		n, _ := lcInventoryName(x)
		prior[n] = x.SHA
		if b, ok := s.target[n]; !ok || lcSHA(b) != x.SHA {
			want[lcCompat+"/"+n] = true
		}
	}
	for n, b := range s.target {
		if prior[n] != lcSHA(b) {
			want[lcCompat+"/"+n] = true
		}
		committed, err := e.blob(ctx, r.evidence, lcCompat+"/"+n)
		if err != nil || !bytes.Equal(committed, b) {
			return lcInvalid
		}
		mode, err := e.git(ctx, "ls-tree", r.evidence, "--", lcCompat+"/"+n)
		if err != nil || !bytes.HasPrefix(mode, []byte("100644 blob ")) {
			return lcInvalid
		}
	}
	changes, err := e.git(ctx, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", parent, r.evidence)
	if err != nil {
		return err
	}
	paths := bytes.Split(bytes.TrimSuffix(changes, []byte{0}), []byte{0})
	if len(paths) != len(want) {
		return lcInvalid
	}
	for _, path := range paths {
		if !want[string(path)] {
			return lcInvalid
		}
	}
	listing, err := e.git(ctx, "ls-tree", "-rz", "--name-only", r.evidence, "--", lcCompat)
	if err != nil || bytes.Count(listing, []byte{0}) != len(s.target) {
		return lcInvalid
	}
	return s.guard()
}
func (e *legacyCompatEngine) removeStage(w lcWriter, s *lcStage) error {
	if s.dir == nil {
		return nil
	}
	// The entire closed inventory is checked before the first unlink. Each
	// subsequent unlink is descriptor-relative and revalidates every survivor.
	if err := s.guard(); err != nil {
		return err
	}
	names, err := s.dir.names()
	if err != nil {
		return err
	}
	sort.Slice(names, func(i, j int) bool {
		rank := func(n string) int {
			if n == "stage.json" {
				return 2
			}
			if n == "prior-inventory.json" {
				return 1
			}
			return 0
		}
		if rank(names[i]) != rank(names[j]) {
			return rank(names[i]) < rank(names[j])
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		if err = w.point("before-unlink"); err != nil {
			return err
		}
		if _, err = s.dir.read(n, 0600, 2); err != nil {
			return err
		}
		if err = unix.Unlinkat(s.dir.fd(), n, 0); err != nil {
			return err
		}
		delete(s.files, n)
		if err = w.point("after-unlink"); err != nil {
			return err
		}
		if err = w.sync(s.dir); err != nil {
			return err
		}
	}
	parent, err := lcOpenDir(filepath.Dir(s.dir.path))
	if err != nil {
		return err
	}
	defer parent.close()
	if err = s.dir.check(); err != nil {
		return err
	}
	if err = w.point("before-stage-rmdir"); err != nil {
		return err
	}
	if err = unix.Unlinkat(parent.fd(), filepath.Base(s.dir.path), unix.AT_REMOVEDIR); err != nil {
		return err
	}
	s.dir = nil
	if err = w.point("after-stage-rmdir"); err != nil {
		return err
	}
	return w.sync(parent)
}

// A successful evidence commit is a durable completion receipt. It allows the
// finalizer to reconstruct the approved bytes after any prefix of the closed
// unlink sequence, while rejecting every surviving entry that differs.
func (e *legacyCompatEngine) loadFinalizeStage(ctx context.Context, r lcRequest) (*lcStage, error) {
	if !lcStagePath.MatchString(r.stage) {
		return nil, lcInvalid
	}
	a, err := e.approval(ctx, r.approval, nil)
	if err != nil {
		return nil, err
	}
	s := &lcStage{files: map[string]lcFile{}, virtual: map[string]bool{}}
	s.policy, s.target, err = lcVerifyPath(filepath.Join(e.repo, lcCompat))
	if err != nil || lcSHA(s.target["state.json"]) != a.State || r.installed != a.State {
		return nil, lcInvalid
	}
	s.manifest = lcManifest{a.PrefixLength, a.PrefixSHA, a.Fixture, "install", a.Inventory, a.Record, "codex-proxy/phase0-stage/v1", a.ID, a.State}
	if lcSHA(lcCanonical(s.manifest)) != a.Manifest {
		s.manifest.Operation = "reprobe"
	}
	if lcSHA(lcCanonical(s.manifest)) != a.Manifest {
		return nil, lcInvalid
	}
	listing, err := e.git(ctx, "ls-tree", "-rz", "--name-only", r.approval, "--", lcCompat)
	if err != nil {
		return nil, err
	}
	names := bytes.Split(bytes.TrimSuffix(listing, []byte{0}), []byte{0})
	if len(listing) == 0 {
		names = nil
	}
	if len(names) > 3 {
		return nil, lcInvalid
	}
	inv := lcInventory{Entries: []lcInventoryEntry{}, Schema: "codex-proxy/phase0-prior-inventory/v1"}
	prior := lcSnapshot{}
	for _, path := range names {
		n := strings.TrimPrefix(string(path), lcCompat+"/")
		if n != "state.json" && !lcContentName.MatchString(n) {
			return nil, lcInvalid
		}
		b, err := e.blob(ctx, r.approval, string(path))
		if err != nil {
			return nil, err
		}
		prior[n] = b
		inv.Entries = append(inv.Entries, lcInventoryEntry{"regular", 0600, []string{base64.RawURLEncoding.EncodeToString([]byte(n))}, lcSHA(b), int64(len(b))})
	}
	sort.Slice(inv.Entries, func(i, j int) bool { return inv.Entries[i].Path[0] < inv.Entries[j].Path[0] })
	matched := false
	for mask := 0; mask < (1 << len(inv.Entries)); mask++ {
		for i := range inv.Entries {
			inv.Entries[i].Mode = 0600
			if mask&(1<<i) != 0 {
				inv.Entries[i].Mode = 0644
			}
		}
		if lcSHA(lcCanonical(inv)) == a.Inventory {
			matched = true
			break
		}
	}
	if !matched {
		return nil, lcInvalid
	}
	s.inventory = inv
	expected := map[string][]byte{"stage.json": lcCanonical(s.manifest), "prior-inventory.json": lcCanonical(inv)}
	for n, b := range s.target {
		expected[n] = b
	}
	p := lcPriorState{Schema: "codex-proxy/phase0-prior-install-state/v1"}
	if b, ok := prior["state.json"]; ok {
		p.Present = true
		p.Bytes = base64.RawURLEncoding.EncodeToString(b)
		p.SHA = lcSHA(b)
	}
	expected["prior-install-state.json"] = lcCanonical(p)
	expected["install-started.json"] = lcCanonical(lcInstallControl{r.approval, a.Inventory, "codex-proxy/phase0-install-started/v1", a.Manifest, a.State})
	record, err := e.evidenceBytes(s, r.approval)
	if err != nil {
		return nil, err
	}
	expected["evidence-append.json"] = lcCanonical(lcAppendControl{r.approval, lcSHA(record), a.PrefixLength, a.PrefixSHA, "codex-proxy/phase0-evidence-append/v1", a.Manifest})
	for n, b := range expected {
		s.files[n] = lcFile{data: b}
		s.virtual[n] = true
	}
	if _, err = os.Lstat(r.stage); errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	s.dir, err = lcOpenDir(r.stage)
	if err != nil {
		return nil, err
	}
	fail := func() (*lcStage, error) { s.dir.close(); return nil, lcInvalid }
	var st unix.Stat_t
	if unix.Fstat(s.dir.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 || lcFlock(ctx, s.dir.file) != nil {
		return fail()
	}
	present, err := s.dir.names()
	if err != nil {
		return fail()
	}
	for _, n := range present {
		want, ok := expected[n]
		if !ok {
			return fail()
		}
		f, err := s.dir.read(n, 0600, 1)
		if err != nil || !bytes.Equal(f.data, want) {
			return fail()
		}
		s.files[n] = f
		s.virtual[n] = false
	}
	return s, nil
}
