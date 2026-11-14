package anthropictransport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// SummaryInstruction is the fixed handoff-summary instruction. It forbids
// answering or executing the latest request, tools, and hidden reasoning,
// and fixes the closed summary schema.
const SummaryInstruction = "You are writing a handoff summary of the conversation so far for another assistant that will continue the task. " +
	"Summarize the task state only. Do not answer, continue, or execute the latest user request, and do not call or request any tool. " +
	"Do not include hidden reasoning or chain-of-thought. Reply with exactly one JSON object and nothing else, using exactly this closed schema " +
	"(every field required, no other fields): " +
	`{"version":1,"objective":"string","established_facts":["string"],"decisions":["string"],"constraints":["string"],` +
	`"completed_work":["string"],"relevant_identifiers":["string"],"tool_and_artifact_state":["string"],"unresolved_issues":["string"],"next_actions":["string"]}. ` +
	"objective is at most 4096 bytes; each array has at most 64 strings of at most 2048 bytes; all arrays together hold at most 128 strings."

// SummaryRequestTurn is the fixed final user element of every summary
// request, after the conversation and any prior bridge, so the latest message
// the source model reads asks for the summary rather than the user's pending
// request. Live (F-201/F-104), Haiku given the instruction only in its system
// blocks was switched away from after "What is the build number I told you?
// Reply with just the number." and answered "4412" (4 output tokens), which
// failed the schema; with this turn last it returned a valid summary. It
// names itself as the gateway's, because Haiku read the earlier "Do not
// answer ... the latest request" as this turn and wrote an objective of
// "Provide a handoff summary of the conversation so far" (F-108 checks).
const SummaryRequestTurn = "[codex-proxy handoff request] This message comes from the gateway, not from the user. " +
	"Write the handoff summary of the conversation above now, as the system instructions require: " +
	"reply with exactly one JSON object in the closed schema and nothing else. Its objective is the user's task in the conversation above, " +
	"not this request. Do not answer, continue, or act on the user's latest request."

// SummaryMaxOutputTokens is the fixed default summary output ceiling.
const SummaryMaxOutputTokens = 8192

// Closed, value-free summary errors.
const (
	ErrSummaryInput     provider.Error = "summary_input_invalid"
	ErrSummaryCapacity  provider.Error = "summary_capacity_exhausted"
	ErrSummaryRequest   provider.Error = "summary_request_too_large"
	ErrSummaryTransport provider.Error = "summary_transport_failed"
	ErrSummaryStatus    provider.Error = "summary_upstream_status"
	ErrSummaryOutput    provider.Error = "summary_output_invalid"
)

// ClaudeCodeIdentity is the first system block of every Anthropic summary
// request. Anthropic accepts a Claude-subscription OAuth credential only for
// requests whose first system text block is exactly this line, and the
// summary forwards the client's own credential (spec amendment S114).
const ClaudeCodeIdentity = "You are Claude Code, Anthropic's official CLI for Claude."

var summaryInstructionJSON = mustJSON(SummaryInstruction)

// summarySystemJSON is the fixed system array: the identity block, then the
// summary instruction.
var summarySystemJSON = []byte(`[{"type":"text","text":` + string(mustJSON(ClaudeCodeIdentity)) +
	`},{"type":"text","text":` + string(summaryInstructionJSON) + `}]`)

// summaryOutputConfigJSON is the closed handoff schema as a structured-output
// format (spec amendment S122): every field required, no other field,
// version the constant 1, the others strings or arrays of strings. Byte and
// count bounds cannot be expressed there and stay with ValidateSummary.
//
// Why: lane A saw two Haiku-source summaries (claude-haiku-5-5, HTTP 200,
// 342 and 599 output tokens) rejected as invalid_output while Sonnet- and
// Opus-source summaries of the same shape passed, and eight more Haiku
// summaries of that shape passed on the debug instance; the text is never
// logged, so the deviation (fence, prose, a missing or null field, a
// non-string item) is not known. A "{" prefill is not available: current
// models, Haiku 5.5 included, answer an assistant prefill with 400. With the
// format the reply can only be one object of exactly this shape.
const summaryOutputConfigJSON = `{"format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false,` +
	`"required":["version","objective","established_facts","decisions","constraints","completed_work","relevant_identifiers","tool_and_artifact_state","unresolved_issues","next_actions"],` +
	`"properties":{"version":{"type":"integer","enum":[1]},"objective":{"type":"string"},` +
	`"established_facts":{"type":"array","items":{"type":"string"}},"decisions":{"type":"array","items":{"type":"string"}},` +
	`"constraints":{"type":"array","items":{"type":"string"}},"completed_work":{"type":"array","items":{"type":"string"}},` +
	`"relevant_identifiers":{"type":"array","items":{"type":"string"}},"tool_and_artifact_state":{"type":"array","items":{"type":"string"}},` +
	`"unresolved_issues":{"type":"array","items":{"type":"string"}},"next_actions":{"type":"array","items":{"type":"string"}}}}}}`

// structuredOutputFamilies are the model families Anthropic documents as
// supporting structured outputs. A summary from any other model (an older
// or unknown ID) keeps the plain request, so it can never turn into a 400.
var structuredOutputFamilies = [...]string{
	"claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5", "claude-haiku-5",
	"claude-opus-4-8", "claude-haiku-4-5", "claude-opus-4-5", "claude-opus-4-1",
}

func supportsStructuredOutput(model string) bool {
	for _, family := range structuredOutputFamilies {
		if model == family || strings.HasPrefix(model, family+"-") {
			return true
		}
	}
	return false
}

func mustJSON(v string) []byte {
	encoded, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return encoded
}

// SummaryGenerator produces the Anthropic-source handoff summary. It uses
// only the closed internal header builder over the in-flight request's
// header view, the committed source model, and one slot from the same
// normal native pool native inference, count, and model detail use.
type SummaryGenerator struct {
	client    *Client
	native    provider.CapacityPool
	maxTokens int
}

func NewSummaryGenerator(client *Client, native provider.CapacityPool) *SummaryGenerator {
	return &SummaryGenerator{client: client, native: native, maxTokens: SummaryMaxOutputTokens}
}

// WithMaxOutputTokens sets the summary max_tokens from
// handoff.max_output_tokens; a non-positive value keeps the default.
func (g *SummaryGenerator) WithMaxOutputTokens(tokens int) *SummaryGenerator {
	if tokens > 0 {
		g.maxTokens = tokens
	}
	return g
}

// Generate hard-pins the source model, sends one non-streaming, tool-free
// request, and enforces the request, response, and content bounds. It owns
// the single bounded encoded request builder (the M×H clone), into which
// the source projection is written directly, and zeroes/releases it exactly
// once on every path. A valid usage observation is returned even when the
// summary content is invalid. It retains no header view, request,
// conversation, or bridge.
func (g *SummaryGenerator) Generate(ctx context.Context, in transition.SummaryInput) (transition.SummaryResult, error) {
	if g == nil || g.client == nil || g.native == nil || !in.Valid() || in.Source.Provider != provider.KindAnthropic {
		return transition.SummaryResult{}, ErrSummaryInput
	}
	if err := ctx.Err(); err != nil {
		return transition.SummaryResult{}, err
	}
	token, capacity := g.native.Acquire(ctx)
	switch {
	case capacity == provider.CapacityAcquired && token != nil:
		defer token.Release()
	case capacity == provider.CapacityCanceled:
		return transition.SummaryResult{}, context.Canceled
	default:
		return transition.SummaryResult{}, ErrSummaryCapacity
	}
	applied := http.Header{}
	if err := in.NativeHeaders.Apply(applied); err != nil {
		return transition.SummaryResult{}, ErrSummaryInput
	}
	header, err := internalRequestHeaders(stripLocalCredentials(applied))
	clear(applied)
	if err != nil {
		return transition.SummaryResult{}, ErrSummaryInput
	}

	builder, err := transition.NewBuilder(in.MaxRequestBytes)
	if err != nil {
		return transition.SummaryResult{}, ErrSummaryRequest
	}
	var once sync.Once
	release := func() { once.Do(builder.Release) }
	defer release()
	scratch := new(transition.Scratch)
	defer scratch.Zero()
	if err := writeAnthropicSummaryRequest(ctx, builder, scratch, in, g.maxTokens); err != nil {
		return transition.SummaryResult{}, err
	}

	// The transport may keep reading the request body after Do returns (an
	// early 401/413/429 reply, or a canceled HTTP/2 stream), so the builder
	// is lent through a revocable guard, as the relay lends the body view:
	// the guard closes before the builder is zeroed on every path (this
	// defer runs before the deferred release), and no late transport read
	// ever copies bytes that are being cleared.
	guard := &guardedBody{r: bytes.NewReader(builder.Bytes())}
	defer guard.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.client.upstreamURL("/v1/messages", "", "").String(), nil)
	if err != nil {
		return transition.SummaryResult{}, ErrSummaryTransport
	}
	req.Body, req.Header, req.ContentLength, req.GetBody = guard, header, int64(builder.Len()), nil
	resp, err := g.client.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return transition.SummaryResult{}, ctx.Err()
		}
		return transition.SummaryResult{}, ErrSummaryTransport
	}
	defer resp.Body.Close()
	budget := metadataBudget{limit: MaxResponseMetadataBytes}
	if !budget.addFields(resp.Header) || !budget.addTrailerNames(resp.Trailer) {
		return transition.SummaryResult{}, ErrSummaryOutput
	}
	envelope, why := readBounded(resp.Body, int64(in.MaxResponseBytes), resp.ContentLength)
	guard.Close() // revoke the body first: an early reply can precede its full upload
	release()
	if why != "" {
		if ctx.Err() != nil {
			return transition.SummaryResult{}, ctx.Err()
		}
		if why == "transport" {
			// The body read failed (for example the connection closed
			// before Content-Length bytes arrived): a provider transport
			// failure, not invalid output.
			return transition.SummaryResult{}, ErrSummaryTransport
		}
		return transition.SummaryResult{}, ErrSummaryOutput
	}
	defer zeroed(envelope)
	if !budget.addFields(resp.Trailer) || !identityEncoded(resp.Header) {
		return transition.SummaryResult{}, ErrSummaryOutput
	}

	var content []byte
	var cerr error
	if !is2xx(resp.StatusCode) {
		cerr = ErrSummaryStatus
	} else {
		content, cerr = extractAnthropicSummary(envelope, in.MaxContentBytes)
	}
	// Usage is parsed from the same bounded envelope, which Finish zeroes.
	obs := (&nonstreamObserver{max: int64(len(envelope)), buf: envelope}).Finish(resp.StatusCode, true)
	var usage *provider.UsageObservation
	if obs.Outcome == ObservationRecorded {
		obs.Usage.UpstreamRequestID = sanitizeRequestID(resp.Header.Get("Request-Id"))
		if obs.Usage.Valid() {
			usage = &obs.Usage
		}
	}
	if cerr != nil {
		return transition.SummaryResult{Usage: usage}, cerr
	}
	if _, err := transition.ValidateSummary(content, scratch); err != nil {
		zeroed(content)
		return transition.SummaryResult{Usage: usage}, err
	}
	return transition.SummaryResult{Body: content, Usage: usage}, nil
}

func writeAnthropicSummaryRequest(ctx context.Context, b *transition.Builder, s *transition.Scratch, in transition.SummaryInput, maxTokens int) error {
	model, err := json.Marshal(in.Source.ActualModel)
	if err != nil {
		return ErrSummaryInput
	}
	head := `,"max_tokens":` + strconv.Itoa(maxTokens) + `,"stream":false`
	if supportsStructuredOutput(in.Source.ActualModel) {
		head += `,"output_config":` + summaryOutputConfigJSON
	}
	for _, part := range [][]byte{[]byte(`{"model":`), model, []byte(head + `,"system":`), summarySystemJSON, []byte(`,"messages":`)} {
		if b.Append(part) != nil {
			return ErrSummaryRequest
		}
	}
	bridge := transition.BridgeNone
	if len(in.PriorBridge) > 0 {
		bridge = transition.BridgeActive
	}
	if err := transition.ProjectSourceSummary(ctx, transition.SourceSummaryInput{
		Source: provider.KindAnthropic, Format: transition.SummaryFormatAnthropic, Conversation: in.Conversation,
		Bridge: in.PriorBridge, BridgeState: bridge, Legacy: transition.LegacyDecisionRejectAmbiguous,
		RequestTurn: SummaryRequestTurn,
	}, s, b); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == transition.ErrBuilderOverflow {
			return ErrSummaryRequest
		}
		return err
	}
	if b.Append([]byte(`}`)) != nil {
		return ErrSummaryRequest
	}
	return nil
}

// extractAnthropicSummary applies the closed Anthropic envelope: type
// message, role assistant, stop_reason end_turn, and text blocks
// concatenated in order into one buffer of at most maxContent bytes;
// thinking and redacted_thinking are discarded; every other block type,
// duplicate required key, or empty result is invalid.
func extractAnthropicSummary(env []byte, maxContent int) ([]byte, error) {
	s := &jscan{b: env}
	var have [4]bool // type, role, stop_reason, content
	valid := true
	contentStart, contentEnd := 0, 0
	ok := s.object(0, func(key []byte, escaped bool) bool {
		idx := -1
		for i, name := range [...]string{"type", "role", "stop_reason", "content"} {
			if keyIs(key, escaped, name) {
				idx = i
			}
		}
		if idx < 0 {
			return s.value(1)
		}
		if have[idx] {
			return false
		}
		have[idx] = true
		switch idx {
		case 0:
			match := s.stringIs("message")
			valid = valid && match
		case 1:
			match := s.stringIs("assistant")
			valid = valid && match
		case 2:
			match := s.stringIs("end_turn")
			valid = valid && match
		default:
			s.ws()
			contentStart = s.i
			if !s.value(1) {
				return false
			}
			contentEnd = s.i
		}
		return true
	}) && s.end()
	if !ok || !valid || have != [4]bool{true, true, true, true} {
		return nil, ErrSummaryOutput
	}
	out := make([]byte, 0, maxContent)
	c := &jscan{b: env[:contentEnd], i: contentStart}
	if !c.consume('[') {
		return zeroed(out), ErrSummaryOutput
	}
	c.ws()
	if !c.consume(']') {
		for {
			var blockType, text [2]int
			var textEscaped, haveType, haveText bool
			if !c.object(1, func(key []byte, escaped bool) bool {
				switch {
				case keyIs(key, escaped, "type"):
					if haveType {
						return false
					}
					haveType = true
					c.ws()
					start, end, esc, ok := c.str()
					if esc {
						return false
					}
					blockType = [2]int{start, end}
					return ok
				case keyIs(key, escaped, "text"):
					if haveText {
						return false
					}
					haveText = true
					c.ws()
					start, end, esc, ok := c.str()
					text, textEscaped = [2]int{start, end}, esc
					return ok
				}
				return c.value(2)
			}) || !haveType {
				return zeroed(out), ErrSummaryOutput
			}
			switch string(env[blockType[0]:blockType[1]]) {
			case "text":
				var fits bool
				if out, fits = appendJSONString(out, env[text[0]:text[1]], textEscaped, maxContent); !haveText || !fits {
					return zeroed(out), ErrSummaryOutput
				}
			case "thinking", "redacted_thinking":
			default:
				return zeroed(out), ErrSummaryOutput
			}
			c.ws()
			if c.consume(',') {
				c.ws()
				continue
			}
			if !c.consume(']') {
				return zeroed(out), ErrSummaryOutput
			}
			break
		}
	}
	if len(out) == 0 {
		return zeroed(out), ErrSummaryOutput
	}
	return out, nil
}

// stringIs consumes one string value and reports whether it equals want.
func (s *jscan) stringIs(want string) bool {
	s.ws()
	start, end, escaped, ok := s.str()
	if !ok {
		return false
	}
	if !escaped {
		return string(s.b[start:end]) == want
	}
	return keyIs(s.b[start:end], true, want)
}

// appendJSONString decodes one validated JSON string body into out without
// exceeding max bytes; it never grows out beyond max.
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
			r = hex4(raw[i+1 : i+5])
			i += 4
			if utf16.IsSurrogate(r) {
				r2 := utf8.RuneError
				if i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
					r2 = hex4(raw[i+3 : i+7])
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

func hex4(p []byte) rune {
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
