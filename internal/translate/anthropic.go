package translate

import (
	"encoding/json"
	"errors"

	"codex-proxy-for-claude/internal/canonical"
)

func MarshalAnthropicEvent(event canonical.Event) ([]byte, error) {
	switch event.Kind {
	case canonical.EventMessageStart:
		return json.Marshal(struct {
			Type    string `json:"type"`
			Message any    `json:"message"`
		}{"message_start", struct {
			ID           string          `json:"id"`
			Type         string          `json:"type"`
			Role         string          `json:"role"`
			Model        string          `json:"model"`
			Content      []any           `json:"content"`
			StopReason   any             `json:"stop_reason"`
			StopSequence any             `json:"stop_sequence"`
			Usage        canonical.Usage `json:"usage"`
		}{event.MessageID, "message", "assistant", event.Model, []any{}, nil, nil, canonical.Usage{}}})
	case canonical.EventBlockStart:
		var block any
		switch event.BlockType {
		case "text":
			block = struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"text", ""}
		case "thinking":
			block = struct {
				Type     string `json:"type"`
				Thinking string `json:"thinking"`
			}{"thinking", ""}
		case "tool_use":
			block = struct {
				Type  string         `json:"type"`
				ID    string         `json:"id"`
				Name  string         `json:"name"`
				Input map[string]any `json:"input"`
			}{"tool_use", event.ToolUseID, event.ToolName, map[string]any{}}
		default:
			return nil, errors.New("invalid canonical event")
		}
		return json.Marshal(struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock any    `json:"content_block"`
		}{"content_block_start", event.Index, block})
	case canonical.EventBlockDelta:
		var delta any
		switch event.BlockType {
		case "text_delta":
			delta = struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"text_delta", event.Text}
		case "thinking_delta":
			delta = struct {
				Type     string `json:"type"`
				Thinking string `json:"thinking"`
			}{"thinking_delta", event.Text}
		case "signature_delta":
			delta = struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
			}{"signature_delta", event.Signature}
		case "input_json_delta":
			delta = struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
			}{"input_json_delta", event.JSONDelta}
		default:
			return nil, errors.New("invalid canonical event")
		}
		return json.Marshal(struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta any    `json:"delta"`
		}{"content_block_delta", event.Index, delta})
	case canonical.EventBlockStop:
		return json.Marshal(struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
		}{"content_block_stop", event.Index})
	case canonical.EventMessageDelta:
		return json.Marshal(struct {
			Type  string          `json:"type"`
			Delta any             `json:"delta"`
			Usage canonical.Usage `json:"usage"`
		}{"message_delta", struct {
			StopReason   string `json:"stop_reason"`
			StopSequence any    `json:"stop_sequence"`
		}{event.StopReason, nil}, event.Usage})
	case canonical.EventMessageStop:
		return []byte(`{"type":"message_stop"}`), nil
	default:
		return nil, errors.New("invalid canonical event")
	}
}

type reducedBlock struct {
	blockType string
	text      string
	signature string
	id        string
	name      string
	jsonText  string
	stopped   bool
}

func ReduceAnthropic(events []canonical.Event) ([]byte, error) {
	var id, model, stop string
	usage := canonical.Usage{}
	blocks := map[int]*reducedBlock{}
	order := []int{}
	started, stopped, messageDelta := false, false, false
	activeIndex := -1
	for _, event := range events {
		switch event.Kind {
		case canonical.EventMessageStart:
			if started {
				return nil, errors.New("invalid canonical events")
			}
			started, id, model = true, event.MessageID, event.Model
		case canonical.EventBlockStart:
			if !started || stopped || activeIndex >= 0 || event.Index != len(order) || blocks[event.Index] != nil {
				return nil, errors.New("invalid canonical events")
			}
			if event.BlockType != "text" && event.BlockType != "thinking" && event.BlockType != "tool_use" {
				return nil, errors.New("invalid canonical events")
			}
			block := &reducedBlock{blockType: event.BlockType, id: event.ToolUseID, name: event.ToolName}
			blocks[event.Index] = block
			order = append(order, event.Index)
			activeIndex = event.Index
		case canonical.EventBlockDelta:
			block := blocks[event.Index]
			if block == nil || block.stopped || activeIndex != event.Index {
				return nil, errors.New("invalid canonical events")
			}
			switch event.BlockType {
			case "text_delta":
				if block.blockType != "text" {
					return nil, errors.New("invalid canonical events")
				}
				block.text += event.Text
			case "thinking_delta":
				if block.blockType != "thinking" {
					return nil, errors.New("invalid canonical events")
				}
				block.text += event.Text
			case "signature_delta":
				if block.blockType != "thinking" || block.signature != "" || event.Signature == "" {
					return nil, errors.New("invalid canonical events")
				}
				block.signature = event.Signature
			case "input_json_delta":
				if block.blockType != "tool_use" {
					return nil, errors.New("invalid canonical events")
				}
				block.jsonText += event.JSONDelta
			default:
				return nil, errors.New("invalid canonical events")
			}
		case canonical.EventBlockStop:
			block := blocks[event.Index]
			if block == nil || block.stopped || activeIndex != event.Index {
				return nil, errors.New("invalid canonical events")
			}
			if block.blockType == "tool_use" {
				if !validJSONObject(block.jsonText) {
					return nil, errors.New("invalid canonical events")
				}
			}
			block.stopped = true
			activeIndex = -1
		case canonical.EventMessageDelta:
			if event.StopReason == "" || activeIndex >= 0 || messageDelta || stopped {
				return nil, errors.New("invalid canonical events")
			}
			stop, usage = event.StopReason, event.Usage
			messageDelta = true
		case canonical.EventMessageStop:
			if !messageDelta || activeIndex >= 0 || stopped {
				return nil, errors.New("invalid canonical events")
			}
			stopped = true
		}
	}
	if !started || !stopped || stop == "" {
		return nil, errors.New("incomplete canonical events")
	}
	content := make([]any, 0, len(order))
	for _, index := range order {
		block := blocks[index]
		if !block.stopped {
			return nil, errors.New("incomplete canonical events")
		}
		switch block.blockType {
		case "text":
			content = append(content, struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"text", block.text})
		case "thinking":
			if block.signature == "" {
				content = append(content, struct {
					Type     string `json:"type"`
					Thinking string `json:"thinking"`
				}{"thinking", block.text})
			} else {
				content = append(content, struct {
					Type      string `json:"type"`
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
				}{"thinking", block.text, block.signature})
			}
		case "tool_use":
			content = append(content, struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}{"tool_use", block.id, block.name, json.RawMessage(block.jsonText)})
		}
	}
	return json.Marshal(struct {
		ID           string          `json:"id"`
		Type         string          `json:"type"`
		Role         string          `json:"role"`
		Model        string          `json:"model"`
		Content      []any           `json:"content"`
		StopReason   string          `json:"stop_reason"`
		StopSequence any             `json:"stop_sequence"`
		Usage        canonical.Usage `json:"usage"`
	}{id, "message", "assistant", model, content, stop, nil, usage})
}
