package canonical

import "encoding/json"

type Effort string

const (
	EffortNone   Effort = ""
	EffortLow    Effort = "low"
	EffortMedium Effort = "medium"
	EffortHigh   Effort = "high"
	EffortXHigh  Effort = "xhigh"
	EffortMax    Effort = "max"
)

type ServiceTier string

const (
	ServiceTierDefault  ServiceTier = "default"
	ServiceTierPriority ServiceTier = "priority"
)

type PartKind string

const (
	PartText       PartKind = "text"
	PartImage      PartKind = "image"
	PartToolUse    PartKind = "tool_use"
	PartToolResult PartKind = "tool_result"
	PartReasoning  PartKind = "reasoning"
)

type Image struct {
	URL       string
	MediaType string
	Data      string
}

type Part struct {
	Kind      PartKind
	Text      string
	Image     Image
	ToolUseID string
	ToolName  string
	ToolInput json.RawMessage
	// ToolResultContent is a tool_result's content in client order: PartText
	// items (text blocks verbatim; any other kept block or non-array content
	// as its compact JSON text, a document as OmittedToolResultDocument) and
	// PartImage items.
	ToolResultContent []Part
	// ToolResultIsError is true only for a literal `"is_error":true`.
	ToolResultIsError bool
	Signature         string
}

type Message struct {
	Role  string
	Parts []Part
}

type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

type ToolChoiceKind string

const (
	ToolChoiceAuto     ToolChoiceKind = "auto"
	ToolChoiceNone     ToolChoiceKind = "none"
	ToolChoiceRequired ToolChoiceKind = "required"
	ToolChoiceNamed    ToolChoiceKind = "named"
)

type ToolChoice struct {
	Kind ToolChoiceKind
	Name string
}

type Request struct {
	Model           string
	Stream          bool
	System          []string
	Messages        []Message
	Tools           []Tool
	ToolChoice      ToolChoice
	MaxTokens       *int64
	MaxOutputTokens *int64
	Temperature     *float64
	TopP            *float64
	StopSequences   []string
	Effort          Effort
	// ThinkingDisabled records `thinking:{"type":"disabled"}`, also next to an
	// explicit output_config effort (which still sets Effort).
	ThinkingDisabled  bool
	SessionID         string
	ParallelToolCalls bool
}

type ModelMetadata struct {
	MaxInputTokens   int64
	MaxOutputTokens  int64
	MaxContextTokens int64
	ResponsesLite    bool
	// ReasoningEfforts is the target's published effort list (borrowed from
	// the catalogue snapshot; never modified). Nil when unknown.
	ReasoningEfforts []string
	// ImageInputUnsupported is true only when the target's catalogue entry
	// lacks image input; the zero value (also "unknown") forwards images.
	ImageInputUnsupported bool
}

type PipelineContext struct {
	Subscription        string
	KeyID               string
	DropContinuity      bool
	PromptCacheKey      string
	SessionID           string
	ResolvedModel       string
	ResolvedServiceTier ServiceTier
	Model               ModelMetadata
	OneMillionEligible  bool
}

type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens,omitempty"`
	ReasoningTokens  int64 `json:"-"`
}

type ProviderUsage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
}

type EventKind string

const (
	EventMessageStart EventKind = "message_start"
	EventBlockStart   EventKind = "content_block_start"
	EventBlockDelta   EventKind = "content_block_delta"
	EventBlockStop    EventKind = "content_block_stop"
	EventMessageDelta EventKind = "message_delta"
	EventMessageStop  EventKind = "message_stop"
)

type Event struct {
	Kind         EventKind
	MessageID    string
	Model        string
	Index        int
	BlockType    string
	Text         string
	Signature    string
	ToolUseID    string
	ToolName     string
	JSONDelta    string
	StopReason   string
	Usage        Usage
	RawUsage     ProviderUsage
	UsagePresent bool
}

type Diagnostics struct {
	DroppedDocument         bool
	DroppedRedactedThinking bool
	DroppedCacheControl     bool
	// DroppedSystemBlock reports a skipped non-text system block (unknown
	// type or malformed tool_addition); its content is never kept (F-304).
	DroppedSystemBlock bool
}
