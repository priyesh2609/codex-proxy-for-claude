package transition

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"hash"
	"io"
	"math"

	"codex-proxy-for-claude/internal/provider"
)

// ErrAnchorInput is the fixed rejection for invalid anchor input.
const ErrAnchorInput provider.Error = "anchor_input_invalid"

// anchorDomain separates boundary-anchor MACs from every other HMAC use.
const anchorDomain = "\x1dcodex-proxy/anchor/v1\x00"

// AnchorKey is the random 32-byte process-ephemeral anchor HMAC key. It is
// never persisted; a restart therefore invalidates every anchor, which only
// suspends (never relocates) a bridge. Formatting is redacted.
type AnchorKey struct {
	key [32]byte
	ok  bool
}

// NewAnchorKey reads exactly 32 bytes of entropy (crypto/rand.Reader in
// production).
func NewAnchorKey(entropy io.Reader) (*AnchorKey, error) {
	if entropy == nil {
		return nil, ErrAnchorInput
	}
	k := &AnchorKey{}
	if _, err := io.ReadFull(entropy, k.key[:]); err != nil {
		k.key = [32]byte{}
		return nil, ErrAnchorInput
	}
	k.ok = true
	return k, nil
}

func (k *AnchorKey) Valid() bool { return k != nil && k.ok }

// Zero clears the key; the key is then invalid.
func (k *AnchorKey) Zero() {
	if k != nil {
		*k = AnchorKey{}
	}
}

func (*AnchorKey) String() string   { return "[REDACTED_ANCHOR_KEY]" }
func (*AnchorKey) GoString() string { return "[REDACTED_ANCHOR_KEY]" }

// Anchor is the zero-based boundary message ordinal plus the domain-separated
// HMAC-SHA-256 of that message's canonical projection. It is a fixed-size
// value and retains no message content.
type Anchor struct {
	ordinal uint32
	mac     [32]byte
	valid   bool
}

func (a Anchor) Valid() bool { return a.valid }

// Ordinal is the anchored message index, or -1 for an invalid anchor.
func (a Anchor) Ordinal() int {
	if !a.valid {
		return -1
	}
	return int(a.ordinal)
}

// Equal requires both anchors valid, the same ordinal, and the same MAC
// (constant-time). It never searches for a similar message.
func (a Anchor) Equal(b Anchor) bool {
	return a.valid && b.valid && a.ordinal == b.ordinal && hmac.Equal(a.mac[:], b.mac[:])
}

// messageScan is the scalar result of one streaming walk over messages[].
type messageScan struct {
	count     int  // number of messages[] elements
	lastUser  int  // index of the latest role:"user" message, -1 if none
	assistant bool // some element is a role:"assistant" message
	tools     bool // the root tools value is a non-empty array
	eligible  bool // the latest user message's content is a string or array
	recordObj bool // the recorded element is an object
	recordLen int  // bytes of the recorded element in out
}

// scanMessages streams body once with s, validating the whole document, and
// records messages[record] verbatim into out (record < 0 records nothing).
func scanMessages(ctx context.Context, body provider.BodyView, s *Scratch, record int, out []byte) (messageScan, error) {
	res := messageScan{lastUser: -1}
	if err := s.resetStream(ctx, body.Reader()); err != nil {
		return res, err
	}
	st := &s.state
	st.out = out
	w := requestWalk{s: s}
	t, err := s.next()
	if err != nil {
		return res, err
	}
	if t != tokObjStart {
		if !isValueStart(t) {
			return res, ErrScanSyntax
		}
		if err := s.skip(t); err != nil {
			return res, err
		}
		return res, w.finish()
	}
	seen := false
	for {
		more, err := w.nextKey()
		if err != nil {
			return res, err
		}
		if !more {
			break
		}
		isMessages, isTools := s.capIs("messages"), s.capIs("tools")
		if isMessages {
			if seen {
				return res, ErrScanDuplicateKey
			}
			seen = true
		}
		t, err := w.nextValue()
		if err != nil {
			return res, err
		}
		switch {
		case isMessages && t == tokArrStart:
			err = scanMessageArray(&w, record, &res)
		case isTools && t == tokArrStart:
			res.tools, err = skipArrayNonEmpty(&w)
		default:
			err = s.skip(t)
		}
		if err != nil {
			return res, err
		}
	}
	return res, w.finish()
}

// skipArrayNonEmpty skips an array whose '[' was just consumed and reports
// whether it held any element.
func skipArrayNonEmpty(w *requestWalk) (bool, error) {
	for n := 0; ; n++ {
		t, err := w.nextElement()
		if err != nil {
			return false, err
		}
		if t == tokArrEnd {
			return n > 0, nil
		}
		if err := w.s.skip(t); err != nil {
			return false, err
		}
	}
}

func scanMessageArray(w *requestWalk, record int, res *messageScan) error {
	s := w.s
	st := &s.state
	for idx := 0; ; idx++ {
		st.recValue = idx == record
		t, err := w.nextElement()
		st.recValue = false
		if err != nil {
			return err
		}
		if t == tokArrEnd {
			res.count = idx
			return nil
		}
		if t != tokObjStart {
			if err := s.skip(t); err != nil {
				return err
			}
			if idx == record {
				res.recordLen = st.outN
			}
			continue
		}
		user, content := false, tokInvalid
		seenRole, seenContent := false, false
		for {
			more, err := w.nextKey()
			if err != nil {
				return err
			}
			if !more {
				break
			}
			switch {
			case s.capIs("role"):
				if seenRole {
					return ErrScanDuplicateKey
				}
				seenRole = true
				t, err := w.nextValue()
				if err != nil {
					return err
				}
				user = t == tokString && s.capIs("user")
				if t == tokString && s.capIs("assistant") {
					res.assistant = true
				}
				if err := s.skip(t); err != nil {
					return err
				}
			case s.capIs("content"):
				if seenContent {
					return ErrScanDuplicateKey
				}
				seenContent = true
				t, err := w.nextValue()
				if err != nil {
					return err
				}
				content = t
				if err := s.skip(t); err != nil {
					return err
				}
			default:
				if err := w.skipMember(); err != nil {
					return err
				}
			}
		}
		if user {
			res.lastUser = idx
			res.eligible = content == tokString || content == tokArrStart
		}
		if idx == record {
			res.recordObj, res.recordLen = true, st.outN
		}
	}
}

// LocateBoundary returns the ordinal of the latest role:"user" message and
// whether its content is a string or array (the only shapes that can receive
// a bridge). It never falls back to an earlier user message and never
// invents one: ordinal -1 means no user message exists.
func LocateBoundary(ctx context.Context, body provider.BodyView, s *Scratch) (int, bool, error) {
	if body == nil || s == nil {
		return -1, false, ErrAnchorInput
	}
	defer s.Zero()
	res, err := scanMessages(ctx, body, s, -1, nil)
	if err != nil {
		return -1, false, err
	}
	return res.lastUser, res.eligible, nil
}

// NeedsSession reports whether a request carries a role:"assistant" message
// or a non-empty root tools array. A request with neither is a client
// background call (Claude Code's quota probe, /model check, or title
// generation), so the gateway serves it without session state (spec
// amendment S114) and it cannot move the session's binding. Real turns,
// including the first turn after compaction, always carry tools.
func NeedsSession(ctx context.Context, body provider.BodyView, s *Scratch) (bool, error) {
	if body == nil || s == nil {
		return false, ErrAnchorInput
	}
	defer s.Zero()
	res, err := scanMessages(ctx, body, s, -1, nil)
	if err != nil {
		return false, err
	}
	return res.assistant || res.tools, nil
}

// ComputeAnchor canonicalizes messages[ordinal] of the pre-injection request
// and returns its anchor. The message is recorded temporarily into b's spare
// capacity (the already-counted output clone), canonicalized in place with
// the fixed scratch, streamed into the HMAC, and zeroed; b's length is
// unchanged on every path. An out-of-range ordinal or non-object element
// yields an invalid anchor and no error. Canonicalization limit violations
// (depth 64, 256 members per object, 768 in total, duplicate keys) are
// returned as scanner errors: the caller's local 400.
func ComputeAnchor(ctx context.Context, body provider.BodyView, ordinal int, key *AnchorKey, s *Scratch, b *Builder) (Anchor, error) {
	if body == nil || s == nil || b == nil || !key.Valid() {
		return Anchor{}, ErrAnchorInput
	}
	if ordinal < 0 || ordinal > math.MaxUint32 {
		s.Zero()
		return Anchor{}, nil
	}
	out := b.buf[b.n:]
	written := 0
	defer func() {
		clear(out[:min(len(out), max(written, s.state.outN, s.state.outHigh))])
		s.Zero()
	}()
	res, err := scanMessages(ctx, body, s, ordinal, out)
	written = max(s.state.outN, s.state.outHigh)
	if err != nil {
		return Anchor{}, err
	}
	if res.count <= ordinal || !res.recordObj {
		return Anchor{}, nil
	}
	h := hmac.New(sha256.New, key.key[:])
	h.Write([]byte(anchorDomain))
	sink := &canonSink{h: h}
	if err := canonicalize(out[:res.recordLen], s, sink); err != nil {
		return Anchor{}, err
	}
	a := Anchor{ordinal: uint32(ordinal), valid: true}
	h.Sum(a.mac[:0])
	return a, nil
}

// BoundaryAnchor anchors the latest user message when it can receive a
// bridge; otherwise it returns an invalid anchor (the candidate is explicit
// none and summary generation is skipped).
func BoundaryAnchor(ctx context.Context, body provider.BodyView, key *AnchorKey, s *Scratch, b *Builder) (Anchor, error) {
	if b == nil || !key.Valid() {
		return Anchor{}, ErrAnchorInput
	}
	ordinal, eligible, err := LocateBoundary(ctx, body, s)
	if err != nil || !eligible {
		return Anchor{}, err
	}
	return ComputeAnchor(ctx, body, ordinal, key, s, b)
}

// canonSink buffers canonical bytes into an HMAC (or, in tests, a slice).
type canonSink struct {
	h   hash.Hash
	out []byte
	n   int
	buf [512]byte
}

func (k *canonSink) byte(c byte) {
	if k.n == len(k.buf) {
		k.flush()
	}
	k.buf[k.n] = c
	k.n++
}

func (k *canonSink) write(p []byte) {
	for len(p) > 0 {
		if k.n == len(k.buf) {
			k.flush()
		}
		n := copy(k.buf[k.n:], p)
		k.n += n
		p = p[n:]
	}
}

func (k *canonSink) flush() {
	if k.h != nil {
		k.h.Write(k.buf[:k.n])
	} else {
		k.out = append(k.out, k.buf[:k.n]...)
	}
	k.n = 0
}

// canonicalMessage exposes the canonical projection bytes for goldens.
func canonicalMessage(msg []byte, s *Scratch, out *[]byte) error {
	sink := &canonSink{}
	err := canonicalize(msg, s, sink)
	*out = sink.out
	return err
}

// canonicalize strictly validates one message object (duplicate keys after
// unescaping, depth 64, 256 members per object, 768 in total, counting
// members later removed) and emits its canonical projection: compact UTF-8
// JSON, object members sorted in place by the decoded UTF-8 bytes of their
// keys, array order retained, JSON number text preserved, strings re-encoded
// with the shortest escaping, and content-block-level cache_control members
// removed. Descriptors are source spans in s; no decoded key is stored.
func canonicalize(msg []byte, s *Scratch, sink *canonSink) error {
	defer func() {
		clear(sink.buf[:])
		s.Zero()
	}()
	if err := scanDocument(msg, s, nil); err != nil {
		return err
	}
	c := canon{src: msg, s: s, sink: sink}
	i := c.ws(0)
	if i >= uint32(len(msg)) || msg[i] != '{' {
		return ErrAnchorInput
	}
	if _, err := c.value(i, ctxMessage); err != nil {
		return err
	}
	sink.flush()
	return nil
}

type canonCtx uint8

const (
	ctxPlain   canonCtx = iota
	ctxMessage          // the message object itself
	ctxContent          // the message's content array
	ctxBlock            // a direct element of the content array
)

// canon emits an already-validated document; descriptors of the open objects
// form a stack in s.desc (at most 768 in total, enforced by validation).
type canon struct {
	src  []byte
	s    *Scratch
	sink *canonSink
	top  uint32
}

func (c *canon) ws(i uint32) uint32 {
	for i < uint32(len(c.src)) {
		switch c.src[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func (c *canon) stringEnd(i uint32) uint32 {
	for j := i + 1; ; {
		switch c.src[j] {
		case '\\':
			j += 2
		case '"':
			return j + 1
		default:
			j++
		}
	}
}

func (c *canon) scalarEnd(i uint32) uint32 {
	for i < uint32(len(c.src)) {
		switch c.src[i] {
		case ',', '}', ']', ' ', '\t', '\n', '\r':
			return i
		}
		i++
	}
	return i
}

func (c *canon) skipValue(i uint32) uint32 {
	switch c.src[i] {
	case '"':
		return c.stringEnd(i)
	case '{', '[':
		depth := 0
		for j := i; ; {
			switch c.src[j] {
			case '"':
				j = c.stringEnd(j)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return j + 1
				}
			}
			j++
		}
	}
	return c.scalarEnd(i)
}

func (c *canon) value(i uint32, ctx canonCtx) (uint32, error) {
	i = c.ws(i)
	switch c.src[i] {
	case '{':
		return c.object(i, ctx)
	case '[':
		return c.array(i, ctx)
	case '"':
		e := c.stringEnd(i)
		c.str(i, e)
		return e, nil
	}
	e := c.scalarEnd(i)
	c.sink.write(c.src[i:e]) // number text and literals are preserved
	return e, nil
}

func (c *canon) object(i uint32, ctx canonCtx) (uint32, error) {
	base := c.top
	j := c.ws(i + 1)
	if c.src[j] != '}' {
		for {
			if c.top >= MaxTotalMembers {
				return 0, ErrScanTotalMembers
			}
			ks, ke := j, c.stringEnd(j)
			vs := c.ws(c.ws(ke) + 1)
			ve := c.skipValue(vs)
			c.s.desc[c.top] = descriptor{keyStart: ks, keyEnd: ke, valueStart: vs, valueEnd: ve}
			c.top++
			j = c.ws(ve)
			if c.src[j] != ',' {
				break
			}
			j = c.ws(j + 1)
		}
	}
	members := c.s.desc[base:c.top]
	sortDescriptors(c.src, members)
	c.sink.byte('{')
	first := true
	for _, d := range members {
		if ctx == ctxBlock && keyIs(c.src, d, "cache_control") {
			continue
		}
		child := ctxPlain
		if ctx == ctxMessage && keyIs(c.src, d, "content") {
			child = ctxContent
		}
		if !first {
			c.sink.byte(',')
		}
		first = false
		c.str(d.keyStart, d.keyEnd)
		c.sink.byte(':')
		if _, err := c.value(d.valueStart, child); err != nil {
			return 0, err
		}
	}
	c.sink.byte('}')
	clear(members)
	c.top = base
	return j + 1, nil
}

func (c *canon) array(i uint32, ctx canonCtx) (uint32, error) {
	child := ctxPlain
	if ctx == ctxContent {
		child = ctxBlock
	}
	c.sink.byte('[')
	j := c.ws(i + 1)
	if c.src[j] == ']' {
		c.sink.byte(']')
		return j + 1, nil
	}
	for n := 0; ; n++ {
		if n > 0 {
			c.sink.byte(',')
		}
		e, err := c.value(j, child)
		if err != nil {
			return 0, err
		}
		j = c.ws(e)
		if c.src[j] != ',' {
			c.sink.byte(']')
			return j + 1, nil
		}
		j = c.ws(j + 1)
	}
}

const lowerHex = "0123456789abcdef"

// str re-encodes a validated string token from its decoded bytes: quote,
// backslash, and the \b \f \n \r \t controls use two bytes, other C0 controls
// use \u00xx, and every other byte (all non-ASCII UTF-8) is emitted raw.
func (c *canon) str(start, end uint32) {
	k := c.sink
	k.byte('"')
	d := newKeyDecoder(c.src, start, end)
	for {
		b, ok := d.next()
		if !ok {
			break
		}
		switch b {
		case '"', '\\':
			k.byte('\\')
			k.byte(b)
		case '\b':
			k.write([]byte(`\b`))
		case '\f':
			k.write([]byte(`\f`))
		case '\n':
			k.write([]byte(`\n`))
		case '\r':
			k.write([]byte(`\r`))
		case '\t':
			k.write([]byte(`\t`))
		default:
			if b < 0x20 {
				k.write([]byte(`\u00`))
				k.byte(lowerHex[b>>4])
				k.byte(lowerHex[b&15])
			} else {
				k.byte(b)
			}
		}
	}
	k.byte('"')
}

// keyIs compares a key token's decoded bytes with lit.
func keyIs(src []byte, d descriptor, lit string) bool {
	dec := newKeyDecoder(src, d.keyStart, d.keyEnd)
	for i := 0; i < len(lit); i++ {
		if c, ok := dec.next(); !ok || c != lit[i] {
			return false
		}
	}
	_, more := dec.next()
	return !more
}
