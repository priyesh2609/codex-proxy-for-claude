package transition

import (
	"errors"
	"strings"
	"testing"
)

var summaryArrayNames = []string{
	"established_facts", "decisions", "constraints", "completed_work",
	"relevant_identifiers", "tool_and_artifact_state", "unresolved_issues", "next_actions",
}

// summaryDoc builds a schema document; override replaces a field's raw value
// and a "-name" key removes it.
func summaryDoc(override map[string]string) string {
	fields := []string{"version", "objective"}
	fields = append(fields, summaryArrayNames...)
	vals := map[string]string{"version": "1", "objective": `"ship it"`}
	for _, n := range summaryArrayNames {
		vals[n] = `["item"]`
	}
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for _, f := range fields {
		if _, drop := override["-"+f]; drop {
			continue
		}
		v := vals[f]
		if o, ok := override[f]; ok {
			v = o
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(`"` + f + `":` + v)
	}
	for k, v := range override {
		if k[0] == '+' {
			b.WriteString(`,"` + k[1:] + `":` + v)
		}
	}
	b.WriteByte('}')
	return b.String()
}

func strArray(n int, item string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = `"` + item + `"`
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func TestSummarySchemaAccepts(t *testing.T) {
	var s Scratch
	doc := summaryDoc(map[string]string{"objective": `"tab\tcr\rlf\né😀"`, "decisions": "[]"})
	for _, content := range []string{
		doc,
		"```json\n" + doc + "\n```",
		"```\n" + doc + "\n```\n",
		" \n```json\r\n" + doc + "\r\n```  ",
		summaryDoc(map[string]string{"objective": `"` + strings.Repeat("o", 4096) + `"`}),
		summaryDoc(map[string]string{"decisions": strArray(64, strings.Repeat("d", 2048)[:100]), "constraints": strArray(56, "c")}),
		summaryDoc(map[string]string{"decisions": `["` + strings.Repeat("é", 1024) + `"]`}),
		// A raw U+FFFD, e.g. naming a lossily decoded file, is valid UTF-8.
		summaryDoc(map[string]string{"relevant_identifiers": "[\"caf\xef\xbf\xbd.csv\"]"}),
	} {
		got, err := ValidateSummary([]byte(content), &s)
		if err != nil {
			t.Fatalf("ValidateSummary(%.60q) = %v", content, err)
		}
		if !strings.HasPrefix(string(got), "{") || !strings.HasSuffix(string(got), "}") || !strings.Contains(content, string(got)) {
			t.Fatalf("document span = %.60q", got)
		}
		if !scratchIsZero(&s) {
			t.Fatal("scratch not zeroed")
		}
	}
}

func TestSummarySchemaRejects(t *testing.T) {
	var s Scratch
	doc := summaryDoc(nil)
	cases := map[string]string{
		"unknown field":      summaryDoc(map[string]string{"+extra": `"x"`}),
		"missing field":      summaryDoc(map[string]string{"-next_actions": ""}),
		"missing version":    summaryDoc(map[string]string{"-version": ""}),
		"version 2":          summaryDoc(map[string]string{"version": "2"}),
		"version string":     summaryDoc(map[string]string{"version": `"1"`}),
		"version float":      summaryDoc(map[string]string{"version": "1.0"}),
		"objective array":    summaryDoc(map[string]string{"objective": `["x"]`}),
		"objective 4097":     summaryDoc(map[string]string{"objective": `"` + strings.Repeat("o", 4097) + `"`}),
		"array string":       summaryDoc(map[string]string{"decisions": `"x"`}),
		"array number item":  summaryDoc(map[string]string{"decisions": `[1]`}),
		"array nested item":  summaryDoc(map[string]string{"decisions": `[["x"]]`}),
		"65 items":           summaryDoc(map[string]string{"decisions": strArray(65, "d")}),
		"item 2049":          summaryDoc(map[string]string{"decisions": `["` + strings.Repeat("d", 2049) + `"]`}),
		"item 2049 decoded":  summaryDoc(map[string]string{"decisions": `["` + strings.Repeat(`d`, 2049) + `"]`}),
		"129 total items":    summaryDoc(map[string]string{"decisions": strArray(64, "d"), "constraints": strArray(59, "c")}),
		"escaped NUL":        summaryDoc(map[string]string{"objective": `"a\u0000"`}),
		"escaped C0":         summaryDoc(map[string]string{"objective": `"a\u001f"`}),
		"escaped backspace":  summaryDoc(map[string]string{"objective": `"a\b"`}),
		"raw C1":             summaryDoc(map[string]string{"objective": "\"a\u0085\""}),
		"escaped C1":         summaryDoc(map[string]string{"decisions": `["\u009f"]`}),
		"invalid utf8":       summaryDoc(map[string]string{"objective": "\"a\xff\""}),
		"duplicate key":      summaryDoc(map[string]string{"+decisions": `[]`}),
		"escaped duplicate":  summaryDoc(map[string]string{"+\\u006fbjective": `"x"`}),
		"prose before fence": "Here:\n```json\n" + doc + "\n```",
		"prose after fence":  "```json\n" + doc + "\n```\nthanks",
		"two fences":         "```json\n" + doc + "\n```\n```json\n" + doc + "\n```",
		"unclosed fence":     "```json\n" + doc,
		"two values":         doc + doc,
		"trailing data":      doc + "x",
		"comment":            doc + "//c",
		"not object":         `["x"]`,
		"empty":              ``,
		"too large":          summaryDoc(map[string]string{"objective": `"` + strings.Repeat(" ", 4000) + `"`, "decisions": strArray(60, strings.Repeat("d", 1100))}),
	}
	for name, content := range cases {
		if _, err := ValidateSummary([]byte(content), &s); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if !scratchIsZero(&s) {
			t.Errorf("%s: scratch not zeroed", name)
		}
	}
	if len(cases["too large"]) <= maxSummaryDocumentBytes {
		t.Fatalf("too-large fixture is only %d bytes", len(cases["too large"]))
	}
	_, err := ValidateSummary([]byte(cases["unknown field"]), &s)
	if !errors.Is(err, ErrSummarySchema) {
		t.Fatalf("unknown field error = %v", err)
	}
}

func TestSummarySchemaAllocation(t *testing.T) {
	s := new(Scratch)
	content := []byte("```json\n" + summaryDoc(map[string]string{"decisions": strArray(64, strings.Repeat("d", 200))}) + "\n```")
	allocs := testing.AllocsPerRun(20, func() {
		if _, err := ValidateSummary(content, s); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ValidateSummary allocs = %v, want 0", allocs)
	}
}
