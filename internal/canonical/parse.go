package canonical

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

type InvalidRequestError struct{}

func (*InvalidRequestError) Error() string { return "invalid request" }

func (*InvalidRequestError) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"invalid_request_error","message":"invalid request"}`), nil
}

func invalidRequest() error { return &InvalidRequestError{} }

type inboundRequest struct {
	Model           json.RawMessage `json:"model"`
	Stream          json.RawMessage `json:"stream"`
	System          json.RawMessage `json:"system"`
	Messages        json.RawMessage `json:"messages"`
	Tools           json.RawMessage `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	MaxTokens       json.RawMessage `json:"max_tokens"`
	MaxOutputTokens json.RawMessage `json:"max_output_tokens"`
	Temperature     json.RawMessage `json:"temperature"`
	TopP            json.RawMessage `json:"top_p"`
	Stop            json.RawMessage `json:"stop"`
	StopSequences   json.RawMessage `json:"stop_sequences"`
	Thinking        json.RawMessage `json:"thinking"`
	OutputConfig    json.RawMessage `json:"output_config"`
}

func ParseAnthropic(data []byte, sessionID string) (Request, Diagnostics, error) {
	var diagnostics Diagnostics
	if len(data) == 0 || rejectDuplicateKeys(data) != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	var wire inboundRequest
	if err := json.Unmarshal(data, &wire); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	var request Request
	if err := requiredString(wire.Model, &request.Model); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	request.SessionID = sessionID
	request.ParallelToolCalls = true
	request.ToolChoice = ToolChoice{Kind: ToolChoiceAuto}
	if len(wire.Stream) != 0 {
		if isJSONNull(wire.Stream) || json.Unmarshal(wire.Stream, &request.Stream) != nil {
			return Request{}, diagnostics, invalidRequest()
		}
	}
	if err := parseSystem(wire.System, &request, &diagnostics); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := parseMessages(wire.Messages, &request, &diagnostics); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := parseTools(wire.Tools, &request, &diagnostics); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := parseToolChoice(wire.ToolChoice, &request); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := optionalInt(wire.MaxTokens, &request.MaxTokens); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := optionalInt(wire.MaxOutputTokens, &request.MaxOutputTokens); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := optionalFloat(wire.Temperature, &request.Temperature); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := optionalFloat(wire.TopP, &request.TopP); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := parseStops(wire.StopSequences, wire.Stop, &request); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	if err := parseEffort(wire.OutputConfig, wire.Thinking, &request); err != nil {
		return Request{}, diagnostics, invalidRequest()
	}
	return request, diagnostics, nil
}

func rejectDuplicateKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := scanJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON")
	}
	return nil
}

func scanJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("invalid object key")
			}
			if _, exists := seen[key]; exists {
				return errors.New("duplicate object key")
			}
			seen[key] = struct{}{}
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := scanJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	default:
		return errors.New("unexpected delimiter")
	}
}

func requiredString(raw json.RawMessage, target *string) error {
	if len(raw) == 0 || json.Unmarshal(raw, target) != nil || strings.TrimSpace(*target) == "" {
		return errors.New("required string")
	}
	return nil
}

func parseSystem(raw json.RawMessage, request *Request, diagnostics *Diagnostics) error {
	if len(raw) == 0 {
		return nil
	}
	if isJSONNull(raw) {
		return errors.New("invalid system")
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		request.System = append(request.System, text)
		return nil
	}
	var blocks []struct {
		Type         string          `json:"type"`
		Text         json.RawMessage `json:"text"`
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if json.Unmarshal(raw, &blocks) != nil || blocks == nil {
		return errors.New("invalid system")
	}
	for _, block := range blocks {
		if block.Type != "text" {
			return errors.New("invalid system block")
		}
		var value string
		if strictString(block.Text, &value) != nil {
			return errors.New("invalid system text")
		}
		request.System = append(request.System, value)
		if len(block.CacheControl) != 0 {
			diagnostics.DroppedCacheControl = true
		}
	}
	return nil
}

func parseMessages(raw json.RawMessage, request *Request, diagnostics *Diagnostics) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("messages required")
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &messages) != nil || messages == nil {
		return errors.New("invalid messages")
	}
	for _, message := range messages {
		if message.Role == "system" {
			if len(message.Content) == 0 {
				return errors.New("system message content required")
			}
			if err := parseSystem(message.Content, request, diagnostics); err != nil {
				return errors.New("invalid system message")
			}
			continue
		}
		if message.Role != "user" && message.Role != "assistant" {
			return errors.New("invalid role")
		}
		parsed := Message{Role: message.Role}
		var text string
		if strictString(message.Content, &text) == nil {
			parsed.Parts = []Part{{Kind: PartText, Text: text}}
		} else {
			var blocks []json.RawMessage
			if json.Unmarshal(message.Content, &blocks) != nil || blocks == nil {
				return errors.New("invalid content")
			}
			for _, block := range blocks {
				part, keep, err := parsePart(block, diagnostics)
				if err != nil {
					return err
				}
				if keep {
					if !partAllowedForRole(message.Role, part.Kind) {
						return errors.New("content block is invalid for role")
					}
					parsed.Parts = append(parsed.Parts, part)
				}
			}
		}
		request.Messages = append(request.Messages, parsed)
	}
	return validateToolLinkage(request.Messages)
}

func parsePart(raw json.RawMessage, diagnostics *Diagnostics) (Part, bool, error) {
	var header struct {
		Type         string          `json:"type"`
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if json.Unmarshal(raw, &header) != nil || header.Type == "" {
		return Part{}, false, errors.New("invalid content block")
	}
	if len(header.CacheControl) != 0 {
		diagnostics.DroppedCacheControl = true
	}
	switch header.Type {
	case "text":
		var block struct {
			Text json.RawMessage `json:"text"`
		}
		var text string
		if json.Unmarshal(raw, &block) != nil || strictString(block.Text, &text) != nil {
			return Part{}, false, errors.New("invalid text block")
		}
		return Part{Kind: PartText, Text: text}, true, nil
	case "image":
		var block struct {
			Source struct {
				Type      string          `json:"type"`
				URL       json.RawMessage `json:"url"`
				MediaType json.RawMessage `json:"media_type"`
				Data      json.RawMessage `json:"data"`
			} `json:"source"`
		}
		if json.Unmarshal(raw, &block) != nil {
			return Part{}, false, errors.New("invalid image block")
		}
		image := Image{}
		switch block.Source.Type {
		case "url":
			if requiredString(block.Source.URL, &image.URL) != nil {
				return Part{}, false, errors.New("invalid image URL")
			}
		case "base64":
			if requiredString(block.Source.MediaType, &image.MediaType) != nil || requiredString(block.Source.Data, &image.Data) != nil {
				return Part{}, false, errors.New("invalid image data")
			}
		default:
			return Part{}, false, errors.New("unsupported image source")
		}
		return Part{Kind: PartImage, Image: image}, true, nil
	case "tool_use":
		var block struct {
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(raw, &block) != nil || strings.TrimSpace(block.ID) == "" || strings.TrimSpace(block.Name) == "" || !validJSONObject(block.Input) {
			return Part{}, false, errors.New("invalid tool use")
		}
		return Part{Kind: PartToolUse, ToolUseID: block.ID, ToolName: block.Name, ToolInput: compactJSON(block.Input)}, true, nil
	case "tool_result":
		var block struct {
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &block) != nil || strings.TrimSpace(block.ToolUseID) == "" || len(block.Content) == 0 || !validJSONValue(block.Content) {
			return Part{}, false, errors.New("invalid tool result")
		}
		var text string
		if json.Unmarshal(block.Content, &text) == nil {
			return Part{Kind: PartToolResult, ToolUseID: block.ToolUseID, ToolResult: json.RawMessage(strconvQuote(text))}, true, nil
		}
		return Part{Kind: PartToolResult, ToolUseID: block.ToolUseID, ToolResult: compactJSON(block.Content)}, true, nil
	case "thinking":
		var block struct {
			Thinking  json.RawMessage `json:"thinking"`
			Signature json.RawMessage `json:"signature"`
		}
		var thinking, signature string
		if json.Unmarshal(raw, &block) != nil || strictString(block.Thinking, &thinking) != nil {
			return Part{}, false, errors.New("invalid thinking")
		}
		if len(block.Signature) != 0 && strictString(block.Signature, &signature) != nil {
			return Part{}, false, errors.New("invalid thinking")
		}
		return Part{Kind: PartReasoning, Text: thinking, Signature: signature}, true, nil
	case "document":
		diagnostics.DroppedDocument = true
		return Part{}, false, nil
	case "redacted_thinking":
		diagnostics.DroppedRedactedThinking = true
		return Part{}, false, nil
	default:
		return Part{}, false, errors.New("unsupported content block")
	}
}

func parseTools(raw json.RawMessage, request *Request, diagnostics *Diagnostics) error {
	if len(raw) == 0 {
		return nil
	}
	var tools []struct {
		Name         string          `json:"name"`
		Description  json.RawMessage `json:"description"`
		InputSchema  json.RawMessage `json:"input_schema"`
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if json.Unmarshal(raw, &tools) != nil || tools == nil {
		return errors.New("invalid tools")
	}
	seen := map[string]struct{}{}
	for _, tool := range tools {
		if strings.TrimSpace(tool.Name) == "" || !validJSONObject(tool.InputSchema) {
			return errors.New("invalid tool")
		}
		if _, exists := seen[tool.Name]; exists {
			return errors.New("duplicate tool")
		}
		var description string
		if len(tool.Description) != 0 && strictString(tool.Description, &description) != nil {
			return errors.New("invalid tool description")
		}
		seen[tool.Name] = struct{}{}
		request.Tools = append(request.Tools, Tool{Name: tool.Name, Description: description, InputSchema: compactJSON(tool.InputSchema)})
		if len(tool.CacheControl) != 0 {
			diagnostics.DroppedCacheControl = true
		}
	}
	return nil
}

func parseToolChoice(raw json.RawMessage, request *Request) error {
	if len(raw) == 0 {
		return nil
	}
	var choice struct {
		Type                   string          `json:"type"`
		Name                   json.RawMessage `json:"name"`
		DisableParallelToolUse json.RawMessage `json:"disable_parallel_tool_use"`
	}
	if json.Unmarshal(raw, &choice) != nil || choice.Type == "" {
		return errors.New("invalid tool choice")
	}
	if len(choice.DisableParallelToolUse) != 0 {
		var disabled bool
		if json.Unmarshal(choice.DisableParallelToolUse, &disabled) != nil {
			return errors.New("invalid parallel tool choice")
		}
		request.ParallelToolCalls = !disabled
	}
	switch choice.Type {
	case "auto":
		request.ToolChoice = ToolChoice{Kind: ToolChoiceAuto}
	case "none":
		request.ToolChoice = ToolChoice{Kind: ToolChoiceNone}
	case "any":
		request.ToolChoice = ToolChoice{Kind: ToolChoiceRequired}
	case "tool":
		var name string
		if requiredString(choice.Name, &name) != nil {
			return errors.New("invalid named tool choice")
		}
		request.ToolChoice = ToolChoice{Kind: ToolChoiceNamed, Name: name}
	default:
		request.ToolChoice = ToolChoice{Kind: ToolChoiceAuto}
	}
	return nil
}

func parseEffort(outputConfig, thinking json.RawMessage, request *Request) error {
	if len(outputConfig) != 0 {
		if isJSONNull(outputConfig) {
			return errors.New("invalid output config")
		}
		var config struct {
			Effort json.RawMessage `json:"effort"`
		}
		if json.Unmarshal(outputConfig, &config) != nil {
			return errors.New("invalid output config")
		}
		if len(config.Effort) != 0 {
			var effort string
			if json.Unmarshal(config.Effort, &effort) != nil {
				return errors.New("invalid effort")
			}
			normalized, ok := normalizeEffort(effort)
			if !ok {
				return errors.New("unknown effort")
			}
			request.Effort = normalized
			return nil
		}
	}
	if len(thinking) == 0 {
		return nil
	}
	if isJSONNull(thinking) {
		return errors.New("invalid thinking")
	}
	var value struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(thinking, &value) != nil {
		return errors.New("invalid thinking")
	}
	switch value.Type {
	case "adaptive", "enabled":
		request.Effort = EffortMedium
	case "disabled":
		request.Effort = EffortNone
	default:
		return errors.New("invalid thinking type")
	}
	return nil
}

func normalizeEffort(value string) (Effort, bool) {
	switch value {
	case "none":
		return EffortNone, true
	case "low":
		return EffortLow, true
	case "medium":
		return EffortMedium, true
	case "high":
		return EffortHigh, true
	case "xhigh":
		return EffortXHigh, true
	case "max":
		return EffortMax, true
	default:
		return EffortNone, false
	}
}

func optionalInt(raw json.RawMessage, target **int64) error {
	if len(raw) == 0 {
		return nil
	}
	if isJSONNull(raw) {
		return errors.New("invalid integer")
	}
	var value int64
	if json.Unmarshal(raw, &value) != nil || value < 0 {
		return errors.New("invalid integer")
	}
	*target = &value
	return nil
}

func optionalFloat(raw json.RawMessage, target **float64) error {
	if len(raw) == 0 {
		return nil
	}
	if isJSONNull(raw) {
		return errors.New("invalid number")
	}
	var value float64
	if json.Unmarshal(raw, &value) != nil {
		return errors.New("invalid number")
	}
	*target = &value
	return nil
}

func parseStops(primary, fallback json.RawMessage, request *Request) error {
	raw := primary
	if len(raw) == 0 {
		raw = fallback
	}
	if len(raw) == 0 {
		return nil
	}
	if isJSONNull(raw) {
		return errors.New("invalid stops")
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		request.StopSequences = []string{one}
		return nil
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return errors.New("invalid stops")
	}
	for _, value := range values {
		var stop string
		if strictString(value, &stop) != nil {
			return errors.New("invalid stops")
		}
		request.StopSequences = append(request.StopSequences, stop)
	}
	return nil
}

func strictString(raw json.RawMessage, target *string) error {
	if len(raw) == 0 || isJSONNull(raw) || json.Unmarshal(raw, target) != nil {
		return errors.New("invalid string")
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func validJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) != 0 && !bytes.Equal(trimmed, []byte("null")) && json.Valid(trimmed)
}

func validJSONObject(raw json.RawMessage) bool {
	if !validJSONValue(raw) {
		return false
	}
	var object map[string]json.RawMessage
	return json.Unmarshal(raw, &object) == nil && object != nil
}

func partAllowedForRole(role string, kind PartKind) bool {
	switch kind {
	case PartText:
		return true
	case PartImage, PartToolResult:
		return role == "user"
	case PartToolUse, PartReasoning:
		return role == "assistant"
	default:
		return false
	}
}

func validateToolLinkage(messages []Message) error {
	uses := make(map[string]struct{})
	results := make(map[string]struct{})
	for _, message := range messages {
		for _, part := range message.Parts {
			switch part.Kind {
			case PartToolUse:
				if _, exists := uses[part.ToolUseID]; exists {
					return errors.New("duplicate tool use id")
				}
				uses[part.ToolUseID] = struct{}{}
			case PartToolResult:
				if _, exists := uses[part.ToolUseID]; !exists {
					return errors.New("unknown tool result id")
				}
				if _, exists := results[part.ToolUseID]; exists {
					return errors.New("duplicate tool result")
				}
				results[part.ToolUseID] = struct{}{}
			}
		}
	}
	return nil
}

func compactJSON(raw json.RawMessage) json.RawMessage {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
