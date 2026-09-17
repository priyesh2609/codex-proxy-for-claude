package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/httpserver"
)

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
