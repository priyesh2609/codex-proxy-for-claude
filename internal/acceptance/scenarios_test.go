package acceptance

// Historical, consumed scenarios kept only as hermetic fixtures. Nothing in
// this file is reachable from a live entry point: it is a _test.go file of the
// ordinary build, it reads no credential, and every fake server is httptest.
// The three historical ledgers (enterprise-pinned, enterprise-pinned-retry,
// overflow) are consumed and authoritative; production refuses to arm any of
// them (see retiredScenarioPolicy) and zero Enterprise-bearing inference is
// authorized.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ScenarioEnterprisePinned      Scenario = "enterprise-pinned"
	ScenarioEnterprisePinnedRetry Scenario = "enterprise-pinned-retry"
	ScenarioOverflow              Scenario = "overflow"

	enterpriseSessionID      = "00000000-0000-4000-8000-000000000001"
	overflowSessionID        = "00000000-0000-4000-8000-000000000002"
	enterpriseRetrySessionID = "00000000-0000-4000-8000-000000000003"
	proDiagnosticSessionID   = "00000000-0000-4000-8000-000000000004"
	proDiagnosticScenario    = "pro-pinned-diagnostic"

	enterpriseToolName     = pinnedToolName
	enterpriseToolArgument = pinnedToolArgument
	enterpriseResultMarker = pinnedResultMarker
	enterpriseSystemPrompt = pinnedSystemPrompt
	enterpriseUserPrompt   = pinnedUserPrompt
)

// historicalSessionID is the fixed session of each consumed scenario; the
// hermetic controller helper installs it.
func historicalSessionID(scenario string) string {
	switch Scenario(scenario) {
	case ScenarioEnterprisePinned:
		return enterpriseSessionID
	case ScenarioEnterprisePinnedRetry:
		return enterpriseRetrySessionID
	case ScenarioOverflow:
		return overflowSessionID
	}
	if scenario == proDiagnosticScenario {
		return proDiagnosticSessionID
	}
	return ""
}

// historicalFixturePolicy reproduces the retired arming rules so the ledger
// mechanics stay covered without any production path able to arm them.
var historicalFixturePolicy = scenarioPolicy{
	valid: func(scenario Scenario) bool {
		return scenario == ScenarioEnterprisePinned || scenario == ScenarioEnterprisePinnedRetry || scenario == ScenarioOverflow
	},
	requiresOriginal: func(scenario Scenario) (Scenario, bool) {
		return ScenarioEnterprisePinned, scenario == ScenarioEnterprisePinnedRetry
	},
	requiresQuietPro: func(scenario Scenario) bool { return scenario == ScenarioOverflow },
}

func consumeHistoricalArm(dataDir, armPath string, scenario Scenario, runtime RuntimeState) error {
	return consumeArm(dataDir, armPath, scenario, runtime, historicalFixturePolicy)
}

func runHistoricalArmed(ctx context.Context, config ArmedConfig) error {
	return runArmed(ctx, config, historicalFixturePolicy)
}

func (controller *Controller) bindHistoricalSessions() {
	if controller != nil {
		controller.sessionFor = historicalSessionID
	}
}

func (controller *Controller) RunEnterprisePinned(ctx context.Context) (Result, error) {
	controller.bindHistoricalSessions()
	return controller.runPinned(ctx, string(ScenarioEnterprisePinned), "/s/enterprise/anthropic/v1/messages", "enterprise", "gpt-ent")
}

func (controller *Controller) RunEnterprisePinnedRetry(ctx context.Context) (Result, error) {
	controller.bindHistoricalSessions()
	return controller.runPinned(ctx, string(ScenarioEnterprisePinnedRetry), "/s/enterprise/anthropic/v1/messages", "enterprise", "gpt-ent")
}

func (controller *Controller) RunOverflow(ctx context.Context) (Result, error) {
	const scenario = "overflow"
	if controller == nil {
		return Result{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenario}
	}
	controller.bindHistoricalSessions()
	if err := controller.begin(scenario); err != nil {
		return controller.result(nil), err
	}
	subscriptions := make([]string, 0, 2)
	for step, expected := range []string{"pro", "enterprise"} {
		response, err := controller.postStream(ctx, scenario, step+1, "/anthropic/v1/messages", expected, overflowRequest(step+1))
		if err != nil {
			return controller.result(subscriptions), err
		}
		subscriptions = append(subscriptions, expected)
		if !validOverflowText(response) {
			return controller.result(subscriptions), &AcceptanceError{code: ErrorResponse, scenario: scenario, step: step + 1}
		}
	}
	result := controller.result(subscriptions)
	if result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 {
		return result, &AcceptanceError{code: ErrorResponse, scenario: scenario}
	}
	return result, nil
}

func overflowRequest(step int) map[string]any {
	return map[string]any{
		"model": "gpt", "stream": true, "max_tokens": 128,
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "text", "text": "Return a short plain-text acceptance response for step " + string(rune('0'+step)) + ".",
		}}}},
	}
}

func validOverflowText(response streamResponse) bool {
	if response.Model != "gpt" || response.StopReason != "end_turn" || len(response.Blocks) < 1 || len(response.Blocks) > 2 {
		return false
	}
	textIndex := 0
	if len(response.Blocks) == 2 {
		thinking := response.Blocks[0]
		if thinking.Type != "thinking" || strings.TrimSpace(thinking.Thinking) == "" || strings.TrimSpace(thinking.Signature) == "" {
			return false
		}
		textIndex = 1
	}
	text := response.Blocks[textIndex]
	return text.Type == "text" && strings.TrimSpace(text.Text) != ""
}

// TestHistoricalScenariosAreRetiredInProduction proves the exported arming
// entry points refuse every historical scenario even with a perfectly valid
// arm document, and never create a ledger or remove the arm file.
func TestHistoricalScenariosAreRetiredInProduction(t *testing.T) {
	t.Parallel()
	for _, scenario := range []Scenario{ScenarioEnterprisePinned, ScenarioEnterprisePinnedRetry, ScenarioOverflow, "gateway-live", ""} {
		dataDir := privateDirectory(t)
		armPath := writeArm(t, t.TempDir(), scenario, testStartupID, testArmNonce)
		state := RuntimeState{StartupID: testStartupID, ProRPMLimit: 1}
		assertErrorCode(t, ConsumeArm(dataDir, armPath, scenario, state), ErrorArming)
		ran := false
		err := RunArmed(context.Background(), ArmedConfig{DataDir: dataDir, ArmPath: armPath, Scenario: scenario, Runtime: state, RunWithKey: func(string) error { ran = true; return nil }})
		assertErrorCode(t, err, ErrorArming)
		if ran {
			t.Fatal("retired scenario reached key issuance")
		}
		if _, err := os.Stat(filepath.Join(dataDir, acceptanceLedgerDirectory)); !os.IsNotExist(err) {
			t.Fatalf("retired scenario touched the ledger directory: %v", err)
		}
		if _, err := os.Stat(armPath); err != nil {
			t.Fatalf("retired scenario consumed the arm file: %v", err)
		}
	}
}

// TestPinnedContractCarriesNoRouteOrAlias proves the production pinned
// contract does not embed any route, alias, or subscription literal; the
// historical routes exist only in this fixture file.
func TestPinnedContractCarriesNoRouteOrAlias(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("scenarios.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"/s/", "gpt-ent", `"gpt"`, `"enterprise"`, "RunOverflow", "RunEnterprise"} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("scenarios.go names %q", forbidden)
		}
	}
}
