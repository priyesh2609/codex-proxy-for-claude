package cli_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/transition"
)

// pendingPolicy reports whether the embedded compatibility state is still
// pending. Task 4 installed epoch1, which lifts the production pending guard;
// these tests assert whichever behavior the embedded state selects.
func pendingPolicy(t *testing.T) bool {
	t.Helper()
	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	return policy.State() == transition.LegacyStatePending
}

func TestVersionIdentifiesCodexProxy(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := cli.Run(context.Background(), []string{"version"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("Run(version) code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if got, want := stdout.String(), "codex-proxy dev\n"; got != want {
		t.Fatalf("Run(version) stdout = %q, want %q", got, want)
	}
}

func TestFutureCommandsFailClosed(t *testing.T) {
	pending := pendingPolicy(t)
	for _, command := range []string{"login", "reauth", "logout"} {
		t.Run(command, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)
			wantCode, wantStderr := 2, command+": not implemented\n"
			if pending {
				wantCode, wantStderr = 1, "legacy_compatibility_pending\n"
			}
			if code != wantCode || stdout.Len() != 0 {
				t.Fatalf("Run(%s) code = %d stdout = %q, want %d and empty stdout", command, code, stdout.String(), wantCode)
			}
			if got := stderr.String(); got != wantStderr {
				t.Fatalf("Run(%s) stderr = %q, want %q", command, got, wantStderr)
			}
		})
	}
}

func TestUnknownCommandDoesNotEchoCallerControlledInput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	command := "credential-shaped-command-DO-NOT-LOG"

	code := cli.Run(context.Background(), []string{command}, &stdout, &stderr)

	wantCode, wantStderr := 2, "codex-proxy: unknown command\n"
	if pendingPolicy(t) {
		wantCode, wantStderr = 1, "legacy_compatibility_pending\n"
	}
	if code != wantCode || stdout.Len() != 0 {
		t.Fatalf("Run(unknown) code=%d stdout=%q, want %d and empty stdout", code, stdout.String(), wantCode)
	}
	if got := stderr.String(); got != wantStderr {
		t.Fatalf("Run(unknown) stderr = %q, want %q", got, wantStderr)
	}
	if strings.Contains(stderr.String(), command) {
		t.Fatalf("Run(unknown) echoed caller-controlled command: %q", stderr.String())
	}
}

func TestRootUsageAdvertisesSubscriptions(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := cli.Run(context.Background(), nil, &stdout, &stderr)

	if code != 2 || stdout.Len() != 0 {
		t.Fatalf("Run() code=%d stdout=%q, want code 2 and empty stdout", code, stdout.String())
	}
	if got, want := stderr.String(), "usage: codex-proxy <serve|version|auth|keys|subscriptions|usage|data>\n"; got != want {
		t.Fatalf("Run() stderr = %q, want %q", got, want)
	}
}

// ---- composed multi-provider runtime (external, local upstreams only) ----

const (
	sessionOne = "0f8fad5b-d9cb-469f-a165-70867728950e"
	sessionTwo = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
)

// lockedBuffer is the running server's goroutine-safe stderr.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runtimeLogLine returns the structured request_complete line of requestID.
func (b *lockedBuffer) runtimeLogLine(t *testing.T, requestID string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(b.String(), "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && event["request_id"] == requestID {
			return event
		}
	}
	t.Fatalf("no runtime log line for %s in %q", requestID, b.String())
	return nil
}

func gatewayConfig(t *testing.T, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `model_namespace_separator: ":"
subscriptions:
  - name: pro
    type: chatgpt_codex
    plan: pro
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases:
  gpt-pro:
    display_name: GPT Pro
    targets: ["pro:gpt-5.5"]
    surfaces: [anthropic]
denylist: []
settings:
  keepalive_interval: "0"
  models_refresh: "0"
  error_diagnostics_enabled: true
` + extra
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// gatewayRuntime is one real composed serve with a local native upstream
// and an injected Codex round tripper; nothing leaves the host.
type gatewayRuntime struct {
	t       *testing.T
	dataDir string
	key     string
	base    string
	stderr  *lockedBuffer
	cancel  context.CancelFunc
	done    chan int
	stopped bool
}

func startGatewayRuntime(t *testing.T, configPath string, native http.Handler, codexResponses func(*http.Request) (*http.Response, error)) *gatewayRuntime {
	t.Helper()
	dataDir := secureDataDir(t)
	document, _ := cliAuthDocument(t, "pro")
	source := filepath.Join(t.TempDir(), "pro.json")
	if err := os.WriteFile(source, document, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	base := cli.Options{DataDir: dataDir, ConfigPath: configPath}
	if code := cli.RunWithOptions(context.Background(), []string{"auth", "import", "--subscription", "pro", "--auth-file", source}, &stdout, &stderr, base); code != 0 {
		t.Fatalf("auth import: %q", stderr.String())
	}
	stdout.Reset()
	if code := cli.RunWithOptions(context.Background(), []string{"keys", "issue", "--user", "operator", "--device", "laptop", "--application", "claude-code"}, &stdout, &stderr, base); code != 0 {
		t.Fatalf("keys issue: %q", stderr.String())
	}
	var key string
	for _, line := range strings.Split(stdout.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "key="); ok {
			key = value
		}
	}
	upstream := httptest.NewServer(native)
	t.Cleanup(upstream.Close)
	codexClient := &http.Client{Transport: cliRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.String(), "https://chatgpt.com/backend-api/codex/models") {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: request,
				Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.5","context_window":272000,"max_context_window":272000}]}`))}, nil
		}
		if request.Method != http.MethodPost || request.URL.String() != "https://chatgpt.com/backend-api/codex/responses" {
			t.Errorf("unexpected Codex call %s %s", request.Method, request.URL)
			return nil, errors.New("unexpected Codex call")
		}
		return codexResponses(request)
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &gatewayRuntime{t: t, dataDir: dataDir, key: key, base: "http://" + listener.Addr().String(),
		stderr: &lockedBuffer{}, cancel: cancel, done: make(chan int, 1)}
	go func() {
		run.done <- cli.RunWithOptions(ctx, []string{"serve"}, io.Discard, run.stderr, cli.Options{
			DataDir: dataDir, ConfigPath: configPath, Listener: listener, AnthropicOrigin: upstream.URL,
			UpstreamClients: map[credentials.Subscription]*http.Client{credentials.Pro: codexClient},
		})
	}()
	t.Cleanup(run.stop)
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := http.Get(run.base + "/health")
		if err == nil {
			_ = response.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runtime did not start: %q", run.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return run
}

func (r *gatewayRuntime) stop() {
	if r.stopped {
		return
	}
	r.stopped = true
	r.cancel()
	select {
	case code := <-r.done:
		if code != 0 {
			r.t.Errorf("serve exit code %d: %q", code, r.stderr.String())
		}
	case <-time.After(20 * time.Second):
		r.t.Error("serve did not stop")
	}
}

type gatewayResponse struct {
	status    int
	requestID string
	header    http.Header
	body      string
}

func (r *gatewayRuntime) do(method, path, body string, header map[string]string) gatewayResponse {
	r.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequest(method, r.base+path, reader)
	if err != nil {
		r.t.Fatal(err)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return gatewayResponse{status: response.StatusCode, requestID: response.Header.Get("X-Request-ID"), header: response.Header, body: string(raw)}
}

// message posts one unpinned Messages request authenticated with the
// local key and carrying the client's own Anthropic credential.
func (r *gatewayRuntime) message(session, model string, turns ...string) gatewayResponse {
	r.t.Helper()
	header := map[string]string{httpserver.LocalKeyHeader: r.key, "Authorization": "Bearer claude-oauth", "anthropic-version": "2023-06-01"}
	if session != "" {
		header["X-Claude-Code-Session-Id"] = session
	}
	return r.do(http.MethodPost, "/anthropic/v1/messages", conversationBody(model, turns...), header)
}

// conversationBody alternates user and assistant string turns.
func conversationBody(model string, turns ...string) string {
	messages := make([]string, 0, len(turns))
	for index, turn := range turns {
		role := "user"
		if index%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, `{"role":"`+role+`","content":`+strconv.Quote(turn)+`}`)
	}
	return `{"model":"` + model + `","max_tokens":16,"messages":[` + strings.Join(messages, ",") + `]}`
}

func handoffDocument(objective string) string {
	return `{"version":1,"objective":"` + objective + `","established_facts":[],"decisions":[],"constraints":[],` +
		`"completed_work":[],"relevant_identifiers":[],"tool_and_artifact_state":[],"unresolved_issues":[],"next_actions":[]}`
}

func nativeMessage(text string, input, output, cacheRead, cacheWrite int) string {
	return fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":%s}],`+
		`"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}`,
		strconv.Quote(text), input, output, cacheRead, cacheWrite)
}

func codexSSE(request *http.Request, text string, input, output int) *http.Response {
	body := "event: response.output_item.done\ndata: " +
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"item_1","type":"message","role":"assistant","content":[{"type":"output_text","text":` + strconv.Quote(text) + `}]}}` + "\n\n" +
		"event: response.completed\ndata: " +
		fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":%d,"output_tokens":%d}}}`, input, output) + "\n\n"
	header := make(http.Header)
	header.Set("Content-Type", "text/event-stream")
	return &http.Response{StatusCode: http.StatusOK, Header: header, Request: request, Body: io.NopCloser(strings.NewReader(body))}
}

func isSummaryRequest(body []byte) bool { return bytes.Contains(body, []byte("handoff summary")) }

// TestMeteringIntegrationEndToEnd composes the real runtime and proves the
// provider-aware rows: a native inference row (anthropic/active-oauth, no
// Codex subscription), a Codex inference row (openai/pro), and one handoff
// row per summary direction attributed to the committed source binding
// with the initiating target request as parent; nullable pre-route request
// logs; the documented pinned pre-dispatch attribution; and every closed
// section-13 field through requestAudit -> RequestCompletion ->
// runtimeLogger -> diagnostics JSONL, with no provider text surviving.
func TestMeteringIntegrationEndToEnd(t *testing.T) {
	var nativeCalls, nativeSummaries atomic.Int32
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get(httpserver.LocalKeyHeader) != "" || r.Header.Get("Authorization") != "Bearer claude-oauth" {
			t.Errorf("native upstream credentials: local=%q auth=%q", r.Header.Get(httpserver.LocalKeyHeader), r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case isSummaryRequest(body):
			nativeSummaries.Add(1)
			w.Header().Set("Request-Id", "req_summary")
			_, _ = io.WriteString(w, nativeMessage(handoffDocument("from claude"), 40, 9, 0, 3))
		case bytes.Contains(body, []byte(`"claude-bad"`)):
			w.Header().Set("Request-Id", "req_bad")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"SECRET_PROVIDER_TEXT"}}`)
		default:
			nativeCalls.Add(1)
			w.Header().Set("Request-Id", "req_native")
			_, _ = io.WriteString(w, nativeMessage("hello", 11, 7, 2, 1))
		}
	})
	var codexSummaries atomic.Int32
	codexResponses := func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		if strings.Contains(request.Header.Get("Authorization"), "claude-oauth") {
			t.Error("Anthropic OAuth reached Codex")
		}
		if isSummaryRequest(body) {
			codexSummaries.Add(1)
			return codexSSE(request, handoffDocument("from codex"), 30, 5), nil
		}
		return codexSSE(request, "codex answer", 20, 4), nil
	}
	run := startGatewayRuntime(t, gatewayConfig(t, ""), native, codexResponses)

	first := run.message(sessionOne, "claude-sonnet-4-5", "zero", "z", "one")
	second := run.message(sessionOne, "gpt-pro", "one", "hello", "two")
	third := run.message(sessionOne, "claude-sonnet-4-5", "one", "hello", "two", "codex answer", "three")
	for _, response := range []gatewayResponse{first, second, third} {
		if response.status != http.StatusOK || response.requestID == "" {
			t.Fatalf("inference = %d %q stderr=%q", response.status, response.body, run.stderr.String())
		}
	}
	if nativeSummaries.Load() != 1 || codexSummaries.Load() != 1 || nativeCalls.Load() != 2 {
		t.Fatalf("summaries native=%d codex=%d native inferences=%d", nativeSummaries.Load(), codexSummaries.Load(), nativeCalls.Load())
	}
	preRoute := run.do(http.MethodPost, "/anthropic/v1/messages", `{"model":`, map[string]string{httpserver.LocalKeyHeader: run.key})
	unauthenticated := run.do(http.MethodPost, "/anthropic/v1/messages", conversationBody("claude-sonnet-4-5", "x"), nil)
	pinnedPreDispatch := run.do(http.MethodPost, "/s/pro/anthropic/v1/messages", `{"model":`, map[string]string{"x-api-key": run.key})
	upstreamError := run.message("", "claude-bad", "x")
	if preRoute.status != 400 || unauthenticated.status != 401 || pinnedPreDispatch.status != 400 || upstreamError.status != 400 {
		t.Fatalf("failure statuses = %d %d %d %d", preRoute.status, unauthenticated.status, pinnedPreDispatch.status, upstreamError.status)
	}

	// Closed section-13 fields in the structured runtime log.
	line := run.stderr.runtimeLogLine(t, second.requestID)
	for field, want := range map[string]string{
		"provider_kind": "openai", "account_route": "pro", "transition_direction": "anthropic_to_openai",
		"handoff_outcome": "generated", "handoff_failure": "none", "commit_state": "committed", "transport_outcome": "complete",
	} {
		if line[field] != want {
			t.Errorf("codex completion %s = %v, want %s (%v)", field, line[field], want, line)
		}
	}
	line = run.stderr.runtimeLogLine(t, first.requestID)
	for field, want := range map[string]string{
		"provider_kind": "anthropic", "account_route": "active-oauth", "transport_outcome": "complete",
		"observer_outcome": "recorded", "commit_state": "committed", "handoff_outcome": "not_needed",
	} {
		if line[field] != want {
			t.Errorf("native completion %s = %v, want %s (%v)", field, line[field], want, line)
		}
	}
	if line := run.stderr.runtimeLogLine(t, third.requestID); line["transition_direction"] != "openai_to_anthropic" || line["handoff_outcome"] != "generated" {
		t.Errorf("reverse switch completion = %v", line)
	}
	run.stop()
	if strings.Contains(run.stderr.String(), "SECRET_PROVIDER_TEXT") || strings.Contains(run.stderr.String(), "claude-oauth") {
		t.Fatalf("provider text or credential reached stderr: %q", run.stderr.String())
	}

	database, err := store.Open(run.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	type usage struct {
		requestID, provider, route, kind, requested, actual string
		subscription, parent                                sql.NullString
		input, output, cacheRead, cacheWrite                int64
		user                                                string
	}
	rows, err := database.Query(`SELECT request_id, provider, account_route, request_kind, requested_model, actual_model,
		subscription, parent_request_id, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, user FROM usage_records`)
	if err != nil {
		t.Fatal(err)
	}
	var usages []usage
	for rows.Next() {
		var u usage
		if err := rows.Scan(&u.requestID, &u.provider, &u.route, &u.kind, &u.requested, &u.actual, &u.subscription, &u.parent,
			&u.input, &u.output, &u.cacheRead, &u.cacheWrite, &u.user); err != nil {
			t.Fatal(err)
		}
		usages = append(usages, u)
	}
	_ = rows.Close()
	find := func(match func(usage) bool) usage {
		t.Helper()
		var found []usage
		for _, u := range usages {
			if match(u) {
				found = append(found, u)
			}
		}
		if len(found) != 1 {
			t.Fatalf("matching usage rows = %d in %+v", len(found), usages)
		}
		return found[0]
	}
	nativeRow := find(func(u usage) bool { return u.requestID == first.requestID })
	if nativeRow.provider != "anthropic" || nativeRow.route != "active-oauth" || nativeRow.kind != "inference" || nativeRow.subscription.Valid ||
		nativeRow.parent.Valid || nativeRow.input != 11 || nativeRow.output != 7 || nativeRow.cacheRead != 2 || nativeRow.cacheWrite != 1 || nativeRow.user != "operator" {
		t.Fatalf("native row = %+v", nativeRow)
	}
	codexRow := find(func(u usage) bool { return u.kind == "inference" && u.provider == "openai" })
	if !strings.HasPrefix(codexRow.requestID, second.requestID) || codexRow.route != "pro" || codexRow.subscription.String != "pro" ||
		codexRow.requested != "gpt-pro" || codexRow.actual != "gpt-5.5" || codexRow.input != 20 {
		t.Fatalf("codex row = %+v", codexRow)
	}
	claudeHandoff := find(func(u usage) bool { return u.kind == "handoff" && u.provider == "anthropic" })
	if claudeHandoff.parent.String != second.requestID || claudeHandoff.requestID == second.requestID || claudeHandoff.route != "active-oauth" ||
		claudeHandoff.subscription.Valid || claudeHandoff.actual != "claude-sonnet-4-5" || claudeHandoff.input != 40 || claudeHandoff.cacheWrite != 3 || claudeHandoff.user != "operator" {
		t.Fatalf("anthropic-source handoff row = %+v", claudeHandoff)
	}
	codexHandoff := find(func(u usage) bool { return u.kind == "handoff" && u.provider == "openai" })
	if codexHandoff.parent.String != third.requestID || codexHandoff.route != "pro" || codexHandoff.subscription.String != "pro" ||
		codexHandoff.requested != "gpt-pro" || codexHandoff.actual != "gpt-5.5" || codexHandoff.input != 30 || codexHandoff.user != "operator" {
		t.Fatalf("codex-source handoff row = %+v", codexHandoff)
	}
	if len(usages) != 5 {
		t.Fatalf("usage rows = %d, want 5 (no row for failures)", len(usages))
	}

	type logRow struct {
		provider, route, subscription, user, upstream sql.NullString
		origin                                        string
		cacheRead                                     int64
	}
	logOf := func(requestID string) logRow {
		t.Helper()
		var row logRow
		if err := database.QueryRow(`SELECT provider, account_route, subscription, user, upstream_endpoint, origin, cache_read_tokens
			FROM request_log WHERE request_id = ?`, requestID).Scan(&row.provider, &row.route, &row.subscription, &row.user, &row.upstream, &row.origin, &row.cacheRead); err != nil {
			t.Fatalf("request log %s: %v", requestID, err)
		}
		return row
	}
	if row := logOf(first.requestID); row.provider.String != "anthropic" || row.route.String != "active-oauth" || row.subscription.Valid ||
		row.upstream.String != "https://api.anthropic.com/v1/messages" || row.origin != "provider" || row.cacheRead != 2 {
		t.Fatalf("native request log = %+v", row)
	}
	if row := logOf(second.requestID); row.provider.String != "openai" || row.route.String != "pro" || row.subscription.String != "pro" {
		t.Fatalf("codex request log = %+v", row)
	}
	if row := logOf(preRoute.requestID); row.provider.Valid || row.route.Valid || row.subscription.Valid || row.user.String != "operator" {
		t.Fatalf("unpinned pre-route request log = %+v", row)
	}
	if row := logOf(unauthenticated.requestID); row.provider.Valid || row.route.Valid || row.subscription.Valid || row.user.Valid {
		t.Fatalf("unauthenticated request log = %+v", row)
	}
	if row := logOf(pinnedPreDispatch.requestID); row.provider.String != "openai" || row.route.String != "pro" || row.subscription.String != "pro" {
		t.Fatalf("pinned pre-dispatch request log = %+v", row)
	}
	if row := logOf(upstreamError.requestID); row.provider.String != "anthropic" || row.origin != "provider" {
		t.Fatalf("native upstream error request log = %+v", row)
	}

	// Sanitized JSONL: the relayed upstream error carries its closed fields
	// and safe request ID, never provider text or credentials.
	jsonl, err := os.ReadFile(filepath.Join(run.dataDir, "diagnostics", "errors.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var upstreamEvent map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(jsonl)), "\n") {
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) == nil && event["request_id"] == upstreamError.requestID {
			upstreamEvent = event
		}
	}
	for field, want := range map[string]string{
		"provider_kind": "anthropic", "account_route": "active-oauth", "transport_outcome": "upstream_error",
		"commit_state": "precommit", "upstream_request_id": "req_bad", "observer_outcome": "missing",
	} {
		if upstreamEvent[field] != want {
			t.Errorf("diagnostic %s = %v, want %s (%v)", field, upstreamEvent[field], want, upstreamEvent)
		}
	}
	for _, forbidden := range []string{"SECRET_PROVIDER_TEXT", "claude-oauth", "cdx_", "Bearer"} {
		if strings.Contains(string(jsonl), forbidden) {
			t.Fatalf("diagnostics JSONL leaked %q", forbidden)
		}
	}

	// The operator summary groups the same rows.
	var stdout, stderr bytes.Buffer
	if code := cli.RunWithOptions(context.Background(), []string{"usage", "summary"}, &stdout, &stderr, cli.Options{DataDir: run.dataDir}); code != 0 {
		t.Fatalf("usage summary: %q", stderr.String())
	}
	want := "PROVIDER  ACCOUNT_ROUTE  KIND  MODEL  REQUESTS  INPUT  OUTPUT  CACHE_READ  CACHE_WRITE  REASONING  CACHE_HIT_RATIO\n" +
		"openai  pro  inference  gpt-5.5  1  20  4  0  0  0  0.000000\n" +
		"openai  pro  handoff  gpt-5.5  1  30  5  0  0  0  0.000000\n" +
		"anthropic  active-oauth  inference  claude-sonnet-4-5  2  22  14  4  2  0  0.142857\n" +
		"anthropic  active-oauth  handoff  claude-sonnet-4-5  1  40  9  0  3  0  0.000000\n"
	if stdout.String() != want {
		t.Fatalf("usage summary\n got %q\nwant %q", stdout.String(), want)
	}
}

// gate parks upstream calls of one scenario until released.
type gate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{entered: make(chan struct{}, 8), release: make(chan struct{})} }

func (g *gate) park() {
	if !g.armed.Load() {
		return
	}
	g.entered <- struct{}{}
	<-g.release
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream call never arrived")
	}
}

// TestConcreteSharedProviderCapacityAndEnvelope composes the real
// constructors with single-slot pools and proves, black-box: native
// inference, native count, native model detail, and the Anthropic-source
// summary share exactly one normal native pool; Codex inference and the
// Codex-source summary share the one normal pool of their subscription;
// discovery alone uses its dedicated pool; the handoff semaphore is taken
// before the source provider's capacity; exhaustion fails locally before any
// upstream call (429, fail-open handoff, or the local-only catalogue); and
// every token returns. It also pins the default retained-memory envelope.
func TestConcreteSharedProviderCapacityAndEnvelope(t *testing.T) {
	// Default envelope: 509.9765625 MiB, under the fixed 512 MiB ceiling.
	defaults, err := config.Load(gatewayConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	retained, err := defaults.RetainedBufferBytes()
	if err != nil || retained != int64(509.9765625*(1<<20)) || retained > 512<<20 {
		t.Fatalf("default retained envelope = %d (%v)", retained, err)
	}
	extra := "anthropic:\n  max_concurrency: 1\n  discovery_max_concurrency: 1\nhandoff:\n  max_concurrency: 1\n"
	singleSlot, err := config.Load(gatewayConfig(t, extra))
	if err != nil {
		t.Fatal(err)
	}
	if small, err := singleSlot.RetainedBufferBytes(); err != nil || small >= retained {
		t.Fatalf("single-slot envelope = %d (%v)", small, err)
	}

	nativeHold, summaryHold, discoveryHold, codexHold := newGate(), newGate(), newGate(), newGate()
	var nativeSummaries, codexSummaries, discoveries atomic.Int32
	nativeModels := map[string]*atomic.Int32{}
	var modelsMu sync.Mutex
	hit := func(model string) {
		modelsMu.Lock()
		defer modelsMu.Unlock()
		if nativeModels[model] == nil {
			nativeModels[model] = &atomic.Int32{}
		}
		nativeModels[model].Add(1)
	}
	hits := func(model string) int32 {
		modelsMu.Lock()
		defer modelsMu.Unlock()
		if nativeModels[model] == nil {
			return 0
		}
		return nativeModels[model].Load()
	}
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			discoveries.Add(1)
			discoveryHold.park()
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-listed","type":"model"}],"has_more":false,"first_id":"claude-listed","last_id":"claude-listed"}`)
		case r.Method == http.MethodGet:
			hit(strings.TrimPrefix(r.URL.Path, "/v1/models/"))
			_, _ = io.WriteString(w, `{"id":"detail","type":"model"}`)
		case isSummaryRequest(body):
			nativeSummaries.Add(1)
			summaryHold.park()
			_, _ = io.WriteString(w, nativeMessage(handoffDocument("from claude"), 5, 5, 0, 0))
		default:
			var request struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &request)
			hit(request.Model)
			if request.Model == "claude-hold" {
				nativeHold.park()
			}
			if r.URL.Path == "/v1/messages/count_tokens" {
				_, _ = io.WriteString(w, `{"input_tokens":3}`)
				return
			}
			_, _ = io.WriteString(w, nativeMessage("native", 3, 1, 0, 0))
		}
	})
	codexResponses := func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		if isSummaryRequest(body) {
			codexSummaries.Add(1)
			return codexSSE(request, handoffDocument("from codex"), 5, 5), nil
		}
		if bytes.Contains(body, []byte("hold-codex")) {
			codexHold.park()
		}
		return codexSSE(request, "codex", 3, 1), nil
	}
	// The Codex subscription gets exactly one normal slot.
	single := gatewayConfig(t, extra)
	body, err := os.ReadFile(single)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(single, bytes.Replace(body, []byte("concurrency_limit: 0"), []byte("concurrency_limit: 1"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	run := startGatewayRuntime(t, single, native, codexResponses)

	sessionC, sessionD := "1b4e28ba-2fa1-41d2-883f-0016d3cca427", "6fa459ea-ee8a-4ca4-894e-db77e160355e"
	ok := func(response gatewayResponse, what string) {
		t.Helper()
		if response.status != http.StatusOK {
			t.Fatalf("%s = %d %q stderr=%q", what, response.status, response.body, run.stderr.String())
		}
	}
	local429 := func(response gatewayResponse, what string) {
		t.Helper()
		if response.status != http.StatusTooManyRequests || !strings.Contains(response.body, "rate_limit_error") {
			t.Fatalf("%s = %d %q, want a local 429", what, response.status, response.body)
		}
	}
	handoff := func(response gatewayResponse) (string, string) {
		line := run.stderr.runtimeLogLine(t, response.requestID)
		outcome, _ := line["handoff_outcome"].(string)
		failure, _ := line["handoff_failure"].(string)
		return outcome, failure
	}
	ok(run.message(sessionOne, "claude-sonnet-4-5", "zero", "z", "one"), "bind session one to Anthropic")
	ok(run.message(sessionTwo, "gpt-pro", "zero", "z", "one"), "bind session two to Codex")
	ok(run.message(sessionC, "claude-sonnet-4-5", "zero", "z", "one"), "bind session C to Anthropic")
	ok(run.message(sessionD, "claude-sonnet-4-5", "zero", "z", "one"), "bind session D to Anthropic")

	// 1. Saturate the one normal native pool with a held inference.
	nativeHold.armed.Store(true)
	held := make(chan gatewayResponse, 1)
	go func() { held <- run.message("", "claude-hold", "x") }()
	nativeHold.waitEntered(t)
	local429(run.message("", "claude-other", "x"), "native inference while native is saturated")
	// F-203 (S123): native count has its own pool, so it is served while
	// native inference capacity is saturated instead of the former 429.
	ok(run.do(http.MethodPost, "/anthropic/v1/messages/count_tokens", conversationBody("claude-count", "x"),
		map[string]string{httpserver.LocalKeyHeader: run.key}), "native count while native inference is saturated")
	if hits("claude-count") != 1 {
		t.Fatalf("native count under inference saturation reached Anthropic %d times, want 1", hits("claude-count"))
	}
	local429(run.do(http.MethodGet, "/anthropic/v1/models/claude-other", "", map[string]string{httpserver.LocalKeyHeader: run.key}),
		"native model detail while native is saturated")
	switched := run.message(sessionOne, "gpt-pro", "one", "native", "two")
	ok(switched, "Anthropic-to-Codex switch while native is saturated")
	if outcome, failure := handoff(switched); outcome != "failed_open" || failure != "capacity" || nativeSummaries.Load() != 0 {
		t.Fatalf("Anthropic-source summary under native saturation = %s/%s (summaries %d)", outcome, failure, nativeSummaries.Load())
	}
	// Discovery uses only its own pool: it still reaches Anthropic.
	models := run.do(http.MethodGet, "/anthropic/v1/models", "", map[string]string{httpserver.LocalKeyHeader: run.key})
	if models.status != http.StatusOK || !strings.Contains(models.body, `"claude-listed"`) || discoveries.Load() != 1 {
		t.Fatalf("discovery under native saturation = %d %q", models.status, models.body)
	}
	if hits("claude-other") != 0 {
		t.Fatal("a saturated native call reached Anthropic")
	}
	nativeHold.armed.Store(false)
	nativeHold.open()
	ok(<-held, "held native inference")
	ok(run.message("", "claude-other", "x"), "native inference after release")

	// 2. Saturate the Codex subscription's one normal pool.
	codexHold.armed.Store(true)
	heldCodex := make(chan gatewayResponse, 1)
	go func() { heldCodex <- run.message("", "gpt-pro", "hold-codex") }()
	codexHold.waitEntered(t)
	local429(run.message("", "gpt-pro", "x"), "Codex inference while Codex is saturated")
	back := run.message(sessionTwo, "claude-sonnet-4-5", "one", "codex", "two")
	ok(back, "Codex-to-Anthropic switch while Codex is saturated")
	if outcome, failure := handoff(back); outcome != "failed_open" || failure != "capacity" || codexSummaries.Load() != 0 {
		t.Fatalf("Codex-source summary under Codex saturation = %s/%s (summaries %d)", outcome, failure, codexSummaries.Load())
	}
	codexHold.armed.Store(false)
	codexHold.open()
	ok(<-heldCodex, "held Codex inference")
	ok(run.message("", "gpt-pro", "x"), "Codex inference after release")

	// 3. Saturate discovery: the next list is the local catalogue alone.
	discoveryHold.armed.Store(true)
	heldList := make(chan gatewayResponse, 1)
	go func() {
		heldList <- run.do(http.MethodGet, "/anthropic/v1/models", "", map[string]string{httpserver.LocalKeyHeader: run.key})
	}()
	discoveryHold.waitEntered(t)
	localOnly := run.do(http.MethodGet, "/anthropic/v1/models", "", map[string]string{httpserver.LocalKeyHeader: run.key})
	if localOnly.status != http.StatusOK || strings.Contains(localOnly.body, "claude-listed") || !strings.Contains(localOnly.body, `"gpt-pro"`) {
		t.Fatalf("discovery while saturated = %d %q", localOnly.status, localOnly.body)
	}
	// Native inference is unaffected by discovery saturation.
	ok(run.message("", "claude-other", "x"), "native inference while discovery is saturated")
	discoveryHold.armed.Store(false)
	discoveryHold.open()
	if listed := <-heldList; listed.status != http.StatusOK {
		t.Fatalf("held discovery = %d", listed.status)
	}

	// 4. The handoff semaphore is acquired before the source provider's
	// capacity: with one handoff slot held by a parked summary, a second
	// switch fails open without contacting its source provider.
	summaryHold.armed.Store(true)
	heldSwitch := make(chan gatewayResponse, 1)
	go func() { heldSwitch <- run.message(sessionC, "gpt-pro", "one", "native", "two") }()
	summaryHold.waitEntered(t)
	second := run.message(sessionD, "gpt-pro", "one", "native", "two")
	ok(second, "second switch while the handoff slot is held")
	if outcome, failure := handoff(second); outcome != "failed_open" || failure != "capacity" || nativeSummaries.Load() != 1 {
		t.Fatalf("second switch = %s/%s (native summaries %d)", outcome, failure, nativeSummaries.Load())
	}
	summaryHold.armed.Store(false)
	summaryHold.open()
	first := <-heldSwitch
	ok(first, "held switch")
	if outcome, _ := handoff(first); outcome != "generated" {
		t.Fatalf("held switch outcome = %s", outcome)
	}
	// Every token came back: each class works once more.
	ok(run.message("", "claude-other", "x"), "native after all releases")
	ok(run.message("", "gpt-pro", "x"), "Codex after all releases")
}

func TestDataCommandIsRoutedWithFixedGrammarFailure(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"data", "/private/secret-path"}, &stdout, &stderr, cli.Options{})
	if code != 2 || stdout.Len() != 0 || stderr.String() != "invalid_grammar\n" {
		t.Fatalf("data routing: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

// TestNativeMeteringWithCompressingUpstream is the composed F-002
// regression. Claude Code 2.1.318 sends "Accept-Encoding: gzip, deflate, br,
// zstd"; the real Anthropic edge compresses whenever that is offered, but the
// earlier composed tests used a native stub that never compressed, so they
// passed while every live native turn logged observer_outcome=not_applicable
// and wrote no usage row. This stub negotiates like the edge: through the
// real runtime, a gzip-offering client must still get exact usage rows for
// a buffered and a streaming reply, and must receive the plain, valid entity.
func TestNativeMeteringWithCompressingUpstream(t *testing.T) {
	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_s","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"usage":{"input_tokens":3412,"cache_creation_input_tokens":640,"cache_read_input_tokens":9000,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: ping\n" + `data: {"type":"ping"}` + "\n\n" +
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}` + "\n\n" +
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":57}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	buffered := nativeMessage("hello", 11, 7, 2, 1)
	var mu sync.Mutex
	var offered []string
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		values := strings.Join(r.Header.Values("Accept-Encoding"), ",")
		mu.Lock()
		offered = append(offered, values)
		mu.Unlock()
		reply, contentType := buffered, "application/json"
		if bytes.Contains(body, []byte(`"stream":true`)) {
			reply, contentType = stream, "text/event-stream; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Vary", "Accept-Encoding")
		if strings.Contains(strings.ToLower(values), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, reply)
			_ = zw.Close()
			return
		}
		_, _ = io.WriteString(w, reply)
	})
	codexResponses := func(request *http.Request) (*http.Response, error) {
		t.Errorf("unexpected Codex call %s", request.URL)
		return nil, errors.New("unexpected Codex call")
	}
	run := startGatewayRuntime(t, gatewayConfig(t, ""), native, codexResponses)
	header := map[string]string{httpserver.LocalKeyHeader: run.key, "Authorization": "Bearer claude-oauth",
		"anthropic-version": "2023-06-01", "Accept-Encoding": "gzip, deflate, br, zstd"}
	nonstream := run.do(http.MethodPost, "/anthropic/v1/messages",
		`{"model":"claude-haiku-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, header)
	streaming := run.do(http.MethodPost, "/anthropic/v1/messages",
		`{"model":"claude-haiku-5-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, header)
	for _, tc := range []struct {
		name  string
		got   gatewayResponse
		reply string
	}{{"buffered", nonstream, buffered}, {"streaming", streaming, stream}} {
		if tc.got.status != http.StatusOK || tc.got.requestID == "" || tc.got.header.Get("Content-Encoding") != "" || tc.got.body != tc.reply {
			t.Fatalf("%s: client got %d encoding=%q body=%q stderr=%q", tc.name, tc.got.status,
				tc.got.header.Get("Content-Encoding"), tc.got.body, run.stderr.String())
		}
		if line := run.stderr.runtimeLogLine(t, tc.got.requestID); line["observer_outcome"] != "recorded" || line["provider_kind"] != "anthropic" {
			t.Fatalf("%s: completion = %v", tc.name, line)
		}
	}
	if !json.Valid([]byte(nonstream.body)) || !strings.HasPrefix(streaming.header.Get("Content-Type"), "text/event-stream") {
		t.Fatal("client entity is not a valid JSON object / SSE stream")
	}
	mu.Lock()
	if len(offered) != 2 || offered[0] != "identity" || offered[1] != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity for both inferences", offered)
	}
	mu.Unlock()
	run.stop()

	database, err := store.Open(run.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	type usage struct {
		provider, route, kind, model         string
		input, output, cacheRead, cacheWrite int64
	}
	rowOf := func(requestID string) usage {
		t.Helper()
		var u usage
		if err := database.QueryRow(`SELECT provider, account_route, request_kind, actual_model, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens FROM usage_records WHERE request_id = ?`, requestID).
			Scan(&u.provider, &u.route, &u.kind, &u.model, &u.input, &u.output, &u.cacheRead, &u.cacheWrite); err != nil {
			t.Fatalf("usage row %s: %v", requestID, err)
		}
		return u
	}
	if got, want := rowOf(nonstream.requestID), (usage{"anthropic", "active-oauth", "inference", "claude-haiku-5-5", 11, 7, 2, 1}); got != want {
		t.Fatalf("buffered usage row = %+v, want %+v", got, want)
	}
	if got, want := rowOf(streaming.requestID), (usage{"anthropic", "active-oauth", "inference", "claude-haiku-5-5", 3412, 57, 9000, 640}); got != want {
		t.Fatalf("streaming usage row = %+v, want %+v", got, want)
	}
}
