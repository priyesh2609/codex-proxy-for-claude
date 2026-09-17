package clientkeys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
