package translate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"codex-proxy-for-claude/internal/canonical"
)

var invalidToolNameCharacters = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

const ThinkingContinuityMissDiagnostic = "thinking_continuity_miss"

type ToolNameMap struct {
	forward map[string]string
	reverse map[string]string
}

func NewToolNameMap(reverse map[string]string) ToolNameMap {
	names := ToolNameMap{forward: make(map[string]string, len(reverse)), reverse: make(map[string]string, len(reverse))}
	for upstream, original := range reverse {
		names.reverse[upstream] = original
		names.forward[original] = upstream
	}
	return names
}

func (names ToolNameMap) Restore(upstream string) string {
	if original, ok := names.reverse[upstream]; ok {
		return original
	}
	return upstream
}

func (names ToolNameMap) Resolve(upstream string) (string, bool) {
	original, ok := names.reverse[upstream]
	return original, ok
}

type Translation struct {
	Body           []byte
	PrefixSHA      string
	PromptCacheKey string
	SessionID      string
	ToolNames      ToolNameMap
	Diagnostics    []string
}

func (Translation) String() string   { return "[REDACTED_TRANSLATION]" }
func (Translation) GoString() string { return "[REDACTED_TRANSLATION]" }
func (Translation) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED_TRANSLATION]"`), nil
}

type responseRequest struct {
	Model             string                `json:"model"`
	Stream            bool                  `json:"stream"`
	Instructions      *string               `json:"instructions,omitempty"`
	Input             []any                 `json:"input"`
	Tools             []responseTool        `json:"tools,omitempty"`
	ToolChoice        any                   `json:"tool_choice"`
	Reasoning         *responseReasoning    `json:"reasoning,omitempty"`
	ServiceTier       canonical.ServiceTier `json:"service_tier,omitempty"`
	PromptCacheKey    string                `json:"prompt_cache_key"`
	ParallelToolCalls bool                  `json:"parallel_tool_calls"`
	Store             bool                  `json:"store"`
	Include           []string              `json:"include"`
}

type responseReasoning struct {
	Effort  canonical.Effort `json:"effort"`
	Summary string           `json:"summary"`
}

type responseTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type responseContent struct {
	Type     string  `json:"type"`
	Text     *string `json:"text,omitempty"`
	ImageURL *string `json:"image_url,omitempty"`
}

type responseMessage struct {
	Type    string            `json:"type"`
	Role    string            `json:"role"`
	Content []responseContent `json:"content"`
}

type responseFunctionCall struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Status    string `json:"status"`
}

type responseFunctionOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type responseSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responseReasoningInput struct {
	Type             string            `json:"type"`
	EncryptedContent string            `json:"encrypted_content"`
	Summary          []responseSummary `json:"summary"`
}

func ToResponses(request canonical.Request, context canonical.PipelineContext, store *SigStore, hmacKey []byte) (Translation, error) {
	if strings.TrimSpace(request.Model) == "" || !validSubscription(context.Subscription) {
		return Translation{}, errors.New("invalid request")
	}
	names, err := buildToolNames(request.Tools)
	if err != nil {
		return Translation{}, errors.New("invalid request")
	}
	inputNames := names.withHistorical(request.Messages)
	tools := make([]responseTool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		tools = append(tools, responseTool{Type: "function", Name: names.forward[tool.Name], Description: tool.Description, Parameters: append(json.RawMessage(nil), tool.InputSchema...)})
	}
	input, continuityMiss, err := responseInput(request, inputNames, context, store, hmacKey)
	if err != nil {
		return Translation{}, err
	}
	var instructions *string
	if len(request.System) != 0 {
		joined := strings.Join(request.System, "\n")
		instructions = &joined
	}
	var reasoning *responseReasoning
	if request.Effort != canonical.EffortNone {
		reasoning = &responseReasoning{Effort: request.Effort, Summary: "auto"}
	}
	cacheKey := context.PromptCacheKey
	if cacheKey == "" {
		cacheKey = context.SessionID
	}
	if cacheKey == "" {
		cacheKey = request.SessionID
	}
	if cacheKey == "" {
		digest := sha256.Sum256([]byte(context.KeyID))
		cacheKey = hex.EncodeToString(digest[:])[:12]
	}
	model := context.ResolvedModel
	if model == "" {
		model = request.Model
	}
	parallel := request.ParallelToolCalls && !context.Model.ResponsesLite && !strings.Contains(strings.ToLower(model), "lite")
	bodyObject := responseRequest{
		Model: model, Stream: true, Instructions: instructions, Input: input, Tools: tools,
		ToolChoice: responseToolChoice(request.ToolChoice, names), Reasoning: reasoning,
		ServiceTier:    context.ResolvedServiceTier,
		PromptCacheKey: cacheKey, ParallelToolCalls: parallel, Store: false,
		Include: []string{"reasoning.encrypted_content"},
	}
	body, err := json.Marshal(bodyObject)
	if err != nil {
		return Translation{}, errors.New("encode upstream request")
	}
	prefix, err := marshalPrefix(instructions, input, tools, request.Effort, context.ResolvedServiceTier)
	if err != nil {
		return Translation{}, errors.New("encode request prefix")
	}
	digest := sha256.Sum256(prefix)
	translation := Translation{Body: body, PrefixSHA: hex.EncodeToString(digest[:]), PromptCacheKey: cacheKey, SessionID: cacheKey, ToolNames: names}
	if continuityMiss {
		translation.Diagnostics = []string{ThinkingContinuityMissDiagnostic}
	}
	return translation, nil
}

func marshalPrefix(instructions *string, input []any, tools []responseTool, effort canonical.Effort, serviceTier canonical.ServiceTier) ([]byte, error) {
	prefixObject := struct {
		Instructions *string               `json:"instructions,omitempty"`
		Input        []any                 `json:"input"`
		Tools        []responseTool        `json:"tools,omitempty"`
		Effort       *canonical.Effort     `json:"reasoning_effort,omitempty"`
		ServiceTier  canonical.ServiceTier `json:"service_tier,omitempty"`
	}{Instructions: instructions, Input: input, Tools: tools, ServiceTier: serviceTier}
	if effort != canonical.EffortNone {
		value := effort
		prefixObject.Effort = &value
	}
	return json.Marshal(prefixObject)
}

func buildToolNames(tools []canonical.Tool) (ToolNameMap, error) {
	names := ToolNameMap{forward: make(map[string]string, len(tools)), reverse: make(map[string]string, len(tools))}
	for _, tool := range tools {
		if !names.reserve(tool.Name) {
			return ToolNameMap{}, errors.New("duplicate tool name")
		}
	}
	return names, nil
}

func (names ToolNameMap) withHistorical(messages []canonical.Message) ToolNameMap {
	result := ToolNameMap{forward: make(map[string]string, len(names.forward)), reverse: make(map[string]string, len(names.reverse))}
	for original, upstream := range names.forward {
		result.forward[original] = upstream
	}
	for upstream, original := range names.reverse {
		result.reverse[upstream] = original
	}
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Kind == canonical.PartToolUse {
				result.reserve(part.ToolName)
			}
		}
	}
	return result
}

func (names *ToolNameMap) reserve(original string) bool {
	if _, duplicate := names.forward[original]; duplicate {
		return false
	}
	base := invalidToolNameCharacters.ReplaceAllString(original, "_")
	if base == "" {
		base = "_"
	}
	candidate := base
	for suffix := 2; ; suffix++ {
		if _, exists := names.reverse[candidate]; !exists {
			break
		}
		candidate = base + "_" + strconvItoa(suffix)
	}
	names.forward[original] = candidate
	names.reverse[candidate] = original
	return true
}

func responseInput(request canonical.Request, names ToolNameMap, context canonical.PipelineContext, store *SigStore, hmacKey []byte) ([]any, bool, error) {
	input := make([]any, 0, len(request.Messages))
	continuityMiss := false
	for _, message := range request.Messages {
		var content []responseContent
		flush := func() {
			if len(content) != 0 {
				input = append(input, responseMessage{Type: "message", Role: message.Role, Content: content})
				content = nil
			}
		}
		for _, part := range message.Parts {
			switch part.Kind {
			case canonical.PartText:
				typeName := "input_text"
				if message.Role == "assistant" {
					typeName = "output_text"
				}
				text := part.Text
				content = append(content, responseContent{Type: typeName, Text: &text})
			case canonical.PartImage:
				if message.Role != "user" {
					return nil, false, errors.New("invalid request")
				}
				url := part.Image.URL
				if url == "" {
					url = "data:" + part.Image.MediaType + ";base64," + part.Image.Data
				}
				content = append(content, responseContent{Type: "input_image", ImageURL: &url})
			case canonical.PartToolUse:
				flush()
				name, exists := names.forward[part.ToolName]
				if !exists {
					return nil, false, errors.New("invalid request")
				}
				input = append(input, responseFunctionCall{Type: "function_call", CallID: part.ToolUseID, Name: name, Arguments: string(part.ToolInput), Status: "completed"})
			case canonical.PartToolResult:
				flush()
				var output string
				if json.Unmarshal(part.ToolResult, &output) != nil {
					output = string(part.ToolResult)
				}
				input = append(input, responseFunctionOutput{Type: "function_call_output", CallID: part.ToolUseID, Output: output})
			case canonical.PartReasoning:
				flush()
				encrypted, ok := store.Lookup(part.Signature, context.Subscription, hmacKey, context.DropContinuity)
				if !ok {
					continuityMiss = true
					continue
				}
				reasoning := responseReasoningInput{
					Type: "reasoning", EncryptedContent: string(encrypted), Summary: []responseSummary{},
				}
				zero(encrypted)
				if part.Text != "" {
					reasoning.Summary = []responseSummary{{Type: "summary_text", Text: part.Text}}
				}
				input = append(input, reasoning)
			default:
				return nil, false, errors.New("invalid request")
			}
		}
		flush()
	}
	return input, continuityMiss, nil
}

func responseToolChoice(choice canonical.ToolChoice, names ToolNameMap) any {
	switch choice.Kind {
	case canonical.ToolChoiceNone:
		return "none"
	case canonical.ToolChoiceRequired:
		return "required"
	case canonical.ToolChoiceNamed:
		name, exists := names.forward[choice.Name]
		if !exists {
			return invalidNamedToolChoice{}
		}
		return struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}{Type: "function", Name: name}
	default:
		return "auto"
	}
}

type invalidNamedToolChoice struct{}

func (invalidNamedToolChoice) MarshalJSON() ([]byte, error) {
	return nil, errors.New("invalid request")
}

func strconvItoa(value int) string {
	const digits = "0123456789"
	if value < 10 {
		return string(digits[value])
	}
	buffer := [20]byte{}
	index := len(buffer)
	for value > 0 {
		index--
		buffer[index] = digits[value%10]
		value /= 10
	}
	return string(buffer[index:])
}
