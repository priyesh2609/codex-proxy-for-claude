package acceptance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	testStageName = liveEvidenceStagePrefix + "AbC123"
	testExecName  = liveEvidenceExecPrefix + "XyZ789"
	testPriorDoc  = "# Phase 0 go/no-go\n\nprior evidence line\n"
)

func validTestRecord() LiveEvidenceRecord {
	return LiveEvidenceRecord{
		Schema:  liveEvidenceRecordSchema,
		Build:   LiveEvidenceBuild{ClaudeCodeBuild: "2.1.282", GoVersion: "go1.25.14", TestBinarySHA256: strings.Repeat("a", 64)},
		Counts:  LiveEvidenceCounts{CountTokens: 2, Handoffs: 2, NativeInference: 3, NonProCodex: 0, ProInference: 2, ToolApprovals: 0},
		Digests: LiveEvidenceDigests{ConfigSHA256: strings.Repeat("b", 64), FixtureSHA256: strings.Repeat("c", 64)},
		Models:  LiveEvidenceModels{NativeModel: "claude-opus-5-5", ProAlias: "gpt-claude-pro-5-5-normal", ProTarget: "gpt-5.5"},
		Scenarios: LiveEvidenceScenarios{CodexDiscovery: true, CodexStream: true, ContextCount: true, EffortMapping: true, NativeDiscovery: true,
			NativeError: true, NativeStream: true, SecretScanClean: true, SwitchRoundTrip: true, ToolContinuation: true},
	}
}

// fakeGit is an in-memory, read-only commit graph.
type fakeGit struct {
	head    string
	commits map[string]fakeCommit
	fail    string
}

type fakeCommit struct {
	parents []string
	changed []string
	files   map[string][]byte
}

func (g *fakeGit) ResolveCommit(_ context.Context, rev string) (string, error) {
	if g.fail == "resolve" {
		return "", errors.New("fail")
	}
	if rev == "HEAD" {
		return g.head, nil
	}
	if _, ok := g.commits[rev]; !ok {
		return "", errors.New("unknown")
	}
	return rev, nil
}

func (g *fakeGit) Parents(_ context.Context, commit string) ([]string, error) {
	if g.fail == "parents" {
		return nil, errors.New("fail")
	}
	return g.commits[commit].parents, nil
}

func (g *fakeGit) ChangedPaths(_ context.Context, commit string) ([]string, error) {
	if g.fail == "changed" {
		return nil, errors.New("fail")
	}
	return g.commits[commit].changed, nil
}

func (g *fakeGit) ReadBlob(_ context.Context, commit, path string, _ int64) ([]byte, error) {
	if g.fail == "blob" {
		return nil, errors.New("fail")
	}
	body, ok := g.commits[commit].files[path]
	if !ok {
		return nil, errors.New("missing")
	}
	return append([]byte(nil), body...), nil
}

type testStage struct {
	env    liveEvidenceEnv
	stage  string
	exec   string
	dest   string
	git    *fakeGit
	faults map[string]int
}

func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// newTestStage builds a stage exactly as the capture wrapper leaves it before
// the paid run: a 0700 stage with a canonical control.json and a 0700
// executable stage holding one scanner whose identity the control records.
func newTestStage(t *testing.T) *testStage {
	t.Helper()
	root := physicalTempDir(t)
	repo := physicalTempDir(t)
	stage := filepath.Join(root, testStageName)
	execStage := filepath.Join(root, testExecName)
	for _, dir := range []string{stage, execStage} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	scanner := filepath.Join(execStage, liveEvidenceScanner)
	if err := os.WriteFile(scanner, []byte("synthetic scanner executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(scanner, &st); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("synthetic scanner executable"))
	control, err := json.Marshal(liveEvidenceControl{ExecStage: execStage, ScannerDevice: int64(st.Dev), ScannerInode: uint64(st.Ino), ScannerSHA256: hex.EncodeToString(sum[:]), Schema: liveEvidenceControlSchema})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, liveEvidenceControlFile), append(control, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(repo, LiveEvidenceDestination)
	if err := os.WriteFile(dest, []byte(testPriorDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("1", 40)
	git := &fakeGit{head: head, commits: map[string]fakeCommit{head: {files: map[string][]byte{LiveEvidenceDestination: []byte(testPriorDoc)}}}}
	ts := &testStage{stage: stage, exec: execStage, dest: dest, git: git, faults: map[string]int{}}
	ts.env = liveEvidenceEnv{stageRoot: root, repoRoot: repo, git: git, now: time.Now, fault: func(point string) error {
		if n, ok := ts.faults[point]; ok {
			if n <= 1 {
				delete(ts.faults, point)
				return errors.New("injected")
			}
			ts.faults[point] = n - 1
		}
		return nil
	}}
	return ts
}

// capture drives the controller-side stage writes: the one-shot attempt and
// the one content-addressed record.
func (ts *testStage) capture(t *testing.T) string {
	t.Helper()
	if err := consumeGatewayAttempt(ts.env, ts.stage); err != nil {
		t.Fatal(err)
	}
	sum, err := ts.env.publishLiveEvidenceRecord(ts.stage, validTestRecord())
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func (ts *testStage) doc(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(ts.dest)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func (ts *testStage) block(t *testing.T) string {
	t.Helper()
	body, _, err := EncodeLiveEvidenceRecord(validTestRecord())
	if err != nil {
		t.Fatal(err)
	}
	return string(liveEvidenceBlock(body))
}

func assertLiveCode(t *testing.T, err error, want LiveEvidenceFailure) {
	t.Helper()
	if err == nil || liveEvidenceCode(err) != want {
		t.Fatalf("error %v, want %s", err, want)
	}
}

func TestLiveEvidenceRecordIsClosedAndCanonical(t *testing.T) {
	t.Parallel()
	body, sum, err := EncodeLiveEvidenceRecord(validTestRecord())
	if err != nil {
		t.Fatal(err)
	}
	if digest := sha256.Sum256(body); hex.EncodeToString(digest[:]) != sum || !bytes.HasSuffix(body, []byte("}\n")) {
		t.Fatal("record is not content addressed")
	}
	if _, err := DecodeLiveEvidenceRecord(body); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func([]byte) []byte{
		"whitespace": func(b []byte) []byte { return bytes.Replace(b, []byte(`":`), []byte(`": `), 1) },
		"unknown":    func(b []byte) []byte { return bytes.Replace(b, []byte(`{"build"`), []byte(`{"note":"x","build"`), 1) },
		"duplicate":  func(b []byte) []byte { return bytes.Replace(b, []byte(`{"build"`), []byte(`{"schema":"x","build"`), 1) },
		"no newline": func(b []byte) []byte { return bytes.TrimSuffix(b, []byte("\n")) },
		"trailing":   func(b []byte) []byte { return append(b, []byte("{}\n")...) },
		"false flag": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"native_error":true`), []byte(`"native_error":false`), 1)
		},
		"non-pro": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"non_pro_codex":0`), []byte(`"non_pro_codex":1`), 1)
		},
		"bad alias": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`gpt-claude-pro-5-5-normal`), []byte(`gpt-claude-xyz-5-5-normal`), 1)
		},
		"free text": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`claude-opus-5-5`), []byte(`claude opus says hi`), 1)
		},
		"two approve": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"tool_approvals":0`), []byte(`"tool_approvals":2`), 1)
		},
	} {
		if _, err := DecodeLiveEvidenceRecord(mutate(append([]byte(nil), body...))); err == nil {
			t.Errorf("%s: mutated record accepted", name)
		}
	}
	for name, mutate := range map[string]func(*LiveEvidenceRecord){
		"incomplete":       func(r *LiveEvidenceRecord) { r.Scenarios.SwitchRoundTrip = false },
		"build":            func(r *LiveEvidenceRecord) { r.Build.ClaudeCodeBuild = "2.1.283-beta" },
		"no build":         func(r *LiveEvidenceRecord) { r.Build.ClaudeCodeBuild = "" },
		"zero count":       func(r *LiveEvidenceRecord) { r.Counts.Handoffs = 0 },
		"bare alias":       func(r *LiveEvidenceRecord) { r.Models.ProAlias = "gpt" },
		"generated target": func(r *LiveEvidenceRecord) { r.Models.ProTarget = "gpt claude" },
		"digest":           func(r *LiveEvidenceRecord) { r.Digests.ConfigSHA256 = "zz" },
	} {
		record := validTestRecord()
		mutate(&record)
		if _, _, err := EncodeLiveEvidenceRecord(record); err == nil {
			t.Errorf("%s: invalid record encoded", name)
		}
	}
}

func TestLiveEvidenceStageLifecycleVerifyAppendRollbackAbandon(t *testing.T) {
	t.Parallel()
	ts := newTestStage(t)
	if _, err := ts.env.verify(ts.stage); err == nil {
		t.Fatal("stage without attempt and record verified")
	}
	ts.capture(t)
	if _, err := ts.env.verify(ts.stage); err != nil {
		t.Fatal(err)
	}
	// A consumed stage can never be re-armed or receive a second record.
	if err := consumeGatewayAttempt(ts.env, ts.stage); GatewayFailureCode(err) != GatewayAttemptConsumed {
		t.Fatalf("second attempt: %v", err)
	}
	if _, err := ts.env.publishLiveEvidenceRecord(ts.stage, validTestRecord()); err == nil {
		t.Fatal("second record published")
	}
	ctx := context.Background()
	if err := ts.env.appendEvidence(ctx, ts.stage, LiveEvidenceDestination); err != nil {
		t.Fatal(err)
	}
	want := testPriorDoc + ts.block(t)
	if ts.doc(t) != want {
		t.Fatalf("appended document %q", ts.doc(t))
	}
	if info, err := os.Stat(ts.dest); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("destination mode changed: %v %v", info.Mode(), err)
	}
	if err := ts.env.appendEvidence(ctx, ts.stage, LiveEvidenceDestination); err != nil || ts.doc(t) != want {
		t.Fatalf("append is not idempotent: %v", err)
	}
	// Abandon is refused while an append is active.
	assertLiveCode(t, ts.env.abandon(ts.stage), LiveEvidenceAppendStateInvalid)
	// Rollback is refused once HEAD already contains the append.
	ts.git.commits[ts.git.head] = fakeCommit{files: map[string][]byte{LiveEvidenceDestination: []byte(want)}}
	assertLiveCode(t, ts.env.rollbackAppend(ctx, ts.stage, LiveEvidenceDestination), LiveEvidenceCommitRejected)
	ts.git.commits[ts.git.head] = fakeCommit{files: map[string][]byte{LiveEvidenceDestination: []byte(testPriorDoc)}}
	// Rollback is refused when the working file is anything but prior+block.
	if err := os.WriteFile(ts.dest, []byte(want+"edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertLiveCode(t, ts.env.rollbackAppend(ctx, ts.stage, LiveEvidenceDestination), LiveEvidenceDestinationInvalid)
	if err := os.WriteFile(ts.dest, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ts.env.rollbackAppend(ctx, ts.stage, LiveEvidenceDestination); err != nil {
		t.Fatal(err)
	}
	if ts.doc(t) != testPriorDoc {
		t.Fatalf("rollback left %q", ts.doc(t))
	}
	if _, err := os.Lstat(filepath.Join(ts.stage, liveEvidenceAppend)); !os.IsNotExist(err) {
		t.Fatal("append state survived rollback")
	}
	if err := ts.env.abandon(ts.stage); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{ts.stage, ts.exec} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survived abandon", path)
		}
	}
}

func TestLiveEvidenceVerifyRejectsTamperedStages(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, ts *testStage){
		"extra file": func(t *testing.T, ts *testStage) {
			if err := os.WriteFile(filepath.Join(ts.stage, "notes.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"record digest": func(t *testing.T, ts *testStage) {
			matches, _ := filepath.Glob(filepath.Join(ts.stage, "evidence-*.json"))
			if len(matches) != 1 {
				t.Fatal("record missing")
			}
			if err := os.Rename(matches[0], filepath.Join(ts.stage, "evidence-"+strings.Repeat("0", 64)+".json")); err != nil {
				t.Fatal(err)
			}
		},
		"record mode": func(t *testing.T, ts *testStage) {
			matches, _ := filepath.Glob(filepath.Join(ts.stage, "evidence-*.json"))
			if err := os.Chmod(matches[0], 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"stage mode": func(t *testing.T, ts *testStage) {
			if err := os.Chmod(ts.stage, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"scanner digest": func(t *testing.T, ts *testStage) {
			if err := os.WriteFile(filepath.Join(ts.exec, liveEvidenceScanner), []byte("swapped scanner executable!"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"scanner replaced": func(t *testing.T, ts *testStage) {
			path := filepath.Join(ts.exec, liveEvidenceScanner)
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("synthetic scanner executable"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path + ".old"); err != nil {
				t.Fatal(err)
			}
		},
		"exec extra": func(t *testing.T, ts *testStage) {
			if err := os.WriteFile(filepath.Join(ts.exec, "gateway-live.test"), []byte("x"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"control symlink": func(t *testing.T, ts *testStage) {
			control := filepath.Join(ts.stage, liveEvidenceControlFile)
			body, err := os.ReadFile(control)
			if err != nil {
				t.Fatal(err)
			}
			elsewhere := filepath.Join(t.TempDir(), "control.json")
			if err := os.WriteFile(elsewhere, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(control); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, control); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts := newTestStage(t)
			ts.capture(t)
			tamper(t, ts)
			if _, err := ts.env.verify(ts.stage); err == nil {
				t.Fatal("tampered stage verified")
			}
			if err := ts.env.appendEvidence(context.Background(), ts.stage, LiveEvidenceDestination); err == nil || ts.doc(t) != testPriorDoc {
				t.Fatal("tampered stage appended")
			}
		})
	}
	ts := newTestStage(t)
	for _, path := range []string{"", "relative", ts.stage + "/", filepath.Join(filepath.Dir(ts.stage), liveEvidenceStagePrefix+"AbC12"), filepath.Join(filepath.Dir(ts.stage), liveEvidenceStagePrefix+"AbC1-3"), filepath.Join(filepath.Dir(ts.stage), "nested", testStageName)} {
		if _, err := ts.env.verify(path); liveEvidenceCode(err) != LiveEvidenceInvalidGrammar {
			t.Fatalf("stage path %q: %v", path, err)
		}
	}
}

// TestLiveEvidenceFaultsNeverLeavePartialDocuments injects a failure at every
// write, fsync, link, rename, and directory-fsync boundary of append and
// rollback, then proves the destination is exactly the prior bytes or exactly
// prior+record and that an unfaulted retry converges.
func TestLiveEvidenceFaultsNeverLeavePartialDocuments(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"write", "fsync", "link", "fsync-dir", "rename"} {
		for occurrence := 1; occurrence <= 2; occurrence++ {
			t.Run(point+"/"+string(rune('0'+occurrence)), func(t *testing.T) {
				t.Parallel()
				ts := newTestStage(t)
				ts.capture(t)
				ctx := context.Background()
				want := testPriorDoc + ts.block(t)
				ts.faults[point] = occurrence
				_ = ts.env.appendEvidence(ctx, ts.stage, LiveEvidenceDestination)
				if doc := ts.doc(t); doc != testPriorDoc && doc != want {
					t.Fatalf("partial destination %q", doc)
				}
				assertNoTemps(t, filepath.Dir(ts.dest), ts.stage)
				delete(ts.faults, point)
				if err := ts.env.appendEvidence(ctx, ts.stage, LiveEvidenceDestination); err != nil || ts.doc(t) != want {
					t.Fatalf("retry did not converge: %v %q", err, ts.doc(t))
				}
				ts.faults[point] = occurrence
				rollbackErr := ts.env.rollbackAppend(ctx, ts.stage, LiveEvidenceDestination)
				if doc := ts.doc(t); doc != testPriorDoc && doc != want {
					t.Fatalf("partial rollback %q", doc)
				}
				assertNoTemps(t, filepath.Dir(ts.dest), ts.stage)
				delete(ts.faults, point)
				if rollbackErr != nil {
					if err := ts.env.rollbackAppend(ctx, ts.stage, LiveEvidenceDestination); err != nil {
						t.Fatalf("rollback retry did not converge: %v %q", err, ts.doc(t))
					}
				}
				if ts.doc(t) != testPriorDoc {
					t.Fatalf("rollback left %q", ts.doc(t))
				}
				if _, err := os.Lstat(filepath.Join(ts.stage, liveEvidenceAppend)); !os.IsNotExist(err) {
					t.Fatal("append state survived a completed rollback")
				}
			})
		}
	}
	// Interruption after the append state is durable but before the rename:
	// the document is still the prior bytes and a retry completes it.
	ts := newTestStage(t)
	ts.capture(t)
	ts.faults["rename"] = 1
	if err := ts.env.appendEvidence(context.Background(), ts.stage, LiveEvidenceDestination); err == nil {
		t.Fatal("faulted append succeeded")
	}
	if _, err := os.Lstat(filepath.Join(ts.stage, liveEvidenceAppend)); err != nil || ts.doc(t) != testPriorDoc {
		t.Fatalf("interrupted append state: %v %q", err, ts.doc(t))
	}
	if _, err := ts.env.verify(ts.stage); err != nil {
		t.Fatal(err)
	}
	if err := ts.env.appendEvidence(context.Background(), ts.stage, LiveEvidenceDestination); err != nil {
		t.Fatal(err)
	}
}

func assertNoTemps(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".tmp-") {
				t.Fatalf("temporary %s left in %s", entry.Name(), dir)
			}
		}
	}
}

func TestLiveEvidenceFinalizeProvesTheExactEvidenceCommit(t *testing.T) {
	t.Parallel()
	parent := strings.Repeat("1", 40)
	commit := strings.Repeat("2", 40)
	setup := func(t *testing.T) (*testStage, string) {
		ts := newTestStage(t)
		ts.capture(t)
		if err := ts.env.appendEvidence(context.Background(), ts.stage, LiveEvidenceDestination); err != nil {
			t.Fatal(err)
		}
		after := testPriorDoc + ts.block(t)
		ts.git.commits[commit] = fakeCommit{parents: []string{parent}, changed: []string{LiveEvidenceDestination}, files: map[string][]byte{LiveEvidenceDestination: []byte(after)}}
		return ts, after
	}
	cases := map[string]func(ts *testStage, after string) string{
		"non-hex":   func(*testStage, string) string { return "HEAD" },
		"short":     func(*testStage, string) string { return commit[:12] },
		"unknown":   func(*testStage, string) string { return strings.Repeat("3", 40) },
		"unrelated": func(ts *testStage, _ string) string { return parent },
		"merge": func(ts *testStage, after string) string {
			c := ts.git.commits[commit]
			c.parents = []string{parent, parent}
			ts.git.commits[commit] = c
			return commit
		},
		"extra path": func(ts *testStage, after string) string {
			c := ts.git.commits[commit]
			c.changed = []string{LiveEvidenceDestination, "README.md"}
			ts.git.commits[commit] = c
			return commit
		},
		"wrong prior": func(ts *testStage, after string) string {
			ts.git.commits[parent] = fakeCommit{files: map[string][]byte{LiveEvidenceDestination: []byte("other\n")}}
			return commit
		},
		"missing block": func(ts *testStage, after string) string {
			c := ts.git.commits[commit]
			c.files = map[string][]byte{LiveEvidenceDestination: []byte(testPriorDoc)}
			ts.git.commits[commit] = c
			return commit
		},
		"extra bytes": func(ts *testStage, after string) string {
			c := ts.git.commits[commit]
			c.files = map[string][]byte{LiveEvidenceDestination: []byte(after + "x")}
			ts.git.commits[commit] = c
			return commit
		},
		"resolve fails": func(ts *testStage, _ string) string { ts.git.fail = "resolve"; return commit },
		"parents fails": func(ts *testStage, _ string) string { ts.git.fail = "parents"; return commit },
		"changed fails": func(ts *testStage, _ string) string { ts.git.fail = "changed"; return commit },
		"blob fails":    func(ts *testStage, _ string) string { ts.git.fail = "blob"; return commit },
		"no append":     nil,
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts, after := setup(t)
			target := commit
			if mutate == nil {
				if err := ts.env.rollbackAppend(context.Background(), ts.stage, LiveEvidenceDestination); err != nil {
					t.Fatal(err)
				}
			} else {
				target = mutate(ts, after)
			}
			if err := ts.env.finalize(context.Background(), ts.stage, target); err == nil {
				t.Fatal("wrong commit finalized")
			}
			ts.git.fail = ""
			// Nothing was removed: the stage still fully verifies.
			if _, err := ts.env.verify(ts.stage); err != nil {
				t.Fatalf("finalize removed state before proving the commit: %v", err)
			}
		})
	}
	ts, _ := setup(t)
	ts.faults["remove-scanner"] = 1
	if err := ts.env.finalize(context.Background(), ts.stage, commit); err == nil {
		t.Fatal("faulted finalize succeeded")
	}
	if _, err := ts.env.verify(ts.stage); err != nil {
		t.Fatal(err)
	}
	if err := ts.env.finalize(context.Background(), ts.stage, commit); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{ts.stage, ts.exec} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survived finalize", path)
		}
	}
}

func TestLiveEvidenceCLIGrammarIsClosed(t *testing.T) {
	t.Parallel()
	ts := newTestStage(t)
	ts.capture(t)
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		code := runLiveEvidenceCLI(context.Background(), args, &out, ts.env)
		return code, out.String()
	}
	for _, args := range [][]string{
		{}, {"verify"}, {"verify", "--stage"}, {"verify", "--stage=" + ts.stage}, {"verify", "--stage", ts.stage, "--stage", ts.stage},
		{"verify", "--stage", ts.stage, "--dest", LiveEvidenceDestination}, {"append", "--stage", ts.stage}, {"unknown", "--stage", ts.stage},
		{"finalize", "--stage", ts.stage}, {"abandon", "--dest", LiveEvidenceDestination}, {"verify", "--stage", "-x"},
		{"append", "--stage", ts.stage, "--dest", "docs/OTHER.md\n"},
	} {
		if code, out := run(args...); code != 1 || out != "invalid_grammar\n" {
			t.Fatalf("%q: %d %q", args, code, out)
		}
	}
	if code, out := run("verify", "--stage", ts.stage); code != 0 || out != "verified\n" {
		t.Fatalf("verify %d %q", code, out)
	}
	if code, out := run("append", "--stage", ts.stage, "--dest", "docs/OTHER.md"); code != 1 || out != "destination_invalid\n" {
		t.Fatalf("other destination %d %q", code, out)
	}
	if code, out := run("append", "--stage", ts.stage, "--dest", LiveEvidenceDestination); code != 0 || out != "appended\n" {
		t.Fatalf("append %d %q", code, out)
	}
	if code, out := run("rollback-append", "--stage", ts.stage, "--dest", LiveEvidenceDestination); code != 0 || out != "rolled_back\n" {
		t.Fatalf("rollback %d %q", code, out)
	}
	if code, out := run("abandon", "--stage", ts.stage); code != 0 || out != "abandoned\n" {
		t.Fatalf("abandon %d %q", code, out)
	}
	if code, out := run("verify", "--stage", ts.stage); code != 1 || out != "stage_invalid\n" {
		t.Fatalf("verify after abandon %d %q", code, out)
	}
}

func TestLiveEvidenceSanitizerEmitsOnlyClosedCodes(t *testing.T) {
	t.Parallel()
	canary := "SANITIZER-RAW-CANARY-7f3a"
	cases := []struct {
		name  string
		input string
		code  int
		out   string
	}{
		{"pass", "PASS\n", 0, "test_pass\n"},
		{"verbose pass", "=== RUN   TestGatewayLiveAcceptance\n--- PASS: TestGatewayLiveAcceptance (12.34s)\nPASS\n", 0, "test_pass\n"},
		{"closed failure", "--- FAIL: TestGatewayLiveAcceptance (1.20s)\n    gateway_live_test.go:42: gateway_acceptance_failure secret_detected\nFAIL\n", 1, "test_fail\ngateway_failure secret_detected\n"},
		{"unknown code", "    gateway_live_test.go:42: gateway_acceptance_failure " + "zz_" + "unknown\nFAIL\n", 1, "unrecognized_output\ntest_fail\n"},
		{"raw provider bytes", "PASS\n" + canary + " provider said something\n", 1, "unrecognized_output\n"},
		{"raw then pass", canary + "\nPASS\n", 1, "unrecognized_output\n"},
		{"panic line", "panic: " + canary + "\n", 1, "unrecognized_output\n"},
		{"bootstrap", "traceback_suppression_failed\n", 1, "bootstrap_failure traceback_suppression_failed\n"},
		{"quit", "signal_quit\nFAIL\n", 1, "signal_quit\ntest_fail\n"},
		{"two passes", "PASS\nPASS\n", 1, "duplicate_verdict\n"},
		{"no tests", "testing: warning: no tests to run\nPASS\n", 1, "no_tests\n"},
		{"empty", "", 1, "no_verdict\n"},
		{"no newline pass", "PASS", 0, "test_pass\n"},
		{"long line", strings.Repeat("x", sanitizerMaxLine+10) + canary + "\n", 1, "output_overflow\n"},
		{"too many lines", strings.Repeat("=== RUN   TestGatewayLiveAcceptance\n", sanitizerMaxLines+1), 1, "output_overflow\n"},
		{"too many bytes", strings.Repeat(strings.Repeat("y", 4000)+"\n", 70), 1, "unrecognized_output\noutput_overflow\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			code := SanitizeTestOutput(context.Background(), strings.NewReader(c.input), &out)
			if code != c.code || out.String() != c.out {
				t.Fatalf("code %d out %q, want %d %q", code, out.String(), c.code, c.out)
			}
			if strings.Contains(out.String(), canary) || strings.Contains(out.String(), "provider") {
				t.Fatal("raw bytes reached sanitizer output")
			}
		})
	}
	// Overflow keeps draining so the producer is not killed mid-cleanup.
	reader := &drainReader{remaining: 2 << 20}
	var out bytes.Buffer
	if SanitizeTestOutput(context.Background(), reader, &out) == 0 || reader.remaining != 0 {
		t.Fatalf("overflow did not drain: %d left, %q", reader.remaining, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out.Reset()
	if SanitizeTestOutput(ctx, strings.NewReader("PASS\n"), &out) == 0 || out.String() != "canceled\n" {
		t.Fatalf("canceled sanitizer %q", out.String())
	}
}

type drainReader struct{ remaining int }

func (r *drainReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, errors.New("eof")
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := range p[:n] {
		p[i] = 'z'
	}
	r.remaining -= n
	return n, nil
}

// TestLiveEvidenceAcceptsAnyClaudeBuild: no Claude Code build is pinned (S116).
func TestLiveEvidenceAcceptsAnyClaudeBuild(t *testing.T) {
	for _, build := range []string{"2.1.282", "2.1.316", "3.0.0"} {
		record := validTestRecord()
		record.Build.ClaudeCodeBuild = build
		if _, _, err := EncodeLiveEvidenceRecord(record); err != nil {
			t.Fatalf("%s rejected: %v", build, err)
		}
	}
}
