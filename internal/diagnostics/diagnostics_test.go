package diagnostics_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/meter"
)

func TestSummarizeResponsesCapturesShapeWithoutContent(t *testing.T) {
	body := []byte(`{
  "model":"gpt-5.6-sol","stream":true,"instructions":"SYSTEM_SECRET",
  "input":[
    {"type":"message","role":"user","content":[{"type":"input_text","text":"PROMPT_SECRET"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},
    {"type":"function_call","call_id":"call-secret","name":"Bash","arguments":"{\"command\":\"TOOL_INPUT_SECRET\"}","status":"completed"},
    {"type":"function_call_output","call_id":"call-secret","output":"TOOL_OUTPUT_SECRET"},
    {"type":"reasoning","encrypted_content":"ENCRYPTED_SECRET","summary":[{"type":"summary_text","text":"REASONING_SECRET"}]}
  ],
  "tools":[{"type":"function","name":"Bash","description":"TOOL_DESCRIPTION_SECRET","parameters":{"type":"object","properties":{"command":{"type":"string"}}},"strict":false}],
  "tool_choice":"auto","reasoning":{"effort":"max","summary":"auto"},"service_tier":"default",
  "prompt_cache_key":"CACHE_SECRET","parallel_tool_calls":true,"store":false,"include":["reasoning.encrypted_content"]
}`)

	shape, err := diagnostics.SummarizeResponses(body)
	if err != nil {
		t.Fatal(err)
	}
	// Body digests and tool names are removed, not masked (spec section 13).
	if shape.Model != "gpt-5.6-sol" || shape.BodyBytes != len(body) || shape.BodySHA256 != "" {
		t.Fatalf("identity=%#v", shape)
	}
	if shape.InputItems != 4 || shape.InputTypes["message"] != 1 || shape.InputTypes["function_call"] != 1 || shape.InputTypes["function_call_output"] != 1 || shape.InputTypes["reasoning"] != 1 {
		t.Fatalf("input shape=%#v", shape)
	}
	if shape.TextParts != 1 || shape.ImageParts != 1 || shape.FunctionCalls != 1 || shape.FunctionOutputs != 1 || shape.ReasoningItems != 1 || shape.ToolDefinitions != 1 {
		t.Fatalf("item counts=%#v", shape)
	}
	if shape.InstructionsBytes != len("SYSTEM_SECRET") || shape.TextBytes != len("PROMPT_SECRET") || shape.ToolArgumentBytes == 0 || shape.ToolOutputBytes != len("TOOL_OUTPUT_SECRET") {
		t.Fatalf("byte counts=%#v", shape)
	}
	if len(shape.ToolNames) != 0 || len(shape.MissingRequired) != 0 || !shape.PromptCacheKeyPresent {
		t.Fatalf("safe fields=%#v", shape)
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SYSTEM_SECRET", "PROMPT_SECRET", "TOOL_INPUT_SECRET", "TOOL_OUTPUT_SECRET", "TOOL_DESCRIPTION_SECRET", "ENCRYPTED_SECRET", "REASONING_SECRET", "CACHE_SECRET", "call-secret", "Bash", "body_sha256", "tool_names"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("shape leaked %q: %s", secret, encoded)
		}
	}
}

// TestSummarizeResponsesCountsContentArrayToolOutput covers the F-105 wire
// form: a tool result carrying an image is a function_call_output whose output
// is an input_text/input_image array. Its text bytes count as tool output
// (6 + 12 = 18 here), each input_image counts as an image part, and nothing is
// reported missing; before, an array output was reported as a missing
// `input[0].output` and counted 0 bytes.
func TestSummarizeResponsesCountsContentArrayToolOutput(t *testing.T) {
	shape, err := diagnostics.SummarizeResponses([]byte(`{
  "model":"gpt-5.6-sol","stream":true,"tool_choice":"auto","prompt_cache_key":"k","parallel_tool_calls":true,"store":false,"include":[],
  "input":[
    {"type":"function_call_output","call_id":"call-1","output":[{"type":"input_text","text":"SECRET"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"OTHER_SECRET"}]},
    {"type":"function_call_output","call_id":"call-2","output":[{"type":"input_image"},{"type":"input_file","file_data":"x"}]}
  ]
}`))
	if err != nil {
		t.Fatal(err)
	}
	if shape.FunctionOutputs != 2 || shape.ToolOutputBytes != len("SECRET")+len("OTHER_SECRET") || shape.ImageParts != 2 || shape.TextParts != 0 {
		t.Fatalf("counts=%#v", shape)
	}
	want := []string{"input[1].output[0].image_url", "input[1].output[1].type"}
	if strings.Join(shape.MissingRequired, ",") != strings.Join(want, ",") {
		t.Fatalf("missing=%q want=%q", shape.MissingRequired, want)
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "SECRET") || strings.Contains(string(encoded), "AAAA") {
		t.Fatalf("shape leaked tool output: %s", encoded)
	}
}

func TestSummarizeResponsesNamesMissingRequiredFields(t *testing.T) {
	shape, err := diagnostics.SummarizeResponses([]byte(`{
  "model":"gpt-5.6-sol","input":[
    {"type":"function_call","name":"Bash","arguments":"{}"},
    {"type":"function_call_output","call_id":"call-1"},
    {"type":"message","content":[]},
    {"type":"reasoning","encrypted_content":"cipher"}
  ],
  "tools":[{"type":"function","name":"Bash"}]
}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"include", "input[0].call_id", "input[0].status", "input[1].output", "input[2].role", "input[3].summary",
		"parallel_tool_calls", "prompt_cache_key", "store", "stream", "tool_choice",
		"tools[0].parameters", "tools[0].strict",
	}
	if strings.Join(shape.MissingRequired, ",") != strings.Join(want, ",") {
		t.Fatalf("missing=%q want=%q", shape.MissingRequired, want)
	}
}

func TestFileReporterWritesBoundedSanitizedErrorEvent(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 9, 17, 8, 0, 0, 0, time.UTC)
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	reporter.Capture(diagnostics.Event{
		Timestamp: now, RequestID: "request-1", Status: 400, Subscription: "pro",
		Alias: "gpt-claude-pro-5-6-sol-normal[1m]", ActualModel: "gpt-5.6-sol",
		ErrorType: "invalid_request_error",
		Provider: diagnostics.ProviderError{
			Kind: "malformed_stream", Type: "invalid_request_error", Code: "missing_required_parameter", Param: "input[2].output",
			Message: "Missing required parameter: 'input[2].output'.",
		},
		Stream: diagnostics.StreamFailure{LastEvent: "response.output_text.delta", Frames: 47, Bytes: 8192, ElapsedMillis: 412300, Committed: true},
		Shape:  diagnostics.RequestShape{Model: "gpt-5.6-sol", RequestedMaxOutputTokens: 32768, InputItems: 3, MissingRequired: []string{"input[2].output"}},
	})
	reporter.Capture(diagnostics.Event{Timestamp: now, RequestID: "success", Status: 200})
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(dataDir, "diagnostics")
	file := filepath.Join(dir, "errors.jsonl")
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("modes dir=%o file=%o", dirInfo.Mode().Perm(), fileInfo.Mode().Perm())
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"kind":"malformed_stream"`) || !strings.Contains(lines[0], `"param":"input[2].output"`) ||
		!strings.Contains(lines[0], `"last_event":"response.output_text.delta"`) || !strings.Contains(lines[0], `"frames":47`) ||
		!strings.Contains(lines[0], `"elapsed_ms":412300`) || !strings.Contains(lines[0], `"committed":true`) ||
		!strings.Contains(lines[0], `"requested_max_output_tokens":32768`) || !strings.Contains(lines[0], `"request_id":"request-1"`) {
		t.Fatalf("diagnostic lines=%q", lines)
	}
	for _, forbidden := range []string{"Bearer ", "cdx_", "access_token", "refresh_token", "encrypted_content"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("diagnostic log leaked forbidden marker %q", forbidden)
		}
	}
}

func TestFileReporterDropsUnsafeProviderValuesAndRotates(t *testing.T) {
	dataDir := t.TempDir()
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 20; index++ {
		reporter.Capture(diagnostics.Event{
			RequestID: strings.Repeat("r", 40), Status: 400, ErrorType: "invalid_request_error", Alias: "cdx_SECRET", ActualModel: "sk-secret-material",
			Provider: diagnostics.ProviderError{Type: "invalid_request_error", Code: "missing_required_parameter", Param: "authorization", Message: "Bearer cdx_SECRET"},
			Shape:    diagnostics.RequestShape{Model: "access_token", ToolNames: []string{"safe_tool", "refresh_token"}},
		})
	}
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	active, err := os.ReadFile(filepath.Join(dataDir, "diagnostics", "errors.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := os.ReadFile(filepath.Join(dataDir, "diagnostics", "errors.jsonl.1"))
	if err != nil {
		t.Fatal(err)
	}
	combined := string(active) + string(rotated)
	for _, forbidden := range []string{"authorization", "Bearer", "cdx_SECRET", "sk-secret-material", "access_token", "refresh_token", "safe_tool", "tool_names"} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("unsafe provider value %q was written: %s", forbidden, combined)
		}
	}
}

func TestFileReporterPrunesExpiredGenerationsAtStartup(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "diagnostics")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(dir, "errors.jsonl")
	rotated := active + ".1"
	for _, path := range []string{active, rotated} {
		if err := os.WriteFile(path, []byte("expired marker\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	old := now.Add(-8 * 24 * time.Hour)
	for _, path := range []string{active, rotated} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("expired active content remained: %q", data)
	}
	if _, err := os.Lstat(rotated); !os.IsNotExist(err) {
		t.Fatalf("expired rotated generation remained: %v", err)
	}
}

func TestFileReporterRejectsSymlinkLog(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "diagnostics")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "errors.jsonl")); err != nil {
		t.Fatal(err)
	}
	_, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
	})
	if err == nil {
		t.Fatal("symlink diagnostics log was accepted")
	}
}

func TestFileReporterSecuresExistingRotatedLog(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "diagnostics")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rotated := filepath.Join(dir, "errors.jsonl.1")
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	if err := os.WriteFile(rotated, []byte(`{"timestamp":"2026-09-17T11:00:00Z","request_id":"existing","status":400}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(rotated)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("rotated mode=%o want=600", info.Mode().Perm())
	}
}

func TestFileReporterPrunesExpiredRecordsAcrossRestart(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "diagnostics")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	oldLine := `{"timestamp":"2026-09-09T11:00:00Z","request_id":"expired","status":400}`
	recentLine := `{"timestamp":"2026-09-17T11:00:00Z","request_id":"retained","status":400}`
	for _, path := range []string{filepath.Join(dir, "errors.jsonl"), filepath.Join(dir, "errors.jsonl.1")} {
		if err := os.WriteFile(path, []byte(oldLine+"\n"+recentLine+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
	}
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "errors.jsonl"), filepath.Join(dir, "errors.jsonl.1")} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "expired") || !strings.Contains(string(data), "retained") {
			t.Fatalf("restart pruning failed for %s: %s", path, data)
		}
	}
}

func TestFileReporterRejectsSymlinkRotatedLog(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "diagnostics")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "errors.jsonl.1")); err != nil {
		t.Fatal(err)
	}
	_, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
	})
	if err == nil {
		t.Fatal("symlink rotated diagnostics log was accepted")
	}
}

func TestFileReporterEnforcesRetentionWhileRunning(t *testing.T) {
	dataDir := t.TempDir()
	base := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(base.UnixNano())
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 100 * time.Millisecond, MaxBytes: 1 << 20,
		MaintenanceInterval: 5 * time.Millisecond,
		Now:                 func() time.Time { return time.Unix(0, clock.Load()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reporter.Close(context.Background()) })
	reporter.Capture(diagnostics.Event{RequestID: "expired-request", Status: 400})
	clock.Store(base.Add(110 * time.Millisecond).UnixNano())

	active := filepath.Join(dataDir, "diagnostics", "errors.jsonl")
	rotated := active + ".1"
	deadline := time.Now().Add(time.Second)
	for {
		combined := readIfPresent(t, active) + readIfPresent(t, rotated)
		if !strings.Contains(combined, "expired-request") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired diagnostics remained while reporter was running: %s", combined)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func readIfPresent(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func captureOne(t *testing.T, event diagnostics.Event) string {
	t.Helper()
	dataDir := t.TempDir()
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	reporter.Capture(event)
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "diagnostics", "errors.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func decodeLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
	return decoded
}

// Every closed section-13 value survives the reporter; any other value of the
// same field is dropped rather than persisted.
func TestDiagnosticClosedEnumsSurviveAndUnknownValuesDrop(t *testing.T) {
	fields := map[string][]string{
		"provider_kind":        {"openai", "anthropic"},
		"account_route":        {"pro", "enterprise", "active-oauth"},
		"transition_direction": {"none", "anthropic_to_openai", "openai_to_anthropic"},
		"handoff_outcome":      {"not_needed", "generated", "reused", "disabled", "failed_open"},
		"handoff_failure": {"none", "timeout", "capacity", "invalid_output", "invalid_request", "credential_missing", "provider",
			"anchor_missing", "anchor_mismatch", "evicted", "canceled"},
		"commit_state": {"precommit", "committed"},
		"transport_outcome": {"not_dispatched", "complete", "upstream_error", "connect_error", "tls_error", "header_timeout",
			"body_idle_timeout", "stream_error", "downstream_stall", "client_canceled", "acceptance_conflict",
			"commit_invariant", "internal_panic"},
		"observer_outcome": {"not_applicable", "recorded", "missing", "overflow", "malformed"},
	}
	set := func(event *diagnostics.Event, field, value string) {
		switch field {
		case "provider_kind":
			event.ProviderKind = diagnostics.ProviderKind(value)
		case "account_route":
			event.AccountRoute = diagnostics.AccountRoute(value)
		case "transition_direction":
			event.TransitionDirection = diagnostics.TransitionDirection(value)
		case "handoff_outcome":
			event.HandoffOutcome = diagnostics.HandoffOutcome(value)
		case "handoff_failure":
			event.HandoffFailure = diagnostics.HandoffFailure(value)
		case "commit_state":
			event.CommitState = diagnostics.CommitState(value)
		case "transport_outcome":
			event.TransportOutcome = diagnostics.TransportOutcome(value)
		case "observer_outcome":
			event.ObserverOutcome = diagnostics.ObserverOutcome(value)
		default:
			t.Fatalf("unknown field %s", field)
		}
	}
	for field, values := range fields {
		for _, value := range append(values, "UNKNOWN_VALUE", "Bearer cdx_SECRET") {
			event := diagnostics.Event{RequestID: "r", Status: 500}
			set(&event, field, value)
			decoded := decodeLine(t, captureOne(t, event))
			known := value != "UNKNOWN_VALUE" && value != "Bearer cdx_SECRET"
			if got, ok := decoded[field]; known && got != value {
				t.Errorf("%s=%q persisted as %v", field, value, got)
			} else if !known && ok {
				t.Errorf("%s accepted unknown value %v", field, got)
			}
		}
	}
}

func TestDiagnosticSafeProviderErrorGrammar(t *testing.T) {
	cases := []struct {
		typ, code, param          string
		wantType, wantCode, wantP bool
	}{
		{"invalid_request_error", "missing_required_parameter", "input[2].output", true, true, true},
		{"overloaded_error", "rate:limit-1.x", "tools[0].function.name", true, true, true},
		{"_leading", "1code", "a_b", false, false, true},
		{"has space", "has/slash", "input/2", false, false, false},
		{strings.Repeat("t", 64), strings.Repeat("c", 65), "x'y", true, false, false},
		{"type", "code", "1abc", true, true, false},
		{"type", "code", "messages[x]", true, true, false},
		{"type", "code", "a" + strings.Repeat(".b", 16), true, true, true},
		{"type", "code", "a" + strings.Repeat(".b", 17), true, true, false},
		{"type", "code", "a" + strings.Repeat("b", 256), true, true, false},
		{"type", "code", "a" + strings.Repeat("b", 255), true, true, true},
		{"type", "code", "a..b", true, true, false},
		{"type", "code", "a[01]", true, true, true},
		{"type", "code", "a.b\n", true, true, false},
	}
	for i, tc := range cases {
		decoded := decodeLine(t, captureOne(t, diagnostics.Event{RequestID: "r", Status: 400,
			Provider: diagnostics.ProviderError{Type: tc.typ, Code: tc.code, Param: tc.param, Message: "reflected " + tc.param}}))
		provider, _ := decoded["provider"].(map[string]any)
		check := func(name, value string, want bool) {
			got, ok := provider[name]
			if want && got != value || !want && ok {
				t.Errorf("case %d: %s=%q -> %v (present=%v), want kept=%v", i, name, value, got, ok, want)
			}
		}
		check("type", tc.typ, tc.wantType)
		check("code", tc.code, tc.wantCode)
		check("param", tc.param, tc.wantP)
		if _, ok := provider["message"]; ok {
			t.Errorf("case %d: provider message persisted", i)
		}
	}
}

func TestDiagnosticUpstreamRequestIDGrammar(t *testing.T) {
	for value, want := range map[string]bool{
		"req_011CabcXYZ": true, "a.b:c-d_e": true, strings.Repeat("a", 128): true,
		strings.Repeat("a", 129): false, "req 1": false, "req/1": false, "Bearer x": false, "": false,
		// Exactly the section-13 grammar: no substring filter, so a random ID
		// that happens to contain "eyj" is kept.
		"req_01eyJhbGci": true,
	} {
		decoded := decodeLine(t, captureOne(t, diagnostics.Event{RequestID: "r", Status: 502, UpstreamRequestID: value}))
		got, ok := decoded["upstream_request_id"]
		if want && got != value || !want && ok {
			t.Errorf("upstream request id %q -> %v (present=%v), want kept=%v", value, got, ok, want)
		}
	}
}

func TestDiagnosticStreamFieldsSurviveJSONAndSentry(t *testing.T) {
	stream := diagnostics.StreamFailure{LastEvent: "content_block_delta", Frames: 12, Bytes: 4096, ElapsedMillis: 9000, Committed: true}
	decoded := decodeLine(t, captureOne(t, diagnostics.Event{RequestID: "r", Status: 502, Stream: stream,
		CommitState: diagnostics.CommitCommitted, TransportOutcome: diagnostics.TransportStreamError}))
	gotStream, _ := decoded["stream"].(map[string]any)
	if gotStream["last_event"] != "content_block_delta" || gotStream["frames"] != float64(12) || gotStream["bytes"] != float64(4096) ||
		gotStream["elapsed_ms"] != float64(9000) || gotStream["committed"] != true {
		t.Fatalf("stream fields lost in JSONL: %v", decoded)
	}

	transport := &captureSentryTransport{}
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: t.TempDir(), Enabled: true, Retention: time.Hour, MaxBytes: 1 << 20,
		SentryDSN: "https://public@example.invalid/1", SentryTransport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	reporter.Capture(diagnostics.Event{RequestID: "r", Status: 502, Stream: stream, ProviderKind: diagnostics.ProviderAnthropic,
		AccountRoute: diagnostics.RouteActiveOAuth, TransportOutcome: diagnostics.TransportStreamError})
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.events) != 1 {
		t.Fatalf("Sentry events = %d", len(transport.events))
	}
	encoded, _ := json.Marshal(transport.events[0])
	for _, wanted := range []string{`"last_event":"content_block_delta"`, `"frames":12`, `"committed":true`, `"transport_outcome":"stream_error"`, `"provider_kind":"anthropic"`} {
		if !strings.Contains(string(encoded), wanted) {
			t.Errorf("Sentry event missing %s: %s", wanted, encoded)
		}
	}
}

func TestDiagnosticRemovedFieldsNeverSerialize(t *testing.T) {
	event := diagnostics.Event{RequestID: "r", Status: 400,
		Provider: diagnostics.ProviderError{Code: "missing_required_parameter", Param: "input[2].output", Message: "Missing required parameter: 'input[2].output'."},
		Shape:    diagnostics.RequestShape{BodySHA256: strings.Repeat("a", 64), ToolNames: []string{"Bash"}},
	}
	line := captureOne(t, event)
	for _, forbidden := range []string{"body_sha256", strings.Repeat("a", 64), "tool_names", "Bash", "message", "Missing required parameter"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("removed field %q persisted: %s", forbidden, line)
		}
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "body_sha256") || strings.Contains(string(encoded), "tool_names") || strings.Contains(string(encoded), `"message"`) {
		t.Fatalf("removed fields have JSON names: %s", encoded)
	}
}

func TestReporterFailureIsInert(t *testing.T) {
	var nilReporter *diagnostics.Reporter
	nilReporter.Capture(diagnostics.Event{Status: 500})
	disabled, err := diagnostics.NewReporter(diagnostics.ReporterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	disabled.Capture(diagnostics.Event{Status: 500})
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: t.TempDir(), Enabled: true, Retention: time.Hour, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reporter.Capture(diagnostics.Event{Status: 500}) // after Close: dropped, never panics
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}

// SummarizeResponses reports a non-array input or tools field with the
// markers "input[]" and "tools[]"; they must survive the reporter.
func TestDiagnosticShapeMissingMarkersSurvive(t *testing.T) {
	shape, err := diagnostics.SummarizeResponses([]byte(`{"model":"m","input":"hi","tools":{"x":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	decoded := decodeLine(t, captureOne(t, diagnostics.Event{RequestID: "r", Status: 400, Shape: shape}))
	requestShape, _ := decoded["request_shape"].(map[string]any)
	missing, _ := requestShape["missing_required"].([]any)
	var got []string
	for _, value := range missing {
		got = append(got, value.(string))
	}
	for _, want := range []string{"input[]", "tools[]"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing_required %v lost %q", got, want)
		}
	}
}

// Section 13: every provider and route value is accepted by both the meter
// and the diagnostic allowlists.
func TestDiagnosticProviderVocabularyMatchesMeter(t *testing.T) {
	for _, provider := range []meter.Provider{meter.ProviderOpenAI, meter.ProviderAnthropic} {
		if !diagnostics.ProviderKind(provider).Valid() {
			t.Errorf("meter provider %q rejected by diagnostics", provider)
		}
	}
	for _, route := range []meter.AccountRoute{meter.RoutePro, meter.RouteEnterprise, meter.RouteActiveOAuth} {
		if !diagnostics.AccountRoute(route).Valid() {
			t.Errorf("meter route %q rejected by diagnostics", route)
		}
	}
	for _, provider := range []diagnostics.ProviderKind{diagnostics.ProviderOpenAI, diagnostics.ProviderAnthropic} {
		if !meter.Provider(provider).Valid() {
			t.Errorf("diagnostic provider %q rejected by meter", provider)
		}
	}
	for _, route := range []diagnostics.AccountRoute{diagnostics.RoutePro, diagnostics.RouteEnterprise, diagnostics.RouteActiveOAuth} {
		if !meter.AccountRoute(route).Valid() {
			t.Errorf("diagnostic route %q rejected by meter", route)
		}
	}
}

// Local request IDs are 26-character Crockford ULIDs, which contain the
// "eyj" credential marker about once in 1,560 IDs. An exact ULID keeps its
// request_id (the join key to request_log); it used to be blanked while the
// same bytes survived as upstream_request_id. Non-ULID values keep the
// identifier rules, so a JWT-shaped value is still dropped.
func TestReporterKeepsULIDRequestIDContainingCredentialMarker(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 9, 17, 8, 0, 0, 0, time.UTC)
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	reporter.Capture(diagnostics.Event{Timestamp: now, RequestID: "01M3J5KH113BEYJRZ8J2NMWRRJ", Status: 502})
	reporter.Capture(diagnostics.Event{Timestamp: now, RequestID: "eyJhbGciOiJIUzI1NiJ9", Status: 502})
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "diagnostics", "errors.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"request_id":"01M3J5KH113BEYJRZ8J2NMWRRJ"`) {
		t.Fatalf("ULID request_id dropped: %s", data)
	}
	if strings.Contains(string(data), "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("JWT-shaped request_id kept: %s", data)
	}
}
