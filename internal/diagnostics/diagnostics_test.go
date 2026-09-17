package diagnostics_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/diagnostics"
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
	if shape.Model != "gpt-5.6-sol" || shape.BodyBytes != len(body) || shape.BodySHA256 == "" {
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
	if len(shape.ToolNames) != 1 || shape.ToolNames[0] != "Bash" || len(shape.MissingRequired) != 0 || !shape.PromptCacheKeyPresent {
		t.Fatalf("safe fields=%#v", shape)
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SYSTEM_SECRET", "PROMPT_SECRET", "TOOL_INPUT_SECRET", "TOOL_OUTPUT_SECRET", "TOOL_DESCRIPTION_SECRET", "ENCRYPTED_SECRET", "REASONING_SECRET", "CACHE_SECRET", "call-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("shape leaked %q: %s", secret, encoded)
		}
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
	for _, forbidden := range []string{"authorization", "Bearer", "cdx_SECRET", "sk-secret-material", "access_token", "refresh_token"} {
		if !strings.Contains(combined, "safe_tool") || strings.Contains(combined, forbidden) {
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
