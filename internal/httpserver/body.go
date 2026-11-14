package httpserver

import (
	"bytes"
	"context"
	"io"
	"sync"

	"codex-proxy-for-claude/internal/provider"
)

type bodyContextKey struct{}

// Body is the protected request's bounded body. The outer middleware alone
// reads it from the connection (once) and owns and zeroes its bytes;
// downstream code receives it only as a borrowed provider.BodyView from
// BodyFromContext — the request's r.Body is http.NoBody, so there is no
// second reader and no second full-body copy. Once the handler returns the
// view is released: Len is 0, readers return EOF, and Clone returns nil, so
// a retained view exposes nothing. Its formatted representation is
// redacted so request content never reaches a log line.
type Body struct {
	mu       sync.RWMutex
	buf      []byte
	released bool
}

func (b *Body) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.released {
		return 0
	}
	return len(b.buf)
}

// String and GoString redact the view: formatting never prints content.
func (b *Body) String() string   { return "[REDACTED_BODY]" }
func (b *Body) GoString() string { return "[REDACTED_BODY]" }

// Reader returns an independent read-only cursor over the view.
func (b *Body) Reader() io.Reader { return &bodyReader{body: b} }

// Clone returns caller-owned mutable bytes; the caller zeroes them.
func (b *Body) Clone() []byte {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.released {
		return nil
	}
	return bytes.Clone(b.buf)
}

func (b *Body) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	zeroBytes(b.buf[:cap(b.buf)])
	b.buf, b.released = nil, true
}

type bodyReader struct {
	body   *Body
	offset int
}

func (r *bodyReader) Read(p []byte) (int, error) {
	r.body.mu.RLock()
	defer r.body.mu.RUnlock()
	if r.body.released || r.offset >= len(r.body.buf) {
		return 0, io.EOF
	}
	n := copy(p, r.body.buf[r.offset:])
	r.offset += n
	return n, nil
}

// BodyFromContext returns the protected request's borrowed body view. When no
// body was attached it returns an untyped nil view, never a nil *Body boxed in
// a non-nil interface: an empty protected POST arrives as http.NoBody with
// Content-Length 0, withBodyLimit attaches nothing, and a boxed nil would pass
// every caller's `view == nil` guard and panic on its first Len call (a 500
// where the empty body deserves the 400 invalid_request_error).
func BodyFromContext(ctx context.Context) (provider.BodyView, bool) {
	body, ok := ctx.Value(bodyContextKey{}).(*Body)
	if !ok || body == nil {
		return nil, false
	}
	return body, true
}
