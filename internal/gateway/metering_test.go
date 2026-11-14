package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/transition"
)

// meteringRig serves the real gateway behind the real protected HTTP chain
// with a real SQLite recorder, the real session coordinator, and the same
// metering and diagnostic wiring the composition root installs.
type meteringRig struct {
	*gwRig
	t           *testing.T
	db          *store.Store
	server      http.Handler
	key         string
	mu          sync.Mutex
	completions map[string]httpserver.RequestCompletion
}

func newMeteringRig(t *testing.T) *meteringRig {
	t.Helper()
	g := newGatewayRig(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	issued, err := clientkeys.New(db).Issue(context.Background(), clientkeys.Attributes{User: "operator", Device: "laptop", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	recorder := meter.NewRecorder(db, meter.RecorderOptions{})
	m := &meteringRig{gwRig: g, t: t, db: db, key: issued.Plaintext, completions: map[string]httpserver.RequestCompletion{}}

	policy, err := transition.EmbeddedPolicy()
	if err != nil {
		t.Fatal(err)
	}
	markerKey := bytes.Repeat([]byte{'k'}, 32)
	anchorKey, err := transition.NewAnchorKey(bytes.NewReader(bytes.Repeat([]byte{'a'}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	limits := transition.DefaultLimits()
	limits.MaxRequestBytes = 1 << 20
	coord, err := transition.NewSessionCoordinator(transition.CoordinatorConfig{
		Stateless: transition.NewStateless(policy, markerKey), Policy: policy, MarkerKey: markerKey, AnchorKey: anchorKey,
		Summaries: map[provider.Kind]transition.SummaryGenerator{provider.KindAnthropic: g.anth, provider.KindOpenAI: g.codexGen},
		Handoff:   g.handoff,
		RecordSummaryUsage: func(ctx context.Context, u transition.SummaryUsage) {
			record, _ := httpserver.ClientKeyFromContext(ctx)
			parent := u.ParentRequestID
			recorder.RecordUsage(ctx, meter.UsageRow{
				RequestID: httpserver.NewRequestID(), User: record.User, Device: record.Device, Application: record.Application,
				Surface: meter.SurfaceAnthropic, Subscription: u.Source.Subscription,
				RequestedModel: u.Source.RequestedModel, ActualModel: u.Source.ActualModel,
				ProviderUsage: canonical.ProviderUsage{InputTokens: u.Usage.Input, OutputTokens: u.Usage.Output},
				Status:        u.Usage.Status, Provider: meter.Provider(u.Source.Provider), AccountRoute: meter.AccountRoute(u.Source.AccountRoute),
				RequestKind: meter.KindHandoff, ParentRequestID: &parent,
			})
		},
		OnHandoff: func(ctx context.Context, r transition.HandoffReport) {
			if d, o, f, ok := HandoffDiagnostics(r); ok {
				httpserver.SetRequestHandoff(ctx, d, o, f)
			}
		},
		OnTerminal: func(ctx context.Context, e transition.TerminalEvent) {
			if outcome, committed, ok := TerminalTransport(e); ok {
				httpserver.SetRequestTerminal(ctx, outcome, committed)
			}
		},
		Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	gw, err := New(Config{
		Registry: g.registry, Coordinator: coord, Native: g.native, Codex: g.codex,
		Discovery: g.discovery, Detail: g.detail, NativeCounter: g.nativeCount, CodexCounter: g.codexCount,
		NativeHeaders: func(*http.Request) transition.NativeHeaderView { return fakeHeaders{} },
		Body:          httpserver.BodyFromContext,
		ClientKeyID: func(ctx context.Context) (string, bool) {
			record, ok := httpserver.ClientKeyFromContext(ctx)
			return record.ID, ok
		},
		RequestID:               httpserver.RequestIDFromContext,
		RegisterPanicTerminator: httpserver.RegisterPanicTerminator,
	})
	if err != nil {
		t.Fatal(err)
	}
	m.server = httpserver.NewHandlerWithOptions(health.NewRegistry(), 1<<20, httpserver.HandlerOptions{
		Keys: clientkeys.New(db), Gateway: gw, Recorder: recorder,
		RequestComplete: func(event httpserver.RequestCompletion) {
			m.mu.Lock()
			m.completions[event.RequestID] = event
			m.mu.Unlock()
		},
	})
	return m
}

// attributing wraps a rig adapter so, like the concrete adapters, it
// reports its binding once the request is handed to the provider.
func attributing(serve serveFunc) serveFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, body provider.BodyView,
		target transition.Target, selection *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		httpserver.SetRequestAttribution(ctx, gwBinding(target))
		return serve(ctx, w, r, body, target, selection, observer)
	}
}

func (m *meteringRig) send(method, path, contentType, body string, header map[string]string) (int, string) {
	m.t.Helper()
	var reader io.Reader = http.NoBody
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, path, reader)
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set(httpserver.LocalKeyHeader, m.key)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }() // a post-commit abort unwinds as http.ErrAbortHandler
		m.server.ServeHTTP(response, request)
	}()
	return response.Code, response.Header().Get("X-Request-ID")
}

type logAttribution struct {
	provider, route, subscription, user sql.NullString
	kind                                string
	status                              int
}

func (m *meteringRig) logRow(requestID string) logAttribution {
	m.t.Helper()
	var row logAttribution
	if err := m.db.QueryRow(`SELECT provider, account_route, subscription, user, request_kind, status FROM request_log WHERE request_id = ?`, requestID).
		Scan(&row.provider, &row.route, &row.subscription, &row.user, &row.kind, &row.status); err != nil {
		m.t.Fatalf("request log %s: %v", requestID, err)
	}
	return row
}

func (m *meteringRig) completion(requestID string) httpserver.RequestCompletion {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.completions[requestID]
}

// TestMeteringIntegrationGatewayPreRouteFailuresHaveNullProvider proves that
// every unpinned request refused before provider dispatch is logged with the
// authenticated identity and a null provider, account route, and
// subscription, as an inference row, with no usage row.
func TestMeteringIntegrationGatewayPreRouteFailuresHaveNullProvider(t *testing.T) {
	m := newMeteringRig(t)
	cases := []struct {
		name, method, path, contentType, body string
		header                                map[string]string
		status                                int
	}{
		{"unknown endpoint", http.MethodPost, "/anthropic/v1/unknown", "application/json", `{"model":"m"}`, nil, http.StatusNotFound},
		{"method", http.MethodGet, "/anthropic/v1/messages", "", "", nil, http.StatusMethodNotAllowed},
		{"media type", http.MethodPost, "/anthropic/v1/messages", "text/plain", `{"model":"m"}`, nil, http.StatusUnsupportedMediaType},
		{"model scan", http.MethodPost, "/anthropic/v1/messages", "application/json", `{"model":"a","model":"b"}`, nil, http.StatusBadRequest},
		{"session header", http.MethodPost, "/anthropic/v1/messages", "application/json", `{"model":"m","messages":[]}`,
			map[string]string{"X-Claude-Code-Session-Id": "NOT-A-UUID"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		status, requestID := m.send(tc.method, tc.path, tc.contentType, tc.body, tc.header)
		if status != tc.status || requestID == "" {
			t.Fatalf("%s: status %d, want %d", tc.name, status, tc.status)
		}
		row := m.logRow(requestID)
		if row.provider.Valid || row.route.Valid || row.subscription.Valid || row.user.String != "operator" || row.kind != "inference" || row.status != tc.status {
			t.Fatalf("%s: request log %+v", tc.name, row)
		}
		if got := m.completion(requestID); got.ProviderKind != "" || got.AccountRoute != "" || got.TransportOutcome != "" {
			t.Fatalf("%s: completion carries dispatch fields: %+v", tc.name, got)
		}
	}
	var usage int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&usage); err != nil || usage != 0 {
		t.Fatalf("usage rows = %d, %v", usage, err)
	}
}

// TestMeteringIntegrationGatewayDispatchAttributionAndNoRowCases proves the
// attribution and terminal diagnostics of dispatched requests, the
// source-attributed handoff row with its parent, and the no-row cases: an
// upstream rejection or a precommit panic writes a request log but no usage
// row, and a panic before dispatch stays unattributed.
func TestMeteringIntegrationGatewayDispatchAttributionAndNoRowCases(t *testing.T) {
	m := newMeteringRig(t)
	m.native.serve = attributing(m.committing("native", m.nativePool, nil))
	m.codex.serve = attributing(m.committing("codex", m.proPool, nil))
	session := map[string]string{"X-Claude-Code-Session-Id": "0f8fad5b-d9cb-469f-a165-70867728950e"}

	status, first := m.send(http.MethodPost, "/anthropic/v1/messages", "application/json",
		`{"model":"claude-a","messages":[{"role":"user","content":"zero"},{"role":"assistant","content":"z"},{"role":"user","content":"one"}]}`, session)
	if status != http.StatusOK {
		t.Fatalf("native status = %d", status)
	}
	if row := m.logRow(first); row.provider.String != "anthropic" || row.route.String != "active-oauth" || row.subscription.Valid {
		t.Fatalf("native request log = %+v", row)
	}
	if got := m.completion(first); got.TransportOutcome != diagnostics.TransportComplete || got.CommitState != diagnostics.CommitCommitted ||
		got.ProviderKind != diagnostics.ProviderAnthropic || got.HandoffOutcome != diagnostics.HandoffNotNeeded {
		t.Fatalf("native completion = %+v", got)
	}

	status, second := m.send(http.MethodPost, "/anthropic/v1/messages", "application/json",
		`{"model":"`+codexAlias+`","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"a"},{"role":"user","content":"two"}]}`, session)
	if status != http.StatusOK {
		t.Fatalf("codex status = %d", status)
	}
	if row := m.logRow(second); row.provider.String != "openai" || row.route.String != "pro" || row.subscription.String != "pro" {
		t.Fatalf("codex request log = %+v", row)
	}
	if got := m.completion(second); got.TransitionDirection != diagnostics.TransitionAnthropicToOpenAI ||
		got.HandoffOutcome != diagnostics.HandoffGenerated || got.HandoffFailure != diagnostics.HandoffFailureNone {
		t.Fatalf("switch completion = %+v", got)
	}
	var handoffID, parent, providerName, route string
	var subscription sql.NullString
	if err := m.db.QueryRow(`SELECT request_id, parent_request_id, provider, account_route, subscription FROM usage_records WHERE request_kind = 'handoff'`).
		Scan(&handoffID, &parent, &providerName, &route, &subscription); err != nil {
		t.Fatal(err)
	}
	if parent != second || handoffID == second || providerName != "anthropic" || route != "active-oauth" || subscription.Valid {
		t.Fatalf("handoff row id=%s parent=%s %s/%s/%v", handoffID, parent, providerName, route, subscription)
	}

	// An upstream rejection after dispatch: attributed log, no usage row.
	m.native.serve = attributing(func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ provider.BodyView,
		_ transition.Target, _ *modelregistry.Selection, observer provider.Observer) provider.Outcome {
		if observer.Reject(provider.FailureUpstreamStatus) == provider.RejectRecorded {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "upstream said no")
		}
		return provider.Outcome{Status: http.StatusBadRequest, Failure: provider.FailureUpstreamStatus}
	})
	status, rejected := m.send(http.MethodPost, "/anthropic/v1/messages", "application/json", `{"model":"claude-b","messages":[]}`, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("rejected status = %d", status)
	}
	if row := m.logRow(rejected); row.provider.String != "anthropic" || row.status != http.StatusBadRequest {
		t.Fatalf("rejected request log = %+v", row)
	}
	if got := m.completion(rejected); got.TransportOutcome != diagnostics.TransportUpstreamError || got.CommitState != diagnostics.CommitPrecommit {
		t.Fatalf("rejected completion = %+v", got)
	}

	// A panic before dispatch: fixed 500, no attribution, one terminal.
	m.native.serve = func(context.Context, http.ResponseWriter, *http.Request, provider.BodyView,
		transition.Target, *modelregistry.Selection, provider.Observer) provider.Outcome {
		panic("adapter fault")
	}
	status, panicked := m.send(http.MethodPost, "/anthropic/v1/messages", "application/json", `{"model":"claude-c","messages":[]}`, nil)
	if status != http.StatusInternalServerError {
		t.Fatalf("panic status = %d", status)
	}
	if row := m.logRow(panicked); row.provider.Valid || row.status != http.StatusInternalServerError {
		t.Fatalf("panic request log = %+v", row)
	}
	if got := m.completion(panicked); got.TransportOutcome != diagnostics.TransportInternalPanic || got.CommitState != diagnostics.CommitPrecommit {
		t.Fatalf("panic completion = %+v", got)
	}

	var inference int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM usage_records WHERE request_kind = 'inference'`).Scan(&inference); err != nil || inference != 0 {
		t.Fatalf("inference usage rows = %d, %v (the rig adapters observe no usage)", inference, err)
	}
}
