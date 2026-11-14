package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// SummaryInstruction is the fixed handoff-summary instruction, identical to
// the Anthropic-source one. It forbids answering or executing the latest
// request, tools, and hidden reasoning, and fixes the closed schema.
const SummaryInstruction = "You are writing a handoff summary of the conversation so far for another assistant that will continue the task. " +
	"Summarize the task state only. Do not answer, continue, or execute the latest user request, and do not call or request any tool. " +
	"Do not include hidden reasoning or chain-of-thought. Reply with exactly one JSON object and nothing else, using exactly this closed schema " +
	"(every field required, no other fields): " +
	`{"version":1,"objective":"string","established_facts":["string"],"decisions":["string"],"constraints":["string"],` +
	`"completed_work":["string"],"relevant_identifiers":["string"],"tool_and_artifact_state":["string"],"unresolved_issues":["string"],"next_actions":["string"]}. ` +
	"objective is at most 4096 bytes; each array has at most 64 strings of at most 2048 bytes; all arrays together hold at most 128 strings."

// Closed, value-free Codex summary errors.
const (
	ErrSummaryInput     provider.Error = "summary_input_invalid"
	ErrSummaryCapacity  provider.Error = "summary_capacity_exhausted"
	ErrSummaryRequest   provider.Error = "summary_request_too_large"
	ErrSummaryTransport provider.Error = "summary_transport_failed"
	ErrSummaryStatus    provider.Error = "summary_upstream_status"
	ErrSummaryOutput    provider.Error = "summary_output_invalid"
)

var summaryInstructionJSON = func() []byte {
	encoded, err := json.Marshal(SummaryInstruction)
	if err != nil {
		panic(err)
	}
	return encoded
}()

// CodexSummaryGenerator produces the Codex-source handoff summary. It is
// hard-pinned to the committed source subscription and model: it uses only
// that subscription's Codex client and internal credentials, ignores every
// caller/native header, never overflows to the sibling subscription, and
// takes its capacity from the same per-subscription limiter as that
// subscription's Codex inference.
type CodexSummaryGenerator struct{ h *Handler }

func NewCodexSummaryGenerator(h *Handler) *CodexSummaryGenerator { return &CodexSummaryGenerator{h: h} }

// Generate owns the single bounded encoded request builder (the M×H clone),
// into which the source projection is written directly, and zeroes/releases
// it exactly once on every path. The Codex Responses transport is SSE-only,
// so the request carries "stream":true; the generator consumes the stream
// internally, bounded by MaxResponseBytes, and never streams to a client.
// A valid usage observation is returned even when the content is invalid.
func (g *CodexSummaryGenerator) Generate(ctx context.Context, in transition.SummaryInput) (transition.SummaryResult, error) {
	if g == nil || g.h == nil || !in.Valid() || in.Source.Provider != provider.KindOpenAI {
		return transition.SummaryResult{}, ErrSummaryInput
	}
	subscription := in.Source.Subscription
	client := g.h.deps.Clients[subscription]
	if client == nil {
		return transition.SummaryResult{}, ErrSummaryInput
	}
	if err := ctx.Err(); err != nil {
		return transition.SummaryResult{}, err
	}
	lease, decision := g.h.deps.Limiter.Acquire(subscription, g.h.deps.Limits)
	if !decision.Allowed {
		return transition.SummaryResult{}, ErrSummaryCapacity
	}
	defer lease.Release()

	builder, err := transition.NewBuilder(in.MaxRequestBytes)
	if err != nil {
		return transition.SummaryResult{}, ErrSummaryRequest
	}
	var once sync.Once
	release := func() { once.Do(builder.Release) }
	defer release()
	scratch := new(transition.Scratch)
	defer scratch.Zero()
	if err := writeCodexSummaryRequest(ctx, builder, scratch, in); err != nil {
		return transition.SummaryResult{}, err
	}
	stream, err := client(ctx, codex.ResponsesRequest{Body: builder.Bytes()})
	release() // the transport has sent (or abandoned) the request
	if err != nil {
		var usage *provider.UsageObservation
		var providerErr *codex.ProviderError
		if errors.As(err, &providerErr) && providerErr.UsagePresent {
			usage = codexObservation(providerErr.Usage, providerErr.StatusCode)
		}
		if ctx.Err() != nil {
			return transition.SummaryResult{Usage: usage}, ctx.Err()
		}
		if providerErr != nil && providerErr.StatusCode > 0 {
			return transition.SummaryResult{Usage: usage}, ErrSummaryStatus
		}
		return transition.SummaryResult{Usage: usage}, ErrSummaryTransport
	}
	defer stream.Close()

	done := &codexItems{out: make([]byte, 0, in.MaxContentBytes), max: in.MaxContentBytes}
	terminal, err := readCodexTerminal(stream, in.MaxResponseBytes, done)
	defer zeroBytes(terminal)
	if err != nil {
		done.zero()
		var usage *provider.UsageObservation
		var providerErr *codex.ProviderError
		if errors.As(err, &providerErr) && providerErr.UsagePresent {
			usage = codexObservation(providerErr.Usage, http200(providerErr.StatusCode))
		}
		if ctx.Err() != nil {
			return transition.SummaryResult{Usage: usage}, ctx.Err()
		}
		return transition.SummaryResult{Usage: usage}, ErrSummaryOutput
	}
	content, usageSpan, cerr := extractCodexSummary(terminal, done)
	var usage *provider.UsageObservation
	if usageSpan != nil {
		if parsed, present, perr := canonical.ParseProviderUsage(usageSpan); perr == nil && present {
			usage = codexObservation(parsed, 200)
		}
	}
	if cerr != nil {
		return transition.SummaryResult{Usage: usage}, cerr
	}
	if _, err := transition.ValidateSummary(content, scratch); err != nil {
		zeroBytes(content)
		return transition.SummaryResult{Usage: usage}, err
	}
	return transition.SummaryResult{Body: content, Usage: usage}, nil
}

func http200(status int) int {
	if status >= 100 && status <= 599 {
		return status
	}
	return 200
}

func codexObservation(usage canonical.ProviderUsage, status int) *provider.UsageObservation {
	observation := &provider.UsageObservation{
		Input: usage.InputTokens, Output: usage.OutputTokens, CacheRead: usage.CacheReadTokens,
		CacheWrite: usage.CacheWriteTokens, Reasoning: usage.ReasoningTokens, Status: status,
	}
	if !observation.Valid() {
		return nil
	}
	return observation
}

func writeCodexSummaryRequest(ctx context.Context, b *transition.Builder, s *transition.Scratch, in transition.SummaryInput) error {
	model, err := json.Marshal(in.Source.ActualModel)
	if err != nil {
		return ErrSummaryInput
	}
	for _, part := range [][]byte{[]byte(`{"model":`), model, []byte(`,"stream":true,"instructions":`), summaryInstructionJSON, []byte(`,"input":`)} {
		if b.Append(part) != nil {
			return ErrSummaryRequest
		}
	}
	bridge := transition.BridgeNone
	if len(in.PriorBridge) > 0 {
		bridge = transition.BridgeActive
	}
	if err := transition.ProjectSourceSummary(ctx, transition.SourceSummaryInput{
		Source: provider.KindOpenAI, Format: transition.SummaryFormatCodexResponses, Conversation: in.Conversation,
		Bridge: in.PriorBridge, BridgeState: bridge,
	}, s, b); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == transition.ErrBuilderOverflow {
			return ErrSummaryRequest
		}
		return err
	}
	if b.Append([]byte(`,"tool_choice":"none","parallel_tool_calls":false,"store":false,"include":[]}`)) != nil {
		return ErrSummaryRequest
	}
	return nil
}

// readCodexTerminal consumes the SSE stream, charging every frame against
// maxBytes and zeroing each frame after inspection (reasoning deltas never
// survive), and returns one bounded copy of the terminal payload
// (response.completed, response.incomplete, or response.failed).
func readCodexTerminal(stream FrameStream, maxBytes int, done *codexItems) ([]byte, error) {
	total := 0
	for {
		frame, err := stream.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, ErrSummaryOutput
			}
			return nil, err
		}
		total += len(frame.Data) + len(frame.Event)
		if total > maxBytes {
			zeroBytes(frame.Data)
			return nil, ErrSummaryOutput
		}
		switch frame.Event {
		case "response.output_item.done":
			// The Codex backend streams each output item here and sends
			// "output":[] in response.completed; validate in place.
			if !done.bad && !done.frame(frame.Data) {
				done.bad = true
			}
		case "response.completed", "response.incomplete", "response.failed":
			// Every terminal payload is kept (bounded) so its usage is
			// recorded; only a completed status can yield content.
			terminal := append(make([]byte, 0, len(frame.Data)), frame.Data...)
			zeroBytes(frame.Data)
			return terminal, nil
		}
		zeroBytes(frame.Data)
	}
}

// extractCodexSummary applies the closed Codex envelope to the terminal
// payload: status completed, exactly one assistant message item whose
// output_text parts concatenate into at most maxContent bytes, and any
// number of discarded reasoning items. The real backend streams the items
// as response.output_item.done frames (already validated into done) and
// sends "output":[] in response.completed; a populated terminal array is
// authoritative. It also returns the usage span.
func extractCodexSummary(terminal []byte, done *codexItems) ([]byte, []byte, error) {
	root := &spanScanner{b: terminal}
	var responseStart, responseEnd int
	haveResponse := false
	if !root.object(0, func(key []byte, escaped bool) bool {
		if keyEquals(key, escaped, "response") {
			if haveResponse {
				return false
			}
			haveResponse = true
			root.ws()
			responseStart = root.i
			if !root.value(1) {
				return false
			}
			responseEnd = root.i
			return true
		}
		return root.value(1)
	}) || !root.end() || !haveResponse {
		done.zero()
		return nil, nil, ErrSummaryOutput
	}
	s := &spanScanner{b: terminal[:responseEnd], i: responseStart}
	var have [3]bool // status, output, usage
	completed := false
	var outputStart, outputEnd int
	var usage []byte
	if !s.object(1, func(key []byte, escaped bool) bool {
		for index, name := range [...]string{"status", "output", "usage"} {
			if !keyEquals(key, escaped, name) {
				continue
			}
			if have[index] {
				return false
			}
			have[index] = true
			s.ws()
			start := s.i
			switch index {
			case 0:
				completed = s.stringIs("completed")
				return s.i > start
			case 1:
				outputStart = start
				if !s.value(2) {
					return false
				}
				outputEnd = s.i
				return true
			default:
				if !s.value(2) {
					return false
				}
				if !bytes.Equal(terminal[start:s.i], []byte("null")) {
					usage = terminal[start:s.i]
				}
				return true
			}
		}
		return s.value(2)
	}) || !have[0] {
		done.zero()
		return nil, nil, ErrSummaryOutput
	}
	fail := func() ([]byte, []byte, error) { done.zero(); return nil, usage, ErrSummaryOutput }
	if !completed || !have[1] || done.bad {
		return fail()
	}
	items := &spanScanner{b: terminal[:outputEnd], i: outputStart}
	if empty := *items; !(empty.consume('[') && empty.end0(']')) {
		// A populated (or non-array) terminal output is validated on its own.
		done.zero()
		if !items.array(2, func() bool { return done.item(items, 3) }) {
			return fail()
		}
	}
	if done.messages != 1 || len(done.out) == 0 {
		return fail()
	}
	return done.out, usage, nil
}

// codexItems applies the closed Codex output-item rules one item at a time:
// any number of discarded reasoning items and exactly one assistant message
// whose output_text parts decode directly into out, the counted content
// builder of capacity max. bad is sticky across streamed items.
type codexItems struct {
	out      []byte
	max      int
	messages int
	bad      bool
}

func (c *codexItems) zero() {
	zeroBytes(c.out)
	c.out = c.out[:0]
	c.messages = 0
}

// frame validates the item of one response.output_item.done payload in place.
func (c *codexItems) frame(data []byte) bool {
	root := &spanScanner{b: data}
	haveItem := false
	return root.object(0, func(key []byte, escaped bool) bool {
		if keyEquals(key, escaped, "item") {
			if haveItem {
				return false
			}
			haveItem = true
			return c.item(root, 1)
		}
		return root.value(1)
	}) && root.end() && haveItem
}

// item validates the output item object at s's cursor (object depth d).
func (c *codexItems) item(s *spanScanner, d int) bool {
	var kind, role [2]int
	var haveKind, haveRole, haveContent bool
	var contentStart, contentEnd int
	if !s.object(d, func(key []byte, escaped bool) bool {
		switch {
		case keyEquals(key, escaped, "type"):
			if haveKind {
				return false
			}
			haveKind = true
			start, end, ok := s.plainString()
			kind = [2]int{start, end}
			return ok
		case keyEquals(key, escaped, "role"):
			if haveRole {
				return false
			}
			haveRole = true
			start, end, ok := s.plainString()
			role = [2]int{start, end}
			return ok
		case keyEquals(key, escaped, "content"):
			if haveContent {
				return false
			}
			haveContent = true
			s.ws()
			contentStart = s.i
			if !s.value(d + 1) {
				return false
			}
			contentEnd = s.i
			return true
		}
		return s.value(d + 1)
	}) || !haveKind {
		return false
	}
	switch string(s.b[kind[0]:kind[1]]) {
	case "reasoning":
		return true
	case "message":
		c.messages++
		if c.messages > 1 || !haveRole || string(s.b[role[0]:role[1]]) != "assistant" || !haveContent {
			return false
		}
		parts := &spanScanner{b: s.b[:contentEnd], i: contentStart}
		return parts.array(d+1, func() bool {
			var partKind, text [2]int
			var haveType, haveText, textEscaped bool
			if !parts.object(d+2, func(key []byte, escaped bool) bool {
				switch {
				case keyEquals(key, escaped, "type"):
					if haveType {
						return false
					}
					haveType = true
					start, end, ok := parts.plainString()
					partKind = [2]int{start, end}
					return ok
				case keyEquals(key, escaped, "text"):
					if haveText {
						return false
					}
					haveText = true
					parts.ws()
					start, end, esc, ok := parts.str()
					text, textEscaped = [2]int{start, end}, esc
					return ok
				}
				return parts.value(d + 3)
			}) || !haveType || string(parts.b[partKind[0]:partKind[1]]) != "output_text" || !haveText {
				return false
			}
			var fits bool
			c.out, fits = appendJSONString(c.out, parts.b[text[0]:text[1]], textEscaped, c.max)
			return fits
		})
	}
	return false
}

// end0 reports whether the next non-space byte is c (consumed).
func (s *spanScanner) end0(c byte) bool {
	s.ws()
	return s.consume(c)
}

func zeroBytes(value []byte) { clear(value[:cap(value)]) }

// ---- bounded in-place JSON span scanner ----

const maxSummaryJSONDepth = 64

type spanScanner struct {
	b []byte
	i int
}

func (s *spanScanner) ws() {
	for s.i < len(s.b) && (s.b[s.i] == ' ' || s.b[s.i] == '\t' || s.b[s.i] == '\n' || s.b[s.i] == '\r') {
		s.i++
	}
}

func (s *spanScanner) consume(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *spanScanner) end() bool {
	s.ws()
	return s.i == len(s.b)
}

func (s *spanScanner) literal(lit string) bool {
	if bytes.HasPrefix(s.b[s.i:], []byte(lit)) {
		s.i += len(lit)
		return true
	}
	return false
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// str scans one validated string at the cursor and returns its body span.
func (s *spanScanner) str() (start, end int, escaped, ok bool) {
	if !s.consume('"') {
		return 0, 0, false, false
	}
	start = s.i
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			end = s.i
			s.i++
			return start, end, escaped, true
		case c == '\\':
			escaped = true
			s.i++
			if s.i >= len(s.b) {
				return 0, 0, false, false
			}
			switch s.b[s.i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				s.i++
			case 'u':
				if s.i+4 >= len(s.b) {
					return 0, 0, false, false
				}
				for k := 1; k <= 4; k++ {
					if !isHexDigit(s.b[s.i+k]) {
						return 0, 0, false, false
					}
				}
				s.i += 5
			default:
				return 0, 0, false, false
			}
		case c < 0x20:
			return 0, 0, false, false
		case c < utf8.RuneSelf:
			s.i++
		default:
			r, size := utf8.DecodeRune(s.b[s.i:])
			if r == utf8.RuneError && size <= 1 {
				return 0, 0, false, false
			}
			s.i += size
		}
	}
	return 0, 0, false, false
}

// plainString scans an unescaped string value (closed identifiers).
func (s *spanScanner) plainString() (start, end int, ok bool) {
	s.ws()
	start, end, escaped, ok := s.str()
	return start, end, ok && !escaped
}

func (s *spanScanner) stringIs(want string) bool {
	start, end, ok := s.plainString()
	return ok && string(s.b[start:end]) == want
}

func (s *spanScanner) number() bool {
	start := s.i
	s.consume('-')
	digits := func() bool {
		begin := s.i
		for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
			s.i++
		}
		return s.i > begin
	}
	if !s.consume('0') && !digits() {
		return false
	}
	if s.consume('.') && !digits() {
		return false
	}
	if s.consume('e') || s.consume('E') {
		if !s.consume('+') {
			s.consume('-')
		}
		if !digits() {
			return false
		}
	}
	return s.i > start
}

func (s *spanScanner) object(depth int, member func(key []byte, escaped bool) bool) bool {
	if depth > maxSummaryJSONDepth {
		return false
	}
	s.ws()
	if !s.consume('{') {
		return false
	}
	s.ws()
	if s.consume('}') {
		return true
	}
	for {
		s.ws()
		start, end, escaped, ok := s.str()
		if !ok {
			return false
		}
		s.ws()
		if !s.consume(':') || !member(s.b[start:end], escaped) {
			return false
		}
		s.ws()
		if s.consume(',') {
			continue
		}
		return s.consume('}')
	}
}

func (s *spanScanner) array(depth int, element func() bool) bool {
	if depth > maxSummaryJSONDepth {
		return false
	}
	s.ws()
	if !s.consume('[') {
		return false
	}
	s.ws()
	if s.consume(']') {
		return true
	}
	for {
		if !element() {
			return false
		}
		s.ws()
		if s.consume(',') {
			continue
		}
		return s.consume(']')
	}
}

func (s *spanScanner) value(depth int) bool {
	if depth > maxSummaryJSONDepth {
		return false
	}
	s.ws()
	if s.i >= len(s.b) {
		return false
	}
	switch s.b[s.i] {
	case '{':
		return s.object(depth, func([]byte, bool) bool { return s.value(depth + 1) })
	case '[':
		return s.array(depth, func() bool { return s.value(depth + 1) })
	case '"':
		_, _, _, ok := s.str()
		return ok
	case 't':
		return s.literal("true")
	case 'f':
		return s.literal("false")
	case 'n':
		return s.literal("null")
	}
	return s.number()
}

func keyEquals(key []byte, escaped bool, name string) bool {
	if !escaped {
		return string(key) == name
	}
	decoded, ok := appendJSONString(make([]byte, 0, len(key)), key, true, len(key))
	return ok && string(decoded) == name
}

// appendJSONString decodes one validated JSON string body into out without
// exceeding max bytes.
func appendJSONString(out, raw []byte, escaped bool, max int) ([]byte, bool) {
	if !escaped {
		if len(out)+len(raw) > max {
			return out, false
		}
		return append(out, raw...), true
	}
	for i := 0; i < len(raw); {
		c := raw[i]
		if c != '\\' {
			if len(out) >= max {
				return out, false
			}
			out = append(out, c)
			i++
			continue
		}
		i++
		var r rune
		switch raw[i] {
		case '"', '\\', '/':
			r = rune(raw[i])
		case 'b':
			r = '\b'
		case 'f':
			r = '\f'
		case 'n':
			r = '\n'
		case 'r':
			r = '\r'
		case 't':
			r = '\t'
		case 'u':
			r = hexRune(raw[i+1 : i+5])
			i += 4
			if utf16.IsSurrogate(r) {
				r2 := utf8.RuneError
				if i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
					r2 = hexRune(raw[i+3 : i+7])
				}
				if decoded := utf16.DecodeRune(r, r2); decoded != utf8.RuneError {
					r = decoded
					i += 6
				} else {
					r = utf8.RuneError
				}
			}
		}
		i++
		if len(out)+utf8.RuneLen(r) > max {
			return out, false
		}
		out = utf8.AppendRune(out, r)
	}
	return out, true
}

func hexRune(p []byte) rune {
	var r rune
	for _, c := range p {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c - 'a' + 10)
		default:
			r |= rune(c - 'A' + 10)
		}
	}
	return r
}
