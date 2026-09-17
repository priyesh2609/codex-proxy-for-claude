package acceptance

import (
	"os"
	"strings"
	"testing"
)

func TestLiveRunnerIsExcludedFromOrdinaryBuilds(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("live_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), "//go:build liveacceptance\n") {
		t.Fatal("live runner is not protected by the liveacceptance build tag")
	}
	if strings.Contains(string(body), "t.Skip(") {
		t.Fatal("explicitly built live runner may not skip a missing arming input")
	}
}
