package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/getsentry/sentry-go"
	"golang.org/x/sys/unix"
)

const (
	maxMissingFields = 64
	maxEventBytes    = 64 << 10
)

type RequestShape struct {
	BodyBytes int `json:"body_bytes"`
	// Deprecated: always empty and never serialized; removed with its last
	// caller in Tasks 11/15 (spec section 13).
	BodySHA256               string         `json:"-"`
	TopLevelKeys             []string       `json:"top_level_keys,omitempty"`
	Model                    string         `json:"model,omitempty"`
	Stream                   bool           `json:"stream"`
	ServiceTier              string         `json:"service_tier,omitempty"`
	ReasoningEffort          string         `json:"reasoning_effort,omitempty"`
	RequestedMaxOutputTokens int64          `json:"requested_max_output_tokens,omitempty"`
	PromptCacheKeyPresent    bool           `json:"prompt_cache_key_present"`
	InstructionsPresent      bool           `json:"instructions_present"`
	InstructionsBytes        int            `json:"instructions_bytes"`
	InputItems               int            `json:"input_items"`
	InputTypes               map[string]int `json:"input_types,omitempty"`
	TextParts                int            `json:"text_parts"`
	TextBytes                int            `json:"text_bytes"`
	ImageParts               int            `json:"image_parts"`
	FunctionCalls            int            `json:"function_calls"`
	FunctionOutputs          int            `json:"function_outputs"`
	ToolArgumentBytes        int            `json:"tool_argument_bytes"`
	ToolOutputBytes          int            `json:"tool_output_bytes"`
	ReasoningItems           int            `json:"reasoning_items"`
	ToolDefinitions          int            `json:"tool_definitions"`
	// Deprecated: always empty and never serialized; see BodySHA256.
	ToolNames       []string `json:"-"`
	MissingRequired []string `json:"missing_required,omitempty"`
}

type ProviderError struct {
	Kind  string `json:"kind,omitempty"`
	Type  string `json:"type,omitempty"`
	Code  string `json:"code,omitempty"`
	Param string `json:"param,omitempty"`
	// Deprecated: arbitrary provider text is never persisted or sent to
	// Sentry; the field is always cleared and never serialized.
	Message string `json:"-"`
}

type StreamFailure struct {
	LastEvent     string `json:"last_event,omitempty"`
	Frames        int    `json:"frames"`
	Bytes         int    `json:"bytes"`
	ElapsedMillis int64  `json:"elapsed_ms"`
	Committed     bool   `json:"committed"`
}

type Event struct {
	Timestamp           time.Time           `json:"timestamp"`
	RequestID           string              `json:"request_id"`
	Subscription        string              `json:"subscription,omitempty"`
	Alias               string              `json:"alias,omitempty"`
	ActualModel         string              `json:"actual_model,omitempty"`
	Status              int                 `json:"status"`
	ErrorType           string              `json:"error_type,omitempty"`
	Diagnostics         []string            `json:"diagnostics,omitempty"`
	ProviderKind        ProviderKind        `json:"provider_kind,omitempty"`
	AccountRoute        AccountRoute        `json:"account_route,omitempty"`
	TransitionDirection TransitionDirection `json:"transition_direction,omitempty"`
	HandoffOutcome      HandoffOutcome      `json:"handoff_outcome,omitempty"`
	HandoffFailure      HandoffFailure      `json:"handoff_failure,omitempty"`
	UpstreamRequestID   string              `json:"upstream_request_id,omitempty"`
	CommitState         CommitState         `json:"commit_state,omitempty"`
	TransportOutcome    TransportOutcome    `json:"transport_outcome,omitempty"`
	ObserverOutcome     ObserverOutcome     `json:"observer_outcome,omitempty"`
	Provider            ProviderError       `json:"provider,omitempty"`
	Stream              StreamFailure       `json:"stream,omitempty"`
	Shape               RequestShape        `json:"request_shape,omitempty"`
}

// Closed section-13 vocabularies. Each Valid method is the allowlist that
// sanitizeEvent applies; any other value is dropped, never persisted.
type ProviderKind string

const (
	ProviderOpenAI    ProviderKind = "openai"
	ProviderAnthropic ProviderKind = "anthropic"
)

type AccountRoute string

const (
	RoutePro         AccountRoute = "pro"
	RouteEnterprise  AccountRoute = "enterprise"
	RouteActiveOAuth AccountRoute = "active-oauth"
)

type TransitionDirection string

const (
	TransitionNone              TransitionDirection = "none"
	TransitionAnthropicToOpenAI TransitionDirection = "anthropic_to_openai"
	TransitionOpenAIToAnthropic TransitionDirection = "openai_to_anthropic"
)

type HandoffOutcome string

const (
	HandoffNotNeeded  HandoffOutcome = "not_needed"
	HandoffGenerated  HandoffOutcome = "generated"
	HandoffReused     HandoffOutcome = "reused"
	HandoffDisabled   HandoffOutcome = "disabled"
	HandoffFailedOpen HandoffOutcome = "failed_open"
)

type HandoffFailure string

const (
	HandoffFailureNone              HandoffFailure = "none"
	HandoffFailureTimeout           HandoffFailure = "timeout"
	HandoffFailureCapacity          HandoffFailure = "capacity"
	HandoffFailureInvalidOutput     HandoffFailure = "invalid_output"
	HandoffFailureInvalidRequest    HandoffFailure = "invalid_request"
	HandoffFailureCredentialMissing HandoffFailure = "credential_missing"
	HandoffFailureProvider          HandoffFailure = "provider"
	HandoffFailureAnchorMissing     HandoffFailure = "anchor_missing"
	HandoffFailureAnchorMismatch    HandoffFailure = "anchor_mismatch"
	HandoffFailureEvicted           HandoffFailure = "evicted"
	HandoffFailureCanceled          HandoffFailure = "canceled"
)

type CommitState string

const (
	CommitPrecommit CommitState = "precommit"
	CommitCommitted CommitState = "committed"
)

type TransportOutcome string

const (
	TransportNotDispatched      TransportOutcome = "not_dispatched"
	TransportComplete           TransportOutcome = "complete"
	TransportUpstreamError      TransportOutcome = "upstream_error"
	TransportConnectError       TransportOutcome = "connect_error"
	TransportTLSError           TransportOutcome = "tls_error"
	TransportHeaderTimeout      TransportOutcome = "header_timeout"
	TransportBodyIdleTimeout    TransportOutcome = "body_idle_timeout"
	TransportStreamError        TransportOutcome = "stream_error"
	TransportDownstreamStall    TransportOutcome = "downstream_stall"
	TransportClientCanceled     TransportOutcome = "client_canceled"
	TransportAcceptanceConflict TransportOutcome = "acceptance_conflict"
	TransportCommitInvariant    TransportOutcome = "commit_invariant"
	TransportInternalPanic      TransportOutcome = "internal_panic"
)

type ObserverOutcome string

const (
	ObserverNotApplicable ObserverOutcome = "not_applicable"
	ObserverRecorded      ObserverOutcome = "recorded"
	ObserverMissing       ObserverOutcome = "missing"
	ObserverOverflow      ObserverOutcome = "overflow"
	ObserverMalformed     ObserverOutcome = "malformed"
)

func SummarizeResponses(body []byte) (RequestShape, error) {
	shape := RequestShape{BodyBytes: len(body), InputTypes: make(map[string]int)}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || root == nil {
		return RequestShape{}, errors.New("invalid Responses request")
	}
	for key := range root {
		shape.TopLevelKeys = append(shape.TopLevelKeys, key)
	}
	sort.Strings(shape.TopLevelKeys)
	for _, field := range []string{"model", "stream", "input", "tool_choice", "prompt_cache_key", "parallel_tool_calls", "store", "include"} {
		if !present(root, field) {
			shape.addMissing(field)
		}
	}
	shape.Model = decodedSafeString(root["model"])
	_ = json.Unmarshal(root["stream"], &shape.Stream)
	shape.ServiceTier = decodedSafeString(root["service_tier"])
	_ = json.Unmarshal(root["max_output_tokens"], &shape.RequestedMaxOutputTokens)
	shape.PromptCacheKeyPresent = nonemptyString(root["prompt_cache_key"])
	if instructions, ok := decodedString(root["instructions"]); ok {
		shape.InstructionsPresent = true
		shape.InstructionsBytes = len(instructions)
	}
	var reasoning map[string]json.RawMessage
	if json.Unmarshal(root["reasoning"], &reasoning) == nil {
		shape.ReasoningEffort = decodedSafeString(reasoning["effort"])
	}
	var input []map[string]json.RawMessage
	if json.Unmarshal(root["input"], &input) != nil {
		shape.addMissing("input[]")
	} else {
		shape.InputItems = len(input)
		for index, item := range input {
			shape.summarizeInput(index, item)
		}
	}
	var tools []map[string]json.RawMessage
	if raw, ok := root["tools"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if json.Unmarshal(raw, &tools) != nil {
			shape.addMissing("tools[]")
		} else {
			shape.ToolDefinitions = len(tools)
			for index, tool := range tools {
				for _, field := range []string{"type", "name", "parameters", "strict"} {
					if !present(tool, field) {
						shape.addMissing(fmt.Sprintf("tools[%d].%s", index, field))
					}
				}
			}
		}
	}
	sort.Strings(shape.MissingRequired)
	return shape, nil
}

func (shape *RequestShape) summarizeInput(index int, item map[string]json.RawMessage) {
	typeName := decodedSafeString(item["type"])
	if typeName == "" {
		shape.addMissing(fmt.Sprintf("input[%d].type", index))
		typeName = "unknown"
	}
	shape.InputTypes[typeName]++
	switch typeName {
	case "message":
		for _, field := range []string{"role", "content"} {
			if !present(item, field) {
				shape.addMissing(fmt.Sprintf("input[%d].%s", index, field))
			}
		}
		var content []map[string]json.RawMessage
		if json.Unmarshal(item["content"], &content) != nil {
			return
		}
		for contentIndex, part := range content {
			partType := decodedSafeString(part["type"])
			switch partType {
			case "input_text", "output_text":
				shape.TextParts++
				if text, ok := decodedString(part["text"]); ok {
					shape.TextBytes += len(text)
				} else {
					shape.addMissing(fmt.Sprintf("input[%d].content[%d].text", index, contentIndex))
				}
			case "input_image":
				shape.ImageParts++
				if !nonemptyString(part["image_url"]) {
					shape.addMissing(fmt.Sprintf("input[%d].content[%d].image_url", index, contentIndex))
				}
			default:
				shape.addMissing(fmt.Sprintf("input[%d].content[%d].type", index, contentIndex))
			}
		}
	case "function_call":
		shape.FunctionCalls++
		for _, field := range []string{"call_id", "name", "arguments", "status"} {
			if !presentString(item, field) {
				shape.addMissing(fmt.Sprintf("input[%d].%s", index, field))
			}
		}
		if arguments, ok := decodedString(item["arguments"]); ok {
			shape.ToolArgumentBytes += len(arguments)
		}
	case "function_call_output":
		shape.FunctionOutputs++
		if !presentString(item, "call_id") {
			shape.addMissing(fmt.Sprintf("input[%d].call_id", index))
		}
		if output, ok := decodedString(item["output"]); ok {
			shape.ToolOutputBytes += len(output)
		} else if !shape.summarizeOutputItems(index, item["output"]) {
			shape.addMissing(fmt.Sprintf("input[%d].output", index))
		}
	case "reasoning":
		shape.ReasoningItems++
		if !presentString(item, "encrypted_content") {
			shape.addMissing(fmt.Sprintf("input[%d].encrypted_content", index))
		}
		if !present(item, "summary") {
			shape.addMissing(fmt.Sprintf("input[%d].summary", index))
		}
	}
}

// summarizeOutputItems counts a function_call_output whose output is a content
// array (a tool result carrying an image): input_text bytes add to
// ToolOutputBytes and each input_image adds one ImageParts. It reports false
// when the output is not an array, so the caller names it missing.
func (shape *RequestShape) summarizeOutputItems(index int, raw json.RawMessage) bool {
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return false
	}
	for itemIndex, item := range items {
		switch decodedSafeString(item["type"]) {
		case "input_text":
			if text, ok := decodedString(item["text"]); ok {
				shape.ToolOutputBytes += len(text)
			} else {
				shape.addMissing(fmt.Sprintf("input[%d].output[%d].text", index, itemIndex))
			}
		case "input_image":
			shape.ImageParts++
			if !nonemptyString(item["image_url"]) {
				shape.addMissing(fmt.Sprintf("input[%d].output[%d].image_url", index, itemIndex))
			}
		default:
			shape.addMissing(fmt.Sprintf("input[%d].output[%d].type", index, itemIndex))
		}
	}
	return true
}

func (shape *RequestShape) addMissing(value string) {
	if len(shape.MissingRequired) < maxMissingFields {
		shape.MissingRequired = append(shape.MissingRequired, value)
	}
}

func present(values map[string]json.RawMessage, field string) bool {
	raw, ok := values[field]
	return ok && len(bytes.TrimSpace(raw)) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func presentString(values map[string]json.RawMessage, field string) bool {
	return nonemptyString(values[field])
}

func decodedString(raw json.RawMessage) (string, bool) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func nonemptyString(raw json.RawMessage) bool {
	value, ok := decodedString(raw)
	return ok && value != ""
}

func decodedSafeString(raw json.RawMessage) string {
	value, ok := decodedString(raw)
	if !ok {
		return ""
	}
	return safeIdentifier(value, 128)
}

type ReporterOptions struct {
	DataDir             string
	Enabled             bool
	Retention           time.Duration
	MaxBytes            int64
	Now                 func() time.Time
	MaintenanceInterval time.Duration
	SentryDSN           string
	SentryEnvironment   string
	SentryRelease       string
	SentryTransport     sentry.Transport
}

type Reporter struct {
	mu                  sync.Mutex
	enabled             bool
	path                string
	rotated             string
	maxBytes            int64
	retention           time.Duration
	rotationInterval    time.Duration
	maintenanceInterval time.Duration
	now                 func() time.Time
	generationStarted   time.Time
	rotatedStarted      time.Time
	file                *os.File
	sentry              *sentry.Client
	stop                chan struct{}
	done                chan struct{}
	stopOnce            sync.Once
}

func NewReporter(options ReporterOptions) (*Reporter, error) {
	reporter := &Reporter{
		enabled: options.Enabled, maxBytes: options.MaxBytes, retention: options.Retention,
		now: options.Now, maintenanceInterval: options.MaintenanceInterval,
	}
	if !options.Enabled {
		return reporter, nil
	}
	if options.DataDir == "" || options.Retention <= 0 || options.MaxBytes <= 0 {
		return nil, errors.New("invalid diagnostics configuration")
	}
	if reporter.now == nil {
		reporter.now = time.Now
	}
	dir := filepath.Join(options.DataDir, "diagnostics")
	if err := secureDirectory(dir); err != nil {
		return nil, err
	}
	reporter.path = filepath.Join(dir, "errors.jsonl")
	reporter.rotated = reporter.path + ".1"
	now := reporter.now()
	cutoff := now.Add(-options.Retention)
	activeStarted, activeExists, err := prepareExistingLog(reporter.path, cutoff, now, options.MaxBytes)
	if err != nil {
		return nil, err
	}
	rotatedStarted, rotatedExists, err := prepareExistingLog(reporter.rotated, cutoff, now, options.MaxBytes)
	if err != nil {
		return nil, err
	}
	file, err := openAppendRegular(reporter.path)
	if err != nil {
		return nil, err
	}
	reporter.file = file
	reporter.generationStarted = now
	if activeExists {
		reporter.generationStarted = activeStarted
	}
	if rotatedExists {
		reporter.rotatedStarted = rotatedStarted
	}
	reporter.rotationInterval = options.Retention / 2
	if reporter.rotationInterval <= 0 {
		reporter.rotationInterval = options.Retention
	}
	if reporter.maintenanceInterval <= 0 {
		reporter.maintenanceInterval = minDuration(time.Hour, reporter.rotationInterval)
	}
	if reporter.maintenanceInterval <= 0 {
		reporter.maintenanceInterval = time.Second
	}
	if options.SentryDSN != "" {
		client, err := sentry.NewClient(sentry.ClientOptions{
			Dsn:              options.SentryDSN,
			Environment:      safeIdentifier(options.SentryEnvironment, 64),
			Release:          safeSentryRelease(options.SentryRelease),
			SendDefaultPII:   false,
			AttachStacktrace: false,
			EnableTracing:    false,
			Transport:        options.SentryTransport,
			BeforeSend:       scrubSentryEvent,
		})
		if err != nil {
			_ = reporter.file.Close()
			return nil, errors.New("initialize Sentry diagnostics")
		}
		reporter.sentry = client
	}
	reporter.stop = make(chan struct{})
	reporter.done = make(chan struct{})
	go reporter.maintain()
	return reporter, nil
}

func (reporter *Reporter) Capture(event Event) {
	if reporter == nil || !reporter.enabled || event.Status < 400 || event.Status > 599 {
		return
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.file == nil && reporter.sentry == nil {
		return
	}
	now := reporter.now()
	_ = reporter.maintainLocked(now)
	event = sanitizeEvent(event, now)
	line, err := json.Marshal(event)
	if err != nil || len(line)+1 > maxEventBytes {
		return
	}
	if reporter.sentry != nil {
		reporter.sentry.CaptureEvent(sentryEvent(event), nil, nil)
	}
	if reporter.file == nil || int64(len(line)+1) > reporter.maxBytes {
		return
	}
	info, err := reporter.file.Stat()
	if err != nil {
		return
	}
	if info.Size()+int64(len(line)+1) > reporter.maxBytes {
		if err := reporter.rotateLocked(now); err != nil {
			return
		}
	}
	_, _ = reporter.file.Write(append(line, '\n'))
}

func (reporter *Reporter) Close(ctx context.Context) error {
	if reporter == nil {
		return nil
	}
	if reporter.stop != nil {
		reporter.stopOnce.Do(func() { close(reporter.stop) })
		<-reporter.done
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	var closeErr error
	if reporter.file != nil {
		closeErr = reporter.file.Close()
		reporter.file = nil
	}
	if reporter.sentry != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		_ = reporter.sentry.FlushWithContext(ctx)
		reporter.sentry.Close()
		reporter.sentry = nil
	}
	return closeErr
}

func sentryEvent(event Event) *sentry.Event {
	payload, _ := json.Marshal(event)
	var contextValue sentry.Context
	_ = json.Unmarshal(payload, &contextValue)
	return &sentry.Event{
		Timestamp: event.Timestamp,
		Level:     sentry.LevelError,
		Message:   "codex proxy request failed",
		Logger:    "codex-proxy.diagnostics",
		Tags: map[string]string{
			"status":         strconv.Itoa(event.Status),
			"subscription":   event.Subscription,
			"model":          event.ActualModel,
			"error_type":     event.ErrorType,
			"provider_type":  event.Provider.Type,
			"provider_code":  event.Provider.Code,
			"provider_param": event.Provider.Param,
			"provider_kind":  string(event.ProviderKind),
			"account_route":  string(event.AccountRoute),
			"transport":      string(event.TransportOutcome),
		},
		Contexts: map[string]sentry.Context{"request_diagnostics": contextValue},
	}
}

func scrubSentryEvent(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event == nil {
		return nil
	}
	clean := &sentry.Event{
		EventID: event.EventID, Timestamp: event.Timestamp, Level: sentry.LevelError,
		Message: "codex proxy request failed", Logger: "codex-proxy.diagnostics",
		Environment: safeIdentifier(event.Environment, 64), Release: safeSentryRelease(event.Release),
		Tags: make(map[string]string), Contexts: make(map[string]sentry.Context),
	}
	for key, value := range event.Tags {
		if safeKey := safeIdentifier(key, 64); safeKey != "" {
			clean.Tags[safeKey] = safeIdentifier(value, 256)
		}
	}
	if value, ok := event.Contexts["request_diagnostics"]; ok {
		encoded, err := json.Marshal(value)
		if err == nil && len(encoded) <= maxEventBytes {
			var sanitized Event
			if json.Unmarshal(encoded, &sanitized) == nil {
				sanitized = sanitizeEvent(sanitized, event.Timestamp)
				payload, _ := json.Marshal(sanitized)
				var contextValue sentry.Context
				if json.Unmarshal(payload, &contextValue) == nil {
					clean.Contexts["request_diagnostics"] = contextValue
				}
			}
		}
	}
	return clean
}

func (reporter *Reporter) maintain() {
	ticker := time.NewTicker(reporter.maintenanceInterval)
	defer ticker.Stop()
	defer close(reporter.done)
	for {
		select {
		case <-ticker.C:
			reporter.mu.Lock()
			_ = reporter.maintainLocked(reporter.now())
			reporter.mu.Unlock()
		case <-reporter.stop:
			return
		}
	}
}

func (reporter *Reporter) maintainLocked(now time.Time) error {
	if reporter.file == nil {
		return nil
	}
	cutoff := now.Add(-reporter.retention)
	if !reporter.rotatedStarted.IsZero() && !reporter.rotatedStarted.After(cutoff) {
		if err := removeRegularLog(reporter.rotated); err != nil {
			return err
		}
		reporter.rotatedStarted = time.Time{}
	}
	if !reporter.generationStarted.IsZero() && !reporter.generationStarted.Add(reporter.rotationInterval).After(now) {
		return reporter.rotateLocked(now)
	}
	return nil
}

func (reporter *Reporter) rotateLocked(now time.Time) error {
	if reporter.file == nil {
		return errors.New("diagnostics log is unavailable")
	}
	if info, err := os.Lstat(reporter.rotated); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("rotated diagnostics log must be a regular file")
		}
		if err := os.Chmod(reporter.rotated, 0o600); err != nil {
			return errors.New("secure rotated diagnostics log")
		}
		if err := os.Remove(reporter.rotated); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	oldStarted := reporter.generationStarted
	if err := reporter.file.Close(); err != nil {
		return err
	}
	reporter.file = nil
	if err := os.Rename(reporter.path, reporter.rotated); err != nil && !errors.Is(err, os.ErrNotExist) {
		reporter.file, _ = openAppendRegular(reporter.path)
		return err
	}
	file, err := openAppendRegular(reporter.path)
	if err != nil {
		if restoreErr := os.Rename(reporter.rotated, reporter.path); restoreErr == nil {
			reporter.file, _ = openAppendRegular(reporter.path)
		}
		return err
	}
	reporter.file = file
	reporter.generationStarted = now
	reporter.rotatedStarted = oldStarted
	return nil
}

func prepareExistingLog(path string, cutoff, now time.Time, maxBytes int64) (time.Time, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, errors.New("inspect diagnostics log")
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, false, errors.New("diagnostics log must be a regular file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return time.Time{}, false, errors.New("secure diagnostics log")
	}
	if info.Size() > maxBytes {
		if err := os.Remove(path); err != nil {
			return time.Time{}, false, errors.New("prune diagnostics log")
		}
		return time.Time{}, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false, errors.New("read diagnostics log")
	}
	retained := make([][]byte, 0)
	var earliest time.Time
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 || len(line) > maxEventBytes {
			continue
		}
		var record struct {
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(line, &record) != nil || record.Timestamp.IsZero() || record.Timestamp.Before(cutoff) {
			continue
		}
		started := record.Timestamp
		if started.After(now) {
			started = now
		}
		if earliest.IsZero() || started.Before(earliest) {
			earliest = started
		}
		retained = append(retained, append([]byte(nil), line...))
	}
	if len(retained) == 0 {
		if err := os.Remove(path); err != nil {
			return time.Time{}, false, errors.New("prune diagnostics log")
		}
		return time.Time{}, false, nil
	}
	if len(retained) != len(nonemptyLines(data)) {
		if err := rewriteRegularLog(path, retained); err != nil {
			return time.Time{}, false, err
		}
	}
	return earliest, true, nil
}

func nonemptyLines(data []byte) [][]byte {
	lines := make([][]byte, 0)
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) != 0 {
			lines = append(lines, line)
		}
	}
	return lines
}

func rewriteRegularLog(path string, lines [][]byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".errors.jsonl-*")
	if err != nil {
		return errors.New("rewrite diagnostics log")
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		_ = temporary.Close()
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return errors.New("secure diagnostics log rewrite")
	}
	for _, line := range lines {
		if _, err := temporary.Write(append(line, '\n')); err != nil {
			return errors.New("rewrite diagnostics log")
		}
	}
	if err := temporary.Sync(); err != nil {
		return errors.New("sync diagnostics log rewrite")
	}
	if err := temporary.Close(); err != nil {
		return errors.New("close diagnostics log rewrite")
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return errors.New("replace diagnostics log")
	}
	removeTemporary = false
	return nil
}

func removeRegularLog(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("diagnostics log must be a regular file")
	}
	return os.Remove(path)
}

func minDuration(left, right time.Duration) time.Duration {
	if left < right {
		return left
	}
	return right
}

func sanitizeEvent(event Event, now time.Time) Event {
	if event.Timestamp.IsZero() {
		event.Timestamp = now.UTC()
	} else {
		event.Timestamp = event.Timestamp.UTC()
	}
	event.RequestID = safeRequestID(event.RequestID)
	event.Subscription = safeIdentifier(event.Subscription, 32)
	event.Alias = safeIdentifier(event.Alias, 128)
	event.ActualModel = safeIdentifier(event.ActualModel, 128)
	event.ErrorType = safeIdentifier(event.ErrorType, 64)
	diagnostics := make([]string, 0, len(event.Diagnostics))
	for _, value := range event.Diagnostics {
		if safe := safeIdentifier(value, 64); safe != "" && len(diagnostics) < maxMissingFields {
			diagnostics = append(diagnostics, safe)
		}
	}
	event.Diagnostics = diagnostics
	event.Provider.Type = safeErrorToken(event.Provider.Type)
	event.Provider.Kind = safeIdentifier(event.Provider.Kind, 64)
	event.Provider.Code = safeErrorToken(event.Provider.Code)
	event.Provider.Param = safeParameter(event.Provider.Param)
	event.Provider.Message = ""
	event.ProviderKind = keepIf(event.ProviderKind, event.ProviderKind.Valid())
	event.AccountRoute = keepIf(event.AccountRoute, event.AccountRoute.Valid())
	event.TransitionDirection = keepIf(event.TransitionDirection, event.TransitionDirection.Valid())
	event.HandoffOutcome = keepIf(event.HandoffOutcome, event.HandoffOutcome.Valid())
	event.HandoffFailure = keepIf(event.HandoffFailure, event.HandoffFailure.Valid())
	event.CommitState = keepIf(event.CommitState, event.CommitState.Valid())
	event.TransportOutcome = keepIf(event.TransportOutcome, event.TransportOutcome.Valid())
	event.ObserverOutcome = keepIf(event.ObserverOutcome, event.ObserverOutcome.Valid())
	event.UpstreamRequestID = safeUpstreamRequestID(event.UpstreamRequestID)
	event.Stream.LastEvent = safeIdentifier(event.Stream.LastEvent, 128)
	event.Stream.Frames = nonNegative(event.Stream.Frames)
	event.Stream.Bytes = nonNegative(event.Stream.Bytes)
	event.Stream.ElapsedMillis = int64(nonNegativeInt64(event.Stream.ElapsedMillis))
	event.Shape = sanitizeRequestShape(event.Shape)
	return event
}

func sanitizeRequestShape(shape RequestShape) RequestShape {
	shape.BodyBytes = nonNegative(shape.BodyBytes)
	shape.RequestedMaxOutputTokens = nonNegativeInt64(shape.RequestedMaxOutputTokens)
	shape.BodySHA256 = ""
	shape.ToolNames = nil
	shape.Model = safeIdentifier(shape.Model, 128)
	shape.ServiceTier = safeIdentifier(shape.ServiceTier, 64)
	shape.ReasoningEffort = safeIdentifier(shape.ReasoningEffort, 64)
	shape.TopLevelKeys = sanitizeIdentifiers(shape.TopLevelKeys, 64, maxMissingFields)
	// Missing-field markers are our own request-shape paths, including the
	// non-array markers "input[]" and "tools[]"; the section-13 structural
	// grammar governs only the upstream error parameter.
	missing := make([]string, 0, len(shape.MissingRequired))
	for _, value := range shape.MissingRequired {
		if safe := safeShapePath(value); safe != "" && len(missing) < maxMissingFields {
			missing = append(missing, safe)
		}
	}
	shape.MissingRequired = missing
	inputTypes := make(map[string]int)
	for key, count := range shape.InputTypes {
		if safe := safeIdentifier(key, 64); safe != "" && len(inputTypes) < maxMissingFields {
			inputTypes[safe] = nonNegative(count)
		}
	}
	if len(inputTypes) == 0 {
		shape.InputTypes = nil
	} else {
		shape.InputTypes = inputTypes
	}
	shape.InstructionsBytes = nonNegative(shape.InstructionsBytes)
	shape.InputItems = nonNegative(shape.InputItems)
	shape.TextParts = nonNegative(shape.TextParts)
	shape.TextBytes = nonNegative(shape.TextBytes)
	shape.ImageParts = nonNegative(shape.ImageParts)
	shape.FunctionCalls = nonNegative(shape.FunctionCalls)
	shape.FunctionOutputs = nonNegative(shape.FunctionOutputs)
	shape.ToolArgumentBytes = nonNegative(shape.ToolArgumentBytes)
	shape.ToolOutputBytes = nonNegative(shape.ToolOutputBytes)
	shape.ReasoningItems = nonNegative(shape.ReasoningItems)
	shape.ToolDefinitions = nonNegative(shape.ToolDefinitions)
	return shape
}

func sanitizeIdentifiers(values []string, maximum, limit int) []string {
	sanitized := make([]string, 0, len(values))
	for _, value := range values {
		if safe := safeIdentifier(value, maximum); safe != "" && len(sanitized) < limit {
			sanitized = append(sanitized, safe)
		}
	}
	return sanitized
}

func nonNegative(value int) int {
	if value < 0 {
		return 0
	}
	return value
}

func nonNegativeInt64(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

func safeIdentifier(value string, maximum int) string {
	if value == "" || len(value) > maximum || strings.TrimSpace(value) != value {
		return ""
	}
	lower := strings.ToLower(value)
	for _, forbidden := range []string{"bearer", "authorization", "refresh_token", "access_token", "id_token", "api_key", "apikey", "cdx_", "sk-", "secret", "eyj"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	for _, character := range value {
		if unicode.IsLetter(character) || unicode.IsDigit(character) || strings.ContainsRune("-_.:[]/", character) {
			continue
		}
		return ""
	}
	return value
}

func safeSentryRelease(value string) string {
	if value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
		return ""
	}
	lower := strings.ToLower(value)
	for _, forbidden := range []string{"bearer", "authorization", "refresh_token", "access_token", "id_token", "api_key", "apikey", "cdx_", "sk-", "secret", "eyj"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	for _, character := range value {
		if unicode.IsLetter(character) || unicode.IsDigit(character) || strings.ContainsRune("-_.:@+/[]", character) {
			continue
		}
		return ""
	}
	return value
}

// safeParameter keeps only a structural path: one ASCII identifier followed
// by at most 16 ".identifier" or "[decimal]" segments, at most 256 bytes.
func safeParameter(value string) string {
	if !structuralPath(value) {
		return ""
	}
	safe := safeIdentifier(value, 256)
	if safe == "" {
		return ""
	}
	lower := strings.ToLower(safe)
	for _, forbidden := range []string{"authorization", "access_token", "refresh_token", "id_token", "api_key", "apikey"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	return safe
}

func secureDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errors.New("create diagnostics directory")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("diagnostics directory must be an ordinary directory")
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return errors.New("secure diagnostics directory")
	}
	return nil
}

func openAppendRegular(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.New("open diagnostics log")
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open diagnostics log")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("diagnostics log must be a regular file")
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, errors.New("secure diagnostics log")
	}
	return file, nil
}

func (v ProviderKind) Valid() bool { return v == ProviderOpenAI || v == ProviderAnthropic }

func (v AccountRoute) Valid() bool {
	return v == RoutePro || v == RouteEnterprise || v == RouteActiveOAuth
}

func (v TransitionDirection) Valid() bool {
	return v == TransitionNone || v == TransitionAnthropicToOpenAI || v == TransitionOpenAIToAnthropic
}

func (v HandoffOutcome) Valid() bool {
	switch v {
	case HandoffNotNeeded, HandoffGenerated, HandoffReused, HandoffDisabled, HandoffFailedOpen:
		return true
	}
	return false
}

func (v HandoffFailure) Valid() bool {
	switch v {
	case HandoffFailureNone, HandoffFailureTimeout, HandoffFailureCapacity, HandoffFailureInvalidOutput,
		HandoffFailureInvalidRequest, HandoffFailureCredentialMissing, HandoffFailureProvider, HandoffFailureAnchorMissing,
		HandoffFailureAnchorMismatch, HandoffFailureEvicted, HandoffFailureCanceled:
		return true
	}
	return false
}

func (v CommitState) Valid() bool { return v == CommitPrecommit || v == CommitCommitted }

func (v TransportOutcome) Valid() bool {
	switch v {
	case TransportNotDispatched, TransportComplete, TransportUpstreamError, TransportConnectError, TransportTLSError,
		TransportHeaderTimeout, TransportBodyIdleTimeout, TransportStreamError, TransportDownstreamStall,
		TransportClientCanceled, TransportAcceptanceConflict, TransportCommitInvariant, TransportInternalPanic:
		return true
	}
	return false
}

func (v ObserverOutcome) Valid() bool {
	switch v {
	case ObserverNotApplicable, ObserverRecorded, ObserverMissing, ObserverOverflow, ObserverMalformed:
		return true
	}
	return false
}

func keepIf[T ~string](value T, valid bool) T {
	if valid {
		return value
	}
	return ""
}

// safeErrorToken keeps an upstream error type or code only when it matches
// [A-Za-z][A-Za-z0-9._:-]* within 64 bytes and carries no credential marker.
// The marker filter is a deliberate restriction beyond the section-13
// grammar (pre-existing): it can drop a real code such as invalid_api_key.
func safeErrorToken(value string) string {
	if value == "" || len(value) > 64 || !asciiLetter(value[0]) {
		return ""
	}
	for i := 1; i < len(value); i++ {
		if c := value[i]; !asciiLetter(c) && !asciiDigit(c) && !strings.ContainsRune("._:-", rune(c)) {
			return ""
		}
	}
	return safeIdentifier(value, 64)
}

// safeRequestID keeps a local request ID. Local IDs are 26-character
// Crockford base32 ULIDs, which can contain the "eyj" marker (about one in
// 1,560), so an exact ULID skips the substring-marker filter; any other value
// keeps the identifier rules.
func safeRequestID(value string) string {
	if len(value) == 26 && strings.Trim(value, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") == "" {
		return value
	}
	return safeIdentifier(value, 128)
}

// safeUpstreamRequestID keeps exactly the section-13 grammar: 1-128 bytes of
// [A-Za-z0-9._:-]. The credential-marker filter is deliberately not applied:
// the charset already excludes "Bearer <token>" forms, and substring markers
// such as "eyj" would silently drop about one random base62 ID in 1,350.
func safeUpstreamRequestID(value string) string {
	if value == "" || len(value) > 128 {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; !asciiLetter(c) && !asciiDigit(c) && !strings.ContainsRune("._:-", rune(c)) {
			return ""
		}
	}
	return value
}

// safeShapePath keeps a request-shape field path such as "input[2].output"
// or "tools[]" under the pre-existing identifier and credential-marker rules.
func safeShapePath(value string) string {
	safe := safeIdentifier(value, 256)
	if safe == "" {
		return ""
	}
	lower := strings.ToLower(safe)
	for _, forbidden := range []string{"authorization", "access_token", "refresh_token", "id_token", "api_key", "apikey"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	return safe
}

func structuralPath(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	i := 0
	identifier := func() bool {
		if i >= len(value) || !(asciiLetter(value[i]) || value[i] == '_') {
			return false
		}
		for i++; i < len(value) && (asciiLetter(value[i]) || asciiDigit(value[i]) || value[i] == '_'); i++ {
		}
		return true
	}
	if !identifier() {
		return false
	}
	for segments := 0; i < len(value); segments++ {
		if segments == 16 {
			return false
		}
		switch value[i] {
		case '.':
			i++
			if !identifier() {
				return false
			}
		case '[':
			start := i + 1
			for i = start; i < len(value) && asciiDigit(value[i]); i++ {
			}
			if i == start || i >= len(value) || value[i] != ']' {
				return false
			}
			i++
		default:
			return false
		}
	}
	return true
}

func asciiLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

func asciiDigit(c byte) bool { return c >= '0' && c <= '9' }
