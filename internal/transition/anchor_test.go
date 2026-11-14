package transition

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func testAnchorKey(t testing.TB) *AnchorKey {
	t.Helper()
	k, err := NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{7}, 32)))
	if err != nil || !k.Valid() {
		t.Fatalf("NewAnchorKey: %v", err)
	}
	return k
}

func canonicalString(t *testing.T, msg string) (string, error) {
	t.Helper()
	s := new(Scratch)
	var out []byte
	err := canonicalMessage([]byte(msg), s, &out)
	if !scratchIsZero(s) {
		t.Fatal("scratch not zeroed")
	}
	return string(out), err
}

func anchorOf(t *testing.T, body string, ordinal int, key *AnchorKey) Anchor {
	t.Helper()
	s := new(Scratch)
	b, _ := NewBuilder(len(body) + 64)
	a, err := ComputeAnchor(context.Background(), newTestBody(body), ordinal, key, s, b)
	if err != nil {
		t.Fatalf("ComputeAnchor(%d): %v", ordinal, err)
	}
	return a
}

func TestAnchorAPIZeroValues(t *testing.T) {
	var a Anchor
	if a.Valid() || a.Ordinal() != -1 || a.Equal(a) {
		t.Fatal("zero anchor is usable")
	}
	for _, r := range []interface{ Read([]byte) (int, error) }{nil, bytes.NewReader(make([]byte, 31))} {
		if k, err := NewAnchorKey(r); err == nil || k.Valid() {
			t.Fatal("anchor key accepted short entropy")
		}
	}
	k, err := NewAnchorKey(rand.Reader)
	if err != nil || !k.Valid() {
		t.Fatalf("NewAnchorKey: %v", err)
	}
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(f, k); strings.Contains(got, fmt.Sprint(k.key[:])) || !strings.Contains(got, "REDACTED") {
			t.Fatalf("%s leaks key: %s", f, got)
		}
	}
	k.Zero()
	if k.Valid() || k.key != [32]byte{} {
		t.Fatal("zeroed key still valid")
	}
	s, b := new(Scratch), mustBuilder(t, 1<<10)
	if _, err := ComputeAnchor(context.Background(), newTestBody(`{"messages":[]}`), 0, k, s, b); err == nil {
		t.Fatal("zeroed key computed an anchor")
	}
	if _, _, err := LocateBoundary(context.Background(), nil, s); err == nil {
		t.Fatal("nil body located")
	}
}

func mustBuilder(t testing.TB, n int) *Builder {
	t.Helper()
	b, err := NewBuilder(n)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAnchorCanonicalGolden(t *testing.T) {
	msg := "{ \"role\":\"user\", \"content\":[ {\"type\":\"text\",\"text\":\"a\\u0041\\/\",\"cache_control\":{\"type\":\"ephemeral\"}}," +
		" {\"type\":\"tool_result\",\"tool_use_id\":\"t\",\"content\":[{\"type\":\"text\",\"text\":\"x\",\"cache_control\":{\"type\":\"ephemeral\"}}]}, [ {\"cache_control\":1} ] ]," +
		" \"cache_control\":{\"n\":1.0e+2}, \"\\u007a\":[3,1,2], \"é\":true, \"Z\":null, \"b\\u0000\":\"\\b\\f\\u0001\\u2028é\\\"\\\\\\t\\n\\r<&>\" }"
	want := `{"Z":null,"b\u0000":"\b\f\u0001` + "\u2028é" + `\"\\\t\n\r<&>","cache_control":{"n":1.0e+2},"content":[{"text":"aA/","type":"text"},` +
		`{"content":[{"cache_control":{"type":"ephemeral"},"text":"x","type":"text"}],"tool_use_id":"t","type":"tool_result"},[{"cache_control":1}]],` +
		`"role":"user","z":[3,1,2],"é":true}`
	got, err := canonicalString(t, msg)
	if err != nil || got != want {
		t.Fatalf("canonical = %v\n%s\nwant\n%s", err, got, want)
	}
}

func TestAnchorDecodedUTF8KeySort(t *testing.T) {
	// UTF-8 byte order puts U+FB01 (EF AC 81) before U+1F600 (F0 9F 98 80);
	// UTF-16 code-unit order would invert them.
	got, err := canonicalString(t, `{"\ud83d\ude00":1,"ﬁ":2,"a":3,"\u00e9":4,"A":5}`)
	if err != nil || got != `{"A":5,"a":3,"é":4,"ﬁ":2,"😀":1}` {
		t.Fatalf("sort = %v %s", err, got)
	}
}

func TestAnchorNumberTextAndArrays(t *testing.T) {
	base := `{"role":"user","content":[{"type":"x","n":1,"a":[1,2]}]}`
	for name, other := range map[string]string{
		"number text": `{"role":"user","content":[{"type":"x","n":1.0,"a":[1,2]}]}`,
		"exponent":    `{"role":"user","content":[{"type":"x","n":1e0,"a":[1,2]}]}`,
		"array order": `{"role":"user","content":[{"type":"x","n":1,"a":[2,1]}]}`,
		"block order": `{"role":"user","content":[{"type":"y"},{"type":"x","n":1,"a":[1,2]}]}`,
	} {
		a, _ := canonicalString(t, base)
		b, err := canonicalString(t, other)
		if err != nil || a == b {
			t.Fatalf("%s: canonical forms collide: %v %s", name, err, b)
		}
	}
}

func TestAnchorEquivalentSpellingsMatch(t *testing.T) {
	key := testAnchorKey(t)
	wrap := func(m string) string { return `{"messages":[{"role":"assistant","content":"a"},` + m + `]}` }
	base := anchorOf(t, wrap(`{"role":"user","content":[{"type":"text","text":"hi"}]}`), 1, key)
	for name, m := range map[string]string{
		"whitespace":        ` { "content" : [ { "text" : "hi" , "type" : "text" } ] , "role" : "user" } `,
		"escapes":           `{"r\u006fle":"\u0075ser","content":[{"type":"text","text":"h\u0069"}]}`,
		"cache added":       `{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}`,
		"cache ttl changed": `{"role":"user","content":[{"cache_control":{"type":"ephemeral","ttl":"1h"},"type":"text","text":"hi"}]}`,
	} {
		if a := anchorOf(t, wrap(m), 1, key); !a.Equal(base) {
			t.Fatalf("%s: equivalent message does not match", name)
		}
	}
	for name, m := range map[string]string{
		"text":           `{"role":"user","content":[{"type":"text","text":"hi!"}]}`,
		"message cache":  `{"role":"user","content":[{"type":"text","text":"hi"}],"cache_control":{"type":"ephemeral"}}`,
		"string content": `{"role":"user","content":"hi"}`,
	} {
		if a := anchorOf(t, wrap(m), 1, key); a.Equal(base) || !a.Valid() {
			t.Fatalf("%s: different message matches", name)
		}
	}
	other, _ := NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{8}, 32)))
	if anchorOf(t, wrap(`{"role":"user","content":[{"type":"text","text":"hi"}]}`), 1, other).Equal(base) {
		t.Fatal("different process key matches")
	}
}

func TestAnchorOrdinalMatching(t *testing.T) {
	key := testAnchorKey(t)
	u := `{"role":"user","content":"latest"}`
	body := `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},` + u + `]}`
	a := anchorOf(t, body, 2, key)
	if !a.Valid() || a.Ordinal() != 2 {
		t.Fatalf("anchor = %+v", a)
	}
	shifted := `{"messages":[{"role":"user","content":"x"},{"role":"user","content":"a"},{"role":"assistant","content":"b"},` + u + `]}`
	if anchorOf(t, shifted, 2, key).Equal(a) {
		t.Fatal("different message at same ordinal matched")
	}
	moved := anchorOf(t, shifted, 3, key)
	if moved.Equal(a) || moved.mac != a.mac {
		t.Fatal("identical message at another ordinal must share the MAC but never match")
	}
	if out := anchorOf(t, body, 3, key); out.Valid() {
		t.Fatal("out-of-range ordinal produced an anchor")
	}
	if nonObj := anchorOf(t, `{"messages":["x"]}`, 0, key); nonObj.Valid() {
		t.Fatal("non-object message anchored")
	}
}

func TestAnchorBoundaryLocation(t *testing.T) {
	key := testAnchorKey(t)
	for _, c := range []struct {
		body     string
		ordinal  int
		eligible bool
	}{
		{`{"messages":[]}`, -1, false},
		{`{"model":"m"}`, -1, false},
		{`{"messages":[{"role":"assistant","content":"a"}]}`, -1, false},
		{`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`, 0, true},
		{`{"messages":[{"content":[],"role":"user"}]}`, 0, true},
		{`{"messages":[{"role":"user","content":"a"},{"role":"user"}]}`, 1, false},
		{`{"messages":[{"role":"user","content":"a"},{"role":"user","content":7}]}`, 1, false},
		{`{"messages":[{"role":"user","content":"a"},{"role":"user","content":{"type":"text"}}]}`, 1, false},
	} {
		s := new(Scratch)
		ord, ok, err := LocateBoundary(context.Background(), newTestBody(c.body), s)
		if err != nil || ord != c.ordinal || ok != c.eligible || !scratchIsZero(s) {
			t.Fatalf("%s: got (%d,%v,%v)", c.body, ord, ok, err)
		}
		b := mustBuilder(t, 1<<10)
		a, err := BoundaryAnchor(context.Background(), newTestBody(c.body), key, s, b)
		if err != nil || a.Valid() != c.eligible || (c.eligible && a.Ordinal() != c.ordinal) {
			t.Fatalf("%s: boundary anchor %+v %v", c.body, a, err)
		}
	}
	s := new(Scratch)
	if _, _, err := LocateBoundary(context.Background(), newTestBody(`{"messages":[`), s); err == nil {
		t.Fatal("truncated body located")
	}
}

func TestAnchorRejectsDuplicateKeysEvenWhenRemoved(t *testing.T) {
	for _, m := range []string{
		`{"role":"user","content":[{"type":"text","text":"a","cache_control":{},"cache\u005fcontrol":{}}]}`,
		`{"role":"user","content":"a","r\u006fle":"user"}`,
	} {
		if _, err := canonicalString(t, m); !errors.Is(err, ErrScanDuplicateKey) {
			t.Fatalf("%s: err = %v", m, err)
		}
	}
}

func members(prefix string, n int) string {
	p := make([]string, n)
	for i := range p {
		p[i] = fmt.Sprintf(`"%s%04d":0`, prefix, i)
	}
	return strings.Join(p, ",")
}

func TestAnchorMemberLimits(t *testing.T) {
	block := func(n int) string { return `{"type":"text",` + members("k", n-1) + `}` }
	ok256 := `{"role":"user","content":[` + block(256) + `]}`
	if _, err := canonicalString(t, ok256); err != nil {
		t.Fatalf("256 members: %v", err)
	}
	if _, err := canonicalString(t, `{"role":"user","content":[`+block(257)+`]}`); !errors.Is(err, ErrScanObjectMembers) {
		t.Fatalf("257 members: %v", err)
	}
	// 2 message members + 3 blocks of 255 + a final block whose removed
	// cache_control member still counts: 2+765+1 = 768.
	total := func(extra int) string {
		last := `{"cache_control":{}`
		if extra > 0 {
			last += "," + members("z", extra)
		}
		return `{"role":"user","content":[` + block(255) + `,` + block(255) + `,` + block(255) + `,` + last + `}]}`
	}
	if _, err := canonicalString(t, total(0)); err != nil {
		t.Fatalf("768 total: %v", err)
	}
	if _, err := canonicalString(t, total(1)); !errors.Is(err, ErrScanTotalMembers) {
		t.Fatalf("769 total: %v", err)
	}
	deep := `{"role":"user","content":` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + `}`
	if _, err := canonicalString(t, deep); err != nil {
		t.Fatalf("depth 64: %v", err)
	}
	if _, err := canonicalString(t, `{"role":"user","content":`+strings.Repeat("[", 64)+strings.Repeat("]", 64)+`}`); !errors.Is(err, ErrScanDepth) {
		t.Fatalf("depth 65: %v", err)
	}
}

func TestAnchorRetainsNoRawContent(t *testing.T) {
	typ := reflect.TypeOf(Anchor{})
	for i := 0; i < typ.NumField(); i++ {
		switch typ.Field(i).Type.Kind() {
		case reflect.Slice, reflect.String, reflect.Pointer, reflect.Interface, reflect.Map:
			t.Fatalf("Anchor field %s can retain content", typ.Field(i).Name)
		}
	}
	key := testAnchorKey(t)
	body := `{"messages":[{"role":"user","content":"secret-sentinel"}]}`
	s, b := new(Scratch), mustBuilder(t, 1<<10)
	_ = b.Append([]byte("prefix"))
	if _, err := ComputeAnchor(context.Background(), newTestBody(body), 0, key, s, b); err != nil {
		t.Fatal(err)
	}
	if string(b.Bytes()) != "prefix" || bytes.Contains(b.buf, []byte("sentinel")) || !scratchIsZero(s) {
		t.Fatal("anchor computation retained message bytes")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ComputeAnchor(ctx, newTestBody(body), 0, key, s, b); err == nil || bytes.Contains(b.buf, []byte("sentinel")) || !scratchIsZero(s) {
		t.Fatalf("canceled anchor: %v", err)
	}
}

func TestAnchorAllocation(t *testing.T) {
	big := `{"messages":[{"role":"assistant","content":"` + strings.Repeat("a", 4<<20) + `"},{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("u", 4<<20) + `"}]}]}`
	body := newTestBody(big)
	body.chunk = 0
	key := testAnchorKey(t)
	s, b := new(Scratch), mustBuilder(t, len(big))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	a, err := BoundaryAnchor(context.Background(), body, key, s, b)
	runtime.ReadMemStats(&after)
	if err != nil || a.Ordinal() != 1 {
		t.Fatal(err)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 64<<10 || body.clones != 0 {
		t.Fatalf("anchor allocated %d bytes (clones=%d)", d, body.clones)
	}
}
