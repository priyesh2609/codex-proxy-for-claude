package security

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type scannerLifecycleFixture struct {
	repo, stage, scanner, binary, journal, tombstone string
}

func newScannerLifecycleFixture(t *testing.T, bind bool) scannerLifecycleFixture {
	t.Helper()
	var nonce [3]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(nonce[:])
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := scannerLifecycleFixture{
		repo: repo, stage: "/private/tmp/codex-proxy-phase0." + suffix,
		scanner:   "/private/tmp/codex-proxy-phase0-scanner." + suffix,
		journal:   "/private/tmp/codex-proxy-phase0-lifecycle." + suffix,
		tombstone: "/private/tmp/codex-proxy-phase0-scanner-tombstone." + suffix,
	}
	f.binary = filepath.Join(f.scanner, "secret-scan")
	for _, path := range []string{f.stage, f.scanner, f.journal, f.journal + ".pending", f.tombstone} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("dirty lifecycle fixture path: %s", path)
		}
	}
	t.Cleanup(func() {
		for _, path := range []string{f.stage, f.scanner, f.journal, f.journal + ".pending", f.tombstone} {
			_ = os.RemoveAll(path)
		}
	})
	if err := PrepareScannerLifecycle(f.repo, f.stage, f.binary); err != nil {
		t.Fatalf("prepare lifecycle: %v", err)
	}
	if !bind {
		return f
	}
	if os.Mkdir(f.stage, 0700) != nil || os.Mkdir(f.scanner, 0700) != nil || os.WriteFile(f.binary, []byte("public scanner fixture"), 0700) != nil {
		t.Fatal("publish scanner fixture")
	}
	if err := BindScanner(f.repo, f.stage, f.binary); err != nil {
		t.Fatalf("bind scanner: %v", err)
	}
	return f
}

func TestScannerLifecycleClosedStateMachine(t *testing.T) {
	f := newScannerLifecycleFixture(t, false)
	if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerPreparing {
		t.Fatalf("preparing state=%q err=%v", state, err)
	}
	if os.Mkdir(f.stage, 0700) != nil || os.Mkdir(f.scanner, 0700) != nil || os.WriteFile(f.binary, []byte("public scanner fixture"), 0700) != nil {
		t.Fatal("publish scanner fixture")
	}
	if err := BindScanner(f.repo, f.stage, f.binary); err != nil {
		t.Fatal(err)
	}
	if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerBound {
		t.Fatalf("bound state=%q err=%v", state, err)
	}
	if MarkScannerStageRemoved(f.repo, f.stage, f.binary) == nil {
		t.Fatal("skipped scan_passed transition")
	}
	if err := MarkScannerScanPassed(f.repo, f.stage, f.binary); err != nil {
		t.Fatal(err)
	}
	if err := MarkScannerStageRemoved(f.repo, f.stage, f.binary); err == nil {
		t.Fatal("present stage marked removed")
	}
	if err := os.Remove(f.stage); err != nil {
		t.Fatal(err)
	}
	if err := MarkScannerStageRemoved(f.repo, f.stage, f.binary); err != nil {
		t.Fatal(err)
	}
	if err := TombstoneScanner(f.repo, f.stage, f.binary); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.scanner); !os.IsNotExist(err) {
		t.Fatal("scanner directory survived tombstone rename")
	}
	if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerTombstoned {
		t.Fatalf("tombstoned state=%q err=%v", state, err)
	}
	if err := FinalizeScannerLifecycle(f.repo, f.stage, f.binary); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.tombstone, f.journal} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("final lifecycle artifact survived: %s", path)
		}
	}
	if _, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err == nil {
		t.Fatal("absent journal treated as a lifecycle state")
	}
}

func TestScannerLifecycleRejectsCorruptSubstitutedAndExtraArtifacts(t *testing.T) {
	for _, shape := range []string{"journal-mode", "journal-hardlink", "journal-copy", "journal-corrupt", "journal-extra-field", "stage-substitute", "binary-substitute", "scanner-extra"} {
		t.Run(shape, func(t *testing.T) {
			f := newScannerLifecycleFixture(t, true)
			switch shape {
			case "journal-mode":
				_ = os.Chmod(f.journal, 0644)
			case "journal-hardlink":
				_ = os.Link(f.journal, f.journal+".link")
				t.Cleanup(func() { _ = os.Remove(f.journal + ".link") })
			case "journal-copy":
				b, _ := os.ReadFile(f.journal)
				_ = os.Rename(f.journal, f.journal+".old")
				_ = os.WriteFile(f.journal, b, 0600)
				t.Cleanup(func() { _ = os.Remove(f.journal + ".old") })
			case "journal-corrupt":
				_ = os.WriteFile(f.journal, []byte("{\n"), 0600)
			case "journal-extra-field":
				b, _ := os.ReadFile(f.journal)
				b = bytes.Replace(b, []byte("{\""), []byte("{\"extra\":true,\""), 1)
				_ = os.WriteFile(f.journal, b, 0600)
			case "stage-substitute":
				_ = os.Rename(f.stage, f.stage+".old")
				_ = os.Mkdir(f.stage, 0700)
				t.Cleanup(func() { _ = os.RemoveAll(f.stage + ".old") })
			case "binary-substitute":
				_ = os.Rename(f.binary, f.binary+".old")
				_ = os.WriteFile(f.binary, []byte("public scanner fixture"), 0700)
			case "scanner-extra":
				_ = os.WriteFile(filepath.Join(f.scanner, "extra"), nil, 0600)
			}
			if _, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err == nil {
				t.Fatal("invalid lifecycle artifact accepted")
			}
		})
	}
}

func TestScannerBindingReconcilesOnlyExactCrashShapes(t *testing.T) {
	for _, shape := range []string{"pending-only", "binding-only", "equivalent-both", "different-both"} {
		t.Run(shape, func(t *testing.T) {
			f := newScannerLifecycleFixture(t, false)
			if os.Mkdir(f.stage, 0700) != nil || os.Mkdir(f.scanner, 0700) != nil || os.WriteFile(f.binary, []byte("public scanner fixture"), 0700) != nil {
				t.Fatal("publish scanner fixture")
			}
			point := "before-binding-rename"
			if shape == "binding-only" {
				point = "after-binding-rename"
			}
			if err := bindScanner(f.repo, f.stage, f.binary, func(at string) error {
				if at == point {
					return ErrScanIO
				}
				return nil
			}); err == nil {
				t.Fatal("fault did not interrupt binding")
			}
			pending, binding := filepath.Join(f.scanner, ".binding.pending"), filepath.Join(f.scanner, "binding.json")
			if shape == "equivalent-both" || shape == "different-both" {
				if shape == "binding-only" {
					t.Fatal("unreachable fixture")
				}
				if err := os.Link(pending, binding); err != nil {
					t.Fatal(err)
				}
				if shape == "different-both" {
					_ = os.Remove(binding)
					_ = os.WriteFile(binding, []byte("{}\n"), 0600)
				}
			}
			err := BindScanner(f.repo, f.stage, f.binary)
			if shape == "different-both" {
				if err == nil {
					t.Fatal("different pending/bound crash shape accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("exact crash reconciliation: %v", err)
			}
			if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerBound {
				t.Fatal("reconciled binding did not promote lifecycle")
			}
		})
	}
}

func TestScannerLifecycleFaultBoundariesAreReplayable(t *testing.T) {
	points := []string{"before-journal-write", "before-journal-file-fsync", "before-journal-rename", "after-journal-rename", "before-journal-parent-fsync"}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			f := newScannerLifecycleFixture(t, true)
			if err := markScannerScanPassed(f.repo, f.stage, f.binary, func(at string) error {
				if at == point {
					return ErrScanIO
				}
				return nil
			}); err == nil {
				t.Fatal("journal boundary fault was ignored")
			}
			if err := MarkScannerScanPassed(f.repo, f.stage, f.binary); err != nil {
				t.Fatalf("journal transition was not replayable: %v", err)
			}
		})
	}
}

// advanceScannerLifecycleTo drives an already-bound fixture forward to the
// given state, performing the real stage removal itself where required.
func advanceScannerLifecycleTo(t *testing.T, f scannerLifecycleFixture, target ScannerLifecycleState) {
	t.Helper()
	if target == ScannerBound {
		return
	}
	if err := MarkScannerScanPassed(f.repo, f.stage, f.binary); err != nil {
		t.Fatalf("advance to scan_passed: %v", err)
	}
	if target == ScannerScanPassed {
		return
	}
	if err := os.Remove(f.stage); err != nil {
		t.Fatalf("remove stage: %v", err)
	}
	if err := MarkScannerStageRemoved(f.repo, f.stage, f.binary); err != nil {
		t.Fatalf("advance to stage_removed: %v", err)
	}
	if target == ScannerStageRemoved {
		return
	}
	if err := TombstoneScanner(f.repo, f.stage, f.binary); err != nil {
		t.Fatalf("advance to scanner_tombstoned: %v", err)
	}
}

func TestScannerLifecycleTombstoneFaultBoundariesAreReplayable(t *testing.T) {
	points := []string{"before-tombstone-rename", "after-tombstone-rename", "before-tombstone-parent-fsync"}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			f := newScannerLifecycleFixture(t, true)
			advanceScannerLifecycleTo(t, f, ScannerStageRemoved)
			if err := tombstoneScanner(f.repo, f.stage, f.binary, func(at string) error {
				if at == point {
					return ErrScanIO
				}
				return nil
			}); err == nil {
				t.Fatal("tombstone boundary fault was ignored")
			}
			if err := TombstoneScanner(f.repo, f.stage, f.binary); err != nil {
				t.Fatalf("tombstone transition was not replayable: %v", err)
			}
			if _, err := os.Lstat(f.scanner); !os.IsNotExist(err) {
				t.Fatal("scanner directory survived tombstone rename")
			}
			if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerTombstoned {
				t.Fatalf("tombstoned state=%q err=%v", state, err)
			}
		})
	}
}

func TestScannerLifecycleFinalizeFaultBoundariesAreReplayable(t *testing.T) {
	points := []string{
		"before-tombstone-unlink-binding",
		"before-tombstone-unlink-secret-scan",
		"before-tombstone-rmdir",
		"before-tombstone-rmdir-parent-fsync",
		"before-journal-unlink",
		"before-journal-unlink-parent-fsync",
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			f := newScannerLifecycleFixture(t, true)
			advanceScannerLifecycleTo(t, f, ScannerTombstoned)
			if err := finalizeScannerLifecycle(f.repo, f.stage, f.binary, func(at string) error {
				if at == point {
					return ErrScanIO
				}
				return nil
			}); err == nil {
				t.Fatal("finalize boundary fault was ignored")
			}
			if err := FinalizeScannerLifecycle(f.repo, f.stage, f.binary); err != nil {
				t.Fatalf("finalize was not replayable: %v", err)
			}
			for _, path := range []string{f.tombstone, f.journal} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("final lifecycle artifact survived: %s", path)
				}
			}
		})
	}
}

func TestAbandonScannerPreparationOnlyWhenGenuinelyClean(t *testing.T) {
	t.Run("succeeds while genuinely clean", func(t *testing.T) {
		f := newScannerLifecycleFixture(t, false)
		if err := AbandonScannerPreparation(f.repo, f.stage, f.binary); err != nil {
			t.Fatalf("clean abandonment rejected: %v", err)
		}
		if _, err := os.Lstat(f.journal); !os.IsNotExist(err) {
			t.Fatal("journal survived abandonment")
		}
	})
	t.Run("rejects once bound", func(t *testing.T) {
		f := newScannerLifecycleFixture(t, true)
		if err := AbandonScannerPreparation(f.repo, f.stage, f.binary); err == nil {
			t.Fatal("bound journal abandoned")
		} else if err != ErrScannerRecoveryRequired {
			t.Fatalf("expected recovery-required, got %v", err)
		}
		if state, err := ReadScannerLifecycle(f.repo, f.stage, f.binary); err != nil || state != ScannerBound {
			t.Fatal("journal was mutated by a rejected abandonment")
		}
	})
	t.Run("rejects when a stage already exists", func(t *testing.T) {
		f := newScannerLifecycleFixture(t, false)
		if os.Mkdir(f.stage, 0700) != nil {
			t.Fatal("stage fixture")
		}
		if err := AbandonScannerPreparation(f.repo, f.stage, f.binary); err != ErrScannerRecoveryRequired {
			t.Fatalf("expected recovery-required, got %v", err)
		}
		if _, err := os.Lstat(f.journal); err != nil {
			t.Fatal("journal was removed despite a present stage")
		}
	})
}

func TestSecretScanBindingIsPublishedAfterSync(t *testing.T) {
	source, err := os.ReadFile("scanner.go")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(source, []byte("func publishScannerBindingPending("))
	if start < 0 {
		t.Fatal("binding publisher unavailable")
	}
	end := bytes.Index(source[start:], []byte("\nfunc "))
	if end < 0 {
		t.Fatal("binding publisher body unbounded")
	}
	body := source[start : start+end]
	if bytes.Contains(body, []byte(`OpenFile("binding.json"`)) || !bytes.Contains(body, []byte(`Rename(".binding.pending", "binding.json")`)) {
		t.Fatal("binding is exposed before inode fsync and atomic rename publication")
	}
}

func TestSecretScanBytes(t *testing.T) {
	ctx := context.Background()
	if err := (Scanner{}).ScanBytes(ctx, []byte(`{"classification":"unchanged"}`)); err != nil {
		t.Fatalf("closed classification rejected: %v", err)
	}
	for _, secret := range []string{"cdx_" + strings.Repeat("A", 32), "sk-ant-" + strings.Repeat("q", 40), strings.Join([]string{"eyJhbGciOiJIUzI1NiJ9", "eyJzZWNyZXQiOiJjYW5hcnkifQ", "c2ln"}, ".")} {
		if (Scanner{}).ScanBytes(ctx, []byte(secret)) == nil {
			t.Fatal("secret pattern undetected")
		}
	}
}

func TestSecretScanKeyTokenBoundaries(t *testing.T) {
	for _, b := range []string{"cdx_h_" + strings.Repeat("a", 16) + "phase0isolatedprobe", "cdx_" + strings.Repeat("A", 33)} {
		if err := (Scanner{}).ScanBytes(context.Background(), []byte(b)); err != nil {
			t.Fatal("non-key substring classified as a client credential")
		}
	}
}

func TestSecretScanCredentialJSONClosedRedaction(t *testing.T) {
	for _, value := range []string{`{"nested":{"access_token":"[REDACTED]private"}}`, `{"tokens":{"refresh_token":"fixture-secret"}}`, `{"access_token":{"value":"fixture"}}`} {
		if (Scanner{}).ScanBytes(context.Background(), []byte(value)) != ErrSecretDetected {
			t.Fatal("credential JSON escaped scanner grammar")
		}
	}
	if err := (Scanner{}).ScanBytes(context.Background(), []byte(`{"access_token":"[REDACTED]","refresh_token":null}`)); err != nil {
		t.Fatal("exact redaction rejected")
	}
}

func TestSecretScanPhysicalRootsAndDetection(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "safe"), []byte("closed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}); err != nil {
		t.Fatalf("safe root rejected: %v", err)
	}
	if err = os.WriteFile(filepath.Join(root, "secret"), []byte("cdx_"+strings.Repeat("B", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}) == nil {
		t.Fatal("repository secret undetected")
	}
	if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: "."}) == nil {
		t.Fatal("relative root accepted")
	}
}

func TestSecretScanTraversalDepthBound(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := root
	for i := 0; i < 65; i++ {
		path = filepath.Join(path, "fixture")
		if os.Mkdir(path, 0700) != nil {
			t.Fatal("fixture mkdir")
		}
	}
	if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}) != ErrScanRejected {
		t.Fatal("unbounded directory traversal accepted")
	}
}

func TestSecretScanFrozenPublicFixtureSpans(t *testing.T) {
	for _, name := range []string{"internal/acceptance/controller_test.go", "internal/httpserver/handler_test.go", "internal/phase0/redact_test.go"} {
		t.Run(filepath.Base(filepath.Dir(name)), func(t *testing.T) {
			original, err := os.ReadFile(filepath.Join("../..", name))
			if err != nil {
				t.Fatal(err)
			}
			root, _ := filepath.EvalSymlinks(t.TempDir())
			path := filepath.Join(root, name)
			if os.MkdirAll(filepath.Dir(path), 0700) != nil || os.WriteFile(path, original, 0600) != nil {
				t.Fatal("fixture copy")
			}
			if err = (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}); err != nil {
				t.Fatalf("exact frozen public fixture rejected: %v", err)
			}
			masked := bytes.Clone(original)
			maskFrozenScannerFixture(name, masked)
			wantOffset, wantLength := 160, 36
			if strings.Contains(name, "httpserver") {
				wantOffset = 7757
			}
			if strings.Contains(name, "redact") {
				wantOffset, wantLength = 1781, 53
			}
			for i := range original {
				want := original[i]
				if i >= wantOffset && i < wantOffset+wantLength {
					want = 0
				}
				if masked[i] != want {
					t.Fatal("exception masked bytes outside the declared public span")
				}
			}
			emptyRepo, _ := filepath.EvalSymlinks(t.TempDir())
			if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: emptyRepo, Stage: root}) != ErrSecretDetected || (Scanner{}).Scan(context.Background(), ScanOptions{Repo: emptyRepo, Compat: root}) != ErrSecretDetected {
				t.Fatal("public source exception applied outside repository scope")
			}
			if os.WriteFile(filepath.Join(root, "elsewhere.go"), original, 0600) != nil {
				t.Fatal("fixture copy")
			}
			if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}) != ErrSecretDetected {
				t.Fatal("fixture exception escaped exact path")
			}
			os.Remove(filepath.Join(root, "elsewhere.go"))
			for _, extra := range [][]byte{[]byte(" "), []byte("cdx_" + strings.Repeat("Z", 32))} {
				changed := append(bytes.Clone(original), extra...)
				if os.WriteFile(path, changed, 0600) != nil {
					t.Fatal("fixture drift")
				}
				if (Scanner{}).Scan(context.Background(), ScanOptions{Repo: root}) != ErrSecretDetected {
					t.Fatal("fixture drift or new secret escaped scan")
				}
			}
		})
	}
}

func TestSecretScanScannerBindingIdentity(t *testing.T) {
	var nonce [3]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(nonce[:])
	stage := "/private/tmp/codex-proxy-phase0." + suffix
	var err error
	if err = os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stage) })
	scanner := "/private/tmp/codex-proxy-phase0-scanner." + suffix
	if err = os.Mkdir(scanner, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(scanner); os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + suffix) })
	binary := filepath.Join(scanner, "secret-scan")
	if err = os.WriteFile(binary, []byte("fixture executable"), 0700); err != nil {
		t.Fatal(err)
	}
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if err = PrepareScannerLifecycle(repo, stage, binary); err != nil {
		t.Fatalf("prepare lifecycle: %v", err)
	}
	if err = BindScanner(repo, stage, binary); err != nil {
		t.Fatalf("fresh scanner binding rejected: %v", err)
	}
	if err = ValidateScannerBinding(repo, stage, binary); err != nil {
		t.Fatal("bound scanner rejected")
	}
	if ValidateScannerBinding(repo, "/tmp/"+filepath.Base(stage), binary) == nil {
		t.Fatal("stage alias accepted")
	}
	if ValidateRemovedStageScannerBinding(repo, stage, binary) == nil {
		t.Fatal("present stage accepted as removed")
	}
	if os.Remove(stage) != nil {
		t.Fatal("empty stage removal")
	}
	if ValidateScannerBinding(repo, stage, binary) == nil || ValidateRemovedStageScannerBinding(repo, stage, binary) != nil {
		t.Fatal("removed-stage recovery binding unavailable")
	}
	if os.Mkdir(stage, 0700) != nil {
		t.Fatal("replacement stage")
	}
	if ValidateRemovedStageScannerBinding(repo, stage, binary) == nil {
		t.Fatal("replacement stage accepted as removed")
	}
	if err = os.Rename(stage, stage+"-old"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stage + "-old") })
	if err = os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if ValidateScannerBinding(repo, stage, binary) == nil {
		t.Fatal("substituted stage accepted")
	}
}

func TestSecretScanBindingRejectsCopiedInodeAndDirectory(t *testing.T) {
	for _, replaceDirectory := range []bool{false, true} {
		t.Run(fmt.Sprint(replaceDirectory), func(t *testing.T) {
			var nonce [3]byte
			rand.Read(nonce[:])
			suffix := hex.EncodeToString(nonce[:])
			stage := "/private/tmp/codex-proxy-phase0." + suffix
			dir := "/private/tmp/codex-proxy-phase0-scanner." + suffix
			if os.Mkdir(stage, 0700) != nil || os.Mkdir(dir, 0700) != nil {
				t.Fatal("binding fixture")
			}
			t.Cleanup(func() {
				os.RemoveAll(stage)
				os.RemoveAll(dir)
				os.RemoveAll(dir + "-old")
				os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + suffix)
			})
			binary := filepath.Join(dir, "secret-scan")
			if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
				t.Fatal("binary fixture")
			}
			repo, _ := filepath.EvalSymlinks(t.TempDir())
			if PrepareScannerLifecycle(repo, stage, binary) != nil {
				t.Fatal("prepare")
			}
			if BindScanner(repo, stage, binary) != nil {
				t.Fatal("bind")
			}
			if replaceDirectory {
				if os.Rename(dir, dir+"-old") != nil || os.Mkdir(dir, 0700) != nil {
					t.Fatal("replace directory")
				}
				for _, name := range []string{"binding.json", "secret-scan"} {
					if os.Rename(filepath.Join(dir+"-old", name), filepath.Join(dir, name)) != nil {
						t.Fatal("move held inode")
					}
				}
			} else {
				path := filepath.Join(dir, "binding.json")
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if os.Rename(path, path+"-old") != nil || os.WriteFile(path, content, 0600) != nil || os.Remove(path+"-old") != nil {
					t.Fatal("copy binding")
				}
			}
			if ValidateScannerBinding(repo, stage, binary) == nil {
				t.Fatal("copied inode or substituted directory accepted")
			}
		})
	}
}

func TestSecretScanPartialTeardownRequiresExactBinding(t *testing.T) {
	for _, shape := range []string{"binary-unlinked", "binding-unlinked", "stage-present", "extra-entry", "copied-binding", "replaced-directory", "mode"} {
		t.Run(shape, func(t *testing.T) {
			var nonce [3]byte
			rand.Read(nonce[:])
			suffix := hex.EncodeToString(nonce[:])
			stage := "/private/tmp/codex-proxy-phase0." + suffix
			dir := "/private/tmp/codex-proxy-phase0-scanner." + suffix
			if os.Mkdir(stage, 0700) != nil || os.Mkdir(dir, 0700) != nil {
				t.Fatal("fixture dirs")
			}
			t.Cleanup(func() {
				os.RemoveAll(stage)
				os.RemoveAll(dir)
				os.RemoveAll(dir + "-old")
				os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + suffix)
			})
			binary := filepath.Join(dir, "secret-scan")
			binding := filepath.Join(dir, "binding.json")
			if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
				t.Fatal("binary fixture")
			}
			repo, _ := filepath.EvalSymlinks(t.TempDir())
			if PrepareScannerLifecycle(repo, stage, binary) != nil {
				t.Fatal("prepare")
			}
			if BindScanner(repo, stage, binary) != nil {
				t.Fatal("bind")
			}
			os.Remove(binary)
			if shape != "stage-present" {
				os.Remove(stage)
			}
			switch shape {
			case "binding-unlinked":
				os.Remove(binding)
			case "extra-entry":
				os.WriteFile(filepath.Join(dir, "extra"), nil, 0600)
			case "copied-binding":
				b, _ := os.ReadFile(binding)
				os.Rename(binding, binding+"-old")
				os.WriteFile(binding, b, 0600)
				os.Remove(binding + "-old")
			case "replaced-directory":
				os.Rename(dir, dir+"-old")
				os.Mkdir(dir, 0700)
				os.Rename(filepath.Join(dir+"-old", "binding.json"), binding)
			case "mode":
				os.Chmod(binding, 0644)
			}
			err := ValidateScannerTeardownRecord(repo, stage, binary)
			if (err == nil) != (shape == "binary-unlinked") {
				t.Fatalf("wrong partial teardown classification: %s", shape)
			}
		})
	}
}

func TestSecretScanBindingPinsPhaseDirectoriesAndInactiveGuardian(t *testing.T) {
	var nonce [3]byte
	rand.Read(nonce[:])
	suffix := hex.EncodeToString(nonce[:])
	stage := "/private/tmp/codex-proxy-phase0." + suffix
	dir := "/private/tmp/codex-proxy-phase0-scanner." + suffix
	native := "/private/tmp/codex-proxy-phase0-native." + suffix
	pro := "/private/tmp/codex-proxy-phase0-pro." + suffix
	for _, path := range []string{stage, dir, native, pro} {
		if os.Mkdir(path, 0700) != nil {
			t.Fatal("fixture dirs")
		}
		t.Cleanup(func() { os.RemoveAll(path) })
	}
	t.Cleanup(func() { os.Remove("/private/tmp/codex-proxy-phase0-lifecycle." + suffix) })
	binary := filepath.Join(dir, "secret-scan")
	if os.WriteFile(binary, []byte("public executable fixture"), 0700) != nil {
		t.Fatal("binary fixture")
	}
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if PrepareScannerLifecycle(repo, stage, binary) != nil {
		t.Fatal("prepare")
	}
	if BindScanner(repo, stage, binary) != nil {
		t.Fatal("bind")
	}
	content, err := os.ReadFile(filepath.Join(dir, "binding.json"))
	if err != nil {
		t.Fatal(err)
	}
	var binding scannerBinding
	if json.Unmarshal(content, &binding) != nil {
		t.Fatal("binding JSON")
	}
	if binding.NativeIdentity.Inode == 0 || binding.ProIdentity.Inode == 0 || binding.Guardian.Active != "0" || binding.Guardian.PID != "0000000000" || len(binding.Guardian.KernelBirth) != 41 {
		t.Fatal("binding omitted phase identity or fixed inactive guardian")
	}
	if os.Remove(native) != nil || os.Mkdir(native, 0700) != nil {
		t.Fatal("replace phase dir")
	}
	if ValidateScannerBinding(repo, stage, binary) == nil {
		t.Fatal("substituted phase directory accepted")
	}
	if os.Remove(native) != nil || os.Remove(pro) != nil {
		t.Fatal("phase cleanup")
	}
	if ValidateScannerBinding(repo, stage, binary) != nil {
		t.Fatal("completed phase cleanup invalidated binding")
	}
}
