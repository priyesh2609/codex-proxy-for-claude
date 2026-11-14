package transition

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

// Fixed coordinator rejections.
const (
	// ErrCoordinatorConfig rejects an incomplete or out-of-bounds configuration.
	ErrCoordinatorConfig provider.Error = "transition_coordinator_config_invalid"
	// ErrPrepareInput rejects an invalid PrepareInput.
	ErrPrepareInput provider.Error = "transition_prepare_input_invalid"
	// ErrCoordinatorClosed rejects preparation after shutdown began.
	ErrCoordinatorClosed provider.Error = "transition_coordinator_closed"
	// ErrCoordinatorBusy reports that Close gave up waiting for in-flight
	// requests; nothing was purged.
	ErrCoordinatorBusy provider.Error = "transition_coordinator_busy"
)

// agentHeader is the Claude Code subagent discriminator. Claude Code
// subagents send the parent's session ID plus this header. A valid value
// (exactly one, 8 to 64 lowercase hex characters, as observed in Phase 0)
// is part of the session key, so each subagent keeps its own binding,
// handoffs, and gate and never shares the parent's state (spec amendment
// S115). A present but invalid, empty, or repeated value takes the
// absent-session stateless branch and is reported as a disabled handoff, so
// a changed client format degrades visibly instead of failing requests.
const agentHeader = "X-Claude-Code-Agent-Id"

// Summary generator error values, matched by value because transition may
// not import anthropictransport or surface (import DAG). Both generators
// declare these identical provider.Error strings; any other error from a
// generator is classified as a provider failure.
const (
	summaryErrCapacity provider.Error = "summary_capacity_exhausted" // source provider capacity exhausted
	summaryErrOutput   provider.Error = "summary_output_invalid"     // envelope/content bound or shape violation
	summaryErrInput    provider.Error = "summary_input_invalid"      // generator input cannot form a request
	summaryErrRequest  provider.Error = "summary_request_too_large"  // summary request exceeds its bound
)

// summaryRequestErrors are the errors that mean the summary request could
// not be built from the incoming conversation, so the source provider was
// never called: the generators' input and size rejections, and every
// projector and scanner error (ValidateSummary returns only
// ErrSummarySchema, so a scanner error here always comes from reading the
// conversation).
var summaryRequestErrors = [...]error{
	summaryErrInput, summaryErrRequest, ErrSourceSummaryInput, ErrLegacyThinkingProvenanceUnavailable,
	ErrBuilderOverflow, ErrRequestBodyInvalid, ErrScanSyntax, ErrScanDepth, ErrScanObjectMembers,
	ErrScanTotalMembers, ErrScanDuplicateKey, ErrScanUTF8, ErrScanControl, ErrScanOffset, ErrScanRead,
}

// classifySummaryError maps a generator error to the closed §13 failure
// class. "provider" is left for a call the source provider actually failed
// (transport, upstream status, or an unrecognized error). Live (F-201/F-104)
// every Claude Code boundary reported "provider" although the projector had
// rejected the conversation before any provider call; that is now
// invalid_request.
func classifySummaryError(err error, timedOut bool) HandoffFailure {
	switch {
	case timedOut || errors.Is(err, context.DeadlineExceeded):
		return HandoffFailureTimeout
	case errors.Is(err, summaryErrCapacity):
		return HandoffFailureCapacity
	case errors.Is(err, summaryErrOutput), errors.Is(err, ErrSummarySchema):
		return HandoffFailureInvalidOutput
	}
	for _, request := range summaryRequestErrors {
		if errors.Is(err, request) {
			return HandoffFailureInvalidRequest
		}
	}
	return HandoffFailureProvider
}

// transitionDomain separates the memory-only transition key.
const transitionDomain = "\x1dcodex-proxy/transition/v1\x00"

// Limits are the coordinator's memory and time bounds (spec §10.6).
type Limits struct {
	MaxEntries int           // session entries
	MaxBytes   int64         // bridge plus candidate storage
	TTL        time.Duration // sliding idle TTL
	MaxWaiters int           // queued gate waiters per session, excluding the holder

	// MaxRequestBytes is settings.max_request_body plus
	// handoff.max_mutation_overhead_bytes: the bound of every dispatch,
	// count, and summary request clone.
	MaxRequestBytes         int
	MaxSummaryResponseBytes int
	MaxSummaryContentBytes  int
	SummaryTimeout          time.Duration
}

// DefaultLimits returns the frozen defaults.
func DefaultLimits() Limits {
	return Limits{
		MaxEntries: 1024, MaxBytes: 32 << 20, TTL: 24 * time.Hour, MaxWaiters: 4,
		MaxRequestBytes: 10<<20 + 256<<10, MaxSummaryResponseBytes: 256 << 10, MaxSummaryContentBytes: 64 << 10,
		SummaryTimeout: 60 * time.Second,
	}
}

func (l Limits) valid() bool {
	return l.MaxEntries > 0 && l.MaxBytes > 0 && l.TTL > 0 && l.MaxWaiters >= 0 &&
		l.MaxRequestBytes > 0 && l.MaxRequestBytes <= maxSummaryRequestBytes &&
		l.MaxSummaryResponseBytes > 0 && l.MaxSummaryResponseBytes <= maxSummaryResponseBytes &&
		l.MaxSummaryContentBytes > 0 && l.MaxSummaryContentBytes <= maxSummaryContentBytes &&
		l.MaxSummaryContentBytes < l.MaxSummaryResponseBytes && l.SummaryTimeout > 0
}

// Direction is the closed transition-direction diagnostic enum.
type Direction string

const (
	DirectionNone              Direction = "none"
	DirectionAnthropicToOpenAI Direction = "anthropic_to_openai"
	DirectionOpenAIToAnthropic Direction = "openai_to_anthropic"
)

func (d Direction) Valid() bool {
	return d == DirectionNone || d == DirectionAnthropicToOpenAI || d == DirectionOpenAIToAnthropic
}

// HandoffOutcome is the closed handoff-outcome diagnostic enum.
type HandoffOutcome string

const (
	HandoffNotNeeded  HandoffOutcome = "not_needed"
	HandoffGenerated  HandoffOutcome = "generated"
	HandoffReused     HandoffOutcome = "reused"
	HandoffDisabled   HandoffOutcome = "disabled"
	HandoffFailedOpen HandoffOutcome = "failed_open"
)

func (o HandoffOutcome) Valid() bool {
	switch o {
	case HandoffNotNeeded, HandoffGenerated, HandoffReused, HandoffDisabled, HandoffFailedOpen:
		return true
	}
	return false
}

// HandoffFailure is the closed handoff failure-class diagnostic enum.
type HandoffFailure string

const (
	HandoffFailureNone              HandoffFailure = "none"
	HandoffFailureTimeout           HandoffFailure = "timeout"
	HandoffFailureCapacity          HandoffFailure = "capacity"
	HandoffFailureInvalidOutput     HandoffFailure = "invalid_output"
	HandoffFailureInvalidRequest    HandoffFailure = "invalid_request"
	HandoffFailureCredentialMissing HandoffFailure = "credential_missing"
	HandoffFailureProvider          HandoffFailure = "provider"
	HandoffFailureAnchorMissing     HandoffFailure = "anchor_missing"
	HandoffFailureAnchorMismatch    HandoffFailure = "anchor_mismatch"
	HandoffFailureEvicted           HandoffFailure = "evicted"
	HandoffFailureCanceled          HandoffFailure = "canceled"
)

func (f HandoffFailure) Valid() bool {
	switch f {
	case HandoffFailureNone, HandoffFailureTimeout, HandoffFailureCapacity, HandoffFailureInvalidOutput,
		HandoffFailureInvalidRequest, HandoffFailureCredentialMissing, HandoffFailureProvider, HandoffFailureAnchorMissing,
		HandoffFailureAnchorMismatch, HandoffFailureEvicted, HandoffFailureCanceled:
		return true
	}
	return false
}

// HandoffReport is the value-free per-inference handoff diagnostic.
type HandoffReport struct {
	Direction Direction
	Outcome   HandoffOutcome
	Failure   HandoffFailure
}

// TerminalEvent is exactly one terminal observer event per inference: a
// pre-acceptance Failure or a post-acceptance PostCommit outcome.
type TerminalEvent struct {
	Failure    provider.FailureClass
	PostCommit provider.PostCommitOutcome
}

// SummaryUsage is one source-attributed handoff usage row: the committed
// source binding that generated the summary and the parent request ID.
type SummaryUsage struct {
	Source          provider.Binding
	ParentRequestID string
	Usage           provider.UsageObservation
}

// CoordinatorConfig wires the coordinator. Every field except OnHandoff,
// OnTerminal, and Now is required.
type CoordinatorConfig struct {
	Stateless StatelessProjector
	Policy    Policy
	MarkerKey []byte     // persistent signature key (copied)
	AnchorKey *AnchorKey // process-ephemeral anchor/transition HMAC key
	// Summaries holds exactly one generator per source provider.
	Summaries map[provider.Kind]SummaryGenerator
	// Handoff is the global handoff-generation semaphore, acquired before
	// the source provider's capacity (which the generator acquires).
	Handoff provider.CapacityPool
	// RecordSummaryUsage receives every valid summary usage observation,
	// including one returned alongside invalid content or an error.
	RecordSummaryUsage func(context.Context, SummaryUsage)
	OnHandoff          func(context.Context, HandoffReport)
	OnTerminal         func(context.Context, TerminalEvent)
	Now                func() time.Time
	Limits             Limits
	// HandoffDisabled is the emergency degraded mode (handoff.enabled:
	// false): bindings are still tracked and a provider boundary still
	// strips foreign thinking, but no summary is generated, stored, or
	// injected; every boundary reports the disabled outcome.
	HandoffDisabled bool
}

// SessionCoordinator is the bounded transition coordinator: the sole owner
// of session state, the per-session inference gate, and the commitment
// state machine. The prepared observer it returns is the only component
// that atomically commits transition state.
type SessionCoordinator struct {
	stateless StatelessProjector
	policy    Policy
	markerKey []byte
	anchorKey *AnchorKey
	summaries map[provider.Kind]SummaryGenerator
	handoff   provider.CapacityPool
	usage     func(context.Context, SummaryUsage)
	onHandoff func(context.Context, HandoffReport)
	onTerm    func(context.Context, TerminalEvent)
	now       func() time.Time
	limits    Limits
	store     *store
	disabled  bool

	agentStateless atomic.Uint64 // session requests served stateless because of an invalid agent header

	life      lifetime
	closeOnce sync.Once
	closeErr  error

	hook func(stage string) // tests only: runs after each acquisition boundary
}

// lifetime counts in-flight preparations (from entry until the prepared
// request or count projection is released) so Close can purge session state
// and zero keys only once nothing can touch them.
type lifetime struct {
	mu     sync.Mutex
	closed bool
	active int
	idle   chan struct{}
}

func (l *lifetime) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.active++
	return true
}

func (l *lifetime) exit() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if l.closed && l.active == 0 && l.idle != nil {
		close(l.idle)
		l.idle = nil
	}
}

func (l *lifetime) close() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	done := make(chan struct{})
	if l.active == 0 {
		close(done)
	} else {
		l.idle = done
	}
	return done
}

// Close stops the coordinator during shutdown, after intake stopped and
// active requests were canceled. New preparations fail with
// ErrCoordinatorClosed. Once every in-flight prepared request and count
// projection has been released it evicts every session (zeroing bridges and
// candidates) and zeroes the marker and anchor keys. If ctx ends first it
// returns ErrCoordinatorBusy and purges nothing, so a straggler never sees
// zeroed keys. Later calls return the first result.
func (c *SessionCoordinator) Close(ctx context.Context) error {
	if c == nil || c.store == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		idle := c.life.close()
		if ctx == nil {
			ctx = context.Background()
		}
		select {
		case <-idle:
		case <-ctx.Done():
			c.closeErr = ErrCoordinatorBusy
			return
		}
		c.store.mu.Lock()
		for _, e := range c.store.entries {
			if e.refs == 0 {
				c.store.evictLocked(e)
			}
		}
		c.store.mu.Unlock()
		clear(c.markerKey)
		c.anchorKey.Zero()
	})
	return c.closeErr
}

// reportHandoff delivers the value-free handoff diagnostic. A sink panic is
// contained: diagnostics never change the wire result or strand state.
func (c *SessionCoordinator) reportHandoff(ctx context.Context, report HandoffReport) {
	if c.onHandoff == nil {
		return
	}
	defer func() { _ = recover() }()
	c.onHandoff(context.WithoutCancel(ctx), report)
}

// recordUsage delivers one source-attributed summary usage observation. A
// recorder panic is contained like a failed optional write.
func (c *SessionCoordinator) recordUsage(ctx context.Context, usage SummaryUsage) {
	defer func() { _ = recover() }()
	c.usage(context.WithoutCancel(ctx), usage)
}

func NewSessionCoordinator(cfg CoordinatorConfig) (*SessionCoordinator, error) {
	if cfg.Stateless == nil || !cfg.Policy.Valid() || len(cfg.MarkerKey) < 32 || !cfg.AnchorKey.Valid() ||
		cfg.Summaries[provider.KindAnthropic] == nil || cfg.Summaries[provider.KindOpenAI] == nil ||
		cfg.Handoff == nil || cfg.RecordSummaryUsage == nil || !cfg.Limits.valid() {
		return nil, ErrCoordinatorConfig
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	c := &SessionCoordinator{
		stateless: cfg.Stateless, policy: cfg.Policy, markerKey: append([]byte(nil), cfg.MarkerKey...),
		anchorKey: cfg.AnchorKey, handoff: cfg.Handoff, usage: cfg.RecordSummaryUsage,
		onHandoff: cfg.OnHandoff, onTerm: cfg.OnTerminal, now: now, limits: cfg.Limits, disabled: cfg.HandoffDisabled,
		summaries: map[provider.Kind]SummaryGenerator{
			provider.KindAnthropic: cfg.Summaries[provider.KindAnthropic],
			provider.KindOpenAI:    cfg.Summaries[provider.KindOpenAI],
		},
	}
	c.store = newStore(storeLimits{maxEntries: cfg.Limits.MaxEntries, maxBytes: cfg.Limits.MaxBytes,
		ttl: cfg.Limits.TTL, maxWaiters: cfg.Limits.MaxWaiters}, now)
	return c, nil
}

// AgentStatelessRequests is the value-free count of session-bearing
// inference and count requests served on the stateless branch because their
// X-Claude-Code-Agent-Id was present but invalid, empty, or repeated. A
// client that changes the agent ID format would silently lose subagent
// handoff; this makes it visible.
func (c *SessionCoordinator) AgentStatelessRequests() uint64 { return c.agentStateless.Load() }

// IsRequestInvalid reports whether err is a request-shape or fixed
// protocol-limit rejection (a local 400), as opposed to an internal failure.
func IsRequestInvalid(err error) bool {
	for _, e := range []provider.Error{ErrScanSyntax, ErrScanDepth, ErrScanObjectMembers, ErrScanTotalMembers,
		ErrScanDuplicateKey, ErrScanUTF8, ErrScanControl, ErrScanOffset, ErrRequestBodyInvalid} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// InvalidAgentHeader reports whether X-Claude-Code-Agent-Id is present but
// not exactly one 8-64 lowercase hex value: the request is served on the
// stateless branch and reported as a disabled handoff (S115).
func InvalidAgentHeader(h http.Header) bool {
	_, present, ok := agentID(h)
	return present && !ok
}

// agentID returns the validated agent ID and whether the header was present
// at all. present && !ok means the stateless disabled fallback.
func agentID(h http.Header) (id string, present, ok bool) {
	var values []string
	for name, v := range h {
		if strings.EqualFold(name, agentHeader) {
			present = true
			values = append(values, v...)
		}
	}
	if len(values) != 1 || len(values[0]) < 8 || len(values[0]) > 64 {
		return "", present, !present
	}
	for i := 0; i < len(values[0]); i++ {
		if c := values[0][i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", true, false
		}
	}
	return values[0], true, true
}

func (c *SessionCoordinator) at(stage string) {
	if c.hook != nil {
		c.hook(stage)
	}
}

func (c *SessionCoordinator) emitTerminal(ctx context.Context, ev TerminalEvent) {
	if c.onTerm != nil {
		defer func() { _ = recover() }()
		c.onTerm(context.WithoutCancel(ctx), ev)
	}
}

// canceled emits the single pre-acceptance cancellation event for a request
// that ends inside preparation, and returns the context error.
func (c *SessionCoordinator) canceled(ctx context.Context) error {
	c.emitTerminal(ctx, TerminalEvent{Failure: provider.FailureCanceled})
	return ctx.Err()
}

// fail maps a preparation error: a canceled request emits its one
// cancellation event; everything else is returned unchanged.
func (c *SessionCoordinator) fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return c.canceled(ctx)
	}
	return err
}

func (c *SessionCoordinator) legacy(in PrepareInput) LegacyDecision {
	if in.Target.Provider != provider.KindAnthropic {
		return LegacyDecisionRejectAmbiguous
	}
	return c.policy.DecideLegacyThinking(c.now(), true, LegacyBuild(in.Request.Header), in.Target.RequestedModel)
}

// builderCap sizes one dispatch/count clone: the body plus the largest
// escaped bridge and its wrapper, never above MaxRequestBytes (where a
// bridge that does not fit becomes explicit none).
func (c *SessionCoordinator) builderCap(n int) int {
	extra := 2*c.limits.MaxSummaryContentBytes + len(targetBridgePrologue) + len(targetBridgeEpilogue) + 4096
	return max(min(n+extra, c.limits.MaxRequestBytes), n, 1)
}

func direction(from, to provider.Kind) Direction {
	if from == provider.KindAnthropic && to == provider.KindOpenAI {
		return DirectionAnthropicToOpenAI
	}
	return DirectionOpenAIToAnthropic
}

// ---- inference ----

func (c *SessionCoordinator) PrepareInference(ctx context.Context, in PrepareInput) (PreparedRequest, error) {
	if c == nil || c.store == nil {
		return nil, ErrCoordinatorConfig
	}
	if !c.life.enter() {
		return nil, ErrCoordinatorClosed
	}
	transferred := false
	defer func() {
		if !transferred {
			c.life.exit()
		}
	}()
	p, err := c.prepareInference(ctx, in)
	if err != nil || p == nil {
		return p, err
	}
	if pr, ok := p.(*preparedRequest); ok {
		inner := pr.release
		pr.release = func() {
			defer c.life.exit()
			inner()
		}
		transferred = true
	}
	return p, nil
}

func (c *SessionCoordinator) prepareInference(ctx context.Context, in PrepareInput) (PreparedRequest, error) {
	if !in.Valid() {
		return nil, ErrPrepareInput
	}
	if in.SessionID == "" {
		return c.prepareStateless(ctx, in, false)
	}
	agent, present, ok := agentID(in.Request.Header)
	if present && !ok {
		c.agentStateless.Add(1)
		return c.prepareStateless(ctx, in, true)
	}
	return c.prepareSession(ctx, in, agent)
}

// prepareStateless bypasses the store entirely: one StatelessProjector call
// wrapped in the same observer and release contracts, with no state.
//
// agent marks a session request taken stateless because its
// X-Claude-Code-Agent-Id is invalid; it alone reports the handoff as disabled so the
// fallback is observable. A plain absent-session request reports nothing.
func (c *SessionCoordinator) prepareStateless(ctx context.Context, in PrepareInput, agent bool) (PreparedRequest, error) {
	proj, err := c.stateless.Project(ctx, in.Body, in.Target.Provider)
	if err != nil {
		return nil, c.fail(ctx, err)
	}
	if proj == nil {
		return nil, ErrStatelessInput
	}
	ok := false
	defer func() {
		if !ok {
			proj.Release()
		}
	}()
	// The diagnostic is delivered before the observer exists, so nothing
	// the observer owns can be stranded by it.
	if agent {
		c.reportHandoff(ctx, HandoffReport{Direction: DirectionNone, Outcome: HandoffDisabled, Failure: HandoffFailureNone})
	}
	o := newObserver(c, ctx, nil, in.Target, 0, false, nil)
	p := &preparedRequest{body: proj.Body(), observer: o, release: func() {
		o.release()
		proj.Release()
	}}
	ok = true
	return p, nil
}

// prepareSession runs the stateful branch. By design, a failure before the
// observer exists (session busy/capacity 429, builder/scan error, 409, or a
// panic in Generate or any other injected call) emits no terminal event:
// no observer was ever handed out, the gateway writes the local error or
// unwinds to outer recovery, and nothing was committed. The one exception
// is cancellation, which emits its single FailureCanceled (spec §10.5.7).
func (c *SessionCoordinator) prepareSession(ctx context.Context, in PrepareInput, agent string) (PreparedRequest, error) {
	key := sessionKey{clientKey: in.ClientKeyID, session: in.SessionID, agent: agent}
	e, err := c.store.acquire(ctx, key)
	if err != nil {
		return nil, c.fail(ctx, err)
	}
	ok := false
	defer func() {
		if !ok {
			c.store.releaseGate(e)
			c.store.unpin(e, true)
		}
	}()
	c.at("gate")

	// The gate holder is the only writer of e.st until Release; the copy
	// keeps stable pointers to the bridge and pending transition.
	e.mu.Lock()
	st := e.st
	e.mu.Unlock()
	boundary := st.bound && st.binding.Provider != in.Target.Provider

	b, err := NewBuilder(c.builderCap(in.Body.Len()))
	if err != nil {
		return nil, err
	}
	keepBuilder := false
	defer func() {
		if !keepBuilder {
			b.Release()
		}
	}()
	c.at("builder")
	s := new(Scratch)
	defer s.Zero()

	report := HandoffReport{Direction: DirectionNone, Outcome: HandoffNotNeeded, Failure: HandoffFailureNone}
	var bridge *bridgeBuf
	var pend *pendingTransition
	if boundary {
		tkey, err := c.transitionKey(key, st, in)
		if err != nil {
			return nil, c.fail(ctx, err)
		}
		if p := st.pending; p != nil && p.candidate != nil && p.generation == st.generation && p.key == tkey {
			pend = p
			report = HandoffReport{Direction: direction(st.binding.Provider, in.Target.Provider), Outcome: HandoffReused, Failure: HandoffFailureNone}
		} else {
			c.invalidatePending(e)
			if pend, report, err = c.generate(ctx, e, st, in, tkey, b, s); err != nil {
				return nil, err
			}
		}
		bridge = pend.candidate
	} else {
		bridge = st.bridge
	}

	tin := TargetInput{Target: in.Target.Provider, Conversation: in.Body, MarkerKey: c.markerKey,
		Boundary: boundary, Legacy: c.legacy(in), AnchorKey: c.anchorKey}
	if bridge != nil {
		tin.Bridge, tin.Anchor = bridge.doc, bridge.anchor
	}
	res, err := ProjectTarget(ctx, tin, s, b)
	if err != nil {
		return nil, c.fail(ctx, err)
	}
	c.at("project")
	switch {
	case boundary && bridge != nil && res.Bridge != BridgeOutcomeInjected:
		// The candidate did not fit the bounded clone (or, defensively, was
		// not injected): it becomes explicit none, never installed unseen.
		c.dropCandidate(e, pend)
		report.Outcome, report.Failure = HandoffFailedOpen, HandoffFailureCapacity
	case !boundary && res.Bridge == BridgeOutcomeSuspended:
		report.Failure = HandoffFailureAnchorMismatch
	case !boundary && res.Bridge == BridgeOutcomeIneligible:
		report.Failure = HandoffFailureAnchorMissing
	}

	// The final report is delivered before the observer and the owned
	// clone exist: a failing sink can strand neither.
	c.reportHandoff(ctx, report)
	p := &preparedRequest{body: in.Body}
	var owned *ownedBody
	if res.Changed {
		owned = &ownedBody{buf: b.Bytes()}
		p.body = owned
		keepBuilder = true
	}
	o := newObserver(c, ctx, e, in.Target, st.generation, boundary, pend)
	p.observer = o
	p.release = func() {
		o.release() // stale callbacks can no longer install state
		if owned != nil {
			owned.release()
			b.Release()
		}
		c.store.releaseGate(e)
		c.store.unpin(e, true)
	}
	ok = true
	return p, nil
}

// transitionKey is the domain-separated HMAC over the session key, the
// committed generation and binding, the normalized target descriptor and
// fingerprint, and the exact pre-injection request bytes.
func (c *SessionCoordinator) transitionKey(key sessionKey, st sessionState, in PrepareInput) ([32]byte, error) {
	h := hmac.New(sha256.New, c.anchorKey.key[:])
	h.Write([]byte(transitionDomain))
	field := func(h hash.Hash, v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	field(h, key.clientKey)
	field(h, key.session)
	field(h, key.agent)
	var g [8]byte
	binary.BigEndian.PutUint64(g[:], st.generation)
	h.Write(g[:])
	b := st.binding
	for _, v := range []string{string(b.Provider), b.RequestedModel, b.ActualModel, string(b.AccountRoute), string(b.Subscription),
		string(in.Target.Provider), in.Target.RequestedModel} {
		field(h, v)
	}
	h.Write(in.Target.SelectionFingerprint[:])
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(in.Body.Len()))
	h.Write(n[:])
	if _, err := io.Copy(h, in.Body.Reader()); err != nil {
		return [32]byte{}, ErrScanRead
	}
	var out [32]byte
	h.Sum(out[:0])
	return out, nil
}

// invalidatePending zeroes and releases a pending transition that the
// current request cannot reuse.
func (c *SessionCoordinator) invalidatePending(e *entry) {
	e.mu.Lock()
	p := e.st.pending
	e.st.pending = nil
	e.mu.Unlock()
	if p != nil && p.candidate != nil {
		p.candidate.zero()
		c.store.release(p.candidate.reserved)
		p.candidate = nil
	}
}

// dropCandidate turns a pending candidate into explicit none.
func (c *SessionCoordinator) dropCandidate(e *entry, p *pendingTransition) {
	e.mu.Lock()
	cand := p.candidate
	p.candidate = nil
	e.mu.Unlock()
	if cand != nil {
		cand.zero()
		c.store.release(cand.reserved)
	}
}

// generate produces the pending transition for a provider switch. Every
// handoff failure fails open to an explicit-none pending; only cancellation
// and request-shape errors return an error. Order: handoff semaphore, then
// (inside Generate) the previous provider's capacity; both are released
// before this returns, so target capacity is only ever acquired afterwards.
func (c *SessionCoordinator) generate(ctx context.Context, e *entry, st sessionState, in PrepareInput,
	tkey [32]byte, b *Builder, s *Scratch) (*pendingTransition, HandoffReport, error) {
	report := HandoffReport{Direction: direction(st.binding.Provider, in.Target.Provider), Outcome: HandoffFailedOpen}
	install := func(cand *bridgeBuf) *pendingTransition {
		p := &pendingTransition{key: tkey, generation: st.generation, candidate: cand}
		e.mu.Lock()
		e.st.pending = p
		e.mu.Unlock()
		c.at("pending")
		return p
	}
	if c.disabled {
		// Degraded mode: an explicit none, so the target projection still
		// strips foreign thinking at the boundary but injects nothing.
		report.Outcome, report.Failure = HandoffDisabled, HandoffFailureNone
		return install(nil), report, nil
	}
	anchor, err := BoundaryAnchor(ctx, in.Body, c.anchorKey, s, b)
	if err != nil {
		return nil, report, c.fail(ctx, err)
	}
	if !anchor.Valid() {
		// No eligible latest user message: no summary, explicit none.
		report.Failure = HandoffFailureAnchorMissing
		return install(nil), report, nil
	}
	var prior []byte
	if st.bridge != nil {
		cur, err := ComputeAnchor(ctx, in.Body, st.bridge.anchor.Ordinal(), c.anchorKey, s, b)
		if err != nil {
			return nil, report, c.fail(ctx, err)
		}
		if cur.Equal(st.bridge.anchor) {
			prior = st.bridge.doc // only an active (anchor-matching) bridge
		}
	}

	token, capacity := c.handoff.Acquire(ctx)
	switch {
	case capacity == provider.CapacityAcquired && token != nil:
	case capacity == provider.CapacityCanceled || ctx.Err() != nil:
		return nil, report, c.canceled(ctx)
	default:
		report.Failure = HandoffFailureCapacity
		return install(nil), report, nil
	}
	held := true
	releaseToken := func() {
		if held {
			held = false
			token.Release()
		}
	}
	defer releaseToken()
	c.at("handoff")

	sin := SummaryInput{Source: st.binding, ParentRequestID: in.ParentRequestID, Conversation: in.Body, PriorBridge: prior,
		MaxRequestBytes: c.limits.MaxRequestBytes, MaxResponseBytes: c.limits.MaxSummaryResponseBytes,
		MaxContentBytes: c.limits.MaxSummaryContentBytes}
	if st.binding.Provider == provider.KindAnthropic {
		sin.NativeHeaders = in.NativeHeaders
	}
	sctx, cancel := context.WithTimeout(ctx, c.limits.SummaryTimeout)
	var result SummaryResult
	var gerr error
	func() {
		defer cancel()
		result, gerr = c.summaries[st.binding.Provider].Generate(sctx, sin)
	}()
	timedOut := ctx.Err() == nil && errors.Is(sctx.Err(), context.DeadlineExceeded)
	owned := result.Body
	transferred := false
	defer func() {
		if !transferred {
			clear(owned)
		}
	}()
	releaseToken()
	c.at("summary")
	if u := result.Usage; u != nil && u.Valid() {
		c.recordUsage(ctx, SummaryUsage{Source: st.binding, ParentRequestID: in.ParentRequestID, Usage: *u})
	}
	if ctx.Err() != nil {
		return nil, report, c.canceled(ctx)
	}
	switch {
	case gerr != nil:
		report.Failure = classifySummaryError(gerr, timedOut)
		return install(nil), report, nil
	case len(owned) == 0 || len(owned) > c.limits.MaxSummaryContentBytes:
		report.Failure = HandoffFailureInvalidOutput
		return install(nil), report, nil
	}
	doc, verr := ValidateSummary(owned, s)
	if verr != nil {
		report.Failure = HandoffFailureInvalidOutput
		return install(nil), report, nil
	}
	// Generators return a buffer with a fixed content-bound capacity (64 KiB)
	// however short the summary, so retaining it would hold far more than
	// the reservation charges. Copy the validated document into an exactly
	// sized buffer and zero the original now, so reserved == retained.
	reservedKept := false
	exact := make([]byte, len(doc))
	copy(exact, doc)
	clear(owned[:cap(owned)])
	owned = nil
	cand := &bridgeBuf{buf: exact, doc: exact, anchor: anchor, reserved: int64(cap(exact))}
	transferred = true // owned is already zeroed; exact is owned below
	defer func() {
		if cand.buf != nil && !reservedKept {
			cand.zero()
		}
	}()
	if !c.store.reserve(cand.reserved, e) {
		// Referenced bridges occupy the bound: the candidate is zeroed.
		report.Failure = HandoffFailureEvicted
		return install(nil), report, nil
	}
	reserved := true
	defer func() {
		if reserved {
			c.store.release(cand.reserved)
		}
	}()
	c.at("reserve")
	reserved, reservedKept = false, true // ownership moves to the pending transition
	p := install(cand)
	report.Outcome, report.Failure = HandoffGenerated, HandoffFailureNone
	return p, report, nil
}

// preparedRequest is the PreparedRequest for both branches.
type preparedRequest struct {
	body     provider.BodyView
	observer *observer
	release  func()
	once     sync.Once
}

func (p *preparedRequest) Body() provider.BodyView     { return p.body }
func (p *preparedRequest) Observer() provider.Observer { return p.observer }

// Release is exactly once: later calls are no-ops.
func (p *preparedRequest) Release() { p.once.Do(p.release) }

// ---- count projection ----

// ProjectForCount builds one independent bounded body clone from a pinned,
// cloned state snapshot and releases the pin before returning. It never
// generates a summary and never changes binding, generation, pending state,
// bridge, suspension, TTL, or LRU order.
func (c *SessionCoordinator) ProjectForCount(ctx context.Context, in PrepareInput) (CountProjection, error) {
	if c == nil || c.store == nil {
		return nil, ErrCoordinatorConfig
	}
	if !c.life.enter() {
		return nil, ErrCoordinatorClosed
	}
	transferred := false
	defer func() {
		if !transferred {
			c.life.exit()
		}
	}()
	p, err := c.projectForCount(ctx, in)
	if err != nil || p == nil {
		return p, err
	}
	if cp, ok := p.(*countProjection); ok {
		cp.exit = c.life.exit
		transferred = true
	}
	return p, nil
}

func (c *SessionCoordinator) projectForCount(ctx context.Context, in PrepareInput) (CountProjection, error) {
	if !in.Valid() {
		return nil, ErrPrepareInput
	}
	agentKey, present, valid := agentID(in.Request.Header)
	invalidAgent := in.SessionID != "" && present && !valid
	if invalidAgent {
		c.agentStateless.Add(1)
	}
	if in.SessionID == "" || invalidAgent {
		proj, err := c.stateless.Project(ctx, in.Body, in.Target.Provider)
		if err != nil {
			return nil, err
		}
		if proj == nil {
			return nil, ErrStatelessInput
		}
		return &countProjection{body: proj.Body(), stateless: proj}, nil
	}
	var (
		bound   bool
		binding provider.Binding
		bridge  []byte
		anchor  Anchor
	)
	defer func() { clear(bridge) }()
	e := c.store.pinExisting(sessionKey{clientKey: in.ClientKeyID, session: in.SessionID, agent: agentKey})
	pinned := e != nil
	unpin := func() {
		if pinned {
			pinned = false
			c.store.unpin(e, false)
		}
	}
	defer unpin()
	if e != nil {
		c.at("count-pin")
		e.mu.Lock()
		bound, binding = e.st.bound, e.st.binding
		if br := e.st.bridge; br != nil {
			bridge, anchor = append([]byte(nil), br.doc...), br.anchor
		}
		e.mu.Unlock()
	}
	boundary := bound && binding.Provider != in.Target.Provider

	b, err := NewBuilder(c.builderCap(in.Body.Len()))
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			b.Release()
		}
	}()
	c.at("count-builder")
	s := new(Scratch)
	defer s.Zero()
	tin := TargetInput{Target: in.Target.Provider, Conversation: in.Body, MarkerKey: c.markerKey,
		Boundary: boundary, Legacy: c.legacy(in), AnchorKey: c.anchorKey}
	if !boundary && bridge != nil {
		// Only the committed active bridge; a provider change excludes the
		// not-yet-generated candidate.
		tin.Bridge, tin.Anchor = bridge, anchor
	}
	res, err := ProjectTarget(ctx, tin, s, b)
	unpin() // released before any upstream count call
	if err != nil {
		return nil, err
	}
	if !res.Changed {
		return &countProjection{body: in.Body}, nil
	}
	keep = true
	return &countProjection{body: &ownedBody{buf: b.Bytes()}, builder: b}, nil
}

// countProjection holds no session pin. It borrows the outer body, owns one
// bounded clone (builder), or wraps a stateless projection.
type countProjection struct {
	body      provider.BodyView
	builder   *Builder
	stateless StatelessProjection
	released  bool
	exit      func() // coordinator lifetime release, after everything else
}

func (p *countProjection) Body() provider.BodyView { return p.body }

// Release is exactly once; the gateway calls it from one goroutine.
func (p *countProjection) Release() {
	if p.released {
		return
	}
	p.released = true
	if owned, ok := p.body.(*ownedBody); ok && p.builder != nil {
		owned.release()
		p.builder.Release()
	}
	if p.exit != nil {
		defer p.exit()
	}
	if p.stateless != nil {
		p.stateless.Release()
	}
}
