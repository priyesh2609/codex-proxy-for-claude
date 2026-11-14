package transition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

type statelessCase struct {
	name      string
	body      string
	anthropic string // expected Anthropic-bound bytes; "" means borrowed unchanged
	ambiguous bool
}

func statelessCases(t testing.TB) []statelessCase {
	verified := mintTestMarker(t, testMarkerKey)
	foreign := mintTestMarker(t, bytes.Repeat([]byte{'x'}, 32))
	vBlock := `{"type":"thinking","thinking":"proxy","signature":"` + verified + `"}`
	head := `{"model":"claude-x","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":`
	return []statelessCase{
		{name: "ordinary", body: head + `[{"type":"text","text":"a"},{"type":"tool_use","id":"t","name":"n","input":{}}]}],"stream":true}`},
		{name: "ordinary string", body: `{"messages":[{"role":"user","content":"x"}]}`},
		{name: "no messages", body: `{"model":"m"}`},
		{name: "verified first", body: head + `[` + vBlock + `,{"type":"text","text":"a"}]}]}`, anthropic: head + `[{"type":"text","text":"a"}]}]}`},
		{name: "verified middle", body: head + `[{"type":"text","text":"a"},` + vBlock + `,{"type":"text","text":"b"}]}]}`, anthropic: head + `[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`},
		{name: "verified last", body: head + `[{"type":"text","text":"a"},` + vBlock + `]}]}`, anthropic: head + `[{"type":"text","text":"a"}]}]}`},
		{name: "verified only", body: head + `[` + vBlock + `]}],"x":1}`, anthropic: head + `[]}],"x":1}`},
		{name: "verified spaced", body: head + `[ ` + vBlock + ` , {"type":"text","text":"a"} , ` + vBlock + ` ]}]}`, anthropic: head + `[{"type":"text","text":"a"} ]}]}`},
		{name: "verified escaped", body: head + `[{"type":"thinking","signature":"` + strings.Replace(verified, "cdxp1", `cdxp1`, 1) + `","thinking":"x"},{"type":"text","text":"a"}]}]}`, anthropic: head + `[{"type":"text","text":"a"}]}]}`},
		{name: "drop emptied middle", body: `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[` + vBlock + `]},{"role":"user","content":"b"}]}`,
			anthropic: `{"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`},
		{name: "drop emptied first", body: `{"messages":[ {"role":"assistant","content":[` + vBlock + `]} , {"role":"user","content":"b"} ]}`,
			anthropic: `{"messages":[{"role":"user","content":"b"} ]}`},
		{name: "drop emptied consecutive", body: `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[` + vBlock + `,` + vBlock + `]},{"content":[` + vBlock + `],"role":"assistant"},{"role":"user","content":"b"}]}`,
			anthropic: `{"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`},
		{name: "drop emptied trailing user", body: `{"messages":[{"role":"user","content":"a"},{"role":"user","content":[` + vBlock + `]}]}`,
			anthropic: `{"messages":[{"role":"user","content":"a"}]}`},
		{name: "keep emptied final assistant", body: `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[` + vBlock + `]}]}`,
			anthropic: `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[]}]}`},
		{name: "keep originally empty", body: `{"messages":[{"role":"assistant","content":[]},{"role":"user","content":"b"}]}`},
		{name: "nested arrays in content", body: `{"messages":[{"content":[["x"]],"role":"assistant","z":1}]}`},
		{name: "opaque content shapes", body: `{"messages":[[1],"m",{"role":"user","content":{"type":"thinking"}},{"role":"assistant","content":[[{"type":"thinking"}],"s",1,null,{"type":"text","text":"a","x":[[]]}]}]}`},
		{name: "native opaque", body: head + `[{"type":"thinking","thinking":"n","signature":"` + nativeSignature + `"},{"type":"text","text":"a"}]}]}`},
		{name: "native redacted", body: head + `[{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"a"}]}]}`},
		{name: "foreign marker", body: head + `[{"type":"thinking","thinking":"n","signature":"` + foreign + `"}]}]}`},
		{name: "near-hex signature", body: head + `[{"type":"thinking","thinking":"n","signature":"` + strings.Repeat("AB", 32) + `"}]}]}`},
		{name: "legacy hex", body: head + `[{"type":"thinking","thinking":"n","signature":"` + strings.Repeat("0f", 32) + `"}]}]}`, ambiguous: true},
		{name: "legacy unsigned", body: head + `[{"type":"thinking","thinking":"n"}]}]}`, ambiguous: true},
		{name: "legacy empty signature", body: head + `[{"type":"thinking","thinking":"n","signature":""}]}]}`, ambiguous: true},
		{name: "legacy null signature", body: head + `[{"signature":null,"type":"thinking","thinking":"n"}]}]}`, ambiguous: true},
		{name: "legacy beside verified", body: head + `[` + vBlock + `,{"type":"thinking","thinking":"n"}]}]}`, ambiguous: true},
	}
}

func TestStatelessProjectionMatrix(t *testing.T) {
	// A fully epoch-valid policy must still never enable the heuristic.
	policy := Policy{state: LegacyStateEpoch1, build: "claude-cli/1.0.0", models: []string{"claude-x"}}
	p := NewStateless(policy, testMarkerKey)
	for _, c := range statelessCases(t) {
		for _, op := range []string{"inference", "count"} {
			for _, kind := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
				t.Run(c.name+"/"+op+"/"+string(kind), func(t *testing.T) {
					body := newTestBody(c.body)
					proj, err := p.Project(context.Background(), body, kind)
					if c.ambiguous {
						if !errors.Is(err, ErrLegacyThinkingProvenanceUnavailable) || proj != nil {
							t.Fatalf("ambiguous legacy = %v %v", proj, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					defer proj.Release()
					got, _ := io.ReadAll(proj.Body().Reader())
					want := c.body
					if kind == provider.KindAnthropic && c.anthropic != "" {
						want = c.anthropic
						if proj.Body() == provider.BodyView(body) {
							t.Fatal("changed projection borrowed the outer body")
						}
					} else if proj.Body() != provider.BodyView(body) {
						t.Fatal("unchanged projection did not borrow the outer body")
					}
					if string(got) != want || proj.Body().Len() != len(want) {
						t.Fatalf("projection =\n%s\nwant\n%s", got, want)
					}
					if string(body.b) != c.body || body.clones != 0 {
						t.Fatalf("outer body mutated or cloned (clones=%d)", body.clones)
					}
				})
			}
		}
	}
}

func TestStatelessProjectionRelease(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	var c statelessCase
	for _, x := range statelessCases(t) {
		if x.name == "verified middle" {
			c = x
		}
	}
	proj, err := p.Project(context.Background(), newTestBody(c.body), provider.KindAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	owned, ok := proj.(*ownedProjection)
	if !ok {
		t.Fatalf("changed projection type %T", proj)
	}
	buf := owned.body.buf
	if cap(buf) != len(c.anthropic) || len(buf) != len(c.anthropic) {
		t.Fatalf("clone not exactly bounded: len=%d cap=%d want %d", len(buf), cap(buf), len(c.anthropic))
	}
	clone := proj.Body().Clone()
	proj.Release()
	proj.Release() // a second call is a no-op, never a double free
	if !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatal("owned clone not zeroed on release")
	}
	if string(clone) != c.anthropic {
		t.Fatal("Clone of the owned projection lost bytes")
	}
	if proj.Body().Len() != 0 || proj.Body().Clone() != nil {
		t.Fatal("released projection still exposes bytes")
	}
	if n, _ := proj.Body().Reader().Read(make([]byte, 8)); n != 0 {
		t.Fatal("released reader still returns bytes")
	}

	borrowed, err := p.Project(context.Background(), newTestBody(`{"messages":[]}`), provider.KindOpenAI)
	if err != nil {
		t.Fatal(err)
	}
	borrowed.Release()
	borrowed.Release()
}

func TestStatelessProjectionFailures(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	if _, err := p.Project(context.Background(), nil, provider.KindAnthropic); !errors.Is(err, ErrStatelessInput) {
		t.Fatalf("nil body = %v", err)
	}
	if _, err := p.Project(context.Background(), newTestBody(`{}`), provider.Kind("x")); !errors.Is(err, ErrStatelessInput) {
		t.Fatalf("invalid kind = %v", err)
	}
	for _, kind := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
		if _, err := p.Project(context.Background(), newTestBody(`{"messages":[}`), kind); !errors.Is(err, ErrScanSyntax) {
			t.Fatalf("malformed body = %v", err)
		}
		if _, err := p.Project(context.Background(), newTestBody(`{"messages":[],"messages":[]}`), kind); !errors.Is(err, ErrScanDuplicateKey) {
			t.Fatalf("duplicate messages = %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := p.Project(ctx, newTestBody(`{"messages":[]}`), kind); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled = %v", err)
		}
	}
	// A short key can never verify, so a marker is preserved rather than guessed.
	short := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey[:16])
	c := statelessCases(t)[3]
	proj, err := short.Project(context.Background(), newTestBody(c.body), provider.KindAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(proj.Body().Reader())
	proj.Release()
	if string(got) != c.body {
		t.Fatal("unverifiable marker was removed")
	}
}

func TestStatelessProjectionCleanup(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	c := statelessCases(t)[4]
	defer func() { statelessCloneHook = nil }()
	for _, mode := range []string{"cancel", "panic"} {
		t.Run(mode, func(t *testing.T) {
			var clone []byte
			statelessCloneHook = func(b []byte) { clone = b }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := newTestBody(c.body)
			passOne := 0
			body.onRead = func(n int) {
				if clone == nil {
					passOne = n
					return
				}
				if n == passOne+5 {
					if mode == "panic" {
						panic("reader panic")
					}
					cancel()
				}
			}
			var err error
			func() {
				defer func() {
					if r := recover(); (r != nil) != (mode == "panic") {
						t.Fatalf("recover = %v", r)
					}
				}()
				_, err = p.Project(ctx, body, provider.KindAnthropic)
			}()
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel error = %v", err)
			}
			if clone == nil || !bytes.Equal(clone, make([]byte, len(clone))) {
				t.Fatal("owned clone not zeroed on failure")
			}
		})
	}
}

func TestStatelessProjectionAllocation(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	big := `{"messages":[{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 4<<20) + `"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + nativeSignature + `"}]}]}`
	for _, kind := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
		body := newTestBody(big)
		body.chunk = 0
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		proj, err := p.Project(context.Background(), body, kind)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		proj.Release()
		if d := after.TotalAlloc - before.TotalAlloc; d > 64<<10 {
			t.Fatalf("%s: borrowed projection allocated %d bytes", kind, d)
		}
	}
}

func TestStatelessProjectionHasNoSessionDependency(t *testing.T) {
	typ := reflect.TypeOf(Stateless{})
	if typ.NumField() != 2 || typ.Field(0).Type != reflect.TypeOf(Policy{}) || typ.Field(1).Type != reflect.TypeOf([]byte(nil)) {
		t.Fatalf("Stateless carries unexpected state: %v", typ)
	}
	var _ StatelessProjector = (*Stateless)(nil)
	key := bytes.Clone(testMarkerKey)
	p := NewStateless(Policy{}, key)
	key[0] ^= 0xff
	if !bytes.Equal(p.markerKey, testMarkerKey) {
		t.Fatal("marker key not copied")
	}
}

// withDeadline fails the test if f does not return promptly.
func withDeadline(t *testing.T, name string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not terminate", name)
	}
}

func TestStatelessProjectionTruncatedBodiesTerminate(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	verified := mintTestMarker(t, testMarkerKey)
	full := strings.Replace(codexConversation(t), `"messages":[`, `"messages":[{"role":"assistant","content":[["x",{"a":[1]}],{"type":"thinking","thinking":"v","signature":"`+verified+`"}]},`, 1)
	for n := 0; n < len(full); n++ {
		prefix := full[:n]
		withDeadline(t, fmt.Sprintf("prefix %d", n), func() {
			for _, kind := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
				if proj, err := p.Project(context.Background(), newTestBody(prefix), kind); err == nil {
					proj.Release()
					t.Errorf("prefix %d accepted for %s", n, kind)
				}
			}
			for _, f := range []SummaryFormat{SummaryFormatAnthropic, SummaryFormatCodexResponses} {
				s := new(Scratch)
				b, _ := NewBuilder(1 << 16)
				in := SourceSummaryInput{Source: provider.KindOpenAI, Format: f, Conversation: newTestBody(prefix), BridgeState: BridgeNone}
				if ProjectSourceSummary(context.Background(), in, s, b) == nil || b.Len() != 0 || !scratchIsZero(s) {
					t.Errorf("prefix %d accepted or not cleaned for format %d", n, f)
				}
			}
		})
	}
	// The complete body still projects in every mode.
	proj, err := p.Project(context.Background(), newTestBody(full), provider.KindAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	proj.Release()
}

func TestStatelessProjectionMalformedShapesTerminate(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	for _, body := range []string{
		`{"messages":[{"content":[["x"]],"role":"assistant","z":1}]}`,
		`{"messages":[{"content":[[["x"]],[]],"role":"assistant"},{"role":"user","content":[{"type":"text","text":[["y"]]}]}]}`,
		`{"messages":[{"role":"assistant","content":[{"type":["thinking"],"signature":{"a":[1]}}]}]}`,
	} {
		withDeadline(t, body, func() {
			for _, kind := range []provider.Kind{provider.KindAnthropic, provider.KindOpenAI} {
				tb := newTestBody(body)
				proj, err := p.Project(context.Background(), tb, kind)
				if err != nil {
					t.Fatalf("%s: %v", kind, err)
				}
				if proj.Body() != provider.BodyView(tb) {
					t.Fatalf("%s: opaque shape was rewritten", kind)
				}
				proj.Release()
			}
			for _, f := range []SummaryFormat{SummaryFormatAnthropic, SummaryFormatCodexResponses} {
				s := new(Scratch)
				b, _ := NewBuilder(1 << 16)
				_ = ProjectSourceSummary(context.Background(), SourceSummaryInput{Source: provider.KindOpenAI, Format: f, Conversation: newTestBody(body), BridgeState: BridgeNone}, s, b)
				if !scratchIsZero(s) {
					t.Fatal("scratch not zeroed")
				}
			}
		})
	}
}

func TestStatelessProjectionMarkerVerifier(t *testing.T) {
	keys := [][]byte{testMarkerKey, bytes.Repeat([]byte{'x'}, 32), testMarkerKey[:16]}
	var sigs []string
	for _, route := range []MarkerRoute{MarkerRoutePro, MarkerRouteEnterprise} {
		for i := 0; i < 4; i++ {
			m, err := MintMarker(testMarkerKey, route, bytes.NewReader(bytes.Repeat([]byte{byte(i * 37)}, 16)))
			if err != nil {
				t.Fatal(err)
			}
			sigs = append(sigs, m.String())
		}
	}
	base := sigs[0]
	for i := 0; i < len(base); i++ {
		for _, c := range []byte{'A', '_', '-', '.', '=', 'p', 'e', '0', '/'} {
			sigs = append(sigs, base[:i]+string(c)+base[i+1:])
		}
	}
	sigs = append(sigs, base+"=", base[:73], "cdxp1.p."+base[8:], strings.ToUpper(base))
	for _, key := range keys {
		v := newMarkerVerifier(key)
		for _, sig := range sigs {
			if got, want := v.verify([]byte(sig)), VerifyMarker(key, sig).Valid(); got != want {
				t.Fatalf("verify(%q) with %d-byte key = %v, VerifyMarker = %v", sig, len(key), got, want)
			}
		}
	}
	v := newMarkerVerifier(testMarkerKey)
	sig := []byte(base)
	if allocs := testing.AllocsPerRun(100, func() {
		if !v.verify(sig) {
			t.Fatal("golden marker did not verify")
		}
	}); allocs != 0 {
		t.Fatalf("verify allocs = %v, want 0", allocs)
	}
}

func TestStatelessProjectionAllocationVerifiedMarkers(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	vBlock := `{"type":"thinking","thinking":"t","signature":"` + mintTestMarker(t, testMarkerKey) + `"}`
	bodyWith := func(n int) string {
		return `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[` + strings.Repeat(vBlock+",", n) + `{"type":"text","text":"a"}]}]}`
	}
	allocs := func(body string) float64 {
		return testing.AllocsPerRun(10, func() {
			proj, err := p.Project(context.Background(), newTestBody(body), provider.KindAnthropic)
			if err != nil {
				t.Fatal(err)
			}
			proj.Release()
		})
	}
	one, many := allocs(bodyWith(1)), allocs(bodyWith(200))
	if one != many || one > 24 {
		t.Fatalf("allocs with 1 marker = %v, with 200 markers = %v", one, many)
	}
}

// The owned clone of a changed projection redacts its formatted
// representation like the outer httpserver.Body; it used to print the whole
// conversation (plaintext for %s and %q, bytes for %v and %#v).
func TestStatelessProjectionOwnedBodyRedactsFormatting(t *testing.T) {
	p := NewStateless(Policy{state: LegacyStatePending}, testMarkerKey)
	var c statelessCase
	for _, x := range statelessCases(t) {
		if x.name == "verified middle" {
			c = x
		}
	}
	proj, err := p.Project(context.Background(), newTestBody(c.body), provider.KindAnthropic)
	if err != nil {
		t.Fatal(err)
	}
	defer proj.Release()
	if _, ok := proj.(*ownedProjection); !ok {
		t.Fatalf("changed projection type %T", proj)
	}
	body := proj.Body()
	for _, formatted := range []string{fmt.Sprint(body), fmt.Sprintf("%v %+v %#v %s %q", body, body, body, body, body)} {
		if strings.Contains(formatted, "messages") || strings.Contains(formatted, "123 34") || !strings.Contains(formatted, "[REDACTED_BODY]") {
			t.Fatalf("owned projection body formatted its content: %.120q", formatted)
		}
	}
}
