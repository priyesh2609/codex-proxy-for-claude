// Package provider holds the leaf contracts shared by the multi-provider
// gateway, both target adapters, and the transition coordinator. Zero values
// are invalid unless a declaration explicitly says otherwise, and every named
// enum or struct has a Valid method used at package boundaries.
//
// The operation result types for native discovery, native model detail, and
// provider token counting live here rather than in internal/gateway: the
// concrete adapters must satisfy the gateway's interfaces without importing
// the gateway, which the frozen import DAG forbids.
package provider

import (
	"context"
	"io"
	"strings"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/credentials"
)

// Error is a closed, value-free contract error. It never carries request,
// credential, or provider content.
type Error string

func (e Error) Error() string { return string(e) }

// ErrNotImplemented is the fixed result of every Task 5 skeleton operation.
const ErrNotImplemented Error = "not_implemented"

// MaxModelIDBytes bounds every model identifier crossing a provider boundary.
const MaxModelIDBytes = 512

// ValidModelID reports whether id is UTF-8 of at most 512 bytes, not blank,
// and without control characters. Rejecting all-whitespace IDs keeps it
// aligned with the persisted length(trim(model)) > 0 checks.
func ValidModelID(id string) bool {
	if strings.TrimSpace(id) == "" || len(id) > MaxModelIDBytes || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

// BodyView is the outer-owned, read-only bounded request body.
//
// Ownership: the view is borrowed and valid only until the protected handler
// returns. No reader, callback, goroutine, or adapter may retain it, and only
// the outer middleware zeroes the original bytes. Clone is the sole way to
// obtain caller-owned mutable bytes; the caller then owns zeroing that clone.
type BodyView interface {
	Len() int
	Reader() io.Reader
	Clone() []byte
}

type Kind string

const (
	KindOpenAI    Kind = "openai"
	KindAnthropic Kind = "anthropic"
)

func (k Kind) Valid() bool { return k == KindOpenAI || k == KindAnthropic }

type AccountRoute string

const (
	RoutePro         AccountRoute = "pro"
	RouteEnterprise  AccountRoute = "enterprise"
	RouteActiveOAuth AccountRoute = "active-oauth"
)

func (r AccountRoute) Valid() bool {
	return r == RoutePro || r == RouteEnterprise || r == RouteActiveOAuth
}

// Binding identifies the provider, route, and models that served a committed
// response.
type Binding struct {
	Provider       Kind
	RequestedModel string
	ActualModel    string
	AccountRoute   AccountRoute
	Subscription   credentials.Subscription // empty only for Anthropic
}

// Valid enforces the persisted provider/route/subscription matrix: OpenAI
// uses a Codex subscription equal to its route, Anthropic uses active-oauth
// with no Codex subscription.
func (b Binding) Valid() bool {
	if !ValidModelID(b.RequestedModel) || !ValidModelID(b.ActualModel) {
		return false
	}
	switch b.Provider {
	case KindOpenAI:
		return (b.AccountRoute == RoutePro || b.AccountRoute == RouteEnterprise) &&
			b.Subscription == credentials.Subscription(b.AccountRoute)
	case KindAnthropic:
		return b.AccountRoute == RouteActiveOAuth && b.Subscription == ""
	default:
		return false
	}
}

type UsageObservation struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
	TTFTMillis                                      *int64
	Status                                          int
	UpstreamRequestID                               string // already grammar-sanitized
}

// MaxUpstreamRequestIDBytes bounds the diagnostics-only upstream request ID.
const MaxUpstreamRequestIDBytes = 128

// ValidUpstreamRequestID accepts an empty ID or 1–128 bytes of [A-Za-z0-9._:-].
func ValidUpstreamRequestID(id string) bool {
	if len(id) > MaxUpstreamRequestIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

func (u UsageObservation) Valid() bool {
	return u.Input >= 0 && u.Output >= 0 && u.CacheRead >= 0 && u.CacheWrite >= 0 && u.Reasoning >= 0 &&
		(u.TTFTMillis == nil || *u.TTFTMillis >= 0) && validStatus(u.Status) &&
		ValidUpstreamRequestID(u.UpstreamRequestID)
}

type FailureClass string

const (
	FailureUpstreamStatus     FailureClass = "upstream_status"
	FailureTransport          FailureClass = "transport"
	FailureTranslation        FailureClass = "translation"
	FailureCanceled           FailureClass = "canceled"
	FailureAcceptanceConflict FailureClass = "acceptance_conflict"
	FailureCommitInvariant    FailureClass = "commit_invariant"
	FailureInternalPanic      FailureClass = "internal_panic"
)

func (f FailureClass) Valid() bool {
	switch f {
	case FailureUpstreamStatus, FailureTransport, FailureTranslation, FailureCanceled,
		FailureAcceptanceConflict, FailureCommitInvariant, FailureInternalPanic:
		return true
	}
	return false
}

type PostCommitOutcome string

const (
	PostComplete        PostCommitOutcome = "complete"
	PostStreamFailure   PostCommitOutcome = "stream_failure"
	PostClientCanceled  PostCommitOutcome = "client_canceled"
	PostDownstreamStall PostCommitOutcome = "downstream_stall"
	PostInternalPanic   PostCommitOutcome = "internal_panic"
)

func (p PostCommitOutcome) Valid() bool {
	switch p {
	case PostComplete, PostStreamFailure, PostClientCanceled, PostDownstreamStall, PostInternalPanic:
		return true
	}
	return false
}

type AcceptanceResult string

const (
	AcceptCommitted   AcceptanceResult = "committed"
	AcceptCanceled    AcceptanceResult = "canceled"
	AcceptConflict    AcceptanceResult = "conflict"
	AcceptWriteFailed AcceptanceResult = "write_failed"
)

func (a AcceptanceResult) Valid() bool {
	switch a {
	case AcceptCommitted, AcceptCanceled, AcceptConflict, AcceptWriteFailed:
		return true
	}
	return false
}

type RejectionResult string

const (
	RejectRecorded RejectionResult = "recorded"
	RejectCanceled RejectionResult = "canceled"
	RejectConflict RejectionResult = "conflict"
)

func (r RejectionResult) Valid() bool {
	return r == RejectRecorded || r == RejectCanceled || r == RejectConflict
}

type PanicTermination string

const (
	PanicRejectedBeforeAccept PanicTermination = "rejected_before_accept"
	PanicFinishedAfterAccept  PanicTermination = "finished_after_accept"
	PanicAlreadyTerminal      PanicTermination = "already_terminal"
)

func (p PanicTermination) Valid() bool {
	return p == PanicRejectedBeforeAccept || p == PanicFinishedAfterAccept || p == PanicAlreadyTerminal
}

type Outcome struct {
	Accepted   bool
	Status     int // zero only when no upstream status existed
	Stream     bool
	Failure    FailureClass      // required only before acceptance
	PostCommit PostCommitOutcome // required only after acceptance
}

// Valid checks the shape of an outcome returned normally by an adapter. The
// gateway separately checks that it pairs with the observer result the
// adapter actually received. Internal-panic terminal states are produced only
// by TerminateInternalPanic, never by a normal return.
func (o Outcome) Valid() bool {
	if o.Accepted {
		return validStatus(o.Status) && o.Failure == "" && o.PostCommit.Valid() && o.PostCommit != PostInternalPanic
	}
	return (o.Status == 0 || validStatus(o.Status)) && o.Failure.Valid() && o.Failure != FailureInternalPanic &&
		o.PostCommit == ""
}

// DownstreamCommit is call-scoped and must not be retained. WriteHeader marks
// the tracked writer committed, then performs exactly one underlying
// WriteHeader; Committed reports that writer's state, including during panic
// unwinding.
type DownstreamCommit struct {
	WriteHeader func()
	Committed   func() bool
}

func (d DownstreamCommit) Valid() bool { return d.WriteHeader != nil && d.Committed != nil }

// Observer is the transition commit observer handed to an inference adapter.
// CommitResponse is called exactly once, synchronously, at the first
// successful downstream commitment; only AcceptCommitted permits further
// writes. Reject is called exactly once only for a failure before
// CommitResponse, and never after it. Adapters never call Finished.
// TerminateInternalPanic is the only recovery API.
type Observer interface {
	CommitResponse(Binding, DownstreamCommit) AcceptanceResult
	Reject(FailureClass) RejectionResult
	Finished(PostCommitOutcome)
	TerminateInternalPanic(responseCommitted bool) PanicTermination
}

// CapacityResult is the closed capacity state of one operation.
// CapacityNotRequired is reported, never returned by a pool: it marks an
// operation that by contract consumes no provider slot, such as the Codex
// local token estimator, which today acquires no limiter lease or RPM budget.
type CapacityResult string

const (
	CapacityAcquired    CapacityResult = "acquired"
	CapacityExhausted   CapacityResult = "exhausted"
	CapacityCanceled    CapacityResult = "canceled"
	CapacityNotRequired CapacityResult = "not_required"
)

func (c CapacityResult) Valid() bool {
	return c == CapacityAcquired || c == CapacityExhausted || c == CapacityCanceled || c == CapacityNotRequired
}

// CapacityToken releases exactly one acquired slot, exactly once.
type CapacityToken interface {
	Release()
}

// CapacityPool hands out capacity slots. It returns only CapacityAcquired,
// CapacityExhausted, or CapacityCanceled; a token is non-nil if and only if
// the result is CapacityAcquired, and the caller installs its release defer
// immediately after acquisition.
type CapacityPool interface {
	Acquire(context.Context) (CapacityToken, CapacityResult)
}

// NativeCatalog is one bounded, owned, validated native model catalogue.
//
// Ownership: Range yields borrowed ID and raw-record spans in ascending raw
// UTF-8 ID order; the spans are valid only until Release. Release is called
// exactly once by the gateway after the merged response buffer is built; it
// zeroes the retained discovery body and then releases the discovery slot
// that produced it.
type NativeCatalog interface {
	Len() int
	Range(yield func(id, record []byte) bool)
	Release()
}

type DiscoveryStatus string

const (
	// DiscoveryNative carries a complete validated native catalogue to merge.
	DiscoveryNative DiscoveryStatus = "native"
	// DiscoveryFallback means the gateway must serve the local-only catalogue:
	// capacity exhaustion, timeout, upstream status, transport failure,
	// non-identity encoding, invalid envelope, or overflow.
	DiscoveryFallback DiscoveryStatus = "fallback"
	// DiscoveryCanceled means the client went away; nothing is written.
	DiscoveryCanceled DiscoveryStatus = "canceled"
)

func (d DiscoveryStatus) Valid() bool {
	return d == DiscoveryNative || d == DiscoveryFallback || d == DiscoveryCanceled
}

// DiscoveryResult never commits a downstream response; the gateway writes
// the locally generated model list. Catalog is non-nil only for
// DiscoveryNative, which also requires an acquired discovery slot.
type DiscoveryResult struct {
	Status   DiscoveryStatus
	Capacity CapacityResult
	Catalog  NativeCatalog
}

func (d DiscoveryResult) Valid() bool {
	if !d.Status.Valid() || !d.Capacity.Valid() {
		return false
	}
	if d.Capacity == CapacityNotRequired {
		return false // discovery always acquires its dedicated slot
	}
	switch d.Status {
	case DiscoveryNative:
		return d.Capacity == CapacityAcquired && d.Catalog != nil
	case DiscoveryFallback:
		return d.Capacity != CapacityCanceled && d.Catalog == nil
	default:
		return d.Catalog == nil
	}
}

// RelayOutcome is the closed terminal state of a native model-detail relay or
// a provider token count.
type RelayOutcome string

const (
	// RelayComplete: the response was committed and written to its end.
	RelayComplete RelayOutcome = "complete"
	// RelayLocalError: the operation wrote a fixed local error before any
	// upstream response was committed (capacity 429, 502, or 504).
	RelayLocalError RelayOutcome = "local_error"
	// RelayStreamFailure: the upstream failed after commitment; the
	// connection is closed without fabricated bytes.
	RelayStreamFailure RelayOutcome = "stream_failure"
	// RelayClientCanceled: the client went away; no further bytes are written.
	RelayClientCanceled RelayOutcome = "client_canceled"
	// RelayDownstreamStall: the downstream write deadline expired.
	RelayDownstreamStall RelayOutcome = "downstream_stall"
)

func (r RelayOutcome) Valid() bool {
	switch r {
	case RelayComplete, RelayLocalError, RelayStreamFailure, RelayClientCanceled, RelayDownstreamStall:
		return true
	}
	return false
}

// RelayResult reports a detail or count call. Response-commit ownership: the
// operation owns the ResponseWriter for the whole call and writes every
// response, including local errors; the gateway writes nothing afterwards.
// Status is the committed downstream status, or zero when nothing was
// committed. Capacity is acquired and released inside the call, before it
// returns; a slot-free operation reports CapacityNotRequired.
//
// Diagnostics (transport outcome, upstream request ID, safe error fields) are
// not carried here: as with the spec-frozen inference Outcome, they flow
// through the request-scoped diagnostic recorder the composition root
// injects, so every operation reports them the same way.
type RelayResult struct {
	Outcome  RelayOutcome
	Capacity CapacityResult
	Status   int
}

func (r RelayResult) Valid() bool {
	if !r.Outcome.Valid() || !r.Capacity.Valid() {
		return false
	}
	switch r.Outcome {
	case RelayComplete, RelayStreamFailure, RelayDownstreamStall:
		return (r.Capacity == CapacityAcquired || r.Capacity == CapacityNotRequired) && validStatus(r.Status)
	case RelayLocalError:
		return r.Capacity != CapacityCanceled && r.Status >= 400 && r.Status <= 599
	default: // RelayClientCanceled
		return r.Status == 0 || validStatus(r.Status)
	}
}

func validStatus(status int) bool { return status >= 100 && status <= 599 }
