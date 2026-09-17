package codex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

const MaxCatalogBytes = 2 << 20

type Model struct {
	ID                    string
	MaxInputTokens        int
	MaxOutputTokens       int
	MaxContextTokens      int
	DefaultReasoningLevel string
	UseResponsesLite      bool
	SupportsImage         bool
}

type Catalog struct {
	database *store.Store
	mu       sync.RWMutex
	models   map[credentials.Subscription][]Model
}

func NewCatalog(ctx context.Context, database *store.Store) (*Catalog, error) {
	if database == nil {
		return nil, errors.New("catalog store unavailable")
	}
	catalog := &Catalog{database: database, models: make(map[credentials.Subscription][]Model)}
	rows, err := database.QueryContext(ctx, `
SELECT subscription, model_id, max_input_tokens, max_output_tokens,
       max_context_tokens, default_reasoning_level, use_responses_lite, supports_image
FROM subscription_model_catalog
ORDER BY subscription, position`)
	if err != nil {
		return nil, errors.New("load model catalog")
	}
	defer rows.Close()
	for rows.Next() {
		var subscription credentials.Subscription
		var model Model
		if err := rows.Scan(&subscription, &model.ID, &model.MaxInputTokens, &model.MaxOutputTokens, &model.MaxContextTokens, &model.DefaultReasoningLevel, &model.UseResponsesLite, &model.SupportsImage); err != nil {
			return nil, errors.New("load model catalog")
		}
		if err := validateModel(model); err != nil {
			return nil, errors.New("load invalid model catalog")
		}
		catalog.models[subscription] = append(catalog.models[subscription], model)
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
	copyModels := append([]Model(nil), models...)
	seen := make(map[string]struct{}, len(copyModels))
	for _, model := range copyModels {
		if err := validateModel(model); err != nil {
			return err
		}
		if _, exists := seen[model.ID]; exists {
			return errors.New("duplicate catalog model")
		}
		seen[model.ID] = struct{}{}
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
		if _, err := tx.ExecContext(ctx, `
INSERT INTO subscription_model_catalog(
	  subscription, model_id, position, max_input_tokens, max_output_tokens,
	  max_context_tokens, default_reasoning_level, fetched_at, use_responses_lite, supports_image
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, subscription, model.ID, position, model.MaxInputTokens,
			model.MaxOutputTokens, model.MaxContextTokens, model.DefaultReasoningLevel, stamp, model.UseResponsesLite, model.SupportsImage); err != nil {
			return errors.New("replace model catalog")
		}
	}
	if err := tx.Commit(); err != nil {
		return errors.New("commit model catalog")
	}
	c.mu.Lock()
	c.models[subscription] = copyModels
	c.mu.Unlock()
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
	return append([]Model(nil), models...)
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
			Slug                  string   `json:"slug"`
			ContextWindow         int      `json:"context_window"`
			MaxContextWindow      int      `json:"max_context_window"`
			DefaultReasoningLevel string   `json:"default_reasoning_level"`
			UseResponsesLite      bool     `json:"use_responses_lite"`
			InputModalities       []string `json:"input_modalities"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &wire); err != nil || wire.Models == nil {
		return nil, errors.New("invalid catalog response")
	}
	models := make([]Model, 0, len(wire.Models))
	seen := make(map[string]struct{}, len(wire.Models))
	for _, item := range wire.Models {
		model := Model{
			ID:                    item.Slug,
			MaxInputTokens:        item.ContextWindow,
			MaxContextTokens:      item.MaxContextWindow,
			DefaultReasoningLevel: item.DefaultReasoningLevel,
			UseResponsesLite:      item.UseResponsesLite,
			SupportsImage:         containsString(item.InputModalities, "image"),
		}
		if err := validateModel(model); err != nil {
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

func validateModel(model Model) error {
	if strings.TrimSpace(model.ID) == "" || model.ID != strings.TrimSpace(model.ID) {
		return errors.New("catalog model id must not be blank")
	}
	if model.MaxInputTokens < 0 || model.MaxOutputTokens < 0 || model.MaxContextTokens < 0 {
		return errors.New("catalog token limits must be non-negative")
	}
	return nil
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
