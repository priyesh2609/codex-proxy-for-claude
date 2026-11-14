//go:build darwin || linux

package acceptance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/store"
)

const (
	fakeStartupID  = "fedcba9876543210fedcba9876543210"
	fakeProAlias   = "gpt-claude-pro-5-5-normal"
	fakeNative     = "claude-opus-5-5"
	fakeProTarget  = "gpt-5.5"
	fakeAuthCanary = "SYNTHETIC-REFRESH-CANARY-4d1c"
)

// syntheticAuth writes a Codex-shaped auth document whose access-token JWT
// payload carries exp; every credential value is synthetic.
func syntheticAuth(t *testing.T, dir string, exp time.Time) string {
	t.Helper()
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":` + strconv.FormatInt(exp.Unix(), 10) + `}`))
	access := "e30." + payload + ".c2lnbmF0dXJl"
	document := `{"OPENAI_API_KEY":null,"tokens":{"access_token":"` + access + `","refresh_token":"` + fakeAuthCanary + `","id_token":"synthetic-id-token-value","account_id":"synthetic-account-0001"},"last_refresh":"2026-09-28T00:00:00Z"}`
	path := filepath.Join(dir, "source-auth")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeGatewayBehavior tunes the in-process fake of the composed gateway.
type fakeGatewayBehavior struct {
	extraModel      string
	omitStartup     bool
	nativeError     bool
	rows            func(t *testing.T, db *store.Store, base time.Time)
	plantInData     string
	plantInOutput   string
	stopErr         error
	mutateSource    string
	importErr       error
	inspectErr      error
	claudeMode      string
	listener        net.Listener
	cancelDuringRun context.CancelFunc
	panicInImport   bool
	// settingsWrite simulates Claude persisting a /model choice globally.
	settingsWrite string
}

type fakeGatewayRun struct {
	t       *testing.T
	server  *http.Server
	served  chan struct{}
	dataDir string
	b       *fakeGatewayBehavior
}

func (r *fakeGatewayRun) Stop() error {
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.server.Shutdown(shutdown)
	<-r.served
	// The fake records what the real runtime's meter would have recorded.
	db, err := store.Open(r.dataDir)
	if err != nil {
		return err
	}
	defer db.Close()
	rows := r.b.rows
	if rows == nil {
		rows = successfulRows
	}
	rows(r.t, db, time.Now().UTC().Add(-time.Minute))
	return r.b.stopErr
}

func insertUsage(t *testing.T, db *store.Store, id string, ts time.Time, subscription any, requested, actual, provider, route, kind string, parent any) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO usage_records(request_id, ts, user, device, application, surface, subscription, requested_model, actual_model, status, provider, account_route, request_kind, parent_request_id)
VALUES (?, ?, 'acceptance', 'isolated', 'gateway-acceptance', 'anthropic', ?, ?, ?, 200, ?, ?, ?, ?)`, id, ts.Format(time.RFC3339Nano), subscription, requested, actual, provider, route, kind, parent)
	if err != nil {
		t.Fatal(err)
	}
}

func insertRequest(t *testing.T, db *store.Store, id string, ts time.Time, endpoint string, subscription, provider, route any) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO request_log(request_id, ts, user, device, application, surface, subscription, origin, status, incoming_endpoint, provider, account_route, request_kind)
VALUES (?, ?, 'acceptance', 'isolated', 'gateway-acceptance', 'anthropic', ?, 'provider', 200, ?, ?, ?, 'inference')`, id, ts.Format(time.RFC3339Nano), subscription, endpoint, provider, route)
	if err != nil {
		t.Fatal(err)
	}
}

// successfulRows: native turn, Codex turns on the exact alias, a handoff at
// each boundary, /context count after the handoff, and the native recall.
func successfulRows(t *testing.T, db *store.Store, base time.Time) {
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	insertUsage(t, db, "n1", at(1), nil, fakeNative, fakeNative, "anthropic", "active-oauth", "inference", nil)
	insertUsage(t, db, "h1", at(2), "pro", fakeProAlias, fakeProTarget, "openai", "pro", "handoff", "p1")
	insertUsage(t, db, "p1", at(3), "pro", fakeProAlias, fakeProTarget, "openai", "pro", "inference", nil)
	insertUsage(t, db, "p2", at(4), "pro", fakeProAlias, fakeProTarget, "openai", "pro", "inference", nil)
	insertUsage(t, db, "h2", at(5), nil, fakeNative, fakeNative, "anthropic", "active-oauth", "handoff", "n2")
	insertUsage(t, db, "n2", at(6), nil, fakeNative, fakeNative, "anthropic", "active-oauth", "inference", nil)
	insertRequest(t, db, "c1", at(7), "/anthropic/v1/messages/count_tokens", nil, "anthropic", "active-oauth")
	insertRequest(t, db, "m1", at(1), "/anthropic/v1/messages", nil, "anthropic", "active-oauth")
}

type gatewayHarness struct {
	t       *testing.T
	ts      *testStage
	b       *fakeGatewayBehavior
	options gatewayOptions
	deps    gatewayDeps
	mu      sync.Mutex
	events  []string
	home    string
}

func (h *gatewayHarness) record(event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
}

func newGatewayHarness(t *testing.T, b *fakeGatewayBehavior) *gatewayHarness {
	t.Helper()
	ts := newTestStage(t)
	authDir := physicalTempDir(t)
	h := &gatewayHarness{t: t, ts: ts, b: b}
	limits := testLimits()
	limits.RequestTimeout = 10 * time.Second
	// A fake HOME with a synthetic global Claude settings file; the real
	// ~/.claude is never read by these tests.
	home := physicalTempDir(t)
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"model":"opus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.home = home
	h.options = gatewayOptions{Arming: "1", ProAuthFile: syntheticAuth(t, authDir, time.Now().Add(time.Hour)), EvidenceStage: ts.stage, Environ: []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=xterm-256color"}}
	h.deps = gatewayDeps{
		now:      time.Now,
		evidence: ts.env,
		listen: func() (net.Listener, error) {
			h.record("listen")
			if b.listener != nil {
				return b.listener, nil
			}
			return net.Listen("tcp", "127.0.0.1:0")
		},
		inspectClaude: func(context.Context, []string) (string, error) {
			h.record("inspect")
			return "2.1.316", b.inspectErr
		},
		importPro: func(_ context.Context, dataDir, authFile string) error {
			h.record("import")
			if b.panicInImport {
				panic("private-panic-canary")
			}
			if authFile != h.options.ProAuthFile {
				return errors.New("wrong auth path")
			}
			if b.mutateSource != "" {
				if err := os.WriteFile(authFile, []byte(b.mutateSource), 0o600); err != nil {
					return err
				}
			}
			return b.importErr
		},
		startGateway: func(_ context.Context, launch gatewayLaunch) (gatewayRun, error) {
			h.record("gateway")
			return startFakeGateway(t, launch, b)
		},
		launchClaude: func(ctx context.Context, launch claudeLaunch) (claudeTerminal, error) {
			h.record("claude")
			if !strings.HasPrefix(launch.BaseURL, "http://127.0.0.1:") || !strings.HasSuffix(launch.BaseURL, "/anthropic") || len(launch.Key) != 36 {
				return nil, errors.New("bad launch")
			}
			if b.settingsWrite != "" {
				if err := os.WriteFile(filepath.Join(h.home, ".claude", b.settingsWrite), []byte(`{"model":"`+fakeProAlias+`"}`), 0o600); err != nil {
					return nil, err
				}
			}
			if b.cancelDuringRun != nil {
				time.AfterFunc(500*time.Millisecond, b.cancelDuringRun)
			}
			mode := b.claudeMode
			if mode == "" {
				mode = "scenario"
			}
			session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: mode, workspace: launch.Workspace, key: launch.Key})
			if err != nil {
				return nil, err
			}
			return session, nil
		},
		build: func() (LiveEvidenceBuild, error) {
			return LiveEvidenceBuild{GoVersion: "go1.25.14", TestBinarySHA256: strings.Repeat("d", 64)}, nil
		},
		limits:       limits,
		extraNeedles: [][]byte{[]byte("PLANTED-CANARY-9e8d7c")},
		trace:        h.record,
	}
	return h
}

func startFakeGateway(t *testing.T, launch gatewayLaunch, b *fakeGatewayBehavior) (gatewayRun, error) {
	if b.plantInData != "" {
		if err := os.WriteFile(filepath.Join(launch.DataDir, "diagnostics.jsonl"), []byte(b.plantInData), 0o600); err != nil {
			return nil, err
		}
	}
	if b.plantInOutput != "" {
		_, _ = io.WriteString(launch.Output, b.plantInOutput)
	}
	mux := http.NewServeMux()
	startup := func(w http.ResponseWriter) {
		if !b.omitStartup {
			w.Header().Set(httpserver.StartupIDHeader, fakeStartupID)
		}
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(httpserver.StartupIDHeader, fakeStartupID)
		w.Header().Set(httpserver.ProRPMLimitHeader, "30")
		w.Header().Set(httpserver.ProRPMUsedHeader, "0")
		_, _ = io.WriteString(w, `{"ok":true,"startup_id":"`+fakeStartupID+`"}`)
	})
	mux.HandleFunc("GET /anthropic/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Get(httpserver.LocalKeyHeader)) != 36 {
			http.Error(w, "unauthorized", 401)
			return
		}
		startup(w)
		w.Header().Set("Content-Type", "application/json")
		ids := []string{fakeNative, "gpt-claude-pro-5-5-extended[1m]", "gpt-claude-pro-5-5-fast", fakeProAlias}
		if b.extraModel != "" {
			ids = append(ids, b.extraModel)
		}
		var data []map[string]string
		for _, id := range ids {
			data = append(data, map[string]string{"id": id, "type": "model"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "has_more": false, "first_id": ids[0], "last_id": ids[len(ids)-1]})
	})
	mux.HandleFunc("GET /anthropic/v1/models/{model}", func(w http.ResponseWriter, r *http.Request) {
		startup(w)
		w.Header().Set("Content-Type", "application/json")
		if r.PathValue("model") == fakeProAlias {
			_, _ = io.WriteString(w, `{"type":"model","id":"`+fakeProAlias+`","display_name":"GPT"}`)
			return
		}
		if !b.nativeError {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"local"}}`)
			return
		}
		w.Header().Set("Request-Id", "req_synthetic0001")
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_synthetic0001"}`)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	run := &fakeGatewayRun{t: t, server: server, served: make(chan struct{}), dataDir: launch.DataDir, b: b}
	go func() {
		defer close(run.served)
		_ = server.Serve(launch.Listener)
	}()
	return run, nil
}

func (h *gatewayHarness) run(ctx context.Context) (LiveEvidenceRecord, error) {
	return runGatewayAcceptance(ctx, h.options, h.deps)
}

func (h *gatewayHarness) assertNoLeftovers(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(h.ts.stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "gateway-") {
			t.Fatalf("live directory %s survived", entry.Name())
		}
	}
}

func (h *gatewayHarness) recordPublished() bool {
	matches, _ := filepath.Glob(filepath.Join(h.ts.stage, "evidence-*.json"))
	return len(matches) != 0
}

func TestGatewayAcceptanceHermeticSuccessPublishesOneRecordAfterScans(t *testing.T) {
	t.Parallel()
	h := newGatewayHarness(t, &fakeGatewayBehavior{nativeError: true, claudeMode: "scenario"})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	record, err := h.run(ctx)
	if err != nil {
		t.Fatalf("run: %v (events %v)", err, h.events)
	}
	if record.Build.ClaudeCodeBuild != "2.1.316" {
		t.Fatalf("evidence build %q, want the installed 2.1.316", record.Build.ClaudeCodeBuild)
	}
	if record.Models.ProAlias != fakeProAlias || record.Models.NativeModel != fakeNative || record.Models.ProTarget != fakeProTarget ||
		record.Counts.NativeInference != 2 || record.Counts.ProInference != 2 || record.Counts.Handoffs != 2 || record.Counts.CountTokens != 1 || record.Counts.NonProCodex != 0 {
		t.Fatalf("record %+v", record)
	}
	if _, err := h.ts.env.verify(h.ts.stage); err != nil {
		t.Fatalf("published stage does not verify: %v", err)
	}
	h.assertNoLeftovers(t)
	order := []string{"attempt-consumed", "inspect", "directories", "listen", "import", "gateway", "gateway-started", "claude", "claude-started", "claude-reaped", "gateway-stopped", "scan-trees", "scan-output", "zeroed", "directories-removed", "published"}
	position := 0
	for _, event := range h.events {
		if position < len(order) && event == order[position] {
			position++
		}
	}
	if position != len(order) {
		t.Fatalf("event order %v", h.events)
	}
	if body, err := os.ReadFile(filepath.Join(h.home, ".claude", "settings.json")); err != nil || string(body) != `{"model":"opus"}` {
		t.Fatal("global settings touched")
	}
	// The source auth file is byte-for-byte untouched.
	if body, err := os.ReadFile(h.options.ProAuthFile); err != nil || !strings.Contains(string(body), fakeAuthCanary) {
		t.Fatal("source auth changed")
	}
	// The same stage can never run again.
	if _, err := runGatewayAcceptance(ctx, h.options, h.deps); GatewayFailureCode(err) != GatewayAttemptConsumed {
		t.Fatalf("stage reuse: %v", err)
	}
}

func TestGatewayAcceptanceGuardsRefuseBeforeAnyWork(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mutate func(h *gatewayHarness)
		want   GatewayFailure
	}{
		"unarmed":       {func(h *gatewayHarness) { h.options.Arming = "" }, GatewayArmingRejected},
		"padded arming": {func(h *gatewayHarness) { h.options.Arming = "1 " }, GatewayArmingRejected},
		"api key":       {func(h *gatewayHarness) { h.options.Environ = append(h.options.Environ, "ANTHROPIC_API_KEY=x") }, GatewayEnvironment},
		"auth token":    {func(h *gatewayHarness) { h.options.Environ = append(h.options.Environ, "ANTHROPIC_AUTH_TOKEN=x") }, GatewayEnvironment},
		"base url": {func(h *gatewayHarness) {
			h.options.Environ = append(h.options.Environ, "ANTHROPIC_BASE_URL=http://127.0.0.1:1/anthropic")
		}, GatewayEnvironment},
		"normal data dir": {func(h *gatewayHarness) { h.options.Environ = append(h.options.Environ, "DATA_DIR=/x") }, GatewayEnvironment},
		"other auth": {func(h *gatewayHarness) {
			h.options.Environ = append(h.options.Environ, "CODEX_PROXY_ENTERPRISE_AUTH_FILE=/x")
		}, GatewayEnvironment},
		"historical arming": {func(h *gatewayHarness) {
			h.options.Environ = append(h.options.Environ, "CODEX_PROXY_ACCEPTANCE_SCENARIO=overflow")
		}, GatewayEnvironment},
		"duplicate env":      {func(h *gatewayHarness) { h.options.Environ = append(h.options.Environ, "HOME=/other") }, GatewayEnvironment},
		"stage outside root": {func(h *gatewayHarness) { h.options.EvidenceStage = physicalTempDir(h.t) }, GatewayAttemptConsumed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newGatewayHarness(t, &fakeGatewayBehavior{nativeError: true})
			c.mutate(h)
			if _, err := h.run(context.Background()); GatewayFailureCode(err) != c.want {
				t.Fatalf("got %v, want %s", err, c.want)
			}
			for _, event := range h.events {
				if event != "attempt-consumed" {
					t.Fatalf("guard failure did work: %v", h.events)
				}
			}
			if _, err := os.Lstat(filepath.Join(h.ts.stage, liveEvidenceAttempt)); c.want != GatewayAttemptConsumed && !os.IsNotExist(err) {
				t.Fatal("a refused run consumed the attempt")
			}
		})
	}
}

// TestGatewayAcceptanceAuthPreflight covers the read-only source guard and
// the 20-minute JWT lifetime; nothing is imported and no process starts.
func TestGatewayAcceptanceAuthPreflight(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mutate func(t *testing.T, h *gatewayHarness)
		want   GatewayFailure
	}{
		"relative": {func(t *testing.T, h *gatewayHarness) { h.options.ProAuthFile = "auth" }, GatewayAuthSource},
		"missing": {func(t *testing.T, h *gatewayHarness) {
			h.options.ProAuthFile = filepath.Join(physicalTempDir(t), "missing")
		}, GatewayAuthSource},
		"group readable": {func(t *testing.T, h *gatewayHarness) {
			if err := os.Chmod(h.options.ProAuthFile, 0o640); err != nil {
				t.Fatal(err)
			}
		}, GatewayAuthSource},
		"symlink": {func(t *testing.T, h *gatewayHarness) {
			link := filepath.Join(physicalTempDir(t), "link")
			if err := os.Symlink(h.options.ProAuthFile, link); err != nil {
				t.Fatal(err)
			}
			h.options.ProAuthFile = link
		}, GatewayAuthSource},
		"expiring": {func(t *testing.T, h *gatewayHarness) {
			h.options.ProAuthFile = syntheticAuth(t, physicalTempDir(t), time.Now().Add(19*time.Minute))
		}, GatewayTokenLifetime},
		"under run budget": {func(t *testing.T, h *gatewayHarness) {
			h.options.ProAuthFile = syntheticAuth(t, physicalTempDir(t), time.Now().Add(44*time.Minute))
		}, GatewayTokenLifetime},
		"settings unreadable": {func(t *testing.T, h *gatewayHarness) {
			path := filepath.Join(h.home, ".claude", "settings.local.json")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, GatewayClaudeSettingsUnreadable},
		"relative home": {func(t *testing.T, h *gatewayHarness) {
			h.options.Environ[0] = "HOME=relative"
		}, GatewayClaudeSettingsUnreadable},
		"expired": {func(t *testing.T, h *gatewayHarness) {
			h.options.ProAuthFile = syntheticAuth(t, physicalTempDir(t), time.Now().Add(-time.Minute))
		}, GatewayTokenLifetime},
		"malformed": {func(t *testing.T, h *gatewayHarness) {
			if err := os.WriteFile(h.options.ProAuthFile, []byte(`{"tokens":`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, GatewayTokenLifetime},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newGatewayHarness(t, &fakeGatewayBehavior{nativeError: true})
			c.mutate(t, h)
			if _, err := h.run(context.Background()); GatewayFailureCode(err) != c.want {
				t.Fatalf("got %v, want %s", err, c.want)
			}
			if slices.Contains(h.events, "import") || slices.Contains(h.events, "gateway") || slices.Contains(h.events, "claude") || slices.Contains(h.events, "inspect") {
				t.Fatalf("auth rejection still did work: %v", h.events)
			}
		})
	}
}

// fixedAddrListener reports an address without binding it, so the port guard
// is exercised without ever touching the operator's normal port.
type fixedAddrListener struct {
	addr   net.Addr
	closed bool
}

func (l *fixedAddrListener) Accept() (net.Conn, error) { return nil, errors.New("closed") }
func (l *fixedAddrListener) Close() error              { l.closed = true; return nil }
func (l *fixedAddrListener) Addr() net.Addr            { return l.addr }

// TestGatewayAcceptanceRuntimeFailuresCleanUpAndPublishNothing drives every
// post-arming failure through the identical control flow: children are
// reaped, both trees scanned and deleted, and no record is published.
func TestGatewayAcceptanceRuntimeFailuresCleanUpAndPublishNothing(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		b    fakeGatewayBehavior
		want GatewayFailure
	}{
		"normal port":    {fakeGatewayBehavior{listener: &fixedAddrListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + 1}}}, GatewayPort},
		"non loopback":   {fakeGatewayBehavior{listener: &fixedAddrListener{addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: gatewayIsolatedPort}}}, GatewayPort},
		"claude surface": {fakeGatewayBehavior{inspectErr: errors.New("help drift")}, GatewayClaudeRejected},
		"import":         {fakeGatewayBehavior{importErr: errors.New("import")}, GatewayImport},
		"source mutated": {fakeGatewayBehavior{mutateSource: `{"tokens":{}}`}, GatewaySourceChanged},
		"wrong process":  {fakeGatewayBehavior{omitStartup: true}, GatewayDiscovery},
		"non-pro alias":  {fakeGatewayBehavior{extraModel: "gpt-claude-" + "ent-5-5-normal"}, GatewayNonPro},
		"non-pro row": {fakeGatewayBehavior{nativeError: true, rows: func(t *testing.T, db *store.Store, base time.Time) {
			successfulRows(t, db, base)
			insertUsage(t, db, "e1", base.Add(8*time.Second), "enter"+"prise", fakeProAlias, fakeProTarget, "openai", "enter"+"prise", "inference", nil)
		}}, GatewayNonPro},
		"pinned route": {fakeGatewayBehavior{nativeError: true, rows: func(t *testing.T, db *store.Store, base time.Time) {
			successfulRows(t, db, base)
			insertRequest(t, db, "r9", base.Add(9*time.Second), "/s/pro/anthropic/v1/messages", "pro", "openai", "pro")
		}}, GatewayNonPro},
		"no handoff": {fakeGatewayBehavior{nativeError: true, rows: func(t *testing.T, db *store.Store, base time.Time) {
			at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
			insertUsage(t, db, "n1", at(1), nil, fakeNative, fakeNative, "anthropic", "active-oauth", "inference", nil)
			insertUsage(t, db, "p1", at(3), "pro", fakeProAlias, fakeProTarget, "openai", "pro", "inference", nil)
			insertUsage(t, db, "n2", at(6), nil, fakeNative, fakeNative, "anthropic", "active-oauth", "inference", nil)
			insertRequest(t, db, "c1", at(7), "/anthropic/v1/messages/count_tokens", nil, "anthropic", "active-oauth")
		}}, GatewayEvidence},
		"native error rewritten":       {fakeGatewayBehavior{nativeError: false}, GatewayEvidence},
		"refresh attempted":            {fakeGatewayBehavior{nativeError: true, stopErr: errRefreshAttempted}, GatewayRefreshAttempted},
		"gateway exit":                 {fakeGatewayBehavior{nativeError: true, stopErr: errors.New("exit 1")}, GatewayChildCleanup},
		"claude crash":                 {fakeGatewayBehavior{nativeError: true, claudeMode: "crash"}, GatewayScenario},
		"panic mid-run":                {fakeGatewayBehavior{nativeError: true, panicInImport: true}, GatewayInternal},
		"settings restored on failure": {fakeGatewayBehavior{nativeError: true, claudeMode: "crash", settingsWrite: "settings.json"}, GatewayScenario},
		"secret in data tree":          {fakeGatewayBehavior{nativeError: true, plantInData: `{"note":"PLANTED-CANARY-9e8d7c"}`}, GatewaySecretDetected},
		"auth in output":               {fakeGatewayBehavior{nativeError: true, plantInOutput: "log " + fakeAuthCanary + "\n"}, GatewaySecretDetected},
		"key grammar in output":        {fakeGatewayBehavior{nativeError: true, plantInOutput: "cdx" + "_" + strings.Repeat("Z", 32) + "\n"}, GatewaySecretDetected},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := c.b
			if b.claudeMode == "" {
				b.claudeMode = "scenario"
			}
			h := newGatewayHarness(t, &b)
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			_, err := h.run(ctx)
			if got := GatewayFailureCode(err); got != c.want {
				t.Fatalf("got %s (%v), want %s; events %v", got, err, c.want, h.events)
			}
			h.assertNoLeftovers(t)
			if h.recordPublished() {
				t.Fatal("a failed run published evidence")
			}
			if listener, ok := b.listener.(*fixedAddrListener); ok && !listener.closed {
				t.Fatal("rejected listener was not closed")
			}
			// Scans always precede zeroing and deletion.
			scan, zero, removed := slices.Index(h.events, "scan-trees"), slices.Index(h.events, "zeroed"), slices.Index(h.events, "directories-removed")
			if slices.Contains(h.events, "directories") && (scan < 0 || !(scan < zero && zero < removed)) {
				t.Fatalf("cleanup order %v", h.events)
			}
			if slices.Contains(h.events, "claude-started") && !slices.Contains(h.events, "claude-reaped") {
				t.Fatalf("claude was not reaped: %v", h.events)
			}
			if slices.Contains(h.events, "gateway-started") && slices.Index(h.events, "gateway-stopped") > scan {
				t.Fatalf("gateway stopped after the scans: %v", h.events)
			}
		})
	}
}

func TestGatewayAcceptanceCancellationStopsAndCleansUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	runContext, stop := context.WithCancel(ctx)
	h := newGatewayHarness(t, &fakeGatewayBehavior{nativeError: true, claudeMode: "hang", cancelDuringRun: stop})
	if _, err := h.run(runContext); GatewayFailureCode(err) != GatewayCanceled {
		t.Fatalf("canceled run: %v", err)
	}
	h.assertNoLeftovers(t)
	if h.recordPublished() || !slices.Contains(h.events, "claude-reaped") || !slices.Contains(h.events, "gateway-stopped") {
		t.Fatalf("cancellation cleanup %v", h.events)
	}
}

func TestGatewayIsolatedConfigurationIsProOnly(t *testing.T) {
	t.Parallel()
	dir := physicalTempDir(t)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(gatewayIsolatedConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateIsolatedConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*config.Config){
		"second subscription": func(c *config.Config) {
			c.Subscriptions = append(c.Subscriptions, config.Subscription{Name: "enter" + "prise", Type: "chatgpt_codex"})
		},
		"bare overflow alias": func(c *config.Config) {
			c.Aliases = map[string]config.Alias{"g" + "pt": {Targets: []config.AliasTarget{{Target: "pro:" + fakeProTarget, Weight: 1}}}}
		},
		"non-pro name":   func(c *config.Config) { c.Subscriptions[0].Name = "enter" + "prise" },
		"auto plan":      func(c *config.Config) { c.Subscriptions[0].Plan = "auto" },
		"unlimited rpm":  func(c *config.Config) { c.Subscriptions[0].RPMLimit = 0 },
		"body capture":   func(c *config.Config) { c.Settings.DebugCaptureBodies = true },
		"handoff off":    func(c *config.Config) { c.Handoff.Enabled = false },
		"custom origin":  func(c *config.Config) { c.Anthropic.BaseURL = "http://127.0.0.1:1" },
		"denylist entry": func(c *config.Config) { c.Denylist = []string{"x"} },
	} {
		copyCfg := cfg
		copyCfg.Subscriptions = slices.Clone(cfg.Subscriptions)
		mutate(&copyCfg)
		if validateIsolatedConfig(copyCfg) == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for _, listener := range []net.Listener{nil, &fixedAddrListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + 1}}, &fixedAddrListener{addr: &net.TCPAddr{IP: net.IPv6loopback, Port: gatewayIsolatedPort}}, &fixedAddrListener{addr: &net.UnixAddr{Name: "/x", Net: "unix"}}} {
		if _, err := validateGatewayListener(listener); err == nil {
			t.Errorf("listener %v accepted", listener)
		}
	}
	if address, err := validateGatewayListener(&fixedAddrListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: gatewayIsolatedPort}}); err != nil || address != "127.0.0.1:"+fmt.Sprint(gatewayIsolatedPort) {
		t.Fatalf("isolated listener %q %v", address, err)
	}
}

func TestGatewayNoRefreshTransportFailsClosedWithoutNetwork(t *testing.T) {
	t.Parallel()
	transport := &noRefreshTransport{}
	client := &http.Client{Transport: transport}
	request, err := http.NewRequest(http.MethodPost, "https://token.invalid/oauth/token", strings.NewReader("grant_type=refresh_token"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(request); !errors.Is(err, errRefreshAttempted) || transport.Attempts() != 1 {
		t.Fatalf("refresh %v attempts %d", err, transport.Attempts())
	}
}

func TestGatewayAuthNeedlesCoverEveryCredentialField(t *testing.T) {
	t.Parallel()
	needles, err := authNeedles([]byte(`{"OPENAI_API_KEY":"sk-synthetic","tokens":{"access_token":"a.b.c","refresh_token":"r","id_token":"i","account_id":"acct"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, needle := range needles {
		got = append(got, string(needle))
	}
	if !slices.Equal(got, []string{"sk-synthetic", "a.b.c", "r", "i", "acct"}) {
		t.Fatalf("needles %q", got)
	}
	for _, bad := range []string{`{"tokens":{"access_token":"a\"b"}}`, `{"tokens":{"access_token":7}}`, `[]`, `{"tokens":[]}`} {
		if _, err := authNeedles([]byte(bad)); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestGatewayFailureCodesAreClosed(t *testing.T) {
	t.Parallel()
	if GatewayFailureCode(errors.New("provider said: secret")) != GatewayInternal || GatewayFailureCode(nil) != GatewayInternal {
		t.Fatal("unclassified error escaped the closed set")
	}
	for code := range gatewayFailureSet {
		line := (&GatewayError{code: code}).Error()
		if !sanitizerFailure.MatchString("    gateway_live_test.go:1: " + line) {
			t.Fatalf("code %s is not sanitizer-recognizable", code)
		}
	}
}

func TestGatewayAcceptsTokenJustAboveTheRunBudget(t *testing.T) {
	t.Parallel()
	dir := physicalTempDir(t)
	source, err := openProAuthSource(syntheticAuth(t, dir, time.Now().Add(46*time.Minute)), time.Now())
	if err != nil {
		t.Fatalf("46-minute token rejected: %v", err)
	}
	source.destroy()
	if _, err := openProAuthSource(syntheticAuth(t, physicalTempDir(t), time.Now().Add(44*time.Minute)), time.Now()); GatewayFailureCode(err) != GatewayTokenLifetime {
		t.Fatalf("44-minute token: %v", err)
	}
}

func TestClaudeSettingsSnapshotIsReadOnlyAndDetectsChanges(t *testing.T) {
	t.Parallel()
	home := physicalTempDir(t)
	env := []string{"HOME=" + home}
	empty, err := snapshotClaudeSettings(env)
	if err != nil || !empty.unchanged(env) {
		t.Fatalf("absent settings: %v", err)
	}
	dir := filepath.Join(home, ".claude")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"a":1}`), 0o444); err != nil {
		t.Fatal(err)
	}
	if empty.unchanged(env) {
		t.Fatal("created settings not detected")
	}
	before, err := snapshotClaudeSettings(env)
	if err != nil || !before.unchanged(env) {
		t.Fatalf("read-only settings: %v", err)
	}
	// The snapshot never needed write access; now make a same-size edit.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"a":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if before.unchanged(env) {
		t.Fatal("same-size edit not detected")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "elsewhere"), path); err != nil {
		t.Fatal(err)
	}
	link, err := snapshotClaudeSettings(env)
	if err != nil || !link.unchanged(env) || link.files == before.files {
		t.Fatalf("symlink settings: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, "elsewhere")); !os.IsNotExist(err) {
		t.Fatal("snapshot followed or created the link target")
	}
}

// TestGatewayAcceptanceRestoresPersistedModelChoice: Claude Code persisting
// a /model choice during the run is undone after teardown and the run still
// publishes (S115): a changed settings.json gets its exact bytes back and a
// created settings.local.json is removed.
func TestGatewayAcceptanceRestoresPersistedModelChoice(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"settings.json", "settings.local.json"} {
		h := newGatewayHarness(t, &fakeGatewayBehavior{nativeError: true, claudeMode: "scenario", settingsWrite: name})
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		_, err := h.run(ctx)
		cancel()
		if err != nil || !h.recordPublished() {
			t.Fatalf("%s: run %v (events %v)", name, err, h.events)
		}
		dir := filepath.Join(h.home, ".claude")
		if body, err := os.ReadFile(filepath.Join(dir, "settings.json")); err != nil || string(body) != `{"model":"opus"}` {
			t.Fatalf("%s: settings.json = %q %v", name, body, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "settings.local.json")); !os.IsNotExist(err) {
			t.Fatalf("%s: created settings.local.json was not removed: %v", name, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Fatalf("%s: leftover files %v", name, entries)
		}
	}
}

func TestClaudeSettingsRestoreExactBytesAndModeNeverThroughLinks(t *testing.T) {
	t.Parallel()
	home := physicalTempDir(t)
	env := []string{"HOME=" + home}
	dir := filepath.Join(home, ".claude")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotClaudeSettings(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"theme":"dark","model":"gpt-x"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if !snap.restore(env) {
		t.Fatal("restore failed")
	}
	info, err := os.Lstat(path)
	body, _ := os.ReadFile(path)
	if err != nil || info.Mode().Perm() != 0o640 || string(body) != `{"theme":"dark"}` {
		t.Fatalf("restored %q mode %v (%v)", body, info.Mode(), err)
	}
	// Any other edit (say the operator's own, from a concurrent session) is
	// never overwritten: restore fails closed and leaves it in place.
	edited := `{
  "theme": "light",
  "model": "gpt-x"
}`
	if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
		t.Fatal(err)
	}
	if snap.restore(env) {
		t.Fatal("restore overwrote a non-model edit")
	}
	if got, _ := os.ReadFile(path); string(got) != edited {
		t.Fatalf("non-model edit lost: %q", got)
	}
	// A reformatted rewrite that only adds "model" is still restored.
	if err := os.WriteFile(path, []byte("{\n  \"model\": \"gpt-x\",\n  \"theme\": \"dark\"\n}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if !snap.restore(env) {
		t.Fatal("reformatted model-only change not restored")
	}
	if got, _ := os.ReadFile(path); string(got) != `{"theme":"dark"}` {
		t.Fatalf("restored %q", got)
	}
	// A regular file replaced by a link is never written through.
	target := filepath.Join(home, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if snap.restore(env) {
		t.Fatal("restore wrote through a symlink")
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Fatalf("link target changed: %q", got)
	}
	snap.zero()
	if snap.bodies[0] != nil {
		t.Fatal("snapshot bytes not cleared")
	}
}
