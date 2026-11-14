// Package modelregistry owns the immutable request-scoped Codex model
// registry shared by discovery and provider dispatch.
//
// Ownership: snapshots and model views are immutable, borrowed, and valid only
// until Snapshot.Release; no catalogue-sized copy is ever returned. The
// gateway acquires exactly one snapshot per request and defers exactly-one
// Release before invoking any adapter, coordinator, writer, or callback.
package modelregistry

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/provider"
)

// MaxTargetsPerAlias bounds the targets of one configured alias.
const MaxTargetsPerAlias = 64

const (
	// DefaultMaxAliases bounds the distinct configured, generated, and
	// callable compatibility IDs one snapshot may hold.
	DefaultMaxAliases = 4096
	// DefaultMaxEncodedBytes bounds the distinct pre-encoded model records.
	DefaultMaxEncodedBytes = 5 << 20
	// MaxDenylistEntries bounds the configured denylist.
	MaxDenylistEntries = 8192

	defaultMaxOutputTokens = 16_384
	modelCreatedAt         = "2026-09-17T00:00:00Z"
	anthropicSurface       = "anthropic"
)

type Target struct {
	Subscription credentials.Subscription
	ModelID      string
	Weight       int
}

// Valid accepts Weight 0: it is the documented standby class, used only when
// every positive target is unavailable.
func (t Target) Valid() bool {
	return (t.Subscription == credentials.Pro || t.Subscription == credentials.Enterprise) &&
		provider.ValidModelID(t.ModelID) && t.Weight >= 0
}

// Selection is the bounded routing metadata for one request. Targets is
// borrowed from the snapshot and valid only until Snapshot.Release.
type Selection struct {
	RequestedID    string
	CanonicalAlias string
	Targets        []Target
	ServiceTier    canonical.ServiceTier
	OneMillion     bool
	Fingerprint    [32]byte // stable over every routing-relevant field
}

func (s Selection) Valid() bool {
	if !provider.ValidModelID(s.RequestedID) || !provider.ValidModelID(s.CanonicalAlias) ||
		len(s.Targets) == 0 || len(s.Targets) > MaxTargetsPerAlias || s.Fingerprint == [32]byte{} {
		return false
	}
	switch s.ServiceTier {
	case "", canonical.ServiceTierDefault, canonical.ServiceTierPriority:
	default:
		return false
	}
	for _, target := range s.Targets {
		if !target.Valid() {
			return false
		}
	}
	return true
}

type ModelView interface {
	ID() string
	WriteJSON(io.Writer) error // copies the shared prevalidated encoded record to the writer
}

type Registry interface{ Snapshot() Snapshot }

type Snapshot interface {
	Resolve(model string, pin *credentials.Subscription) (Selection, bool)
	Range(pin *credentials.Subscription, yield func(ModelView) bool)
	Detail(model string, pin *credentials.Subscription) (ModelView, bool)
	Release() // exactly once
}

// Limits bounds one snapshot. Zero fields select the defaults.
type Limits struct {
	MaxAliases      int
	MaxEncodedBytes int
}

func (l Limits) normalized() Limits {
	if l.MaxAliases <= 0 {
		l.MaxAliases = DefaultMaxAliases
	}
	if l.MaxEncodedBytes <= 0 {
		l.MaxEncodedBytes = DefaultMaxEncodedBytes
	}
	return l
}

// CatalogSource is the catalogue publication feed a registry can follow;
// *codex.Catalog implements it.
type CatalogSource interface {
	Publication() codex.CatalogPublication
	Subscribe(func(codex.CatalogPublication)) func()
}

// Use acquires exactly one snapshot, releases it exactly once on every path
// (normal return, error, cancellation, or panic), and never lets fn run for an
// already-canceled context.
func Use(ctx context.Context, registry Registry, fn func(context.Context, Snapshot) error) error {
	snapshot := registry.Snapshot()
	defer snapshot.Release()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(ctx, snapshot)
}

// IsGeneratedID reports whether id lies in the reserved generated namespace
// (discoverable gpt-claude-* or legacy claude-gpt-*). Configured aliases in
// this namespace are never listed or callable.
func IsGeneratedID(id string) bool {
	return strings.HasPrefix(id, "gpt-claude-pro-") ||
		strings.HasPrefix(id, "gpt-claude-ent-") ||
		strings.HasPrefix(id, "claude-gpt-pro-") ||
		strings.HasPrefix(id, "claude-gpt-ent-")
}

// RejectionError reports why a candidate snapshot was rejected. Code is a
// fixed, value-free identifier safe for logs and diagnostics; it never
// carries model IDs, aliases, or catalogue content.
type RejectionError struct {
	Code    string
	message string
}

func (e *RejectionError) Error() string { return e.message }

func rejection(code, message string) error { return &RejectionError{Code: code, message: message} }

// RejectionCode extracts the value-free rejection code from err.
func RejectionCode(err error) string {
	var rejected *RejectionError
	if errors.As(err, &rejected) {
		return rejected.Code
	}
	if err != nil {
		return "rejected"
	}
	return ""
}

// CatalogRegistry is the Codex catalogue registry. Each publication builds a
// complete immutable state from the configuration and both subscriptions'
// catalogues; the state is swapped in atomically only when it validates as a
// whole, otherwise the last valid state stays current.
type CatalogRegistry struct {
	cfg        config.Config
	limits     Limits
	configured bool

	mu             sync.Mutex // serializes publication
	current        atomic.Pointer[state]
	rejected       map[credentials.Subscription][]codex.Model
	followVersion  uint64
	followApplied  bool
	rejections     atomic.Uint64
	nextGeneration uint64
}

// NewConfiguredRegistry validates the configuration-derived inputs and
// publishes an initial snapshot over empty catalogues.
func NewConfiguredRegistry(cfg config.Config, limits Limits) (*CatalogRegistry, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	registry := &CatalogRegistry{cfg: cfg, limits: limits.normalized(), configured: true}
	if err := registry.Publish(nil); err != nil {
		return nil, err
	}
	return registry, nil
}

// Snapshot acquires the current immutable snapshot.
func (r *CatalogRegistry) Snapshot() Snapshot { return r.Acquire() }

// Acquire is Snapshot with the concrete type, which additionally exposes the
// frozen catalogues backing the snapshot.
func (r *CatalogRegistry) Acquire() *CatalogSnapshot {
	return &CatalogSnapshot{state: r.current.Load()}
}

// Publish builds and atomically installs a snapshot for catalogs. On any
// validation or limit failure the whole candidate is discarded and the last
// valid snapshot stays current. Publish deep-copies catalogs.
func (r *CatalogRegistry) Publish(catalogs map[credentials.Subscription][]codex.Model) error {
	if !r.configured {
		return errors.New("model registry is not configured")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.publishLocked(catalogs)
}

func (r *CatalogRegistry) publishLocked(catalogs map[credentials.Subscription][]codex.Model) error {
	built, err := build(r.cfg, catalogs, r.limits)
	if err != nil {
		r.rejected = copyCatalogs(catalogs)
		r.rejections.Add(1)
		return err
	}
	r.rejected = nil
	r.nextGeneration++
	built.generation = r.nextGeneration
	r.current.Store(built)
	return nil
}

// Observe publishes catalogs only when they differ from the current (or last
// rejected) inputs, then acquires the current snapshot. It serves callers that
// can only look catalogues up rather than subscribe to them. A rejected
// refresh keeps serving the last valid snapshot and returns the rejection
// once per distinct rejected input; callers must still Release the snapshot.
func (r *CatalogRegistry) Observe(catalogs map[credentials.Subscription][]codex.Model) (*CatalogSnapshot, error) {
	if current := r.current.Load(); !r.configured || (current != nil && catalogsEqual(current.catalogs, catalogs)) {
		return r.Acquire(), nil
	}
	var err error
	r.mu.Lock()
	current := r.current.Load()
	if (current == nil || !catalogsEqual(current.catalogs, catalogs)) &&
		(r.rejected == nil || !catalogsEqual(r.rejected, catalogs)) {
		err = r.publishLocked(catalogs)
	}
	r.mu.Unlock()
	return r.Acquire(), err
}

// Rejections counts rejected publications since construction.
func (r *CatalogRegistry) Rejections() uint64 { return r.rejections.Load() }

// Follow publishes the source's current catalogues and then every later
// publication in version order. A rejected publication keeps the last valid
// snapshot and is passed to onReject (which may be nil) when it arrives via
// the subscription. The returned stop function unsubscribes.
func (r *CatalogRegistry) Follow(source CatalogSource, onReject func(error)) (func(), error) {
	if !r.configured {
		return nil, errors.New("model registry is not configured")
	}
	apply := func(publication codex.CatalogPublication) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		// Versions are monotonic; once any publication applied, only a
		// strictly newer one may replace it (a late version 0 never can).
		if r.followApplied && publication.Version <= r.followVersion {
			return nil
		}
		r.followApplied = true
		r.followVersion = publication.Version
		return r.publishLocked(publication.Models)
	}
	stop := source.Subscribe(func(publication codex.CatalogPublication) {
		if err := apply(publication); err != nil && onReject != nil {
			onReject(err)
		}
	})
	if err := apply(source.Publication()); err != nil {
		return stop, err
	}
	return stop, nil
}

// CatalogSnapshot is one borrowed immutable registry state. Release must be
// called exactly once; a second Release, or any use after Release, panics
// because it would indicate an escaped borrow.
type CatalogSnapshot struct {
	state    *state
	released atomic.Bool
}

func (s *CatalogSnapshot) live() *state {
	if s.released.Load() {
		panic("modelregistry: snapshot used after Release")
	}
	return s.state
}

func (s *CatalogSnapshot) view(pin *credentials.Subscription) *pinView {
	current := s.live()
	if current == nil {
		return nil
	}
	switch {
	case pin == nil:
		return &current.views[0]
	case *pin == credentials.Pro:
		return &current.views[1]
	case *pin == credentials.Enterprise:
		return &current.views[2]
	default:
		return nil
	}
}

func (s *CatalogSnapshot) Resolve(model string, pin *credentials.Subscription) (Selection, bool) {
	view := s.view(pin)
	if view == nil {
		return Selection{}, false
	}
	selection, ok := view.resolve[model]
	if !ok {
		return Selection{}, false
	}
	return *selection, true
}

// Range yields the pin's advertised records in one global ascending raw-byte
// ID order (spec §8), so configured aliases interleave with generated IDs
// rather than being listed first as the pre-registry surface did.
func (s *CatalogSnapshot) Range(pin *credentials.Subscription, yield func(ModelView) bool) {
	view := s.view(pin)
	if view == nil {
		return
	}
	for _, record := range view.records {
		if !yield(record) {
			return
		}
	}
}

// Detail returns the record for an advertised ID, or for a callable hidden
// compatibility spelling the advertised record it routes to (its ID() is the
// canonical advertised ID). An ID Resolve rejects has no detail.
func (s *CatalogSnapshot) Detail(model string, pin *credentials.Subscription) (ModelView, bool) {
	view := s.view(pin)
	if view == nil {
		return nil, false
	}
	record, ok := view.detail[model]
	if !ok {
		return nil, false
	}
	return record, true
}

func (s *CatalogSnapshot) Release() {
	if !s.released.CompareAndSwap(false, true) {
		panic("modelregistry: snapshot released more than once")
	}
}

// Generation identifies the published state backing this snapshot.
func (s *CatalogSnapshot) Generation() uint64 {
	if current := s.live(); current != nil {
		return current.generation
	}
	return 0
}

// Catalogs returns the frozen catalogues this snapshot was built from. The
// map and slices are borrowed and must not be modified or retained past
// Release.
func (s *CatalogSnapshot) Catalogs() map[credentials.Subscription][]codex.Model {
	if current := s.live(); current != nil {
		return current.catalogs
	}
	return nil
}

// Model returns the frozen catalogue entry for one subscription model. Its
// SupportedReasoningEfforts slice is borrowed.
func (s *CatalogSnapshot) Model(subscription credentials.Subscription, id string) (codex.Model, bool) {
	current := s.live()
	if current == nil {
		return codex.Model{}, false
	}
	index, ok := current.index[subscription][id]
	if !ok {
		return codex.Model{}, false
	}
	return current.catalogs[subscription][index], true
}

type state struct {
	generation uint64
	catalogs   map[credentials.Subscription][]codex.Model
	index      map[credentials.Subscription]map[string]int
	views      [3]pinView // unpinned, pro, enterprise
}

type pinView struct {
	records []*record // ascending raw-byte ID order
	detail  map[string]*record
	resolve map[string]*Selection
}

type record struct {
	id      string
	encoded []byte
}

func (r *record) ID() string { return r.id }

func (r *record) WriteJSON(w io.Writer) error {
	_, err := w.Write(r.encoded)
	return err
}

type modelView struct {
	Type           string            `json:"type"`
	ID             string            `json:"id"`
	DisplayName    string            `json:"display_name"`
	Description    string            `json:"description,omitempty"`
	CreatedAt      string            `json:"created_at"`
	MaxInputTokens int               `json:"max_input_tokens"`
	MaxTokens      int               `json:"max_tokens"`
	Capabilities   modelCapabilities `json:"capabilities"`
}

type modelCapabilities struct {
	Batch             bool                  `json:"batch"`
	Citations         bool                  `json:"citations"`
	ImageInput        bool                  `json:"image_input"`
	ContextManagement contextManagementCaps `json:"context_management"`
}

type contextManagementCaps struct {
	ClearThinking20251015 bool `json:"clear_thinking_20251015"`
	ClearToolUses20250919 bool `json:"clear_tool_uses_20250919"`
}

func validateConfig(cfg config.Config) error {
	if len(cfg.Denylist) > MaxDenylistEntries {
		return rejection("denylist_limit", "model registry denylist exceeds its entry limit")
	}
	for name, alias := range cfg.Aliases {
		if !provider.ValidModelID(name) {
			return rejection("invalid_alias_id", "model registry alias id is invalid")
		}
		if len(alias.Targets) > MaxTargetsPerAlias {
			return rejection("alias_target_limit", "model registry alias exceeds its target limit")
		}
		for _, target := range alias.Targets {
			if !provider.ValidModelID(target.Target) {
				return rejection("invalid_alias_target", "model registry alias target is invalid")
			}
		}
	}
	return nil
}

// builder carries the immutable build inputs for one publication.
type builder struct {
	cfg        config.Config
	catalogs   map[credentials.Subscription][]codex.Model
	configured map[credentials.Subscription]config.Models
	denied     map[string]struct{}
}

type localEntry struct {
	view      modelView
	selection *Selection // nil for listing-only entries
}

func build(cfg config.Config, input map[credentials.Subscription][]codex.Model, limits Limits) (*state, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	catalogs := copyCatalogs(input)
	index := make(map[credentials.Subscription]map[string]int, 2)
	for _, subscription := range subscriptions {
		index[subscription] = make(map[string]int, len(catalogs[subscription]))
		for position, model := range catalogs[subscription] {
			if !provider.ValidModelID(model.ID) {
				return nil, rejection("invalid_model_id", "model registry catalogue model id is invalid")
			}
			if _, duplicate := index[subscription][model.ID]; !duplicate {
				index[subscription][model.ID] = position
			}
		}
	}
	b := builder{cfg: cfg, catalogs: catalogs, configured: make(map[credentials.Subscription]config.Models, len(cfg.Subscriptions)), denied: make(map[string]struct{}, len(cfg.Denylist))}
	for _, subscription := range cfg.Subscriptions {
		b.configured[credentials.Subscription(subscription.Name)] = subscription.Models
	}
	for _, value := range cfg.Denylist {
		b.denied[value] = struct{}{}
	}

	result := &state{catalogs: catalogs, index: index}
	interned := make(map[string]*record)
	encodedBytes := 0
	distinct := make(map[string]struct{})
	pins := [3]*credentials.Subscription{nil, subscriptionPointer(credentials.Pro), subscriptionPointer(credentials.Enterprise)}
	for position, pin := range pins {
		listed, callable := b.entries(pin)
		view := pinView{
			records: make([]*record, 0, len(listed)),
			detail:  make(map[string]*record, len(listed)),
			resolve: callable,
		}
		for _, entry := range listed {
			if _, duplicate := view.detail[entry.view.ID]; duplicate {
				return nil, rejection("duplicate_model_id", "model registry advertises a duplicate model id")
			}
			encoded, err := json.Marshal(entry.view)
			if err != nil {
				return nil, rejection("encode_failed", "model registry cannot encode a model record")
			}
			shared, exists := interned[string(encoded)]
			if !exists {
				encodedBytes += len(encoded)
				if encodedBytes > limits.MaxEncodedBytes {
					return nil, rejection("encoded_bytes_limit", "model registry encoded records exceed their byte limit")
				}
				shared = &record{id: entry.view.ID, encoded: encoded}
				interned[string(encoded)] = shared
			}
			view.records = append(view.records, shared)
			view.detail[entry.view.ID] = shared
			distinct[entry.view.ID] = struct{}{}
		}
		sort.Slice(view.records, func(i, j int) bool { return view.records[i].id < view.records[j].id })
		// Detail answers for exactly the IDs Messages routes (F-101): a
		// callable hidden spelling borrows the advertised record it resolves
		// to. Claude Code strips [1m] before a request, so the wire ID
		// gpt-claude-pro-5-6-sol-normal-extended routes to
		// ...-extended[1m]; its detail is now that record (id
		// "...-extended[1m]", max_input_tokens 872000 for Sol) rather than a
		// 404. Range still lists only advertised IDs, and no record is
		// encoded twice, so the encoded-bytes limit is unchanged.
		hidden := make(map[string]*record)
		for id, selection := range callable {
			if !provider.ValidModelID(id) || !selection.Valid() {
				return nil, rejection("invalid_selection", "model registry built an invalid selection")
			}
			distinct[id] = struct{}{}
			if _, advertised := view.detail[id]; !advertised {
				if shared, ok := view.detail[selection.CanonicalAlias]; ok {
					hidden[id] = shared
				}
			}
		}
		for id, shared := range hidden {
			view.detail[id] = shared
		}
		if len(distinct) > limits.MaxAliases {
			return nil, rejection("alias_limit", "model registry exceeds its alias limit")
		}
		result.views[position] = view
	}
	return result, nil
}

// entries returns the advertised records and callable selections for one pin.
func (b *builder) entries(pin *credentials.Subscription) ([]localEntry, map[string]*Selection) {
	listed := make([]localEntry, 0, len(b.cfg.Aliases))
	callable := make(map[string]*Selection)

	for name, alias := range b.cfg.Aliases {
		if IsGeneratedID(name) {
			continue
		}
		targets, models := b.filteredAliasTargets(alias, pin)
		if len(targets) == 0 || minimumInput(models) <= 0 {
			continue
		}
		view := modelView{Type: "model", ID: name, DisplayName: alias.DisplayName, CreatedAt: modelCreatedAt, Capabilities: modelCapabilities{ImageInput: everyImage(models)}}
		if view.DisplayName == "" {
			view.DisplayName = name
		}
		view.MaxInputTokens = minimumInput(models)
		view.MaxTokens = minimumOutput(models)
		listed = append(listed, localEntry{view: view})
		// Claude strips nothing from configured aliases: a requested ID with a
		// [1m] suffix always names the alias without it.
		if !strings.HasSuffix(name, "[1m]") {
			callable[name] = newSelection(name, name, targets, "", false)
		}
		if everyMillion(models) {
			oneMillion := view
			oneMillion.ID += "[1m]"
			oneMillion.DisplayName += " [1m]"
			oneMillion.MaxInputTokens = 1_000_000
			listed = append(listed, localEntry{view: oneMillion})
			callable[name+"[1m]"] = newSelection(name+"[1m]", name, targets, "", true)
		}
	}

	for _, variant := range b.generatedVariants(pin) {
		listed = append(listed, localEntry{view: variant.view})
		targets := []Target{{Subscription: variant.subscription, ModelID: variant.modelID, Weight: 1}}
		for _, requested := range compatibilityForms(variant.view.ID) {
			if requested != variant.view.ID {
				if _, collides := b.cfg.Aliases[requested]; collides {
					continue
				}
				if _, blocked := b.denied[requested]; blocked {
					continue
				}
			}
			callable[requested] = newSelection(requested, variant.view.ID, targets, variant.serviceTier, variant.oneMillion)
		}
	}
	return listed, callable
}

func newSelection(requested, alias string, targets []Target, tier canonical.ServiceTier, oneMillion bool) *Selection {
	selection := &Selection{RequestedID: requested, CanonicalAlias: alias, Targets: targets, ServiceTier: tier, OneMillion: oneMillion}
	selection.Fingerprint = fingerprint(*selection)
	return selection
}

// fingerprint hashes every routing-relevant selection field with explicit
// length prefixes so no two distinct selections share an encoding.
func fingerprint(selection Selection) [32]byte {
	hash := sha256.New()
	writeString := func(value string) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		hash.Write(length[:])
		hash.Write([]byte(value))
	}
	writeString("modelregistry.selection.v1")
	writeString(selection.RequestedID)
	writeString(selection.CanonicalAlias)
	writeString(string(selection.ServiceTier))
	writeString(strconv.FormatBool(selection.OneMillion))
	writeString(strconv.Itoa(len(selection.Targets)))
	for _, target := range selection.Targets {
		writeString(string(target.Subscription))
		writeString(target.ModelID)
		writeString(strconv.Itoa(target.Weight))
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum
}

func (b *builder) filteredAliasTargets(alias config.Alias, pin *credentials.Subscription) ([]Target, []codex.Model) {
	if len(alias.Surfaces) != 0 && !contains(alias.Surfaces, anthropicSurface) {
		return nil, nil
	}
	var targets []Target
	var models []codex.Model
	for _, candidate := range alias.Targets {
		subscription, modelID, ok := parseTarget(candidate.Target, b.cfg.ModelNamespaceSeparator)
		if !ok || (pin != nil && subscription != *pin) {
			continue
		}
		if _, blocked := b.denied[modelID]; blocked {
			continue
		}
		if _, blocked := b.denied[candidate.Target]; blocked {
			continue
		}
		allowed, exists := b.configured[subscription]
		if !exists || !configuredModelAllowed(allowed, modelID) {
			continue
		}
		for _, live := range b.catalogs[subscription] {
			if live.ID == modelID {
				targets = append(targets, Target{Subscription: subscription, ModelID: modelID, Weight: candidate.Weight})
				models = append(models, live)
				break
			}
		}
	}
	return targets, models
}

// parseTarget mirrors router.ParseTarget, which this package may not import.
func parseTarget(value, separator string) (credentials.Subscription, string, bool) {
	if separator == "" || value == "" || value != strings.TrimSpace(value) {
		return "", "", false
	}
	name, model, ok := strings.Cut(value, separator)
	if !ok || model == "" || model != strings.TrimSpace(model) {
		return "", "", false
	}
	subscription := credentials.Subscription(name)
	if subscription != credentials.Pro && subscription != credentials.Enterprise {
		return "", "", false
	}
	return subscription, model, true
}

type generatedVariant struct {
	view         modelView
	subscription credentials.Subscription
	modelID      string
	serviceTier  canonical.ServiceTier
	oneMillion   bool
}

type generatedCandidate struct {
	subscription credentials.Subscription
	model        codex.Model
	root         string
	targetID     string
}

type generatedTier struct {
	suffix  string
	label   string
	service canonical.ServiceTier
}

var subscriptions = [2]credentials.Subscription{credentials.Pro, credentials.Enterprise}

func (b *builder) generatedVariants(pin *credentials.Subscription) []generatedVariant {
	candidates := b.generatedCandidates(pin)
	rootCounts := make(map[string]int)
	for _, item := range candidates {
		rootCounts[item.root]++
	}
	variants := make([]generatedVariant, 0, len(candidates)*4)
	for _, item := range candidates {
		if rootCounts[item.root] != 1 {
			continue
		}
		if _, blocked := b.denied[item.model.ID]; blocked {
			continue
		}
		if _, blocked := b.denied[item.targetID]; blocked {
			continue
		}
		for _, tier := range generatedModelTiers(item.model) {
			id := item.root + "-" + tier.suffix
			if b.generatedIDBlocked(id) {
				continue
			}
			base := generatedVariant{
				view: modelView{
					Type:           "model",
					ID:             id,
					DisplayName:    generatedDisplayName(item.subscription, item.model.ID, tier.label, item.model.MaxInputTokens),
					Description:    generatedDescription(item.model.Description, item.subscription, tier.label, item.model.MaxInputTokens),
					CreatedAt:      modelCreatedAt,
					MaxInputTokens: item.model.MaxInputTokens,
					MaxTokens:      modelOutputTokens(item.model),
					Capabilities:   modelCapabilities{ImageInput: item.model.SupportsImage},
				},
				subscription: item.subscription,
				modelID:      item.model.ID,
				serviceTier:  tier.service,
			}
			variants = append(variants, base)
			if item.model.MaxContextTokens > item.model.MaxInputTokens || item.model.MaxContextTokens >= 1_000_000 {
				extended := base
				extended.view.ID += "-extended[1m]"
				wireID := strings.TrimSuffix(extended.view.ID, "[1m]")
				if b.generatedIDBlocked(extended.view.ID) || b.generatedIDBlocked(wireID) {
					continue
				}
				if item.model.MaxContextTokens >= 1_000_000 {
					extended.oneMillion = true
					extended.view.DisplayName = generatedDisplayName(item.subscription, item.model.ID, tier.label+" · Extended", 1_000_000)
					extended.view.Description = generatedDescription(item.model.Description, item.subscription, tier.label+" extended", 1_000_000)
					extended.view.MaxInputTokens = 1_000_000
				} else {
					extended.view.DisplayName = generatedDisplayName(item.subscription, item.model.ID, tier.label+" · Extended", item.model.MaxContextTokens)
					extended.view.Description = generatedExtendedDescription(item.model.Description, item.subscription, tier.label, item.model.MaxContextTokens)
					extended.view.MaxInputTokens = item.model.MaxContextTokens
				}
				variants = append(variants, extended)
			}
		}
	}
	return variants
}

func (b *builder) generatedCandidates(pin *credentials.Subscription) []generatedCandidate {
	var candidates []generatedCandidate
	for _, subscription := range subscriptions {
		if pin != nil && subscription != *pin {
			continue
		}
		allowed, exists := b.configured[subscription]
		if !exists {
			continue
		}
		for _, model := range b.catalogs[subscription] {
			if model.Visibility != "list" || model.MaxInputTokens <= 0 || !configuredModelAllowed(allowed, model.ID) {
				continue
			}
			stem, safe := generatedModelStem(model.ID)
			if !safe {
				continue
			}
			candidates = append(candidates, generatedCandidate{
				subscription: subscription,
				model:        model,
				root:         "gpt-claude-" + accountID(subscription) + "-" + stem,
				targetID:     string(subscription) + b.cfg.ModelNamespaceSeparator + model.ID,
			})
		}
	}
	return candidates
}

func (b *builder) generatedIDBlocked(id string) bool {
	if _, exists := b.cfg.Aliases[id]; exists {
		return true
	}
	_, blocked := b.denied[id]
	return blocked
}

func generatedModelTiers(model codex.Model) []generatedTier {
	tiers := []generatedTier{{suffix: "normal", label: "Normal", service: canonical.ServiceTierDefault}}
	if model.HasFastSpeedTier || model.HasPriorityServiceTier {
		tiers = append(tiers, generatedTier{suffix: "fast", label: "Fast", service: canonical.ServiceTierPriority})
	}
	return tiers
}

// compatibilityForms enumerates every requested ID that canonicalizes to the
// advertised generated ID: the ID itself, its former claude-gpt-* spelling,
// and for extended IDs the former -long, directly suffixed [1m], and
// suffixless -extended wire forms.
func compatibilityForms(id string) []string {
	var bases []string
	if base, extended := strings.CutSuffix(id, "-extended[1m]"); extended {
		bases = []string{base + "-extended[1m]", base + "-long", base + "[1m]", base + "-extended"}
	} else {
		bases = []string{id}
	}
	forms := make([]string, 0, len(bases)*2)
	for _, form := range bases {
		for _, spelling := range []string{form, legacySpelling(form)} {
			if spelling != "" && canonicalGeneratedModelID(spelling) == id {
				forms = append(forms, spelling)
			}
		}
	}
	return forms
}

func legacySpelling(id string) string {
	for _, account := range []string{"pro", "ent"} {
		if rest, ok := strings.CutPrefix(id, "gpt-claude-"+account+"-"); ok {
			return "claude-gpt-" + account + "-" + rest
		}
	}
	return ""
}

// canonicalGeneratedModelID keeps the former claude-gpt-* request IDs callable
// without advertising them. Discoverable IDs deliberately contain "claude"
// without its built-in prefix. Former -long and directly suffixed [1m] IDs map
// to the non-folding extended discovery identity. Claude strips [1m] before a
// Messages request, so the suffixless -extended wire ID maps there as well.
func canonicalGeneratedModelID(id string) string {
	result := id
	for _, account := range []string{"pro", "ent"} {
		legacy := "claude-gpt-" + account + "-"
		if strings.HasPrefix(result, legacy) {
			result = "gpt-claude-" + account + "-" + strings.TrimPrefix(result, legacy)
			break
		}
	}
	if !IsGeneratedID(result) {
		return result
	}
	if strings.HasSuffix(result, "-long") {
		result = strings.TrimSuffix(result, "-long") + "-extended[1m]"
	} else if strings.HasSuffix(result, "[1m]") && !strings.HasSuffix(result, "-extended[1m]") {
		result = strings.TrimSuffix(result, "[1m]") + "-extended[1m]"
	} else if strings.HasSuffix(result, "-extended") {
		result += "[1m]"
	}
	return result
}

func generatedModelStem(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	var builder strings.Builder
	lastSeparator := false
	for _, character := range id {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			builder.WriteRune(character)
			lastSeparator = false
		case character >= 'A' && character <= 'Z':
			builder.WriteRune(unicode.ToLower(character))
			lastSeparator = false
		case character == '-', character == '.', character == '_':
			if builder.Len() != 0 && !lastSeparator {
				builder.WriteByte('-')
				lastSeparator = true
			}
		default:
			return "", false
		}
	}
	stem := strings.Trim(builder.String(), "-")
	stem = strings.TrimPrefix(stem, "gpt-")
	if stem == "" {
		return "", false
	}
	return stem, true
}

func configuredModelAllowed(models config.Models, model string) bool {
	if models.Auto {
		return true
	}
	return contains(models.IDs, model)
}

func accountID(subscription credentials.Subscription) string {
	if subscription == credentials.Enterprise {
		return "ent"
	}
	return "pro"
}

func accountLabel(subscription credentials.Subscription) string {
	if subscription == credentials.Enterprise {
		return "Enterprise"
	}
	return "Pro"
}

func generatedDisplayName(subscription credentials.Subscription, modelID, tier string, inputTokens int) string {
	name := humanModelName(modelID)
	account := accountLabel(subscription)
	if strings.HasPrefix(name, "GPT ") {
		name = "GPT " + account + " " + strings.TrimPrefix(name, "GPT ")
	} else {
		name = "GPT " + account + " " + name
	}
	return name + " · " + tier + " · " + tokenWindowLabel(inputTokens)
}

func humanModelName(id string) string {
	words := strings.FieldsFunc(id, func(character rune) bool { return character == '-' || character == '_' })
	for index, word := range words {
		switch strings.ToLower(word) {
		case "gpt":
			words[index] = "GPT"
		case "codex":
			words[index] = "Codex"
		default:
			runes := []rune(strings.ToLower(word))
			if len(runes) != 0 && unicode.IsLetter(runes[0]) {
				runes[0] = unicode.ToUpper(runes[0])
			}
			words[index] = string(runes)
		}
	}
	return strings.Join(words, " ")
}

func tokenWindowLabel(tokens int) string {
	switch {
	case tokens >= 1_000_000 && tokens%1_000_000 == 0:
		return strconv.Itoa(tokens/1_000_000) + "M"
	case tokens >= 1_000 && tokens%1_000 == 0:
		return strconv.Itoa(tokens/1_000) + "K"
	default:
		return strconv.Itoa(tokens)
	}
}

func generatedDescription(catalogDescription string, subscription credentials.Subscription, tier string, inputTokens int) string {
	description := strings.Join(strings.Fields(catalogDescription), " ")
	routing := "Routes to " + accountLabel(subscription) + " using " + tier + " mode with a " + tokenWindowLabel(inputTokens) + " input window."
	if description == "" {
		return routing
	}
	return description + " " + routing
}

func generatedExtendedDescription(catalogDescription string, subscription credentials.Subscription, tier string, inputTokens int) string {
	description := strings.Join(strings.Fields(catalogDescription), " ")
	routing := "Routes to " + accountLabel(subscription) + " using " + tier + " mode with the live " + tokenWindowLabel(inputTokens) + " context ceiling. [1m] is a Claude Code client hint; the proxy preserves the exact live ceiling."
	if window, trigger, ok := claudeCodeAutoCompactWindow(inputTokens); ok {
		routing += " Claude Code: run /autocompact " + strconv.Itoa(window) + " for an effective " + strconv.Itoa(trigger) +
			"-token trigger (15% reserve after its 20K compaction buffer)."
	}
	if description == "" {
		return routing
	}
	return description + " " + routing
}

func claudeCodeAutoCompactWindow(tokens int) (window int, trigger int, ok bool) {
	const compactionBuffer = 20_000
	trigger = tokens/100*85 + tokens%100*85/100
	window = trigger + compactionBuffer
	return window, trigger, window >= 100_000 && window <= 1_000_000 && window <= tokens
}

func modelOutputTokens(model codex.Model) int {
	if model.MaxOutputTokens > 0 {
		return model.MaxOutputTokens
	}
	return defaultMaxOutputTokens
}

func minimumInput(models []codex.Model) int {
	minimum := 0
	for _, model := range models {
		if model.MaxInputTokens > 0 && (minimum == 0 || model.MaxInputTokens < minimum) {
			minimum = model.MaxInputTokens
		}
	}
	return minimum
}

func minimumOutput(models []codex.Model) int {
	minimum := 0
	for _, model := range models {
		value := modelOutputTokens(model)
		if minimum == 0 || value < minimum {
			minimum = value
		}
	}
	return minimum
}

func everyMillion(models []codex.Model) bool {
	if len(models) == 0 {
		return false
	}
	for _, model := range models {
		if model.MaxContextTokens < 1_000_000 {
			return false
		}
	}
	return true
}

func everyImage(models []codex.Model) bool {
	if len(models) == 0 {
		return false
	}
	for _, model := range models {
		if !model.SupportsImage {
			return false
		}
	}
	return true
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func subscriptionPointer(value credentials.Subscription) *credentials.Subscription { return &value }

func copyCatalogs(input map[credentials.Subscription][]codex.Model) map[credentials.Subscription][]codex.Model {
	result := make(map[credentials.Subscription][]codex.Model, 2)
	for _, subscription := range subscriptions {
		models := input[subscription]
		if models == nil {
			continue
		}
		copied := make([]codex.Model, len(models))
		for index, model := range models {
			model.SupportedReasoningEfforts = append([]string(nil), model.SupportedReasoningEfforts...)
			copied[index] = model
		}
		result[subscription] = copied
	}
	return result
}

func catalogsEqual(left, right map[credentials.Subscription][]codex.Model) bool {
	for _, subscription := range subscriptions {
		a, b := left[subscription], right[subscription]
		if len(a) != len(b) {
			return false
		}
		for index := range a {
			if !modelEqual(a[index], b[index]) {
				return false
			}
		}
	}
	return true
}

// modelEqual compares every catalogue field; nil and empty effort lists are
// equal because publication copies normalize them.
func modelEqual(a, b codex.Model) bool {
	if len(a.SupportedReasoningEfforts) != len(b.SupportedReasoningEfforts) {
		return false
	}
	for index := range a.SupportedReasoningEfforts {
		if a.SupportedReasoningEfforts[index] != b.SupportedReasoningEfforts[index] {
			return false
		}
	}
	a.SupportedReasoningEfforts, b.SupportedReasoningEfforts = nil, nil
	return reflect.DeepEqual(a, b)
}
