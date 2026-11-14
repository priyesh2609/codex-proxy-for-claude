package transition

import (
	"context"
	"io"
	"math"
	"unicode/utf8"
	"unsafe"

	"codex-proxy-for-claude/internal/provider"
)

// Fixed scanner limits (spec §10.2). They are protocol-safety limits, not
// configuration knobs: exceeding any of them is invalid input, never a
// fallback allocation.
const (
	ScratchBytes     = 16 << 10
	MaxScanDepth     = 64
	MaxObjectMembers = 256
	MaxTotalMembers  = 768

	descriptorBytes  = 16
	frameBytes       = 32
	descriptorRegion = MaxTotalMembers * descriptorBytes             // 12,288
	frameRegion      = MaxScanDepth * frameBytes                     // 2,048
	stateRegion      = ScratchBytes - descriptorRegion - frameRegion // 2,048

	scanWindowBytes = 1024
	captureBytes    = 80
)

// Closed, value-free scanner errors.
const (
	ErrScanSyntax         provider.Error = "json_syntax_invalid"
	ErrScanDepth          provider.Error = "json_depth_exceeded"
	ErrScanObjectMembers  provider.Error = "json_object_members_exceeded"
	ErrScanTotalMembers   provider.Error = "json_total_members_exceeded"
	ErrScanDuplicateKey   provider.Error = "json_duplicate_key"
	ErrScanUTF8           provider.Error = "json_invalid_utf8"
	ErrScanControl        provider.Error = "json_control_character"
	ErrScanOffset         provider.Error = "json_offset_overflow"
	ErrScanRead           provider.Error = "json_source_unreadable"
	ErrBuilderOverflow    provider.Error = "builder_capacity_exceeded"
	ErrRequestBodyInvalid provider.Error = "request_body_invalid"
)

// descriptor is one canonicalization member: checked uint32 source offsets of
// the quoted key token and of the value. Exactly 16 bytes.
type descriptor struct{ keyStart, keyEnd, valueStart, valueEnd uint32 }

// frame is one open container. Exactly 32 bytes.
type frame struct {
	kind     uint8
	_        uint8
	_        uint16
	members  uint32
	descBase uint32
	start    uint32
	_        [4]uint32
}

const (
	frameObject uint8 = 1 + iota
	frameArray
)

type tokKind uint8

const (
	tokInvalid tokKind = iota
	tokObjStart
	tokObjEnd
	tokArrStart
	tokArrEnd
	tokKey
	tokString
	tokNumber
	tokLiteral
	tokEOF
)

const (
	expValue uint8 = iota
	expArrFirst
	expObjFirst
	expKey
	expColon
	expAfter
	expEOF
)

// stateCore is the scalar scanner, comparator, and emission state. It lives
// inside the fixed 2,048-byte state region together with the stream window
// and the bounded decoded-string capture.
type stateCore struct {
	src      []byte
	r        io.Reader
	ctx      context.Context
	out      []byte
	onClose  func(members []descriptor)
	err      error
	pos      uint64
	tokStart uint64
	tokEnd   uint64
	outN     int
	outHigh  int
	wpos     int32
	wlen     int32
	depth    int32
	recDepth int32
	descTop  uint32
	total    uint32
	decLen   uint32
	ticks    uint32
	capLen   uint8
	expect   uint8
	stream   bool
	dup      bool
	eof      bool
	capOver  bool
	badCtl   bool
	recAll   bool
	recOn    bool
	recValue bool
	recPause bool
	virtual  bool
	counting bool
	window   [scanWindowBytes]byte
	capture  [captureBytes]byte
}

type scannerState struct {
	stateCore
	_ [stateRegion - unsafe.Sizeof(stateCore{})]byte
}

// Scratch is the fixed 16 KiB scanner block: 768 descriptors (12,288 bytes),
// 64 parser frames (2,048 bytes), and 2,048 bytes of scalar state. It is
// allocated once before parsing and zeroed with its owner on every path.
type Scratch struct {
	desc   [MaxTotalMembers]descriptor
	frames [MaxScanDepth]frame
	state  scannerState
}

// Zero clears every scratch byte, including source/reader references.
func (s *Scratch) Zero() { *s = Scratch{} }

func (s *Scratch) resetSlice(src []byte, dup bool) error {
	*s = Scratch{}
	if uint64(len(src)) > math.MaxUint32 {
		return ErrScanOffset
	}
	s.state.src, s.state.dup = src, dup
	return nil
}

func (s *Scratch) resetStream(ctx context.Context, r io.Reader) error {
	*s = Scratch{}
	if r == nil {
		return ErrScanRead
	}
	s.state.r, s.state.ctx, s.state.stream = r, ctx, true
	return nil
}

// ScanDocument validates exactly one JSON value in src using only s: depth
// 64, 256 members per object, 768 members in total, duplicate keys compared
// after unescaping, strict UTF-8, and no trailing data. It allocates nothing.
func ScanDocument(src []byte, s *Scratch) error {
	return scanDocument(src, s, nil)
}

func scanDocument(src []byte, s *Scratch, onClose func([]descriptor)) (err error) {
	defer s.Zero()
	if err = s.resetSlice(src, true); err != nil {
		return err
	}
	s.state.onClose = onClose
	for {
		t, err := s.next()
		if err != nil {
			return err
		}
		if t == tokEOF {
			return nil
		}
	}
}

func (s *Scratch) fail(err error) (tokKind, error) {
	if s.state.err == nil {
		s.state.err = err
	}
	return tokInvalid, s.state.err
}

// eofErr is the error for an unexpected end of input: a pending read or
// cancellation error wins over the generic syntax error.
func (s *Scratch) eofErr() error {
	if s.state.err != nil {
		return s.state.err
	}
	return ErrScanSyntax
}

func (s *Scratch) peek() (byte, bool) {
	st := &s.state
	if !st.stream {
		if st.pos < uint64(len(st.src)) {
			return st.src[st.pos], true
		}
		return 0, false
	}
	if st.wpos < st.wlen {
		return st.window[st.wpos], true
	}
	if st.eof || st.err != nil {
		return 0, false
	}
	s.fill()
	if st.wpos < st.wlen {
		return st.window[st.wpos], true
	}
	return 0, false
}

func (s *Scratch) fill() {
	st := &s.state
	st.wpos, st.wlen = 0, 0
	if st.ctx != nil {
		if e := st.ctx.Err(); e != nil {
			st.err = e
			return
		}
	}
	for tries := 0; tries < 64; tries++ {
		n, e := st.r.Read(st.window[:])
		if n < 0 || n > len(st.window) {
			st.err = ErrScanRead
			return
		}
		if e != nil && e != io.EOF {
			st.err = ErrScanRead
			return
		}
		if e == io.EOF {
			st.eof = true
		}
		if n > 0 {
			if st.pos+uint64(n) > math.MaxUint32 {
				st.err = ErrScanOffset
				return
			}
			st.wlen = int32(n)
			return
		}
		if st.eof {
			return
		}
	}
	st.err = ErrScanRead
}

// adv consumes the byte b just returned by peek, copying it to the output
// when recording is active.
func (s *Scratch) adv(b byte) {
	st := &s.state
	if st.stream {
		st.wpos++
	}
	st.pos++
	if (st.recAll && !st.recPause) || st.recOn {
		if !st.counting {
			switch {
			case st.outN < len(st.out):
				st.out[st.outN] = b
			case !st.virtual:
				if st.err == nil {
					st.err = ErrBuilderOverflow
				}
				return
			}
		}
		st.outN++
	}
}

// write appends p to the output (or only counts it).
func (s *Scratch) write(p string) error {
	st := &s.state
	if !st.counting {
		if len(p) > len(st.out)-st.outN {
			return ErrBuilderOverflow
		}
		copy(st.out[st.outN:], p)
	}
	st.outN += len(p)
	return nil
}

func (s *Scratch) writeByte(c byte) error {
	st := &s.state
	if !st.counting {
		if st.outN >= len(st.out) {
			return ErrBuilderOverflow
		}
		st.out[st.outN] = c
	}
	st.outN++
	return nil
}

// insertAt inserts p at output offset start (at or before outN), shifting
// the already-written tail right within the fixed output capacity. In
// counting mode it only counts.
func (s *Scratch) insertAt(start int, p string) error {
	st := &s.state
	if !st.counting {
		if start < 0 || start > st.outN || st.outN > len(st.out) || len(p) > len(st.out)-st.outN {
			return ErrBuilderOverflow
		}
		copy(st.out[start+len(p):], st.out[start:st.outN])
		copy(st.out[start:], p)
	}
	st.outN += len(p)
	return nil
}

// truncate rewinds the output to n, remembering the high-water mark so the
// owner can zero every byte ever written.
func (s *Scratch) truncate(n int) {
	st := &s.state
	st.outHigh = max(st.outHigh, st.outN)
	st.outN = n
}

func (s *Scratch) skipWS() (byte, bool) {
	for {
		b, ok := s.peek()
		if !ok || (b != ' ' && b != '\t' && b != '\n' && b != '\r') {
			return b, ok
		}
		s.adv(b)
	}
}

func (s *Scratch) top() *frame {
	if s.state.depth == 0 {
		return nil
	}
	return &s.frames[s.state.depth-1]
}

// next returns the next token. Strings (keys and values) are fully decoded
// into the bounded capture while being validated.
func (s *Scratch) next() (tokKind, error) {
	st := &s.state
	if st.err != nil {
		return tokInvalid, st.err
	}
	if st.ctx != nil {
		// Cancellation is also observed between tokens, not only on refills.
		if st.ticks++; st.ticks&255 == 0 {
			if e := st.ctx.Err(); e != nil {
				return s.fail(e)
			}
		}
	}
	for {
		b, ok := s.skipWS()
		if st.err != nil {
			return tokInvalid, st.err
		}
		if st.expect == expEOF {
			if ok {
				return s.fail(ErrScanSyntax)
			}
			return tokEOF, nil
		}
		if !ok {
			return s.fail(s.eofErr())
		}
		switch st.expect {
		case expValue, expArrFirst:
			if st.expect == expArrFirst && b == ']' {
				return s.closeContainer(b)
			}
			return s.beginValue(b)
		case expObjFirst, expKey:
			if st.expect == expObjFirst && b == '}' {
				return s.closeContainer(b)
			}
			if b != '"' {
				return s.fail(ErrScanSyntax)
			}
			return s.key()
		case expColon:
			if b != ':' {
				return s.fail(ErrScanSyntax)
			}
			s.adv(b)
			st.expect = expValue
		case expAfter:
			f := s.top()
			switch {
			case b == ',':
				s.adv(b)
				if f.kind == frameObject {
					st.expect = expKey
				} else {
					st.expect = expValue
				}
			case (b == '}' && f.kind == frameObject) || (b == ']' && f.kind == frameArray):
				return s.closeContainer(b)
			default:
				return s.fail(ErrScanSyntax)
			}
		default:
			return s.fail(ErrScanSyntax)
		}
	}
}

func (s *Scratch) beginValue(b byte) (tokKind, error) {
	st := &s.state
	st.recPause = false
	start := st.pos
	if f := s.top(); st.dup && f != nil && f.kind == frameObject {
		s.desc[f.descBase+f.members-1].valueStart = uint32(start)
	}
	if st.recValue {
		st.recValue, st.recOn, st.recDepth = false, true, st.depth
	}
	st.tokStart = start
	var t tokKind
	var err error
	switch {
	case b == '{' || b == '[':
		if st.depth >= MaxScanDepth {
			return s.fail(ErrScanDepth)
		}
		f := &s.frames[st.depth]
		*f = frame{kind: frameArray, descBase: st.descTop, start: uint32(start)}
		st.expect, t = expArrFirst, tokArrStart
		if b == '{' {
			f.kind, st.expect, t = frameObject, expObjFirst, tokObjStart
		}
		st.depth++
		s.adv(b)
		st.tokEnd = st.pos
		return t, st.err
	case b == '"':
		t, err = tokString, s.lexString()
	case b == '-' || (b >= '0' && b <= '9'):
		t, err = tokNumber, s.lexNumber()
	case b == 't':
		t, err = tokLiteral, s.lexLiteral("true")
	case b == 'f':
		t, err = tokLiteral, s.lexLiteral("false")
	case b == 'n':
		t, err = tokLiteral, s.lexLiteral("null")
	default:
		return s.fail(ErrScanSyntax)
	}
	if err != nil {
		return s.fail(err)
	}
	st.tokEnd = st.pos
	s.valueDone()
	return t, st.err
}

// valueDone runs after a complete value at the current depth.
func (s *Scratch) valueDone() {
	st := &s.state
	f := s.top()
	if f == nil {
		st.expect = expEOF
	} else {
		st.expect = expAfter
		if st.dup && f.kind == frameObject {
			s.desc[f.descBase+f.members-1].valueEnd = uint32(st.pos)
		}
	}
	if st.recOn && st.recDepth == st.depth {
		st.recOn = false
	}
}

func (s *Scratch) key() (tokKind, error) {
	st := &s.state
	f := s.top()
	start := st.pos
	if f.members >= MaxObjectMembers && st.dup {
		return s.fail(ErrScanObjectMembers)
	}
	if st.dup {
		if st.total >= MaxTotalMembers {
			return s.fail(ErrScanTotalMembers)
		}
		s.desc[st.descTop] = descriptor{keyStart: uint32(start)}
		st.descTop++
		st.total++
	}
	f.members++
	if err := s.lexString(); err != nil {
		return s.fail(err)
	}
	if st.dup {
		s.desc[st.descTop-1].keyEnd = uint32(st.pos)
	}
	st.tokStart, st.tokEnd, st.expect = start, st.pos, expColon
	return tokKey, st.err
}

func (s *Scratch) closeContainer(b byte) (tokKind, error) {
	st := &s.state
	st.recPause = false
	f := s.top()
	s.adv(b)
	t := tokArrEnd
	if f.kind == frameObject {
		t = tokObjEnd
		if st.dup {
			members := s.desc[f.descBase : f.descBase+f.members]
			sortDescriptors(st.src, members)
			for i := 1; i < len(members); i++ {
				if compareKeys(st.src, members[i-1], members[i]) == 0 {
					return s.fail(ErrScanDuplicateKey)
				}
			}
			if st.onClose != nil {
				st.onClose(members)
			}
			clear(members)
			st.descTop = f.descBase
		}
	}
	st.tokStart, st.tokEnd = uint64(f.start), st.pos
	*f = frame{}
	st.depth--
	s.valueDone()
	return t, st.err
}

// skip consumes the remainder of a value whose first token was t.
func (s *Scratch) skip(t tokKind) error {
	if t != tokObjStart && t != tokArrStart {
		return nil
	}
	target := s.state.depth - 1
	for s.state.depth > target {
		if _, err := s.next(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scratch) capIs(lit string) bool {
	st := &s.state
	return !st.capOver && string(st.capture[:st.capLen]) == lit
}

func (s *Scratch) emitDecoded(p []byte) {
	st := &s.state
	for _, c := range p {
		if st.decLen < math.MaxUint32 {
			st.decLen++
		}
		if int(st.capLen) < captureBytes {
			st.capture[st.capLen] = c
			st.capLen++
		} else {
			st.capOver = true
		}
	}
}

func (s *Scratch) emitRune(r rune) {
	var tmp [4]byte
	if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || (r >= 0x80 && r <= 0x9f) {
		s.state.badCtl = true
	}
	n := utf8.EncodeRune(tmp[:], r)
	s.emitDecoded(tmp[:n])
}

func (s *Scratch) lexString() error {
	st := &s.state
	b, _ := s.peek()
	s.adv(b)
	st.capLen, st.capOver, st.decLen, st.badCtl = 0, false, 0, false
	for {
		b, ok := s.peek()
		if !ok {
			return s.eofErr()
		}
		switch {
		case b == '"':
			s.adv(b)
			return nil
		case b == '\\':
			s.adv(b)
			e, ok := s.peek()
			if !ok {
				return s.eofErr()
			}
			s.adv(e)
			var r rune
			switch e {
			case '"', '\\', '/':
				r = rune(e)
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
				v, err := s.hex4()
				if err != nil {
					return err
				}
				r = v
				if r >= 0xdc00 && r <= 0xdfff {
					return ErrScanUTF8
				}
				if r >= 0xd800 && r <= 0xdbff {
					for _, want := range [2]byte{'\\', 'u'} {
						c, ok := s.peek()
						if !ok {
							return s.eofErr()
						}
						if c != want {
							return ErrScanUTF8
						}
						s.adv(c)
					}
					lo, err := s.hex4()
					if err != nil {
						return err
					}
					if lo < 0xdc00 || lo > 0xdfff {
						return ErrScanUTF8
					}
					r = 0x10000 + (r-0xd800)<<10 + (lo - 0xdc00)
				}
			default:
				return ErrScanSyntax
			}
			s.emitRune(r)
		case b < 0x20:
			return ErrScanControl
		case b < 0x80:
			s.adv(b)
			s.emitDecoded([]byte{b})
		default:
			var tmp [4]byte
			need := 0
			switch {
			case b >= 0xc2 && b <= 0xdf:
				need = 2
			case b >= 0xe0 && b <= 0xef:
				need = 3
			case b >= 0xf0 && b <= 0xf4:
				need = 4
			default:
				return ErrScanUTF8
			}
			tmp[0] = b
			s.adv(b)
			for i := 1; i < need; i++ {
				c, ok := s.peek()
				if !ok {
					return s.eofErr()
				}
				if c&0xc0 != 0x80 {
					return ErrScanUTF8
				}
				tmp[i] = c
				s.adv(c)
			}
			// The lead byte fixed need and every continuation byte was
			// checked, so a short decode alone marks an invalid sequence
			// (overlong, surrogate, or above U+10FFFF). A correctly encoded
			// U+FFFD (EF BF BD) decodes to (utf8.RuneError, 3) and is valid.
			r, size := utf8.DecodeRune(tmp[:need])
			if size != need {
				return ErrScanUTF8
			}
			if r >= 0x80 && r <= 0x9f {
				st.badCtl = true
			}
			s.emitDecoded(tmp[:need])
		}
	}
}

func (s *Scratch) hex4() (rune, error) {
	var r rune
	for i := 0; i < 4; i++ {
		c, ok := s.peek()
		if !ok {
			return 0, s.eofErr()
		}
		v, ok := hexValue(c)
		if !ok {
			return 0, ErrScanSyntax
		}
		s.adv(c)
		r = r<<4 | rune(v)
	}
	return r, nil
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func (s *Scratch) digits() int {
	n := 0
	for {
		c, ok := s.peek()
		if !ok || c < '0' || c > '9' {
			return n
		}
		s.adv(c)
		n++
	}
}

func (s *Scratch) lexNumber() error {
	if c, _ := s.peek(); c == '-' {
		s.adv(c)
	}
	c, ok := s.peek()
	switch {
	case !ok:
		return s.eofErr()
	case c == '0':
		s.adv(c)
	case c >= '1' && c <= '9':
		s.digits()
	default:
		return ErrScanSyntax
	}
	if c, ok := s.peek(); ok && c == '.' {
		s.adv(c)
		if s.digits() == 0 {
			return s.eofOrSyntax()
		}
	}
	if c, ok := s.peek(); ok && (c == 'e' || c == 'E') {
		s.adv(c)
		if c, ok := s.peek(); ok && (c == '+' || c == '-') {
			s.adv(c)
		}
		if s.digits() == 0 {
			return s.eofOrSyntax()
		}
	}
	return s.state.err
}

func (s *Scratch) eofOrSyntax() error {
	if s.state.err != nil {
		return s.state.err
	}
	return ErrScanSyntax
}

func (s *Scratch) lexLiteral(lit string) error {
	for i := 0; i < len(lit); i++ {
		c, ok := s.peek()
		if !ok {
			return s.eofErr()
		}
		if c != lit[i] {
			return ErrScanSyntax
		}
		s.adv(c)
	}
	return nil
}

// keyDecoder yields the decoded UTF-8 bytes of a validated quoted string
// token directly from the source; it stores no decoded key.
type keyDecoder struct {
	src    []byte
	i, end uint32
	buf    [4]byte
	bn, bi uint8
}

func newKeyDecoder(src []byte, start, end uint32) keyDecoder {
	return keyDecoder{src: src, i: start + 1, end: end - 1}
}

func (d *keyDecoder) hex(at uint32) rune {
	var r rune
	for _, c := range d.src[at : at+4] {
		v, _ := hexValue(c)
		r = r<<4 | rune(v)
	}
	return r
}

func (d *keyDecoder) next() (byte, bool) {
	if d.bi < d.bn {
		c := d.buf[d.bi]
		d.bi++
		return c, true
	}
	if d.i >= d.end {
		return 0, false
	}
	c := d.src[d.i]
	if c != '\\' {
		d.i++
		return c, true
	}
	e := d.src[d.i+1]
	d.i += 2
	switch e {
	case 'b':
		return '\b', true
	case 'f':
		return '\f', true
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	case 'u':
		r := d.hex(d.i)
		d.i += 4
		if r >= 0xd800 && r <= 0xdbff {
			r = 0x10000 + (r-0xd800)<<10 + (d.hex(d.i+2) - 0xdc00)
			d.i += 6
		}
		d.bn = uint8(utf8.EncodeRune(d.buf[:], r))
		d.bi = 1
		return d.buf[0], true
	default:
		return e, true
	}
}

// compareKeys orders two validated key tokens by their decoded UTF-8 bytes.
func compareKeys(src []byte, a, b descriptor) int {
	da := newKeyDecoder(src, a.keyStart, a.keyEnd)
	db := newKeyDecoder(src, b.keyStart, b.keyEnd)
	for {
		ca, oka := da.next()
		cb, okb := db.next()
		switch {
		case !oka && !okb:
			return 0
		case !oka:
			return -1
		case !okb:
			return 1
		case ca != cb:
			if ca < cb {
				return -1
			}
			return 1
		}
	}
}

// sortDescriptors is an in-place insertion sort (at most 256 members).
func sortDescriptors(src []byte, m []descriptor) {
	for i := 1; i < len(m); i++ {
		for j := i; j > 0 && compareKeys(src, m[j-1], m[j]) > 0; j-- {
			m[j-1], m[j] = m[j], m[j-1]
		}
	}
}
