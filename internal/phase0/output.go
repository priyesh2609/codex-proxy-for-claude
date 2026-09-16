package phase0

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
)

// Completed items remain unredacted only inside the capture so the second
// request can replay their exact JSON, including encrypted reasoning.
type completedItem struct {
	raw     json.RawMessage
	index   int
	indexed bool
}

type completedOutput struct {
	items   []completedItem
	indexes map[int]bool
	ids     map[string]bool
}

func validOutputItem(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	var item struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &item) == nil && item.Type != ""
}

func (output *completedOutput) add(item, index json.RawMessage, limit int) error {
	if !validOutputItem(item) {
		return errors.New("malformed completed output item")
	}
	if len(output.items) >= limit {
		return errors.New("completed output exceeds event limit")
	}
	var identity struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(item, &identity) != nil {
		return errors.New("malformed completed output item")
	}
	// Item identity is independent of optional output indexes. Omitted/empty
	// IDs remain supported; compare decoded nonempty IDs without logging them.
	if identity.ID != "" {
		if output.ids == nil {
			output.ids = make(map[string]bool)
		}
		if output.ids[identity.ID] {
			return errors.New("duplicate completed output item ID")
		}
		output.ids[identity.ID] = true
	}
	entry := completedItem{raw: item}
	if len(index) != 0 {
		// Unmarshaling null into an integer succeeds, so reject it explicitly.
		if bytes.Equal(index, []byte("null")) || json.Unmarshal(index, &entry.index) != nil || entry.index < 0 || entry.index >= limit {
			return errors.New("invalid completed output index")
		}
		entry.indexed = true
		if output.indexes == nil {
			output.indexes = make(map[int]bool)
		}
		if output.indexes[entry.index] {
			return errors.New("duplicate completed output index")
		}
		output.indexes[entry.index] = true
	}
	output.items = append(output.items, entry)
	return nil
}

func (output *completedOutput) finish(terminal json.RawMessage) (string, string, error) {
	items := make([]json.RawMessage, len(output.items))
	allIndexed := len(output.indexes) == len(output.items)
	for position, entry := range output.items {
		if allIndexed {
			if entry.index >= len(items) {
				return "", "", errors.New("completed output indexes contain a gap")
			}
			items[entry.index] = entry.raw
		} else {
			// An omitted index means arrival order. Mixing indexed and unindexed
			// events is safe only when the supplied indexes agree with that order.
			if entry.indexed && entry.index != position {
				return "", "", errors.New("ambiguous completed output ordering")
			}
			items[position] = entry.raw
		}
	}
	var terminalItems []json.RawMessage
	if len(terminal) != 0 {
		if json.Unmarshal(terminal, &terminalItems) != nil || terminalItems == nil {
			return "", "", errors.New("malformed completed response output")
		}
		for _, item := range terminalItems {
			if !validOutputItem(item) {
				return "", "", errors.New("malformed completed response output item")
			}
		}
	}
	if len(items) == 0 {
		if len(terminal) == 0 {
			return "[]", "absent", nil
		}
		return string(terminal), "terminal", nil
	}
	source := "output_item_done"
	if len(terminalItems) != 0 {
		if len(items) != len(terminalItems) {
			return "", "", errors.New("conflicting completed response output")
		}
		for i := range items {
			if !equalOutputItem(items[i], terminalItems[i]) {
				return "", "", errors.New("conflicting completed response output")
			}
		}
		source = "output_item_done_and_terminal"
	}
	// Do not marshal RawMessages: that would compact the original item bytes.
	parts := make([][]byte, len(items))
	for i := range items {
		parts[i] = items[i]
	}
	return "[" + string(bytes.Join(parts, []byte(","))) + "]", source, nil
}

func equalOutputItem(left, right json.RawMessage) bool {
	decode := func(raw json.RawMessage) any {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		// Preserve exact numbers; float64 could silently equate distinct IDs or
		// counters larger than 2^53. Numeric lexical differences fail closed.
		decoder.UseNumber()
		var value any
		_ = decoder.Decode(&value) // Item JSON was already validated.
		return value
	}
	return reflect.DeepEqual(decode(left), decode(right))
}
