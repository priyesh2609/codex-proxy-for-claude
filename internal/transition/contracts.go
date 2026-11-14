package transition

import (
	"context"
	"net/http"

	"codex-proxy-for-claude/internal/provider"
)

// ErrLegacyThinkingProvenanceUnavailable is the fixed compatibility rejection
// for an ambiguous legacy thinking block. The gateway maps it to a local
// 409 invalid_request_error; the bytes are neither stripped nor forwarded.
const ErrLegacyThinkingProvenanceUnavailable provider.Error = "legacy_thinking_provenance_unavailable"

// Summary bounds follow the frozen configuration maxima: content at most
// handoff.max_summary_content_bytes (64 KiB) and strictly below the response
// bound, response at most handoff.max_summary_response_bytes (1 MiB), and the
// encoded request at most settings.max_request_body (64 MiB) plus
// handoff.max_mutation_overhead_bytes (1 MiB).
const (
	maxSummaryContentBytes  = 64 << 10
	maxSummaryResponseBytes = 1 << 20
	maxSummaryRequestBytes  = 64<<20 + 1<<20
)

// NativeHeaderView applies the closed internal Anthropic header set to an
// outgoing request. It is call-scoped: it becomes invalid when the call that
// received it returns and must never be retained. Implementations redact
// String, GoString, and JSON representations.
type NativeHeaderView interface {
	Apply(http.Header) error
}

// SummaryInput is call-scoped. Conversation is the outer-owned read-only body;
// PriorBridge is a read-only view of coordinator-owned store memory. A
// generator retains none of them.
type SummaryInput struct {
	Source                                             provider.Binding
	ParentRequestID                                    string
	Conversation                                       provider.BodyView // outer-owned, read-only, call-scoped
	PriorBridge                                        []byte            // coordinator-owned store view, read-only, call-scoped
	NativeHeaders                                      NativeHeaderView  // non-nil only for an Anthropic source
	MaxRequestBytes, MaxResponseBytes, MaxContentBytes int
}

func (s SummaryInput) Valid() bool {
	if !s.Source.Valid() || s.ParentRequestID == "" || s.Conversation == nil {
		return false
	}
	if (s.Source.Provider == provider.KindAnthropic) != (s.NativeHeaders != nil) {
		return false
	}
	return s.MaxRequestBytes > 0 && s.MaxRequestBytes <= maxSummaryRequestBytes &&
		s.MaxResponseBytes > 0 && s.MaxResponseBytes <= maxSummaryResponseBytes &&
		s.MaxContentBytes > 0 && s.MaxContentBytes <= maxSummaryContentBytes &&
		s.MaxContentBytes < s.MaxResponseBytes
}

// SummaryResult transfers Body ownership to the coordinator, which always
// zeroes it. A nil Usage writes no handoff row; a valid Usage is metered even
// when Body is invalid or Generate returns an error.
type SummaryResult struct {
	Body  []byte
	Usage *provider.UsageObservation
}

func (s SummaryResult) Valid() bool { return s.Usage == nil || s.Usage.Valid() }

// SummaryGenerator hard-pins Source, disables stream and tools, enforces all
// three byte bounds, honors cancellation, and zeroes its encoded provider
// request exactly once on every path.
type SummaryGenerator interface {
	Generate(context.Context, SummaryInput) (SummaryResult, error)
}

// Target is the provider-neutral dispatch target. SelectionFingerprint is the
// registry selection fingerprint for an OpenAI target and zero for Anthropic,
// which has no selection.
type Target struct {
	Provider             provider.Kind
	RequestedModel       string
	SelectionFingerprint [32]byte
}

func (t Target) Valid() bool {
	if !provider.ValidModelID(t.RequestedModel) {
		return false
	}
	switch t.Provider {
	case provider.KindOpenAI:
		return t.SelectionFingerprint != [32]byte{}
	case provider.KindAnthropic:
		return t.SelectionFingerprint == [32]byte{}
	default:
		return false
	}
}

// PrepareInput is call-scoped. An empty SessionID selects the stateless
// branch, which performs no store access.
type PrepareInput struct {
	ClientKeyID, SessionID, ParentRequestID string
	Target                                  Target
	Request                                 *http.Request // read-only and valid only during preparation
	Body                                    provider.BodyView
	NativeHeaders                           NativeHeaderView
}

func (p PrepareInput) Valid() bool {
	return p.ClientKeyID != "" && p.ParentRequestID != "" && p.Target.Valid() &&
		p.Request != nil && p.Body != nil && p.NativeHeaders != nil
}

// PreparedRequest owns the dispatch body clone (if any) and the session
// gate/pin. Body is valid until Release; Release is exactly once and zeroes
// owned clones.
type PreparedRequest interface {
	Body() provider.BodyView
	Observer() provider.Observer
	Release() // exactly once; zeroes owned clones and releases gate/pin
}

// CountProjection holds no session pin. Body is valid until Release; Release
// is exactly once and zeroes an owned clone.
type CountProjection interface {
	Body() provider.BodyView
	Release() // exactly once; zeroes owned clone; no session pin remains
}

// Coordinator is the sole gateway entry point for inference preparation and
// count projection. Its absent-session branches use the StatelessProjector
// and never touch the store.
type Coordinator interface {
	PrepareInference(context.Context, PrepareInput) (PreparedRequest, error)
	ProjectForCount(context.Context, PrepareInput) (CountProjection, error)
}

// StatelessProjection is the result of a stateless projection. An unchanged
// projection borrows the outer view with a no-op Release; a changed projection
// owns one bounded clone that Release zeroes. Release is exactly once, and
// neither form may outlive the outer handler body.
type StatelessProjection interface {
	Body() provider.BodyView
	Release()
}

// StatelessProjector consumes a borrowed outer body and the target provider,
// with the frozen legacy policy fixed at construction; it accepts no store,
// coordinator, or session. For an Anthropic target it removes only thinking
// carrying a verified cdxp1 marker and preserves every unverified native
// thinking byte. For a Codex target the body stays byte-identical. Both
// reject an ambiguous legacy block with
// ErrLegacyThinkingProvenanceUnavailable and never apply the epoch heuristic.
type StatelessProjector interface {
	Project(context.Context, provider.BodyView, provider.Kind) (StatelessProjection, error)
}
