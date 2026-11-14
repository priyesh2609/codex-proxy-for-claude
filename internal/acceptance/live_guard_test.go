package acceptance

import (
	"os"
	"strings"
	"testing"
)

// TestLiveRunnerIsExcludedFromOrdinaryBuilds proves every live-surface file
// is compiled only with the liveacceptance tag and that the explicitly built
// runner never skips a missing or wrong arming input: it fails closed.
func TestLiveRunnerIsExcludedFromOrdinaryBuilds(t *testing.T) {
	t.Parallel()
	for _, name := range liveTaggedFiles {
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(body), "//go:build liveacceptance\n") {
			t.Fatalf("%s is not protected by the liveacceptance build tag", name)
		}
		if strings.Contains(string(body), "t.Skip(") || strings.Contains(string(body), "t.SkipNow(") {
			t.Fatalf("%s may not skip a missing arming input", name)
		}
	}
	body, err := os.ReadFile("gateway_live_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "if !liveArmed() {\n\t\tt.Fatal(") {
		t.Fatal("live runner does not fail closed before any work when unarmed")
	}
}
