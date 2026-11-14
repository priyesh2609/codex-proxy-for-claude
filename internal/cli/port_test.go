package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/transition"
	"codex-proxy-for-claude/internal/translate"
)

func TestLoopbackAddressUsesStrictTCPPort(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		set     bool
		want    string
		wantErr bool
	}{
		{name: "unset uses default", want: net.JoinHostPort("127.0.0.1", "10001")},
		{name: "valid minimum", value: "1", set: true, want: net.JoinHostPort("127.0.0.1", "1")},
		{name: "valid maximum", value: "65535", set: true, want: net.JoinHostPort("127.0.0.1", "65535")},
		{name: "zero", value: "0", set: true, wantErr: true},
		{name: "negative", value: "-1", set: true, wantErr: true},
		{name: "above maximum", value: "65536", set: true, wantErr: true},
		{name: "service name", value: "http", set: true, wantErr: true},
		{name: "explicitly empty", value: "", set: true, wantErr: true},
		{name: "signed numeric", value: "+80", set: true, wantErr: true},
		{name: "surrounding whitespace", value: " 80 ", set: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address, err := loopbackAddress(func(name string) (string, bool) {
				if name != "PORT" {
					t.Fatalf("lookup name = %q, want PORT", name)
				}
				return test.value, test.set
			})
			if (err != nil) != test.wantErr {
				t.Fatalf("loopbackAddress() error = %v, wantErr %v", err, test.wantErr)
			}
			if address != test.want {
				t.Fatalf("loopbackAddress() = %q, want %q", address, test.want)
			}
		})
	}
}

func TestServeRejectsInvalidPortBeforeLoadingConfiguration(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "http", ""} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			var stdout, stderr bytes.Buffer
			code := RunWithOptions(context.Background(), []string{"serve"}, &stdout, &stderr, Options{
				ConfigPath: t.TempDir() + "/missing.yaml",
			})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "codex-proxy: invalid PORT\n" {
				t.Fatalf("serve PORT=%q code=%d stdout=%q stderr=%q", port, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestSubscriptionsHealthRejectsSameInvalidPorts(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "http", ""} {
		t.Run(port, func(t *testing.T) {
			t.Setenv("PORT", port)
			var stdout, stderr bytes.Buffer
			code := RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, Options{})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
				t.Fatalf("subscriptions health PORT=%q code=%d stdout=%q stderr=%q", port, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestPhase0ProbeExternalMarkerDoesNotAuthorizePort(t *testing.T) {
	for _, port := range []string{"10001", "11001"} {
		t.Setenv("PORT", port)
		t.Setenv("CODEX_PROXY_PHASE0_CONTROLLER", "0123456789abcdef0123456789abcdef")
		t.Setenv("CODEX_PROXY_PHASE0_MODE", "native")
		var out, diagnostic bytes.Buffer
		if code := Run(context.Background(), []string{"serve", "--phase0-probe", "--acceptance-no-refresh", "--startup-id-file", "/must-not-open/startup"}, &out, &diagnostic); code != 1 || diagnostic.String() != "phase0_probe_rejected\n" || out.Len() != 0 {
			t.Fatal("external environment marker granted capability")
		}
	}
}

// ---- composed runtime: construction, readiness, startup identity, lifecycle ----

// syncBuffer is a goroutine-safe stderr sink for a running server.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// traceSteps captures lifecycleTrace for one test.
type traceSteps struct {
	mu    sync.Mutex
	steps []string
}

func captureTrace(t *testing.T) *traceSteps {
	t.Helper()
	steps := &traceSteps{}
	lifecycleTrace = func(step string) {
		steps.mu.Lock()
		steps.steps = append(steps.steps, step)
		steps.mu.Unlock()
	}
	t.Cleanup(func() { lifecycleTrace = nil })
	return steps
}

func (s *traceSteps) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.steps)
}

func privateDataDir(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

const composedConfig = "model_namespace_separator: \":\"\nsubscriptions: []\naliases: {}\ndenylist: []\n" +
	"settings:\n  keepalive_interval: \"0\"\n  models_refresh: \"0\"\n"

func writeComposedConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// issueLocalKey provisions one client key in dataDir before the server
// starts (the maintenance command path, without the runtime lock).
func issueLocalKey(t *testing.T, dataDir string) string {
	t.Helper()
	database, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	issued, err := clientkeys.New(database).Issue(context.Background(), clientkeys.Attributes{
		User: "operator", Device: "laptop", Application: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	return issued.Plaintext
}

type runningServe struct {
	t        *testing.T
	base     string
	cancel   context.CancelFunc
	done     chan error
	stderr   *syncBuffer
	stopped  bool
	stopTime time.Duration
}

// startComposed runs serve on an injected 127.0.0.1:0 listener.
func startComposed(t *testing.T, options Options) *runningServe {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	options.Listener = listener
	ctx, cancel := context.WithCancel(context.Background())
	run := &runningServe{t: t, base: "http://" + listener.Addr().String(), cancel: cancel, done: make(chan error, 1), stderr: &syncBuffer{}}
	go func() { run.done <- serve(ctx, options, run.stderr) }()
	t.Cleanup(func() { run.stop() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := http.Get(run.base + "/health")
		if err == nil {
			_ = response.Body.Close()
			return run
		}
		select {
		case err := <-run.done:
			t.Fatalf("serve exited during startup: %v stderr=%q", err, run.stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *runningServe) stop() error {
	if r.stopped {
		return nil
	}
	r.stopped = true
	started := time.Now()
	r.cancel()
	select {
	case err := <-r.done:
		r.stopTime = time.Since(started)
		return err
	case <-time.After(15 * time.Second):
		r.t.Fatal("serve did not stop")
		return nil
	}
}

func getBody(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(body)
}

func TestLifecycleConstructionAndShutdownOrder(t *testing.T) {
	steps := captureTrace(t)
	dataDir := privateDataDir(t)
	run := startComposed(t, Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig)})
	if err := run.stop(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	want := []string{
		"config", "lock", "store", "signature_key", "transports", "pools", "registry", "gateway", "readiness",
		"listen", "startup_id", "serve",
		"intake_stop", "requests_drained", "coordinator_close", "registry_stop", "background_stop", "transports_close",
		"diagnostics_close", "store_close", "lock_release",
	}
	if got := steps.list(); !slices.Equal(got, want) {
		t.Fatalf("lifecycle steps\n got %q\nwant %q", got, want)
	}
	// The lock was released last: a new holder can take it at once.
	lock, err := store.LockDataDir(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("lock after shutdown: %v", err)
	}
	lock.Release()
}

func TestLifecycleNoListenerOnInvalidConfigArtifactKeyOrBusyDataDir(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_, port, _ := net.SplitHostPort(address)
	_ = free.Close()
	t.Setenv("PORT", port)
	assertNotListening := func(t *testing.T, steps *traceSteps) {
		t.Helper()
		for _, step := range steps.list() {
			if step == "listen" || step == "startup_id" || step == "serve" {
				t.Fatalf("an invalid start reached %q: %q", step, steps.list())
			}
		}
		if conn, err := net.DialTimeout("tcp", address, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Fatal("an invalid start is listening")
		}
	}

	t.Run("invalid configuration", func(t *testing.T) {
		steps := captureTrace(t)
		dataDir := privateDataDir(t)
		err := serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig+"  circuit_backoff_factor: 0.5\n")}, io.Discard)
		if err == nil {
			t.Fatal("invalid configuration accepted")
		}
		assertNotListening(t, steps)
		if _, err := os.Lstat(filepath.Join(dataDir, "codex-proxy.db")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("invalid configuration opened the data directory")
		}
	})
	t.Run("invalid compatibility artifact", func(t *testing.T) {
		steps := captureTrace(t)
		original := embeddedPolicy
		embeddedPolicy = func() (transition.Policy, error) { return transition.Policy{}, errors.New("corrupt") }
		t.Cleanup(func() { embeddedPolicy = original })
		dataDir := privateDataDir(t)
		err := serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig)}, io.Discard)
		if !errors.Is(err, errCompatibilityArtifactInvalid) {
			t.Fatalf("invalid artifact = %v", err)
		}
		assertNotListening(t, steps)
		if _, err := os.Lstat(dataDir + ".codex-proxy.lock"); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("invalid artifact reached the data-directory lock")
		}
	})
	t.Run("pending compatibility artifact", func(t *testing.T) {
		steps := captureTrace(t)
		original := embeddedPolicy
		embeddedPolicy = func() (transition.Policy, error) {
			return transition.ValidateCompatibilityFS(fstest.MapFS{"state.json": &fstest.MapFile{
				Data: []byte(`{"schema":"codex-proxy/legacy-thinking-state/v1","state":"pending"}` + "\n")}})
		}
		t.Cleanup(func() { embeddedPolicy = original })
		policy, perr := embeddedPolicy()
		if perr != nil || policy.State() != transition.LegacyStatePending {
			t.Skipf("pending fixture unavailable: %v", perr)
		}
		err := serve(context.Background(), Options{DataDir: privateDataDir(t), ConfigPath: writeComposedConfig(t, composedConfig)}, io.Discard)
		if !errors.Is(err, errCompatibilityPending) {
			t.Fatalf("pending artifact = %v", err)
		}
		assertNotListening(t, steps)
	})
	t.Run("invalid signature key fails closed", func(t *testing.T) {
		steps := captureTrace(t)
		dataDir := privateDataDir(t)
		if err := os.WriteFile(filepath.Join(dataDir, "signature.key"), []byte("short"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig)}, io.Discard)
		if !errors.Is(err, translate.ErrSignatureKeyMalformed) || err.Error() != "signature_key_malformed" {
			t.Fatalf("invalid key = %v", err)
		}
		assertNotListening(t, steps)
		if got := steps.list(); !slices.Equal(got, []string{"config", "lock", "store", "store_close", "lock_release"}) {
			t.Fatalf("invalid key steps = %q", got)
		}
	})
	t.Run("busy data directory", func(t *testing.T) {
		steps := captureTrace(t)
		dataDir := privateDataDir(t)
		held, err := store.LockDataDir(context.Background(), dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()
		err = serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig)}, io.Discard)
		if !errors.Is(err, store.ErrDataDirBusy) || err.Error() != "data_dir_busy" {
			t.Fatalf("second server = %v", err)
		}
		assertNotListening(t, steps)
		if _, err := os.Lstat(filepath.Join(dataDir, "codex-proxy.db")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("a refused server opened SQLite")
		}
	})
}

func TestStartupIDAfterBindMatchesHealthBodyAndHeader(t *testing.T) {
	steps := captureTrace(t)
	run := startComposed(t, Options{DataDir: privateDataDir(t), ConfigPath: writeComposedConfig(t, composedConfig)})
	status, header, body := getBody(t, run.base+"/health")
	id := header.Get(httpserver.StartupIDHeader)
	if status != http.StatusOK || !httpserver.ValidStartupID(id) || body != `{"ok":true,"startup_id":"`+id+`"}`+"\n" {
		t.Fatalf("health = %d %q header=%q", status, body, id)
	}
	got := steps.list()
	if listen, startup := slices.Index(got, "listen"), slices.Index(got, "startup_id"); listen < 0 || startup != listen+1 {
		t.Fatalf("startup ID not generated right after bind: %q", got)
	}
	// A second process has a different startup ID.
	other := startComposed(t, Options{DataDir: privateDataDir(t), ConfigPath: writeComposedConfig(t, composedConfig)})
	if _, otherHeader, _ := getBody(t, other.base+"/health"); otherHeader.Get(httpserver.StartupIDHeader) == id {
		t.Fatal("two processes share a startup ID")
	}
}

func TestStartupIDNeverGeneratedWhenBindFails(t *testing.T) {
	steps := captureTrace(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	_, port, _ := net.SplitHostPort(occupied.Addr().String())
	t.Setenv("PORT", port)
	dataDir := privateDataDir(t)
	err = serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig)}, io.Discard)
	if err == nil || !strings.HasPrefix(err.Error(), "listen: ") {
		t.Fatalf("bind failure = %v", err)
	}
	if slices.Contains(steps.list(), "startup_id") || slices.Contains(steps.list(), "serve") {
		t.Fatalf("startup ID generated without a bound listener: %q", steps.list())
	}
	if got := steps.list(); got[len(got)-1] != "lock_release" {
		t.Fatalf("bind failure did not unwind fully: %q", got)
	}
}

func TestReadinessComposedIsLocalExactAndQueryFree(t *testing.T) {
	run := startComposed(t, Options{DataDir: privateDataDir(t), ConfigPath: writeComposedConfig(t, composedConfig)})
	status, _, body := getBody(t, run.base+"/ready")
	want := `{"ok":true,"anthropic":{"status":"configured","auth":"per_request"},` +
		`"providers":[{"name":"pro","status":"pending"},{"name":"enterprise","status":"pending"}]}` + "\n"
	if status != http.StatusOK || body != want {
		t.Fatalf("ready = %d %q", status, body)
	}
	for _, target := range []string{"/health?", "/health?x=1", "/ready?", "/ready?=", "/ready?verbose"} {
		if status, _, body := getBody(t, run.base+target); status != http.StatusBadRequest || strings.Contains(body, "ok") {
			t.Fatalf("GET %s = %d %q, want a local 400", target, status, body)
		}
	}
}

func TestCompositionGatewayOnUnpinnedOnlyWithIndependentNativeClient(t *testing.T) {
	type seen struct {
		path, auth, apiKey, local, account string
	}
	upstream := make(chan seen, 4)
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream <- seen{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"),
			r.Header.Get(httpserver.LocalKeyHeader), r.Header.Get("Chatgpt-Account-Id")}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	defer native.Close()
	dataDir := privateDataDir(t)
	key := issueLocalKey(t, dataDir)
	run := startComposed(t, Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig), AnthropicOrigin: native.URL})
	post := func(path string, header map[string]string) int {
		request, err := http.NewRequest(http.MethodPost, run.base+path, strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		for name, value := range header {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return response.StatusCode
	}
	// Unpinned: the gateway sends an arbitrary model natively with the
	// client's own Anthropic credential and never the local key.
	if status := post("/anthropic/v1/messages", map[string]string{httpserver.LocalKeyHeader: key, "Authorization": "Bearer claude-oauth", "anthropic-version": "2023-06-01"}); status != http.StatusOK {
		t.Fatalf("unpinned native status = %d stderr=%q", status, run.stderr.String())
	}
	got := <-upstream
	if got.path != "/v1/messages" || got.auth != "Bearer claude-oauth" || got.apiKey != "" || got.local != "" || got.account != "" {
		t.Fatalf("native upstream saw %+v", got)
	}
	// Pinned Codex routes are unchanged: the local key rides x-api-key, the
	// model is not a Codex alias, and nothing reaches Anthropic.
	if status := post("/s/pro/anthropic/v1/messages", map[string]string{"x-api-key": key}); status == http.StatusOK || status == http.StatusUnauthorized {
		t.Fatalf("pinned native model status = %d", status)
	}
	select {
	case got := <-upstream:
		t.Fatalf("pinned route reached Anthropic: %+v", got)
	default:
	}
	// On the unpinned route x-api-key is the client's Anthropic key, never
	// the local key: without the local header the request is refused.
	if status := post("/anthropic/v1/messages", map[string]string{"x-api-key": key}); status != http.StatusUnauthorized {
		t.Fatalf("x-api-key authenticated the unpinned route: %d", status)
	}
}

func TestLifecycleShutdownCancelsActiveRequestsAndClosesIdleConnections(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
		close(canceled)
	}))
	defer native.Close()
	dataDir := privateDataDir(t)
	key := issueLocalKey(t, dataDir)
	run := startComposed(t, Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig), AnthropicOrigin: native.URL})

	// One idle keep-alive connection.
	idle, err := net.Dial("tcp", strings.TrimPrefix(run.base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if _, err := io.WriteString(idle, "GET /health HTTP/1.1\r\nHost: local\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(idle)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	// One active stream.
	request, err := http.NewRequest(http.MethodPost, run.base+"/anthropic/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(httpserver.LocalKeyHeader, key)
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		if response, err := http.DefaultClient.Do(request); err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	<-entered
	if err := run.stop(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	select {
	case <-canceled:
	default:
		t.Fatal("shutdown returned before the active upstream call was canceled")
	}
	if run.stopTime >= serverShutdownTimeout {
		t.Fatalf("shutdown waited out the grace period (%v) instead of canceling", run.stopTime)
	}
	<-streamDone
	_ = idle.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("idle connection not closed at shutdown: %v", err)
	}
}

// failingListener accepts normally until broken, then fails every Accept
// with a permanent error, so the server stops on its own while ctx is live.
type failingListener struct {
	net.Listener
	broken chan struct{}
	once   sync.Once
}

var errListenerBroken = errors.New("listener broken")

func (l *failingListener) Accept() (net.Conn, error) {
	type accepted struct {
		conn net.Conn
		err  error
	}
	result := make(chan accepted, 1)
	go func() {
		conn, err := l.Listener.Accept()
		result <- accepted{conn, err}
	}()
	select {
	case r := <-result:
		return r.conn, r.err
	case <-l.broken:
		go func() {
			if r := <-result; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, errListenerBroken
	}
}

func (l *failingListener) breakNow() { l.once.Do(func() { close(l.broken) }) }

// TestLifecycleServerStoppingOnItsOwnDrainsRequestsBeforeTeardown proves
// that when the server returns by itself (a permanent accept error) while
// the root context is live, active requests are canceled and drained
// before the coordinator, transports, SQLite, and lock are torn down.
func TestLifecycleServerStoppingOnItsOwnDrainsRequestsBeforeTeardown(t *testing.T) {
	steps := captureTrace(t)
	entered := make(chan struct{})
	var canceledBeforeTeardown atomic.Bool
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
		canceledBeforeTeardown.Store(!slices.Contains(steps.list(), "coordinator_close"))
	}))
	defer native.Close()
	dataDir := privateDataDir(t)
	key := issueLocalKey(t, dataDir)
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &failingListener{Listener: inner, broken: make(chan struct{})}
	base := "http://" + inner.Addr().String()
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), Options{DataDir: dataDir, ConfigPath: writeComposedConfig(t, composedConfig),
			Listener: listener, AnthropicOrigin: native.URL}, io.Discard)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(steps.list(), "serve") {
		if time.Now().After(deadline) {
			t.Fatal("serve did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	request, err := http.NewRequest(http.MethodPost, base+"/anthropic/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-4-5","stream":true,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(httpserver.LocalKeyHeader, key)
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		if response, err := http.DefaultClient.Do(request); err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	<-entered
	listener.breakNow()
	select {
	case err := <-done:
		if !errors.Is(err, errListenerBroken) {
			t.Fatalf("serve = %v, want the accept error", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not return after the accept failure")
	}
	if !canceledBeforeTeardown.Load() {
		t.Fatal("the active request was not canceled before teardown")
	}
	got := steps.list()
	drained, closed := slices.Index(got, "requests_drained"), slices.Index(got, "coordinator_close")
	if drained < 0 || closed < drained || got[len(got)-1] != "lock_release" {
		t.Fatalf("teardown order = %q", got)
	}
	<-streamDone
}
