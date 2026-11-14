package security_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const multiProviderSpecSHA256 = "369455948996674254bb3d50f496f5579e1a6877fd03b88338543af88fb2e4c7"

func TestFrozenMultiProviderInputs(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	manifest := readFrozenFile(t, filepath.Join(root, "docs", "upstream", "SHA256SUMS"))
	rows := parseSHA256Manifest(t, manifest)

	for _, required := range []string{
		"specs/2026-09-16-codex-sdk-proxy-design.md",
		"plans/2026-09-16-codex-proxy-00-index.md",
		"plans/2026-09-16-codex-proxy-phase-0-spike.md",
		"plans/2026-09-16-codex-proxy-phase-1-foundation.md",
		"plans/2026-09-16-codex-proxy-phase-2-keys.md",
		"plans/2026-09-16-codex-proxy-phase-3-auth-transport.md",
		"plans/2026-09-16-codex-proxy-phase-4-translate.md",
		"plans/2026-09-16-codex-proxy-phase-5-surface-router.md",
		"plans/2026-09-16-codex-proxy-phase-6-meter-cli.md",
		"plans/2026-09-16-codex-proxy-phase-7-connect.md",
		"../superpowers/specs/2026-09-18-multi-provider-claude-codex-gateway-design.md",
		"../superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md",
		"../superpowers/reviews/2026-09-18-multi-provider-gateway-review.md",
	} {
		want, ok := rows[required]
		if !ok {
			t.Fatalf("SHA256SUMS is missing required frozen input %q", required)
		}
		got := sha256File(t, filepath.Join(root, "docs", "upstream", required))
		if got != want {
			t.Fatalf("frozen input %q digest = %s, want manifest %s", required, got, want)
		}
	}

	if len(rows) != 13 {
		t.Fatalf("SHA256SUMS rows = %d, want exactly 13", len(rows))
	}
	if got := sha256File(t, filepath.Join(root, "docs", "superpowers", "specs", "2026-09-18-multi-provider-claude-codex-gateway-design.md")); got != multiProviderSpecSHA256 {
		t.Fatalf("multi-provider spec digest = %s, want %s", got, multiProviderSpecSHA256)
	}

	decisions := readFrozenFile(t, filepath.Join(root, "docs", "upstream", "OWNER-DECISIONS.md"))
	for _, required := range []string{
		"No Enterprise live inference is authorized.",
		"Pro auth is read-only.",
		"Isolated ports are required; port 10001 is forbidden for this work.",
		"No global settings mutation is authorized.",
		multiProviderSpecSHA256,
	} {
		if !strings.Contains(decisions, required) {
			t.Fatalf("OWNER-DECISIONS.md is missing frozen owner decision %q", required)
		}
	}
}

func parseSHA256Manifest(t *testing.T, manifest string) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	for lineNumber, line := range strings.Split(strings.TrimSpace(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			t.Fatalf("SHA256SUMS line %d is not an exact digest/path row: %q", lineNumber+1, line)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			t.Fatalf("SHA256SUMS line %d has invalid digest: %v", lineNumber+1, err)
		}
		if _, exists := rows[fields[1]]; exists {
			t.Fatalf("SHA256SUMS duplicates %q", fields[1])
		}
		rows[fields[1]] = fields[0]
	}
	return rows
}

func readFrozenFile(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(contents)
	return hex.EncodeToString(digest[:])
}
