package anthropictransport

import (
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

// readStreamFixture restores the final blank line that terminates the last
// event; fixtures omit it so they carry no blank line at end of file.
func readStreamFixture(t *testing.T, name string) []byte {
	return append(readFixture(t, name), '\n')
}

func feedSSE(o *sseObserver, s string, chunk int) {
	for len(s) > 0 {
		n := chunk
		if n <= 0 || n > len(s) {
			n = len(s)
		}
		o.Write([]byte(s[:n]))
		s = s[n:]
	}
}

func sseUsage(o Observation) [4]int64 {
	return [4]int64{o.Usage.Input, o.Usage.Output, o.Usage.CacheRead, o.Usage.CacheWrite}
}

func TestSSECumulativeUsage(t *testing.T) {
	stream := string(readStreamFixture(t, "sse_cumulative_usage.txt"))
	for _, variant := range []struct {
		name  string
		body  string
		chunk int
	}{
		{"whole", stream, 0},
		{"byte_by_byte", stream, 1},
		{"crlf", strings.ReplaceAll(stream, "\n", "\r\n"), 7},
	} {
		o := newSSEObserver(1<<16, 1<<17, 1<<20)
		feedSSE(o, variant.body, variant.chunk)
		got := o.Finish(200, true)
		if got.Outcome != ObservationRecorded || sseUsage(got) != [4]int64{120, 15, 400, 30} || got.Usage.Status != 200 {
			t.Errorf("%s: %+v", variant.name, got)
		}
		if !got.Usage.Valid() {
			t.Errorf("%s: invalid usage %+v", variant.name, got.Usage)
		}
	}
}

func TestSSEUnknownEventsAndMalformed(t *testing.T) {
	stream := string(readStreamFixture(t, "sse_unknown_malformed.txt"))
	o := newSSEObserver(1<<16, 1<<17, 1<<20)
	feedSSE(o, stream, 5)
	if got := o.Finish(200, true); got.Outcome != ObservationMalformed {
		t.Fatalf("duplicate key must be malformed: %+v", got)
	}
	fixed := strings.Replace(stream, `"output_tokens":5,"output_tokens":6`, `"output_tokens":6`, 1)
	o = newSSEObserver(1<<16, 1<<17, 1<<20)
	feedSSE(o, fixed, 0)
	if got := o.Finish(200, true); got.Outcome != ObservationRecorded || sseUsage(got) != [4]int64{10, 6, 0, 0} {
		t.Fatalf("unknown events must be ignored: %+v", got)
	}
}

func sseEvent(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func TestSSEGoldens(t *testing.T) {
	start := func(usage string) string {
		return sseEvent("message_start", `{"type":"message_start","message":{"usage":`+usage+`}}`)
	}
	delta := func(usage string) string {
		return sseEvent("message_delta", `{"type":"message_delta","usage":`+usage+`}`)
	}
	stop := sseEvent("message_stop", `{"type":"message_stop"}`)
	cases := []struct {
		name     string
		stream   string
		status   int
		complete bool
		want     ObservationOutcome
		usage    [4]int64
		limits   [3]int64
	}{
		{"repeated_equal", start(`{"input_tokens":5}`) + delta(`{"output_tokens":3}`) + delta(`{"output_tokens":3}`) + stop, 200, true, ObservationRecorded, [4]int64{5, 3, 0, 0}, [3]int64{}},
		{"increasing_last_wins", start(`{"input_tokens":5,"output_tokens":1}`) + delta(`{"output_tokens":3}`) + delta(`{"output_tokens":9}`) + stop, 200, true, ObservationRecorded, [4]int64{5, 9, 0, 0}, [3]int64{}},
		{"partial_fields_retained", start(`{"input_tokens":5,"cache_read_input_tokens":2}`) + delta(`{"output_tokens":4,"input_tokens":5}`) + stop, 200, true, ObservationRecorded, [4]int64{5, 4, 2, 0}, [3]int64{}},
		{"null_cache_field", start(`{"input_tokens":5,"cache_creation_input_tokens":null}`) + stop, 200, true, ObservationRecorded, [4]int64{5, 0, 0, 0}, [3]int64{}},
		{"data_type_without_event_name", "data: " + `{"type":"message_start","message":{"usage":{"input_tokens":2}}}` + "\n\ndata: {\"type\":\"message_stop\"}\n\n", 200, true, ObservationRecorded, [4]int64{2, 0, 0, 0}, [3]int64{}},
		{"decreasing", start(`{"input_tokens":5}`) + delta(`{"output_tokens":3}`) + delta(`{"output_tokens":2}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"reordered", delta(`{"output_tokens":5}`) + start(`{"input_tokens":5,"output_tokens":1}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"negative", start(`{"input_tokens":-1}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"nonintegral", start(`{"input_tokens":1.5}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"overflow_int64", start(`{"input_tokens":9223372036854775808}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"string_value", start(`{"input_tokens":"5"}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"duplicate_usage_key", sseEvent("message_delta", `{"type":"message_delta","usage":{"output_tokens":1},"usage":{"output_tokens":1}}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"known_event_bad_json", start(`{"input_tokens":5}`) + sseEvent("message_delta", `{not json`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"error_event", start(`{"input_tokens":5}`) + sseEvent("error", `{"type":"error"}`) + stop, 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"missing_stop", start(`{"input_tokens":5}`) + delta(`{"output_tokens":3}`), 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"usage_after_stop", start(`{"input_tokens":5}`) + stop + delta(`{"output_tokens":3}`), 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"conflicting_terminal", start(`{"input_tokens":5}`) + sseEvent("message_stop", `{"type":"message_stop","usage":{"input_tokens":6}}`), 200, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"non_2xx", start(`{"input_tokens":5}`) + stop, 529, true, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"canceled", start(`{"input_tokens":5}`) + stop, 200, false, ObservationMalformed, [4]int64{}, [3]int64{}},
		{"no_usage", sseEvent("ping", `{}`) + stop, 200, true, ObservationMissing, [4]int64{}, [3]int64{}},
		{"line_overflow", start(`{"input_tokens":5,"pad":"`+strings.Repeat("x", 200)+`"}`) + stop, 200, true, ObservationOverflow, [4]int64{}, [3]int64{128, 1024, 1 << 20}},
		{"event_overflow", "event: message_start\n" + strings.Repeat("data: "+strings.Repeat("y", 100)+"\n", 20) + "\n" + stop, 200, true, ObservationOverflow, [4]int64{}, [3]int64{128, 1024, 1 << 20}},
		{"total_overflow", start(`{"input_tokens":5}`) + strings.Repeat(sseEvent("ping", `{}`), 100) + stop, 200, true, ObservationOverflow, [4]int64{}, [3]int64{128, 1024, 1024}},
		{"overflow_after_complete_wins_over_status", strings.Repeat(sseEvent("ping", `{}`), 100), 500, true, ObservationOverflow, [4]int64{}, [3]int64{128, 1024, 256}},
	}
	for _, tc := range cases {
		limits := tc.limits
		if limits == [3]int64{} {
			limits = [3]int64{1 << 16, 1 << 17, 1 << 20}
		}
		for _, chunk := range []int{0, 1, 13} {
			o := newSSEObserver(limits[0], limits[1], limits[2])
			feedSSE(o, tc.stream, chunk)
			got := o.Finish(tc.status, tc.complete)
			if got.Outcome != tc.want || (tc.want == ObservationRecorded && sseUsage(got) != tc.usage) {
				t.Errorf("%s/chunk=%d: %+v", tc.name, chunk, got)
			}
			if tc.want != ObservationRecorded && sseUsage(got) != [4]int64{} {
				t.Errorf("%s: suppressed row carries usage %+v", tc.name, got)
			}
			if tc.want == ObservationOverflow && (o.line != nil || o.data != nil) {
				t.Errorf("%s: overflow must drop retained buffers", tc.name)
			}
		}
	}
}

func TestObserverNonstream(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
		cap    int64
		want   ObservationOutcome
		usage  [4]int64
	}{
		{"recorded", `{"id":"m","usage":{"input_tokens":3,"output_tokens":4,"cache_read_input_tokens":5,"cache_creation_input_tokens":6,"service_tier":"standard","server_tool_use":{"web_search_requests":0}}}`, 200, 1 << 10, ObservationRecorded, [4]int64{3, 4, 5, 6}},
		{"no_usage", `{"input_tokens":3}`, 200, 1 << 10, ObservationMissing, [4]int64{}},
		{"error_status", `{"type":"error","usage":{"input_tokens":1}}`, 400, 1 << 10, ObservationMissing, [4]int64{}},
		{"duplicate_usage", `{"usage":{"input_tokens":1},"usage":{"input_tokens":1}}`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"duplicate_field", `{"usage":{"input_tokens":1,"input_tokens":2}}`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"negative", `{"usage":{"input_tokens":-1}}`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"usage_not_object", `{"usage":7}`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"invalid_json", `{"usage":{`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"trailing", `{"usage":{"input_tokens":1}} x`, 200, 1 << 10, ObservationMalformed, [4]int64{}},
		{"exact_cap", `{"usage":{"input_tokens":1}}`, 200, 28, ObservationRecorded, [4]int64{1, 0, 0, 0}},
		{"one_over_cap", `{"usage":{"input_tokens":1}}`, 200, 27, ObservationOverflow, [4]int64{}},
	}
	for _, tc := range cases {
		o := newNonstreamObserver(tc.cap)
		for i := 0; i < len(tc.body); i += 5 {
			o.Write([]byte(tc.body[i:min(i+5, len(tc.body))]))
		}
		if tc.want == ObservationOverflow && o.retained() != 0 {
			t.Errorf("%s: overflow must discard the tee buffer, retained=%d", tc.name, o.retained())
		}
		got := o.Finish(tc.status, true)
		if got.Outcome != tc.want || (tc.want == ObservationRecorded && sseUsage(got) != tc.usage) {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if o.retained() != 0 {
			t.Errorf("%s: finish must release the tee buffer", tc.name)
		}
	}
	o := newNonstreamObserver(1 << 10)
	o.Write([]byte(`{"usage":{"input_tokens":1}}`))
	if got := o.Finish(200, false); got.Outcome != ObservationMalformed {
		t.Fatalf("incomplete body: %+v", got)
	}
	var _ = provider.UsageObservation{}
}
