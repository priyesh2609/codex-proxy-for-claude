package translate

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"github.com/tiktoken-go/tokenizer"
)

var (
	o200kOnce  sync.Once
	o200kCodec tokenizer.Codec
	o200kErr   error
)

func CountLocalTokens(request canonical.Request) (int64, error) {
	return CountLocalTokensWithContext(request, canonical.PipelineContext{Subscription: "pro", DropContinuity: true}, nil, nil)
}

func CountLocalTokensWithContext(request canonical.Request, context canonical.PipelineContext, store *SigStore, hmacKey []byte) (int64, error) {
	count, _, err := CountLocalTokensWithDiagnostics(request, context, store, hmacKey)
	return count, err
}

// CountLocalTokensWithDiagnostics returns the same bounded local estimate as
// CountLocalTokensWithContext plus whether signed thinking continuity could not
// be restored for the selected subscription.
func CountLocalTokensWithDiagnostics(request canonical.Request, context canonical.PipelineContext, store *SigStore, hmacKey []byte) (int64, bool, error) {
	names, err := buildToolNames(request.Tools)
	if err != nil {
		return 0, false, errors.New("invalid request")
	}
	input, continuityMiss, err := responseInput(request, names, context, store, hmacKey)
	if err != nil {
		return 0, false, err
	}
	tools := make([]responseTool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		tools = append(tools, responseTool{Type: "function", Name: names.forward[tool.Name], Description: tool.Description, Parameters: append(json.RawMessage(nil), tool.InputSchema...), Strict: true})
	}
	var instructions *string
	if len(request.System) != 0 {
		joined := strings.Join(request.System, "\n")
		instructions = &joined
	}
	prefix, err := json.Marshal(struct {
		Instructions *string        `json:"instructions,omitempty"`
		Input        []any          `json:"input"`
		Tools        []responseTool `json:"tools,omitempty"`
	}{Instructions: instructions, Input: input, Tools: tools})
	if err != nil {
		return 0, false, errors.New("encode token prefix")
	}
	o200kOnce.Do(func() { o200kCodec, o200kErr = tokenizer.Get(tokenizer.O200kBase) })
	if o200kErr != nil {
		return 0, false, errors.New("initialize o200k tokenizer")
	}
	count, err := o200kCodec.Count(string(prefix))
	if err != nil {
		return 0, false, errors.New("count local tokens")
	}
	if count < 1 && len(prefix) != 0 {
		count = 1
	}
	return int64(count), continuityMiss, nil
}

type providerTotalRecord struct {
	key     string
	total   int64
	expires time.Time
}

type ProviderTotalCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	entries    map[string]*list.Element
	lru        *list.List
}

func NewProviderTotalCache(ttl time.Duration, maxEntries int, now func() time.Time) (*ProviderTotalCache, error) {
	if ttl <= 0 || maxEntries < 1 {
		return nil, errors.New("invalid provider-total cache bounds")
	}
	if now == nil {
		now = time.Now
	}
	return &ProviderTotalCache{ttl: ttl, maxEntries: maxEntries, now: now, entries: make(map[string]*list.Element), lru: list.New()}, nil
}

func (cache *ProviderTotalCache) Remember(context canonical.PipelineContext, total int64) {
	key := providerTotalKey(context)
	if cache == nil || key == "" || total <= 0 {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := cache.now()
	cache.evictExpired(now)
	if existing := cache.entries[key]; existing != nil {
		record := existing.Value.(*providerTotalRecord)
		record.total = total
		record.expires = now.Add(cache.ttl)
		cache.lru.MoveToFront(existing)
	} else {
		element := cache.lru.PushFront(&providerTotalRecord{key: key, total: total, expires: now.Add(cache.ttl)})
		cache.entries[key] = element
	}
	for len(cache.entries) > cache.maxEntries {
		cache.remove(cache.lru.Back())
	}
}

func (cache *ProviderTotalCache) Estimate(context canonical.PipelineContext, local int64, options ScaleOptions) int64 {
	if local < 1 {
		local = 1
	}
	key := providerTotalKey(context)
	if cache != nil && key != "" {
		cache.mu.Lock()
		now := cache.now()
		cache.evictExpired(now)
		if element := cache.entries[key]; element != nil {
			local = element.Value.(*providerTotalRecord).total
			cache.lru.MoveToFront(element)
		}
		cache.mu.Unlock()
	}
	if strings.HasSuffix(options.RequestedModel, "[1m]") && options.Eligible {
		if options.MaxInputTokens > 0 {
			local = scaleMillion(local, options.MaxInputTokens)
		} else {
			notifyScaleSkipped(options)
		}
	}
	if local < 1 {
		return 1
	}
	return local
}

func providerTotalKey(context canonical.PipelineContext) string {
	if !validSubscription(context.Subscription) {
		return ""
	}
	if context.SessionID != "" {
		return context.Subscription + ":session:" + context.SessionID
	}
	digest := sha256.Sum256([]byte(context.KeyID))
	return context.Subscription + ":key:" + hex.EncodeToString(digest[:])[:12]
}

func (cache *ProviderTotalCache) evictExpired(now time.Time) {
	for element := cache.lru.Back(); element != nil; {
		previous := element.Prev()
		if !now.Before(element.Value.(*providerTotalRecord).expires) {
			cache.remove(element)
		}
		element = previous
	}
}

func (cache *ProviderTotalCache) remove(element *list.Element) {
	if element == nil {
		return
	}
	record := element.Value.(*providerTotalRecord)
	delete(cache.entries, record.key)
	cache.lru.Remove(element)
}
