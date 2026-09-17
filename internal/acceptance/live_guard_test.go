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
}
