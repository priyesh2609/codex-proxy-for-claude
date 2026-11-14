package codex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

const MaxCatalogBytes = 2 << 20

type Model struct {
	ID                          string
	MaxInputTokens              int
	MaxOutputTokens             int
	MaxContextTokens            int
	DefaultReasoningLevel       string
	UseResponsesLite            bool
	SupportsImage               bool
	DisplayName                 string
	Description                 string
	Visibility                  string
	SupportedReasoningEfforts   []string
	DefaultServiceTier          string
	HasPriorityServiceTier      bool
	HasFastSpeedTier            bool
	SupportsExperimentalContext bool
}

// CatalogPublication is one consistent, caller-owned view of both
// subscriptions' catalogues together with its monotonically increasing
// publication version.
type CatalogPublication struct {
	Version uint64
	Models  map[credentials.Subscription][]Model
}

type Catalog struct {
	database *store.Store
	mu       sync.RWMutex
	models   map[credentials.Subscription][]Model
	version  uint64

	// publishMu orders publications: each committed Replace swaps the models
	// and notifies subscribers before the next Replace can publish.
	publishMu   sync.Mutex
	subscribers map[uint64]func(CatalogPublication)
	nextID      uint64
}

func NewCatalog(ctx context.Context, database *store.Store) (*Catalog, error) {
	if database == nil {
		return nil, errors.New("catalog store unavailable")
	}
	catalog := &Catalog{database: database, models: make(map[credentials.Subscription][]Model)}
	rows, err := database.QueryContext(ctx, `
SELECT subscription, model_id, max_input_tokens, max_output_tokens,
       max_context_tokens, default_reasoning_level, use_responses_lite, supports_image,
       display_name, description, visibility, supported_reasoning_efforts,
       default_service_tier, has_priority_service_tier, has_fast_speed_tier,
       supports_experimental_context
FROM subscription_model_catalog
ORDER BY subscription, position`)
	if err != nil {
		return nil, errors.New("load model catalog")
	}
	defer rows.Close()
	for rows.Next() {
		var subscription credentials.Subscription
		var model Model
		var supportedReasoningEfforts string
		if err := rows.Scan(&subscription, &model.ID, &model.MaxInputTokens, &model.MaxOutputTokens, &model.MaxContextTokens, &model.DefaultReasoningLevel, &model.UseResponsesLite, &model.SupportsImage, &model.DisplayName, &model.Description, &model.Visibility, &supportedReasoningEfforts, &model.DefaultServiceTier, &model.HasPriorityServiceTier, &model.HasFastSpeedTier, &model.SupportsExperimentalContext); err != nil {
			return nil, errors.New("load model catalog")
		}
		if err := json.Unmarshal([]byte(supportedReasoningEfforts), &model.SupportedReasoningEfforts); err != nil {
			return nil, errors.New("load invalid model catalog")
		}
		if err := normalizeModel(&model); err != nil {
			return nil, errors.New("load invalid model catalog")
		}
		catalog.models[subscription] = append(catalog.models[subscription], cloneModel(model))
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("load model catalog")
	}
	return catalog, nil
}

func (c *Catalog) Replace(ctx context.Context, subscription credentials.Subscription, models []Model, fetchedAt time.Time) error {
	if !validSubscription(subscription) {
		return errors.New("unsupported catalog subscription")
	}
	copyModels := cloneModels(models)
	seen := make(map[string]struct{}, len(copyModels))
	for index := range copyModels {
		if err := normalizeModel(&copyModels[index]); err != nil {
			return err
		}
		if _, exists := seen[copyModels[index].ID]; exists {
			return errors.New("duplicate catalog model")
		}
		seen[copyModels[index].ID] = struct{}{}
	}
	tx, err := c.database.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return errors.New("begin catalog replacement")
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM subscription_model_catalog WHERE subscription = ?", subscription); err != nil {
		return errors.New("replace model catalog")
	}
	stamp := fetchedAt.UTC().Format(time.RFC3339Nano)
	for position, model := range copyModels {
		supportedReasoningEfforts, err := json.Marshal(model.SupportedReasoningEfforts)
		if err != nil {
			return errors.New("encode catalog reasoning efforts")
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO subscription_model_catalog(
	  subscription, model_id, position, max_input_tokens, max_output_tokens,
	  max_context_tokens, default_reasoning_level, fetched_at, use_responses_lite, supports_image,
	  display_name, description, visibility, supported_reasoning_efforts,
	  default_service_tier, has_priority_service_tier, has_fast_speed_tier,
	  supports_experimental_context
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, subscription, model.ID, position, model.MaxInputTokens,
			model.MaxOutputTokens, model.MaxContextTokens, model.DefaultReasoningLevel, stamp, model.UseResponsesLite, model.SupportsImage,
			model.DisplayName, model.Description, model.Visibility, string(supportedReasoningEfforts), model.DefaultServiceTier,
			model.HasPriorityServiceTier, model.HasFastSpeedTier, model.SupportsExperimentalContext); err != nil {
			return errors.New("replace model catalog")
		}
	}
	if err := tx.Commit(); err != nil {
		return errors.New("commit model catalog")
	}
	c.publishMu.Lock()
	defer c.publishMu.Unlock()
	c.mu.Lock()
	c.models[subscription] = cloneModels(copyModels)
	c.version++
	c.mu.Unlock()
	c.notifyLocked()
	return nil
}

func (c *Catalog) Models(subscription credentials.Subscription) []Model {
	if c == nil || !validSubscription(subscription) {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	models := c.models[subscription]
	if models == nil {
		return nil
	}
	return cloneModels(models)
}

func ParseCatalog(reader io.Reader) ([]Model, error) {
	if reader == nil {
		return nil, errors.New("catalog response unavailable")
	}
	limited := &boundedReader{reader: reader, remaining: MaxCatalogBytes + 1}
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, errors.New("read catalog response")
	}
	if len(data) > MaxCatalogBytes {
		return nil, errors.New("catalog response exceeds byte limit")
	}
	var wire struct {
		Models []struct {
			Slug                     string   `json:"slug"`
			ContextWindow            int      `json:"context_window"`
			MaxContextWindow         int      `json:"max_context_window"`
			DefaultReasoningLevel    string   `json:"default_reasoning_level"`
			UseResponsesLite         bool     `json:"use_responses_lite"`
			InputModalities          []string `json:"input_modalities"`
			DisplayName              string   `json:"display_name"`
			Description              string   `json:"description"`
			Visibility               string   `json:"visibility"`
			SupportedReasoningLevels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			DefaultServiceTier string `json:"default_service_tier"`
			ServiceTiers       []struct {
				ID string `json:"id"`
			} `json:"service_tiers"`
			AdditionalSpeedTiers        []string `json:"additional_speed_tiers"`
			SupportsExperimentalContext bool     `json:"supports_experimental_context"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &wire); err != nil || wire.Models == nil {
		return nil, errors.New("invalid catalog response")
	}
	models := make([]Model, 0, len(wire.Models))
	seen := make(map[string]struct{}, len(wire.Models))
	for _, item := range wire.Models {
		supportedReasoningEfforts := make([]string, 0, len(item.SupportedReasoningLevels))
		for _, level := range item.SupportedReasoningLevels {
			supportedReasoningEfforts = append(supportedReasoningEfforts, level.Effort)
		}
		model := Model{
			ID:                          item.Slug,
			MaxInputTokens:              item.ContextWindow,
			MaxContextTokens:            item.MaxContextWindow,
			DefaultReasoningLevel:       item.DefaultReasoningLevel,
			UseResponsesLite:            item.UseResponsesLite,
			SupportsImage:               containsString(item.InputModalities, "image"),
			DisplayName:                 item.DisplayName,
			Description:                 item.Description,
			Visibility:                  item.Visibility,
			SupportedReasoningEfforts:   supportedReasoningEfforts,
			DefaultServiceTier:          item.DefaultServiceTier,
			HasPriorityServiceTier:      hasServiceTier(item.ServiceTiers, "priority"),
			HasFastSpeedTier:            containsString(item.AdditionalSpeedTiers, "fast"),
			SupportsExperimentalContext: item.SupportsExperimentalContext,
		}
		if err := normalizeModel(&model); err != nil {
			return nil, err
		}
		if _, exists := seen[model.ID]; exists {
			return nil, errors.New("duplicate catalog model")
		}
		seen[model.ID] = struct{}{}
		models = append(models, model)
	}
	return models, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func hasServiceTier(values []struct {
	ID string `json:"id"`
}, want string) bool {
	for _, value := range values {
		if value.ID == want {
			return true
		}
	}
	return false
}

func normalizeModel(model *Model) error {
	if strings.TrimSpace(model.ID) == "" || model.ID != strings.TrimSpace(model.ID) {
		return errors.New("catalog model id must not be blank")
	}
	if model.MaxInputTokens < 0 || model.MaxOutputTokens < 0 || model.MaxContextTokens < 0 {
		return errors.New("catalog token limits must be non-negative")
	}
	seenEfforts := make(map[string]struct{}, len(model.SupportedReasoningEfforts))
	normalizedEfforts := make([]string, 0, len(model.SupportedReasoningEfforts))
	for _, effort := range model.SupportedReasoningEfforts {
		if !knownReasoningEffort(effort) || effort != strings.TrimSpace(effort) {
			return errors.New("catalog supported reasoning effort is invalid")
		}
		if _, exists := seenEfforts[effort]; exists {
			continue
		}
		seenEfforts[effort] = struct{}{}
		normalizedEfforts = append(normalizedEfforts, effort)
	}
	model.SupportedReasoningEfforts = normalizedEfforts
	return nil
}

func knownReasoningEffort(effort string) bool {
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	default:
		return false
	}
}

func cloneModels(models []Model) []Model {
	if models == nil {
		return nil
	}
	copyModels := make([]Model, len(models))
	for i, model := range models {
		copyModels[i] = cloneModel(model)
	}
	return copyModels
}

func cloneModel(model Model) Model {
	model.SupportedReasoningEfforts = append([]string(nil), model.SupportedReasoningEfforts...)
	return model
}

func validSubscription(subscription credentials.Subscription) bool {
	return subscription == credentials.Pro || subscription == credentials.Enterprise
}

type boundedReader struct {
	reader    io.Reader
	remaining int
}

func (r *boundedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if len(p) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= n
	return n, err
}

// Publication returns one consistent caller-owned view of both
// subscriptions' catalogues and the version that produced it. Consumers such
// as the model registry validate and rebuild from the pair as a whole.
func (c *Catalog) Publication() CatalogPublication {
	if c == nil {
		return CatalogPublication{Models: map[credentials.Subscription][]Model{}}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	models := make(map[credentials.Subscription][]Model, 2)
	for _, subscription := range []credentials.Subscription{credentials.Pro, credentials.Enterprise} {
		if current := c.models[subscription]; current != nil {
			models[subscription] = cloneModels(current)
		}
	}
	return CatalogPublication{Version: c.version, Models: models}
}

// Subscribe registers fn to receive every later publication, in version
// order, after its Replace commits. fn must not call Replace. The returned
// function unsubscribes.
func (c *Catalog) Subscribe(fn func(CatalogPublication)) func() {
	if c == nil || fn == nil {
		return func() {}
	}
	c.publishMu.Lock()
	defer c.publishMu.Unlock()
	if c.subscribers == nil {
		c.subscribers = make(map[uint64]func(CatalogPublication))
	}
	c.nextID++
	id := c.nextID
	c.subscribers[id] = fn
	return func() {
		c.publishMu.Lock()
		defer c.publishMu.Unlock()
		delete(c.subscribers, id)
	}
}

func (c *Catalog) notifyLocked() {
	if len(c.subscribers) == 0 {
		return
	}
	ids := make([]uint64, 0, len(c.subscribers))
	for id := range c.subscribers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		c.subscribers[id](c.Publication())
	}
}
