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
