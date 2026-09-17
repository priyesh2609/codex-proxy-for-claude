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
	SessionID        string
	LocalEligible    LocalEligibility
	Exclude          []TargetID
}

type Resolution struct {
	Target         Target
	TargetID       TargetID
	Subscription   credentials.Subscription
	Model          string
	DropContinuity bool
}

type ErrorCode string

const (
	ErrorNotFound     ErrorCode = "not_found"
	ErrorExhausted429 ErrorCode = "exhausted_429"
	ErrorExhausted503 ErrorCode = "exhausted_503"
)

type UnavailableReason string

const (
	UnavailableRateLimit UnavailableReason = "rate_limit"
	UnavailableBreaker   UnavailableReason = "breaker"
	UnavailableAuth      UnavailableReason = "auth"
	UnavailableLocal     UnavailableReason = "local"
	UnavailableExcluded  UnavailableReason = "excluded"
)

type ResolveError struct {
	Code       ErrorCode
	RetryAfter time.Duration
	Causes     map[TargetID]UnavailableReason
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
	breaker := options.Breaker
	if breaker == nil {
		var err error
		breaker, err = NewBreaker(BreakerOptions{
			StrikeThreshold: cfg.Settings.BreakerStrikeThreshold,
			OpenDuration:    time.Duration(cfg.Settings.CircuitOpenMS) * time.Millisecond,
			HalfOpenProbes:  cfg.Settings.CircuitHalfOpenProbes,
			CloseSuccesses:  cfg.Settings.CircuitCloseSuccesses,
			BackoffFactor:   cfg.Settings.CircuitBackoffFactor,
			MaxOpenDuration: time.Duration(cfg.Settings.CircuitMaxOpenMS) * time.Millisecond,
			JitterFraction:  cfg.Settings.CircuitJitterFraction,
			Clock:           options.Clock,
			Random:          options.Random,
		})
		if err != nil {
			return nil, fmt.Errorf("router breaker: %w", err)
		}
	}
	affinity := options.Affinity
	if affinity == nil {
		ttl := 30 * time.Minute
		if cfg.Settings.AffinityIdleTTL != "" {
			parsed, err := config.ParseDuration(cfg.Settings.AffinityIdleTTL)
			if err != nil {
				return nil, fmt.Errorf("router affinity TTL: %w", err)
			}
			ttl = parsed
		}
		var err error
		affinity, err = NewAffinity(AffinityOptions{TTL: ttl, Capacity: options.AffinityCapacity, Clock: options.Clock})
		if err != nil {
			return nil, fmt.Errorf("router affinity: %w", err)
		}
	}
	authStatus := options.AuthStatus
	if authStatus == nil {
		authStatus = func(credentials.Subscription) string { return credentials.StatusOK }
	}
	return &Router{
		cfg:        cfg,
		catalog:    options.Catalog,
		authStatus: authStatus,
		breaker:    breaker,
		affinity:   affinity,
		rotations:  make(map[string]uint64),
	}, nil
}

func (r *Router) Resolve(request Request) (Resolution, error) {
	if r == nil {
		return Resolution{}, &ResolveError{Code: ErrorNotFound}
	}
	alias, ok := r.cfg.Aliases[request.Alias]
	if !ok || !surfaceAllowed(alias.Surfaces, request.Surface) {
		return Resolution{}, &ResolveError{Code: ErrorNotFound}
	}

	catalogs := map[credentials.Subscription]map[string]struct{}{}
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		models := r.catalog(subscription)
		ids := make(map[string]struct{}, len(models))
		for _, model := range models {
			ids[model.ID] = struct{}{}
		}
		catalogs[subscription] = ids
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
		if !subscribed || !modelAllowed(allowedModels, target.Model) {
			continue
		}
		if _, exists := catalogs[target.Subscription][target.Model]; !exists {
			continue
		}
		id := target.ID(r.cfg.ModelNamespaceSeparator)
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

	excluded := make(map[TargetID]struct{}, len(request.Exclude))
	for _, target := range request.Exclude {
		excluded[target] = struct{}{}
	}
	reasons := make(map[TargetID]UnavailableReason)
	retryAfter := make(map[TargetID]time.Duration)
	eligible := make([]candidate, 0, len(candidates))
	for _, item := range candidates {
		if _, skip := excluded[item.id]; skip {
			reasons[item.id] = UnavailableExcluded
			continue
		}
		if r.authStatus(item.target.Subscription) != credentials.StatusOK {
			reasons[item.id] = UnavailableAuth
			continue
		}
		if request.LocalEligible != nil && !request.LocalEligible(item.target.Subscription) {
			reasons[item.id] = UnavailableLocal
			continue
		}
		if !r.breaker.CanAttempt(item.id) {
			r.recordBreakerUnavailable(item.id, reasons, retryAfter)
			continue
		}
		eligible = append(eligible, item)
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
				if r.breaker.Attempt(item.id) {
					return resolutionFor(item, false), nil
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
		if !r.breaker.Attempt(selected.id) {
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
		return resolutionFor(selected, dropContinuity), nil
	}

	return Resolution{}, exhaustionError(reasons, retryAfter)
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

func resolutionFor(item candidate, dropContinuity bool) Resolution {
	return Resolution{
		Target:         item.target,
		TargetID:       item.id,
		Subscription:   item.target.Subscription,
		Model:          item.target.Model,
		DropContinuity: dropContinuity,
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
	copyCauses := make(map[TargetID]UnavailableReason, len(causes))
	for target, cause := range causes {
		copyCauses[target] = cause
	}
	return &ResolveError{Code: code, RetryAfter: shortest, Causes: copyCauses}
}
