package transition

import (
	"bytes"
	"context"
	"io"
	"sync"

	"codex-proxy-for-claude/internal/provider"
)

// ErrStatelessInput is the fixed rejection for a nil body or invalid target.
const ErrStatelessInput provider.Error = "stateless_projection_input_invalid"

// Stateless is the store-free projector used when a request carries no
// session. It holds only the persistent marker key and the frozen legacy
// policy. The policy is retained to satisfy the Task 5 construction contract
// (the projector is fixed to one validated policy) but is deliberately never
// consulted: without a session the epoch heuristic cannot apply, so every
// ambiguous legacy block is rejected regardless of the policy state.
type Stateless struct {
	policy    Policy
	markerKey []byte
}

// NewStateless fixes the frozen legacy policy and copies the marker key.
func NewStateless(policy Policy, markerKey []byte) *Stateless {
	return &Stateless{policy: policy, markerKey: bytes.Clone(markerKey)}
}

// Project applies the closed stateless matrix. Every target rejects an
// ambiguous legacy thinking block with ErrLegacyThinkingProvenanceUnavailable
// (the epoch heuristic never applies without a session). An Anthropic target
// removes only thinking whose cdxp1 marker verifies with the persistent key,
// dropping a message that this leaves empty unless it is the final assistant
// message (see requestWalk.message); every other body, including all
// unverified native opaque/redacted thinking and every Codex-bound body, is
// borrowed byte-identical with a no-op release.
//
// A changed body takes three passes over the borrowed view: a counting pass
// that finds removals and the message count, a counting pass that knows the
// final message and so computes the exact output length, and a writing pass
// into one exactly-sized owned clone. The 16 KiB scratch and any unreturned
// clone are zeroed on success, error, cancellation, and panic.
func (p *Stateless) Project(ctx context.Context, body provider.BodyView, target provider.Kind) (StatelessProjection, error) {
	if p == nil || body == nil || !target.Valid() {
		return nil, ErrStatelessInput
	}
	s := new(Scratch)
	defer s.Zero()
	w := requestWalk{s: s, mode: walkStateless, verifier: newMarkerVerifier(p.markerKey),
		rejectAmbiguous: true, removeVerified: target == provider.KindAnthropic, lastIdx: -1}
	pass := func(out []byte) error {
		if err := s.resetStream(ctx, body.Reader()); err != nil {
			return err
		}
		s.state.recAll = w.removeVerified
		s.state.counting = out == nil
		// Bytes of a to-be-removed element may transiently pass the exact
		// capacity; they are counted, dropped, and always truncated away.
		s.state.out, s.state.virtual = out, out != nil
		w.removed, w.msgCount = 0, 0
		return w.run()
	}
	if err := pass(nil); err != nil {
		return nil, err
	}
	if !w.removeVerified || w.removed == 0 {
		return borrowedProjection{body: body}, nil
	}
	removed, msgs := w.removed, w.msgCount
	w.lastIdx = msgs - 1
	if err := pass(nil); err != nil {
		return nil, err
	}
	n := s.state.outN
	out := make([]byte, n)
	if statelessCloneHook != nil {
		statelessCloneHook(out)
	}
	done := false
	defer func() {
		if !done {
			clear(out)
		}
	}()
	if err := pass(out); err != nil {
		return nil, err
	}
	if s.state.outN != n || w.removed != removed || w.msgCount != msgs {
		return nil, ErrRequestBodyInvalid
	}
	done = true
	return &ownedProjection{body: &ownedBody{buf: out}}, nil
}

// statelessCloneHook observes the owned clone in tests only.
var statelessCloneHook func([]byte)

// borrowedProjection borrows the outer view; its Release is a no-op.
type borrowedProjection struct{ body provider.BodyView }

func (b borrowedProjection) Body() provider.BodyView { return b.body }
func (borrowedProjection) Release()                  {}

// ownedProjection owns one bounded clone; Release zeroes it exactly once.
type ownedProjection struct {
	body *ownedBody
	once sync.Once
}

func (p *ownedProjection) Body() provider.BodyView { return p.body }
func (p *ownedProjection) Release()                { p.once.Do(p.body.release) }

// ownedBody is the owned clone as a BodyView; once released it exposes
// nothing (Len 0, EOF readers, nil Clone).
type ownedBody struct {
	mu  sync.RWMutex
	buf []byte
}

// String and GoString redact the owned clone exactly like the outer
// httpserver.Body, so formatting a projection's Body never prints the
// conversation it holds.
func (b *ownedBody) String() string   { return "[REDACTED_BODY]" }
func (b *ownedBody) GoString() string { return "[REDACTED_BODY]" }

func (b *ownedBody) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.buf)
}

func (b *ownedBody) Reader() io.Reader { return &ownedReader{body: b} }

func (b *ownedBody) Clone() []byte {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.buf == nil {
		return nil
	}
	return bytes.Clone(b.buf)
}

func (b *ownedBody) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.buf)
	b.buf = nil
}

type ownedReader struct {
	body *ownedBody
	off  int
}

func (r *ownedReader) Read(p []byte) (int, error) {
	r.body.mu.RLock()
	defer r.body.mu.RUnlock()
	if r.off >= len(r.body.buf) {
		return 0, io.EOF
	}
	n := copy(p, r.body.buf[r.off:])
	r.off += n
	return n, nil
}
