package transition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

var testMarkerKey = bytes.Repeat([]byte{'k'}, 32)

func mintTestMarker(t testing.TB, key []byte) string {
	t.Helper()
	m, err := MintMarker(key, MarkerRoutePro, bytes.NewReader(make([]byte, 16)))
	if err != nil {
		t.Fatal(err)
	}
	return m.String()
}

const nativeSignature = "EqQBCkYIBRgCKkD+native/opaque=="

// summaryConversation exercises every source-element class. The %s verbs are
// the verified marker and a foreign (unverifiable) marker.
func summaryConversation(t testing.TB) string {
	verified := mintTestMarker(t, testMarkerKey)
	foreign := mintTestMarker(t, bytes.Repeat([]byte{'x'}, 32))
	return `{"model":"claude-x","max_tokens":10,"stream":true,"messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"content":[{"type":"thinking","thinking":"proxy thought","signature":"` + verified + `"},{"type":"text","text":"answer"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"/a"}}],"role":"assistant","extra":1},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"file"}]},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBO"}},{"type":"document","source":{"type":"text","media_type":"text/plain","data":"doc"}}]},` +
		`{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"},{"type":"thinking","thinking":"native","signature":"` + nativeSignature + `"}]},` +
		`{"role":"assistant","content":[ {"type":"thinking","thinking":"n2","signature":"` + foreign + `"} , {"type" : "text", "text":"spaced"} ]},` +
		`{"role":"user","content":[{"type":"text","text":"latest","cache_control":{"type":"ephemeral"}}]}` +
		`],"system":"sys"}`
}

// summaryGolden carries tool_use/tool_result blocks as text blocks holding
// their escaped block JSON: the summary request declares no tools, and
// Anthropic rejects tool blocks in a request without them. Image and document
// blocks become the fixed placeholder text blocks (F-401).
const summaryGolden = `[{"content":"hello","role":"user"},` +
	`{"content":[{"type":"text","text":"answer"},{"type":"text","text":"{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"Read\",\"input\":{\"path\":\"/a\"}}"}],"role":"assistant"},` +
	`{"content":[{"type":"text","text":"{\"type\":\"tool_result\",\"tool_use_id\":\"toolu_1\",\"content\":[{\"type\":\"text\",\"text\":\"file\"}]}"},{"type":"text","text":"[image omitted]"},{"type":"text","text":"[document omitted]"}],"role":"user"},` +
	`{"content":[{"type" : "text", "text":"spaced"}],"role":"assistant"},` +
	`{"content":[{"type":"text","text":"latest","cache_control":{"type":"ephemeral"}}],"role":"user"}]`

const summaryPrefix = `{"messages":`

func runSummary(t *testing.T, in SourceSummaryInput) (string, error, *Scratch, *Builder) {
	t.Helper()
	if in.Format == SummaryFormatInvalid {
		in.Format = SummaryFormatAnthropic
	}
	s := new(Scratch)
	b, err := NewBuilder(1 << 16)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append([]byte(summaryPrefix)); err != nil {
		t.Fatal(err)
	}
	err = ProjectSourceSummary(context.Background(), in, s, b)
	return string(b.Bytes()), err, s, b
}

func assertRestored(t *testing.T, s *Scratch, b *Builder) {
	t.Helper()
	if !scratchIsZero(s) {
		t.Fatal("scratch not zeroed")
	}
	if string(b.Bytes()) != summaryPrefix {
		t.Fatalf("builder partially committed: %q", b.Bytes())
	}
	for _, c := range b.buf[b.n:] {
		if c != 0 {
			t.Fatal("builder tail not zeroed")
		}
	}
}

func TestSourceSummaryProjectionGolden(t *testing.T) {
	conv := summaryConversation(t)
	for _, src := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
		t.Run(string(src), func(t *testing.T) {
			body := newTestBody(conv)
			in := SourceSummaryInput{Source: src, Conversation: body, BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous}
			got, err, s, _ := runSummary(t, in)
			if err != nil {
				t.Fatal(err)
			}
			if got != summaryPrefix+summaryGolden {
				t.Fatalf("projection =\n%s\nwant\n%s", got, summaryPrefix+summaryGolden)
			}
			if !scratchIsZero(s) {
				t.Fatal("scratch not zeroed on success")
			}
			if string(body.b) != conv || body.clones != 0 {
				t.Fatalf("outer body mutated or cloned (clones=%d)", body.clones)
			}
			again, err, _, _ := runSummary(t, in)
			if err != nil || again != got {
				t.Fatal("projection not deterministic")
			}
		})
	}
}

func TestSourceSummaryProjectionBridge(t *testing.T) {
	conv := summaryConversation(t)
	bridge := `{"version":1,"objective":"say \"hi\"\tnow\\é"}`
	bridge += "\n\tline\r"
	escaped := jsonEscapeForTest(bridge)
	wantActive := summaryPrefix + strings.TrimSuffix(summaryGolden, "]") +
		`,{"content":[{"type":"text","text":"` + jsonEscapeForTest(priorBridgePrologue) + escaped + jsonEscapeForTest(priorBridgeEpilogue) + `"}],"role":"user"}]`
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(conv), Bridge: []byte(bridge), BridgeState: BridgeActive})
	if err != nil || got != wantActive {
		t.Fatalf("active bridge projection = %v\n%s\nwant\n%s", err, got, wantActive)
	}
	got, err, _, _ = runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(conv), Bridge: []byte(bridge), BridgeState: BridgeCandidate})
	if err != nil || got != summaryPrefix+summaryGolden || strings.Contains(got, "objective") {
		t.Fatalf("candidate bridge was not excluded: %v %s", err, got)
	}
	for name, in := range map[string]SourceSummaryInput{
		"active empty":   {Source: provider.KindOpenAI, BridgeState: BridgeActive},
		"invalid state":  {Source: provider.KindOpenAI, Bridge: []byte(bridge)},
		"bridge control": {Source: provider.KindOpenAI, Bridge: []byte("a\x01"), BridgeState: BridgeActive},
		"bridge utf8":    {Source: provider.KindOpenAI, Bridge: []byte("a\xff"), BridgeState: BridgeActive},
	} {
		in.Conversation = newTestBody(conv)
		_, err, s, b := runSummary(t, in)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		assertRestored(t, s, b)
	}
}

func jsonEscapeForTest(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\r", `\r`)
	return r.Replace(s)
}

func TestSourceSummaryProjectionLegacy(t *testing.T) {
	legacy := `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"old","signature":"` + strings.Repeat("ab", 32) + `"},{"type":"text","text":"a"}]}]}`
	unsigned := `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"old"},{"type":"text","text":"a"}]}]}`
	want := summaryPrefix + `[{"content":"q","role":"user"},{"content":[{"type":"text","text":"a"}],"role":"assistant"}]`
	for _, conv := range []string{legacy, unsigned} {
		_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindAnthropic, Conversation: newTestBody(conv), BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous})
		if !errors.Is(err, ErrLegacyThinkingProvenanceUnavailable) {
			t.Fatalf("ambiguous legacy error = %v", err)
		}
		assertRestored(t, s, b)
	}
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindAnthropic, Conversation: newTestBody(legacy), BridgeState: BridgeNone, Legacy: LegacyDecisionTreatAsProxy})
	if err != nil || got != want {
		t.Fatalf("treat-as-proxy projection = %v %s", err, got)
	}
	got, err, _, _ = runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(legacy), BridgeState: BridgeNone})
	if err != nil || got != want {
		t.Fatalf("codex-source projection = %v %s", err, got)
	}
	_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindAnthropic, Conversation: newTestBody(legacy), BridgeState: BridgeNone})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("invalid legacy decision error = %v", err)
	}
	assertRestored(t, s, b)
}

func TestSourceSummaryProjectionRejects(t *testing.T) {
	for name, conv := range map[string]string{
		"not json":           `{"messages":[`,
		"root array":         `[]`,
		"no messages":        `{"model":"m"}`,
		"messages object":    `{"messages":{}}`,
		"message string":     `{"messages":["x"]}`,
		"missing role":       `{"messages":[{"content":"x"}]}`,
		"tool role":          `{"messages":[{"role":"tool","content":"x"}]}`,
		"developer role":     `{"messages":[{"role":"developer","content":"x"}]}`,
		"cased system role":  `{"messages":[{"role":"System","content":"x"}]}`,
		"system role array":  `{"messages":[{"role":["system"],"content":"x"}]}`,
		"system no content":  `{"messages":[{"role":"system"}]}`,
		"system content num": `{"messages":[{"role":"system","content":1}]}`,
		"missing content":    `{"messages":[{"role":"user"}]}`,
		"content number":     `{"messages":[{"role":"user","content":1}]}`,
		"duplicate messages": `{"messages":[],"messages":[]}`,
		"duplicate content":  `{"messages":[{"role":"user","content":"a","content":"b"}]}`,
		"duplicate type":     `{"messages":[{"role":"user","content":[{"type":"text","type":"thinking","text":"a"}]}]}`,
		"trailing data":      `{"messages":[]} {}`,
		"scalar block":       `{"messages":[{"role":"user","content":["x"]}]}`,
		"nested array block": `{"messages":[{"content":[["x"]],"role":"assistant","z":1}]}`,
		"array message":      `{"messages":[[1]]}`,
		"depth":              `{"messages":[{"role":"user","content":[{"type":"text","x":` + nested("[", "]", 61) + `}]}]}`,
	} {
		_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(conv), BridgeState: BridgeNone})
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		assertRestored(t, s, b)
	}
	_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormat(9), Conversation: newTestBody(`{"messages":[]}`), BridgeState: BridgeNone})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("invalid format error = %v", err)
	}
	assertRestored(t, s, b)
	_, err, s, b = runSummary(t, SourceSummaryInput{Source: provider.Kind("x"), Conversation: newTestBody(`{"messages":[]}`), BridgeState: BridgeNone})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("invalid source error = %v", err)
	}
	assertRestored(t, s, b)
}

func TestSourceSummaryProjectionEscapedKeys(t *testing.T) {
	conv := `{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"` + nativeSignature + `","thinking":"t"},{"type":"text","text":"v"}]}]}`
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(conv), BridgeState: BridgeNone})
	if want := summaryPrefix + `[{"content":[{"type":"text","text":"v"}],"role":"assistant"}]`; err != nil || got != want {
		t.Fatalf("escaped keys projection = %v %s", err, got)
	}
}

func TestSourceSummaryProjectionOverflow(t *testing.T) {
	conv := summaryConversation(t)
	s := new(Scratch)
	b, _ := NewBuilder(len(summaryPrefix) + len(summaryGolden) - 1)
	_ = b.Append([]byte(summaryPrefix))
	err := ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, Conversation: newTestBody(conv), BridgeState: BridgeNone}, s, b)
	if !errors.Is(err, ErrBuilderOverflow) {
		t.Fatalf("overflow error = %v", err)
	}
	assertRestored(t, s, b)
	b2, _ := NewBuilder(len(summaryPrefix) + len(summaryGolden))
	_ = b2.Append([]byte(summaryPrefix))
	if err := ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, Conversation: newTestBody(conv), BridgeState: BridgeNone}, s, b2); err != nil {
		t.Fatalf("exact-capacity projection = %v", err)
	}
}

func TestSourceSummaryProjectionCleanup(t *testing.T) {
	conv := summaryConversation(t)
	in := func(body *testBody) SourceSummaryInput {
		return SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, Conversation: body, BridgeState: BridgeNone}
	}
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		body := newTestBody(conv)
		body.onRead = func(n int) {
			if n == 20 {
				cancel()
			}
		}
		s := new(Scratch)
		b, _ := NewBuilder(1 << 16)
		_ = b.Append([]byte(summaryPrefix))
		if err := ProjectSourceSummary(ctx, in(body), s, b); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error = %v", err)
		}
		assertRestored(t, s, b)
	})
	t.Run("panic", func(t *testing.T) {
		body := newTestBody(conv)
		body.onRead = func(n int) {
			if n == 60 {
				panic("reader panic")
			}
		}
		s := new(Scratch)
		b, _ := NewBuilder(1 << 16)
		_ = b.Append([]byte(summaryPrefix))
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("panic swallowed")
				}
			}()
			_ = ProjectSourceSummary(context.Background(), in(body), s, b)
		}()
		assertRestored(t, s, b)
	})
}

func TestSourceSummaryProjectionAllocation(t *testing.T) {
	big := `{"messages":[{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 4<<20) + `"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"` + strings.Repeat("t", 4<<20) + `","signature":"` + nativeSignature + `"},{"type":"text","text":"a"}]}]}`
	body := newTestBody(big)
	body.chunk = 0
	s := new(Scratch)
	b, _ := NewBuilder(len(big))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, Conversation: body, BridgeState: BridgeNone}, s, b); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if d := after.TotalAlloc - before.TotalAlloc; d > 64<<10 {
		t.Fatalf("projector allocated %d bytes for an %d-byte body", d, len(big))
	}
	if body.clones != 0 || b.Len() != 4<<20+len(`[{"content":[{"type":"text","text":""}],"role":"user"},{"content":[{"type":"text","text":"a"}],"role":"assistant"}]`) {
		t.Fatalf("clones=%d len=%d", body.clones, b.Len())
	}
}

// codexConversation is summaryConversation with "role" first in every message.
func codexConversation(t testing.TB) string {
	conv := summaryConversation(t)
	conv = strings.Replace(conv, `{"content":[{"type":"thinking","thinking":"proxy thought"`, `{"role":"assistant","content":[{"type":"thinking","thinking":"proxy thought"`, 1)
	return strings.Replace(conv, `],"role":"assistant","extra":1}`, `],"extra":1}`, 1)
}

func codexGolden() string {
	toolUse := `{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"/a"}}`
	toolResult := `{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"file"}]}`
	return `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"},{"type":"output_text","text":"` + jsonEscapeForTest(toolUse) + `"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + jsonEscapeForTest(toolResult) + `"},{"type":"input_text","text":"[image omitted]"},{"type":"input_text","text":"[document omitted]"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"spaced"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"latest"}]}]`
}

func TestSourceSummaryProjectionCodexGolden(t *testing.T) {
	conv := codexConversation(t)
	for _, src := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
		body := newTestBody(conv)
		got, err, s, _ := runSummary(t, SourceSummaryInput{Source: src, Format: SummaryFormatCodexResponses, Conversation: body, BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous})
		if err != nil || got != summaryPrefix+codexGolden() {
			t.Fatalf("%s codex projection = %v\n%s\nwant\n%s", src, err, got, summaryPrefix+codexGolden())
		}
		if !json.Valid([]byte(got[len(summaryPrefix):])) || !scratchIsZero(s) || body.clones != 0 || string(body.b) != conv {
			t.Fatal("codex projection invalid JSON, dirty scratch, or touched body")
		}
	}
	bridge := "{\"version\":1}\n\t\"q\""
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatCodexResponses, Conversation: newTestBody(conv), Bridge: []byte(bridge), BridgeState: BridgeActive})
	want := summaryPrefix + strings.TrimSuffix(codexGolden(), "]") +
		`,{"type":"message","role":"user","content":[{"type":"input_text","text":"` + jsonEscapeForTest(priorBridgePrologue+bridge+priorBridgeEpilogue) + `"}]}]`
	if err != nil || got != want {
		t.Fatalf("codex bridge projection = %v\n%s\nwant\n%s", err, got, want)
	}
	got, err, _, _ = runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatCodexResponses, Conversation: newTestBody(conv), Bridge: []byte(bridge), BridgeState: BridgeCandidate})
	if err != nil || got != summaryPrefix+codexGolden() {
		t.Fatal("codex candidate bridge not excluded")
	}
	_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatCodexResponses, Conversation: newTestBody(summaryConversation(t)), BridgeState: BridgeNone})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("content-before-role codex error = %v", err)
	}
	assertRestored(t, s, b)
}

// claudeCodeSystemConversation has the message shape Claude Code 2.1.318
// sends (live F-201 capture, values replaced): besides user and assistant
// turns, the messages array carries role:"system" entries, one with an extra
// output_config member, one with string content after every user turn, and a
// final one with a cache_control text block after the latest user turn.
const claudeCodeSystemConversation = `{"model":"claude-haiku-5-5","max_tokens":32000,"stream":true,"messages":[` +
	`{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":"Remember: codename BLUE-HERON-7731."}]},` +
	`{"role":"system","content":"session notes","output_config":{"effort":"low"}},` +
	`{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + nativeSignature + `"},{"type":"text","text":"NOTED"}]},` +
	`{"role":"user","content":"What is the codename?"},` +
	`{"role":"system","content":[{"type":"text","text":"turn \"notes\"","cache_control":{"type":"ephemeral"}}]}` +
	`]}`

// F-201/F-104, live on Claude Code 2.1.318 (session a5e4b6be): turn 1 on
// gpt-claude-pro-5-6-sol-normal, turn 2 resumed on Haiku. Turn 2's body held
// 11 messages, 4 of them role:"system" (#1, #4, #7, #10). The projector
// rejected #1 with ErrSourceSummaryInput, so no summary request was ever
// sent in either direction and every boundary logged handoff_failure
// "provider". A system entry cannot simply keep its role either: Anthropic
// answered such a summary request with 400 "messages.23: role 'system' must
// precede an 'assistant' message or end the array", because the summary
// appends its own user elements (prior bridge, request turn) after the
// conversation's trailing system entry. So a system entry is projected as
// user-role conversation data in both formats; the summary request's own
// fixed instruction stays its only instruction channel.
func TestSourceSummaryProjectionKeepsClaudeCodeSystemMessages(t *testing.T) {
	wantAnthropic := `[{"content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":"Remember: codename BLUE-HERON-7731."}],"role":"user"},` +
		`{"content":"session notes","role":"user"},` +
		`{"content":[{"type":"text","text":"NOTED"}],"role":"assistant"},` +
		`{"content":"What is the codename?","role":"user"},` +
		`{"content":[{"type":"text","text":"turn \"notes\"","cache_control":{"type":"ephemeral"}}],"role":"user"}]`
	wantCodex := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"<system-reminder>ctx</system-reminder>"},{"type":"input_text","text":"Remember: codename BLUE-HERON-7731."}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"session notes"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"NOTED"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"What is the codename?"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"turn \"notes\""}]}]`
	for _, tc := range []struct {
		name   string
		source provider.Kind
		format SummaryFormat
		want   string
	}{
		{"anthropic source", provider.KindAnthropic, SummaryFormatAnthropic, wantAnthropic},
		{"codex source", provider.KindOpenAI, SummaryFormatCodexResponses, wantCodex},
	} {
		body := newTestBody(claudeCodeSystemConversation)
		got, err, s, _ := runSummary(t, SourceSummaryInput{Source: tc.source, Format: tc.format, Conversation: body, BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous})
		if err != nil || got != summaryPrefix+tc.want {
			t.Fatalf("%s projection = %v\n%s\nwant\n%s", tc.name, err, got, summaryPrefix+tc.want)
		}
		if !json.Valid([]byte(got[len(summaryPrefix):])) || !scratchIsZero(s) || body.clones != 0 || string(body.b) != claudeCodeSystemConversation {
			t.Fatalf("%s: invalid JSON, dirty scratch, or touched body", tc.name)
		}
		if strings.Contains(got, `"system"`) || strings.Contains(got, "output_config") {
			t.Fatalf("%s: system role or non-content member survived: %s", tc.name, got)
		}
	}
	// Codex format still needs "role" before "content", system included.
	_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatCodexResponses,
		Conversation: newTestBody(`{"messages":[{"content":"x","role":"system"}]}`), BridgeState: BridgeNone})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("content-before-role system message error = %v", err)
	}
	assertRestored(t, s, b)
	// A directive-only system entry (content []) carries no conversation
	// text and is dropped like any message left without content.
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic,
		Conversation: newTestBody(`{"messages":[{"role":"user","content":"q"},{"role":"system","content":[],"output_config":{"effort":"low"}}]}`), BridgeState: BridgeNone})
	if want := summaryPrefix + `[{"content":"q","role":"user"}]`; err != nil || got != want {
		t.Fatalf("directive-only system entry = %v %s", err, got)
	}
}

// The request turn is the summary request's fixed final user element, after
// the conversation and any active prior bridge. Live (F-201/F-104), Haiku
// given only the system-block instruction answered the conversation's latest
// request instead: asked "What is the build number I told you? Reply with
// just the number.", the summary came back as the 4 bytes "4412" (handoff row
// output_tokens 4) and failed the schema. With the request turn last, the
// latest message the source model sees asks for the summary.
func TestSourceSummaryProjectionRequestTurn(t *testing.T) {
	const turn = "Write the \"summary\" now.\n"
	conv := `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"system","content":"notes"}]}`
	for _, tc := range []struct {
		format SummaryFormat
		bridge string
		want   string
	}{
		{SummaryFormatAnthropic, "", `[{"content":"q","role":"user"},{"content":"a","role":"assistant"},{"content":"notes","role":"user"},` +
			`{"content":[{"type":"text","text":"` + jsonEscapeForTest(turn) + `"}],"role":"user"}]`},
		{SummaryFormatAnthropic, "{}", `[{"content":"q","role":"user"},{"content":"a","role":"assistant"},{"content":"notes","role":"user"},` +
			`{"content":[{"type":"text","text":"` + jsonEscapeForTest(priorBridgePrologue+"{}"+priorBridgeEpilogue) + `"}],"role":"user"},` +
			`{"content":[{"type":"text","text":"` + jsonEscapeForTest(turn) + `"}],"role":"user"}]`},
		{SummaryFormatCodexResponses, "{}", `[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"notes"}]},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + jsonEscapeForTest(priorBridgePrologue+"{}"+priorBridgeEpilogue) + `"}]},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + jsonEscapeForTest(turn) + `"}]}]`},
	} {
		in := SourceSummaryInput{Source: provider.KindOpenAI, Format: tc.format, Conversation: newTestBody(conv), BridgeState: BridgeNone, RequestTurn: turn}
		if tc.bridge != "" {
			in.Bridge, in.BridgeState = []byte(tc.bridge), BridgeActive
		}
		got, err, _, _ := runSummary(t, in)
		if err != nil || got != summaryPrefix+tc.want || !json.Valid([]byte(got[len(summaryPrefix):])) {
			t.Fatalf("format %d bridge %q = %v\n%s\nwant\n%s", tc.format, tc.bridge, err, got, summaryPrefix+tc.want)
		}
	}
	// An empty conversation still ends with the request turn.
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(`{"messages":[]}`), BridgeState: BridgeNone, RequestTurn: "go"})
	if want := summaryPrefix + `[{"content":[{"type":"text","text":"go"}],"role":"user"}]`; err != nil || got != want {
		t.Fatalf("empty conversation = %v %s", err, got)
	}
	// A request turn the summary validator would not admit is rejected.
	for _, bad := range []string{"a\x00", "a\x01", "a\xff"} {
		_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Conversation: newTestBody(conv), BridgeState: BridgeNone, RequestTurn: bad})
		if !errors.Is(err, ErrSourceSummaryInput) {
			t.Fatalf("request turn %q error = %v", bad, err)
		}
		assertRestored(t, s, b)
	}
}

func TestSourceSummaryProjectionCodexOverflow(t *testing.T) {
	conv := codexConversation(t)
	full := len(summaryPrefix) + len(codexGolden())
	for _, capacity := range []int{full - 1, full - 40, len(summaryPrefix) + 100} {
		s := new(Scratch)
		b, _ := NewBuilder(capacity)
		_ = b.Append([]byte(summaryPrefix))
		err := ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatCodexResponses, Conversation: newTestBody(conv), BridgeState: BridgeNone}, s, b)
		if !errors.Is(err, ErrBuilderOverflow) {
			t.Fatalf("capacity %d error = %v", capacity, err)
		}
		assertRestored(t, s, b)
	}
}

// Release zeroes every byte the builder held and leaves it empty. Only the
// region past a failed projection was ever inspected, so a Release that
// stopped clearing its buffer passed every test.
func TestBuilderReleaseZeroes(t *testing.T) {
	b, err := NewBuilder(16)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append([]byte("secret")); err != nil {
		t.Fatal(err)
	}
	held := b.buf
	b.Release()
	if !bytes.Equal(held, make([]byte, len(held))) || b.Len() != 0 || len(b.Bytes()) != 0 {
		t.Fatalf("released builder still holds %q (len %d)", held, b.Len())
	}
}

// ---- Task 13: target projection, injection, provenance ----

const testBridge = "{\"version\":1,\"objective\":\"fix \\\"bug\\\"\"}"

func bridgeBlock(doc string) string {
	return `{"type":"text","text":"` + jsonEscapeForTest(targetBridgePrologue+doc+targetBridgeEpilogue) + `"}`
}

type targetRun struct {
	res TargetResult
	err error
	out string
	s   *Scratch
	b   *Builder
}

func runTarget(t *testing.T, in TargetInput, capacity int) targetRun {
	t.Helper()
	if in.MarkerKey == nil {
		in.MarkerKey = testMarkerKey
	}
	if in.Legacy == LegacyDecisionInvalid {
		in.Legacy = LegacyDecisionRejectAmbiguous
	}
	s := new(Scratch)
	b := mustBuilder(t, capacity)
	res, err := ProjectTarget(context.Background(), in, s, b)
	if !scratchIsZero(s) {
		t.Fatal("scratch not zeroed")
	}
	for _, c := range b.buf[b.n:] {
		if c != 0 {
			t.Fatal("builder spare capacity not zeroed")
		}
	}
	return targetRun{res, err, string(b.Bytes()), s, b}
}

// projected returns the dispatch bytes: the builder when changed, else the body.
func (r targetRun) projected(body string) string {
	if r.res.Changed {
		return r.out
	}
	if r.out != "" {
		panic("unchanged projection wrote the builder")
	}
	return body
}

func TestTargetProjectionRejectsInvalidInput(t *testing.T) {
	key := testAnchorKey(t)
	body := `{"messages":[{"role":"user","content":"q"}]}`
	a := anchorOf(t, body, 0, key)
	valid := TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), MarkerKey: testMarkerKey, Legacy: LegacyDecisionRejectAmbiguous}
	if r := runTarget(t, valid, 1<<10); r.err != nil {
		t.Fatalf("valid input rejected: %v", r.err)
	}
	for name, mut := range map[string]func(*TargetInput){
		"target":         func(in *TargetInput) { in.Target = "x" },
		"conversation":   func(in *TargetInput) { in.Conversation = nil },
		"legacy":         func(in *TargetInput) { in.Legacy = LegacyDecision(9) },
		"marker key":     func(in *TargetInput) { in.MarkerKey = []byte("short") },
		"bridge anchor":  func(in *TargetInput) { in.Bridge, in.AnchorKey = []byte(testBridge), key },
		"bridge key":     func(in *TargetInput) { in.Bridge, in.Anchor = []byte(testBridge), a },
		"bridge control": func(in *TargetInput) { in.Bridge, in.Anchor, in.AnchorKey = []byte("a\x01"), a, key },
		"bridge utf8":    func(in *TargetInput) { in.Bridge, in.Anchor, in.AnchorKey = []byte("a\xff"), a, key },
		"bridge empty":   func(in *TargetInput) { in.Bridge, in.Anchor, in.AnchorKey = []byte{}, a, key },
	} {
		in := valid
		mut(&in)
		if r := runTarget(t, in, 1<<10); !errors.Is(r.err, ErrTargetInput) || r.out != "" {
			t.Fatalf("%s: err = %v out=%q", name, r.err, r.out)
		}
	}
	if _, err := ProjectTarget(context.Background(), valid, nil, mustBuilder(t, 8)); err == nil {
		t.Fatal("nil scratch accepted")
	}
	if _, err := ProjectTarget(context.Background(), valid, new(Scratch), nil); err == nil {
		t.Fatal("nil builder accepted")
	}
}

func mutatorConversation(t testing.TB) (body, verified string) {
	verified = mintTestMarker(t, testMarkerKey)
	foreign := mintTestMarker(t, bytes.Repeat([]byte{'x'}, 32))
	body = `{"model":"m","unknown":{"z":[1,2.50,"\u00e9"]},"messages":[` +
		`{"role":"user","content":"q"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"p","signature":"` + verified + `"},{"type":"thinking","thinking":"n","signature":"` + nativeSignature + `"},{"type":"redacted_thinking","data":"r"},{"type":"thinking","thinking":"f","signature":"` + foreign + `"},{"type":"text","text":"a"},{"type":"tool_use","id":"toolu_\u0031","name":"Read","input":{}}]},` +
		`{"role":"assistant","content":[{"type":"redacted_thinking","data":"only"}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_\u0031","content":"ok"},{"type":"text","text":"latest","cache_control":{"type":"ephemeral"}}]}` +
		`],"stream":true}`
	return body, verified
}

func TestMutatorSanitationOrderGoldens(t *testing.T) {
	body, verified := mutatorConversation(t)
	foreign := mintTestMarker(t, bytes.Repeat([]byte{'x'}, 32))
	head := `{"model":"m","unknown":{"z":[1,2.50,"\u00e9"]},"messages":[{"role":"user","content":"q"},`
	tail := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_\u0031","content":"ok"},{"type":"text","text":"latest","cache_control":{"type":"ephemeral"}}]}],"stream":true}`
	tool := `{"type":"text","text":"a"},{"type":"tool_use","id":"toolu_\u0031","name":"Read","input":{}}`
	sameAnthropic := head + `{"role":"assistant","content":[{"type":"thinking","thinking":"n","signature":"` + nativeSignature + `"},{"type":"redacted_thinking","data":"r"},{"type":"thinking","thinking":"f","signature":"` + foreign + `"},` + tool + `]},` +
		`{"role":"assistant","content":[{"type":"redacted_thinking","data":"only"}]},` + tail
	boundary := head + `{"role":"assistant","content":[` + tool + `]},` + tail
	for _, c := range []struct {
		name     string
		target   provider.Kind
		boundary bool
		want     string
		removed  int
	}{
		{"anthropic same provider removes only verified", provider.KindAnthropic, false, sameAnthropic, 1},
		{"anthropic boundary removes all thinking", provider.KindAnthropic, true, boundary, 5},
		{"codex same provider is byte-identical", provider.KindOpenAI, false, body, 0},
		{"codex boundary removes all thinking", provider.KindOpenAI, true, boundary, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			tb := newTestBody(body)
			r := runTarget(t, TargetInput{Target: c.target, Conversation: tb, Boundary: c.boundary}, len(body))
			if r.err != nil || r.projected(body) != c.want || r.res.Removed != c.removed || r.res.Bridge != BridgeOutcomeNotRequested {
				t.Fatalf("got %v %+v\n%s\nwant\n%s", r.err, r.res, r.projected(body), c.want)
			}
			if r.res.Changed != (c.want != body) || string(tb.b) != body || tb.clones != 0 {
				t.Fatal("outer body mutated/cloned or Changed wrong")
			}
			if !json.Valid([]byte(r.projected(body))) {
				t.Fatal("invalid JSON")
			}
		})
	}
	_ = verified
}

func TestRestartCleanupVerifiedMarkerEveryAnthropicPath(t *testing.T) {
	verified := mintTestMarker(t, testMarkerKey)
	if !VerifyMarker(testMarkerKey, verified).Valid() {
		t.Fatal("fixture marker does not verify with the Task 1 codec")
	}
	tampered := verified[:len(verified)-1] + "A"
	if verified[len(verified)-1] == 'A' {
		tampered = verified[:len(verified)-1] + "B"
	}
	blk := func(sig string) string { return `{"type":"thinking","thinking":"t","signature":"` + sig + `"}` }
	body := `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[` + blk(verified) + `,` + blk(tampered) + `,{"type":"text","text":"a"}]},{"role":"user","content":"z"}]}`
	want := `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[` + blk(tampered) + `,{"type":"text","text":"a"}]},{"role":"user","content":"z"}]}`
	// Inference and count projection share ProjectTarget.
	r := runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body)}, len(body))
	if r.err != nil || r.out != want {
		t.Fatalf("target cleanup = %v %s", r.err, r.out)
	}
	// A suspended bridge never suppresses the cleanup nor triggers boundary sanitization.
	key := testAnchorKey(t)
	stale := anchorOf(t, `{"messages":[{"role":"user","content":"other"}]}`, 0, key)
	r = runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), Bridge: []byte(testBridge), Anchor: stale, AnchorKey: key}, len(body))
	if r.err != nil || r.out != want || r.res.Bridge != BridgeOutcomeSuspended {
		t.Fatalf("suspended cleanup = %v %+v %s", r.err, r.res, r.out)
	}
	// Stateless projection.
	p, err := NewStateless(Policy{}, testMarkerKey).Project(context.Background(), newTestBody(body), provider.KindAnthropic)
	if err != nil || string(p.Body().Clone()) != want {
		t.Fatalf("stateless cleanup = %v", err)
	}
	p.Release()
	// Anthropic-source summary.
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindAnthropic, Conversation: newTestBody(body), BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous})
	if err != nil || strings.Contains(got, verified) || strings.Contains(got, `"thinking"`) {
		t.Fatalf("summary cleanup = %v %s", err, got)
	}
	// The cleanup repeats deterministically on a resent history.
	again := runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body)}, len(body))
	if again.out != want {
		t.Fatal("cleanup not deterministic")
	}
}

func injectAt(t *testing.T, body string, boundary bool, capacity int) (targetRun, Anchor) {
	t.Helper()
	key := testAnchorKey(t)
	s, b := new(Scratch), mustBuilder(t, len(body)+64)
	a, err := BoundaryAnchor(context.Background(), newTestBody(body), key, s, b)
	if err != nil || !a.Valid() {
		t.Fatalf("BoundaryAnchor: %v %+v", err, a)
	}
	return runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), Boundary: boundary,
		Bridge: []byte(testBridge), Anchor: a, AnchorKey: key}, capacity), a
}

func TestInjectionWrapperAndPlacement(t *testing.T) {
	blk := bridgeBlock(testBridge)
	for _, c := range []struct{ name, body, want string }{
		{"string content", `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"late\u0073t"}]}`,
			`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":[{"type":"text","text":"late\u0073t"},` + blk + `]}]}`},
		{"array content", `{"messages":[{"role":"user","content":[ {"type":"text","text":"x","cache_control":{"type":"ephemeral"}} ],"z":1}]}`,
			`{"messages":[{"role":"user","content":[ {"type":"text","text":"x","cache_control":{"type":"ephemeral"}} ,` + blk + `],"z":1}]}`},
		{"empty array", `{"messages":[{"content":[],"role":"user"}]}`, `{"messages":[{"content":[` + blk + `],"role":"user"}]}`},
		{"latest user before assistant prefill", `{"messages":[{"role":"user","content":"u"},{"role":"assistant","content":"pre"}]}`,
			`{"messages":[{"role":"user","content":[{"type":"text","text":"u"},` + blk + `]},{"role":"assistant","content":"pre"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := injectAt(t, c.body, true, 1<<12)
			if r.err != nil || r.out != c.want || r.res.Bridge != BridgeOutcomeInjected || !r.res.Changed {
				t.Fatalf("got %v %+v\n%s\nwant\n%s", r.err, r.res, r.out, c.want)
			}
			if !json.Valid([]byte(r.out)) || strings.Contains(r.out, `"system"`) {
				t.Fatal("invalid output or system prompt touched")
			}
		})
	}
	sys := `{"system":[{"type":"text","text":"S"}],"messages":[{"role":"user","content":"a"}]}`
	r, _ := injectAt(t, sys, true, 1<<12)
	if r.err != nil || !strings.HasPrefix(r.out, `{"system":[{"type":"text","text":"S"}],`) {
		t.Fatalf("system prompt changed: %s", r.out)
	}
}

func TestInjectionNoSyntheticUserTurn(t *testing.T) {
	key := testAnchorKey(t)
	for _, body := range []string{
		`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + nativeSignature + `"},{"type":"text","text":"a"}]}]}`,
		`{"messages":[{"role":"user"}]}`,
		`{"messages":[]}`,
	} {
		s, b := new(Scratch), mustBuilder(t, 1<<10)
		a, err := BoundaryAnchor(context.Background(), newTestBody(body), key, s, b)
		if err != nil || a.Valid() {
			t.Fatalf("%s: anchor %+v %v", body, a, err)
		}
		// Explicit none: the boundary-sanitized request still proceeds.
		r := runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), Boundary: true}, 1<<10)
		out := r.projected(body)
		if r.err != nil || strings.Contains(out, `"thinking"`) || strings.Count(out, `"role":"user"`) != strings.Count(body, `"role":"user"`) {
			t.Fatalf("%s: %v %s", body, r.err, out)
		}
	}
}

func TestInjectionExactEncoderBytes(t *testing.T) {
	doc := "{\"objective\":\"q\\\"b\\\\ <&> \u00e9😀\u2028 \t\n\r\"}"
	raw := []byte("{\"objective\":\"<&>\t\n\r\\\"é😀\u2028\u007f\"}")
	for _, bridge := range [][]byte{[]byte(doc), raw} {
		key := testAnchorKey(t)
		body := `{"messages":[{"role":"user","content":"x"}]}`
		a := anchorOf(t, body, 0, key)
		r := runTarget(t, TargetInput{Target: provider.KindOpenAI, Conversation: newTestBody(body), Bridge: bridge, Anchor: a, AnchorKey: key}, 1<<12)
		want := `{"messages":[{"role":"user","content":[{"type":"text","text":"x"},` + bridgeBlock(string(bridge)) + `]}]}`
		if r.err != nil || r.out != want {
			t.Fatalf("encoder bytes = %v\n%s\nwant\n%s", r.err, r.out, want)
		}
		var decoded struct {
			Messages []struct {
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(r.out), &decoded); err != nil || decoded.Messages[0].Content[1].Text != targetBridgePrologue+string(bridge)+targetBridgeEpilogue {
			t.Fatalf("bridge does not round-trip: %v", err)
		}
		if strings.Contains(r.out, `\u003c`) || strings.Contains(r.out, `\u00e9`) && !strings.Contains(string(bridge), `\u00e9`) {
			t.Fatal("HTML or non-ASCII escaping used")
		}
	}
}

func TestInjectionOverheadFailOpen(t *testing.T) {
	verified := mintTestMarker(t, testMarkerKey)
	body := `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + verified + `"},{"type":"text","text":"a"}]},{"role":"user","content":"u"}]}`
	sanitized := `{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"}]},{"role":"user","content":"u"}]}`
	injected := `{"messages":[{"role":"assistant","content":[{"type":"text","text":"a"}]},{"role":"user","content":[{"type":"text","text":"u"},` + bridgeBlock(testBridge) + `]}]}`
	r, _ := injectAt(t, body, false, len(injected))
	if r.err != nil || r.out != injected || r.res.Bridge != BridgeOutcomeInjected {
		t.Fatalf("exact bound: %v %+v %s", r.err, r.res, r.out)
	}
	r, _ = injectAt(t, body, false, len(injected)-1)
	if r.err != nil || r.out != sanitized || r.res.Bridge != BridgeOutcomeOverflow || r.res.Removed != 1 {
		t.Fatalf("over bound must fail open to the sanitized request: %v %+v %s", r.err, r.res, r.out)
	}
	plain := `{"messages":[{"role":"user","content":"u"}]}`
	r, _ = injectAt(t, plain, false, len(plain))
	if r.err != nil || r.res.Changed || r.res.Bridge != BridgeOutcomeOverflow || r.out != "" {
		t.Fatalf("unchanged overflow: %v %+v", r.err, r.res)
	}
}

func TestMutatorSuspensionAndReapplication(t *testing.T) {
	key := testAnchorKey(t)
	u0 := `{"role":"user","content":"first"}`
	a0 := `{"role":"assistant","content":"x"}`
	boundary := `{"messages":[` + u0 + `,` + a0 + `,{"role":"user","content":"switch now"}]}`
	a := anchorOf(t, boundary, 2, key)
	blk := bridgeBlock(testBridge)
	run := func(body string) targetRun {
		return runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), Bridge: []byte(testBridge), Anchor: a, AnchorKey: key}, 1<<12)
	}
	later := `{"messages":[` + u0 + `,` + a0 + `,{"role":"user","content":"switch now","cache_control":null},{"role":"assistant","content":"y"},{"role":"user","content":"next"}]}`
	laterSame := `{"messages":[` + u0 + `,` + a0 + `,{"role":"user","content":"switch now"},{"role":"assistant","content":"y"},{"role":"user","content":"next"}]}`
	want := `{"messages":[` + u0 + `,` + a0 + `,{"role":"user","content":[{"type":"text","text":"switch now"},` + blk + `]},{"role":"assistant","content":"y"},{"role":"user","content":"next"}]}`
	for i := 0; i < 2; i++ {
		if r := run(laterSame); r.err != nil || r.out != want || r.res.Bridge != BridgeOutcomeInjected {
			t.Fatalf("reapplication %d: %v %+v %s", i, r.err, r.res, r.out)
		}
	}
	for name, body := range map[string]string{
		"message-level change": later,
		"pruned prefix":        `{"messages":[` + a0 + `,{"role":"user","content":"switch now"},{"role":"user","content":"next"}]}`,
		"truncated":            `{"messages":[` + u0 + `,` + a0 + `]}`,
		"compacted":            `{"messages":[{"role":"user","content":"summary"}]}`,
	} {
		r := run(body)
		if r.err != nil || r.res.Changed || r.res.Bridge != BridgeOutcomeSuspended || strings.Contains(r.out, "codex-proxy handoff") {
			t.Fatalf("%s: must suspend without relocation: %v %+v %s", name, r.err, r.res, r.out)
		}
	}
	if r := run(laterSame); r.out != want {
		t.Fatal("exact ordinal and HMAC did not reapply after suspension")
	}
}

func TestMutatorCleanupAndNoRetention(t *testing.T) {
	body, verified := mutatorConversation(t)
	in := func(tb *testBody) TargetInput {
		return TargetInput{Target: provider.KindAnthropic, Conversation: tb, MarkerKey: testMarkerKey, Legacy: LegacyDecisionRejectAmbiguous}
	}
	assertClean := func(t *testing.T, s *Scratch, b *Builder) {
		t.Helper()
		if !scratchIsZero(s) || string(b.Bytes()) != "pre" {
			t.Fatal("scratch or builder not restored")
		}
		for _, c := range b.buf[b.n:] {
			if c != 0 {
				t.Fatal("builder tail retains bytes")
			}
		}
	}
	for _, n := range []int{3, 30} {
		ctx, cancel := context.WithCancel(context.Background())
		tb := newTestBody(body)
		tb.onRead = func(k int) {
			if k == n {
				cancel()
			}
		}
		s, b := new(Scratch), mustBuilder(t, 1<<12)
		_ = b.Append([]byte("pre"))
		if _, err := ProjectTarget(ctx, in(tb), s, b); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel at %d: %v", n, err)
		}
		assertClean(t, s, b)
		cancel()
	}
	// Count the reads of a full three-pass run, then panic inside the
	// writing pass, after bytes have been written into the builder.
	counter := newTestBody(body)
	if r := runTarget(t, in(counter), 1<<12); r.err != nil || !r.res.Changed {
		t.Fatal(r.err)
	}
	panicAt := counter.reads - counter.reads/6
	tb := newTestBody(body)
	tb.onRead = func(k int) {
		if k == panicAt {
			panic("reader panic")
		}
	}
	s, b := new(Scratch), mustBuilder(t, 1<<12)
	_ = b.Append([]byte("pre"))
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		_, _ = ProjectTarget(context.Background(), in(tb), s, b)
	}()
	assertClean(t, s, b)
	s, b = new(Scratch), mustBuilder(t, 1<<12)
	_ = b.Append([]byte("pre"))
	if _, err := ProjectTarget(context.Background(), in(newTestBody(body[:len(body)-2])), s, b); err == nil {
		t.Fatal("truncated body accepted")
	}
	assertClean(t, s, b)
	// Success retains no removed raw thinking in spare capacity.
	r := runTarget(t, in(newTestBody(body)), 1<<12)
	if r.err != nil || bytes.Contains(r.b.buf, []byte(verified)) {
		t.Fatalf("removed marker bytes retained: %v", r.err)
	}
}

func TestMutatorAllocation(t *testing.T) {
	verified := mintTestMarker(t, testMarkerKey)
	big := `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"` + strings.Repeat("t", 4<<20) + `","signature":"` + verified + `"},{"type":"text","text":"a"}]},{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("u", 4<<20) + `"}]}]}`
	body := newTestBody(big)
	body.chunk = 0
	key := testAnchorKey(t)
	s, b := new(Scratch), mustBuilder(t, len(big)+1<<12)
	a, err := BoundaryAnchor(context.Background(), body, key, s, b)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := ProjectTarget(context.Background(), TargetInput{Target: provider.KindAnthropic, Conversation: body, MarkerKey: testMarkerKey,
		Legacy: LegacyDecisionRejectAmbiguous, Bridge: []byte(testBridge), Anchor: a, AnchorKey: key}, s, b)
	runtime.ReadMemStats(&after)
	if err != nil || res.Bridge != BridgeOutcomeInjected {
		t.Fatal(err)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 64<<10 || body.clones != 0 {
		t.Fatalf("mutator allocated %d bytes (clones=%d)", d, body.clones)
	}
}

func testEpochPolicy(t *testing.T) Policy {
	t.Helper()
	enc := func(v any) []byte {
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		_ = e.Encode(v)
		return buf.Bytes()
	}
	hexsum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	f := enc(map[string]any{"claude_code_build": "claude-cli/2.1.0", "native_model_ids": []string{"claude-x"}, "native_redacted_thinking_observed": false,
		"native_thinking_all_signed": true, "native_thinking_legacy_hex_observed": false, "native_unsigned_thinking_observed": false,
		"pro_codex_thinking_signed": true, "schema": "codex-proxy/legacy-thinking-probe/v1"})
	r := enc(map[string]any{"claude_code_build": "claude-cli/2.1.0", "epoch": 1, "native_model_ids": []string{"claude-x"}, "not_after": "2026-10-31T23:59:59Z",
		"probe_fixture_sha256": hexsum(f), "schema": "codex-proxy/legacy-thinking-compat/v1"})
	st := enc(map[string]any{"fixture": "fixture-" + hexsum(f) + ".json", "record": "record-" + hexsum(r) + ".json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1"})
	p, err := ValidateCompatibilityFS(fstest.MapFS{"state.json": {Data: st}, "fixture-" + hexsum(f) + ".json": {Data: f}, "record-" + hexsum(r) + ".json": {Data: r}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLegacyUserAgentBuildExtraction(t *testing.T) {
	for _, c := range []struct {
		values []string
		want   string
	}{
		{nil, ""},
		{[]string{""}, ""},
		{[]string{"curl/8.0"}, ""},
		{[]string{"claude-cli/2.1.0 (external, cli)"}, "claude-cli/2.1.0"},
		{[]string{"claude-code/2.1.0"}, "claude-code/2.1.0"},
		{[]string{"claude-cli/2.1.0", "claude-cli/2.1.0"}, ""},
		{[]string{"claude-cli/2.1.0 claude-cli/2.1.0"}, ""},
		{[]string{"claude-cli/2.1.0\x01"}, ""},
		{[]string{"claude-cli/2.1.0\t(x)"}, ""},
		{[]string{"claude-cli/2.1.\u00e9"}, ""},
		{[]string{"claude-cli/" + strings.Repeat("9", 117)}, "claude-cli/" + strings.Repeat("9", 117)},
		{[]string{"claude-cli/" + strings.Repeat("9", 118)}, ""},
	} {
		h := http.Header{}
		for _, v := range c.values {
			h.Add("User-Agent", v)
		}
		if got := LegacyBuild(h); got != c.want {
			t.Fatalf("LegacyBuild(%q) = %q, want %q", c.values, got, c.want)
		}
	}
}

func TestLegacyUserAgentRoutingMatrix(t *testing.T) {
	policy := testEpochPolicy(t)
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	agents := map[string][]string{
		"absent":    nil,
		"invalid":   {"claude-cli/2.1.0\x7f"},
		"duplicate": {"claude-cli/2.1.0", "claude-cli/2.1.0"},
		"other":     {"claude-cli/2.0.9"},
		"exact":     {"claude-cli/2.1.0 (external, cli)"},
	}
	ordinary := `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"n","signature":"` + nativeSignature + `"},{"type":"text","text":"a"}]},{"role":"user","content":"z"}]}`
	legacyBodies := map[string]string{
		"hex":      strings.Replace(ordinary, nativeSignature, strings.Repeat("0f", 32), 1),
		"unsigned": strings.Replace(ordinary, `,"signature":"`+nativeSignature+`"`, ``, 1),
	}
	for _, switched := range []bool{false, true} {
		for ua, values := range agents {
			h := http.Header{}
			for _, v := range values {
				h.Add("User-Agent", v)
			}
			decision := policy.DecideLegacyThinking(now, true, LegacyBuild(h), "claude-x")
			if decision == LegacyDecisionInvalid {
				t.Fatalf("%s: invalid decision", ua)
			}
			name := fmt.Sprintf("switched=%v/ua=%s", switched, ua)
			r := runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(ordinary), Boundary: switched, Legacy: decision}, 1<<12)
			if r.err != nil {
				t.Fatalf("%s/ordinary: %v", name, r.err)
			}
			for kind, body := range legacyBodies {
				r := runTarget(t, TargetInput{Target: provider.KindAnthropic, Conversation: newTestBody(body), Boundary: switched, Legacy: decision}, 1<<12)
				// Codex-bound requests never apply the Anthropic-bound legacy rejection.
				c := runTarget(t, TargetInput{Target: provider.KindOpenAI, Conversation: newTestBody(body), Boundary: switched, Legacy: decision}, 1<<12)
				if c.err != nil || c.res.Changed != switched {
					t.Fatalf("%s/%s codex: %v %+v", name, kind, c.err, c.res)
				}
				if ua != "exact" {
					if !errors.Is(r.err, ErrLegacyThinkingProvenanceUnavailable) || r.out != "" {
						t.Fatalf("%s/%s: err = %v, want fixed 409", name, kind, r.err)
					}
					continue
				}
				if r.err != nil || !r.res.Changed || strings.Contains(r.out, `"thinking"`) {
					t.Fatalf("%s/%s: exact build must remove legacy block: %v %s", name, kind, r.err, r.out)
				}
			}
		}
	}
}

// claudeCodeToolAddition is a sanitized copy of the recorded interactive
// Claude Code 2.1.318 body LV state/body-B20b-pM_withTA.json: every string
// value except type, role, name, and ttl is replaced by a same-length run of
// x. Message 4 is the role:"system" entry Claude Code sends after a
// mid-conversation tool change: [text(107), tool_addition(Artifact),
// tool_addition(AskUserQuestion, cache_control ttl 1h)].
func claudeCodeToolAddition(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/claude-code-tool-addition.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(bytes.TrimSpace(b))
}

// R2-1 (review round 2): after a tool change, the summary of that session
// copied message 4 into the Anthropic-source summary as a user message with
// blocks [text, tool_addition, tool_addition]: tool definitions in a summary
// request that must declare none, and a block Anthropic accepts only inside
// a system entry (expected 400, so failed_open/provider again). The Codex
// format escaped both tool definitions into input_text (about 15 KB here,
// 21.6 KB for the real Artifact description). A system entry now keeps only
// its text, in both formats.
func TestSourceSummaryProjectionKeepsOnlySystemText(t *testing.T) {
	conv := claudeCodeToolAddition(t)
	text107 := strings.Repeat("x", 107)
	for _, tc := range []struct {
		name   string
		source provider.Kind
		format SummaryFormat
		want   string // projected message 4
	}{
		{"anthropic", provider.KindAnthropic, SummaryFormatAnthropic, `{"content":[{"type":"text","text":"` + text107 + `"}],"role":"user"}`},
		{"codex", provider.KindOpenAI, SummaryFormatCodexResponses, `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text107 + `"}]}`},
	} {
		s := new(Scratch)
		b, _ := NewBuilder(1 << 20)
		_ = b.Append([]byte(summaryPrefix))
		err := ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: tc.source, Format: tc.format,
			Conversation: newTestBody(conv), BridgeState: BridgeNone, Legacy: LegacyDecisionRejectAmbiguous}, s, b)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := string(b.Bytes()[len(summaryPrefix):])
		for _, forbidden := range []string{"tool_addition", "tool_definition", "Artifact", "AskUserQuestion", "input_schema"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("%s: projection carries %q", tc.name, forbidden)
			}
		}
		var elements []json.RawMessage
		if err := json.Unmarshal([]byte(got), &elements); err != nil || len(elements) != 5 {
			t.Fatalf("%s: %d elements, err %v", tc.name, len(elements), err)
		}
		if string(elements[4]) != tc.want {
			t.Fatalf("%s: system entry projected as\n%s\nwant\n%s", tc.name, elements[4], tc.want)
		}
		if tc.format == SummaryFormatAnthropic {
			// Anthropic receives only text blocks: tool blocks became text
			// (as before), thinking was removed, tool_addition dropped.
			var messages []struct {
				Content json.RawMessage `json:"content"`
			}
			_ = json.Unmarshal([]byte(got), &messages)
			for i, m := range messages {
				var blocks []struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(m.Content, &blocks) == nil {
					for _, block := range blocks {
						if block.Type != "text" {
							t.Fatalf("message %d keeps a %q block", i, block.Type)
						}
					}
				}
			}
		}
	}

	// A system entry holding only non-text blocks leaves no element.
	only := `{"messages":[{"role":"user","content":"q"},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"T","input_schema":{}}}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBO"}}]}]}`
	for _, f := range []SummaryFormat{SummaryFormatAnthropic, SummaryFormatCodexResponses} {
		got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: f, Conversation: newTestBody(only), BridgeState: BridgeNone})
		want := summaryPrefix + `[{"content":"q","role":"user"}]`
		if f == SummaryFormatCodexResponses {
			want = summaryPrefix + `[{"type":"message","role":"user","content":[{"type":"input_text","text":"q"}]}]`
		}
		if err != nil || got != want {
			t.Fatalf("format %d non-text-only system entry = %v %s", f, err, got)
		}
	}

	// Anthropic format accepts content before role, but a system entry
	// whose non-text block was already copied cannot be filtered then, so
	// the projection fails (invalid_request) rather than send it.
	_, err, s, b := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, BridgeState: BridgeNone,
		Conversation: newTestBody(`{"messages":[{"content":[{"type":"text","text":"a"},{"type":"tool_addition","tool":{}}],"role":"system"}]}`)})
	if !errors.Is(err, ErrSourceSummaryInput) {
		t.Fatalf("content-before-role system entry with tool_addition error = %v", err)
	}
	assertRestored(t, s, b)
	got, err, _, _ := runSummary(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: SummaryFormatAnthropic, BridgeState: BridgeNone,
		Conversation: newTestBody(`{"messages":[{"content":[{"type":"text","text":"a"}],"role":"system"}]}`)})
	if want := summaryPrefix + `[{"content":[{"type":"text","text":"a"}],"role":"user"}]`; err != nil || got != want {
		t.Fatalf("content-before-role text-only system entry = %v %s", err, got)
	}
}

// F-401 (lane D): a tool result carrying a 44 KB PNG made the Codex-source
// summary cost 45,849 input tokens instead of about 11K, and the
// Claude-source summary 71.7K instead of 16-17K, because the tool_result
// travelled as escaped block JSON with the base64 bytes inside. Image and
// document blocks, top-level or inside a tool_result, now project as the
// fixed placeholders, so the summary request stays text-sized.
func TestSourceSummaryProjectionOmitsMedia(t *testing.T) {
	png := strings.Repeat("iVBORw0KGgo", 4000) // 44,000 base64 bytes
	conv := `{"messages":[` +
		`{"role":"user","content":"read the chart"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Read","input":{"file_path":"chart.png"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":[` +
		`{"type":"text","text":"chart.png"},` +
		`{"source":{"type":"base64","media_type":"image/png","data":"` + png + `"},"type":"image"},` +
		`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + png + `"}}]},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}},` +
		`{"type":"text","text":"what does it show?"}]}]}`
	wantResult := `{"type":"tool_result","tool_use_id":"toolu_9","content":[{"type":"text","text":"chart.png"},{"type":"text","text":"[image omitted]"},{"type":"text","text":"[document omitted]"}]}`
	for _, tc := range []struct {
		format SummaryFormat
		want   string
	}{
		{SummaryFormatAnthropic, `[{"content":"read the chart","role":"user"},` +
			`{"content":[{"type":"text","text":"` + jsonEscapeForTest(`{"type":"tool_use","id":"toolu_9","name":"Read","input":{"file_path":"chart.png"}}`) + `"}],"role":"assistant"},` +
			`{"content":[{"type":"text","text":"` + jsonEscapeForTest(wantResult) + `"},{"type":"text","text":"[image omitted]"},{"type":"text","text":"what does it show?"}],"role":"user"}]`},
		{SummaryFormatCodexResponses, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"read the chart"}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + jsonEscapeForTest(`{"type":"tool_use","id":"toolu_9","name":"Read","input":{"file_path":"chart.png"}}`) + `"}]},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + jsonEscapeForTest(wantResult) + `"},{"type":"input_text","text":"[image omitted]"},{"type":"input_text","text":"what does it show?"}]}]`},
	} {
		got, err, s, _ := runSummaryCap(t, SourceSummaryInput{Source: provider.KindOpenAI, Format: tc.format, Conversation: newTestBody(conv), BridgeState: BridgeNone}, 1<<20)
		if err != nil || got != summaryPrefix+tc.want {
			t.Fatalf("format %d = %v\n%s\nwant\n%s", tc.format, err, got, summaryPrefix+tc.want)
		}
		// 132 KB of base64 in, well under 1 KB of projection out.
		if len(conv) < 130_000 || len(got) > 1024 || strings.Contains(got, "iVBOR") || strings.Contains(got, "image/png") {
			t.Fatalf("format %d: %d-byte conversation projected to %d bytes", tc.format, len(conv), len(got))
		}
		if !scratchIsZero(s) {
			t.Fatal("scratch not zeroed")
		}
	}
}

func runSummaryCap(t *testing.T, in SourceSummaryInput, capacity int) (string, error, *Scratch, *Builder) {
	t.Helper()
	s := new(Scratch)
	b, err := NewBuilder(capacity)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append([]byte(summaryPrefix)); err != nil {
		t.Fatal(err)
	}
	err = ProjectSourceSummary(context.Background(), in, s, b)
	return string(b.Bytes()), err, s, b
}
