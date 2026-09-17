package cli_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/store"
)

func TestServeRunsStartupAndPeriodicRetentionWithParsedDurations(t *testing.T) {
	dir := secureDataDir(t)
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	configPath := writeRetentionConfig(t, "2h", "3h")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []meter.Retention
	secondCall := make(chan struct{})
	prune := func(_ context.Context, retention meter.Retention) (meter.PruneResult, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, retention)
		if len(calls) == 2 {
			close(secondCall)
		}
		return meter.PruneResult{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithOptions(ctx, []string{"serve"}, &stdout, &stderr, cli.Options{
			DataDir: dir, ConfigPath: configPath, Listener: listener, Store: database,
			RetentionInterval: 10 * time.Millisecond, RetentionTimeout: time.Second, RetentionPrune: prune,
		})
	}()
	select {
	case <-secondCall:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("serve did not run startup and periodic retention")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("serve code=%d stderr=%q", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not stop retention worker after cancellation")
	}
	mu.Lock()
	got := append([]meter.Retention(nil), calls...)
	mu.Unlock()
	if len(got) < 2 {
		t.Fatalf("retention calls = %d, want at least 2", len(got))
	}
	for _, retention := range got {
		if retention.Usage != 2*time.Hour || retention.RequestLog != 3*time.Hour {
			t.Fatalf("retention = %#v, want 2h/3h", retention)
		}
	}
	if err := database.PingContext(context.Background()); err != nil {
		t.Fatalf("serve closed injected store: %v", err)
	}
}

func TestServeRetentionFailuresWarnStaticallyAndDoNotStopServing(t *testing.T) {
	dir := secureDataDir(t)
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	configPath := writeRetentionConfig(t, "1h", "1h")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	twoCalls := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	calls := 0
	prune := func(context.Context, meter.Retention) (meter.PruneResult, error) {
		mu.Lock()
		calls++
		if calls >= 2 {
			once.Do(func() { close(twoCalls) })
		}
		mu.Unlock()
		return meter.PruneResult{}, errors.New("secret-database-detail")
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithOptions(ctx, []string{"serve"}, &stdout, &stderr, cli.Options{
			DataDir: dir, ConfigPath: configPath, Listener: listener, Store: database,
			RetentionInterval: 10 * time.Millisecond, RetentionTimeout: time.Second, RetentionPrune: prune,
		})
	}()
	select {
	case <-twoCalls:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("periodic retention stopped after startup failure")
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("serve code=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "secret-database-detail") {
		t.Fatalf("retention warning leaked error detail: %q", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("retention warning count=%d, want startup and periodic warnings: %q", len(lines), stderr.String())
	}
	for _, line := range lines {
		if line != "codex-proxy: warning: meter retention prune failed" {
			t.Fatalf("non-static retention warning = %q", line)
		}
	}
}

func TestServeBoundsStartupRetentionAndContinuesAfterTimeout(t *testing.T) {
	dir := secureDataDir(t)
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	configPath := writeRetentionConfig(t, "1h", "1h")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	startupTimedOut := make(chan struct{})
	prune := func(ctx context.Context, _ meter.Retention) (meter.PruneResult, error) {
		<-ctx.Done()
		close(startupTimedOut)
		return meter.PruneResult{}, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithOptions(ctx, []string{"serve"}, &stdout, &stderr, cli.Options{
			DataDir: dir, ConfigPath: configPath, Listener: listener, Store: database,
			RetentionInterval: time.Hour, RetentionTimeout: 10 * time.Millisecond, RetentionPrune: prune,
		})
	}()
	select {
	case <-startupTimedOut:
	case <-time.After(500 * time.Millisecond):
		cancel()
		<-done
		t.Fatal("startup retention did not honor its bounded timeout")
	}
	client := &http.Client{Timeout: 100 * time.Millisecond}
	readyDeadline := time.Now().Add(time.Second)
	for {
		response, requestErr := client.Get("http://" + listener.Addr().String() + "/health")
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(readyDeadline) {
			cancel()
			<-done
			t.Fatal("serve did not continue after startup retention timeout")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve code=%d stderr=%q", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not stop after timed-out startup retention")
	}
	if got := strings.TrimSpace(stderr.String()); got != "codex-proxy: warning: meter retention prune failed" {
		t.Fatalf("startup retention warning = %q", got)
	}
}

func TestServeRetentionCancellationInterruptsPeriodicPruneWithoutWarning(t *testing.T) {
	dir := secureDataDir(t)
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	configPath := writeRetentionConfig(t, "1h", "1h")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	periodicStarted := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	prune := func(ctx context.Context, _ meter.Retention) (meter.PruneResult, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			return meter.PruneResult{}, nil
		}
		close(periodicStarted)
		<-ctx.Done()
		return meter.PruneResult{}, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithOptions(ctx, []string{"serve"}, &stdout, &stderr, cli.Options{
			DataDir: dir, ConfigPath: configPath, Listener: listener, Store: database,
			RetentionInterval: time.Millisecond, RetentionTimeout: time.Hour, RetentionPrune: prune,
		})
	}()
	select {
	case <-periodicStarted:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("periodic prune did not start")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("canceled serve code=%d stderr=%q", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt periodic prune")
	}
}

func writeRetentionConfig(t *testing.T, usage, logs string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "model_namespace_separator: \":\"\n" +
		"subscriptions: []\n" +
		"aliases: {}\n" +
		"denylist: []\n" +
		"settings:\n" +
		"  keepalive_interval: \"0\"\n" +
		"  models_refresh: \"0\"\n" +
		"  usage_retention: \"" + usage + "\"\n" +
		"  log_retention: \"" + logs + "\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
