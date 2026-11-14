package translate

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/transition"
)

const (
	StreamMalformed        = "malformed_stream"
	StreamFailed           = "upstream_failed"
	UnknownEventDiagnostic = "unknown_response_event"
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

func (err *StreamError) Code() string {
	if err == nil {
		return "translator_malformed_stream"
	}
	switch err.kind {
	case "delta", "duplicate", "failed", "item", "json", "marker", "ordering", "part", "terminal", "usage":
		return "translator_" + err.kind
	default:
		return "translator_malformed_stream"
	}
}

func streamError(kind string) error { return &StreamError{kind: kind} }

type EventOptions struct {
	ID               func() string
	UnknownEvent     func(string)
	ScaleDiagnostics *ScaleDiagnostics
	InitialUsage     canonical.Usage
	// Markers, when set, gives every emitted thinking block a cdxp1
	// proxy-origin signature (the unpinned Codex adapter), whether or not
	// encrypted reasoning continuity exists. Nil keeps the legacy 64-hex
	// continuity signature (pinned routes).
	Markers *ThinkingMarkers
}

type blockState struct {
	index   int
	kind    string
	stopped bool
	marker  string // cdxp1 marker minted before the thinking block began
}

// MaxThinkingMarkers bounds each subscription's in-memory
// marker-to-continuity index; it matches the continuity store's default
// entry bound.
const MaxThinkingMarkers = DefaultSigStoreMaxEntries

// ThinkingMarkers mints cdxp1 proxy-origin thinking markers with the shared
// transition codec and keeps a bounded in-memory index from a marker to the
// continuity-store signature of its encrypted reasoning. The full marker is
// therefore the continuity key a client presents; the legacy 64-hex form is
// accepted only as a compatibility input. The index holds no reasoning
// bytes, only the 64-hex store signature. Pro and Enterprise each have
// their own independently bounded index, so traffic on one subscription can
// never evict the other's continuity markers.
type ThinkingMarkers struct {
	mu      sync.Mutex
	key     []byte
	entropy io.Reader
	max     int
	indexes map[string]*markerIndex // by subscription
}

type markerIndex struct {
	entries map[string]string // marker -> 64-hex store signature
	order   []string
}

// NewThinkingMarkers requires the full persistent signature key (at least
// 32 bytes); without it the unpinned surface must not emit unmarked
// thinking. A nil entropy source uses crypto/rand.
func NewThinkingMarkers(key []byte, entropy io.Reader) (*ThinkingMarkers, error) {
	if len(key) < 32 {
		return nil, errors.New("thinking marker key unavailable")
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	return &ThinkingMarkers{
		key: append([]byte(nil), key...), entropy: entropy, max: MaxThinkingMarkers,
		indexes: map[string]*markerIndex{
			"pro":        {entries: make(map[string]string)},
			"enterprise": {entries: make(map[string]string)},
		},
	}, nil
}

func markerRoute(subscription string) transition.MarkerRoute {
	switch subscription {
	case "pro":
		return transition.MarkerRoutePro
	case "enterprise":
		return transition.MarkerRouteEnterprise
	}
	return transition.MarkerRouteInvalid
}

func (m *ThinkingMarkers) mint(subscription string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	marker, err := transition.MintMarker(m.key, markerRoute(subscription), m.entropy)
	if err != nil {
		return "", err
	}
	return marker.String(), nil
}

func (m *ThinkingMarkers) bind(marker, signature, subscription string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	index := m.indexes[subscription]
	if index == nil {
		return
	}
	if _, exists := index.entries[marker]; !exists {
		for len(index.order) >= m.max {
			delete(index.entries, index.order[0])
			index.order = index.order[1:]
		}
		index.order = append(index.order, marker)
	}
	index.entries[marker] = signature
}

// Resolve maps a client-presented thinking signature to the continuity-store
// signature. A verified cdxp1 marker for the same subscription resolves to
// its bound 64-hex signature; an unverified, cross-subscription, or unbound
// marker resolves to "" (a continuity miss). Any other value is returned
// unchanged: the legacy 64-hex form stays a compatibility input.
func (m *ThinkingMarkers) Resolve(signature, subscription string) string {
	if !strings.HasPrefix(signature, "cdxp1.") {
		return signature
	}
	if m == nil {
		return ""
	}
	marker := transition.VerifyMarker(m.key, signature)
	if !marker.Valid() || marker.Route() != markerRoute(subscription) {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	index := m.indexes[subscription]
	if index == nil {
		return ""
	}
	return index.entries[signature]
}

// SetMaxPerSubscription changes the per-subscription bound (tests only
// shrink it); values below one are ignored.
func (m *ThinkingMarkers) SetMaxPerSubscription(max int) {
	if m == nil || max < 1 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.max = max
}

type partState struct {
	index    int
	text     strings.Builder
	textDone bool
	done     bool
	block    *blockState
}

type itemState struct {
	id             string
	kind           string
	outputIndex    int
	callID         string
	name           string
	parts          []*partState
	activePart     int
	reasoningBlock *blockState
	functionBlock  *blockState
	arguments      strings.Builder
	argumentsDone  bool
	done           bool
	rawDone        json.RawMessage
}

type outputItemWire struct {
	ID               json.RawMessage `json:"id"`
	Type             json.RawMessage `json:"type"`
	CallID           json.RawMessage `json:"call_id"`
	Name             json.RawMessage `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
	EncryptedContent json.RawMessage `json:"encrypted_content"`
	Content          json.RawMessage `json:"content"`
	Summary          json.RawMessage `json:"summary"`
}

type parsedItem struct {
	id               string
	kind             string
	callID           string
	name             string
	arguments        string
	encryptedContent string
	content          []string
	summary          []string
}

type EventTranslator struct {
	context             canonical.PipelineContext
	model               string
	names               ToolNameMap
	store               *SigStore
	hmacKey             []byte
	options             EventOptions
	messageID           string
	messageStart        bool
	terminal            bool
	nextBlockIndex      int
	nextOutputIndex     int
	nextCompletionIndex int
	items               map[string]*itemState
	outputIDs           map[int]string
	callIDs             map[string]string
	openBlock           *blockState
	unknownNotified     bool
	toolSeen            bool
}

func NewEventTranslator(context canonical.PipelineContext, requestedModel string, names ToolNameMap, store *SigStore, hmacKey []byte, options EventOptions) *EventTranslator {
	if options.ID == nil {
		options.ID = generatedMessageID
	}
	return &EventTranslator{
		context: context, model: requestedModel, names: names, store: store,
		hmacKey: append([]byte(nil), hmacKey...), options: options,
		items: make(map[string]*itemState), outputIDs: make(map[int]string),
		callIDs: make(map[string]string),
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
	case "response.in_progress":
		return nil, nil
	case "response.output_item.added":
		return translator.addItem(frame.Data)
	case "response.content_part.added":
		return translator.addPart(frame.Data, "message")
	case "response.reasoning_summary_part.added":
		return translator.addPart(frame.Data, "reasoning")
	case "response.output_text.delta":
		return translator.delta(frame.Data, "message")
	case "response.reasoning_summary_text.delta":
		return translator.delta(frame.Data, "reasoning")
	case "response.function_call_arguments.delta":
		return translator.delta(frame.Data, "function_call")
	case "response.output_text.done":
		return translator.textDone(frame.Data, "message")
	case "response.reasoning_summary_text.done":
		return translator.textDone(frame.Data, "reasoning")
	case "response.content_part.done":
		return translator.partDone(frame.Data, "message")
	case "response.reasoning_summary_part.done":
		return translator.partDone(frame.Data, "reasoning")
	case "response.function_call_arguments.done":
		return translator.argumentsDone(frame.Data)
	case "response.output_item.done":
		return translator.completeItem(frame.Data)
	case "response.completed":
		return translator.completeResponse(frame.Data, false, true)
	case "response.incomplete":
		return translator.completeResponse(frame.Data, true, false)
	case "response.failed", "error":
		translator.terminal = true
		if failure := codex.ClassifyFailureEvent(envelope.Type, frame.Data); failure != nil {
			return nil, failure
		}
		return nil, streamError("failed")
	default:
		if !translator.unknownNotified {
			translator.unknownNotified = true
			if translator.options.UnknownEvent != nil {
				translator.options.UnknownEvent(UnknownEventDiagnostic)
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
	return []canonical.Event{{Kind: canonical.EventMessageStart, MessageID: translator.messageID, Model: translator.model, Usage: translator.options.InitialUsage}}
}

func (translator *EventTranslator) addItem(data []byte) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex *int            `json:"output_index"`
		Item        json.RawMessage `json:"item"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || len(wire.Item) == 0 {
		return nil, streamError("item")
	}
	parsed, err := parseOutputItem(wire.Item, false)
	if err != nil {
		return nil, streamError("item")
	}
	if _, err := translator.registerItem(*wire.OutputIndex, parsed); err != nil {
		return nil, err
	}
	return translator.ensureMessageStart(), nil
}

func (translator *EventTranslator) registerItem(outputIndex int, parsed parsedItem) (*itemState, error) {
	if outputIndex < 0 || outputIndex != translator.nextOutputIndex || parsed.id == "" || !validItemKind(parsed.kind) {
		return nil, streamError("ordering")
	}
	if translator.items[parsed.id] != nil || translator.outputIDs[outputIndex] != "" {
		return nil, streamError("duplicate")
	}
	if parsed.kind == "function_call" {
		if strings.TrimSpace(parsed.callID) == "" || strings.TrimSpace(parsed.name) == "" {
			return nil, streamError("item")
		}
		if _, ok := translator.names.Resolve(parsed.name); !ok {
			return nil, streamError("item")
		}
		if translator.callIDs[parsed.callID] != "" {
			return nil, streamError("duplicate")
		}
		translator.callIDs[parsed.callID] = parsed.id
	}
	state := &itemState{
		id: parsed.id, kind: parsed.kind, outputIndex: outputIndex,
		callID: parsed.callID, name: parsed.name, activePart: -1,
	}
	translator.items[state.id] = state
	translator.outputIDs[outputIndex] = state.id
	translator.nextOutputIndex++
	return state, nil
}

type partEventWire struct {
	OutputIndex int
	ItemID      string
}

func (translator *EventTranslator) addPart(data []byte, wantKind string) ([]canonical.Event, error) {
	wire, partIndex, text, err := parsePartEvent(data, wantKind)
	if err != nil {
		return nil, streamError("part")
	}
	item, err := translator.matchItem(wire.OutputIndex, wire.ItemID, wantKind)
	if err != nil || item.activePart >= 0 || partIndex != len(item.parts) || text != "" {
		return nil, streamError("ordering")
	}
	part := &partState{index: partIndex}
	var events []canonical.Event
	if wantKind == "message" {
		part.block, events, err = translator.startBlock("text", "", "")
	} else if item.reasoningBlock == nil {
		item.reasoningBlock, events, err = translator.startBlock("thinking", "", "")
	} else if translator.openBlock != item.reasoningBlock || item.reasoningBlock.stopped {
		err = streamError("ordering")
	}
	if err != nil {
		return nil, err
	}
	if wantKind == "reasoning" {
		part.block = item.reasoningBlock
	}
	item.parts = append(item.parts, part)
	item.activePart = partIndex
	return events, nil
}

func parsePartEvent(data []byte, wantKind string) (partEventWire, int, string, error) {
	var raw struct {
		OutputIndex  *int            `json:"output_index"`
		ContentIndex *int            `json:"content_index"`
		SummaryIndex *int            `json:"summary_index"`
		ItemID       json.RawMessage `json:"item_id"`
		Part         json.RawMessage `json:"part"`
	}
	if json.Unmarshal(data, &raw) != nil || raw.OutputIndex == nil || *raw.OutputIndex < 0 {
		return partEventWire{}, 0, "", errors.New("invalid part")
	}
	var itemID string
	if decodeStrictString(raw.ItemID, &itemID) != nil || strings.TrimSpace(itemID) == "" {
		return partEventWire{}, 0, "", errors.New("invalid part")
	}
	index := raw.ContentIndex
	partType := "output_text"
	if wantKind == "reasoning" {
		index = raw.SummaryIndex
		partType = "summary_text"
	}
	if index == nil || *index < 0 {
		return partEventWire{}, 0, "", errors.New("invalid part")
	}
	text, err := parseTextPart(raw.Part, partType)
	if err != nil {
		return partEventWire{}, 0, "", err
	}
	return partEventWire{OutputIndex: *raw.OutputIndex, ItemID: itemID}, *index, text, nil
}

func (translator *EventTranslator) delta(data []byte, wantKind string) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex  *int            `json:"output_index"`
		ContentIndex *int            `json:"content_index"`
		SummaryIndex *int            `json:"summary_index"`
		ItemID       json.RawMessage `json:"item_id"`
		Delta        json.RawMessage `json:"delta"`
	}
	var itemID, value string
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || decodeStrictString(wire.ItemID, &itemID) != nil || decodeStrictString(wire.Delta, &value) != nil {
		return nil, streamError("delta")
	}
	item, err := translator.matchItem(*wire.OutputIndex, itemID, wantKind)
	if err != nil {
		return nil, err
	}
	if wantKind == "function_call" {
		if item.argumentsDone {
			return nil, streamError("ordering")
		}
		var events []canonical.Event
		if item.functionBlock == nil {
			item.functionBlock, events, err = translator.startBlock("tool_use", item.callID, translator.names.Restore(item.name))
			if err != nil {
				return nil, err
			}
			translator.toolSeen = true
		} else if translator.openBlock != item.functionBlock || item.functionBlock.stopped {
			return nil, streamError("ordering")
		}
		item.arguments.WriteString(value)
		return append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: item.functionBlock.index, BlockType: "input_json_delta", JSONDelta: value}), nil
	}
	partIndex := wire.ContentIndex
	if wantKind == "reasoning" {
		partIndex = wire.SummaryIndex
	}
	if partIndex == nil || *partIndex < 0 || item.activePart != *partIndex || *partIndex >= len(item.parts) {
		return nil, streamError("ordering")
	}
	part := item.parts[*partIndex]
	if part.done || part.textDone || translator.openBlock != part.block || part.block.stopped {
		return nil, streamError("ordering")
	}
	part.text.WriteString(value)
	blockType := "text_delta"
	if wantKind == "reasoning" {
		blockType = "thinking_delta"
	}
	return []canonical.Event{{Kind: canonical.EventBlockDelta, Index: part.block.index, BlockType: blockType, Text: value}}, nil
}

func (translator *EventTranslator) textDone(data []byte, wantKind string) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex  *int            `json:"output_index"`
		ContentIndex *int            `json:"content_index"`
		SummaryIndex *int            `json:"summary_index"`
		ItemID       json.RawMessage `json:"item_id"`
		Text         json.RawMessage `json:"text"`
	}
	var itemID, text string
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || decodeStrictString(wire.ItemID, &itemID) != nil || decodeStrictString(wire.Text, &text) != nil {
		return nil, streamError("part")
	}
	item, err := translator.matchItem(*wire.OutputIndex, itemID, wantKind)
	if err != nil {
		return nil, err
	}
	partIndex := wire.ContentIndex
	if wantKind == "reasoning" {
		partIndex = wire.SummaryIndex
	}
	if partIndex == nil || *partIndex < 0 || item.activePart != *partIndex || *partIndex >= len(item.parts) {
		return nil, streamError("ordering")
	}
	part := item.parts[*partIndex]
	if part.textDone || part.done || translator.openBlock != part.block || part.block.stopped {
		return nil, streamError("ordering")
	}
	var events []canonical.Event
	if part.text.Len() == 0 && text != "" {
		part.text.WriteString(text)
		blockType := "text_delta"
		if wantKind == "reasoning" {
			blockType = "thinking_delta"
		}
		events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: part.block.index, BlockType: blockType, Text: text})
	} else if part.text.String() != text {
		return nil, streamError("part")
	}
	part.textDone = true
	return events, nil
}

func (translator *EventTranslator) partDone(data []byte, wantKind string) ([]canonical.Event, error) {
	wire, partIndex, text, err := parsePartEvent(data, wantKind)
	if err != nil {
		return nil, streamError("part")
	}
	item, err := translator.matchItem(wire.OutputIndex, wire.ItemID, wantKind)
	if err != nil || item.activePart != partIndex || partIndex >= len(item.parts) {
		return nil, streamError("ordering")
	}
	part := item.parts[partIndex]
	if !part.textDone || part.done || part.text.String() != text || translator.openBlock != part.block || part.block.stopped {
		return nil, streamError("part")
	}
	part.done = true
	item.activePart = -1
	if wantKind == "message" {
		return translator.stopBlock(part.block)
	}
	return nil, nil
}

func (translator *EventTranslator) argumentsDone(data []byte) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex *int            `json:"output_index"`
		ItemID      json.RawMessage `json:"item_id"`
		Arguments   json.RawMessage `json:"arguments"`
	}
	var itemID, arguments string
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || *wire.OutputIndex < 0 || decodeStrictString(wire.ItemID, &itemID) != nil || decodeStrictString(wire.Arguments, &arguments) != nil || !validJSONObject(arguments) {
		return nil, streamError("item")
	}
	item, err := translator.matchItem(*wire.OutputIndex, itemID, "function_call")
	if err != nil || item.argumentsDone {
		return nil, streamError("ordering")
	}
	var events []canonical.Event
	if item.functionBlock == nil {
		item.functionBlock, events, err = translator.startBlock("tool_use", item.callID, translator.names.Restore(item.name))
		if err != nil {
			return nil, err
		}
		translator.toolSeen = true
	}
	if item.arguments.Len() == 0 && arguments != "" {
		item.arguments.WriteString(arguments)
		events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: item.functionBlock.index, BlockType: "input_json_delta", JSONDelta: arguments})
	} else if item.arguments.String() != arguments {
		return nil, streamError("item")
	}
	item.argumentsDone = true
	return events, nil
}

func (translator *EventTranslator) matchItem(outputIndex int, itemID, wantKind string) (*itemState, error) {
	item := translator.items[itemID]
	if item == nil || item.done || item.kind != wantKind || item.outputIndex != outputIndex || translator.outputIDs[outputIndex] != itemID {
		return nil, streamError("ordering")
	}
	return item, nil
}

func (translator *EventTranslator) startBlock(kind, toolUseID, toolName string) (*blockState, []canonical.Event, error) {
	if translator.openBlock != nil {
		return nil, nil, streamError("ordering")
	}
	block := &blockState{index: translator.nextBlockIndex, kind: kind}
	if kind == "thinking" && translator.options.Markers != nil {
		// The marker exists before any thinking byte is emitted; failure
		// aborts translation rather than emitting unmarked thinking.
		marker, err := translator.options.Markers.mint(translator.context.Subscription)
		if err != nil {
			return nil, nil, streamError("marker")
		}
		block.marker = marker
	}
	translator.nextBlockIndex++
	translator.openBlock = block
	return block, []canonical.Event{{Kind: canonical.EventBlockStart, Index: block.index, BlockType: kind, ToolUseID: toolUseID, ToolName: toolName}}, nil
}

func (translator *EventTranslator) stopBlock(block *blockState) ([]canonical.Event, error) {
	if block == nil || block.stopped || translator.openBlock != block {
		return nil, streamError("ordering")
	}
	block.stopped = true
	translator.openBlock = nil
	return []canonical.Event{{Kind: canonical.EventBlockStop, Index: block.index}}, nil
}

func (translator *EventTranslator) completeItem(data []byte) ([]canonical.Event, error) {
	var wire struct {
		OutputIndex *int            `json:"output_index"`
		Item        json.RawMessage `json:"item"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.OutputIndex == nil || len(wire.Item) == 0 {
		return nil, streamError("item")
	}
	return translator.completeItemRaw(*wire.OutputIndex, wire.Item)
}

func (translator *EventTranslator) completeItemRaw(outputIndex int, raw json.RawMessage) ([]canonical.Event, error) {
	parsed, err := parseOutputItem(raw, true)
	if err != nil {
		return nil, streamError("item")
	}
	item := translator.items[parsed.id]
	if item == nil {
		item, err = translator.registerItem(outputIndex, parsed)
		if err != nil {
			return nil, err
		}
	}
	if item.done || item.outputIndex != outputIndex || item.id != parsed.id || item.kind != parsed.kind || translator.outputIDs[outputIndex] != parsed.id || outputIndex != translator.nextCompletionIndex {
		return nil, streamError("ordering")
	}
	if parsed.kind == "function_call" && (item.callID != parsed.callID || item.name != parsed.name) {
		return nil, streamError("item")
	}
	events := translator.ensureMessageStart()
	switch parsed.kind {
	case "message":
		contentEvents, err := translator.completeTextItem(item, parsed.content, false, parsed.encryptedContent)
		if err != nil {
			return nil, err
		}
		events = append(events, contentEvents...)
	case "reasoning":
		contentEvents, err := translator.completeTextItem(item, parsed.summary, true, parsed.encryptedContent)
		if err != nil {
			return nil, err
		}
		events = append(events, contentEvents...)
	case "function_call":
		contentEvents, err := translator.completeFunctionItem(item, parsed.arguments)
		if err != nil {
			return nil, err
		}
		events = append(events, contentEvents...)
	}
	item.done = true
	item.rawDone = append(json.RawMessage(nil), raw...)
	translator.nextCompletionIndex++
	return events, nil
}

func (translator *EventTranslator) completeTextItem(item *itemState, texts []string, reasoning bool, encrypted string) ([]canonical.Event, error) {
	if item.activePart >= 0 {
		return nil, streamError("ordering")
	}
	var events []canonical.Event
	if len(item.parts) != 0 {
		if len(item.parts) != len(texts) {
			return nil, streamError("item")
		}
		for index, part := range item.parts {
			if part.index != index || !part.textDone || !part.done || part.text.String() != texts[index] {
				return nil, streamError("item")
			}
		}
	} else if reasoning {
		if len(texts) != 0 || encrypted != "" {
			block, starts, err := translator.startBlock("thinking", "", "")
			if err != nil {
				return nil, err
			}
			item.reasoningBlock = block
			events = append(events, starts...)
			for index, text := range texts {
				part := &partState{index: index, textDone: true, done: true, block: block}
				part.text.WriteString(text)
				item.parts = append(item.parts, part)
				if text != "" {
					events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "thinking_delta", Text: text})
				}
			}
		}
	} else {
		for index, text := range texts {
			block, starts, err := translator.startBlock("text", "", "")
			if err != nil {
				return nil, err
			}
			part := &partState{index: index, textDone: true, done: true, block: block}
			part.text.WriteString(text)
			item.parts = append(item.parts, part)
			events = append(events, starts...)
			if text != "" {
				events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: block.index, BlockType: "text_delta", Text: text})
			}
			stops, err := translator.stopBlock(block)
			if err != nil {
				return nil, err
			}
			events = append(events, stops...)
		}
	}
	if !reasoning {
		return events, nil
	}
	if item.reasoningBlock == nil {
		return events, nil
	}
	if translator.openBlock != item.reasoningBlock || item.reasoningBlock.stopped {
		return nil, streamError("ordering")
	}
	signature, stored := "", false
	if encrypted != "" {
		signature, stored = translator.store.Store(translator.context.Subscription, []byte(encrypted), translator.hmacKey)
	}
	if marker := item.reasoningBlock.marker; marker != "" {
		if stored {
			translator.options.Markers.bind(marker, signature, translator.context.Subscription)
		}
		signature, stored = marker, true
	}
	if stored {
		events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: item.reasoningBlock.index, BlockType: "signature_delta", Signature: signature})
	}
	stops, err := translator.stopBlock(item.reasoningBlock)
	if err != nil {
		return nil, err
	}
	return append(events, stops...), nil
}

func (translator *EventTranslator) completeFunctionItem(item *itemState, arguments string) ([]canonical.Event, error) {
	if !validJSONObject(arguments) {
		return nil, streamError("item")
	}
	var events []canonical.Event
	var err error
	if item.functionBlock == nil {
		item.functionBlock, events, err = translator.startBlock("tool_use", item.callID, translator.names.Restore(item.name))
		if err != nil {
			return nil, err
		}
		translator.toolSeen = true
	}
	if translator.openBlock != item.functionBlock || item.functionBlock.stopped {
		return nil, streamError("ordering")
	}
	if item.argumentsDone {
		if item.arguments.String() != arguments {
			return nil, streamError("item")
		}
	} else {
		if item.arguments.Len() != 0 {
			return nil, streamError("item")
		}
		item.arguments.WriteString(arguments)
		events = append(events, canonical.Event{Kind: canonical.EventBlockDelta, Index: item.functionBlock.index, BlockType: "input_json_delta", JSONDelta: arguments})
		item.argumentsDone = true
	}
	stops, err := translator.stopBlock(item.functionBlock)
	if err != nil {
		return nil, err
	}
	return append(events, stops...), nil
}

func parseOutputItem(raw json.RawMessage, complete bool) (parsedItem, error) {
	var wire outputItemWire
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &wire) != nil {
		return parsedItem{}, errors.New("invalid item")
	}
	var item parsedItem
	if decodeStrictString(wire.ID, &item.id) != nil || strings.TrimSpace(item.id) == "" || decodeStrictString(wire.Type, &item.kind) != nil || !validItemKind(item.kind) {
		return parsedItem{}, errors.New("invalid item")
	}
	if item.kind == "function_call" {
		if decodeStrictString(wire.CallID, &item.callID) != nil || strings.TrimSpace(item.callID) == "" || decodeStrictString(wire.Name, &item.name) != nil || strings.TrimSpace(item.name) == "" {
			return parsedItem{}, errors.New("invalid function item")
		}
		if complete && decodeStrictString(wire.Arguments, &item.arguments) != nil {
			return parsedItem{}, errors.New("invalid function item")
		}
	}
	if !complete {
		return item, nil
	}
	var err error
	switch item.kind {
	case "message":
		item.content, err = parseTextParts(wire.Content, "output_text")
	case "reasoning":
		item.summary, err = parseTextParts(wire.Summary, "summary_text")
		if err == nil && len(wire.EncryptedContent) != 0 {
			err = decodeStrictString(wire.EncryptedContent, &item.encryptedContent)
		}
	}
	if err != nil {
		return parsedItem{}, err
	}
	return item, nil
}

func parseTextParts(raw json.RawMessage, wantType string) ([]string, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("missing parts")
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil || blocks == nil {
		return nil, errors.New("invalid parts")
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		text, err := parseTextPart(block, wantType)
		if err != nil {
			return nil, err
		}
		texts = append(texts, text)
	}
	return texts, nil
}

func parseTextPart(raw json.RawMessage, wantType string) (string, error) {
	var wire struct {
		Type json.RawMessage `json:"type"`
		Text json.RawMessage `json:"text"`
	}
	var partType, text string
	if len(raw) == 0 || json.Unmarshal(raw, &wire) != nil || decodeStrictString(wire.Type, &partType) != nil || partType != wantType || decodeStrictString(wire.Text, &text) != nil {
		return "", errors.New("invalid text part")
	}
	return text, nil
}

func decodeStrictString(raw json.RawMessage, target *string) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, target) != nil {
		return errors.New("invalid string")
	}
	return nil
}

func (translator *EventTranslator) completeResponse(data []byte, incomplete, requireOutput bool) ([]canonical.Event, error) {
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(data, &envelope) != nil || len(envelope.Response) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Response), []byte("null")) {
		return nil, streamError("terminal")
	}
	var response struct {
		Status            string          `json:"status"`
		Output            json.RawMessage `json:"output"`
		IncompleteDetails json.RawMessage `json:"incomplete_details"`
		Usage             json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(envelope.Response, &response) != nil {
		return nil, streamError("terminal")
	}
	var events []canonical.Event
	if requireOutput {
		if len(response.Output) == 0 || bytes.Equal(bytes.TrimSpace(response.Output), []byte("null")) {
			return nil, streamError("terminal")
		}
		var output []json.RawMessage
		if json.Unmarshal(response.Output, &output) != nil || output == nil {
			return nil, streamError("terminal")
		}
		if len(output) == 0 {
			if translator.nextCompletionIndex != translator.nextOutputIndex {
				return nil, streamError("ordering")
			}
		} else {
			for index, raw := range output {
				itemID := translator.outputIDs[index]
				if itemID != "" && translator.items[itemID].done {
					if !equalJSON(translator.items[itemID].rawDone, raw) {
						return nil, streamError("terminal")
					}
					continue
				}
				itemEvents, err := translator.completeItemRaw(index, raw)
				if err != nil {
					return nil, err
				}
				events = append(events, itemEvents...)
			}
			if len(output) != translator.nextOutputIndex || translator.nextCompletionIndex != translator.nextOutputIndex {
				return nil, streamError("terminal")
			}
		}
	} else if translator.nextCompletionIndex != translator.nextOutputIndex {
		return nil, streamError("ordering")
	}
	if response.Status == "incomplete" {
		incomplete = true
	}
	if incomplete {
		if response.Status != "" && response.Status != "incomplete" {
			return nil, streamError("terminal")
		}
	} else if response.Status != "" && response.Status != "completed" {
		return nil, streamError("terminal")
	}
	raw, usagePresent, err := canonical.ParseProviderUsage(response.Usage)
	if err != nil {
		return nil, streamError("usage")
	}
	mapped := MapUsage(raw, ScaleOptions{
		OneMillion:     translator.context.OneMillionEligible,
		MaxInputTokens: translator.context.Model.MaxInputTokens,
		Diagnostics:    translator.options.ScaleDiagnostics,
	})
	stop := "end_turn"
	if translator.toolSeen {
		stop = "tool_use"
	} else if incomplete {
		stop = "max_tokens"
	}
	events = append(events, translator.ensureMessageStart()...)
	events = append(events,
		canonical.Event{Kind: canonical.EventMessageDelta, StopReason: stop, Usage: mapped.Client, RawUsage: mapped.Raw, UsagePresent: usagePresent},
		canonical.Event{Kind: canonical.EventMessageStop},
	)
	translator.terminal = true
	return events, nil
}

func equalJSON(left, right json.RawMessage) bool {
	decode := func(raw json.RawMessage) (any, error) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if decoder.Decode(&struct{}{}) == nil {
			return nil, errors.New("trailing JSON")
		}
		return value, nil
	}
	leftValue, leftErr := decode(left)
	rightValue, rightErr := decode(right)
	return leftErr == nil && rightErr == nil && reflect.DeepEqual(leftValue, rightValue)
}

func validItemKind(value string) bool {
	return value == "message" || value == "reasoning" || value == "function_call"
}

func validJSONObject(value string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(value), &object) == nil && object != nil
}

func generatedMessageID() string {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return "msg_000000000000000000000000"
	}
	return "msg_" + hex.EncodeToString(value)
}
