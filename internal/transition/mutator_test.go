package transition

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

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

const summaryGolden = `[{"content":"hello","role":"user"},` +
	`{"content":[{"type":"text","text":"answer"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"/a"}}],"role":"assistant"},` +
	`{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"file"}]},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBO"}},{"type":"document","source":{"type":"text","media_type":"text/plain","data":"doc"}}],"role":"user"},` +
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
		"system role":        `{"messages":[{"role":"system","content":"x"}]}`,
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
