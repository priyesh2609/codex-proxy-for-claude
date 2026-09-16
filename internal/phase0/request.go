package phase0

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// BuildSecondTurn replaces only input; every other byte of the supplied request survives.
// ${CALL_ID} is permitted only as an entire function_call_output.call_id value.
func BuildSecondTurn(first []byte, output json.RawMessage, followup []byte) ([]byte, error) {
	_, _, err := walkJSON(first)
	if err != nil {
		return nil, errors.New("invalid first request JSON")
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(first, &top) != nil {
		return nil, errors.New("invalid first request object")
	}
	var initial, completed, follow []json.RawMessage
	for _, input := range [][]byte{output, followup} {
		if _, _, err := walkJSON(input); err != nil {
			return nil, errors.New("invalid turn input JSON")
		}
	}
	if json.Unmarshal(top["input"], &initial) != nil || initial == nil || json.Unmarshal(output, &completed) != nil || completed == nil || json.Unmarshal(followup, &follow) != nil || len(follow) == 0 {
		return nil, errors.New("turn inputs must be arrays")
	}
	var calls []string
	for _, item := range completed {
		var shape struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &shape) != nil {
			return nil, errors.New("invalid output item")
		}
		if shape.Type == "function_call" {
			var call struct {
				CallID string `json:"call_id"`
				Name   string `json:"name"`
			}
			if json.Unmarshal(item, &call) != nil || call.CallID == "" || call.Name == "" {
				return nil, errors.New("malformed completed function call")
			}
			calls = append(calls, call.CallID)
		}
	}
	if len(calls) > 1 {
		return nil, fmt.Errorf("tool follow-up requires exactly one completed function call; count=%d", len(calls))
	}
	results := 0
	for i, item := range follow {
		var tool struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(item, &tool) != nil || len(item) == 0 || item[0] != '{' {
			return nil, errors.New("follow-up items must be JSON objects")
		}
		if tool.Type != "function_call_output" {
			continue
		}
		results++
		if len(calls) != 1 {
			return nil, fmt.Errorf("tool follow-up requires exactly one completed function call; count=%d", len(calls))
		}
		if results != 1 || tool.CallID == "" || (tool.CallID != "${CALL_ID}" && tool.CallID != calls[0]) {
			return nil, errors.New("tool result must uniquely match the completed function call")
		}
		if tool.CallID == "${CALL_ID}" {
			encoded, _ := json.Marshal(calls[0])
			follow[i], err = replaceTopLevelValue(item, "call_id", encoded)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(calls) != results {
		return nil, errors.New("completed function call requires exactly one tool result")
	}
	all := append(append(initial, completed...), follow...)
	parts := make([][]byte, len(all))
	for i := range all {
		parts[i] = all[i]
	}
	joined := bytes.Join(parts, []byte(","))
	replacement := append(append([]byte("["), joined...), ']')
	return replaceTopLevelValue(first, "input", replacement)
}

// The decoder exposes a decoded field name and the original value byte range,
// including when either the name or the placeholder uses JSON escape sequences.
func replaceTopLevelValue(object []byte, field string, replacement []byte) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(object))
	_, _ = d.Token()
	for d.More() {
		key, _ := d.Token()
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, errors.New("invalid request JSON")
		}
		if key == field {
			end := int(d.InputOffset())
			start := end - len(value)
			out := append([]byte(nil), object[:start]...)
			out = append(out, replacement...)
			out = append(out, object[end:]...)
			return out, nil
		}
	}
	return nil, errors.New("required request field absent")
}
