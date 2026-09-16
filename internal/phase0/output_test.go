package phase0

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const doneReasoning = `{ "type":"reasoning", "summary":[], "encrypted_content":"synthetic-continuity" }`
const doneCall = `{ "type":"function_call", "call_id":"call_synthetic", "name":"lookup", "arguments":"{\"query\":\"x\"}" }`

func outputDone(index, item string) string {
	field := ""
	if index != "" {
		field = `,"output_index":` + index
	}
	return "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\"" + field + `,"item":` + item + "}\n\n"
}
func outputTerminal(output string) string {
	field := ""
	if output != "" {
		field = `,"output":` + output
	}
	return "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"" + field + `,"usage":{"input_tokens":20,"output_tokens":3}}}` + "\n\n"
}

func TestCompletedDoneItemsDriveOrderedReplayAndContinuity(t *testing.T) {
	for _, tc := range []struct{ name, done, terminal string }{
		{"indexed_absent", outputDone("0", doneReasoning) + outputDone("1", doneCall), ""},
		{"indexed_empty", outputDone("0", doneReasoning) + outputDone("1", doneCall), "[]"},
		{"unindexed_absent", outputDone("", doneReasoning) + outputDone("", doneCall), ""},
		{"unindexed_empty", outputDone("", doneReasoning) + outputDone("", doneCall), "[]"},
		{"indexed_reversed_arrival", outputDone("1", doneCall) + outputDone("0", doneReasoning), ""},
		{"mixed_unambiguous", outputDone("0", doneReasoning) + outputDone("", doneCall), ""},
		{"mixed_unambiguous_last", outputDone("", doneReasoning) + outputDone("1", doneCall), ""},
		{"matching_terminal", outputDone("0", doneReasoning) + outputDone("1", doneCall), `[{"encrypted_content":"synthetic-continuity","summary":[],"type":"reasoning"},{"name":"lookup","arguments":"{\"query\":\"x\"}","call_id":"call_synthetic","type":"function_call"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				w.Header()["Content-Type"] = nil
				if posts.Add(1) == 1 {
					io.WriteString(w, tc.done+outputTerminal(tc.terminal))
					return
				}
				body, _ := io.ReadAll(r.Body)
				var request struct {
					Input []json.RawMessage `json:"input"`
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Error(err)
					return
				}
				if len(request.Input) != 5 {
					t.Errorf("wrong replay item count: %d", len(request.Input))
					return
				}
				if string(request.Input[1]) != doneReasoning || string(request.Input[2]) != doneCall {
					t.Error("done item order or raw bytes lost")
				}
				if string(request.Input[3]) != `{"type":"function_call_output","call_id":"call_synthetic","output":"done"}` {
					t.Error("tool result not linked after replay items")
				}
				io.WriteString(w, outputTerminal(`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]`))
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err != nil {
				t.Fatal(err)
			}
			if posts.Load() != 2 {
				t.Fatal("second POST absent")
			}
			files, err := result.Files()
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"responses-turn1.http.json", "responses-turn2.http.json", "capture-summary.json"} {
				if bytes.Contains(files[name], []byte("synthetic-continuity")) {
					t.Fatal("raw continuity persisted")
				}
			}
			var fixture map[string]json.RawMessage
			if err := json.Unmarshal(files["responses-turn1.http.json"], &fixture); err != nil {
				t.Fatal(err)
			}
			if string(fixture["nonempty_encrypted_continuity_observed"]) != "true" || fixture["completed_output_json"] == nil || fixture["completed_output_source"] == nil {
				t.Fatal("done-item evidence absent")
			}
			var replay, source string
			if json.Unmarshal(fixture["completed_output_json"], &replay) != nil || json.Unmarshal(fixture["completed_output_source"], &source) != nil {
				t.Fatal("invalid replay evidence")
			}
			wantReplay := "[" + strings.Replace(doneReasoning, "synthetic-continuity", "[REDACTED_ENCRYPTED_CONTENT]", 1) + "," + doneCall + "]"
			wantSource := "output_item_done"
			if tc.terminal != "" && tc.terminal != "[]" {
				wantSource = "output_item_done_and_terminal"
			}
			if replay != wantReplay || source != wantSource {
				t.Fatal("replay source or exact redacted item bytes lost")
			}
			if result.Turns[1].CompletedOutputSource != "terminal" || result.Turns[1].NonemptyEncryptedContinuity {
				t.Fatal("terminal-only response has incorrect source or continuity")
			}
			var summary struct {
				Continuity bool `json:"nonempty_encrypted_continuity_observed"`
			}
			if json.Unmarshal(files["capture-summary.json"], &summary) != nil || !summary.Continuity {
				t.Fatal("done-item continuity missing from summary")
			}
			var terminal map[string]json.RawMessage
			if err := json.Unmarshal(fixture["completion"], &terminal); err != nil {
				t.Fatal(err)
			}
			if tc.terminal == "" && terminal["output"] != nil {
				t.Fatal("fabricated output in observed terminal response")
			}
		})
	}
}

func TestCompletedDoneItemsRejectMalformedIndexesItemsAndConflicts(t *testing.T) {
	full := "[" + doneReasoning + "," + doneCall + "]"
	for name, stream := range map[string]string{
		"duplicate_index":                outputDone("0", doneReasoning) + outputDone("0", doneCall) + outputTerminal(full),
		"gap":                            outputDone("0", doneReasoning) + outputDone("2", doneCall) + outputTerminal(full),
		"negative":                       outputDone("-1", doneReasoning) + outputDone("1", doneCall) + outputTerminal(full),
		"fractional":                     outputDone("0.5", doneReasoning) + outputTerminal(full),
		"null_index":                     outputDone("null", doneReasoning) + outputTerminal(full),
		"object_index":                   outputDone("{}", doneReasoning) + outputTerminal(full),
		"huge_index":                     outputDone("999999999999999999999999", doneReasoning) + outputTerminal(full),
		"index_above_event_bound":        outputDone("20000", doneReasoning) + outputTerminal(full),
		"mixed_ambiguous":                outputDone("1", doneReasoning) + outputDone("", doneCall) + outputTerminal(full),
		"null_item":                      outputDone("0", "null") + outputTerminal(full),
		"array_item":                     outputDone("0", "[]") + outputTerminal(full),
		"missing_item_type":              outputDone("0", `{"encrypted_content":"synthetic-secret"}`) + outputTerminal(full),
		"empty_item_type":                outputDone("0", `{"type":""}`) + outputTerminal(full),
		"numeric_item_type":              outputDone("0", `{"type":1}`) + outputTerminal(full),
		"numeric_item_id":                outputDone("", `{"type":"reasoning","id":42}`) + outputDone("", doneCall) + outputTerminal("[]"),
		"object_item_id":                 outputDone("", `{"type":"reasoning","id":{}}`) + outputDone("", doneCall) + outputTerminal("[]"),
		"missing_item":                   "data: {\"type\":\"response.output_item.done\",\"output_index\":0}\n\n" + outputTerminal(full),
		"conflicting_terminal":           outputDone("0", doneReasoning) + outputDone("1", doneCall) + outputTerminal(strings.Replace(full, "synthetic-continuity", "synthetic-different", 1)),
		"terminal_order_conflict":        outputDone("0", doneReasoning) + outputDone("1", doneCall) + outputTerminal("["+doneCall+","+doneReasoning+"]"),
		"terminal_count_conflict":        outputDone("0", doneCall) + outputTerminal(full),
		"terminal_null":                  outputDone("0", doneReasoning) + outputDone("1", doneCall) + outputTerminal("null"),
		"terminal_object":                outputDone("0", doneReasoning) + outputDone("1", doneCall) + outputTerminal("{}"),
		"terminal_null_item":             outputDone("0", doneReasoning) + outputDone("1", doneCall) + outputTerminal("[null]"),
		"terminal_large_number_conflict": outputDone("0", `{"type":"reasoning","counter":9007199254740992}`) + outputDone("1", doneCall) + outputTerminal(`[{"type":"reasoning","counter":9007199254740993},`+doneCall+`]`),
	} {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				w.Header()["Content-Type"] = nil
				io.WriteString(w, stream)
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err == nil || result != nil || posts.Load() != 1 {
				t.Fatal("invalid completed items reached second POST")
			}
			if strings.Contains(err.Error(), "synthetic") {
				t.Fatal("output validation error leaked item material")
			}
		})
	}
}

func TestToolLinkageReportsOnlySafeCountOrMalformedClassification(t *testing.T) {
	for _, tc := range []struct{ output, want string }{
		{`[]`, "count=0"},
		{"[" + doneCall + "," + doneCall + "]", "count=2"},
		{`[{"type":"function_call","call_id":"synthetic-private-id"}]`, "malformed completed function call"},
		{`[{"type":"function_call","call_id":42,"name":"synthetic-private-name"}]`, "malformed completed function call"},
	} {
		_, err := BuildSecondTurn([]byte(orderedRequest), []byte(tc.output), []byte(`[{"type":"function_call_output","call_id":"${CALL_ID}","output":"done"}]`))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "synthetic") {
			t.Fatalf("unsafe or ambiguous call diagnostic: %v", err)
		}
	}
}

func TestCompletedDoneItemsRejectDuplicateIDs(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"synthetic-private-item","summary":[],"encrypted_content":"synthetic-continuity"}`
	const message = `{"type":"message","id":"synthetic-private-item","role":"assistant","content":[{"type":"output_text","text":"working"}]}`
	for name, done := range map[string]string{
		"unindexed_reasoning": outputDone("", reasoning) + outputDone("", reasoning),
		"unindexed_message":   outputDone("", message) + outputDone("", message),
		"distinct_indexes":    outputDone("0", reasoning) + outputDone("1", reasoning),
		"mixed_indexes":       outputDone("0", reasoning) + outputDone("", reasoning),
		"different_types":     outputDone("", reasoning) + outputDone("", message),
		"decoded_id":          outputDone("", reasoning) + outputDone("", `{"type":"reasoning","id":"synthetic-private-\u0069tem","summary":[]}`),
	} {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				callIndex := ""
				if name == "distinct_indexes" {
					callIndex = "2"
				}
				io.WriteString(w, done+outputDone(callIndex, doneCall)+outputTerminal("[]"))
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err == nil || result != nil || posts.Load() != 1 {
				t.Fatal("duplicate item ID reached second POST")
			}
			if err.Error() != "duplicate completed output item ID" {
				t.Fatal("duplicate item diagnostic was not a fixed value-free classification")
			}
		})
	}
}

func TestCompletedDoneItemsAcceptIDLessOrDistinctIDs(t *testing.T) {
	const message = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"working"}]}`
	for name, items := range map[string][2]string{
		"idless_shapes":    {doneReasoning, message},
		"idless_same_type": {doneReasoning, `{"type":"reasoning","summary":[{"type":"summary_text","text":"next step"}]}`},
		"empty_ids":        {`{"type":"reasoning","id":"","summary":[]}`, `{"type":"message","id":"","role":"assistant","content":[]}`},
		"distinct_ids":     {`{"type":"reasoning","id":"synthetic-first-item","summary":[]}`, `{"type":"reasoning","id":"synthetic-second-item","summary":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					io.WriteString(w, `{"models":[]}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if posts.Add(1) == 1 {
					io.WriteString(w, outputDone("", items[0])+outputDone("", items[1])+outputDone("", doneCall)+outputTerminal("[]"))
					return
				}
				body, err := io.ReadAll(r.Body)
				var request struct {
					Input []json.RawMessage `json:"input"`
				}
				if err != nil || json.Unmarshal(body, &request) != nil || len(request.Input) != 6 {
					t.Error("missing distinct replay items")
					return
				}
				if string(request.Input[1]) != items[0] || string(request.Input[2]) != items[1] || string(request.Input[3]) != doneCall {
					t.Error("distinct item replay bytes or ordering changed")
				}
				// Item identity is scoped to one response, not to the whole capture.
				io.WriteString(w, outputDone("", `{"type":"message","id":"synthetic-first-item","role":"assistant","content":[]}`)+outputTerminal("[]"))
			}))
			defer server.Close()
			result, err := Capture(context.Background(), testOptions(server))
			if err != nil || result == nil || posts.Load() != 2 {
				t.Fatalf("distinct items rejected: %v", err)
			}
		})
	}
}
