package cli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/httpserver"
)

type capturedDiagnostics struct {
	mu     sync.Mutex
	events []diagnostics.Event
}

func (capture *capturedDiagnostics) Capture(event diagnostics.Event) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.events = append(capture.events, event)
}

func TestRuntimeRequestLogIsStructuredBoundedAndSecretFree(t *testing.T) {
	var output bytes.Buffer
	logger := newRuntimeLogger(&output)
	logger.request(httpserver.RequestCompletion{
		RequestID: "01SAFE", Subscription: "enterprise", Alias: "gpt", ActualModel: "gpt-5.5",
		Status: 200, Diagnostics: []string{"thinking_continuity_miss"},
	})
	var event map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &event); err != nil {
		t.Fatal(err)
	}
	if event["level"] != "info" || event["event"] != "request_complete" || event["request_id"] != "01SAFE" || event["subscription"] != "enterprise" || event["alias"] != "gpt" || event["actual_model"] != "gpt-5.5" || event["status"] != float64(200) {
		t.Fatalf("event=%#v", event)
	}
	text := output.String()
	for _, forbidden := range []string{"authorization", "bearer", "refresh_token", "encrypted_content", "thinking.signature", "request_body"} {
		if strings.Contains(strings.ToLower(text), forbidden) {
			t.Fatalf("structured log contains forbidden field %q: %s", forbidden, text)
		}
	}
}

func TestRuntimeRequestLogDropsUntrustedOrOversizedIdentifiers(t *testing.T) {
	var output bytes.Buffer
	logger := newRuntimeLogger(&output)
	logger.request(httpserver.RequestCompletion{
		RequestID:    "01SAFE",
		Subscription: "pro\nforged=true",
		Alias:        strings.Repeat("credential-shaped-model", 32),
		ActualModel:  "gpt-5.5\nauthorization=secret",
		Status:       404,
	})
	var event map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &event); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"subscription", "alias", "actual_model"} {
		if _, exists := event[field]; exists {
			t.Fatalf("untrusted %s reached structured log: %#v", field, event)
		}
	}
	if strings.Contains(output.String(), "credential-shaped-model") || strings.Contains(output.String(), "authorization") || strings.Contains(output.String(), "forged") {
		t.Fatalf("untrusted identifier reached stderr: %s", output.String())
	}
}

func TestRuntimeWarningsKeepStaticOperatorContract(t *testing.T) {
	var output bytes.Buffer
	newRuntimeLogger(&output).warning("meter retention prune failed")
	if output.String() != "codex-proxy: warning: meter retention prune failed\n" {
		t.Fatalf("warning=%q", output.String())
	}
}

func TestRuntimeLoggerForwardsOnlySanitizedFailuresToDiagnostics(t *testing.T) {
	var output bytes.Buffer
	capture := &capturedDiagnostics{}
	logger := newRuntimeLogger(&output, capture)
	logger.request(httpserver.RequestCompletion{RequestID: "success", Status: 200})
	logger.request(httpserver.RequestCompletion{
		RequestID: "failure", Subscription: "pro", Alias: "gpt-claude-pro-5-6-sol-normal[1m]", ActualModel: "gpt-5.6-sol", Status: 400,
		ErrorType: "invalid_request_error",
		Provider:  diagnostics.ProviderError{Type: "invalid_request_error", Code: "missing_required_parameter", Param: "input[2].output"},
		Shape:     diagnostics.RequestShape{Model: "gpt-5.6-sol", InputItems: 3},
	})
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.events) != 1 {
		t.Fatalf("captured events=%#v", capture.events)
	}
	event := capture.events[0]
	if event.RequestID != "failure" || event.Provider.Param != "input[2].output" || event.Shape.InputItems != 3 {
		t.Fatalf("captured event=%#v", event)
	}
	if strings.Contains(strings.ToLower(output.String()), "input[2].output") {
		t.Fatalf("rich diagnostics leaked into routine stderr: %s", output.String())
	}
}

// TestRuntimeLoggerCarriesEveryClosedFieldAndTheStreamToDiagnostics proves
// the end of the requestAudit -> RequestCompletion -> runtimeLogger ->
// diagnostics.Event path: the stream failure and every closed section-13
// field reach the diagnostic event, and routine stderr keeps only closed
// enum values.
func TestRuntimeLoggerCarriesEveryClosedFieldAndTheStreamToDiagnostics(t *testing.T) {
	var output bytes.Buffer
	capture := &capturedDiagnostics{}
	logger := newRuntimeLogger(&output, capture)
	completion := httpserver.RequestCompletion{
		RequestID: "01FAIL", Status: 502, ErrorType: "api_error",
		Stream:              diagnostics.StreamFailure{LastEvent: "content_block_delta", Frames: 9, Bytes: 4096, ElapsedMillis: 1200, Committed: true},
		ProviderKind:        diagnostics.ProviderAnthropic,
		AccountRoute:        diagnostics.RouteActiveOAuth,
		TransitionDirection: diagnostics.TransitionOpenAIToAnthropic,
		HandoffOutcome:      diagnostics.HandoffFailedOpen,
		HandoffFailure:      diagnostics.HandoffFailureTimeout,
		UpstreamRequestID:   "req_011CS",
		CommitState:         diagnostics.CommitCommitted,
		TransportOutcome:    diagnostics.TransportBodyIdleTimeout,
		ObserverOutcome:     diagnostics.ObserverMalformed,
	}
	logger.request(completion)
	capture.mu.Lock()
	events := slices.Clone(capture.events)
	capture.mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("captured = %d", len(events))
	}
	event := events[0]
	if event.Stream != completion.Stream || event.ProviderKind != completion.ProviderKind || event.AccountRoute != completion.AccountRoute ||
		event.TransitionDirection != completion.TransitionDirection || event.HandoffOutcome != completion.HandoffOutcome ||
		event.HandoffFailure != completion.HandoffFailure || event.UpstreamRequestID != completion.UpstreamRequestID ||
		event.CommitState != completion.CommitState || event.TransportOutcome != completion.TransportOutcome ||
		event.ObserverOutcome != completion.ObserverOutcome {
		t.Fatalf("diagnostic event lost fields: %+v", event)
	}
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &line); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{
		"provider_kind": "anthropic", "account_route": "active-oauth", "transition_direction": "openai_to_anthropic",
		"handoff_outcome": "failed_open", "handoff_failure": "timeout", "commit_state": "committed",
		"transport_outcome": "body_idle_timeout", "observer_outcome": "malformed",
	} {
		if line[field] != want {
			t.Fatalf("stderr %s = %v", field, line[field])
		}
	}
	if _, ok := line["upstream_request_id"]; ok {
		t.Fatal("routine stderr carries the upstream request ID")
	}

	// Values outside the closed vocabularies never reach stderr.
	output.Reset()
	logger.request(httpserver.RequestCompletion{RequestID: "01X", Status: 200,
		ProviderKind: "openai\nforged", TransportOutcome: "SECRET", HandoffOutcome: "generated"})
	if strings.Contains(output.String(), "forged") || strings.Contains(output.String(), "SECRET") || !strings.Contains(output.String(), `"handoff_outcome":"generated"`) {
		t.Fatalf("stderr = %s", output.String())
	}
}

func TestRuntimeLoggerCodesAreFixedAndValueFree(t *testing.T) {
	var output bytes.Buffer
	logger := newRuntimeLogger(&output)
	logger.code("gateway_invalid_outcome")
	logger.code("Bearer cdx_SECRET")
	logger.registryRejected("encoded_bytes_limit")
	logger.registryRejected("model gpt-5 SECRET")
	logger.serverError("http_server_error", 0)
	logger.serverError("http_server_error", 7)
	want := "codex-proxy: warning: gateway_invalid_outcome\n" +
		"codex-proxy: warning: invalid_diagnostic_code\n" +
		"codex-proxy: warning: model_registry_encoded_bytes_limit\n" +
		"codex-proxy: warning: model_registry_rejected\n" +
		"codex-proxy: warning: http_server_error\n" +
		"codex-proxy: warning: http_server_error suppressed=7\n"
	if output.String() != want {
		t.Fatalf("codes\n got %q\nwant %q", output.String(), want)
	}
}
