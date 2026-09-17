package acceptance

import (
	"context"
	"encoding/json"
	"strings"
)

const (
	enterpriseToolName     = "phase0_probe"
	enterpriseToolArgument = "1822"
	enterpriseResultMarker = "PHASE0_OK"
	enterpriseSystemPrompt = "You are a transport conformance probe. On the first user request, privately reason carefully through this calculation: start with 7 and apply x = 3*x + 1 exactly five times. Then call phase0_probe exactly once with the final integer encoded as a decimal string and do not answer in text. After the tool output, reply exactly PHASE0_OK."
	enterpriseUserPrompt   = "Run the required calculation and probe now."
	proDiagnosticScenario  = "pro-pinned-diagnostic"
)

func (controller *Controller) RunEnterprisePinned(ctx context.Context) (Result, error) {
	return controller.runEnterprisePinned(ctx, ScenarioEnterprisePinned)
}

// RunEnterprisePinnedRetry is a separately armed, one-shot retry for an
// operator-confirmed validation mismatch. It preserves the same two-request
// budget while leaving the original immutable ledger intact.
func (controller *Controller) RunEnterprisePinnedRetry(ctx context.Context) (Result, error) {
	return controller.runEnterprisePinned(ctx, ScenarioEnterprisePinnedRetry)
}

func (controller *Controller) runEnterprisePinned(ctx context.Context, scenario Scenario) (Result, error) {
	return controller.runPinned(ctx, string(scenario), "/s/enterprise/anthropic/v1/messages", "enterprise", "gpt-ent")
}

func (controller *Controller) runPinned(ctx context.Context, scenarioName, path, subscription, model string) (Result, error) {
	if controller == nil {
		return Result{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenarioName}
	}
	if err := controller.begin(scenarioName); err != nil {
		return controller.result(nil), err
	}
	first, err := controller.postStream(ctx, scenarioName, 1, path, subscription, pinnedFirstRequest(model))
	if err != nil {
		return controller.result(nil), err
	}
	if err := validatePinnedFirst(first, model); err != nil {
		return controller.result([]string{subscription}), &AcceptanceError{code: ErrorResponse, scenario: scenarioName, step: 1}
	}
	second, err := controller.postStream(ctx, scenarioName, 2, path, subscription, pinnedSecondRequest(first, model))
	if err != nil {
		return controller.result([]string{subscription}), err
	}
	if !validFinalText(second, model, enterpriseResultMarker) {
		return controller.result([]string{subscription, subscription}), &AcceptanceError{code: ErrorResponse, scenario: scenarioName, step: 2}
	}
	result := controller.result([]string{subscription, subscription})
	if result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 {
		return result, &AcceptanceError{code: ErrorResponse, scenario: scenarioName}
	}
	return result, nil
}

func pinnedFirstRequest(model string) map[string]any {
	return map[string]any{
		"model": model, "stream": true, "max_tokens": 2048,
		"system":        enterpriseSystemPrompt,
		"thinking":      map[string]any{"type": "enabled", "budget_tokens": 1024},
		"output_config": map[string]any{"effort": "high"},
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "text", "text": enterpriseUserPrompt,
		}}}},
		"tools": []any{map[string]any{
			"name": enterpriseToolName, "description": "Record the calculated conformance value.",
			"input_schema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"value": map[string]any{"type": "string", "pattern": "^[0-9]+$"}},
				"required":   []string{"value"},
			},
		}},
		"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true},
	}
}

func pinnedSecondRequest(first streamResponse, model string) map[string]any {
	assistant := make([]any, 0, len(first.Blocks))
	toolID := ""
	for _, block := range first.Blocks {
		assistant = append(assistant, block.anthropic())
		if block.Type == "tool_use" {
			toolID = block.ID
		}
	}
	return map[string]any{
		"model": model, "stream": true, "max_tokens": 2048,
		"system":        enterpriseSystemPrompt,
		"thinking":      map[string]any{"type": "enabled", "budget_tokens": 1024},
		"output_config": map[string]any{"effort": "high"},
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": enterpriseUserPrompt}}},
			map[string]any{"role": "assistant", "content": assistant},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": enterpriseResultMarker}}},
		},
		"tools":       pinnedFirstRequest(model)["tools"],
		"tool_choice": map[string]any{"type": "none", "disable_parallel_tool_use": true},
	}
}

func validatePinnedFirst(response streamResponse, model string) error {
	if response.Model != model || response.StopReason != "tool_use" || len(response.Blocks) != 2 ||
		response.Blocks[0].Type != "thinking" || response.Blocks[1].Type != "tool_use" {
		return errInvalidStream
	}
	counts := map[string]int{}
	for _, block := range response.Blocks {
		counts[block.Type]++
		switch block.Type {
		case "thinking":
			if strings.TrimSpace(block.Thinking) == "" || block.Signature == "" {
				return errInvalidStream
			}
		case "tool_use":
			if block.ID == "" || block.Name != enterpriseToolName {
				return errInvalidStream
			}
			var input map[string]any
			if json.Unmarshal(block.Input, &input) != nil || len(input) != 1 || input["value"] != enterpriseToolArgument {
				return errInvalidStream
			}
		default:
			return errInvalidStream
		}
	}
	if counts["thinking"] != 1 || counts["tool_use"] != 1 {
		return errInvalidStream
	}
	return nil
}

func validFinalText(response streamResponse, model, marker string) bool {
	if response.Model != model || response.StopReason != "end_turn" || len(response.Blocks) < 1 || len(response.Blocks) > 2 {
		return false
	}
	textIndex := 0
	if len(response.Blocks) == 2 {
		thinking := response.Blocks[0]
		if thinking.Type != "thinking" || strings.TrimSpace(thinking.Thinking) == "" || thinking.Signature == "" {
			return false
		}
		textIndex = 1
	}
	text := response.Blocks[textIndex]
	return text.Type == "text" && strings.TrimSpace(text.Text) == marker
}

func (controller *Controller) RunOverflow(ctx context.Context) (Result, error) {
	const scenario = "overflow"
	if controller == nil {
		return Result{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenario}
	}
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
