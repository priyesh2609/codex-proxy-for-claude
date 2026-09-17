package router

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
)

type Surface string

const SurfaceAnthropic Surface = "anthropic"

type CatalogLookup func(credentials.Subscription) []codex.Model
type AuthStatusLookup func(credentials.Subscription) string
type LocalEligibility func(credentials.Subscription) bool

type Options struct {
	Config           config.Config
	Catalog          CatalogLookup
	AuthStatus       AuthStatusLookup
	Breaker          *Breaker
	Affinity         *Affinity
	AffinityCapacity int
	Clock            func() time.Time
	Random           func() float64
}

type Request struct {
	Alias            string
	Surface          Surface
	PathSubscription *credentials.Subscription
	// OverrideTargets supplies request-scoped targets for generated aliases.
	// A nil slice uses the immutable configured alias graph; a non-nil slice
	// never mutates or extends that graph.
	OverrideTargets []config.AliasTarget
	// AllowedTargets narrows either configured or override targets before auth,
	// breaker, affinity, and local-limit evaluation. Nil means no narrowing.
	AllowedTargets  map[TargetID]struct{}
	SessionID       string
	LocalEligible   LocalEligibility
	Attempts        []AttemptOutcome
	ExcludedTargets map[TargetID]UnavailableReason
	// CatalogSnapshot freezes model eligibility for one downstream request. It
	// is optional so existing router callers retain the live catalog behavior.
	CatalogSnapshot map[credentials.Subscription][]codex.Model
}

type Resolution struct {
	Target         Target
	TargetID       TargetID
	Subscription   credentials.Subscription
	Model          string
	DropContinuity bool
	Permit         Permit
}

type ErrorCode string

const (
	ErrorNotFound       ErrorCode = "not_found"
	ErrorAuthentication ErrorCode = "authentication"
	ErrorExhausted429   ErrorCode = "exhausted_429"
	ErrorExhausted503   ErrorCode = "exhausted_503"
)

type UnavailableReason string

const (
	UnavailableRateLimit   UnavailableReason = "rate_limit"
	UnavailableBreaker     UnavailableReason = "breaker"
	UnavailableAuth        UnavailableReason = "auth"
	UnavailableNeedsReauth UnavailableReason = "needs_reauth"
	UnavailableLocal       UnavailableReason = "local"
)

type ResolveError struct {
	Code         ErrorCode
	RetryAfter   time.Duration
	Causes       map[TargetID]UnavailableReason
	Subscription credentials.Subscription
}

func (e *ResolveError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return string(e.Code)
}

type candidate struct {
	target Target
	id     TargetID
	weight int
}

// Router resolves aliases against a private immutable configuration snapshot.
// All mutable selection state is owned by this instance.
type Router struct {
	cfg        config.Config
	catalog    CatalogLookup
	authStatus AuthStatusLookup
	breaker    *Breaker
	affinity   *Affinity
	rotationMu sync.Mutex
	rotations  map[string]uint64
}

func New(options Options) (*Router, error) {
	if options.Catalog == nil {
		return nil, errors.New("router catalog lookup is required")
	}
	if options.AuthStatus == nil {
		return nil, errors.New("router auth-status lookup is required")
	}
	cfg := cloneConfig(options.Config)
	if cfg.ModelNamespaceSeparator == "" {
		cfg.ModelNamespaceSeparator = ":"
	}
	for aliasName, alias := range cfg.Aliases {
		for _, configured := range alias.Targets {
			if _, err := ParseTarget(configured.Target, cfg.ModelNamespaceSeparator); err != nil {
				return nil, fmt.Errorf("alias %q: %w", aliasName, err)
			}
			if configured.Weight < 0 {
				return nil, fmt.Errorf("alias %q has negative target weight", aliasName)
			}
		}
	}
	openDuration, err := durationFromMilliseconds(cfg.Settings.CircuitOpenMS)
	if err != nil {
		return nil, fmt.Errorf("router circuit open duration: %w", err)
	}
	maxOpenDuration, err := durationFromMilliseconds(cfg.Settings.CircuitMaxOpenMS)
	if err != nil {
		return nil, fmt.Errorf("router maximum circuit open duration: %w", err)
	}
	configuredBreaker, err := NewBreaker(BreakerOptions{
		StrikeThreshold: cfg.Settings.BreakerStrikeThreshold,
		OpenDuration:    openDuration,
		HalfOpenProbes:  cfg.Settings.CircuitHalfOpenProbes,
		CloseSuccesses:  cfg.Settings.CircuitCloseSuccesses,
		BackoffFactor:   cfg.Settings.CircuitBackoffFactor,
		MaxOpenDuration: maxOpenDuration,
		JitterFraction:  cfg.Settings.CircuitJitterFraction,
		Clock:           options.Clock,
		Random:          options.Random,
	})
	if err != nil {
		return nil, fmt.Errorf("router breaker: %w", err)
	}
	breaker := options.Breaker
	if breaker == nil {
		breaker = configuredBreaker
	}
	ttl := 30 * time.Minute
	if cfg.Settings.AffinityIdleTTL != "" {
		parsed, err := config.ParseDuration(cfg.Settings.AffinityIdleTTL)
		if err != nil {
			return nil, fmt.Errorf("router affinity TTL: %w", err)
		}
		ttl = parsed
	}
	if ttl <= 0 {
		return nil, errors.New("router affinity TTL must be positive")
	}
	affinity := options.Affinity
	if affinity == nil {
		var err error
		affinity, err = NewAffinity(AffinityOptions{TTL: ttl, Capacity: options.AffinityCapacity, Clock: options.Clock})
		if err != nil {
			return nil, fmt.Errorf("router affinity: %w", err)
		}
	}
	return &Router{
		cfg:        cfg,
		catalog:    options.Catalog,
		authStatus: options.AuthStatus,
		breaker:    breaker,
		affinity:   affinity,
		rotations:  make(map[string]uint64),
	}, nil
}

func (r *Router) Resolve(request Request) (Resolution, error) {
	if r == nil {
		return Resolution{}, &ResolveError{Code: ErrorNotFound}
	}
	alias, configured := r.cfg.Aliases[request.Alias]
	ok := configured
	if request.OverrideTargets != nil {
		if configured || len(request.OverrideTargets) == 0 {
			return Resolution{}, &ResolveError{Code: ErrorNotFound}
		}
		for _, target := range request.OverrideTargets {
			if target.Weight < 0 {
				return Resolution{}, &ResolveError{Code: ErrorNotFound}
			}
			if _, err := ParseTarget(target.Target, r.cfg.ModelNamespaceSeparator); err != nil {
				return Resolution{}, &ResolveError{Code: ErrorNotFound}
			}
		}
		alias = config.Alias{Targets: append([]config.AliasTarget(nil), request.OverrideTargets...), Surfaces: []string{string(SurfaceAnthropic)}}
		ok = true
	}
	if !ok || !surfaceAllowed(alias.Surfaces, request.Surface) {
		return Resolution{}, &ResolveError{Code: ErrorNotFound}
	}

	catalogs := map[credentials.Subscription]map[string]struct{}{}
	catalogLoaded := map[credentials.Subscription]bool{}
	catalogFor := func(subscription credentials.Subscription) map[string]struct{} {
		if catalogLoaded[subscription] {
			return catalogs[subscription]
		}
		models := request.CatalogSnapshot[subscription]
		if request.CatalogSnapshot == nil {
			models = r.catalog(subscription)
		}
		ids := make(map[string]struct{}, len(models))
		for _, model := range models {
			ids[model.ID] = struct{}{}
		}
		catalogs[subscription] = ids
		catalogLoaded[subscription] = true
		return ids
	}
	configuredModels := r.configuredModels()
	denylist := make(map[string]struct{}, len(r.cfg.Denylist))
	for _, denied := range r.cfg.Denylist {
		denylist[denied] = struct{}{}
	}

	candidates := make([]candidate, 0, len(alias.Targets))
	for _, configured := range alias.Targets {
		target, err := ParseTarget(configured.Target, r.cfg.ModelNamespaceSeparator)
		if err != nil {
			continue
		}
		if request.PathSubscription != nil && target.Subscription != *request.PathSubscription {
			continue
		}
		allowedModels, subscribed := configuredModels[target.Subscription]
		if !subscribed {
			continue
		}
		if _, exists := catalogFor(target.Subscription)[target.Model]; !exists {
			continue
		}
		if !modelAllowed(allowedModels, target.Model) {
			continue
		}
		id := target.ID(r.cfg.ModelNamespaceSeparator)
		if request.AllowedTargets != nil {
			if _, allowed := request.AllowedTargets[id]; !allowed {
				continue
			}
		}
		if _, denied := denylist[target.Model]; denied {
			continue
		}
		if _, denied := denylist[string(id)]; denied {
			continue
		}
		candidates = append(candidates, candidate{target: target, id: id, weight: configured.Weight})
	}
	if len(candidates) == 0 {
		return Resolution{}, &ResolveError{Code: ErrorNotFound}
	}

	reasons := make(map[TargetID]UnavailableReason)
	retryAfter := make(map[TargetID]time.Duration)
	authStatuses := make(map[credentials.Subscription]string)
	authStatus := func(subscription credentials.Subscription) string {
		if status, exists := authStatuses[subscription]; exists {
			return status
		}
		status := r.authStatus(subscription)
		authStatuses[subscription] = status
		return status
	}
	eligible := make([]candidate, 0, len(candidates))
	for _, item := range candidates {
		status := authStatus(item.target.Subscription)
		if status != credentials.StatusOK {
			if status == credentials.StatusNeedsReauth {
				reasons[item.id] = UnavailableNeedsReauth
			} else {
				reasons[item.id] = UnavailableAuth
			}
			continue
		}
		if reason, excluded := request.ExcludedTargets[item.id]; excluded {
			reasons[item.id] = reason
			continue
		}
		if request.LocalEligible != nil && !request.LocalEligible(item.target.Subscription) {
			reasons[item.id] = UnavailableLocal
			continue
		}
		if reason, remaining, skip := r.attemptUnavailable(item.id, request.Attempts); skip {
			reasons[item.id] = reason
			if remaining > 0 {
				retryAfter[item.id] = remaining
			}
			continue
		}
		if !r.breaker.CanAttempt(item.id) {
			r.recordBreakerUnavailable(item.id, reasons, retryAfter)
			continue
		}
		eligible = append(eligible, item)
	}
	if request.PathSubscription != nil && authStatuses[*request.PathSubscription] == credentials.StatusNeedsReauth {
		return Resolution{}, &ResolveError{
			Code: ErrorAuthentication, Causes: cloneCauses(reasons), Subscription: *request.PathSubscription,
		}
	}

	multiTarget := request.PathSubscription == nil && len(alias.Targets) > 1
	var oldAffinity TargetID
	if multiTarget && request.SessionID != "" {
		if pinned, found := r.affinity.Get(request.SessionID); found {
			oldAffinity = pinned
			for index, item := range eligible {
				if item.id != pinned {
					continue
				}
				if permit, admitted := r.breaker.Attempt(item.id); admitted {
					return resolutionFor(item, false, permit), nil
				}
				r.recordBreakerUnavailable(item.id, reasons, retryAfter)
				eligible = append(eligible[:index], eligible[index+1:]...)
				break
			}
			r.affinity.Clear(request.SessionID)
		}
	}

	for len(eligible) > 0 {
		positive := make([]candidate, 0, len(eligible))
		standby := make([]candidate, 0, len(eligible))
		for _, item := range eligible {
			if item.weight > 0 {
				positive = append(positive, item)
			} else {
				standby = append(standby, item)
			}
		}
		pool := positive
		tier := "positive"
		if len(pool) == 0 {
			pool = standby
			tier = "standby"
		}
		if len(pool) == 0 {
			break
		}
		selected := r.pick(request.Alias+"\x00"+tier, pool)
		permit, admitted := r.breaker.Attempt(selected.id)
		if !admitted {
			r.recordBreakerUnavailable(selected.id, reasons, retryAfter)
			eligible = removeCandidate(eligible, selected.id)
			continue
		}
		dropContinuity := oldAffinity != "" && oldAffinity != selected.id
		if oldAffinity == "" {
			if selected.weight == 0 && hasPositive(candidates) {
				dropContinuity = true
			} else if selected.weight > 0 && hasUnavailablePositive(candidates, reasons) {
				dropContinuity = true
			}
		}
		if multiTarget && request.SessionID != "" {
			r.affinity.Set(request.SessionID, selected.id)
		}
		return resolutionFor(selected, dropContinuity, permit), nil
	}

	return Resolution{}, exhaustionError(reasons, retryAfter)
}

func (r *Router) Success(permit Permit) bool {
	return r != nil && r.breaker.Success(permit)
}

func (r *Router) Strike(permit Permit, kind FailureKind, retryAfter time.Duration) (AttemptOutcome, bool) {
	if r == nil {
		return AttemptOutcome{}, false
	}
	return r.breaker.Strike(permit, kind, retryAfter)
}

func (r *Router) Release(permit Permit) bool {
	return r != nil && r.breaker.Release(permit)
}

func (r *Router) BreakerSnapshot() map[TargetID]CircuitSnapshot {
	if r == nil {
		return nil
	}
	return r.breaker.Snapshot()
}

func (r *Router) AffinityTarget(sessionID string) (TargetID, bool) {
	if r == nil {
		return "", false
	}
	return r.affinity.Peek(sessionID)
}

func (r *Router) attemptUnavailable(target TargetID, attempts []AttemptOutcome) (UnavailableReason, time.Duration, bool) {
	for _, attempt := range attempts {
		attemptTarget, kind, retryAfter, valid := r.breaker.classifyOutcome(attempt)
		if !valid || attemptTarget != target {
			continue
		}
		if kind == FailureRateLimit {
			return UnavailableRateLimit, retryAfter, true
		}
		return UnavailableBreaker, 0, true
	}
	return "", 0, false
}

func (r *Router) recordBreakerUnavailable(target TargetID, reasons map[TargetID]UnavailableReason, retryAfter map[TargetID]time.Duration) {
	snapshot := r.breaker.Snapshot()[target]
	if snapshot.FailureKind == FailureRateLimit {
		reasons[target] = UnavailableRateLimit
		retryAfter[target] = snapshot.RetryAfter
		return
	}
	reasons[target] = UnavailableBreaker
}

func (r *Router) pick(key string, candidates []candidate) candidate {
	r.rotationMu.Lock()
	index := r.rotations[key]
	r.rotations[key] = index + 1
	r.rotationMu.Unlock()
	return candidates[index%uint64(len(candidates))]
}

func (r *Router) configuredModels() map[credentials.Subscription]config.Models {
	models := make(map[credentials.Subscription]config.Models, len(r.cfg.Subscriptions))
	for _, subscription := range r.cfg.Subscriptions {
		models[credentials.Subscription(subscription.Name)] = subscription.Models
	}
	return models
}

func cloneConfig(source config.Config) config.Config {
	clone := source
	clone.Subscriptions = append([]config.Subscription(nil), source.Subscriptions...)
	for index := range clone.Subscriptions {
		clone.Subscriptions[index].Models.IDs = append([]string(nil), source.Subscriptions[index].Models.IDs...)
	}
	clone.Aliases = make(map[string]config.Alias, len(source.Aliases))
	for name, alias := range source.Aliases {
		alias.Targets = append([]config.AliasTarget(nil), alias.Targets...)
		alias.Surfaces = append([]string(nil), alias.Surfaces...)
		clone.Aliases[name] = alias
	}
	clone.Denylist = append([]string(nil), source.Denylist...)
	return clone
}

func surfaceAllowed(surfaces []string, requested Surface) bool {
	if requested != SurfaceAnthropic {
		return false
	}
	if len(surfaces) == 0 {
		return true
	}
	for _, surface := range surfaces {
		if Surface(surface) == requested {
			return true
		}
	}
	return false
}

func modelAllowed(models config.Models, model string) bool {
	if models.Auto {
		return true
	}
	for _, allowed := range models.IDs {
		if allowed == model {
			return true
		}
	}
	return false
}

func resolutionFor(item candidate, dropContinuity bool, permit Permit) Resolution {
	return Resolution{
		Target:         item.target,
		TargetID:       item.id,
		Subscription:   item.target.Subscription,
		Model:          item.target.Model,
		DropContinuity: dropContinuity,
		Permit:         permit,
	}
}

func removeCandidate(candidates []candidate, target TargetID) []candidate {
	for index := range candidates {
		if candidates[index].id == target {
			return append(candidates[:index], candidates[index+1:]...)
		}
	}
	return candidates
}

func hasPositive(candidates []candidate) bool {
	for _, item := range candidates {
		if item.weight > 0 {
			return true
		}
	}
	return false
}

func hasUnavailablePositive(candidates []candidate, reasons map[TargetID]UnavailableReason) bool {
	for _, item := range candidates {
		if item.weight > 0 {
			if _, unavailable := reasons[item.id]; unavailable {
				return true
			}
		}
	}
	return false
}

func exhaustionError(causes map[TargetID]UnavailableReason, retryAfter map[TargetID]time.Duration) *ResolveError {
	code := ErrorExhausted429
	var shortest time.Duration
	for target, cause := range causes {
		if cause != UnavailableRateLimit && cause != UnavailableLocal {
			code = ErrorExhausted503
		}
		if remaining := retryAfter[target]; remaining > 0 && (shortest == 0 || remaining < shortest) {
			shortest = remaining
		}
	}
	return &ResolveError{Code: code, RetryAfter: shortest, Causes: cloneCauses(causes)}
}

func cloneCauses(causes map[TargetID]UnavailableReason) map[TargetID]UnavailableReason {
	cloned := make(map[TargetID]UnavailableReason, len(causes))
	for target, cause := range causes {
		cloned[target] = cause
	}
	return cloned
}

func durationFromMilliseconds(milliseconds int64) (time.Duration, error) {
	const maximum = time.Duration(1<<63 - 1)
	if milliseconds < 0 || milliseconds > int64(maximum/time.Millisecond) {
		return 0, errors.New("milliseconds are outside time.Duration range")
	}
	return time.Duration(milliseconds) * time.Millisecond, nil
}
