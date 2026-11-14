package transition

import "codex-proxy-for-claude/internal/provider"

// Closed handoff summary schema bounds (spec §10.2).
const (
	maxSummaryObjectiveBytes = 4096
	maxSummaryArrayItems     = 64
	maxSummaryItemBytes      = 2048
	maxSummaryTotalItems     = 128
	maxSummaryDocumentBytes  = 65536
)

// ErrSummarySchema is the fixed closed-schema rejection.
const ErrSummarySchema provider.Error = "summary_schema_invalid"

// summaryFields is the closed field set; index 0 is version and 1 objective,
// the rest are string arrays.
var summaryFields = [...]string{
	"version", "objective", "established_facts", "decisions", "constraints",
	"completed_work", "relevant_identifiers", "tool_and_artifact_state",
	"unresolved_issues", "next_actions",
}

const summaryAllFields = 1<<len(summaryFields) - 1

// ValidateSummary validates extracted summary content in place against the
// closed handoff schema and returns the sub-slice holding the JSON document
// (one outer Markdown fence removed). It uses only s and zeroes it on return;
// it materializes no decoded tree and allocates nothing. Every rejection is
// ErrSummarySchema, including content that does not tokenize as JSON at all.
// Example (F-201/F-104): asked "What is the codename? Reply with just the
// codename.", a source model that answers instead of summarizing returns
// "BLUE-HERON-7731"; the scanner stops at 'B' with json_syntax_invalid, which
// the coordinator, knowing only ErrSummarySchema as an output error, used to
// report as handoff_failure "provider". (Haiku's live answer "4412" happened
// to tokenize as a number and was already reported as invalid_output.)
func ValidateSummary(content []byte, s *Scratch) (doc []byte, err error) {
	defer s.Zero()
	defer func() {
		if err != nil {
			doc, err = nil, ErrSummarySchema
		}
	}()
	doc, ok := stripSummaryFence(content)
	if !ok || len(doc) > maxSummaryDocumentBytes {
		return nil, ErrSummarySchema
	}
	if err := s.resetSlice(doc, true); err != nil {
		return nil, err
	}
	if t, err := s.next(); err != nil {
		return nil, err
	} else if t != tokObjStart {
		return nil, ErrSummarySchema
	}
	var seen uint16
	total := 0
	for {
		t, err := s.next()
		if err != nil {
			return nil, err
		}
		if t == tokObjEnd {
			break
		}
		field := -1
		for i, name := range summaryFields {
			if s.capIs(name) {
				field = i
				break
			}
		}
		if field < 0 || seen&(1<<field) != 0 {
			return nil, ErrSummarySchema
		}
		seen |= 1 << field
		t, err = s.next()
		if err != nil {
			return nil, err
		}
		st := &s.state
		switch field {
		case 0:
			if t != tokNumber || st.tokEnd-st.tokStart != 1 || doc[st.tokStart] != '1' {
				return nil, ErrSummarySchema
			}
		case 1:
			if t != tokString || st.badCtl || st.decLen > maxSummaryObjectiveBytes {
				return nil, ErrSummarySchema
			}
		default:
			if t != tokArrStart {
				return nil, ErrSummarySchema
			}
			items := 0
			for {
				t, err = s.next()
				if err != nil {
					return nil, err
				}
				if t == tokArrEnd {
					break
				}
				items++
				total++
				if t != tokString || st.badCtl || st.decLen > maxSummaryItemBytes ||
					items > maxSummaryArrayItems || total > maxSummaryTotalItems {
					return nil, ErrSummarySchema
				}
			}
		}
	}
	if t, err := s.next(); err != nil {
		return nil, err
	} else if t != tokEOF || seen != summaryAllFields {
		return nil, ErrSummarySchema
	}
	return doc, nil
}

// stripSummaryFence removes at most one outer Markdown fence ("```" or
// "```json" line, closing "```" line) surrounded only by whitespace. Content
// that does not start with a fence is returned unchanged for strict parsing,
// so prose, a second fence, or trailing data is rejected by the scanner.
func stripSummaryFence(content []byte) ([]byte, bool) {
	trimmed := trimJSONSpace(content)
	if len(trimmed) < 3 || string(trimmed[:3]) != "```" {
		return content, true
	}
	body := trimmed[3:]
	if len(body) >= 4 && string(body[:4]) == "json" {
		body = body[4:]
	}
	switch {
	case len(body) >= 2 && body[0] == '\r' && body[1] == '\n':
		body = body[2:]
	case len(body) >= 1 && body[0] == '\n':
		body = body[1:]
	default:
		return nil, false
	}
	if len(body) < 3 || string(body[len(body)-3:]) != "```" {
		return nil, false
	}
	body = body[:len(body)-3]
	switch {
	case len(body) >= 2 && body[len(body)-2] == '\r' && body[len(body)-1] == '\n':
		body = body[:len(body)-2]
	case len(body) >= 1 && body[len(body)-1] == '\n':
		body = body[:len(body)-1]
	default:
		return nil, false
	}
	return body, true
}

func trimJSONSpace(b []byte) []byte {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	for len(b) > 0 && isSpace(b[0]) {
		b = b[1:]
	}
	for len(b) > 0 && isSpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	return b
}

// Target bridge block framing: {"type":"text","text":"<escaped prologue,
// summary, epilogue>"}. The summary validator admits only text whose
// shortest escaping (quote, backslash, tab, CR, LF as two bytes; every other
// byte raw) at most doubles it, so a validated summary of n bytes yields a
// block of at most bridgeBlockFixed + 2n bytes.
const (
	bridgeBlockOpen  = `{"type":"text","text":"`
	bridgeBlockClose = `"}`
)

var bridgeBlockFixed = len(bridgeBlockOpen) + escapedTextLen(targetBridgePrologue) +
	escapedTextLen(targetBridgeEpilogue) + len(bridgeBlockClose)

// escapedTextLen is the encoded length of p under the mutator's escaping.
func escapedTextLen[T string | []byte](p T) int {
	n := 0
	for i := 0; i < len(p); i++ {
		n += escapedLen(p[i])
	}
	return n
}

// bridgeBlockLen is the exact encoded size of the bridge block for doc.
func bridgeBlockLen(doc []byte) int { return bridgeBlockFixed + escapedTextLen(doc) }

// BridgeBlockBound is the maximum encoded bridge block size for a validated
// summary of n bytes; handoff.max_mutation_overhead_bytes must cover it plus
// the string-content container growth (see targetStringWrapBytes).
func BridgeBlockBound(n int) int { return bridgeBlockFixed + 2*n }
