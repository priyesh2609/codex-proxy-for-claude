package acceptance

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

var errInvalidStream = errors.New("invalid acceptance stream")

type responseBlock struct {
	Type      string
	Text      string
	Thinking  string
	Signature string
	ID        string
	Name      string
	Input     json.RawMessage
	jsonDelta strings.Builder
	stopped   bool
}

func (block responseBlock) anthropic() map[string]any {
	switch block.Type {
	case "text":
		return map[string]any{"type": "text", "text": block.Text}
	case "thinking":
		return map[string]any{"type": "thinking", "thinking": block.Thinking, "signature": block.Signature}
	case "tool_use":
		return map[string]any{"type": "tool_use", "id": block.ID, "name": block.Name, "input": json.RawMessage(block.Input)}
	default:
		return nil
	}
}

type streamResponse struct {
	Model      string
	Blocks     []responseBlock
	StopReason string
}

type streamReducer struct {
	started    bool
	stopped    bool
	deltaSeen  bool
	active     int
	model      string
	stopReason string
	blocks     []responseBlock
}

func parseStream(body io.Reader, limits Limits) (streamResponse, error) {
	limited := &countingReader{reader: io.LimitReader(body, limits.MaxBodyBytes+1)}
	reader := bufio.NewReaderSize(limited, limits.MaxSSELineBytes+1)
	reducer := streamReducer{active: -1}
	var eventName, data string
	frames := 0
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) || len(line) > limits.MaxSSELineBytes || limited.read > limits.MaxBodyBytes {
			return streamResponse{}, errInvalidStream
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return streamResponse{}, err
		}
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})
			if len(line) == 0 {
				if eventName != "" || data != "" {
					frames++
					if frames > limits.MaxSSEFrames || eventName == "" || data == "" || reducer.consume(eventName, []byte(data)) != nil {
						return streamResponse{}, errInvalidStream
					}
					eventName, data = "", ""
				}
			} else if line[0] != ':' {
				field, value, found := bytes.Cut(line, []byte{':'})
				if !found {
					return streamResponse{}, errInvalidStream
				}
				value = bytes.TrimPrefix(value, []byte{' '})
				switch string(field) {
				case "event":
					if eventName != "" {
						return streamResponse{}, errInvalidStream
					}
					eventName = string(value)
				case "data":
					if data != "" {
						return streamResponse{}, errInvalidStream
					}
					data = string(value)
				default:
					return streamResponse{}, errInvalidStream
				}
			}
		}
		if errors.Is(err, io.EOF) {
			if eventName != "" || data != "" || limited.read > limits.MaxBodyBytes {
				return streamResponse{}, errInvalidStream
			}
			break
		}
	}
	return reducer.finish()
}

type countingReader struct {
	reader io.Reader
	read   int64
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	count, err := reader.reader.Read(buffer)
	reader.read += int64(count)
	return count, err
}

func (reducer *streamReducer) consume(eventName string, data []byte) error {
	if reducer.stopped {
		return errInvalidStream
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Type == "" || envelope.Type != eventName {
		return errInvalidStream
	}
	switch envelope.Type {
	case "ping":
		return nil
	case "message_start":
		if reducer.started {
			return errInvalidStream
		}
		var frame struct {
			Message struct {
				ID      string          `json:"id"`
				Type    string          `json:"type"`
				Role    string          `json:"role"`
				Model   string          `json:"model"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Message.ID == "" || frame.Message.Type != "message" ||
			frame.Message.Role != "assistant" || strings.TrimSpace(frame.Message.Model) == "" || !emptyJSONArray(frame.Message.Content) {
			return errInvalidStream
		}
		reducer.started = true
		reducer.model = frame.Message.Model
	case "content_block_start":
		if !reducer.started || reducer.active >= 0 || reducer.deltaSeen {
			return errInvalidStream
		}
		var frame struct {
			Index int `json:"index"`
			Block struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				Thinking  string          `json:"thinking"`
				Signature string          `json:"signature"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
			} `json:"content_block"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Index != len(reducer.blocks) {
			return errInvalidStream
		}
		block := responseBlock{Type: frame.Block.Type, Text: frame.Block.Text, Thinking: frame.Block.Thinking, Signature: frame.Block.Signature, ID: frame.Block.ID, Name: frame.Block.Name, Input: append(json.RawMessage(nil), frame.Block.Input...)}
		switch block.Type {
		case "text":
		case "thinking":
		case "tool_use":
			if block.ID == "" || block.Name == "" || !jsonObject(block.Input) {
				return errInvalidStream
			}
		default:
			return errInvalidStream
		}
		reducer.blocks = append(reducer.blocks, block)
		reducer.active = frame.Index
	case "content_block_delta":
		if reducer.active < 0 {
			return errInvalidStream
		}
		var frame struct {
			Index int `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Index != reducer.active {
			return errInvalidStream
		}
		block := &reducer.blocks[frame.Index]
		switch frame.Delta.Type {
		case "text_delta":
			if block.Type != "text" {
				return errInvalidStream
			}
			block.Text += frame.Delta.Text
		case "thinking_delta":
			if block.Type != "thinking" {
				return errInvalidStream
			}
			block.Thinking += frame.Delta.Thinking
		case "signature_delta":
			if block.Type != "thinking" || block.Signature != "" || frame.Delta.Signature == "" {
				return errInvalidStream
			}
			block.Signature = frame.Delta.Signature
		case "input_json_delta":
			if block.Type != "tool_use" {
				return errInvalidStream
			}
			block.jsonDelta.WriteString(frame.Delta.PartialJSON)
		default:
			return errInvalidStream
		}
	case "content_block_stop":
		var frame struct {
			Index int `json:"index"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Index != reducer.active {
			return errInvalidStream
		}
		block := &reducer.blocks[frame.Index]
		if block.stopped {
			return errInvalidStream
		}
		if block.Type == "tool_use" && block.jsonDelta.Len() > 0 {
			if !emptyJSONObject(block.Input) || !jsonObject([]byte(block.jsonDelta.String())) {
				return errInvalidStream
			}
			block.Input = json.RawMessage(block.jsonDelta.String())
		}
		block.stopped = true
		reducer.active = -1
	case "message_delta":
		if reducer.active >= 0 || reducer.deltaSeen || len(reducer.blocks) == 0 {
			return errInvalidStream
		}
		var frame struct {
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Delta.StopReason == "" {
			return errInvalidStream
		}
		for index := range reducer.blocks {
			if !reducer.blocks[index].stopped {
				return errInvalidStream
			}
		}
		reducer.stopReason = frame.Delta.StopReason
		reducer.deltaSeen = true
	case "message_stop":
		if !reducer.deltaSeen || reducer.active >= 0 {
			return errInvalidStream
		}
		reducer.stopped = true
	default:
		return errInvalidStream
	}
	return nil
}

func (reducer *streamReducer) finish() (streamResponse, error) {
	if !reducer.started || !reducer.stopped || reducer.stopReason == "" {
		return streamResponse{}, errInvalidStream
	}
	return streamResponse{Model: reducer.model, Blocks: reducer.blocks, StopReason: reducer.stopReason}, nil
}

func jsonObject(raw []byte) bool {
	var value map[string]json.RawMessage
	return len(raw) != 0 && json.Unmarshal(raw, &value) == nil && value != nil
}

func emptyJSONObject(raw []byte) bool {
	var value map[string]json.RawMessage
	return json.Unmarshal(raw, &value) == nil && len(value) == 0
}

func emptyJSONArray(raw []byte) bool {
	var value []json.RawMessage
	return len(raw) != 0 && raw[0] == '[' && json.Unmarshal(raw, &value) == nil && len(value) == 0
}
