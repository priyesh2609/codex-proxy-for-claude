package cli_test

import (
	"bytes"
	"context"
	"strings"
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
	for _, command := range []string{"login", "reauth", "logout"} {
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

func TestUnknownCommandDoesNotEchoCallerControlledInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	command := "credential-shaped-command-DO-NOT-LOG"

	code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)

	if code != 2 || stdout.Len() != 0 {
		t.Fatalf("Run(unknown) code=%d stdout=%q, want code 2 and empty stdout", code, stdout.String())
	}
	if got, want := stderr.String(), "codex-proxy: unknown command\n"; got != want {
		t.Fatalf("Run(unknown) stderr = %q, want %q", got, want)
	}
	if strings.Contains(stderr.String(), command) {
		t.Fatalf("Run(unknown) echoed caller-controlled command: %q", stderr.String())
	}
}

func TestRootUsageAdvertisesSubscriptions(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := cli.Run(context.Background(), nil, &stdout, &stderr)

	if code != 2 || stdout.Len() != 0 {
		t.Fatalf("Run() code=%d stdout=%q, want code 2 and empty stdout", code, stdout.String())
	}
	if got, want := stderr.String(), "usage: codex-proxy <serve|version|auth|keys|subscriptions|usage>\n"; got != want {
		t.Fatalf("Run() stderr = %q, want %q", got, want)
	}
}
