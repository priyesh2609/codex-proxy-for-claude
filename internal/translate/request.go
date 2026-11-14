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

// responseReasoning.Summary is omitted only for disabled thinking (F-102);
// every other request sends "auto" exactly as before.
type responseReasoning struct {
	Effort  canonical.Effort `json:"effort"`
	Summary string           `json:"summary,omitempty"`
}

// reasoningEffortOrder ranks every effort a Codex catalogue may publish
// (codex.knownReasoningEffort), lowest first.
var reasoningEffortOrder = []canonical.Effort{"none", "minimal", canonical.EffortLow, canonical.EffortMedium, canonical.EffortHigh, canonical.EffortXHigh, canonical.EffortMax, "ultra"}

// lowestReasoningEffort returns the lowest effort in a target's published
// list whatever its order: ["high","minimal","low"] gives "minimal", Sol's
// ["low",...,"ultra"] gives "low". An empty or unrecognized list gives
// EffortNone, which omits the reasoning field (the model default applies).
func lowestReasoningEffort(published []string) canonical.Effort {
	for _, effort := range reasoningEffortOrder {
		for _, candidate := range published {
			if candidate == string(effort) {
				return effort
			}
		}
	}
	return canonical.EffortNone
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

// responseFunctionOutput.Output is a string, or a []responseContent of
// input_text/input_image items when the tool result carries an image.
type responseFunctionOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"`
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
	include := []string{"reasoning.encrypted_content"}
	effort := request.Effort
	if request.ThinkingDisabled {
		// F-102: no summary and no encrypted reasoning leaves the response
		// nothing to emit as a thinking block, and an implicit effort becomes
		// the target's lowest published one (Sol: "low") instead of the model
		// default. Encrypted continuity is not needed: no block carries it.
		include = []string{}
		if effort == canonical.EffortNone {
			effort = lowestReasoningEffort(context.Model.ReasoningEfforts)
		}
		if effort != canonical.EffortNone {
			reasoning = &responseReasoning{Effort: effort}
		}
	} else if effort != canonical.EffortNone {
		reasoning = &responseReasoning{Effort: effort, Summary: "auto"}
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
		Include: include,
	}
	body, err := json.Marshal(bodyObject)
	if err != nil {
		return Translation{}, errors.New("encode upstream request")
	}
	prefix, err := marshalPrefix(instructions, input, tools, effort, context.ResolvedServiceTier)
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
				input = append(input, responseFunctionOutput{Type: "function_call_output", CallID: part.ToolUseID, Output: toolResultOutput(part, !context.Model.ImageInputUnsupported)})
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

// ToolResultErrorMarker is the first line of a function_call_output whose
// Anthropic tool_result had `"is_error":true`: Responses has no error flag on
// function_call_output, so the MCP error_tool result
// "LV-ERR-77: simulated failure" reaches Codex as
// "[tool_result is_error=true]\nLV-ERR-77: simulated failure".
const ToolResultErrorMarker = "[tool_result is_error=true]"

// OmittedToolResultImage replaces a tool-result image Codex could reject.
const OmittedToolResultImage = "[image omitted: only PNG, JPEG, GIF, or WebP base64 images and http(s) URLs can be forwarded]"

// OmittedToolResultImageForTextModel replaces every tool-result image when the
// target's catalogue entry lacks image input (R2-6).
const OmittedToolResultImageForTextModel = "[image omitted: the selected model does not accept image input]"

// toolResultOutput renders one tool result the way the Codex CLI renders its
// own MCP and view_image results (F-105):
//
//   - Without an image the output is one plain string: text items joined with
//     "\n" in order, verbatim (no JSON envelope, no HTML escaping). MCP
//     multi_content n=3 becomes "part-1\npart-2\npart-3"; html_snippet's 21
//     characters `<div class="lv">&amp;` stay those 21 characters.
//   - With an image the output is a content array: an input_text item per text
//     item and an input_image item per image, in order. A Read of a 52,548-byte
//     PNG then costs Codex image tokens instead of 70,064 characters of base64
//     text (live before the fix: 65,510 input tokens versus 18,110 without it).
//
// is_error adds ToolResultErrorMarker as the first line (string) or first
// item (array). An image whose media type or encoding Codex could reject is
// never forwarded: one upstream 400 would fail every later turn of the
// conversation, because each request replays the whole history. It becomes
// OmittedToolResultImage text instead, which also keeps a 600 KB BMP from
// adding ~800K characters of base64 to every later request. For the same
// reason a target whose catalogue lacks image input (imagesAllowed false)
// gets OmittedToolResultImageForTextModel for every image: a Read of a PNG
// followed by a switch to a text-only model would otherwise be a 400 on each
// later turn until compaction (R2-6); before F-105 it was base64 text.
func toolResultOutput(part canonical.Part, imagesAllowed bool) any {
	items := make([]responseContent, 0, len(part.ToolResultContent)+1)
	text := func(value string) responseContent {
		return responseContent{Type: "input_text", Text: &value}
	}
	if part.ToolResultIsError {
		items = append(items, text(ToolResultErrorMarker))
	}
	images := false
	for _, item := range part.ToolResultContent {
		if item.Kind != canonical.PartImage {
			items = append(items, text(item.Text))
			continue
		}
		if !imagesAllowed {
			items = append(items, text(OmittedToolResultImageForTextModel))
			continue
		}
		url, ok := toolResultImageURL(item.Image)
		if !ok {
			items = append(items, text(OmittedToolResultImage))
			continue
		}
		items = append(items, responseContent{Type: "input_image", ImageURL: &url})
		images = true
	}
	if images {
		return items
	}
	texts := make([]string, len(items))
	for index, item := range items {
		texts[index] = *item.Text
	}
	return strings.Join(texts, "\n")
}

// toolResultImageURL accepts exactly the image inputs the Responses API
// documents: an http(s) URL, or a PNG, JPEG, GIF, or WebP data URL whose
// payload is non-empty padded standard base64. The check is one pass over the
// bytes with no decoding or allocation.
func toolResultImageURL(image canonical.Image) (string, bool) {
	if image.URL != "" {
		lower := strings.ToLower(image.URL)
		if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
			return image.URL, true
		}
		return "", false
	}
	switch image.MediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return "", false
	}
	if !paddedStandardBase64(image.Data) {
		return "", false
	}
	return "data:" + image.MediaType + ";base64," + image.Data, true
}

func paddedStandardBase64(data string) bool {
	if data == "" || len(data)%4 != 0 {
		return false
	}
	last := len(data) - 1
	for index := 0; index < len(data); index++ {
		switch character := data[index]; {
		case character >= 'A' && character <= 'Z', character >= 'a' && character <= 'z', character >= '0' && character <= '9', character == '+', character == '/':
		case character == '=' && (index == last || (index == last-1 && data[last] == '=')):
		default:
			return false
		}
	}
	return true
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
