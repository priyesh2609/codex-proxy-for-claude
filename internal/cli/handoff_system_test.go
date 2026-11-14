package cli_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/anthropictransport"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
)

// claudeCodeTurns builds a Claude Code 2.1.318-shaped request: as observed
// live (F-201), the messages array interleaves role:"system" entries with
// the user and assistant turns: one carrying an extra output_config member,
// one after every user turn, and a final one with a cache_control text block
// after the latest user turn. The entry after the first question also holds
// the tool_addition block interactive Claude Code sends after a
// mid-conversation tool change (review R2-1, F-304).
func claudeCodeTurns(model string, answers ...string) string {
	messages := []string{
		`{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":"Remember: codename BLUE-HERON-7731."}]}`,
		`{"role":"system","content":"session notes","output_config":{"effort":"low"}}`,
	}
	for index, answer := range answers {
		notes := `{"type":"text","text":"turn notes","cache_control":{"type":"ephemeral"}}`
		if index == 0 {
			notes += `,{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"AskUserQuestion",` +
				`"description":"ADDED-TOOL-DESCRIPTION","input_schema":{"type":"object","properties":{"question":{"type":"string"}}}}},` +
				`"cache_control":{"type":"ephemeral","ttl":"1h"}}`
		}
		messages = append(messages,
			`{"role":"assistant","content":[{"type":"text","text":`+string(mustQuote(answer))+`}]}`,
			`{"role":"user","content":"question `+string(rune('a'+index))+`"}`,
			`{"role":"system","content":[`+notes+`]}`,
		)
	}
	return `{"model":"` + model + `","max_tokens":16,"messages":[` + strings.Join(messages, ",") + `]}`
}

func mustQuote(s string) []byte {
	encoded, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return encoded
}

// nativeSystemRoleRule is the Messages API rule Anthropic enforced live: a
// role:"system" entry must directly precede an assistant message or end the
// array (a directive-only entry with content [] may appear anywhere). It also
// takes a tool_addition block only inside a system entry (review R2-1).
func nativeSystemRoleRule(body []byte) string {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return "invalid JSON"
	}
	for i, message := range request.Messages {
		if message.Role == "system" && string(message.Content) != "[]" && i < len(request.Messages)-1 && request.Messages[i+1].Role != "assistant" {
			return "role 'system' must precede an 'assistant' message or end the array"
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if message.Role != "system" && json.Unmarshal(message.Content, &blocks) == nil {
			for _, block := range blocks {
				if block.Type == "tool_addition" {
					return "tool_addition is only allowed in a system message"
				}
			}
		}
	}
	return ""
}

// TestClaudeCodeSystemMessagesHandOffBothWays reproduces F-201/F-104 through
// the composed runtime. Scenario (live, Claude Code 2.1.318, session
// a5e4b6be-...): turn 1 on gpt-claude-pro-5-6-sol-normal plants a fact, turn
// 2 resumes on Haiku. Turn 2's body holds 11 messages, 4 of them
// role:"system". Before the fix the source-summary projector rejected the
// first system entry (message #1), so no summary was sent: the Haiku request
// completed with transition_direction openai_to_anthropic, handoff_outcome
// failed_open, handoff_failure provider, and no handoff usage row. The
// Claude->Codex direction failed the same way. Now both summaries are sent
// with the system entries as user-role data and the fixed request turn last
// (the native stub enforces Anthropic's system-placement rule), both
// boundaries report generated, and both are metered as handoff rows.
func TestClaudeCodeSystemMessagesHandOffBothWays(t *testing.T) {
	var mu sync.Mutex
	var nativeSummary, codexSummary []byte
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if why := nativeSystemRoleRule(body); why != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+why+`"}}`)
			return
		}
		if isSummaryRequest(body) {
			mu.Lock()
			nativeSummary = body
			mu.Unlock()
			_, _ = io.WriteString(w, nativeMessage(handoffDocument("from claude"), 40, 9, 0, 3))
			return
		}
		_, _ = io.WriteString(w, nativeMessage("claude answer", 11, 7, 0, 0))
	})
	codexResponses := func(request *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(request.Body)
		if isSummaryRequest(body) {
			mu.Lock()
			codexSummary = body
			mu.Unlock()
			return codexSSE(request, handoffDocument("from codex"), 30, 5), nil
		}
		return codexSSE(request, "codex answer", 20, 4), nil
	}
	run := startGatewayRuntime(t, gatewayConfig(t, ""), native, codexResponses)
	header := map[string]string{"X-Codex-Proxy-Key": run.key, "Authorization": "Bearer claude-oauth",
		"anthropic-version": "2023-06-01", "X-Claude-Code-Session-Id": sessionOne}
	send := func(model string, answers ...string) gatewayResponse {
		t.Helper()
		response := run.do(http.MethodPost, "/anthropic/v1/messages", claudeCodeTurns(model, answers...), header)
		if response.status != http.StatusOK || response.requestID == "" {
			t.Fatalf("%s inference = %d %q stderr=%q", model, response.status, response.body, run.stderr.String())
		}
		return response
	}
	handoff := func(response gatewayResponse, direction string) {
		t.Helper()
		line := run.stderr.runtimeLogLine(t, response.requestID)
		if line["transition_direction"] != direction || line["handoff_outcome"] != "generated" || line["handoff_failure"] != "none" {
			t.Fatalf("%s completion = %v, want handoff generated", direction, line)
		}
	}

	send("gpt-pro", "NOTED")                                             // binds the session to Codex
	toClaude := send("claude-sonnet-4-5", "NOTED", "codex answer")       // Codex-source summary
	toCodex := send("gpt-pro", "NOTED", "codex answer", "claude answer") // Anthropic-source summary
	handoff(toClaude, "openai_to_anthropic")
	handoff(toCodex, "anthropic_to_openai")

	mu.Lock()
	codexBody, nativeBody := codexSummary, nativeSummary
	mu.Unlock()
	roles := func(body []byte, field string) string {
		t.Helper()
		var request map[string]json.RawMessage
		var items []struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatalf("summary request is not JSON: %v", err)
		}
		if err := json.Unmarshal(request[field], &items); err != nil {
			t.Fatalf("summary request %s: %v", field, err)
		}
		var out []string
		for _, item := range items {
			out = append(out, item.Role)
		}
		return strings.Join(out, ",")
	}
	// Codex summary: 8 conversation elements (3 system entries as user),
	// then the request turn. Anthropic summary: 11 conversation elements
	// (4 system entries as user), the active bridge from the first switch,
	// then the request turn.
	if got := roles(codexBody, "input"); got != "user,user,assistant,user,user,assistant,user,user,user" {
		t.Fatalf("codex summary input roles = %s", got)
	}
	if got := roles(nativeBody, "messages"); got != "user,user,assistant,user,user,assistant,user,user,assistant,user,user,user,user" {
		t.Fatalf("anthropic summary message roles = %s", got)
	}
	for _, body := range [][]byte{codexBody, nativeBody} {
		if bytes.Contains(body, []byte("output_config")) || !bytes.Contains(body, []byte("BLUE-HERON-7731")) ||
			!bytes.Contains(body, []byte("[codex-proxy handoff request]")) {
			t.Fatalf("summary request lost the conversation or request turn, or kept a non-content member: %s", body)
		}
		// No tool definition reaches either summary (review R2-1).
		if bytes.Contains(body, []byte("tool_addition")) || bytes.Contains(body, []byte("ADDED-TOOL-DESCRIPTION")) {
			t.Fatalf("summary request carries the added tool: %s", body)
		}
	}
	run.stop()

	database, err := store.Open(run.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	for _, want := range []struct{ provider, parent string }{{"openai", toClaude.requestID}, {"anthropic", toCodex.requestID}} {
		var parent sql.NullString
		if err := database.QueryRow(`SELECT parent_request_id FROM usage_records WHERE request_kind = 'handoff' AND provider = ?`,
			want.provider).Scan(&parent); err != nil || parent.String != want.parent {
			t.Fatalf("%s handoff row: parent=%v err=%v, want parent %s", want.provider, parent, err, want.parent)
		}
	}
}

// The fixed request turn is the same text for both sources, and it says that
// it comes from the gateway and that the objective is the user's task. Live
// (F-108 checks on the debug instance), Haiku took the earlier wording
// "Do not answer ... the latest request in the conversation" to mean the
// request turn itself: its summary's objective read "Provide a handoff
// summary of the conversation so far ...", so the bridge carried no task.
func TestSummaryRequestTurnNamesTheUserTask(t *testing.T) {
	if anthropictransport.SummaryRequestTurn != surface.SummaryRequestTurn {
		t.Fatalf("request turns differ:\n%s\n%s", anthropictransport.SummaryRequestTurn, surface.SummaryRequestTurn)
	}
	for _, want := range []string{"[codex-proxy handoff request]", "not from the user", "objective is the user's task"} {
		if !strings.Contains(surface.SummaryRequestTurn, want) {
			t.Fatalf("request turn lacks %q: %s", want, surface.SummaryRequestTurn)
		}
	}
}
