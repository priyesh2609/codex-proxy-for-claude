package phase0

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const testCompatPath = "internal/transition/compatibility"

// These reproduce the independent review findings, with explicit durability,
// inode-replacement, and authority-boundary assertions.
func TestLegacyCompatEvidenceRetryDurability(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprint("rollback=", rollback), func(t *testing.T) {
			f := newCompatFixture(t)
			if err := f.run(f.installArgs()...); err != nil {
				t.Fatal(err)
			}
			args := []string{"legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval}
			if rollback {
				if err := f.run(args...); err != nil {
					t.Fatal(err)
				}
				args = []string{"legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath)}
			}
			hit := false
			f.engine.fault = func(p string) error {
				if p == "after-manifest-rename" {
					hit = true
					return errors.New("crash before parent fsync")
				}
				return nil
			}
			if err := f.run(args...); err == nil || !hit {
				t.Fatalf("fault not hit: %v", err)
			}
			if _, err := os.Stat(filepath.Join(f.repo, filepath.Dir(testEvidencePath), lcTemp(filepath.Base(testEvidencePath)))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rename left temp: %v", err)
			}
			syncs := 0
			f.engine.fault = func(p string) error {
				if p == "after-directory-fsync" {
					syncs++
				}
				return nil
			}
			if err := f.run(args...); err != nil {
				t.Fatal(err)
			}
			if syncs == 0 {
				t.Fatal("retry returned success without any directory fsync after interrupted rename")
			}
		})
	}
}

func TestLegacyCompatInstalledTargetBoundaryGuard(t *testing.T) {
	for _, operation := range []string{"append-control", "append-rename", "finalize"} {
		for _, artifact := range []bool{false, true} {
			t.Run(fmt.Sprint(operation, "/artifact=", artifact), func(t *testing.T) {
				f := newCompatFixture(t)
				if err := f.run(f.installArgs()...); err != nil {
					t.Fatal(err)
				}
				args := []string{"legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval}
				point := "before-write"
				if operation == "append-rename" {
					point = "before-manifest-rename"
				}
				if operation == "finalize" {
					if err := f.run(args...); err != nil {
						t.Fatal(err)
					}
					testGit(t, f.repo, "add", ".")
					testGit(t, f.repo, "commit", "-qm", "evidence")
					args = []string{"legacy-compat-stage-finalize", "--stage", f.stage, "--installed-state-sha256", testSHA(f.target), "--approval-commit", f.approval, "--evidence-commit", testGit(t, f.repo, "rev-parse", "HEAD")}
					point = "before-unlink"
				}
				evidencePath := filepath.Join(f.repo, testEvidencePath)
				before, err := os.ReadFile(evidencePath)
				if err != nil {
					t.Fatal(err)
				}
				name := "state.json"
				if artifact {
					for n := range f.files {
						if strings.HasPrefix(n, "fixture-") {
							name = n
						}
					}
					if name == "state.json" {
						t.Fatal("missing fixture")
					}
				}
				targetPath := filepath.Join(f.repo, testCompatPath, name)
				original, err := os.ReadFile(targetPath)
				if err != nil {
					t.Fatal(err)
				}
				hit := false
				f.engine.fault = func(p string) error {
					if p == point && !hit {
						hit = true
						// Identical bytes, different inode: validation must retain identity.
						replacement := filepath.Join(f.repo, "replacement")
						testWrite(t, replacement, original)
						if err := os.Rename(replacement, targetPath); err != nil {
							t.Fatal(err)
						}
					}
					return nil
				}
				if err := f.run(args...); !hit || err == nil {
					t.Fatalf("target replacement accepted: hit=%v err=%v", hit, err)
				}
				after, err := os.ReadFile(evidencePath)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("evidence changed after target replacement")
				}
				if _, err := os.Stat(filepath.Join(f.stage, "stage.json")); err != nil {
					t.Fatalf("stage not retained: %v", err)
				}
			})
		}
	}
}

func TestLegacyCompatRollbackCommitBoundaryGuard(t *testing.T) {
	for _, operation := range []string{"evidence", "install", "discard"} {
		points := []string{"before-write", "before-manifest-rename"}
		if operation == "discard" {
			points = []string{"before-unlink"}
		}
		for _, point := range points {
			t.Run(operation+"/"+point, func(t *testing.T) {
				f := newCompatFixture(t)
				if err := f.run(f.installArgs()...); err != nil {
					t.Fatal(err)
				}
				appendArgs := []string{"legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval}
				if err := f.run(appendArgs...); err != nil {
					t.Fatal(err)
				}
				evidencePath := filepath.Join(f.repo, testEvidencePath)
				record, err := os.ReadFile(evidencePath)
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", evidencePath}
				if operation != "evidence" {
					if err := f.run(args...); err != nil {
						t.Fatal(err)
					}
					args = []string{"legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval}
					if operation == "discard" {
						if err := f.run(args...); err != nil {
							t.Fatal(err)
						}
						args = []string{"legacy-compat-stage-discard", "--stage", f.stage}
					}
				}
				hit := false
				f.engine.fault = func(p string) error {
					if p == point && !hit {
						hit = true
						if operation != "evidence" {
							testWrite(t, evidencePath, record)
						}
						testGit(t, f.repo, "add", ".")
						testGit(t, f.repo, "commit", "-qm", "evidence crossed rollback boundary")
					}
					return nil
				}
				if err := f.run(args...); !hit || err == nil {
					t.Fatalf("committed evidence rollback accepted: hit=%v err=%v", hit, err)
				}
				after, err := os.ReadFile(evidencePath)
				if err != nil || !bytes.Equal(after, record) {
					t.Fatal("committed evidence record not preserved")
				}
				if _, err := os.Stat(filepath.Join(f.stage, "stage.json")); err != nil {
					t.Fatalf("stage not retained: %v", err)
				}
			})
		}
	}
}

func TestLegacyCompatRollbackPinsResolvedCommit(t *testing.T) {
	// Even an unrelated commit invalidates this operation's authorization:
	// merely repeating the prefix/history predicates is not a state binding.
	for _, operation := range []string{"evidence", "install", "discard"} {
		t.Run(operation, func(t *testing.T) {
			f := newCompatFixture(t)
			if err := f.run(f.installArgs()...); err != nil {
				t.Fatal(err)
			}
			args := []string{"legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval}
			point := "before-manifest-rename"
			if operation == "evidence" {
				if err := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); err != nil {
					t.Fatal(err)
				}
				args = []string{"legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath)}
			} else if operation == "discard" {
				if err := f.run(args...); err != nil {
					t.Fatal(err)
				}
				args = []string{"legacy-compat-stage-discard", "--stage", f.stage}
				point = "before-unlink"
			}
			hit := false
			f.engine.fault = func(p string) error {
				if p == point && !hit {
					hit = true
					testGit(t, f.repo, "commit", "--allow-empty", "-qm", "unrelated commit invalidates resolved authority")
				}
				return nil
			}
			if err := f.run(args...); !hit || err == nil {
				t.Fatalf("changed resolved HEAD accepted: hit=%v err=%v", hit, err)
			}
			if _, err := os.Stat(filepath.Join(f.stage, "stage.json")); err != nil {
				t.Fatalf("stage not retained: %v", err)
			}
		})
	}
}

func TestLegacyCompatInstalledTargetRetainsLinkPolicy(t *testing.T) {
	f := newCompatFixture(t)
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	hit := false
	f.engine.fault = func(p string) error {
		if p == "before-manifest-rename" && !hit {
			hit = true
			if err := os.Link(filepath.Join(f.repo, testCompatPath, "state.json"), filepath.Join(f.repo, "outside-hardlink")); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	err := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval)
	if !hit || err == nil {
		t.Fatalf("installed hardlink policy not retained: hit=%v err=%v", hit, err)
	}
	evidence, err := os.ReadFile(filepath.Join(f.repo, testEvidencePath))
	if err != nil || string(evidence) != "# Evidence\n" {
		t.Fatal("evidence changed after installed hardlink mutation")
	}
	if _, err := os.Stat(filepath.Join(f.stage, "stage.json")); err != nil {
		t.Fatal("stage not retained")
	}
}

func TestLegacyCompatDirtyIndexIsNotCleanDestination(t *testing.T) {
	for _, operation := range []string{"install", "disable"} {
		t.Run(operation, func(t *testing.T) {
			f := newCompatFixture(t)
			path := filepath.Join(f.repo, testCompatPath, "state.json")
			testWrite(t, path, lcDisabled)
			testGit(t, f.repo, "add", testCompatPath+"/state.json")
			testWrite(t, path, testPending)
			args := f.installArgs()
			if operation == "disable" {
				f.engine.now = func() time.Time { return lcCutoff }
				args = []string{"legacy-compat-disable", "--dest", filepath.Join(f.repo, testCompatPath), "--expect-state-sha256", testSHA(testPending)}
			}
			if f.run(args...) == nil {
				t.Fatal("dirty index accepted as clean destination")
			}
			assertState(t, f, testPending)
		})
	}
}

func TestLegacyCompatDiscardDoesNotWeakenControlSchemas(t *testing.T) {
	f := newCompatFixture(t)
	prior := map[string]any{"schema": "codex-proxy/phase0-prior-install-state/v1", "state_bytes_b64": base64.RawURLEncoding.EncodeToString(testPending), "state_present": true, "state_sha256": testSHA(testPending)}
	control := map[string]any{"approval_commit": f.approval, "prior_inventory_sha256": testSHA(f.inventory), "schema": "wrong-schema", "stage_manifest_sha256": testSHA(f.manifest), "target_state_sha256": testSHA(f.target)}
	testWrite(t, filepath.Join(f.stage, "prior-install-state.json"), testCanon(prior))
	testWrite(t, filepath.Join(f.stage, "install-started.json"), testCanon(control))
	if f.run("legacy-compat-stage-discard", "--stage", f.stage) == nil {
		t.Fatal("discard recovery accepted malformed control schema")
	}
}

func TestLegacyCompatCommittedEvidenceCannotBeRevertedIntoRollbackAuthority(t *testing.T) {
	f := newCompatFixture(t)
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	if err := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.repo, "add", ".")
	testGit(t, f.repo, "commit", "-qm", "evidence")
	testWrite(t, filepath.Join(f.repo, testEvidencePath), []byte("# Evidence\n"))
	testGit(t, f.repo, "add", testEvidencePath)
	testGit(t, f.repo, "commit", "-qm", "restore prefix after evidence")
	if f.run("legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval) == nil {
		t.Fatal("post-commit prefix restoration reopened rollback authority")
	}
}

func TestLegacyCompatEvidenceCanonicalKeyOrder(t *testing.T) {
	f := newCompatFixture(t)
	s, err := lcLoadStage(context.Background(), f.stage)
	if err != nil {
		t.Fatal(err)
	}
	defer s.dir.close()
	got, err := f.engine.evidenceBytes(s, f.approval)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"approved": true, "approval_commit": f.approval, "claude_code_build": "claude-cli/2.1.0", "fixture_sha256": s.manifest.Fixture, "native_model_ids": []string{"model-a"}, "record_sha256": s.manifest.Record, "schema": "codex-proxy/phase0-evidence/v1", "stage_id": strings.Repeat("a", 32), "state_sha256": testSHA(f.target)}
	canonical := testCanon(want)
	expected := append(append([]byte("\n<!-- codex-proxy-phase0-evidence-v1 "), canonical[:len(canonical)-1]...), []byte(" -->\n")...)
	if !bytes.Equal(got, expected) {
		t.Fatal("evidence object is not in raw UTF-8 ascending key order")
	}
}

func TestLegacyCompatMatchingFinalRevalidatedAndFsynced(t *testing.T) {
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := []byte("complete\n")
	n := "fixture-" + testSHA(b) + ".json"
	testWrite(t, filepath.Join(path, n), b)
	d, err := lcOpenDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	count := 0
	engine := &legacyCompatEngine{fault: func(p string) error {
		if p == "before-file-fsync" {
			count++
		}
		return nil
	}}
	w := lcWriter{engine: engine}
	if err := w.publish(d, n, b, false); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("expected temp and matching-final fsync boundaries, got %d", count)
	}
}
func TestLegacyCompatDiscardDirectoryRemovalRecovery(t *testing.T) {
	for _, point := range []string{"before-stage-rmdir", "after-stage-rmdir"} {
		t.Run(point, func(t *testing.T) {
			f := newCompatFixture(t)
			hit := false
			f.engine.fault = func(p string) error {
				if p == point && !hit {
					hit = true
					return fmt.Errorf("fault")
				}
				return nil
			}
			if err := f.run("legacy-compat-stage-discard", "--stage", f.stage); err == nil || !hit {
				t.Fatalf("directory removal fault not reached: %v %v", hit, err)
			}
			f.engine.fault = nil
			if err := f.run("legacy-compat-stage-discard", "--stage", f.stage); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacyCompatPublisherChild(t *testing.T) {
	repo := os.Getenv("PHASE0_TEST_PUBLISH_REPO")
	if repo == "" {
		return
	}
	engine := legacyCompatEngine{repo: repo, now: func() time.Time { return time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC) }}
	args := []string{"legacy-compat-install", "--stage", os.Getenv("PHASE0_TEST_PUBLISH_STAGE"), "--dest", filepath.Join(repo, testCompatPath), "--approval-commit", os.Getenv("PHASE0_TEST_PUBLISH_APPROVAL"), "--expect-state-sha256", testSHA(testPending)}
	if err := engine.run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
}
func TestLegacyCompatConcurrentPublishers(t *testing.T) {
	f := newCompatFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	commands := []*exec.Cmd{}
	outputs := []*bytes.Buffer{}
	for i := 0; i < 2; i++ {
		c := exec.CommandContext(ctx, exe, "-test.run=^TestLegacyCompatPublisherChild$", "-test.count=1")
		c.Env = append(os.Environ(), "PHASE0_TEST_PUBLISH_REPO="+f.repo, "PHASE0_TEST_PUBLISH_STAGE="+f.stage, "PHASE0_TEST_PUBLISH_APPROVAL="+f.approval)
		out := &bytes.Buffer{}
		c.Stdout = out
		c.Stderr = out
		commands = append(commands, c)
		outputs = append(outputs, out)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range commands {
		if err := c.Wait(); err != nil {
			t.Fatalf("publisher %d: %v %s", i, err, outputs[i].String())
		}
	}
	assertState(t, f, f.target)
	if err := f.run("legacy-compat", "--verify", "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval, "--require-installed-target"); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyCompatVerifyCreatesNoArtifacts(t *testing.T) {
	f := newCompatFixture(t)
	if err := f.run("legacy-compat", "--verify", "--dest", filepath.Join(f.repo, testCompatPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(f.repo, ".git", "codex-proxy-phase0.lock")); !os.IsNotExist(err) {
		t.Fatal("read-only verify created lock artifact")
	}
	if got := testGit(t, f.repo, "status", "--porcelain"); got != "" {
		t.Fatal("read-only verify changed worktree")
	}
	assertState(t, f, testPending)
}

func TestLegacyCompatInventoryZeroModeIsNotWildcard(t *testing.T) {
	f := newCompatFixture(t)
	d, err := lcOpenDir(filepath.Join(f.repo, testCompatPath))
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	inv := lcInventory{Entries: []lcInventoryEntry{{"regular", 0, []string{base64.RawURLEncoding.EncodeToString([]byte("state.json"))}, testSHA(testPending), int64(len(testPending))}}, Schema: "codex-proxy/phase0-prior-inventory/v1"}
	if lcMatchInventory(d, inv, nil) == nil {
		t.Fatal("zero inventory permissions treated as wildcard")
	}
}

func TestLegacyCompatApprovalMustEndWithNewStageRecord(t *testing.T) {
	f := newCompatFixture(t)
	p := filepath.Join(f.repo, testLedgerPath)
	ledger, _ := os.ReadFile(p)
	first := bytes.Split(ledger, []byte{'\n'})[0]
	testWrite(t, p, append(ledger, append(first, '\n')...))
	testGit(t, f.repo, "add", testLedgerPath)
	testGit(t, f.repo, "commit", "-qm", "prelive only")
	f.approval = testGit(t, f.repo, "rev-parse", "HEAD")
	if f.run(f.installArgs()...) == nil {
		t.Fatal("approval reused an earlier stage record")
	}
}

const testEvidencePath = "docs/PHASE0-GO-NO-GO.md"
const testLedgerPath = "docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl"

var testPending = []byte("{\"schema\":\"codex-proxy/legacy-thinking-state/v1\",\"state\":\"pending\"}\n")

func testCanon(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		panic("encode")
	}
	return b.Bytes()
}

func TestLegacyCompatLockChild(t *testing.T) {
	path := os.Getenv("PHASE0_TEST_LOCK_DIR")
	if path == "" {
		return
	}
	d, err := lcOpenDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	f, err := lcLock(ctx, d)
	if f != nil {
		f.Close()
	}
	if os.Getenv("PHASE0_TEST_LOCK_EXPECT") == "blocked" {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("lock did not block: %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}
func TestLegacyCompatCrossProcessLock(t *testing.T) {
	f := newCompatFixture(t)
	gitDir := testGit(t, f.repo, "rev-parse", "--absolute-git-dir")
	d, err := lcOpenDir(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	lock, err := lcLock(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(expected string) {
		t.Helper()
		c := exec.Command(exe, "-test.run=^TestLegacyCompatLockChild$", "-test.count=1")
		c.Env = append(os.Environ(), "PHASE0_TEST_LOCK_DIR="+gitDir, "PHASE0_TEST_LOCK_EXPECT="+expected)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("child: %v %s", err, out)
		}
	}
	run("blocked")
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	run("acquired")
}
func TestLegacyCompatCLIFlagMatrix(t *testing.T) {
	for _, args := range [][]string{{"legacy-compat", "--verify", "--verify-preinstall", "--dest", lcCompat}, {"legacy-compat-install", "--stage", "x", "--stage", "y"}, {"legacy-compat-disable", "--dest", lcCompat}, {"legacy-compat-stage-discard", "--stage", "x", "--approval-commit", strings.Repeat("a", 40)}, {"legacy-compat-evidence-rollback-append", "--stage", "x", "--dest", lcEvidence, "--approval-commit", strings.Repeat("a", 40)}, {"legacy-compat", "--verify", "--dest", lcCompat, "positional"}} {
		if _, err := lcParse(args); err == nil {
			t.Fatalf("invalid flags accepted: %v", args)
		}
	}
}

func reprobeFixture(t *testing.T) *compatFixture {
	t.Helper()
	f := newCompatFixture(t)
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.repo, "add", testCompatPath)
	testGit(t, f.repo, "commit", "-qm", "prior epoch")
	oldTarget := append([]byte(nil), f.target...)
	oldFiles := f.files
	var fixture, record map[string]any
	for n, b := range oldFiles {
		if strings.HasPrefix(n, "fixture-") {
			json.Unmarshal(b, &fixture)
		}
		if strings.HasPrefix(n, "record-") {
			json.Unmarshal(b, &record)
		}
	}
	fixture["claude_code_build"] = "claude-cli/2.2.0"
	fb := testCanon(fixture)
	record["claude_code_build"] = "claude-cli/2.2.0"
	record["probe_fixture_sha256"] = testSHA(fb)
	rb := testCanon(record)
	f.target = testCanon(map[string]any{"fixture": "fixture-" + testSHA(fb) + ".json", "record": "record-" + testSHA(rb) + ".json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1"})
	entries := []map[string]any{}
	for n, b := range oldFiles {
		if n != "state.json" && !strings.HasPrefix(n, "fixture-") && !strings.HasPrefix(n, "record-") {
			continue
		}
		entries = append(entries, map[string]any{"kind": "regular", "mode": 384, "path_segments_b64": []string{base64.RawURLEncoding.EncodeToString([]byte(n))}, "sha256": testSHA(b), "size": len(b)})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i]["path_segments_b64"].([]string)[0] < entries[j]["path_segments_b64"].([]string)[0]
	})
	f.inventory = testCanon(map[string]any{"entries": entries, "schema": "codex-proxy/phase0-prior-inventory/v1"})
	var m map[string]any
	json.Unmarshal(f.manifest, &m)
	m["operation"] = "reprobe"
	m["stage_id"] = strings.Repeat("d", 32)
	m["fixture_sha256"] = testSHA(fb)
	m["record_sha256"] = testSHA(rb)
	m["state_sha256"] = testSHA(f.target)
	m["prior_inventory_sha256"] = testSHA(f.inventory)
	f.manifest = testCanon(m)
	names, _ := os.ReadDir(f.stage)
	for _, n := range names {
		if err := os.Remove(filepath.Join(f.stage, n.Name())); err != nil {
			t.Fatal(err)
		}
	}
	f.files = map[string][]byte{"stage.json": f.manifest, "prior-inventory.json": f.inventory, "state.json": f.target, "fixture-" + testSHA(fb) + ".json": fb, "record-" + testSHA(rb) + ".json": rb}
	for n, b := range f.files {
		testWrite(t, filepath.Join(f.stage, n), b)
	}
	ledger, _ := os.ReadFile(filepath.Join(f.repo, testLedgerPath))
	var priorApproval map[string]any
	lines := bytes.Split(bytes.TrimSpace(ledger), []byte{'\n'})
	json.Unmarshal(lines[len(lines)-1], &priorApproval)
	for k, v := range m {
		if k != "operation" && k != "schema" {
			priorApproval[k] = v
		}
	}
	priorApproval["stage_manifest_sha256"] = testSHA(f.manifest)
	testWrite(t, filepath.Join(f.repo, testLedgerPath), append(ledger, testCanon(priorApproval)...))
	testGit(t, f.repo, "add", testLedgerPath)
	testGit(t, f.repo, "commit", "-qm", "approve reprobe")
	f.approval = testGit(t, f.repo, "rev-parse", "HEAD")
	f.files["test-prior-state"] = oldTarget
	return f
}
func reprobeArgs(f *compatFixture) []string {
	return []string{"legacy-compat-reprobe", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval, "--expect-state-sha256", testSHA(f.files["test-prior-state"])}
}
func TestLegacyCompatReprobe(t *testing.T) {
	f := reprobeFixture(t)
	if err := f.run(reprobeArgs(f)...); err != nil {
		t.Fatal(err)
	}
	assertState(t, f, f.target)
	names, _ := os.ReadDir(filepath.Join(f.repo, testCompatPath))
	if len(names) != 3 {
		t.Fatal("stale prior pair")
	}
	if err := f.run(reprobeArgs(f)...); err != nil {
		t.Fatal(err)
	}
	if err := f.run("legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval); err != nil {
		t.Fatal(err)
	}
	assertState(t, f, f.files["test-prior-state"])
}
func TestLegacyCompatTransitionTable(t *testing.T) {
	for _, operation := range []string{"install", "reprobe", "disable"} {
		for _, at := range []time.Time{lcCutoff.Add(-time.Nanosecond), lcCutoff, lcCutoff.Add(time.Nanosecond)} {
			t.Run(operation+at.String(), func(t *testing.T) {
				var f *compatFixture
				var args []string
				if operation == "reprobe" {
					f = reprobeFixture(t)
					args = reprobeArgs(f)
				} else {
					f = newCompatFixture(t)
					args = f.installArgs()
					if operation == "disable" {
						args = []string{"legacy-compat-disable", "--dest", filepath.Join(f.repo, testCompatPath), "--expect-state-sha256", testSHA(testPending)}
					}
				}
				f.engine.now = func() time.Time { return at }
				err := f.run(args...)
				want := at.Before(lcCutoff)
				if operation == "disable" {
					want = !want
				}
				if (err == nil) != want {
					t.Fatalf("transition acceptance=%v want=%v: %v", err == nil, want, err)
				}
			})
		}
	}
}
func TestLegacyCompatFinalizeFaultRecovery(t *testing.T) {
	for failAt := 1; failAt <= 16; failAt++ {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			f := newCompatFixture(t)
			if err := f.run(f.installArgs()...); err != nil {
				t.Fatal(err)
			}
			if err := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); err != nil {
				t.Fatal(err)
			}
			testGit(t, f.repo, "add", ".")
			testGit(t, f.repo, "commit", "-qm", "evidence")
			commit := testGit(t, f.repo, "rev-parse", "HEAD")
			args := []string{"legacy-compat-stage-finalize", "--stage", f.stage, "--installed-state-sha256", testSHA(f.target), "--approval-commit", f.approval, "--evidence-commit", commit}
			n := 0
			f.engine.fault = func(p string) error {
				if p == "before-unlink" || p == "after-unlink" {
					n++
					if n == failAt {
						return fmt.Errorf("fault")
					}
				}
				return nil
			}
			if err := f.run(args...); err == nil {
				t.Fatal("fault not hit")
			}
			f.engine.fault = nil
			if err := f.run(args...); err != nil {
				t.Fatalf("finalize recovery: %v", err)
			}
			if err := f.run(args...); err != nil {
				t.Fatalf("finalize idempotency: %v", err)
			}
		})
	}
}
func TestLegacyCompatStageIdentity(t *testing.T) {
	for _, kind := range []string{"relative", "alias", "mode", "unknown", "hardlink", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			f := newCompatFixture(t)
			stage := f.stage
			switch kind {
			case "relative":
				stage = filepath.Base(stage)
			case "alias":
				stage = strings.TrimPrefix(stage, "/private")
			case "mode":
				os.Chmod(stage, 0755)
			case "unknown":
				testWrite(t, filepath.Join(stage, "unknown"), []byte("x"))
			case "hardlink":
				os.Link(filepath.Join(stage, "stage.json"), filepath.Join(f.repo, "linked"))
			case "symlink":
				os.Remove(filepath.Join(stage, "record-"+strings.Repeat("0", 64)+".json"))
				os.Symlink(filepath.Join(f.repo, "outside"), filepath.Join(stage, "unknown"))
			case "directory":
				os.Mkdir(filepath.Join(stage, "unknown"), 0700)
			}
			if f.run("legacy-compat", "--verify", "--stage", stage) == nil {
				t.Fatal("bad stage accepted")
			}
		})
	}
}

func TestLegacyCompatControlHardlinkRejected(t *testing.T) {
	f := newCompatFixture(t)
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(f.stage, "install-started.json"), filepath.Join(f.repo, "extra-link")); err != nil {
		t.Fatal(err)
	}
	if f.run("legacy-compat", "--verify", "--stage", f.stage) == nil {
		t.Fatal("hardlinked control accepted")
	}
}
func TestLegacyCompatRecoveryRerunSubstitution(t *testing.T) {
	f := newCompatFixture(t)
	hit := false
	f.engine.fault = func(p string) error {
		if p == "after-manifest-rename" && !hit {
			hit = true
			return fmt.Errorf("crash")
		}
		return nil
	}
	if f.run(f.installArgs()...) == nil || !hit {
		t.Fatal("missing injected failure")
	}
	f.engine.fault = nil
	testWrite(t, filepath.Join(f.stage, "stage.json"), bytes.ReplaceAll(f.manifest, []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("c", 32))))
	if f.run(f.installArgs()...) == nil {
		t.Fatal("recovery substituted stage accepted")
	}
	assertState(t, f, f.target)
}
func TestLegacyCompatRollbackModesAndFaultRecovery(t *testing.T) {
	for _, point := range []string{"before-write", "after-write", "before-file-fsync", "after-file-fsync", "before-link", "after-link", "before-temp-unlink", "after-temp-unlink", "before-manifest-rename", "after-manifest-rename", "before-unlink", "after-unlink", "before-directory-fsync", "after-directory-fsync"} {
		t.Run(point, func(t *testing.T) {
			f := reprobeFixture(t)
			if err := f.run(reprobeArgs(f)...); err != nil {
				t.Fatal(err)
			}
			hit := false
			f.engine.fault = func(p string) error {
				if p == point && !hit {
					hit = true
					return fmt.Errorf("fault")
				}
				return nil
			}
			args := []string{"legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval}
			if err := f.run(args...); err == nil || !hit {
				t.Fatalf("fault not hit %v %v", hit, err)
			}
			f.engine.fault = nil
			if err := f.run(args...); err != nil {
				t.Fatalf("rollback recovery: %v", err)
			}
			assertState(t, f, f.files["test-prior-state"])
			if err := f.run(args...); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestLegacyCompatDestinationPublicationFaults(t *testing.T) {
	for _, operation := range []string{"install", "reprobe", "disable"} {
		for _, point := range []string{"before-write", "after-write", "before-file-fsync", "after-file-fsync", "before-link", "after-link", "before-temp-unlink", "after-temp-unlink", "before-manifest-rename", "after-manifest-rename", "before-unlink", "after-unlink", "before-directory-fsync", "after-directory-fsync"} {
			if operation == "disable" && (strings.Contains(point, "link") && !strings.Contains(point, "unlink")) {
				continue
			}
			if operation == "install" && (point == "before-unlink" || point == "after-unlink") {
				continue
			}
			if operation == "disable" && strings.Contains(point, "temp-unlink") {
				continue
			}
			t.Run(operation+point, func(t *testing.T) {
				var f *compatFixture
				var args []string
				if operation == "reprobe" {
					f = reprobeFixture(t)
					args = reprobeArgs(f)
				} else if operation == "disable" {
					f = newCompatFixture(t)
					if err := f.run(f.installArgs()...); err != nil {
						t.Fatal(err)
					}
					testGit(t, f.repo, "add", testCompatPath)
					testGit(t, f.repo, "commit", "-qm", "epoch installed")
					f.engine.now = func() time.Time { return lcCutoff }
					args = []string{"legacy-compat-disable", "--dest", filepath.Join(f.repo, testCompatPath), "--expect-state-sha256", testSHA(f.target)}
				} else {
					f = newCompatFixture(t)
					args = f.installArgs()
				}
				hit := false
				f.engine.fault = func(p string) error {
					if hit || p != point {
						return nil
					}
					if operation != "disable" {
						if _, err := os.Lstat(filepath.Join(f.stage, "install-started.json")); err != nil {
							return nil
						}
						if _, err := os.Lstat(filepath.Join(f.stage, lcTemp("install-started.json"))); err == nil {
							return nil
						}
					}
					hit = true
					return fmt.Errorf("fault")
				}
				if err := f.run(args...); err == nil || !hit {
					t.Fatalf("fault not hit %v %v", hit, err)
				}
				f.engine.fault = nil
				if err := f.run(args...); err != nil {
					t.Fatalf("recovery: %v", err)
				}
				want := f.target
				if operation == "disable" {
					want = lcDisabled
				}
				assertState(t, f, want)
			})
		}
	}
}
func testSHA(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func testWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func testGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false"}, args...)...)
	c.Dir = repo
	b, e := c.CombinedOutput()
	if e != nil {
		t.Fatalf("git %v: %s %v", args, b, e)
	}
	return strings.TrimSpace(string(b))
}

type compatFixture struct {
	repo, stage, approval       string
	target, manifest, inventory []byte
	files                       map[string][]byte
	engine                      *legacyCompatEngine
}

func newCompatFixture(t *testing.T) *compatFixture {
	t.Helper()
	repo, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	f := &compatFixture{repo: repo}
	f.engine = &legacyCompatEngine{repo: repo, now: func() time.Time { return time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC) }}
	// The contract fixes physical Darwin /private/tmp. Tests create only their
	// own six-character directories there, and never relax the production rule.
	raw, e := os.MkdirTemp("/private/tmp", "codex-proxy-phase0-test-")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Remove(raw); e != nil {
		t.Fatal(e)
	}
	suffix := fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
	f.stage = filepath.Join("/private/tmp", "codex-proxy-phase0."+suffix)
	if e = os.Mkdir(f.stage, 0700); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(f.stage) })
	testWrite(t, filepath.Join(repo, testCompatPath, "state.json"), testPending)
	testWrite(t, filepath.Join(repo, testEvidencePath), []byte("# Evidence\n"))
	testGit(t, repo, "init", "-q")
	testGit(t, repo, "add", ".")
	testGit(t, repo, "commit", "-qm", "baseline")
	task3 := testGit(t, repo, "rev-parse", "HEAD")
	fixture := testCanon(map[string]any{"claude_code_build": "claude-cli/2.1.0", "native_model_ids": []string{"model-a"}, "native_redacted_thinking_observed": false, "native_thinking_all_signed": true, "native_thinking_legacy_hex_observed": false, "native_unsigned_thinking_observed": false, "pro_codex_thinking_signed": true, "schema": "codex-proxy/legacy-thinking-probe/v1"})
	record := testCanon(map[string]any{"claude_code_build": "claude-cli/2.1.0", "epoch": 1, "native_model_ids": []string{"model-a"}, "not_after": "2026-10-31T23:59:59Z", "probe_fixture_sha256": testSHA(fixture), "schema": "codex-proxy/legacy-thinking-compat/v1"})
	f.target = testCanon(map[string]any{"fixture": "fixture-" + testSHA(fixture) + ".json", "record": "record-" + testSHA(record) + ".json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1"})
	f.inventory = testCanon(map[string]any{"entries": []any{map[string]any{"kind": "regular", "mode": 384, "path_segments_b64": []string{base64.RawURLEncoding.EncodeToString([]byte("state.json"))}, "sha256": testSHA(testPending), "size": len(testPending)}}, "schema": "codex-proxy/phase0-prior-inventory/v1"})
	m := map[string]any{"evidence_prefix_length": len("# Evidence\n"), "evidence_prefix_sha256": testSHA([]byte("# Evidence\n")), "fixture_sha256": testSHA(fixture), "operation": "install", "prior_inventory_sha256": testSHA(f.inventory), "record_sha256": testSHA(record), "schema": "codex-proxy/phase0-stage/v1", "stage_id": strings.Repeat("a", 32), "state_sha256": testSHA(f.target)}
	f.manifest = testCanon(m)
	f.files = map[string][]byte{"stage.json": f.manifest, "prior-inventory.json": f.inventory, "state.json": f.target, "fixture-" + testSHA(fixture) + ".json": fixture, "record-" + testSHA(record) + ".json": record}
	for n, b := range f.files {
		testWrite(t, filepath.Join(f.stage, n), b)
	}
	pre := map[string]any{"kind": "protocol-security", "reviewer": "fixture-reviewer", "result": "approved", "rubric_sha256": strings.Repeat("b", 64), "schema": "codex-proxy/phase0-approval/v1", "task3_commit": task3}
	approval := map[string]any{}
	for k, v := range m {
		if k != "operation" {
			approval[k] = v
		}
	}
	approval["schema"] = "codex-proxy/phase0-approval/v1"
	approval["stage_manifest_sha256"] = testSHA(f.manifest)
	approval["kind"] = "stage"
	approval["reviewer"] = "fixture-reviewer"
	approval["result"] = "approved"
	approval["rubric_sha256"] = strings.Repeat("b", 64)
	approval["task3_commit"] = task3
	testWrite(t, filepath.Join(repo, testLedgerPath), append(testCanon(pre), testCanon(approval)...))
	testGit(t, repo, "add", ".")
	testGit(t, repo, "commit", "-qm", "approve stage")
	f.approval = testGit(t, repo, "rev-parse", "HEAD")
	return f
}
func (f *compatFixture) installArgs() []string {
	return []string{"legacy-compat-install", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval, "--expect-state-sha256", testSHA(testPending)}
}
func (f *compatFixture) run(args ...string) error { return f.engine.run(context.Background(), args) }
func assertState(t *testing.T, f *compatFixture, want []byte) {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(f.repo, testCompatPath, "state.json"))
	if e != nil || !bytes.Equal(b, want) {
		t.Fatalf("state differs: %q %v", b, e)
	}
}
func TestLegacyCompatInstallPublishesManifestLast(t *testing.T) {
	f := newCompatFixture(t)
	s, err := lcLoadStage(context.Background(), f.stage)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err = f.engine.approval(context.Background(), f.approval, s); err != nil {
		s.dir.close()
		t.Fatalf("approval: %v", err)
	}
	d, err := lcOpenDir(filepath.Join(f.repo, testCompatPath))
	if err != nil {
		t.Fatal(err)
	}
	err = lcMatchInventory(d, s.inventory, s.target)
	d.close()
	s.dir.close()
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	if e := f.run(f.installArgs()...); e != nil {
		t.Fatalf("publication must succeed: %v", e)
	}
	assertState(t, f, f.target)
	if e := f.run(f.installArgs()...); e != nil {
		t.Fatalf("idempotent rerun: %v", e)
	}
	if e := f.run("legacy-compat", "--verify", "--dest", filepath.Join(f.repo, testCompatPath)); e != nil {
		t.Fatal(e)
	}
}
func TestLegacyCompatApprovalBinding(t *testing.T) {
	for _, kind := range []string{"wrong-commit", "modified-stage", "extra-entry", "wrong-expected", "dirty-dest", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newCompatFixture(t)
			args := f.installArgs()
			switch kind {
			case "wrong-commit":
				args[6] = strings.Repeat("0", 40)
			case "modified-stage":
				testWrite(t, filepath.Join(f.stage, "stage.json"), bytes.ReplaceAll(f.manifest, []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("c", 32))))
			case "extra-entry":
				testWrite(t, filepath.Join(f.stage, "unknown"), []byte("x"))
			case "wrong-expected":
				args[8] = strings.Repeat("0", 64)
			case "dirty-dest":
				testWrite(t, filepath.Join(f.repo, testCompatPath, "unknown"), []byte("x"))
			case "symlink":
				p := filepath.Join(f.stage, "state.json")
				os.Remove(p)
				os.Symlink(filepath.Join(f.repo, testCompatPath, "state.json"), p)
			case "hardlink":
				os.Link(filepath.Join(f.stage, "state.json"), filepath.Join(f.repo, "linked"))
			}
			if e := f.run(args...); e == nil {
				t.Fatal("unsafe install accepted")
			}
			assertState(t, f, testPending)
		})
	}
}
func TestLegacyCompatInstallRecoveryMatrix(t *testing.T) {
	for _, point := range []string{"before-write", "after-write", "before-file-fsync", "after-file-fsync", "before-link", "after-link", "before-temp-unlink", "after-temp-unlink", "before-manifest-rename", "after-manifest-rename", "before-directory-fsync", "after-directory-fsync"} {
		t.Run(point, func(t *testing.T) {
			f := newCompatFixture(t)
			hit := false
			f.engine.fault = func(p string) error {
				if !hit && p == point {
					hit = true
					return fmt.Errorf("injected %s", p)
				}
				return nil
			}
			if e := f.run(f.installArgs()...); e == nil || !hit {
				t.Fatalf("fault was not exercised: %v %v", hit, e)
			}
			b, _ := os.ReadFile(filepath.Join(f.repo, testCompatPath, "state.json"))
			if !bytes.Equal(b, testPending) && !bytes.Equal(b, f.target) {
				t.Fatal("torn state")
			}
			f.engine.fault = nil
			if e := f.run(f.installArgs()...); e != nil {
				t.Fatalf("recovery: %v", e)
			}
			assertState(t, f, f.target)
		})
	}
}
func TestLegacyCompatEvidenceAndRollback(t *testing.T) {
	f := newCompatFixture(t)
	if e := f.run(f.installArgs()...); e != nil {
		t.Fatal(e)
	}
	args := []string{"legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval}
	if e := f.run(args...); e != nil {
		t.Fatal(e)
	}
	first, _ := os.ReadFile(filepath.Join(f.repo, testEvidencePath))
	if !bytes.HasPrefix(first, []byte("# Evidence\n\n<!-- codex-proxy-phase0-evidence-v1 ")) || !bytes.Contains(first, []byte(`"approved":true`)) {
		t.Fatalf("wrong evidence %s", first)
	}
	if e := f.run(args...); e != nil {
		t.Fatal(e)
	}
	second, _ := os.ReadFile(filepath.Join(f.repo, testEvidencePath))
	if !bytes.Equal(first, second) {
		t.Fatal("duplicate evidence")
	}
	if e := f.run("legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath)); e != nil {
		t.Fatal(e)
	}
	second, _ = os.ReadFile(filepath.Join(f.repo, testEvidencePath))
	if string(second) != "# Evidence\n" {
		t.Fatal("prefix not restored")
	}
	if e := f.run("legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval); e != nil {
		t.Fatal(e)
	}
	assertState(t, f, testPending)
	if e := f.run("legacy-compat", "--verify-preinstall", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath)); e != nil {
		t.Fatal(e)
	}
	if e := f.run("legacy-compat-stage-discard", "--stage", f.stage); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Lstat(f.stage); !os.IsNotExist(e) {
		t.Fatal("stage remains")
	}
}
func TestLegacyCompatFinalizeCommitTree(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprint(extra), func(t *testing.T) {
			f := newCompatFixture(t)
			if e := f.run(f.installArgs()...); e != nil {
				t.Fatal(e)
			}
			if e := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); e != nil {
				t.Fatal(e)
			}
			if extra {
				testWrite(t, filepath.Join(f.repo, "unexpected"), []byte("x"))
			}
			testGit(t, f.repo, "add", ".")
			testGit(t, f.repo, "commit", "-qm", "evidence")
			commit := testGit(t, f.repo, "rev-parse", "HEAD")
			e := f.run("legacy-compat-stage-finalize", "--stage", f.stage, "--installed-state-sha256", testSHA(f.target), "--approval-commit", f.approval, "--evidence-commit", commit)
			if extra && e == nil {
				t.Fatal("extra path commit accepted")
			}
			if !extra && e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestLegacyCompatApprovalTOCTOU(t *testing.T) {
	for _, kind := range []string{"stage-file", "stage-dir", "destination-file", "ledger", "ledger-inode", "lock-inode", "extra-control"} {
		t.Run(kind, func(t *testing.T) {
			f := newCompatFixture(t)
			hit := false
			f.engine.fault = func(p string) error {
				if hit || p != "before-write" {
					return nil
				}
				hit = true
				switch kind {
				case "extra-control":
					testWrite(t, filepath.Join(f.stage, "evidence-append.json"), []byte("{}\n"))
				case "stage-file":
					path := filepath.Join(f.stage, "state.json")
					os.Rename(path, path+".old")
					testWrite(t, path, f.target)
				case "stage-dir":
					old := f.stage + ".old"
					if e := os.Rename(f.stage, old); e != nil {
						t.Fatal(e)
					}
					t.Cleanup(func() { os.RemoveAll(old) })
					os.Mkdir(f.stage, 0700)
					for n, b := range f.files {
						testWrite(t, filepath.Join(f.stage, n), b)
					}
				case "destination-file":
					path := filepath.Join(f.repo, testCompatPath, "state.json")
					os.Rename(path, path+".old")
					testWrite(t, path, testPending)
				case "ledger":
					path := filepath.Join(f.repo, testLedgerPath)
					b, _ := os.ReadFile(path)
					testWrite(t, path, append(b, '\n'))
				case "ledger-inode":
					path := filepath.Join(f.repo, testLedgerPath)
					b, _ := os.ReadFile(path)
					os.Rename(path, path+".old")
					testWrite(t, path, b)
				case "lock-inode":
					path := filepath.Join(f.repo, ".git", "codex-proxy-phase0.lock")
					os.Rename(path, path+".old")
					testWrite(t, path, nil)
				}
				return nil
			}
			if e := f.run(f.installArgs()...); e == nil {
				t.Fatal("replacement accepted")
			}
			if !hit {
				t.Fatal("hook not reached")
			}
			assertState(t, f, testPending)
		})
	}
}

func TestLegacyCompatUnexpectedDestinationTemporary(t *testing.T) {
	f := newCompatFixture(t)
	testWrite(t, filepath.Join(f.repo, testCompatPath, ".phase0-install-started.json.tmp"), []byte("partial"))
	if f.run(f.installArgs()...) == nil {
		t.Fatal("stage-control temporary accepted in destination")
	}
	assertState(t, f, testPending)
}

func TestLegacyCompatRollbackRestoresOriginalMode(t *testing.T) {
	f := newCompatFixture(t)
	if err := os.Chmod(filepath.Join(f.repo, testCompatPath, "state.json"), 0644); err != nil {
		t.Fatal(err)
	}
	f.inventory = bytes.ReplaceAll(f.inventory, []byte(`"mode":384`), []byte(`"mode":420`))
	testWrite(t, filepath.Join(f.stage, "prior-inventory.json"), f.inventory)
	var m map[string]any
	json.Unmarshal(f.manifest, &m)
	m["prior_inventory_sha256"] = testSHA(f.inventory)
	f.manifest = testCanon(m)
	testWrite(t, filepath.Join(f.stage, "stage.json"), f.manifest)
	ledger, _ := os.ReadFile(filepath.Join(f.repo, testLedgerPath))
	lines := bytes.Split(bytes.TrimSpace(ledger), []byte{'\n'})
	var a map[string]any
	json.Unmarshal(lines[len(lines)-1], &a)
	a["prior_inventory_sha256"] = testSHA(f.inventory)
	a["stage_manifest_sha256"] = testSHA(f.manifest)
	testWrite(t, filepath.Join(f.repo, testLedgerPath), append(ledger, testCanon(a)...))
	testGit(t, f.repo, "add", testLedgerPath)
	testGit(t, f.repo, "commit", "-qm", "approve prior mode")
	f.approval = testGit(t, f.repo, "rev-parse", "HEAD")
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	if err := f.run("legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(f.repo, testCompatPath, "state.json"))
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("prior mode not restored: %v", err)
	}
}

func TestLegacyCompatFinalizeRejectsCommitModeDrift(t *testing.T) {
	f := newCompatFixture(t)
	if err := f.run(f.installArgs()...); err != nil {
		t.Fatal(err)
	}
	if err := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); err != nil {
		t.Fatal(err)
	}
	testGit(t, f.repo, "add", ".")
	testGit(t, f.repo, "update-index", "--chmod=+x", testCompatPath+"/state.json")
	testGit(t, f.repo, "commit", "-qm", "evidence wrong mode")
	commit := testGit(t, f.repo, "rev-parse", "HEAD")
	if f.run("legacy-compat-stage-finalize", "--stage", f.stage, "--installed-state-sha256", testSHA(f.target), "--approval-commit", f.approval, "--evidence-commit", commit) == nil {
		t.Fatal("unapproved executable mode accepted")
	}
}
func TestLegacyCompatApprovalUnrelatedCommit(t *testing.T) {
	f := newCompatFixture(t)
	testWrite(t, filepath.Join(f.repo, "unrelated"), []byte("x"))
	testGit(t, f.repo, "add", ".")
	testGit(t, f.repo, "commit", "-qm", "unrelated")
	f.approval = testGit(t, f.repo, "rev-parse", "HEAD")
	if e := f.run(f.installArgs()...); e == nil {
		t.Fatal("unrelated approval commit accepted")
	}
}
func TestLegacyCompatDisable(t *testing.T) {
	for _, at := range []time.Time{lcCutoff.Add(-time.Nanosecond), lcCutoff, lcCutoff.Add(time.Nanosecond)} {
		t.Run(at.String(), func(t *testing.T) {
			f := newCompatFixture(t)
			f.engine.now = func() time.Time { return at }
			args := []string{"legacy-compat-disable", "--dest", filepath.Join(f.repo, testCompatPath), "--expect-state-sha256", testSHA(testPending)}
			err := f.run(args...)
			if at.Before(lcCutoff) {
				if err == nil {
					t.Fatal("early disable accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertState(t, f, []byte("{\"schema\":\"codex-proxy/legacy-thinking-state/v1\",\"state\":\"legacy_disabled\"}\n"))
			if err = f.run(args...); err != nil {
				t.Fatal(err)
			}
			f.engine.now = func() time.Time { return lcCutoff.Add(-time.Hour) }
			if f.run(f.installArgs()...) == nil {
				t.Fatal("disabled was not terminal")
			}
		})
	}
}
func TestLegacyCompatEvidenceFaultRecovery(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		for _, point := range []string{"before-write", "after-write", "before-file-fsync", "after-file-fsync", "before-manifest-rename", "after-manifest-rename", "before-directory-fsync", "after-directory-fsync"} {
			t.Run(fmt.Sprint(rollback)+point, func(t *testing.T) {
				f := newCompatFixture(t)
				if err := f.run(f.installArgs()...); err != nil {
					t.Fatal(err)
				}
				args := []string{"legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval}
				if rollback {
					if err := f.run(args...); err != nil {
						t.Fatal(err)
					}
					args = []string{"legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath)}
				}
				hit := false
				f.engine.fault = func(p string) error {
					if p == point && !hit {
						hit = true
						return fmt.Errorf("fault")
					}
					return nil
				}
				if err := f.run(args...); err == nil || !hit {
					t.Fatalf("fault not hit %v %v", hit, err)
				}
				b, _ := os.ReadFile(filepath.Join(f.repo, testEvidencePath))
				if string(b) != "# Evidence\n" && (!bytes.HasPrefix(b, []byte("# Evidence\n\n<!-- codex-proxy-phase0-evidence-v1 ")) || !bytes.HasSuffix(b, []byte(" -->\n"))) {
					t.Fatal("partial record visible")
				}
				f.engine.fault = nil
				if err := f.run(args...); err != nil {
					t.Fatal(err)
				}
				if rollback {
					b, _ = os.ReadFile(filepath.Join(f.repo, testEvidencePath))
					if string(b) != "# Evidence\n" {
						t.Fatal("prefix differs")
					}
				}
			})
		}
	}
}
func TestLegacyCompatDiscardFaultRecovery(t *testing.T) {
	for failAt := 1; failAt <= 10; failAt++ {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			f := newCompatFixture(t)
			n := 0
			f.engine.fault = func(p string) error {
				if p == "before-unlink" || p == "after-unlink" {
					n++
					if n == failAt {
						return fmt.Errorf("fault")
					}
				}
				return nil
			}
			if err := f.run("legacy-compat-stage-discard", "--stage", f.stage); err == nil {
				t.Fatal("fault not hit")
			}
			f.engine.fault = nil
			if err := f.run("legacy-compat-stage-discard", "--stage", f.stage); err != nil {
				t.Fatalf("discard recovery: %v", err)
			}
			if err := f.run("legacy-compat-stage-discard", "--stage", f.stage); err != nil {
				t.Fatalf("discard idempotency: %v", err)
			}
		})
	}
}
func TestLegacyCompatEvidenceCommittedRollbackForbidden(t *testing.T) {
	f := newCompatFixture(t)
	if e := f.run(f.installArgs()...); e != nil {
		t.Fatal(e)
	}
	if e := f.run("legacy-compat-evidence-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath), "--approval-commit", f.approval); e != nil {
		t.Fatal(e)
	}
	testGit(t, f.repo, "add", ".")
	testGit(t, f.repo, "commit", "-qm", "evidence")
	for _, args := range [][]string{{"legacy-compat-evidence-rollback-append", "--stage", f.stage, "--dest", filepath.Join(f.repo, testEvidencePath)}, {"legacy-compat-install-rollback", "--stage", f.stage, "--dest", filepath.Join(f.repo, testCompatPath), "--approval-commit", f.approval}, {"legacy-compat-stage-discard", "--stage", f.stage}} {
		if f.run(args...) == nil {
			t.Fatal("postcommit rollback/discard accepted")
		}
	}
}
