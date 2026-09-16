package cli_test

import (
	"bytes"
	"context"
	"testing"

	"codex-proxy-for-claude/internal/cli"
)

func TestVersionIdentifiesCodexProxy(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := cli.Run(context.Background(), []string{"version"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("Run(version) code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if got, want := stdout.String(), "codex-proxy dev\n"; got != want {
		t.Fatalf("Run(version) stdout = %q, want %q", got, want)
	}
}

func TestFutureCommandsFailClosed(t *testing.T) {
	for _, command := range []string{"login", "reauth", "logout", "keys", "subscriptions", "usage"} {
		t.Run(command, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("Run(%s) code = %d, want 2", command, code)
			}
			if got, want := stderr.String(), command+": not implemented\n"; got != want {
				t.Fatalf("Run(%s) stderr = %q, want %q", command, got, want)
			}
		})
	}
}
