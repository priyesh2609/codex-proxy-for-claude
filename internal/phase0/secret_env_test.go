package phase0

import (
	"codex-proxy-for-claude/internal/clientkeys"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeRunClosedEnvironment(t *testing.T) {
	env, err := closedEnvironment([]string{"HOME=/fixture", "PATH=/usr/bin", "TERM=xterm", "ANTHROPIC_API_KEY=canary", "ANTHROPIC_AUTH_TOKEN=canary", "ANTHROPIC_BASE_URL=old", "ANTHROPIC_CUSTOM_HEADERS=canary", "AWS_SECRET_ACCESS_KEY=canary", "CLAUDE_CODE_USE_BEDROCK=1", "NODE_OPTIONS=canary"}, "http://127.0.0.1:11001/anthropic", "native")
	if err != nil {
		t.Fatalf("closed environment rejected: %v", err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "canary") || strings.Contains(joined, "BEDROCK") || strings.Contains(joined, "old") {
		t.Fatal("ambient override survived")
	}
	for _, entry := range []string{"HOME=/fixture", "PATH=/usr/bin", "ANTHROPIC_BASE_URL=http://127.0.0.1:11001/anthropic", "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1", "DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_EFFORT_LEVEL=max", "CODEX_PROXY_PHASE0_MODE=native"} {
		if !strings.Contains(joined, entry) {
			t.Fatal("required environment missing")
		}
	}
	for _, base := range []string{"https://example.com", "http://127.0.0.1:10001/anthropic", "http://localhost:11001/anthropic", "http://127.0.0.1:11001/anthropic?x"} {
		if _, err = closedEnvironment(nil, base, "native"); err == nil {
			t.Fatal("unsafe base accepted")
		}
	}
}

func TestProbeRunMinimalInheritedEnvironment(t *testing.T) {
	env, err := closedEnvironment([]string{"TMPDIR=/private/tmp/", "LC_CTYPE=UTF-8", "HTTPS_PROXY=http://fixture.invalid", "NO_PROXY=fixture.invalid"}, "http://127.0.0.1:11001/anthropic", "pro")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "CLAUDE_CODE_EFFORT_LEVEL") {
		t.Fatal("pro phase requested an effort Codex models reject")
	}
	for _, entry := range []string{"TMPDIR=/private/tmp/", "LC_CTYPE=UTF-8", "NO_PROXY=127.0.0.1,::1,localhost", "DISABLE_AUTOUPDATER=1"} {
		if !strings.Contains(joined, entry) {
			t.Fatal("minimal environment contract missing")
		}
	}
	if strings.Contains(joined, "fixture.invalid") {
		t.Fatal("ambient proxy survived")
	}
}

func TestProbeLauncherProcess(t *testing.T) {
	if os.Getenv("CODEX_PROXY_PHASE0_MODE") != "native" {
		return
	}
	if launchClaude([]string{"claude"}) != nil {
		os.Exit(7)
	}
}

func TestProbeRunSameBinaryLauncher(t *testing.T) {
	dir := t.TempDir()
	script := []byte("#!/bin/sh\nset -eu\ntest \"$#\" -eq 5\ntest \"$1\" = --setting-sources\ntest \"$2\" = project,local\ntest \"$3\" = --strict-mcp-config\ntest \"$4\" = --permission-mode\ntest \"$5\" = manual\ntest \"${ANTHROPIC_API_KEY-unset}\" = unset\ntest \"${ANTHROPIC_AUTH_TOKEN-unset}\" = unset\ntest \"$CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY\" = 1\ntest \"${#ANTHROPIC_CUSTOM_HEADERS}\" -eq 55\nprintf env-ok\n")
	if err := os.WriteFile(filepath.Join(dir, "claude"), script, 0700); err != nil {
		t.Fatal(err)
	}
	env, err := closedEnvironment([]string{"HOME=" + dir, "PATH=" + dir + ":/usr/bin:/bin"}, "http://127.0.0.1:11001/anthropic", "native")
	if err != nil {
		t.Fatal(err)
	}
	key := &clientkeys.IssuedSecret{Bytes: append([]byte("cdx_"), []byte("01234567890123456789012345678901")...)}
	// The re-exec'd test binary takes ~0.5s; a 1s budget flaked under load.
	out, err := runOwnedProcess(context.Background(), processOptions{Path: os.Args[0], Args: []string{"-test.run=^TestProbeLauncherProcess$"}, Env: env, Timeout: 5 * time.Second}, key)
	if err != nil {
		t.Fatalf("same-binary launcher rejected anonymous key pipe: %v", err)
	}
	defer out.Destroy()
	if string(out.bytes) != "env-ok" {
		t.Fatal("launcher did not exec exact OAuth-preserving command")
	}
}
