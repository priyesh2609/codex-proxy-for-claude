//go:build liveacceptance

package acceptance

import (
	"context"
	"os"
	"testing"
	"time"
)

const (
	liveScenarioEnv      = "CODEX_PROXY_ACCEPTANCE_SCENARIO"
	liveBaseURLEnv       = "CODEX_PROXY_ACCEPTANCE_BASE_URL"
	liveArmFileEnv       = "CODEX_PROXY_ACCEPTANCE_ARM_FILE"
	liveProDiagnosticEnv = "CODEX_PROXY_PRO_DIAGNOSTIC"
)

// TestLiveAcceptance is intentionally inert in ordinary test runs. An
// operator must select exactly one scenario, provide the local proxy root URL,
// and point DATA_DIR at the already-running proxy's store. The helper issues
// and revokes a short-lived key through a separate WAL connection; no plaintext
// client key is placed in the environment or printed by this test.
func TestLiveAcceptance(t *testing.T) {
	scenario := Scenario(os.Getenv(liveScenarioEnv))
	if scenario == "" {
		t.Fatal("live acceptance scenario is not selected")
	}
	if !validScenario(scenario) {
		t.Fatal("unknown live acceptance scenario")
	}
	baseURL := os.Getenv(liveBaseURLEnv)
	dataDir := os.Getenv("DATA_DIR")
	armPath := os.Getenv(liveArmFileEnv)
	if baseURL == "" || dataDir == "" || armPath == "" {
		t.Fatal("live acceptance requires base URL, DATA_DIR, and arm file")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	limits := DefaultLimits()
	runtime, err := ProbeRuntime(ctx, baseURL, limits)
	if err != nil {
		t.Fatal(err)
	}
	err = RunArmed(ctx, ArmedConfig{
		DataDir: dataDir, ArmPath: armPath, Scenario: scenario, Runtime: runtime,
		RunWithKey: func(key string) error {
			controller, err := New(Config{BaseURL: baseURL, APIKey: key, StartupID: runtime.StartupID, Limits: limits})
			if err != nil {
				return err
			}
			defer controller.Close()
			if scenario == ScenarioEnterprisePinned {
				_, err = controller.RunEnterprisePinned(ctx)
			} else if scenario == ScenarioEnterprisePinnedRetry {
				_, err = controller.RunEnterprisePinnedRetry(ctx)
			} else {
				_, err = controller.RunOverflow(ctx)
			}
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestLiveProPinnedDiagnostic exercises the exact two-turn pinned acceptance
// flow against Pro before the separately armed Enterprise retry. It is
// deliberately incapable of selecting another subscription or route.
func TestLiveProPinnedDiagnostic(t *testing.T) {
	if os.Getenv(liveProDiagnosticEnv) != "pro-only" {
		t.Fatal("Pro diagnostic is not explicitly enabled")
	}
	baseURL := os.Getenv(liveBaseURLEnv)
	dataDir := os.Getenv("DATA_DIR")
	if baseURL == "" || dataDir == "" {
		t.Fatal("live Pro diagnostic requires base URL and DATA_DIR")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	limits := DefaultLimits()
	runtime, err := ProbeRuntime(ctx, baseURL, limits)
	if err != nil {
		t.Fatal(err)
	}
	err = withEphemeralClientKey(ctx, dataDir, func(key string) error {
		controller, err := New(Config{BaseURL: baseURL, APIKey: key, StartupID: runtime.StartupID, Limits: limits})
		if err != nil {
			return err
		}
		defer controller.Close()
		_, err = controller.runPinned(ctx, proDiagnosticScenario, "/s/pro/anthropic/v1/messages", "pro", "gpt-pro")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
