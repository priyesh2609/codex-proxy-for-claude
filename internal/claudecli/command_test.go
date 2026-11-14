package claudecli

import (
	"os"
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
	if Validate([]string{"claude"}, nil, append(help, []byte("drift")...)) == nil {
		t.Fatal("CLI semantic drift accepted")
	}
}

func TestPhase0ProbeExactInstalledVersion(t *testing.T) {
	if ValidateInstalled([]string{"claude"}, nil, []byte("2.1.282 (Claude Code)\n"), expectedHelp) != nil {
		t.Fatal("exact installed version rejected")
	}
	for _, v := range []string{"2.1.282 (Claude Code)", "2.1.283 (Claude Code)\n", "2.1.282 (Claude Code)\r\n"} {
		if ValidateInstalled([]string{"claude"}, nil, []byte(v), expectedHelp) == nil {
			t.Fatal("version drift accepted")
		}
	}
}
