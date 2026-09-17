package credentials

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/store"
)

func TestImportEncryptsAtRestBindsSubscriptionAndLeavesSourceUntouched(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}

	authBytes, access := authDocument(t, "pro", nil)
	source := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(source, authBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	status, err := manager.ImportFile(ctx, Pro, source)
	if err != nil {
		t.Fatal(err)
	}
	if status.Subscription != Pro || status.Generation != 1 || status.Status != StatusOK || status.Plan != "pro" {
		t.Fatalf("unexpected imported status: subscription=%s generation=%d status=%s plan=%s", status.Subscription, status.Generation, status.Status, status.Plan)
	}
	statuses, err := manager.Statuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.AccountFingerprint == "" || status.AccountFingerprint != statuses[0].AccountFingerprint {
		t.Fatal("import and status returned inconsistent masked account fingerprints")
	}
	after, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() || before.Size() != after.Size() {
		t.Fatal("source file metadata changed")
	}
	gotSource, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotSource, authBytes) {
		t.Fatal("source file contents changed")
	}

	var nonce, ciphertext []byte
	if err := database.QueryRowContext(ctx, "SELECT nonce, ciphertext FROM encrypted_credentials WHERE subscription = 'pro'").Scan(&nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(nonce, access) || bytes.Contains(ciphertext, access) {
		t.Fatal("encrypted row contains plaintext credential material")
	}
	snapshot, err := manager.Snapshot(ctx, Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Destroy()
	if !bytes.Equal(snapshot.AccessToken, access) || snapshot.Generation != 1 {
		t.Fatal("decrypted snapshot differs from imported credential")
	}
	if fmt.Sprint(*snapshot) != "[REDACTED_CREDENTIAL]" || fmt.Sprintf("%#v", *snapshot) != "[REDACTED_CREDENTIAL]" {
		t.Fatal("credential value formatting disclosed plaintext")
	}

	otherDigest := randomBytes(t, 32)
	otherFingerprint := randomBytes(t, 32)
	if _, err := database.ExecContext(ctx, `
INSERT INTO encrypted_credentials(
  subscription, envelope_version, schema_version, nonce, ciphertext,
  source_digest, account_fingerprint, plan, status, generation, created_at, updated_at
)
SELECT 'enterprise', envelope_version, schema_version, nonce, ciphertext,
  ?, ?, plan, status, generation, created_at, updated_at
FROM encrypted_credentials WHERE subscription = 'pro'`, otherDigest, otherFingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Snapshot(ctx, Enterprise); err == nil {
		t.Fatal("ciphertext transplanted to sibling subscription decrypted")
	}
}

func TestImportRejectsDuplicateBytesAndSiblingAccountAtomically(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}

	first, _ := authDocument(t, "pro", nil)
	firstPath := writeSource(t, first)
	if _, err := manager.ImportFile(ctx, Pro, firstPath); err != nil {
		t.Fatal(err)
	}
	before, err := manager.Snapshot(ctx, Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Destroy()

	if _, err := manager.ImportFile(ctx, Pro, firstPath); !errors.Is(err, ErrDuplicateCredential) {
		t.Fatalf("identical source error = %v, want duplicate credential", err)
	}
	sameAccount, _ := authDocument(t, "business", before.AccountID)
	if _, err := manager.ImportFile(ctx, Enterprise, writeSource(t, sameAccount)); !errors.Is(err, ErrDuplicateCredential) {
		t.Fatalf("sibling account error = %v, want duplicate credential", err)
	}
	after, err := manager.Snapshot(ctx, Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if after.Generation != before.Generation || !bytes.Equal(after.AccessToken, before.AccessToken) {
		t.Fatal("failed import changed the previous credential")
	}
	if _, err := manager.Snapshot(ctx, Enterprise); !errors.Is(err, ErrNotImported) {
		t.Fatalf("failed sibling import left a credential row: %v", err)
	}
}

func TestKeyFileIsStrictAndExistingRowsFailClosed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ImportFile(ctx, Pro, writeSourceFromPlan(t, "pro")); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, KeyFileName)
	info, err := os.Lstat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 32 {
		t.Fatalf("key metadata mode=%v size=%d", info.Mode(), info.Size())
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(keyPath, 0o640); err != nil {
		t.Fatal(err)
	}
	database = openStore(t, dir)
	if _, err := Open(ctx, database, dir); err == nil {
		t.Fatal("group-readable key was accepted")
	}
	_ = database.Close()
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, randomBytes(t, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	database = openStore(t, dir)
	if _, err := Open(ctx, database, dir); err == nil {
		t.Fatal("wrong key opened an existing encrypted store")
	}
	_ = database.Close()
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	database = openStore(t, dir)
	if _, err := Open(ctx, database, dir); err == nil {
		t.Fatal("missing key opened an existing encrypted store")
	}
	_ = database.Close()
}

func TestKeyFileRejectsSymlinkWrongLengthAndConcurrentInitializersConverge(t *testing.T) {
	ctx := context.Background()

	for name, prepare := range map[string]func(t *testing.T, dir string){
		"symlink": func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, randomBytes(t, 32), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, KeyFileName)); err != nil {
				t.Fatal(err)
			}
		},
		"wrong length": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, KeyFileName), randomBytes(t, 31), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			database := openStore(t, dir)
			prepare(t, dir)
			if _, err := Open(ctx, database, dir); err == nil {
				t.Fatal("invalid key file was accepted")
			}
		})
	}

	dir := t.TempDir()
	database := openStore(t, dir)
	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := Open(ctx, database, dir)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent initializer failed: %v", err)
		}
	}
	key, err := os.ReadFile(filepath.Join(dir, KeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("concurrent key length = %d", len(key))
	}
}

func TestRefreshLockIsPerSubscriptionContextAwareAndStrict(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first := openStore(t, dir)
	firstManager, err := Open(ctx, first, dir)
	if err != nil {
		t.Fatal(err)
	}
	second := openStore(t, dir)
	secondManager, err := Open(ctx, second, dir)
	if err != nil {
		t.Fatal(err)
	}

	locked := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- firstManager.WithRefreshLock(ctx, Pro, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := secondManager.WithRefreshLock(deadline, Pro, func() error {
		t.Fatal("same-subscription refresh lock entered while already held")
		return nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled refresh lock error = %v, want deadline exceeded", err)
	}
	if err := secondManager.WithRefreshLock(ctx, Enterprise, func() error { return nil }); err != nil {
		t.Fatalf("Pro refresh lock blocked Enterprise: %v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}

	for _, subscription := range []Subscription{Pro, Enterprise} {
		info, err := os.Lstat(filepath.Join(dir, refreshLockName(subscription)))
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s refresh lock mode = %v, want regular 0600", subscription, info.Mode())
		}
	}
}

func TestRefreshLockRejectsUnsafeFiles(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, path string){
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"group readable": func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			database := openStore(t, dir)
			manager, err := Open(ctx, database, dir)
			if err != nil {
				t.Fatal(err)
			}
			prepare(t, filepath.Join(dir, refreshLockName(Pro)))
			if err := manager.WithRefreshLock(ctx, Pro, func() error { return nil }); err == nil {
				t.Fatal("unsafe refresh lock was accepted")
			}
		})
	}
}

func TestCorruptCiphertextFailsSnapshotAndStartupWithoutPlaintextErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}
	document, access := authDocument(t, "pro", nil)
	if _, err := manager.ImportFile(ctx, Pro, writeSource(t, document)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, "UPDATE encrypted_credentials SET ciphertext = ? WHERE subscription = 'pro'", randomBytes(t, 48)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Snapshot(ctx, Pro); err == nil {
		t.Fatal("corrupt ciphertext decrypted")
	} else if bytes.Contains([]byte(err.Error()), access) {
		t.Fatal("decryption error disclosed credential material")
	}
	if _, err := Open(ctx, database, dir); err == nil {
		t.Fatal("startup accepted corrupt ciphertext")
	}
}

func TestImportDropsUnsafePlanMetadataFromMaskedStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}
	document, _ := authDocument(t, "pro\ninjected", nil)
	status, err := manager.ImportFile(ctx, Pro, writeSource(t, document))
	if err != nil {
		t.Fatal(err)
	}
	if status.Plan != "" {
		t.Fatal("unsafe plan metadata reached operator status")
	}
}

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func writeSourceFromPlan(t *testing.T, plan string) string {
	t.Helper()
	document, _ := authDocument(t, plan, nil)
	return writeSource(t, document)
}

func writeSource(t *testing.T, document []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func authDocument(t *testing.T, plan string, accountOverride []byte) ([]byte, []byte) {
	t.Helper()
	access := randomBytes(t, 32)
	refresh := randomBytes(t, 32)
	account := accountOverride
	if account == nil {
		account = []byte(base64.RawURLEncoding.EncodeToString(randomBytes(t, 24)))
	}
	claims, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": plan},
	})
	if err != nil {
		t.Fatal(err)
	}
	idToken := []byte("x." + base64.RawURLEncoding.EncodeToString(claims) + ".y")
	document, err := json.Marshal(struct {
		Mode   string  `json:"auth_mode"`
		APIKey *string `json:"OPENAI_API_KEY"`
		Tokens struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			ID      string `json:"id_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
		LastRefresh string `json:"last_refresh"`
	}{
		Mode: "chatgpt",
		Tokens: struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			ID      string `json:"id_token"`
			Account string `json:"account_id"`
		}{
			Access:  base64.RawURLEncoding.EncodeToString(access),
			Refresh: base64.RawURLEncoding.EncodeToString(refresh),
			ID:      string(idToken),
			Account: string(account),
		},
		LastRefresh: "2026-09-17T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	return document, []byte(base64.RawURLEncoding.EncodeToString(access))
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return value
}
