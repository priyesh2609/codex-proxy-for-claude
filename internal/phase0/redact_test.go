package phase0

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Catches secret leaks in both typed fields and echoed/free-text diagnostics.
func TestRedactionRetainsJSONBytesAndRemovesEverySecretClass(t *testing.T) {
	auth, err := ParseAuth([]byte(syntheticAuth))
	if err != nil {
		t.Fatal(err)
	}
	r := NewRedactor(auth)
	input := []byte(`{ "z":1, "access_token":"synthetic-access", "nested":{"refresh_token":"synthetic-refresh","id_token":"synthetic-id","account_id":"synthetic-account","workspace_id":"workspace-secret","cookie":"cookie-secret","authorization":"Bearer bearer-secret","encrypted_content":"continuity-secret"}, "echo":"workspace-secret cookie-secret continuity-secret synthetic-access Bearer stray-bearer", "a":2 }`)
	got, err := r.JSON(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"synthetic-access", "synthetic-refresh", "synthetic-id", "synthetic-account", "workspace-secret", "cookie-secret", "bearer-secret", "stray-bearer", "continuity-secret"} {
		if strings.Contains(string(got), secret) {
			t.Errorf("retained secret class %q", secret)
		}
	}
	if !bytes.HasPrefix(got, []byte(`{ "z":1, "access_token":`)) || !bytes.HasSuffix(got, []byte(`, "a":2 }`)) {
		t.Fatal("changed nonsecret bytes or field order")
	}
	if !bytes.Contains(got, []byte(`"encrypted_content":"[REDACTED_ENCRYPTED_CONTENT]"`)) {
		t.Fatal("continuity placeholder missing")
	}
	if !json.Valid(got) {
		t.Fatal("redaction produced invalid JSON")
	}
	if _, err := r.JSON([]byte(`{"broken":`)); err == nil {
		t.Fatal("accepted malformed JSON")
	}
}

func TestRedactionEscapedSecretsAndJWT(t *testing.T) {
	auth, _ := ParseAuth([]byte(syntheticAuth))
	r := NewRedactor(auth)
	got, err := r.JSON([]byte(`{"echo":"synthetic\u002daccess", "jwt":"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwZXJzb24ifQ.signature"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "synthetic") || strings.Contains(string(got), "eyJ") {
		t.Fatal("escaped secret or JWT leaked")
	}
}

func TestRedactionHandlesDecodedObjectKeysAndCollisions(t *testing.T) {
	auth, _ := ParseAuth([]byte(syntheticAuth))
	r := NewRedactor(auth)
	input := []byte(`{ "synthetic\u002daccess":"invalid", "nested":{"synthetic-account":"invalid"}, "unchanged": 2 }`)
	got, err := r.JSON(input)
	if err != nil {
		t.Fatal(err)
	}
	want := `{ "[REDACTED]":"invalid", "nested":{"[REDACTED]":"invalid"}, "unchanged": 2 }`
	if string(got) != want {
		t.Fatalf("decoded key redaction or lexical preservation failed: %s", got)
	}
	for _, input := range []string{`{"synthetic-access":1,"synthetic-account":2}`, `{"[REDACTED]":1,"synthetic-access":2}`} {
		if got, err := r.JSON([]byte(input)); err == nil || got != nil {
			t.Fatal("accepted redaction key collision")
		} else if strings.Contains(err.Error(), "synthetic-") {
			t.Fatal("collision diagnostic leaks")
		}
	}
}

func TestRedactionPreservesEmptyNullAndStructuralTypes(t *testing.T) {
	r := NewRedactor(nil)
	input := []byte(`{ "encrypted_content":null, "a":{"encrypted_content":""}, "b":{"encrypted_content":[]}, "c":{"encrypted_content":{}}, "d":{"encrypted_content":[null,"",{"payload":"ciphertext"}]}, "account_id":null, "workspace_id":"" }`)
	got, err := r.JSON(input)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(string(input), `"ciphertext"`, `"[REDACTED_ENCRYPTED_CONTENT]"`, 1)
	if string(got) != want {
		t.Fatalf("fabricated continuity or altered structure: %s", got)
	}
}

func TestRedactorTreatsCodexTurnStateAsEncryptedContinuity(t *testing.T) {
	r := NewRedactor(nil)
	raw := []byte(`{"x-codex-turn-state":"opaque-live-state","other":"safe"}`)
	redacted, err := r.JSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redacted), "opaque-live-state") {
		t.Fatal("turn state leaked")
	}
	if !strings.Contains(string(redacted), `"x-codex-turn-state":"[REDACTED_ENCRYPTED_CONTENT]"`) {
		t.Fatalf("turn state placeholder missing: %s", redacted)
	}
}

func TestRedactorTreatsSafetyIdentifierAsAccountLinkedData(t *testing.T) {
	r := NewRedactor(nil)
	raw := []byte(`{"safety_identifier":"user-stable-account-pseudonym","other":"safe"}`)
	redacted, err := r.JSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redacted), "stable-account-pseudonym") {
		t.Fatal("safety identifier leaked")
	}
	if !strings.Contains(string(redacted), `"safety_identifier":"[REDACTED]"`) {
		t.Fatalf("safety identifier placeholder missing: %s", redacted)
	}
}
