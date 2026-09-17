package translate_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/translate"
)

func TestSigStoreTTLCountLRUAndByteBounds(t *testing.T) {
	now := time.Unix(1, 0)
	store, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{
		MaxEntries: 2, MaxEntryBytes: 4, MaxTotalBytes: 6, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{1}, 32)
	a, ok := store.Store("pro", []byte("aaa"), key)
	if !ok {
		t.Fatal("store a failed")
	}
	b, ok := store.Store("pro", []byte("bbb"), key)
	if !ok {
		t.Fatal("store b failed")
	}
	if _, ok := store.Lookup(a, "pro", key, false); !ok {
		t.Fatal("lookup a failed")
	}
	c, ok := store.Store("pro", []byte("cc"), key)
	if !ok {
		t.Fatal("store c failed")
	}
	if _, ok := store.Lookup(b, "pro", key, false); ok {
		t.Fatal("least recently used entry survived")
	}
	if _, ok := store.Store("pro", []byte("oversize"), key); ok {
		t.Fatal("oversize entry accepted")
	}
	if _, ok := store.Lookup(c, "enterprise", key, false); ok {
		t.Fatal("wrong subscription restored blob")
	}
	if _, ok := store.Lookup(c, "pro", key, true); ok {
		t.Fatal("drop continuity was ignored")
	}
	if _, ok := store.Lookup(c, "pro", bytes.Repeat([]byte{2}, 32), false); ok {
		t.Fatal("wrong HMAC key restored blob")
	}
	now = now.Add(time.Minute)
	if _, ok := store.Lookup(a, "pro", key, false); ok {
		t.Fatal("expired entry survived")
	}
}

func TestSigStoreConcurrentAccess(t *testing.T) {
	store, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{MaxEntries: 1000, MaxTotalBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{3}, 32)
	var group sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for iteration := 0; iteration < 100; iteration++ {
				signature, ok := store.Store("pro", []byte("blob"), key)
				if !ok {
					t.Error("store failed")
					return
				}
				blob, ok := store.Lookup(signature, "pro", key, false)
				if !ok || string(blob) != "blob" {
					t.Error("lookup failed")
					return
				}
			}
		}()
	}
	group.Wait()
}

func TestLoadSignatureKeyCreatesReusesAndPersistsEnvironmentKey(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envKey := bytes.Repeat([]byte{8}, 48)
	result := translate.LoadSignatureKey(dataDir, base64.StdEncoding.EncodeToString(envKey))
	if result.Warning != "" || !bytes.Equal(result.Key, envKey) {
		t.Fatalf("environment key load failed: %#v", result)
	}
	path := filepath.Join(dataDir, translate.SignatureKeyFileName)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		t.Fatalf("signature key mode/type=%v", info.Mode())
	}
	result = translate.LoadSignatureKey(dataDir, "")
	if result.Warning != "" || !bytes.Equal(result.Key, envKey) {
		t.Fatalf("signature key reuse failed: %#v", result)
	}
}

func TestLoadSignatureKeyFailsOpenWithoutEphemeralReplacement(t *testing.T) {
	for _, setup := range []func(string) error{
		func(dir string) error { return os.Chmod(dir, 0o755) },
		func(dir string) error {
			return os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, translate.SignatureKeyFileName))
		},
		func(dir string) error {
			return os.WriteFile(filepath.Join(dir, translate.SignatureKeyFileName), []byte("short"), 0o600)
		},
	} {
		dataDir := t.TempDir()
		if err := os.Chmod(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := setup(dataDir); err != nil {
			t.Fatal(err)
		}
		result := translate.LoadSignatureKey(dataDir, "")
		if len(result.Key) != 0 || result.Warning == "" {
			t.Fatalf("unsafe key load result: %#v", result)
		}
	}
}

func TestLoadSignatureKeyDoesNotOverwriteDifferentValidKey(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	first := bytes.Repeat([]byte{1}, 32)
	second := bytes.Repeat([]byte{2}, 32)
	if got := translate.LoadSignatureKey(dataDir, base64.StdEncoding.EncodeToString(first)); len(got.Key) == 0 {
		t.Fatal(got.Warning)
	}
	got := translate.LoadSignatureKey(dataDir, base64.StdEncoding.EncodeToString(second))
	if len(got.Key) != 0 || got.Warning == "" {
		t.Fatalf("different environment key overwrote existing key: %#v", got)
	}
	contents, err := os.ReadFile(filepath.Join(dataDir, translate.SignatureKeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, first) {
		t.Fatal("persistent key changed")
	}
}

func TestSignatureKeyResultFormattingIsRedacted(t *testing.T) {
	result := translate.SignatureKeyResult{Key: []byte("signature-key-secret")}
	if strings.Contains(result.String(), "signature-key-secret") || strings.Contains(result.GoString(), "signature-key-secret") {
		t.Fatal("signature key formatting exposed key bytes")
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `"[REDACTED_SIGNATURE_KEY]"` {
		t.Fatalf("signature key JSON exposed key bytes: %s", encoded)
	}
}
