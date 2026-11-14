package cli_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/cli"
)

func TestAuthImportAndStatusAreMaskedAndDeterministic(t *testing.T) {
	dir := secureDataDir(t)
	document, values := cliAuthDocument(t, "business")
	source := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{
		"auth", "import", "--subscription", "enterprise", "--auth-file", source,
	}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 {
		t.Fatalf("auth import code=%d stderr=%q", code, stderr.String())
	}
	for _, value := range values {
		if strings.Contains(stdout.String(), value) || strings.Contains(stderr.String(), value) {
			t.Fatal("auth import output disclosed credential material")
		}
	}
	if !strings.Contains(stdout.String(), "enterprise") || !strings.Contains(stdout.String(), "business") || !strings.Contains(stdout.String(), "generation=1") {
		t.Fatalf("auth import output missing masked metadata: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunWithOptions(context.Background(), []string{"auth", "status"}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 {
		t.Fatalf("auth status code=%d stderr=%q", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "pro\t") || !strings.HasPrefix(lines[2], "enterprise\t") {
		t.Fatalf("auth status is not deterministic: %q", stdout.String())
	}
	if !strings.Contains(lines[1], "pending") || !strings.Contains(lines[2], "business") {
		t.Fatalf("auth status missing state: %q", stdout.String())
	}
	for _, value := range values {
		if strings.Contains(stdout.String(), value) {
			t.Fatal("auth status disclosed credential material")
		}
	}
}

func TestAuthImportAcceptsCodex0165AuthFileAndStaysMasked(t *testing.T) {
	dir := secureDataDir(t)
	document, values := cliCodex0165AuthDocument(t)
	source := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{
		"auth", "import", "--subscription", "pro", "--auth-file", source,
	}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 {
		t.Fatalf("auth import of a Codex 0.165 auth file code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "subscription=pro status=ok plan=pro generation=1") {
		t.Fatalf("auth import output missing masked metadata: %q", stdout.String())
	}
	stdout.Reset()
	code = cli.RunWithOptions(context.Background(), []string{"auth", "status"}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 || !strings.Contains(stdout.String(), "pro\tok\tpro\t1\t") {
		t.Fatalf("auth status code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	for _, value := range values {
		if strings.Contains(stdout.String(), value) || strings.Contains(stderr.String(), value) {
			t.Fatal("auth import or status disclosed credential or additive auth content")
		}
	}
}

func TestAuthImportRejectsUnsafeCodex0165AuthFile(t *testing.T) {
	for name, mutate := range map[string][2]string{
		"wrong auth_mode":          {`"auth_mode":"chatgpt"`, `"auth_mode":"apikey"`},
		"api key present":          {`"OPENAI_API_KEY":null`, `"OPENAI_API_KEY":"sk-synthetic-not-a-key"`},
		"api key case duplicate":   {`"OPENAI_API_KEY":null`, `"OPENAI_API_KEY":"sk-synthetic-not-a-key","openai_api_key":null`},
		"duplicate additive key":   {`"login_owner_id":`, `"login_owner_id":"other","login_owner_id":`},
		"duplicate provenance key": {`"client":`, `"client":"other","client":`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := secureDataDir(t)
			document, values := cliCodex0165AuthDocument(t)
			mutated := bytes.Replace(document, []byte(mutate[0]), []byte(mutate[1]), 1)
			if bytes.Equal(mutated, document) {
				t.Fatal("fixture mutation did not apply")
			}
			source := filepath.Join(t.TempDir(), "source.json")
			if err := os.WriteFile(source, mutated, 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := cli.RunWithOptions(context.Background(), []string{
				"auth", "import", "--subscription", "pro", "--auth-file", source,
			}, &stdout, &stderr, cli.Options{DataDir: dir})
			if code != 1 || !strings.Contains(stderr.String(), "invalid ChatGPT credential input") {
				t.Fatalf("auth import code=%d stderr=%q, want rejection", code, stderr.String())
			}
			for _, value := range values {
				if strings.Contains(stdout.String(), value) || strings.Contains(stderr.String(), value) {
					t.Fatal("rejected auth import disclosed credential or additive auth content")
				}
			}
		})
	}
}

func TestAuthImportMissingArgumentsIsUsageErrorTwo(t *testing.T) {
	for _, args := range [][]string{
		{"auth", "import"},
		{"auth", "import", "--subscription", "pro"},
		{"auth", "import", "--auth-file", "/not/read"},
		{"auth", "import", "--subscription", "other", "--auth-file", "/not/read"},
	} {
		var stdout, stderr bytes.Buffer
		if code := cli.RunWithOptions(context.Background(), args, &stdout, &stderr, cli.Options{DataDir: secureDataDir(t)}); code != 2 {
			t.Fatalf("RunWithOptions(%v) code=%d, want 2", args, code)
		}
	}
}

func TestMakeAuthImportRequiresSubscriptionAndAuthFile(t *testing.T) {
	command := exec.Command("make", "auth-import")
	command.Dir = filepath.Join("..", "..")
	output, err := command.CombinedOutput()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 2 || !bytes.Contains(output, []byte("SUBSCRIPTION is required")) {
		t.Fatalf("make auth-import missing subscription did not fail with usage error 2: err=%v output=%q", err, output)
	}

	command = exec.Command("make", "auth-import", "SUBSCRIPTION=pro")
	command.Dir = filepath.Join("..", "..")
	output, err = command.CombinedOutput()
	if !errors.As(err, &exitError) || exitError.ExitCode() != 2 || !bytes.Contains(output, []byte("AUTH_FILE is required")) {
		t.Fatalf("make auth-import missing file did not fail with usage error 2: err=%v output=%q", err, output)
	}
}

func TestKeysIssueListAndRevokeEmitPlaintextOnlyOnce(t *testing.T) {
	dir := secureDataDir(t)
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{
		"keys", "issue", "--user", "operator", "--device", "laptop", "--application", "claude-code", "--label", "local",
	}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 {
		t.Fatalf("keys issue code=%d stderr=%q", code, stderr.String())
	}
	var plaintext, id string
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch key {
		case "key":
			plaintext = value
		case "id":
			id = value
		}
	}
	if !strings.HasPrefix(plaintext, "cdx_") || id == "" || strings.Count(stdout.String(), plaintext) != 1 {
		t.Fatal("issued plaintext was not emitted exactly once")
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunWithOptions(context.Background(), []string{"keys", "list"}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 || strings.Contains(stdout.String(), plaintext) || !strings.Contains(stdout.String(), "operator") {
		t.Fatalf("masked key list failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = cli.RunWithOptions(context.Background(), []string{"keys", "revoke", "--id", id}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 {
		t.Fatalf("keys revoke code=%d stderr=%q", code, stderr.String())
	}
	stdout.Reset()
	code = cli.RunWithOptions(context.Background(), []string{"keys", "list"}, &stdout, &stderr, cli.Options{DataDir: dir})
	if code != 0 || !strings.Contains(stdout.String(), "revoked") || strings.Contains(stdout.String(), plaintext) {
		t.Fatal("revoked key list is not masked")
	}
}

func TestAuthProbeUsesInjectedOAuthAndPrintsOnlyMaskedStatus(t *testing.T) {
	dir := secureDataDir(t)
	document, values := cliAuthDocument(t, "pro")
	source := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	options := cli.Options{DataDir: dir}
	if code := cli.RunWithOptions(context.Background(), []string{"auth", "import", "--subscription", "pro", "--auth-file", source}, &stdout, &stderr, options); code != 0 {
		t.Fatalf("import failed: %q", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	options.OAuthEndpoint = "https://oauth.test/token"
	options.HTTPClient = &http.Client{Transport: cliRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != options.OAuthEndpoint {
			t.Fatal("probe used wrong endpoint")
		}
		body, _ := json.Marshal(map[string]any{
			"access_token": randomToken(t), "refresh_token": randomToken(t), "id_token": randomToken(t),
			"token_type": "Bearer", "expires_in": 3600,
		})
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	code := cli.RunWithOptions(context.Background(), []string{"auth", "probe", "--subscription", "pro"}, &stdout, &stderr, options)
	if code != 0 || !strings.Contains(stdout.String(), "status=ok") || !strings.Contains(stdout.String(), "generation=2") {
		t.Fatalf("probe code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	for _, value := range values {
		if strings.Contains(stdout.String(), value) || strings.Contains(stderr.String(), value) {
			t.Fatal("auth probe output disclosed credential material")
		}
	}
}

type cliRoundTripFunc func(*http.Request) (*http.Response, error)

func (function cliRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func secureDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func cliAuthDocument(t *testing.T, plan string) ([]byte, []string) {
	t.Helper()
	access, refresh, idPayload, account := randomToken(t), randomToken(t), randomToken(t), randomToken(t)
	claims, err := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": plan}, "marker": idPayload})
	if err != nil {
		t.Fatal(err)
	}
	id := "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y"
	type tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		ID      string `json:"id_token"`
		Account string `json:"account_id"`
	}
	document, err := json.Marshal(struct {
		Mode   string  `json:"auth_mode"`
		APIKey *string `json:"OPENAI_API_KEY"`
		Tokens tokens  `json:"tokens"`
		Last   string  `json:"last_refresh"`
	}{Mode: "chatgpt", Tokens: tokens{Access: access, Refresh: refresh, ID: id, Account: account}, Last: "2026-09-17T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	return document, []string{access, refresh, id, account, idPayload}
}

// cliCodex0165AuthDocument builds a synthetic auth.json shaped like the file
// Codex CLI 0.165 writes: additive tokens.login_owner_id and
// tokens.oauth_provenance members plus an unknown top-level member. The
// returned values include the token strings and the additive members' inert
// markers, none of which may appear in command output.
func cliCodex0165AuthDocument(t *testing.T) ([]byte, []string) {
	t.Helper()
	access, refresh, idPayload, account := randomToken(t), randomToken(t), randomToken(t), randomToken(t)
	owner, provenance, future := "owner-"+randomToken(t), "provenance-"+randomToken(t), "future-"+randomToken(t)
	claims, err := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": "pro"}, "marker": idPayload})
	if err != nil {
		t.Fatal(err)
	}
	id := "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y"
	document, err := json.Marshal(map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token":         id,
			"access_token":     access,
			"refresh_token":    refresh,
			"account_id":       account,
			"login_owner_id":   owner,
			"oauth_provenance": map[string]any{"source": provenance, "client": map[string]string{"version": "0.165.0"}},
		},
		"last_refresh":           "2026-11-01T00:00:00.000000Z",
		"synthetic_future_field": map[string]any{"marker": future, "items": []any{1, true, nil}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return document, []string{access, refresh, id, account, idPayload, owner, provenance, future, "login_owner_id", "oauth_provenance"}
}

func randomToken(t *testing.T) string {
	t.Helper()
	value := make([]byte, 24)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(value)
}
