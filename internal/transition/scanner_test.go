package transition

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

// testBody is a borrowed BodyView whose reader hands out small chunks so that
// window refills cross every token boundary. It counts Clone calls to prove
// that no projector takes a request-sized copy.
type testBody struct {
	mu     sync.Mutex
	b      []byte
	chunk  int
	clones int
	reads  int
	onRead func(n int) // called before every Read with the running read count
}

func newTestBody(s string) *testBody { return &testBody{b: []byte(s), chunk: 7} }

func (t *testBody) Len() int { return len(t.b) }
func (t *testBody) Clone() []byte {
	t.mu.Lock()
	t.clones++
	t.mu.Unlock()
	return bytes.Clone(t.b)
}
func (t *testBody) Reader() io.Reader { return &testReader{t: t} }

type testReader struct {
	t   *testBody
	off int
}

func (r *testReader) Read(p []byte) (int, error) {
	r.t.mu.Lock()
	r.t.reads++
	n := r.t.reads
	r.t.mu.Unlock()
	if r.t.onRead != nil {
		r.t.onRead(n)
	}
	if r.off >= len(r.t.b) {
		return 0, io.EOF
	}
	c := r.t.chunk
	if c <= 0 || c > len(p) {
		c = len(p)
	}
	k := copy(p[:c], r.t.b[r.off:])
	r.off += k
	return k, nil
}

func scratchIsZero(s *Scratch) bool {
	b := unsafe.Slice((*byte)(unsafe.Pointer(s)), unsafe.Sizeof(*s))
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func TestScratchLayout(t *testing.T) {
	var s Scratch
	if got := unsafe.Sizeof(s); got != 16384 {
		t.Fatalf("scratch size = %d, want 16384", got)
	}
	if unsafe.Sizeof(descriptor{}) != 16 || unsafe.Sizeof(frame{}) != 32 {
		t.Fatalf("descriptor/frame sizes = %d/%d", unsafe.Sizeof(descriptor{}), unsafe.Sizeof(frame{}))
	}
	if unsafe.Offsetof(s.desc) != 0 || unsafe.Sizeof(s.desc) != 12288 {
		t.Fatalf("descriptor region = %d@%d", unsafe.Sizeof(s.desc), unsafe.Offsetof(s.desc))
	}
	if unsafe.Offsetof(s.frames) != 12288 || unsafe.Sizeof(s.frames) != 2048 {
		t.Fatalf("frame region = %d@%d", unsafe.Sizeof(s.frames), unsafe.Offsetof(s.frames))
	}
	if unsafe.Offsetof(s.state) != 14336 || unsafe.Sizeof(s.state) != 2048 {
		t.Fatalf("state region = %d@%d", unsafe.Sizeof(s.state), unsafe.Offsetof(s.state))
	}
	if len(s.desc) != 768 || len(s.frames) != 64 {
		t.Fatalf("descriptor/frame counts = %d/%d", len(s.desc), len(s.frames))
	}
}

func nested(open, close string, n int) string {
	return strings.Repeat(open, n) + strings.Repeat(close, n)
}

func object(prefix string, n int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"` + prefix)
		b.WriteString(strings.Repeat("k", 1+i/26))
		b.WriteByte(byte('a' + i%26))
		b.WriteString(`":0`)
	}
	b.WriteByte('}')
	return b.String()
}

func TestScannerLimits(t *testing.T) {
	var s Scratch
	cases := []struct {
		name string
		doc  string
		want error
	}{
		{"depth 64 arrays", nested("[", "]", 64), nil},
		{"depth 65 arrays", nested("[", "]", 65), ErrScanDepth},
		{"depth 64 objects", strings.Repeat(`{"a":`, 63) + "{}" + strings.Repeat("}", 63), nil},
		{"depth 65 objects", strings.Repeat(`{"a":`, 64) + "{}" + strings.Repeat("}", 64), ErrScanDepth},
		{"256 members", object("m", 256), nil},
		{"257 members", object("m", 257), ErrScanObjectMembers},
		{"768 total", "[" + object("a", 256) + "," + object("b", 256) + "," + object("c", 256) + "]", nil},
		{"769 total", "[" + object("a", 256) + "," + object("b", 256) + "," + object("c", 256) + ",{\"x\":1}]", ErrScanTotalMembers},
		{"nested counts total", `{"a":` + object("b", 256) + `,"c":` + object("d", 256) + `,"e":` + object("f", 253) + `}`, nil},
		{"nested one over", `{"a":` + object("b", 256) + `,"c":` + object("d", 256) + `,"e":` + object("f", 254) + `}`, ErrScanTotalMembers},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := ScanDocument([]byte(c.doc), &s); !errors.Is(err, c.want) || (c.want == nil && err != nil) {
				t.Fatalf("ScanDocument = %v, want %v", err, c.want)
			}
			if !scratchIsZero(&s) {
				t.Fatal("scratch not zeroed after scan")
			}
		})
	}
}

func TestScannerSyntaxAndEncoding(t *testing.T) {
	var s Scratch
	valid := []string{
		`{}`, `[]`, `0`, `-0.5e+10`, `"x"`, `true`, ` null `, `{"a":[1,"b",{"c":false}]}`,
		`"é😀\t\n\"\\\/"`, "\"é😀\"", `{"a":1,"b":2}`,
	}
	for _, v := range valid {
		if err := ScanDocument([]byte(v), &s); err != nil {
			t.Errorf("ScanDocument(%q) = %v", v, err)
		}
	}
	invalid := []struct {
		doc  string
		want error
	}{
		{``, ErrScanSyntax}, {`{`, ErrScanSyntax}, {`{"a"}`, ErrScanSyntax}, {`[1,]`, ErrScanSyntax},
		{`{"a":1,}`, ErrScanSyntax}, {`01`, ErrScanSyntax}, {`1.`, ErrScanSyntax}, {`tru`, ErrScanSyntax},
		{`{} {}`, ErrScanSyntax}, {`{}x`, ErrScanSyntax}, {`/*c*/{}`, ErrScanSyntax}, {`[1 2]`, ErrScanSyntax},
		{`{'a':1}`, ErrScanSyntax}, {`"\x"`, ErrScanSyntax}, {`"\u12"`, ErrScanSyntax},
		{"\"a\x01\"", ErrScanControl}, {"\"a\x00\"", ErrScanControl},
		{"\"\xff\"", ErrScanUTF8}, {"\"\xc0\x80\"", ErrScanUTF8}, {"\"\xed\xa0\x80\"", ErrScanUTF8},
		{"\"\xe2\x82\"", ErrScanUTF8}, {`"\ud800"`, ErrScanUTF8}, {`"\udc00x"`, ErrScanUTF8},
		{`"\ud800A"`, ErrScanUTF8},
	}
	for _, c := range invalid {
		if err := ScanDocument([]byte(c.doc), &s); !errors.Is(err, c.want) {
			t.Errorf("ScanDocument(%q) = %v, want %v", c.doc, err, c.want)
		}
	}
}

// A correctly encoded U+FFFD (EF BF BD) is valid UTF-8 that encoding/json
// accepts; Claude Code tool results carry it raw after lossy decoding (a
// Latin-1 "caf\xe9" read as UTF-8). utf8.DecodeRune returns it as
// (utf8.RuneError, 3), so only a short decode marks invalid input. It was
// rejected as json_invalid_utf8, failing every projection of such a body.
func TestScannerAcceptsRawReplacementCharacter(t *testing.T) {
	var s Scratch
	for _, doc := range []string{"\"caf\xef\xbf\xbd\"", "{\"k\":\"\xef\xbf\xbd\"}", "\"\xef\xbf\xbe\xef\xbf\xbf\xed\x9f\xbf\""} {
		if err := ScanDocument([]byte(doc), &s); err != nil {
			t.Errorf("ScanDocument(%q) = %v, want nil", doc, err)
		}
	}
	// Short decodes stay invalid: overlong, UTF-8-encoded surrogate, above
	// U+10FFFF, and a sequence cut short by the closing quote.
	for _, doc := range []string{"\"\xe0\x80\xaf\"", "\"\xed\xbf\xbf\"", "\"\xf4\x90\x80\x80\"", "\"\xef\xbf\""} {
		if err := ScanDocument([]byte(doc), &s); !errors.Is(err, ErrScanUTF8) {
			t.Errorf("ScanDocument(%q) = %v, want %v", doc, err, ErrScanUTF8)
		}
	}
	// The raw and escaped spellings decode to the same key.
	if err := ScanDocument([]byte("{\"\\ufffd\":1,\"\xef\xbf\xbd\":2}"), &s); !errors.Is(err, ErrScanDuplicateKey) {
		t.Errorf("raw/escaped U+FFFD keys = %v, want %v", err, ErrScanDuplicateKey)
	}
}

func TestScannerDuplicateKeys(t *testing.T) {
	var s Scratch
	for _, doc := range []string{
		`{"a":1,"a":2}`,
		`{"a":1,"a":2}`,
		`{"é":1,"é":2}`,
		`{"😀":1,"😀":2}`,
		`{"x":{"k":1,"b":2,"k":3}}`,
		`{"a/b":1,"a\/b":2}`,
	} {
		if err := ScanDocument([]byte(doc), &s); !errors.Is(err, ErrScanDuplicateKey) {
			t.Errorf("ScanDocument(%s) = %v, want duplicate", doc, err)
		}
	}
	if err := ScanDocument([]byte(`{"a":{"a":1},"b":{"a":2}}`), &s); err != nil {
		t.Fatalf("same key in sibling objects rejected: %v", err)
	}
}

func TestScannerKeyOrdering(t *testing.T) {
	var s Scratch
	src := []byte(`{"b":1,"é":2,"z":{"y":0,"x":0},"ä":3,"😀":4,"a":5,"ab":6}`)
	var got [][]string
	err := scanDocument(src, &s, func(m []descriptor) {
		var keys []string
		for _, d := range m {
			var k string
			if err := json.Unmarshal(src[d.keyStart:d.keyEnd], &k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
			if d.valueEnd <= d.valueStart || d.valueStart <= d.keyEnd {
				t.Fatalf("bad value span %+v", d)
			}
		}
		got = append(got, keys)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"x", "y"}, {"a", "ab", "b", "z", "ä", "é", "😀"}}
	if len(got) != 2 || strings.Join(got[0], ",") != strings.Join(want[0], ",") || strings.Join(got[1], ",") != strings.Join(want[1], ",") {
		t.Fatalf("sorted keys = %q, want %q", got, want)
	}
}

func TestScannerUnknownMaxSizedValue(t *testing.T) {
	var s Scratch
	big := strings.Repeat("é", 1<<19) // 1 MiB of two-byte runes
	doc := []byte(`{"unknown":"` + big + `","n":` + strings.Repeat("9", 1<<16) + `,"deep":` + nested("[", "]", 63) + `}`)
	if err := ScanDocument(doc, &s); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationScanner(t *testing.T) {
	s := new(Scratch)
	doc := []byte(`{"unknown":"` + strings.Repeat("x", 1<<20) + `","k":` + object("m", 200) + `}`)
	allocs := testing.AllocsPerRun(20, func() {
		if err := ScanDocument(doc, s); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ScanDocument allocs = %v, want 0", allocs)
	}
}

func TestScannerInsertAt(t *testing.T) {
	s := new(Scratch)
	out := make([]byte, 8)
	s.state.out = out
	for _, p := range []string{"ab", "ef"} {
		if err := s.write(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.insertAt(2, "cd"); err != nil || string(out[:s.state.outN]) != "abcdef" {
		t.Fatalf("insertAt = %v %q", err, out[:s.state.outN])
	}
	for _, c := range []struct {
		start int
		p     string
	}{{-1, "x"}, {7, "x"}, {0, "xyz"}} {
		if err := s.insertAt(c.start, c.p); !errors.Is(err, ErrBuilderOverflow) || string(out[:s.state.outN]) != "abcdef" {
			t.Fatalf("insertAt(%d,%q) = %v, output %q", c.start, c.p, err, out[:s.state.outN])
		}
	}
	s.Zero()
	s.state.counting = true
	s.state.outN = 5
	if err := s.insertAt(1, "xyz"); err != nil || s.state.outN != 8 {
		t.Fatalf("counting insertAt = %v %d", err, s.state.outN)
	}
}
