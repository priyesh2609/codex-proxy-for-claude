package translate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sort"
	"strings"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
)

const (
	StreamMalformed = "malformed_stream"
	StreamFailed    = "upstream_failed"
)

type StreamError struct{ kind string }

func (err *StreamError) Error() string {
	if err != nil && err.kind == "failed" {
		return "upstream response failed"
	}
	return "malformed stream"
}

func (err *StreamError) Kind() string {
	if err != nil && err.kind == "failed" {
		return StreamFailed
	}
	return StreamMalformed
}

func streamError(kind string) error { return &StreamError{kind: kind} }

type EventOptions struct {
	ID           func() string
	UnknownEvent func(string)
	ScaleSkipped func()
}

type itemState struct {
	id          string
	kind        string
	outputIndex int
	callID      string
	name        string
	blocks      map[int]*blockState
	done        bool
}

type blockState struct {
	index   int
	kind    string
	text    strings.Builder
	started bool
	stopped bool
}

type EventTranslator struct {
	context      canonical.PipelineContext
	model        string
	names        ToolNameMap
	store        *SigStore
	hmacKey      []byte
	options      EventOptions
	messageID    string
	messageStart bool
	terminal     bool
	nextIndex    int
	items        map[string]*itemState
	outputIDs    map[int]string
	completed    map[string]struct{}
	unknown      map[string]struct{}
	toolSeen     bool
}

func NewEventTranslator(context canonical.PipelineContext, requestedModel string, names ToolNameMap, store *SigStore, hmacKey []byte, options EventOptions) *EventTranslator {
	if options.ID == nil {
		options.ID = generatedMessageID
	}
	return &EventTranslator{
		context: context, model: requestedModel, names: names, store: store,
		hmacKey: append([]byte(nil), hmacKey...), options: options,
		items: make(map[string]*itemState), outputIDs: make(map[int]string),
		completed: make(map[string]struct{}), unknown: make(map[string]struct{}),
	}
}

func (translator *EventTranslator) Consume(frame codex.Frame) ([]canonical.Event, error) {
	if translator == nil || translator.terminal {
		return nil, streamError("ordering")
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if len(frame.Data) == 0 || json.Unmarshal(frame.Data, &envelope) != nil || envelope.Type == "" || (frame.Event != "" && frame.Event != envelope.Type) {
		return nil, streamError("json")
	}
	switch envelope.Type {
	case "response.created":
		return translator.ensureMessageStart(), nil
	case "response.in_progress", "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done", "response.reasoning_summary_text.done", "response.output_text.done", "response.function_call_arguments.done":
		return nil, nil
	case "response.output_item.added":
		return translator.addItem(frame.Data)
	case "response.reasoning_summary_text.delta":
		return translator.delta(frame.Data, "reasoning")
	case "response.output_text.delta":
		return translator.delta(frame.Data, "message")
	case "response.function_call_arguments.delta":
		return translator.delta(frame.Data, "function_call")
	case "response.output_item.done":
		return translator.completeItem(frame.Data)
	case "response.completed":
		return translator.completeResponse(frame.Data, false)
	case "response.incomplete":
		return translator.completeResponse(frame.Data, true)
	case "response.failed", "error":
		translator.terminal = true
		return nil, streamError("failed")
	default:
		if _, seen := translator.unknown[envelope.Type]; !seen {
			translator.unknown[envelope.Type] = struct{}{}
			if translator.options.UnknownEvent != nil {
				translator.options.UnknownEvent(envelope.Type)
			}
		}
		return nil, nil
	}
}

func (translator *EventTranslator) Finish() error {
	if translator == nil || !translator.terminal {
		return streamError("terminal")
	}
	return nil
}

func (translator *EventTranslator) ensureMessageStart() []canonical.Event {
	if translator.messageStart {
		return nil
	}
	translator.messageStart = true
	translator.messageID = translator.options.ID()
	if strings.TrimSpace(translator.messageID) == "" {
		translator.messageID = generatedMessageID()
	}
	return []canonical.Event{{Kind: canonical.EventMessageStart, MessageID: translator.messageID, Model: translator.model}}
}

func (translator *EventTranslator) addItem(data []byte) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex *int `json:"output_index"`
		Item        struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		} `json:"item"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || wire.Item.ID == "" || !validItemKind(wire.Item.Type) {
		return nil, streamError("item")
	}
	if translator.items[wire.Item.ID] != nil || translator.outputIDs[*wire.OutputIndex] != "" {
		return nil, streamError("duplicate")
	}
	if wire.Item.Type == "function_call" && (wire.Item.CallID == "" || wire.Item.Name == "") {
		return nil, streamError("item")
	}
	if wire.Item.Type == "function_call" {
		if _, ok := translator.names.Resolve(wire.Item.Name); !ok {
			return nil, streamError("item")
		}
	}
	state := &itemState{id: wire.Item.ID, kind: wire.Item.Type, outputIndex: *wire.OutputIndex, callID: wire.Item.CallID, name: wire.Item.Name, blocks: make(map[int]*blockState)}
	translator.items[state.id] = state
	translator.outputIDs[state.outputIndex] = state.id
	return translator.ensureMessageStart(), nil
}

func (translator *EventTranslator) delta(data []byte, wantKind string) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex  *int    `json:"output_index"`
		ContentIndex *int    `json:"content_index"`
		SummaryIndex *int    `json:"summary_index"`
		ItemID       string  `json:"item_id"`
		Delta        *string `json:"delta"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || wire.ItemID == "" || wire.Delta == nil {
		return nil, streamError("delta")
	}
	item := translator.items[wire.ItemID]
	if item == nil || item.done || item.kind != wantKind || item.outputIndex != *wire.OutputIndex || translator.outputIDs[*wire.OutputIndex] != wire.ItemID {
		return nil, streamError("ordering")
	}
	partIndex := 0
	if wantKind == "reasoning" {
		if wire.SummaryIndex == nil || *wire.SummaryIndex < 0 {
			return nil, streamError("delta")
		}
		partIndex = *wire.SummaryIndex
	} else if wantKind == "message" {
		if wire.ContentIndex == nil || *wire.ContentIndex < 0 {
			return nil, streamError("delta")
		}
		partIndex = *wire.ContentIndex
	}
	block, events := translator.ensureBlock(item, partIndex)
	block.text.WriteString(*wire.Delta)
	delta := canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, Text: *wire.Delta}
	switch wantKind {
	case "reasoning":
		delta.BlockType = "thinking_delta"
	case "message":
		delta.BlockType = "text_delta"
	case "function_call":
		delta.BlockType = "input_json_delta"
		delta.JSONDelta = *wire.Delta
		delta.Text = ""
	}
	return append(events, delta), nil
}

func (translator *EventTranslator) ensureBlock(item *itemState, partIndex int) (*blockState, []canonical.Event) {
	if block := item.blocks[partIndex]; block != nil {
		return block, nil
	}
	block := &blockState{index: translator.nextIndex, kind: item.kind, started: true}
	translator.nextIndex++
	item.blocks[partIndex] = block
	event := canonical.Event{Kind: canonical.EventBlockStart, Index: block.index}
	switch item.kind {
	case "reasoning":
		event.BlockType = "thinking"
	case "message":
		event.BlockType = "text"
	case "function_call":
		event.BlockType = "tool_use"
		event.ToolUseID = item.callID
		event.ToolName = translator.names.Restore(item.name)
		translator.toolSeen = true
	}
	return block, []canonical.Event{event}
}

func (translator *EventTranslator) completeItem(data []byte) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex *int `json:"output_index"`
		Item        struct {
			ID               string `json:"id"`
			Type             string `json:"type"`
			CallID           string `json:"call_id"`
			Name             string `json:"name"`
			Arguments        string `json:"arguments"`
			EncryptedContent string `json:"encrypted_content"`
			Content          []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
		} `json:"item"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || wire.Item.ID == "" || !validItemKind(wire.Item.Type) {
		return nil, streamError("item")
	}
	if _, exists := translator.completed[wire.Item.ID]; exists {
		return nil, streamError("duplicate")
	}
	item := translator.items[wire.Item.ID]
	if item == nil {
		if translator.outputIDs[*wire.OutputIndex] != "" {
			return nil, streamError("duplicate")
		}
		item = &itemState{id: wire.Item.ID, kind: wire.Item.Type, outputIndex: *wire.OutputIndex, blocks: make(map[int]*blockState)}
		translator.items[item.id] = item
		translator.outputIDs[item.outputIndex] = item.id
	}
	if item.done || item.kind != wire.Item.Type || item.outputIndex != *wire.OutputIndex || translator.outputIDs[*wire.OutputIndex] != wire.Item.ID {
		return nil, streamError("ordering")
	}
	var events []canonical.Event
	events = append(events, translator.ensureMessageStart()...)
	switch wire.Item.Type {
	case "message":
		for contentIndex, content := range wire.Item.Content {
			if content.Type != "output_text" {
				return nil, streamError("item")
			}
			block, starts := translator.ensureBlock(item, contentIndex)
			events = append(events, starts...)
			if block.text.Len() == 0 && content.Text != "" {
				block.text.WriteString(content.Text)
				events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "text_delta", Text: content.Text})
			} else if block.text.String() != content.Text {
				return nil, streamError("item")
			}
		}
	case "function_call":
		if wire.Item.CallID == "" || wire.Item.Name == "" || !validJSONObject(wire.Item.Arguments) {
			return nil, streamError("item")
		}
		if _, ok := translator.names.Resolve(wire.Item.Name); !ok {
			return nil, streamError("item")
		}
		if item.callID != "" && (item.callID != wire.Item.CallID || item.name != wire.Item.Name) {
			return nil, streamError("item")
		}
		item.callID, item.name = wire.Item.CallID, wire.Item.Name
		block, starts := translator.ensureBlock(item, 0)
		events = append(events, starts...)
		if block.text.Len() == 0 && wire.Item.Arguments != "" {
			block.text.WriteString(wire.Item.Arguments)
			events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "input_json_delta", JSONDelta: wire.Item.Arguments})
		} else if block.text.String() != wire.Item.Arguments {
			return nil, streamError("item")
		}
	case "reasoning":
		for summaryIndex, summary := range wire.Item.Summary {
			if summary.Type != "summary_text" {
				return nil, streamError("item")
			}
			block, starts := translator.ensureBlock(item, summaryIndex)
			events = append(events, starts...)
			if block.text.Len() == 0 && summary.Text != "" {
				block.text.WriteString(summary.Text)
				events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "thinking_delta", Text: summary.Text})
			} else if summary.Text != "" && block.text.String() != summary.Text {
				return nil, streamError("item")
			}
		}
		if wire.Item.EncryptedContent != "" {
			signatureIndex := len(wire.Item.Summary) - 1
			if signatureIndex < 0 {
				signatureIndex = highestPartIndex(item.blocks)
			}
			block, starts := translator.ensureBlock(item, signatureIndex)
			events = append(events, starts...)
			if signature, ok := translator.store.Store(translator.context.Subscription, []byte(wire.Item.EncryptedContent), translator.hmacKey); ok {
				events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "signature_delta", Signature: signature})
			}
		}
	}
	partIndexes := make([]int, 0, len(item.blocks))
	for partIndex := range item.blocks {
		partIndexes = append(partIndexes, partIndex)
	}
	sort.Ints(partIndexes)
	for _, partIndex := range partIndexes {
		block := item.blocks[partIndex]
		if !block.stopped {
			block.stopped = true
			events = append(events, canonical.Event{Kind: canonical.EventBlockStop, Index: block.index})
		}
	}
	item.done = true
	translator.completed[item.id] = struct{}{}
	return events, nil
}

func highestPartIndex(blocks map[int]*blockState) int {
	highest := 0
	for index := range blocks {
		if index > highest {
			highest = index
		}
	}
	return highest
}

func (translator *EventTranslator) completeResponse(data []byte, incomplete bool) ([]canonical.Event, error) {
	var wire struct {
		Response struct {
			Status            string          `json:"status"`
			IncompleteDetails json.RawMessage `json:"incomplete_details"`
			Usage             json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &wire) != nil {
		return nil, streamError("terminal")
	}
	if wire.Response.Status == "incomplete" {
		incomplete = true
	}
	for _, item := range translator.items {
		if !item.done {
			return nil, streamError("ordering")
		}
	}
	if incomplete {
		if wire.Response.Status != "" && wire.Response.Status != "incomplete" {
			return nil, streamError("terminal")
		}
	} else if wire.Response.Status != "" && wire.Response.Status != "completed" {
		return nil, streamError("terminal")
	}
	raw, err := parseProviderUsage(wire.Response.Usage)
	if err != nil {
		return nil, streamError("usage")
	}
	mapped := MapUsage(raw, ScaleOptions{RequestedModel: translator.model, Eligible: translator.context.OneMillionEligible, MaxInputTokens: translator.context.Model.MaxInputTokens, OnSkipped: translator.options.ScaleSkipped})
	stop := "end_turn"
	if translator.toolSeen {
		stop = "tool_use"
	} else if incomplete {
		stop = "max_tokens"
	}
	events := translator.ensureMessageStart()
	events = append(events,
		canonical.Event{Kind: canonical.EventMessageDelta, StopReason: stop, Usage: mapped.Client, RawUsage: mapped.Raw},
		canonical.Event{Kind: canonical.EventMessageStop},
	)
	translator.terminal = true
	return events, nil
}

func validItemKind(value string) bool {
	return value == "message" || value == "reasoning" || value == "function_call"
}

func validJSONObject(value string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(value), &object) == nil && object != nil
}

func parseProviderUsage(raw json.RawMessage) (canonical.ProviderUsage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return canonical.ProviderUsage{}, nil
	}
	var wire struct {
		InputTokens  json.RawMessage `json:"input_tokens"`
		OutputTokens json.RawMessage `json:"output_tokens"`
		CachedTokens json.RawMessage `json:"cached_tokens"`
		CacheWrite   json.RawMessage `json:"cache_write_tokens"`
		InputDetails struct {
			CachedTokens json.RawMessage `json:"cached_tokens"`
			CacheWrite   json.RawMessage `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails struct {
			Reasoning json.RawMessage `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return canonical.ProviderUsage{}, errors.New("invalid usage")
	}
	values := []*json.RawMessage{&wire.InputTokens, &wire.OutputTokens, &wire.CachedTokens, &wire.CacheWrite, &wire.InputDetails.CachedTokens, &wire.InputDetails.CacheWrite, &wire.OutputDetails.Reasoning}
	parsed := make([]int64, len(values))
	for index, value := range values {
		number, err := safeUsageNumber(*value)
		if err != nil {
			return canonical.ProviderUsage{}, err
		}
		parsed[index] = number
	}
	read := parsed[2]
	if len(wire.InputDetails.CachedTokens) != 0 {
		read = parsed[4]
	}
	write := parsed[3]
	if len(wire.InputDetails.CacheWrite) != 0 {
		write = parsed[5]
	}
	return canonical.ProviderUsage{InputTokens: parsed[0], OutputTokens: parsed[1], CacheReadTokens: read, CacheWriteTokens: write, ReasoningTokens: parsed[6]}, nil
}

func safeUsageNumber(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	text := string(raw)
	if strings.ContainsAny(text, ".eE") {
		return 0, errors.New("invalid usage number")
	}
	value, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return 0, errors.New("invalid usage number")
	}
	if value.Sign() < 0 {
		return 0, nil
	}
	if !value.IsInt64() {
		return math.MaxInt64, nil
	}
	return value.Int64(), nil
}

func generatedMessageID() string {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return "msg_000000000000000000000000"
	}
	return "msg_" + hex.EncodeToString(value)
}
