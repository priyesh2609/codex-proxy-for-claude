package translate

import (
	"container/list"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

const (
	DefaultSigStoreMaxEntries = 2048
	DefaultSigStoreMaxBytes   = 64 << 20
	MaxEncryptedBlobBytes     = 2 << 20
)

type SigStoreOptions struct {
	MaxEntries    int
	MaxEntryBytes int
	MaxTotalBytes int
	Now           func() time.Time
}

type sigRecord struct {
	signature    string
	subscription string
	encrypted    []byte
	expires      time.Time
}

type SigStore struct {
	mu            sync.Mutex
	ttl           time.Duration
	maxEntries    int
	maxEntryBytes int
	maxTotalBytes int
	totalBytes    int
	now           func() time.Time
	entries       map[string]*list.Element
	lru           *list.List
}

func NewSigStore(ttl time.Duration, options SigStoreOptions) (*SigStore, error) {
	if ttl <= 0 {
		return nil, errors.New("continuity TTL must be positive")
	}
	if options.MaxEntries == 0 {
		options.MaxEntries = DefaultSigStoreMaxEntries
	}
	if options.MaxEntryBytes == 0 {
		options.MaxEntryBytes = MaxEncryptedBlobBytes
	}
	if options.MaxTotalBytes == 0 {
		options.MaxTotalBytes = DefaultSigStoreMaxBytes
	}
	if options.MaxEntries < 1 || options.MaxEntryBytes < 1 || options.MaxEntryBytes > MaxEncryptedBlobBytes || options.MaxTotalBytes < 1 {
		return nil, errors.New("invalid continuity store bounds")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &SigStore{
		ttl: ttl, maxEntries: options.MaxEntries, maxEntryBytes: options.MaxEntryBytes,
		maxTotalBytes: options.MaxTotalBytes, now: options.Now,
		entries: make(map[string]*list.Element), lru: list.New(),
	}, nil
}

func MintSignature(subscription string, encrypted, key []byte) string {
	if !validSubscription(subscription) || len(encrypted) == 0 || len(key) < 32 {
		return ""
	}
	digest := sha256.Sum256(encrypted)
	payload := []byte(subscription + ":" + hex.EncodeToString(digest[:]))
	return HMACSHA256Hex(key, payload)
}

func HMACSHA256Hex(key, payload []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func (store *SigStore) Store(subscription string, encrypted, key []byte) (string, bool) {
	if store == nil || len(encrypted) == 0 || len(encrypted) > store.maxEntryBytes {
		return "", false
	}
	signature := MintSignature(subscription, encrypted, key)
	if signature == "" {
		return "", false
	}
	copyEncrypted := append([]byte(nil), encrypted...)
	store.mu.Lock()
	defer store.mu.Unlock()
	now := store.now()
	store.evictExpired(now)
	if existing := store.entries[signature]; existing != nil {
		record := existing.Value.(*sigRecord)
		store.totalBytes -= len(record.encrypted)
		zero(record.encrypted)
		record.subscription = subscription
		record.encrypted = copyEncrypted
		record.expires = now.Add(store.ttl)
		store.totalBytes += len(copyEncrypted)
		store.lru.MoveToFront(existing)
	} else {
		record := &sigRecord{signature: signature, subscription: subscription, encrypted: copyEncrypted, expires: now.Add(store.ttl)}
		element := store.lru.PushFront(record)
		store.entries[signature] = element
		store.totalBytes += len(copyEncrypted)
	}
	store.evictOverLimit()
	if store.entries[signature] == nil {
		return "", false
	}
	return signature, true
}

func (store *SigStore) Lookup(signature, subscription string, key []byte, drop bool) ([]byte, bool) {
	if store == nil || drop || !validSignature(signature) || !validSubscription(subscription) || len(key) < 32 {
		return nil, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	now := store.now()
	store.evictExpired(now)
	element := store.entries[signature]
	if element == nil {
		return nil, false
	}
	record := element.Value.(*sigRecord)
	if record.subscription != subscription {
		return nil, false
	}
	want := MintSignature(subscription, record.encrypted, key)
	if !hmac.Equal([]byte(signature), []byte(want)) {
		return nil, false
	}
	store.lru.MoveToFront(element)
	return append([]byte(nil), record.encrypted...), true
}

func (store *SigStore) evictExpired(now time.Time) {
	for element := store.lru.Back(); element != nil; {
		previous := element.Prev()
		record := element.Value.(*sigRecord)
		if !now.Before(record.expires) {
			store.remove(element)
		}
		element = previous
	}
}

func (store *SigStore) evictOverLimit() {
	for len(store.entries) > store.maxEntries || store.totalBytes > store.maxTotalBytes {
		element := store.lru.Back()
		if element == nil {
			return
		}
		store.remove(element)
	}
}

func (store *SigStore) remove(element *list.Element) {
	record := element.Value.(*sigRecord)
	delete(store.entries, record.signature)
	store.lru.Remove(element)
	store.totalBytes -= len(record.encrypted)
	zero(record.encrypted)
}

func validSignature(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || hex.EncodeToString(decoded) != value {
		return false
	}
	zero(decoded)
	return true
}

func validSubscription(value string) bool { return value == "pro" || value == "enterprise" }

func zero(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
