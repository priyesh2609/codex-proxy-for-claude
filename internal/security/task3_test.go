package security_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/cli"
)

func TestSyntheticCredentialNeverAppearsInTrackedFilesOrOperatorOutput(t *testing.T) {
	sentinel := "task3-" + "credential-" + "sentinel"
	root := filepath.Join("..", "..")
	command := exec.Command("git", "ls-files", "-z")
	command.Dir = root
	listed, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range bytes.Split(listed, []byte{0}) {
		if len(relative) == 0 {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(root, string(relative)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(contents, []byte(sentinel)) {
			t.Fatalf("synthetic credential appears in tracked file %s", relative)
		}
	}

	claims, err := json.Marshal(map[string]any{"marker": sentinel + "-id"})
	if err != nil {
		t.Fatal(err)
	}
	idToken := "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y"
	document, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt", "OPENAI_API_KEY": nil,
		"tokens": map[string]string{
			"access_token": sentinel + "-access", "refresh_token": sentinel + "-refresh",
			"id_token": idToken, "account_id": sentinel + "-account",
		},
		"last_refresh": "2026-09-17T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := cli.RunWithOptions(context.Background(), []string{
		"auth", "import", "--subscription", "pro", "--auth-file", source,
	}, &stdout, &stderr, cli.Options{DataDir: dataDir}); code != 0 {
		t.Fatalf("import failed: %s", stderr.String())
	}
	if code := cli.RunWithOptions(context.Background(), []string{
		"auth", "import", "--subscription", "enterprise", "--auth-file", source,
	}, &stdout, &stderr, cli.Options{DataDir: dataDir}); code != 1 {
		t.Fatalf("duplicate import code=%d, want 1", code)
	}
	if code := cli.RunWithOptions(context.Background(), []string{"auth", "status"}, &stdout, &stderr, cli.Options{DataDir: dataDir}); code != 0 {
		t.Fatalf("status failed: %s", stderr.String())
	}
	combined := stdout.String() + stderr.String()
	for _, secret := range []string{sentinel, sentinel + "-access", sentinel + "-refresh", idToken, sentinel + "-account"} {
		if strings.Contains(combined, secret) {
			t.Fatal("operator output disclosed synthetic credential material")
		}
	}
}
