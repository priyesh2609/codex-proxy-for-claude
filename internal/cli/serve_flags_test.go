package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/transition"
)

func TestPhase0ProbeFlagGuard(t *testing.T) {
	f, err := parseServeFlags([]string{"--phase0-probe", "--acceptance-no-refresh", "--startup-id-file", "/physical/startup"})
	if err != nil || !f.probe || !f.noRefresh {
		t.Fatalf("guarded probe flags rejected: %v", err)
	}
	for _, args := range [][]string{{"--unknown"}, {"--phase0-probe"}, {"--startup-id-file", "/x"}, {"--phase0-probe", "--acceptance-no-refresh", "--startup-id-file", "/x", "--bare"}} {
		if _, err := parseServeFlags(args); err == nil {
			t.Fatal("unsafe flags accepted")
		}
	}
}

func TestPhase0ProbePendingProductionGuard(t *testing.T) {
	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	pending := policy.State() == transition.LegacyStatePending
	if !pending {
		// The guard is lifted, so commands reach real inputs. Point every
		// input at a throwaway location: no real config, data dir, or port.
		// serve fails loading the missing config before it could bind, and
		// PORT=1 keeps any future reordering away from the real 10001.
		dir := t.TempDir()
		t.Setenv("CONFIG_PATH", filepath.Join(dir, "missing-config.yaml"))
		t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
		t.Setenv("PORT", "1")
	}
	// Under a lifted guard each command reaches its own behavior. Table
	// headers are not pinned; later tasks own those formats.
	cases := []struct {
		args       []string
		code       int
		diagPrefix string
	}{
		{[]string{"serve"}, 1, "codex-proxy: open config: "},
		{[]string{"auth", "status"}, 0, ""},
		{[]string{"keys", "list"}, 0, ""},
		// "list" is not a subscriptions subcommand: it proves dispatch reached
		// runSubscriptions, which rejects it before any network call.
		{[]string{"subscriptions", "list"}, 2, "usage: codex-proxy subscriptions health\n"},
		{[]string{"usage", "summary"}, 0, ""},
	}
	for _, tc := range cases {
		var out, diagnostic bytes.Buffer
		code := Run(context.Background(), tc.args, &out, &diagnostic)
		if pending {
			if code != 1 || diagnostic.String() != "legacy_compatibility_pending\n" || out.Len() != 0 {
				t.Fatalf("pending command not rejected before inputs: code=%d diagnostic=%q", code, diagnostic.String())
			}
			continue
		}
		diag := diagnostic.String()
		if code != tc.code || !strings.HasPrefix(diag, tc.diagPrefix) || (tc.diagPrefix == "" && diag != "") {
			t.Fatalf("%v under %v: code=%d diagnostic=%q, want code %d and diagnostic prefix %q",
				tc.args, policy.State(), code, diag, tc.code, tc.diagPrefix)
		}
		if tc.code != 0 && out.Len() != 0 {
			t.Fatalf("%v wrote stdout %q on failure", tc.args, out.String())
		}
	}
}

func TestAcceptanceNoRefreshRequiresProbeBeforeInputs(t *testing.T) {
	var out, diagnostic bytes.Buffer
	code := RunWithOptions(context.Background(), []string{"serve", "--acceptance-no-refresh"}, &out, &diagnostic, Options{ConfigPath: t.TempDir() + "/must-not-open"})
	if code != 1 || diagnostic.String() != "probe_flags_rejected\n" || out.Len() != 0 {
		t.Fatal("non-probe no-refresh reached runtime initialization")
	}
}
