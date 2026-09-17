package router_test

import (
	"testing"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/router"
)

func TestParseTargetPreservesModelNamespaceSuffix(t *testing.T) {
	target, err := router.ParseTarget("enterprise:gpt:latest", ":")
	if err != nil {
		t.Fatalf("ParseTarget() error = %v", err)
	}
	if target.Subscription != credentials.Enterprise || target.Model != "gpt:latest" {
		t.Fatalf("ParseTarget() = %#v", target)
	}
	if got := target.ID(":"); got != router.TargetID("enterprise:gpt:latest") {
		t.Fatalf("Target.ID() = %q", got)
	}
}

func TestParseTargetRejectsMalformedOrUnsupportedTargets(t *testing.T) {
	for _, raw := range []string{"", "gpt-5.5", "pro:", ":gpt-5.5", "other:gpt-5.5", " pro:gpt-5.5"} {
		t.Run(raw, func(t *testing.T) {
			if _, err := router.ParseTarget(raw, ":"); err == nil {
				t.Fatalf("ParseTarget(%q) unexpectedly succeeded", raw)
			}
		})
	}
	if _, err := router.ParseTarget("pro:gpt-5.5", ""); err == nil {
		t.Fatal("ParseTarget() accepted an empty separator")
	}
}
