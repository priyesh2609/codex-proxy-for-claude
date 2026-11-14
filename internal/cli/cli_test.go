package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/transition"
)

// pendingPolicy reports whether the embedded compatibility state is still
// pending. Task 4 installed epoch1, which lifts the production pending guard;
// these tests assert whichever behavior the embedded state selects.
func pendingPolicy(t *testing.T) bool {
	t.Helper()
	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	return policy.State() == transition.LegacyStatePending
}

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
	pending := pendingPolicy(t)
	for _, command := range []string{"login", "reauth", "logout"} {
		t.Run(command, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)
			wantCode, wantStderr := 2, command+": not implemented\n"
			if pending {
				wantCode, wantStderr = 1, "legacy_compatibility_pending\n"
			}
			if code != wantCode || stdout.Len() != 0 {
				t.Fatalf("Run(%s) code = %d stdout = %q, want %d and empty stdout", command, code, stdout.String(), wantCode)
			}
			if got := stderr.String(); got != wantStderr {
				t.Fatalf("Run(%s) stderr = %q, want %q", command, got, wantStderr)
			}
		})
	}
}

func TestUnknownCommandDoesNotEchoCallerControlledInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	command := "credential-shaped-command-DO-NOT-LOG"

	code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)

	wantCode, wantStderr := 2, "codex-proxy: unknown command\n"
	if pendingPolicy(t) {
		wantCode, wantStderr = 1, "legacy_compatibility_pending\n"
	}
	if code != wantCode || stdout.Len() != 0 {
		t.Fatalf("Run(unknown) code=%d stdout=%q, want %d and empty stdout", code, stdout.String(), wantCode)
	}
	if got := stderr.String(); got != wantStderr {
		t.Fatalf("Run(unknown) stderr = %q, want %q", got, wantStderr)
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
