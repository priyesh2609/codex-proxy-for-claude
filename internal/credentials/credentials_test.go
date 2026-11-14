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
	"reflect"
	"strings"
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

func TestImportToleratesAdditiveCodexAuthFieldsAndPersistsOnlyTokens(t *testing.T) {
	for _, shape := range []struct {
		name   string
		mutate func(string) string
	}{
		{"codex 0.165 shape", nil},
		{"api key absent", func(document string) string {
			return strings.Replace(document, `"OPENAI_API_KEY": null,`, "", 1)
		}},
		{"unused last_refresh changes type", func(document string) string {
			return strings.Replace(document, `"2026-11-01T00:00:00.000000Z"`, `{"at": 1793491200}`, 1)
		}},
		// The folded duplicate check covers only the top level and tokens, the
		// two objects decoded into struct fields. These keep importing.
		{"tokens key differs in case", func(document string) string {
			return strings.Replace(document, `"tokens": {`, `"Tokens": {`, 1)
		}},
		{"case-variant keys inside an unknown member", func(document string) string {
			return strings.Replace(document, `{"version": "0.165.0"}`, `{"version": "0.165.0", "Version": "0.166.0"}`, 1)
		}},
		{"case-variant unknown keys inside an ignored top-level member", func(document string) string {
			return strings.Replace(document, `{"nested": "value"}`, `{"nested": "value", "NESTED": "other"}`, 1)
		}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			database := openStore(t, dir)
			manager, err := Open(ctx, database, dir)
			if err != nil {
				t.Fatal(err)
			}
			tokens := newCodexAuthTokens(t)
			document := codex0165Document(tokens)
			if shape.mutate != nil {
				mutated := shape.mutate(document)
				if mutated == document {
					t.Fatal("fixture mutation did not apply")
				}
				document = mutated
			}
			source := writeSource(t, []byte(document))

			status, err := manager.ImportFile(ctx, Pro, source)
			if err != nil {
				t.Fatalf("import of additive Codex auth fields failed: %v", err)
			}
			if status.Subscription != Pro || status.Status != StatusOK || status.Plan != "pro" || status.Generation != 1 {
				t.Fatalf("unexpected imported status: subscription=%s status=%s plan=%s generation=%d", status.Subscription, status.Status, status.Plan, status.Generation)
			}
			if strings.Contains(fmt.Sprintf("%+v", status), "synthetic") {
				t.Fatal("import status echoed an additive auth field")
			}
			gotSource, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotSource) != document {
				t.Fatal("source file contents changed")
			}

			snapshot, err := manager.Snapshot(ctx, Pro)
			if err != nil {
				t.Fatal(err)
			}
			defer snapshot.Destroy()
			if string(snapshot.AccessToken) != tokens.access || string(snapshot.RefreshToken) != tokens.refresh ||
				string(snapshot.IDToken) != tokens.id || string(snapshot.AccountID) != tokens.account {
				t.Fatal("decrypted snapshot differs from the four imported token fields")
			}

			var envelope, schema int
			var nonce, ciphertext []byte
			if err := database.QueryRowContext(ctx, "SELECT envelope_version, schema_version, nonce, ciphertext FROM encrypted_credentials WHERE subscription = 'pro'").Scan(&envelope, &schema, &nonce, &ciphertext); err != nil {
				t.Fatal(err)
			}
			plaintext, err := manager.decrypt(Pro, envelope, schema, nonce, ciphertext)
			if err != nil {
				t.Fatal(err)
			}
			defer zero(plaintext)
			var stored map[string]json.RawMessage
			if err := json.Unmarshal(plaintext, &stored); err != nil {
				t.Fatal(err)
			}
			if len(stored) != 4 {
				t.Fatalf("stored payload has %d members, want exactly the four token fields", len(stored))
			}
			for _, field := range []string{"access_token", "refresh_token", "id_token", "account_id"} {
				if _, ok := stored[field]; !ok {
					t.Fatalf("stored payload is missing %s", field)
				}
			}
			for _, leaked := range []string{"login_owner_id", "oauth_provenance", "synthetic_future_field", "last_refresh", syntheticLoginOwnerMarker, syntheticProvenanceMarker, syntheticFutureMarker} {
				if bytes.Contains(plaintext, []byte(leaked)) {
					t.Fatalf("stored payload persisted additive auth content %q", leaked)
				}
			}
		})
	}
}

func TestImportStillRejectsUnsafeCodexAuthShapes(t *testing.T) {
	ctx := context.Background()
	tokens := newCodexAuthTokens(t)
	base := codex0165Document(tokens)

	type mutation struct{ name, from, to string }
	mutations := []mutation{
		{"wrong auth_mode", `"auth_mode": "chatgpt"`, `"auth_mode": "apikey"`},
		{"auth_mode differs in case", `"auth_mode": "chatgpt"`, `"auth_mode": "ChatGPT"`},
		{"auth_mode missing", `"auth_mode": "chatgpt",`, ``},
		{"auth_mode null", `"auth_mode": "chatgpt"`, `"auth_mode": null`},
		{"auth_mode not a string", `"auth_mode": "chatgpt"`, `"auth_mode": 1`},
		{"api key present", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-synthetic-not-a-key"`},
		{"api key empty string", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": ""`},
		{"api key object", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": {}`},
		{"api key false", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": false`},
		{"duplicate top-level key", `"auth_mode": "chatgpt",`, `"auth_mode": "chatgpt", "auth_mode": "chatgpt",`},
		{"duplicate api key hiding a value", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-synthetic-not-a-key", "OPENAI_API_KEY": null`},
		{"duplicate tokens object", `"last_refresh":`, `"tokens": {}, "last_refresh":`},
		{"duplicate token key", `"refresh_token": "` + tokens.refresh + `",`, `"refresh_token": "` + tokens.refresh + `", "refresh_token": "` + tokens.refresh + `",`},
		{"duplicate login_owner_id", `"login_owner_id": "`, `"login_owner_id": "other", "login_owner_id": "`},
		{"duplicate key inside oauth_provenance", `{"version": "0.165.0"}`, `{"version": "0.165.0", "version": "0.166.0"}`},
		{"duplicate key inside unknown top-level field", `{"nested": "value"}`, `{"nested": "value", "nested": "other"}`},
		// encoding/json matches member names to struct fields with Unicode
		// case folding, so a later case-variant key overwrites the field an
		// earlier key set. Each case below imported before the folded
		// duplicate check existed.
		{"api key hidden by lower-case duplicate", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-synthetic-not-a-key", "openai_api_key": null`},
		{"api key hidden by Kelvin-sign duplicate", `"OPENAI_API_KEY": null`, "\"OPENAI_API_KEY\": \"sk-synthetic-not-a-key\", \"OPENAI_API_KEY\": null"},
		{"api key hidden by escaped Kelvin-sign duplicate", `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-synthetic-not-a-key", "OPENAI_API_KEY": null`},
		{"auth_mode overridden by case-variant duplicate", `"auth_mode": "chatgpt"`, `"auth_mode": "apikey", "Auth_Mode": "chatgpt"`},
		{"tokens overridden by upper-case duplicate", `"last_refresh":`, `"TOKENS": {"access_token": "a2"}, "last_refresh":`},
		{"token key overridden by case-variant duplicate", `"access_token": "` + tokens.access + `",`, `"access_token": "` + tokens.access + `", "ACCESS_TOKEN": "a2",`},
		{"token key overridden by Kelvin-sign duplicate", `"access_token": "` + tokens.access + `",`, `"access_token": "` + tokens.access + `", "access_toKen": "a2",`},
		{"token key overridden by long-s duplicate", `"access_token": "` + tokens.access + `",`, "\"access_token\": \"" + tokens.access + "\", \"acceſſ_token\": \"a2\","},
		{"case-variant duplicate inside case-variant tokens key", `"tokens": {`, `"Tokens": {"Refresh_Token": "r2",`},
	}
	for _, token := range []struct{ name, value string }{
		{"access_token", tokens.access},
		{"refresh_token", tokens.refresh},
		{"id_token", tokens.id},
		{"account_id", tokens.account},
	} {
		field := `"` + token.name + `": "` + token.value + `"`
		mutations = append(mutations,
			mutation{token.name + " missing", field + ",", ""},
			mutation{token.name + " empty", field, `"` + token.name + `": ""`},
			mutation{token.name + " whitespace only", field, `"` + token.name + `": "  "`},
			mutation{token.name + " contains space", field, `"` + token.name + `": "` + token.value + ` x"`},
			mutation{token.name + " contains tab", field, `"` + token.name + `": "` + token.value + `\tx"`},
			mutation{token.name + " contains newline", field, `"` + token.name + `": "` + token.value + `\nx"`},
			mutation{token.name + " contains carriage return", field, `"` + token.name + `": "` + token.value + `\rx"`},
			mutation{token.name + " not a string", field, `"` + token.name + `": 12345`},
			mutation{token.name + " null", field, `"` + token.name + `": null`},
		)
	}
	documents := make(map[string]string, len(mutations)+9)
	for _, m := range mutations {
		mutated := strings.Replace(base, m.from, m.to, 1)
		if mutated == base {
			t.Fatalf("%s: fixture mutation did not apply", m.name)
		}
		documents[m.name] = mutated
	}
	documents["top-level array"] = "[" + base + "]"
	documents["top-level null"] = "null"
	documents["tokens null"] = `{"auth_mode": "chatgpt", "OPENAI_API_KEY": null, "tokens": null}`
	documents["tokens array"] = `{"auth_mode": "chatgpt", "OPENAI_API_KEY": null, "tokens": []}`
	documents["tokens missing"] = `{"auth_mode": "chatgpt", "OPENAI_API_KEY": null}`
	documents["trailing value"] = base + " {}"
	documents["trailing garbage"] = base + "x"
	documents["truncated"] = base[:len(base)-1]
	documents["empty"] = ""

	secrets := []string{tokens.access, tokens.refresh, tokens.id, tokens.account}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			database := openStore(t, dir)
			manager, err := Open(ctx, database, dir)
			if err != nil {
				t.Fatal(err)
			}
			_, err = manager.ImportFile(ctx, Pro, writeSource(t, []byte(document)))
			if !errors.Is(err, ErrInvalidCredential) {
				t.Fatalf("import error = %v, want invalid credential", err)
			}
			for _, secret := range secrets {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("import error disclosed credential material")
				}
			}
			if _, err := manager.Snapshot(ctx, Pro); !errors.Is(err, ErrNotImported) {
				t.Fatalf("rejected import left a credential row: %v", err)
			}
		})
	}
}

// TestFoldJSONKeyMatchesEncodingJSONFieldMatching pins foldJSONKey to the
// decoder it guards: a member name reaches a tagged struct field exactly when
// it folds to the same key as the tag.
func TestFoldJSONKeyMatchesEncodingJSONFieldMatching(t *testing.T) {
	fields := []string{"auth_mode", "OPENAI_API_KEY", "tokens", "access_token", "refresh_token", "id_token", "account_id"}
	var candidates []string
	for _, field := range fields {
		candidates = append(candidates,
			field,
			strings.ToLower(field),
			strings.ToUpper(field),
			strings.ToUpper(field[:1])+field[1:],
			strings.NewReplacer("k", "K", "K", "K").Replace(field), // Kelvin sign
			strings.NewReplacer("s", "ſ", "S", "ſ").Replace(field), // long s
			strings.ReplaceAll(field, "_", "-"),
			strings.ReplaceAll(field, "_", ""),
			field+" ",
			field[:len(field)-1],
		)
	}
	candidates = append(candidates, "ŧokens", "tokens\u0000", "")
	for _, field := range fields {
		structType := reflect.StructOf([]reflect.StructField{{
			Name: "F",
			Type: reflect.TypeOf(0),
			Tag:  reflect.StructTag(`json:"` + field + `"`),
		}})
		for _, candidate := range candidates {
			name, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			target := reflect.New(structType)
			if err := json.Unmarshal([]byte(`{`+string(name)+`: 1}`), target.Interface()); err != nil {
				t.Fatal(err)
			}
			decoded := target.Elem().Field(0).Int() == 1
			folded := foldJSONKey(candidate) == foldJSONKey(field)
			if decoded != folded {
				t.Errorf("member %q into field %q: encoding/json matched=%v, foldJSONKey matched=%v", candidate, field, decoded, folded)
			}
			if folded != strings.EqualFold(candidate, field) {
				t.Errorf("member %q into field %q: foldJSONKey disagrees with strings.EqualFold", candidate, field)
			}
		}
	}
}

func TestImportByteLimitAppliesToAdditiveCodexAuthFields(t *testing.T) {
	ctx := context.Background()
	tokens := newCodexAuthTokens(t)
	base := codex0165Document(tokens)
	padded := func(size int) []byte {
		prefix := `{"synthetic_padding": "`
		suffix := `",` + strings.TrimPrefix(base, "{")
		return []byte(prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix)
	}
	for _, size := range []int{maxAuthBytes, maxAuthBytes + 1} {
		dir := t.TempDir()
		database := openStore(t, dir)
		manager, err := Open(ctx, database, dir)
		if err != nil {
			t.Fatal(err)
		}
		document := padded(size)
		if len(document) != size {
			t.Fatalf("padded fixture is %d bytes, want %d", len(document), size)
		}
		_, err = manager.ImportFile(ctx, Pro, writeSource(t, document))
		if size <= maxAuthBytes && err != nil {
			t.Fatalf("import at the byte limit failed: %v", err)
		}
		if size > maxAuthBytes {
			if err == nil {
				t.Fatal("import above the byte limit succeeded")
			}
			if _, err := manager.Snapshot(ctx, Pro); !errors.Is(err, ErrNotImported) {
				t.Fatalf("oversize import left a credential row: %v", err)
			}
		}
	}
}

func TestImportRejectsNonRegularCodexAuthSources(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openStore(t, dir)
	manager, err := Open(ctx, database, dir)
	if err != nil {
		t.Fatal(err)
	}
	document := []byte(codex0165Document(newCodexAuthTokens(t)))
	target := writeSource(t, document)
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"symlink": link, "directory": t.TempDir()} {
		if _, err := manager.ImportFile(ctx, Pro, path); err == nil {
			t.Fatalf("%s source was imported", name)
		}
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, document) {
		t.Fatal("symlink target changed")
	}
	if _, err := manager.Snapshot(ctx, Pro); !errors.Is(err, ErrNotImported) {
		t.Fatalf("rejected source left a credential row: %v", err)
	}
}

// Markers for the inert values of the additive auth.json members. None of them
// may reach the encrypted payload or any status output.
const (
	syntheticLoginOwnerMarker = "synthetic-login-owner-marker"
	syntheticProvenanceMarker = "synthetic-oauth-provenance-marker"
	syntheticFutureMarker     = "synthetic-future-field-marker"
)

type codexAuthTokens struct {
	access, refresh, id, account string
}

func newCodexAuthTokens(t *testing.T) codexAuthTokens {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": "pro"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return codexAuthTokens{
		access:  base64.RawURLEncoding.EncodeToString(randomBytes(t, 32)),
		refresh: base64.RawURLEncoding.EncodeToString(randomBytes(t, 32)),
		id:      "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y",
		account: base64.RawURLEncoding.EncodeToString(randomBytes(t, 24)),
	}
}

// codex0165Document is a synthetic auth.json shaped like the file Codex CLI
// 0.165 writes (tokens.login_owner_id and tokens.oauth_provenance are additive
// members), plus one unknown top-level member standing in for a later client's
// additions. Every value is random or an inert marker.
func codex0165Document(tokens codexAuthTokens) string {
	return `{
  "auth_mode": "chatgpt",
  "OPENAI_API_KEY": null,
  "tokens": {
    "id_token": "` + tokens.id + `",
    "access_token": "` + tokens.access + `",
    "refresh_token": "` + tokens.refresh + `",
    "account_id": "` + tokens.account + `",
    "login_owner_id": "` + syntheticLoginOwnerMarker + `",
    "oauth_provenance": {"source": "` + syntheticProvenanceMarker + `", "client": {"version": "0.165.0"}, "steps": [{"kind": "browser"}]}
  },
  "last_refresh": "2026-11-01T00:00:00.000000Z",
  "synthetic_future_field": {"marker": "` + syntheticFutureMarker + `", "items": [1, true, null, {"nested": "value"}]}
}`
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
