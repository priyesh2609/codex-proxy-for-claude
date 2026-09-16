package phase0

import (
	"bytes"
	"encoding/json"
	"errors"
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
	if json.Unmarshal(top["input"], &initial) != nil || initial == nil || json.Unmarshal(output, &completed) != nil || completed == nil || json.Unmarshal(followup, &follow) != nil || len(follow) == 0 {
		return nil, errors.New("turn inputs must be arrays")
	}
	var calls []string
	for _, item := range completed {
		var call struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		}
		if json.Unmarshal(item, &call) != nil {
			return nil, errors.New("invalid output item")
		}
		if call.Type == "function_call" {
			calls = append(calls, call.CallID)
		}
	}
	for i, item := range follow {
		if !bytes.Contains(item, []byte("${CALL_ID}")) {
			continue
		}
		var tool struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(item, &tool) != nil || tool.Type != "function_call_output" || tool.CallID != "${CALL_ID}" || bytes.Count(item, []byte("${CALL_ID}")) != 1 || len(calls) != 1 || calls[0] == "" {
			return nil, errors.New("tool follow-up requires exactly one function call and call-ID placeholder")
		}
		encoded, _ := json.Marshal(calls[0])
		follow[i] = bytes.Replace(item, []byte(`"${CALL_ID}"`), encoded, 1)
	}
	all := append(append(initial, completed...), follow...)
	parts := make([][]byte, len(all))
	for i := range all {
		parts[i] = all[i]
	}
	joined := bytes.Join(parts, []byte(","))
	replacement := append(append([]byte("["), joined...), ']')
	// Only the top-level input field may be changed. walkJSON includes nested fields;
	// identify it by the exact top-level raw value's byte range via a decoder offset.
	d := json.NewDecoder(bytes.NewReader(first))
	_, _ = d.Token()
	for d.More() {
		key, _ := d.Token()
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, errors.New("invalid request JSON")
		}
		if key == "input" {
			end := int(d.InputOffset())
			start := end - len(value)
			out := append([]byte(nil), first[:start]...)
			out = append(out, replacement...)
			out = append(out, first[end:]...)
			return out, nil
		}
	}
	return nil, errors.New("request input absent")
}
