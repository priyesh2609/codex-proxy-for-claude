package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type testSecrets struct {
	access  string
	refresh string
	id      string
	account string
}

func testManager(t *testing.T, subscriptions ...credentials.Subscription) (*store.Store, *credentials.Manager, map[credentials.Subscription]testSecrets) {
	t.Helper()
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	manager, err := credentials.Open(context.Background(), database, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := make(map[credentials.Subscription]testSecrets)
	for _, subscription := range subscriptions {
		plan := string(subscription)
		if subscription == credentials.Enterprise {
			plan = "business"
		}
		claims, err := json.Marshal(map[string]any{
			"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": plan},
		})
		if err != nil {
			t.Fatal(err)
		}
		secret := testSecrets{
			access:  "access-" + string(subscription),
			refresh: "refresh-" + string(subscription),
			id:      "x." + base64.RawURLEncoding.EncodeToString(claims) + ".sig-" + string(subscription),
			account: "account-" + string(subscription),
		}
		document, err := json.Marshal(map[string]any{
			"auth_mode":      "chatgpt",
			"OPENAI_API_KEY": nil,
			"tokens": map[string]string{
				"access_token":  secret.access,
				"refresh_token": secret.refresh,
				"id_token":      secret.id,
				"account_id":    secret.account,
			},
			"last_refresh": "2026-09-17T00:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), string(subscription)+".json")
		if err := os.WriteFile(path, document, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.ImportFile(context.Background(), subscription, path); err != nil {
			t.Fatal(err)
		}
		secrets[subscription] = secret
	}
	return database, manager, secrets
}

func response(status int, headers http.Header, body io.ReadCloser) *http.Response {
	if headers == nil {
		headers = make(http.Header)
	}
	return &http.Response{StatusCode: status, Header: headers, Body: body}
}
