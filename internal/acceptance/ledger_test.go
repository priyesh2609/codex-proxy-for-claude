package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const testArmNonce = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestConsumeArmDurablyPreventsRerunWithoutStoringNonce(t *testing.T) {
	t.Parallel()
	dataDir := privateDirectory(t)
	armPath := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, testArmNonce)
	state := RuntimeState{StartupID: testStartupID, ProRPMLimit: 99, ProRPMUsed: 37}

	if err := consumeHistoricalArm(dataDir, armPath, ScenarioEnterprisePinned, state); err != nil {
		t.Fatalf("ConsumeArm: %v", err)
	}
	if _, err := os.Lstat(armPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("arm file survived consumption: %v", err)
	}
	ledgerPath := filepath.Join(dataDir, acceptanceLedgerDirectory, string(ScenarioEnterprisePinned)+".json")
	info, err := os.Lstat(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		t.Fatalf("ledger mode = %v", info.Mode())
	}
	body, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(mustDecodeHex(t, testArmNonce))
	if !strings.Contains(string(body), hex.EncodeToString(hash[:])) || !strings.Contains(string(body), testStartupID) {
		t.Fatalf("ledger is not tied to nonce hash and startup: %s", body)
	}
	for _, forbidden := range []string{testArmNonce, "cdx_", "authorization", "refresh_token", "access_token"} {
		if strings.Contains(strings.ToLower(string(body)), forbidden) {
			t.Fatalf("ledger contains forbidden material %q", forbidden)
		}
	}

	secondArm := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, strings.Repeat("ab", 32))
	err = consumeHistoricalArm(dataDir, secondArm, ScenarioEnterprisePinned, state)
	assertErrorCode(t, err, ErrorAlreadyRun)
}

func TestTargetedEnterpriseRetryHasAnIndependentOneShotLedger(t *testing.T) {
	t.Parallel()
	dataDir := privateDirectory(t)
	state := RuntimeState{StartupID: testStartupID}
	for _, scenario := range []Scenario{ScenarioEnterprisePinned, ScenarioEnterprisePinnedRetry} {
		armPath := writeArm(t, dataDir, scenario, testStartupID, strings.Repeat("ab", 32))
		if err := consumeHistoricalArm(dataDir, armPath, scenario, state); err != nil {
			t.Fatalf("consumeHistoricalArm(%s): %v", scenario, err)
		}
		if _, err := os.Stat(filepath.Join(dataDir, acceptanceLedgerDirectory, string(scenario)+".json")); err != nil {
			t.Fatalf("ledger(%s): %v", scenario, err)
		}
	}
}

func TestTargetedEnterpriseRetryRequiresOriginalAttemptLedger(t *testing.T) {
	t.Parallel()
	dataDir := privateDirectory(t)
	armPath := writeArm(t, dataDir, ScenarioEnterprisePinnedRetry, testStartupID, testArmNonce)
	err := consumeHistoricalArm(dataDir, armPath, ScenarioEnterprisePinnedRetry, RuntimeState{StartupID: testStartupID})
	assertErrorCode(t, err, ErrorArming)
	if _, statErr := os.Stat(filepath.Join(dataDir, acceptanceLedgerDirectory, string(ScenarioEnterprisePinnedRetry)+".json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("retry without original attempt created a ledger: %v", statErr)
	}
	if _, statErr := os.Stat(armPath); statErr != nil {
		t.Fatalf("rejected retry arm was modified: %v", statErr)
	}
}

func TestTargetedEnterpriseRetryRejectsMalformedOriginalLedger(t *testing.T) {
	t.Parallel()
	valid := `{"version":1,"scenario":"enterprise-pinned","startup_id":"` + testStartupID + `","nonce_sha256":"` + strings.Repeat("ab", 32) + `","consumed_at":"2026-09-17T00:00:00Z"}`
	tests := []struct {
		name   string
		mutate func(*testing.T, string, string)
	}{
		{name: "duplicate", mutate: func(t *testing.T, _, path string) {
			body := strings.TrimSuffix(valid, "}") + `,"scenario":"enterprise-pinned"}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unknown", mutate: func(t *testing.T, _, path string) {
			body := strings.TrimSuffix(valid, "}") + `,"unexpected":true}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing", mutate: func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "bad mode", mutate: func(t *testing.T, _, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink", mutate: func(t *testing.T, directory, path string) {
			target := filepath.Join(directory, "original-ledger-target.json")
			if err := os.WriteFile(target, []byte(valid), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "trailing JSON", mutate: func(t *testing.T, _, path string) {
			if err := os.WriteFile(path, []byte(valid+`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataDir := privateDirectory(t)
			ledgerDir := filepath.Join(dataDir, acceptanceLedgerDirectory)
			if err := os.Mkdir(ledgerDir, 0o700); err != nil {
				t.Fatal(err)
			}
			originalPath := filepath.Join(ledgerDir, string(ScenarioEnterprisePinned)+".json")
			if err := os.WriteFile(originalPath, []byte(valid), 0o600); err != nil {
				t.Fatal(err)
			}
			test.mutate(t, ledgerDir, originalPath)
			armPath := writeArm(t, dataDir, ScenarioEnterprisePinnedRetry, testStartupID, testArmNonce)
			err := consumeHistoricalArm(dataDir, armPath, ScenarioEnterprisePinnedRetry, RuntimeState{StartupID: testStartupID})
			assertErrorCode(t, err, ErrorArming)
		})
	}
}

func TestConsumeArmUsesExclusiveCreationUnderConcurrency(t *testing.T) {
	t.Parallel()
	dataDir := privateDirectory(t)
	armPath := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, testArmNonce)
	state := RuntimeState{StartupID: testStartupID}
	var ready sync.WaitGroup
	ready.Add(2)
	var finished sync.WaitGroup
	finished.Add(2)
	start := make(chan struct{})
	var successes atomic.Int64
	var failures atomic.Int64
	for range 2 {
		go func() {
			defer finished.Done()
			ready.Done()
			<-start
			if err := consumeHistoricalArm(dataDir, armPath, ScenarioEnterprisePinned, state); err == nil {
				successes.Add(1)
			} else {
				failures.Add(1)
			}
		}()
	}
	ready.Wait()
	close(start)
	finished.Wait()
	if successes.Load() != 1 || failures.Load() != 1 {
		t.Fatalf("successes/failures = %d/%d", successes.Load(), failures.Load())
	}
}

func TestConsumeArmRejectsInvalidOrMismatchedArmingWithoutLedger(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		scenario    Scenario
		armScenario Scenario
		armStartup  string
		nonce       string
		mode        os.FileMode
		state       RuntimeState
	}{
		{name: "scenario mismatch", scenario: ScenarioEnterprisePinned, armScenario: ScenarioOverflow, armStartup: testStartupID, nonce: testArmNonce, mode: 0o600, state: RuntimeState{StartupID: testStartupID}},
		{name: "startup mismatch", scenario: ScenarioEnterprisePinned, armScenario: ScenarioEnterprisePinned, armStartup: strings.Repeat("a", 32), nonce: testArmNonce, mode: 0o600, state: RuntimeState{StartupID: testStartupID}},
		{name: "short nonce", scenario: ScenarioEnterprisePinned, armScenario: ScenarioEnterprisePinned, armStartup: testStartupID, nonce: "abcd", mode: 0o600, state: RuntimeState{StartupID: testStartupID}},
		{name: "permissive arm", scenario: ScenarioEnterprisePinned, armScenario: ScenarioEnterprisePinned, armStartup: testStartupID, nonce: testArmNonce, mode: 0o644, state: RuntimeState{StartupID: testStartupID}},
		{name: "overflow wrong limit", scenario: ScenarioOverflow, armScenario: ScenarioOverflow, armStartup: testStartupID, nonce: testArmNonce, mode: 0o600, state: RuntimeState{StartupID: testStartupID, ProRPMLimit: 2}},
		{name: "overflow used", scenario: ScenarioOverflow, armScenario: ScenarioOverflow, armStartup: testStartupID, nonce: testArmNonce, mode: 0o600, state: RuntimeState{StartupID: testStartupID, ProRPMLimit: 1, ProRPMUsed: 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataDir := privateDirectory(t)
			armPath := filepath.Join(dataDir, "arm.json")
			body, err := json.Marshal(map[string]any{"version": 1, "scenario": test.armScenario, "startup_id": test.armStartup, "nonce": test.nonce})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(armPath, body, test.mode); err != nil {
				t.Fatal(err)
			}
			err = consumeHistoricalArm(dataDir, armPath, test.scenario, test.state)
			assertErrorCode(t, err, ErrorArming)
			if _, statErr := os.Stat(filepath.Join(dataDir, acceptanceLedgerDirectory, string(test.scenario)+".json")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("invalid arm created ledger: %v", statErr)
			}
		})
	}
}

func TestConsumeArmRejectsSymlinkDuplicateFieldsAndLedgerDirectoryArm(t *testing.T) {
	t.Parallel()
	state := RuntimeState{StartupID: testStartupID}
	t.Run("symlink", func(t *testing.T) {
		dataDir := privateDirectory(t)
		target := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, testArmNonce)
		link := filepath.Join(dataDir, "arm-link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		assertErrorCode(t, consumeHistoricalArm(dataDir, link, ScenarioEnterprisePinned, state), ErrorArming)
	})
	t.Run("duplicate field", func(t *testing.T) {
		dataDir := privateDirectory(t)
		path := filepath.Join(dataDir, "arm.json")
		body := `{"version":1,"scenario":"enterprise-pinned","startup_id":"` + testStartupID + `","nonce":"` + testArmNonce + `","nonce":"` + testArmNonce + `"}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		assertErrorCode(t, consumeHistoricalArm(dataDir, path, ScenarioEnterprisePinned, state), ErrorArming)
	})
	t.Run("inside ledger directory", func(t *testing.T) {
		dataDir := privateDirectory(t)
		ledgerDirectory := filepath.Join(dataDir, acceptanceLedgerDirectory)
		if err := os.Mkdir(ledgerDirectory, 0o700); err != nil {
			t.Fatal(err)
		}
		path := writeArm(t, ledgerDirectory, ScenarioEnterprisePinned, testStartupID, testArmNonce)
		assertErrorCode(t, consumeHistoricalArm(dataDir, path, ScenarioEnterprisePinned, state), ErrorArming)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("rejected arm was modified: %v", err)
		}
	})
}

func TestArmedRunConsumesBudgetBeforeIssuingEphemeralKey(t *testing.T) {
	t.Parallel()
	dataDir := privateDirectory(t)
	armPath := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, testArmNonce)
	state := RuntimeState{StartupID: testStartupID}
	var issued atomic.Int64
	run := func() error {
		return runHistoricalArmed(context.Background(), ArmedConfig{
			DataDir: dataDir, ArmPath: armPath, Scenario: ScenarioEnterprisePinned, Runtime: state,
			RunWithKey: func(string) error { t.Fatal("scenario ran after failed key lifecycle"); return nil },
			keyLifecycle: func(context.Context, string, func(string) error) error {
				issued.Add(1)
				return errors.New("synthetic key issue failure")
			},
		})
	}
	if err := run(); err == nil {
		t.Fatal("RunArmed unexpectedly succeeded")
	}
	if issued.Load() != 1 {
		t.Fatalf("key lifecycle calls = %d", issued.Load())
	}
	secondArm := writeArm(t, dataDir, ScenarioEnterprisePinned, testStartupID, strings.Repeat("cd", 32))
	if err := runHistoricalArmed(context.Background(), ArmedConfig{
		DataDir: dataDir, ArmPath: secondArm, Scenario: ScenarioEnterprisePinned, Runtime: state,
		RunWithKey: func(string) error { issued.Add(1); return nil },
		keyLifecycle: func(context.Context, string, func(string) error) error {
			issued.Add(1)
			return nil
		},
	}); err == nil {
		t.Fatal("consumed scenario reran")
	}
	if issued.Load() != 1 {
		t.Fatalf("rerun issued key: %d", issued.Load())
	}
}

func privateDirectory(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	return directory
}

func writeArm(t *testing.T, dataDir string, scenario Scenario, startupID, nonce string) string {
	t.Helper()
	path := filepath.Join(dataDir, "arm-"+string(scenario)+".json")
	body, err := json.Marshal(map[string]any{"version": 1, "scenario": scenario, "startup_id": startupID, "nonce": nonce})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustDecodeHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}
