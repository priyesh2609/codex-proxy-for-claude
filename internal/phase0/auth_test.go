package phase0

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const syntheticAuth = `{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","id_token":"synthetic-id","account_id":"synthetic-account"},"last_refresh":"2026-09-17T00:00:00Z"}`

// Catches accepting ambiguous or partial credentials and leaking them through formatting.
func TestAuthStrictParsingAndNonDisclosure(t *testing.T) {
	auth, err := ParseAuth([]byte(syntheticAuth))
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{fmt.Sprint(auth), fmt.Sprintf("%#v", auth)} {
		if strings.Contains(rendered, "synthetic-") {
			t.Fatalf("credential formatting leaks")
		}
	}
	b, err := json.Marshal(auth)
	if err != nil || strings.Contains(string(b), "synthetic-") {
		t.Fatal("credential JSON leaks")
	}
	for name, input := range map[string]string{
		"duplicate":        strings.Replace(syntheticAuth, `"auth_mode":"chatgpt"`, `"auth_mode":"chatgpt","auth_mode":"chatgpt"`, 1),
		"nested_duplicate": strings.Replace(syntheticAuth, `"account_id":"synthetic-account"`, `"account_id":"x","account_id":"synthetic-account"`, 1),
		"trailing":         syntheticAuth + `{}`,
		"unknown":          strings.Replace(syntheticAuth, `"auth_mode"`, `"other"`, 1),
		"api_key":          strings.Replace(syntheticAuth, `"OPENAI_API_KEY":null`, `"OPENAI_API_KEY":"synthetic-key"`, 1),
		"missing":          `{"tokens":{"access_token":"synthetic-access"}}`,
		"header_injection": strings.Replace(syntheticAuth, "synthetic-access", `synthetic-access\r\nInjected: true`, 1),
		"large":            strings.Repeat(" ", MaxAuthBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseAuth([]byte(input)); err == nil {
				t.Fatal("accepted invalid credentials")
			} else if strings.Contains(err.Error(), "synthetic-") {
				t.Fatal("error leaks credentials")
			}
		})
	}
}

func TestReadAuthDoesNotModifySource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(path, []byte(syntheticAuth), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAuthFile(path); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != syntheticAuth {
		t.Fatal("auth source changed")
	}
}
