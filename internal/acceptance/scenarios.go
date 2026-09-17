package acceptance

import (
	"context"
	"encoding/json"
	"strings"
)

const (
	enterpriseToolName     = "codex_acceptance_marker"
	enterpriseToolArgument = "enterprise-tool-call-ok"
	enterpriseResultMarker = "enterprise-tool-result-ok"
)

func (controller *Controller) RunEnterprisePinned(ctx context.Context) (Result, error) {
	const scenario = "enterprise-pinned"
	if controller == nil {
		return Result{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenario}
	}
	if err := controller.begin(scenario); err != nil {
		return controller.result(nil), err
	}
	first, err := controller.postStream(ctx, scenario, 1, "/s/enterprise/anthropic/v1/messages", "enterprise", enterpriseFirstRequest())
	if err != nil {
		return controller.result(nil), err
	}
	if err := validateEnterpriseFirst(first); err != nil {
		return controller.result([]string{"enterprise"}), &AcceptanceError{code: ErrorResponse, scenario: scenario, step: 1}
	}
	second, err := controller.postStream(ctx, scenario, 2, "/s/enterprise/anthropic/v1/messages", "enterprise", enterpriseSecondRequest(first))
	if err != nil {
		return controller.result([]string{"enterprise"}), err
	}
	if !validFinalText(second, enterpriseResultMarker) {
		return controller.result([]string{"enterprise", "enterprise"}), &AcceptanceError{code: ErrorResponse, scenario: scenario, step: 2}
	}
	result := controller.result([]string{"enterprise", "enterprise"})
	if result.LocalPOSTs != 2 || result.UpstreamAttempts != 2 {
		return result, &AcceptanceError{code: ErrorResponse, scenario: scenario}
	}
	return result, nil
}

func enterpriseFirstRequest() map[string]any {
	return map[string]any{
		"model": "gpt-ent", "stream": true, "max_tokens": 2048,
		"system":   "This is a transport acceptance probe. Follow the requested tool contract exactly.",
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 1024},
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "text", "text": "Briefly think, emit a short text preface, then call the required tool with the exact marker.",
		}}}},
		"tools": []any{map[string]any{
			"name": enterpriseToolName, "description": "Returns a fixed acceptance marker.",
			"input_schema": map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{"marker": map[string]any{"type": "string", "const": enterpriseToolArgument}},
				"required":   []string{"marker"},
			},
		}},
		"tool_choice": map[string]any{"type": "tool", "name": enterpriseToolName, "disable_parallel_tool_use": true},
	}
}

func enterpriseSecondRequest(first streamResponse) map[string]any {
	assistant := make([]any, 0, len(first.Blocks))
	toolID := ""
	for _, block := range first.Blocks {
		assistant = append(assistant, block.anthropic())
		if block.Type == "tool_use" {
			toolID = block.ID
		}
	}
	return map[string]any{
		"model": "gpt-ent", "stream": true, "max_tokens": 2048,
		"system":   "This is a transport acceptance probe. Follow the requested tool contract exactly.",
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 1024},
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Briefly think, emit a short text preface, then call the required tool with the exact marker."}}},
			map[string]any{"role": "assistant", "content": assistant},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": enterpriseResultMarker}}},
		},
		"tools":       enterpriseFirstRequest()["tools"],
		"tool_choice": map[string]any{"type": "none", "disable_parallel_tool_use": true},
	}
}

func validateEnterpriseFirst(response streamResponse) error {
	if response.Model != "gpt-ent" || response.StopReason != "tool_use" || len(response.Blocks) != 3 {
		return errInvalidStream
	}
	counts := map[string]int{}
	for _, block := range response.Blocks {
		counts[block.Type]++
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) == "" {
				return errInvalidStream
			}
		case "thinking":
			if strings.TrimSpace(block.Thinking) == "" || block.Signature == "" {
				return errInvalidStream
			}
		case "tool_use":
			if block.ID == "" || block.Name != enterpriseToolName {
				return errInvalidStream
			}
			var input map[string]any
			if json.Unmarshal(block.Input, &input) != nil || len(input) != 1 || input["marker"] != enterpriseToolArgument {
				return errInvalidStream
			}
		default:
			return errInvalidStream
		}
	}
	if counts["text"] != 1 || counts["thinking"] != 1 || counts["tool_use"] != 1 {
		return errInvalidStream
	}
	return nil
}

func validFinalText(response streamResponse, marker string) bool {
	if response.Model != "gpt-ent" || response.StopReason != "end_turn" {
		return false
	}
	textBlocks, thinkingBlocks := 0, 0
	text := ""
	for _, block := range response.Blocks {
		switch block.Type {
		case "text":
			textBlocks++
			text += block.Text
		case "thinking":
			thinkingBlocks++
			if strings.TrimSpace(block.Thinking) == "" || block.Signature == "" {
				return false
			}
		default:
			return false
		}
	}
	return textBlocks == 1 && thinkingBlocks <= 1 && strings.Contains(text, marker)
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
	return response.Model == "gpt" && response.StopReason == "end_turn" && len(response.Blocks) == 1 &&
		response.Blocks[0].Type == "text" && strings.TrimSpace(response.Blocks[0].Text) != ""
}
