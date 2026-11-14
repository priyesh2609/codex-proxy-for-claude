package cli_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/httpserver"
)

// TestContextCountBurstThroughComposedRuntime pins F-203 through the real
// serve at default settings (12 protected slots, 8 count slots, native
// max_concurrency 8). Eight native streaming inference requests hold every
// native inference token and 8 of the 12 protected slots while a Claude Code
// /context burst of 86 native count_tokens arrives. Before, each count needed
// a protected slot at once (only 4 were free) and a native inference token
// (none were free): almost the whole burst was a local 429. Now counts use
// their own native pool and wait, bounded, for one of the 4 free protected
// slots, so all 86 answer 200, and the 8 inference streams then finish 200.
func TestContextCountBurstThroughComposedRuntime(t *testing.T) {
	release := make(chan struct{})
	var streams, counts atomic.Int32
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			counts.Add(1)
			time.Sleep(2 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":12}`)
			return
		}
		if strings.Contains(string(body), `"stream":true`) {
			streams.Add(1)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, nativeMessage("ok", 3, 1, 0, 0))
	})
	codexResponses := func(request *http.Request) (*http.Response, error) {
		t.Errorf("unexpected Codex call %s", request.URL)
		return nil, errors.New("unexpected Codex call")
	}
	run := startGatewayRuntime(t, gatewayConfig(t, ""), native, codexResponses)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 128}}
	post := func(path, body string) int {
		request, err := http.NewRequest(http.MethodPost, run.base+path, strings.NewReader(body))
		if err != nil {
			return -1
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(httpserver.LocalKeyHeader, run.key)
		request.Header.Set("Authorization", "Bearer claude-oauth")
		request.Header.Set("anthropic-version", "2023-06-01")
		response, err := client.Do(request)
		if err != nil {
			return -1
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return response.StatusCode
	}

	var inference sync.WaitGroup
	inferenceCodes := make(chan int, 8)
	for range 8 {
		inference.Add(1)
		go func() {
			defer inference.Done()
			inferenceCodes <- post("/anthropic/v1/messages", `{"model":"claude-haiku-5-5","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for streams.Load() < 8 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if streams.Load() != 8 {
		close(release)
		t.Fatalf("only %d inference streams reached the native upstream", streams.Load())
	}

	var burst sync.WaitGroup
	codes := make(chan int, 86)
	for range 86 {
		burst.Add(1)
		go func() {
			defer burst.Done()
			codes <- post("/anthropic/v1/messages/count_tokens", `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"count me"}]}`)
		}()
	}
	burst.Wait()
	close(codes)
	failures := map[int]int{}
	for code := range codes {
		if code != http.StatusOK {
			failures[code]++
		}
	}
	close(release)
	inference.Wait()
	close(inferenceCodes)
	if len(failures) != 0 || counts.Load() != 86 {
		t.Fatalf("burst of 86 counts: non-200 %v, upstream counts %d; stderr=%q", failures, counts.Load(), run.stderr.String())
	}
	for code := range inferenceCodes {
		if code != http.StatusOK {
			t.Fatalf("inference stream answered %d", code)
		}
	}
}
