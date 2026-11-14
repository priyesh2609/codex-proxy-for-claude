package claudecli

import (
	"os"
	"strings"
	"testing"
)

func TestPhase0ProbeClaudeOAuthSurface(t *testing.T) {
	help, err := os.ReadFile("testdata/help-2.1.273.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err = Validate([]string{"claude"}, []string{"HOME=/fixture", "PATH=/usr/bin"}, help); err != nil {
		t.Fatalf("plain interactive surface rejected: %v", err)
	}
	for _, args := range [][]string{{"claude", "--bare"}, {"claude", "-p", "prompt"}, {"claude", "--dangerously-skip-permissions"}, {"claude", "--permission-mode", "bypassPermissions"}, {"env", "claude"}, {"claude", "--settings", "{}"}} {
		if Validate(args, nil, help) == nil {
			t.Fatal("noninteractive or unsafe command accepted")
		}
	}
	for _, env := range []string{"ANTHROPIC_API_KEY=fixture", "ANTHROPIC_AUTH_TOKEN=fixture", "ANTHROPIC_BASE_URL=http://old", "ANTHROPIC_CUSTOM_HEADERS=old"} {
		if Validate([]string{"claude"}, []string{env}, help) == nil {
			t.Fatal("auth override accepted")
		}
	}
	// Help text changes with every release; only the options the closed
	// launcher passes, and the permission mode it selects, must remain.
	if Validate([]string{"claude"}, nil, append(append([]byte(nil), help...), []byte("\n  --some-new-flag   added later\n")...)) != nil {
		t.Fatal("a later help surface that keeps the launcher's options was rejected")
	}
	for _, drop := range []string{"--setting-sources", "--strict-mcp-config", "--permission-mode", `"manual"`} {
		if Validate([]string{"claude"}, nil, []byte(strings.ReplaceAll(string(help), drop, "--gone"))) == nil {
			t.Fatalf("help without %s accepted", drop)
		}
	}
	if Validate([]string{"claude"}, nil, []byte("not the claude cli\n")) == nil {
		t.Fatal("non-Claude help accepted")
	}
	// Mentions inside another option's description do not count: the real
	// help names --strict-mcp-config again under --restricted, so dropping
	// only the option's own entry must still be refused.
	for _, option := range []string{"--setting-sources", "--strict-mcp-config", "--permission-mode"} {
		if Validate([]string{"claude"}, nil, []byte(withoutEntry(t, help, option))) == nil {
			t.Fatalf("help without the %s entry accepted", option)
		}
	}
	moved := strings.Replace(withoutEntry(t, help, "--permission-mode"), "Usage: claude ", "Usage: claude \n  --permission-mode <mode>   Permission mode (choices: \"plan\")\n  --other <x>   also \"manual\"\n", 1)
	if Validate([]string{"claude"}, nil, []byte(moved)) == nil {
		t.Fatal("\"manual\" outside the --permission-mode entry accepted")
	}
	renamed := strings.Replace(withoutEntry(t, help, "--permission-mode"), "Usage: claude ", "Usage: claude \n  --permission-mode <mode>   Mode (\"manual\" was renamed)\n                             (choices: \"ask\", \"plan\")\n", 1)
	if Validate([]string{"claude"}, nil, []byte(renamed)) == nil {
		t.Fatal("\"manual\" outside the --permission-mode choices accepted")
	}
}

// withoutEntry removes one option's entry: its own line and the indented
// description lines under it.
func withoutEntry(t *testing.T, help []byte, option string) string {
	t.Helper()
	lines := strings.Split(string(help), "\n")
	out, skipping, found := lines[:0:0], false, false
	for _, line := range lines {
		if strings.HasPrefix(line, "  "+option+" ") {
			skipping, found = true, true
			continue
		}
		if skipping && strings.HasPrefix(line, "   ") {
			continue
		}
		skipping = false
		out = append(out, line)
	}
	if !found {
		t.Fatalf("fixture has no %s entry", option)
	}
	return strings.Join(out, "\n")
}

// TestInstalledVersionIsNotPinned: Claude Code self-updates every day or
// two, so any well-formed build is accepted and reported (S116).
func TestInstalledVersionIsNotPinned(t *testing.T) {
	help, err := os.ReadFile("testdata/help-2.1.273.txt")
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]string{"2.1.282 (Claude Code)\n": "2.1.282", "2.1.316 (Claude Code)\n": "2.1.316", "3.0.0 (Claude Code)\n": "3.0.0"} {
		got, ok := InstalledVersion([]byte(v))
		if !ok || got != want || ValidateInstalled([]string{"claude"}, nil, []byte(v), help) != nil {
			t.Fatalf("%q: got %q %v", v, got, ok)
		}
	}
	for _, v := range []string{"2.1.282 (Claude Code)", "2.1.282 (Claude Code)\r\n", "2.1 (Claude Code)\n", "v2.1.282 (Claude Code)\n", "2.1.282 (Other)\n", "2.1.282-beta (Claude Code)\n", ""} {
		if _, ok := InstalledVersion([]byte(v)); ok || ValidateInstalled([]string{"claude"}, nil, []byte(v), help) == nil {
			t.Fatalf("malformed version %q accepted", v)
		}
	}
}
