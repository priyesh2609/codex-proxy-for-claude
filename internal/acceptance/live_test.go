package acceptance

import (
	"context"
	"os"
	"testing"
	"time"
)

const (
	liveScenarioEnv = "CODEX_PROXY_ACCEPTANCE_SCENARIO"
	liveBaseURLEnv  = "CODEX_PROXY_ACCEPTANCE_BASE_URL"
)

// TestLiveAcceptance is intentionally inert in ordinary test runs. An
// operator must select exactly one scenario, provide the local proxy root URL,
// and point DATA_DIR at the already-running proxy's store. The helper issues
// and revokes a short-lived key through a separate WAL connection; no plaintext
// client key is placed in the environment or printed by this test.
func TestLiveAcceptance(t *testing.T) {
	scenario := os.Getenv(liveScenarioEnv)
	if scenario == "" {
		t.Skip("live acceptance scenario is not selected")
	}
	if scenario != "enterprise-pinned" && scenario != "overflow" {
		t.Fatal("unknown live acceptance scenario")
	}
	baseURL := os.Getenv(liveBaseURLEnv)
	dataDir := os.Getenv("DATA_DIR")
	if baseURL == "" || dataDir == "" {
		t.Fatal("live acceptance requires base URL and DATA_DIR")
	}
	if scenario == "overflow" && os.Getenv("CODEX_PROXY_ACCEPTANCE_FRESH_RPM_PROCESS") != "1" {
		t.Fatal("overflow acceptance requires an explicit fresh-RPM-process confirmation")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	err := withEphemeralClientKey(ctx, dataDir, func(key string) error {
		controller, err := New(Config{BaseURL: baseURL, APIKey: key, Limits: DefaultLimits()})
		if err != nil {
			return err
		}
		defer controller.Close()
		if scenario == "enterprise-pinned" {
			_, err = controller.RunEnterprisePinned(ctx)
		} else {
			_, err = controller.RunOverflow(ctx)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
