package clientkeys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/store"
)

func TestIssueStoresOnlyHashAndListsMaskedIdentity(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	service := New(database)

	issued, err := service.Issue(ctx, Attributes{
		User: "operator", Device: "laptop", Application: "claude-code", Label: "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(issued.Plaintext) != 36 || issued.Plaintext[:4] != "cdx_" {
		t.Fatal("issued key has the wrong shape")
	}
	randomPart, err := base64.RawURLEncoding.DecodeString(issued.Plaintext[4:])
	if err != nil || len(randomPart) != 24 {
		t.Fatal("issued key does not contain 24 base64url bytes")
	}
	digest := sha256.Sum256([]byte(issued.Plaintext))
	var storedHash []byte
	var storedPrefix string
	if err := database.QueryRowContext(ctx, "SELECT hash, prefix FROM api_keys WHERE id = ?", issued.ID).Scan(&storedHash, &storedPrefix); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedHash, digest[:]) || bytes.Contains(storedHash, []byte(issued.Plaintext)) {
		t.Fatal("database did not store only the full-key SHA-256 digest")
	}
	wantPrefix := "cdx_h_" + hex.EncodeToString(digest[:8])
	if storedPrefix != wantPrefix || issued.Prefix != wantPrefix {
		t.Fatalf("hash-derived display prefix = %q/%q, want %q", storedPrefix, issued.Prefix, wantPrefix)
	}
	if storedPrefix == issued.Plaintext[:12] || strings.Contains(storedPrefix, issued.Plaintext[4:12]) {
		t.Fatal("display prefix retained plaintext key material")
	}

	record, err := service.Lookup(ctx, issued.Plaintext)
	if err != nil || record == nil || record.User != "operator" {
		t.Fatalf("lookup failed: %v", err)
	}
	listed, err := service.List(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list failed: %v", err)
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(issued.Plaintext)) {
		t.Fatal("list output disclosed plaintext key")
	}
	if strings.Contains(fmt.Sprint(issued), issued.Plaintext) || strings.Contains(fmt.Sprintf("%#v", issued), issued.Plaintext) {
		t.Fatal("issued-key formatting disclosed plaintext key")
	}
	if listed[0].Prefix != issued.Prefix || listed[0].User != "operator" {
		t.Fatal("list did not return masked identity metadata")
	}
}

func TestIssueSecretDestructiveOwnershipAndLegacyParity(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := New(db)
	attributes := Attributes{User: "operator", Device: "fixture", Application: "phase0", PinSubscription: "pro"}
	secret, err := svc.IssueSecret(ctx, attributes)
	if err != nil {
		t.Fatalf("owned key issuance failed: %v", err)
	}
	defer secret.Destroy()
	if len(secret.Bytes) != 36 || !bytes.HasPrefix(secret.Bytes, []byte("cdx_")) {
		t.Fatal("invalid secret shape")
	}
	if strings.Contains(fmt.Sprintf("%v %#v", secret, secret), string(secret.Bytes)) {
		t.Fatal("format exposes secret")
	}
	encoded, err := json.Marshal(secret)
	if err != nil || bytes.Contains(encoded, secret.Bytes) {
		t.Fatal("JSON exposes secret")
	}
	r, err := svc.Lookup(ctx, string(secret.Bytes))
	if err != nil || r == nil || r.ID != secret.ID {
		t.Fatal("owned key not authenticatable")
	}
	alias := secret.Bytes
	secret.Destroy()
	secret.Destroy()
	if len(secret.Bytes) != 0 || !bytes.Equal(alias, make([]byte, len(alias))) {
		t.Fatal("destroy did not overwrite original allocation")
	}
	legacy, err := svc.Issue(ctx, attributes)
	if err != nil {
		t.Fatal(err)
	}
	r, err = svc.Lookup(ctx, legacy.Plaintext)
	if err != nil || r == nil || r.ID != legacy.ID {
		t.Fatal("legacy API changed")
	}
}

func TestRevokeMakesLookupFailAndPinIsMetadataOnly(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	service := New(database)
	issued, err := service.Issue(ctx, Attributes{
		User: "operator", Device: "laptop", Application: "claude-code", PinSubscription: "enterprise",
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := service.Lookup(ctx, issued.Plaintext)
	if err != nil || record == nil || record.PinSubscription != "enterprise" {
		t.Fatalf("lookup before revoke failed: %v", err)
	}
	if err := service.Revoke(ctx, issued.ID); err != nil {
		t.Fatal(err)
	}
	record, err = service.Lookup(ctx, issued.Plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if record != nil {
		t.Fatal("revoked key still authenticates")
	}
}

func TestIssueRejectsMissingIdentityAndUnknownPin(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	service := New(database)
	for name, attributes := range map[string]Attributes{
		"missing user":        {Device: "laptop", Application: "claude-code"},
		"missing device":      {User: "operator", Application: "claude-code"},
		"missing application": {User: "operator", Device: "laptop"},
		"unknown pin":         {User: "operator", Device: "laptop", Application: "claude-code", PinSubscription: "other"},
		"control character":   {User: "operator\tother", Device: "laptop", Application: "claude-code"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := service.Issue(ctx, attributes); err == nil {
				t.Fatal("invalid key identity was accepted")
			}
		})
	}
}

func TestLookupReflectsClientKeyMutationsFromIndependentProcesses(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	reader, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	readerKeys := New(reader)

	for iteration := 0; iteration < 8; iteration++ {
		command := exec.Command(os.Args[0], "-test.run=^TestClientKeyMutationProcess$")
		command.Env = append(os.Environ(),
			"CODEX_PROXY_CLIENT_KEY_MUTATION=issue",
			"CODEX_PROXY_CLIENT_KEY_DATA_DIR="+dataDir,
		)
		output, err := command.Output()
		if err != nil {
			t.Fatalf("writer process %d failed: %v", iteration, err)
		}
		fields := strings.Fields(string(output))
		if len(fields) < 3 || fields[0] != "RESULT" {
			t.Fatalf("writer process %d returned an invalid result", iteration)
		}
		plaintext, id := fields[1], fields[2]
		record, err := readerKeys.Lookup(ctx, plaintext)
		if err != nil {
			t.Fatalf("lookup key %d: %v", iteration, err)
		}
		if record == nil || record.ID != id {
			t.Fatalf("key %d issued by an independent process was not visible", iteration)
		}

		command = exec.Command(os.Args[0], "-test.run=^TestClientKeyMutationProcess$")
		command.Env = append(os.Environ(),
			"CODEX_PROXY_CLIENT_KEY_MUTATION=revoke",
			"CODEX_PROXY_CLIENT_KEY_DATA_DIR="+dataDir,
			"CODEX_PROXY_CLIENT_KEY_ID="+id,
		)
		if err := command.Run(); err != nil {
			t.Fatalf("revoke process %d failed: %v", iteration, err)
		}
		record, err = readerKeys.Lookup(ctx, plaintext)
		if err != nil {
			t.Fatalf("lookup revoked key %d: %v", iteration, err)
		}
		if record != nil {
			t.Fatalf("key %d revoked by an independent process still authenticated", iteration)
		}
	}
}

func TestClientKeyMutationProcess(t *testing.T) {
	mutation := os.Getenv("CODEX_PROXY_CLIENT_KEY_MUTATION")
	if mutation == "" {
		t.Skip("helper process")
	}
	database, err := store.Open(os.Getenv("CODEX_PROXY_CLIENT_KEY_DATA_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if mutation == "revoke" {
		if err := New(database).Revoke(context.Background(), os.Getenv("CODEX_PROXY_CLIENT_KEY_ID")); err != nil {
			t.Fatal(err)
		}
		return
	}
	if mutation != "issue" {
		t.Fatal("unknown helper mutation")
	}
	issued, err := New(database).Issue(context.Background(), Attributes{
		User: "operator", Device: "laptop", Application: "acceptance",
	})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(os.Stdout, "RESULT %s %s\n", issued.Plaintext, issued.ID)
}
