package phase0

import (
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeRunImportMatchesHeldSource(t *testing.T) {
	now := time.Unix(1700000000, 0)
	jwt := func(payload string) string {
		return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".fixture"
	}
	document := strings.Replace(syntheticAuth, "synthetic-access", jwt(`{"exp":1700003600}`), 1)
	document = strings.Replace(document, "synthetic-id", jwt(`{"plan_type":"pro"}`), 1)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	path := filepath.Join(dir, "pro.json")
	if err := os.WriteFile(path, []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := openProbeAuth(path, now)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Destroy()
	data := t.TempDir()
	db, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := credentials.Open(context.Background(), db, data)
	if err != nil {
		t.Fatal(err)
	}
	if err = source.importPro(context.Background(), manager); err != nil {
		t.Fatalf("held Pro source import failed: %v", err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(document, "synthetic-account", "different-account", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if source.importPro(context.Background(), manager) == nil {
		t.Fatal("changed source imported")
	}
}

func TestTokenLifetimeClosedClaims(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		payload string
		ok      bool
	}{
		{`{"exp":1700001200}`, true}, {`{"exp":1700001201}`, true},
		{`{"exp":1700001199}`, false}, {`{"exp":"1700001300"}`, false},
		{`{"exp":1700001300.5}`, false}, {`{"exp":1700001300,"exp":1700001400}`, false},
		{`{}`, false}, {`{"exp":null}`, false}, {`{"exp":1e99}`, false},
	} {
		token := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(tc.payload)) + ".fixture"
		document := []byte(strings.Replace(syntheticAuth, "synthetic-access", token, 1))
		err := ValidateTokenLifetime(document, now)
		if (err == nil) != tc.ok {
			t.Fatalf("lifetime classification mismatch for %s: %v", tc.payload, err)
		}
	}
}

func TestProbeRunAuthSourceIdentityAndDestruction(t *testing.T) {
	now := time.Unix(1700000000, 0)
	token := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1700003600}`)) + ".fixture"
	document := []byte(strings.Replace(syntheticAuth, "synthetic-access", token, 1))
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pro.json")
	if err = os.WriteFile(path, document, 0600); err != nil {
		t.Fatal(err)
	}
	source, err := openProbeAuth(path, now)
	if err != nil {
		t.Fatalf("private read-only Pro source rejected: %v", err)
	}
	defer source.Destroy()
	if err = source.verify(); err != nil {
		t.Fatal("unchanged source rejected")
	}
	alias := source.bytes
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if source.verify() == nil {
		t.Fatal("auth mode mutation undetected")
	}
	source.Destroy()
	for _, b := range alias {
		if b != 0 {
			t.Fatal("auth buffer not overwritten")
		}
	}
	if _, err = openProbeAuth(path, now); err == nil {
		t.Fatal("nonprivate auth accepted")
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(path, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err = openProbeAuth(path, now); err == nil {
		t.Fatal("multiply linked auth accepted")
	}
}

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

func TestProbeRunImportAcceptsOnlyRuledPlans(t *testing.T) {
	now := time.Unix(1700000000, 0)
	jwt := func(payload string) string {
		return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".fixture"
	}
	for claim, ok := range map[string]bool{
		`{"plan_type":"pro"}`:        true,
		`{"plan_type":"business"}`:   true,
		`{"plan_type":"free"}`:       false,
		`{"plan_type":"plus"}`:       false,
		`{"plan_type":"enterprise"}`: false,
		`{"plan_type":"Pro"}`:        false,
		`{}`:                         false,
	} {
		document := strings.Replace(syntheticAuth, "synthetic-access", jwt(`{"exp":1700003600}`), 1)
		document = strings.Replace(document, "synthetic-id", jwt(claim), 1)
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		path := filepath.Join(dir, "source.json")
		if err := os.WriteFile(path, []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		source, err := openProbeAuth(path, now)
		if err != nil {
			t.Fatal(err)
		}
		data := t.TempDir()
		db, err := store.Open(data)
		if err != nil {
			t.Fatal(err)
		}
		manager, err := credentials.Open(context.Background(), db, data)
		if err != nil {
			t.Fatal(err)
		}
		if got := source.importPro(context.Background(), manager) == nil; got != ok {
			t.Errorf("plan claim %s imported=%v want %v", claim, got, ok)
		}
		source.Destroy()
		db.Close()
	}
}
