package anthropictransport

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"codex-proxy-for-claude/internal/provider"
)

type headerCase struct {
	Name     string      `json:"name"`
	In       [][2]string `json:"in"`
	Trailers [][2]string `json:"trailers"`
	Want     [][2]string `json:"want"`
	Status   int         `json:"status"`
}

func loadRequestHeaderCases(t *testing.T) []headerCase {
	var doc struct {
		Cases []headerCase `json:"cases"`
	}
	if err := json.Unmarshal(readFixture(t, "request_headers.json"), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Cases
}

// dropSuppressed removes the empty-valued sentinel used to stop Go from
// inventing a default User-Agent.
func dropSuppressed(h http.Header) http.Header {
	out := h.Clone()
	for k, v := range out {
		if len(v) == 1 && v[0] == "" {
			delete(out, k)
		}
	}
	return out
}

func TestRequestHeadersMatrix(t *testing.T) {
	for _, tc := range loadRequestHeaderCases(t) {
		var trailer http.Header
		if len(tc.Trailers) > 0 {
			trailer = pairsHeader(tc.Trailers)
		}
		in := pairsHeader(tc.In)
		before := in.Clone()
		got, lerr := nativeRequestHeaders(in, trailer)
		if !equalHeader(in, before) {
			t.Errorf("%s: inbound headers mutated", tc.Name)
		}
		if tc.Status != 0 {
			if lerr == nil || lerr.status != tc.Status {
				t.Errorf("%s: want local %d, got %+v", tc.Name, tc.Status, lerr)
			}
			continue
		}
		if lerr != nil {
			t.Errorf("%s: unexpected local error %+v", tc.Name, lerr)
			continue
		}
		if want := pairsHeader(tc.Want); !equalHeader(dropSuppressed(got), want) {
			t.Errorf("%s:\n got %v\nwant %v", tc.Name, got, want)
		}
		if tc.Name == "oauth_only_no_encoding" && (len(got["User-Agent"]) != 1 || got["User-Agent"][0] != "") {
			t.Errorf("absent user agent must be suppressed, got %q", got["User-Agent"])
		}
	}
}

// TestRequestHeadersOnTheWire proves what actually reaches the upstream over
// HTTP/1.1 and HTTP/2, including the exact absence of every local and
// cross-provider credential canary.
func TestRequestHeadersOnTheWire(t *testing.T) {
	cases := loadRequestHeaderCases(t)
	for _, h2 := range []bool{false, true} {
		for _, tc := range cases {
			if len(tc.Trailers) > 0 {
				continue
			}
			var got http.Header
			var hits atomic.Int32
			up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				got = r.Header.Clone()
				io.Copy(io.Discard, r.Body)
				io.WriteString(w, `{"input_tokens":1}`)
			})
			c := testClient(t, testOptions(), up)
			pool := newTestPool(1)
			run := runCount(t, NewCounter(c, pool), countRequest(`{"model":"m"}`, pairsHeader(tc.In)))
			if run.err != nil {
				t.Fatalf("%s h2=%v: %v", tc.Name, h2, run.err)
			}
			if tc.Status != 0 {
				if run.resp.StatusCode != tc.Status || hits.Load() != 0 || run.result.Outcome != provider.RelayLocalError {
					t.Errorf("%s h2=%v: status=%d hits=%d result=%+v", tc.Name, h2, run.resp.StatusCode, hits.Load(), run.result)
				}
				if inUse, _, _ := pool.counts(); inUse != 0 {
					t.Errorf("%s: slot leaked", tc.Name)
				}
				continue
			}
			delete(got, "Content-Length")
			want := pairsHeader(tc.Want)
			if !equalHeader(got, want) {
				t.Errorf("%s h2=%v:\n got %v\nwant %v", tc.Name, h2, got, want)
			}
			for k, vs := range got {
				for _, v := range vs {
					for _, canary := range []string{"cdx_", "cookie-canary", "proxy-canary", "evil.example", "hop"} {
						if strings.Contains(v, canary) {
							t.Errorf("%s: canary %q leaked in %s", tc.Name, canary, k)
						}
					}
				}
			}
		}
	}
}

func TestInternalHeadersClosedBuilder(t *testing.T) {
	in := pairsHeader([][2]string{
		{"Authorization", "Bearer oauth"}, {"X-Api-Key", "sk"}, {"Anthropic-Version", "2023-06-01"},
		{"Anthropic-Beta", "one"}, {"Anthropic-Beta", "two"}, {"User-Agent", "claude-cli/2.1.0 (external, cli)"},
		{"Accept", "text/event-stream"}, {"Accept-Encoding", "gzip, br"}, {"Content-Type", "text/plain"},
		{"Content-Encoding", "identity"}, {"X-Claude-Code-Session-Id", "s"}, {"X-Codex-Proxy-Key", "cdx_x"},
		{"Range", "bytes=0-1"}, {"If-None-Match", "e"}, {"If-Modified-Since", "d"}, {"Idempotency-Key", "k"},
		{"Cookie", "c"}, {"Forwarded", "f"}, {"X-Forwarded-For", "1"}, {"Via", "v"}, {"Connection", "close"},
		{"Te", "trailers"}, {"X-Unknown", "u"}, {"X-Stainless-Lang", "js"},
	})
	got, err := internalRequestHeaders(in)
	if err != nil {
		t.Fatal(err)
	}
	want := http.Header{
		"Authorization": {"Bearer oauth"}, "X-Api-Key": {"sk"}, "Anthropic-Version": {"2023-06-01"},
		"Anthropic-Beta": {"one", "two"}, "User-Agent": {"claude-cli/2.1.0 (external, cli)"},
		"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Accept-Encoding": {"identity"},
	}
	if !equalHeader(got, want) {
		t.Fatalf("got %v", got)
	}
	if _, err := internalRequestHeaders(pairsHeader([][2]string{{"Authorization", "a"}, {"Authorization", "b"}})); err == nil {
		t.Fatal("ambiguous authorization accepted")
	}
}

func TestInternalHeadersInvalidUserAgentOmitted(t *testing.T) {
	for name, ua := range map[string][]string{
		"absent":    nil,
		"duplicate": {"a", "b"},
		"too_long":  {strings.Repeat("a", 513)},
		"control":   {"claude\x01cli"},
		"non_ascii": {"claudé"},
		"empty":     {""},
	} {
		in := http.Header{"Authorization": {"Bearer x"}}
		if ua != nil {
			in["User-Agent"] = ua
		}
		got, err := internalRequestHeaders(in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if v := got["User-Agent"]; len(v) != 1 || v[0] != "" {
			t.Errorf("%s: user agent must be omitted (suppressed), got %q", name, v)
		}
	}
	got, _ := internalRequestHeaders(http.Header{"User-Agent": {strings.Repeat("a", 512)}})
	if got.Get("User-Agent") != strings.Repeat("a", 512) {
		t.Fatal("512-byte user agent must be kept")
	}
}

func TestResponseHeadersKeepLocalIdentity(t *testing.T) {
	dst := http.Header{"X-Request-Id": {"01JLOCALREQUEST"}}
	src := http.Header{
		"X-Request-Id":             {"req_upstream"},
		"X-Codex-Proxy-Startup-Id": {"spoofed"},
		"Request-Id":               {"req_native"},
	}
	copyResponseHeaders(dst, src, nil)
	if got := dst.Values("X-Request-Id"); len(got) != 1 || got[0] != "01JLOCALREQUEST" {
		t.Fatalf("X-Request-Id = %q", got)
	}
	if dst.Get("X-Codex-Proxy-Startup-Id") != "" || dst.Get("Request-Id") != "req_native" {
		t.Fatalf("headers = %v", dst)
	}
}

// TestInferenceAcceptEncodingPrefersIdentity pins the F-002 negotiation
// rule (RFC 9110 section 12.5.3): native inference asks Anthropic for an
// unencoded response whenever the client's own Accept-Encoding still admits
// identity, so the usage observer can read the relayed bytes; a client that
// excludes identity, or whose field cannot be parsed, keeps its field
// unchanged (and that response stays unobserved, as before).
func TestInferenceAcceptEncodingPrefersIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       []string // nil: field absent
		identity bool
	}{
		{"absent", nil, true},
		{"claude_code_2_1_318", []string{"gzip, deflate, br, zstd"}, true},
		{"gzip_only", []string{"gzip"}, true},
		{"empty_value", []string{""}, true},
		{"identity", []string{"identity"}, true},
		{"identity_uppercase_q", []string{"IDENTITY;Q=0.001"}, true},
		{"identity_positive_beats_star_zero", []string{"gzip;q=1.0, identity; q=0.5, *;q=0"}, true},
		{"star_zero_then_identity", []string{"*;q=0, identity;q=0.1"}, true},
		{"split_lines", []string{"gzip", "br"}, true},
		{"empty_elements", []string{" , gzip ,, br ,"}, true},
		{"q_one_three_zeros", []string{"gzip;q=1.000"}, true},
		{"identity_zero", []string{"identity;q=0"}, false},
		{"identity_zero_point_000", []string{"gzip, identity;q=0.000"}, false},
		{"star_zero", []string{"gzip, *;q=0"}, false},
		{"identity_zero_on_second_line", []string{"gzip", "identity;q=0"}, false},
		{"repeated_identity_zero_first", []string{"identity;q=0, identity"}, false},
		{"repeated_identity_zero_last", []string{"identity, identity;q=0"}, false},
		{"two_weights", []string{"gzip;q=0.5;q=1"}, false},
		{"space_around_equals", []string{"gzip;q = 1"}, false},
		{"q_above_one", []string{"gzip;q=2"}, false},
		{"q_too_precise", []string{"gzip;q=0.0001"}, false},
		{"q_not_number", []string{"gzip;q=abc"}, false},
		{"q_exponent", []string{"gzip;q=1e0"}, false},
		{"unknown_parameter", []string{"gzip;level=9"}, false},
		{"empty_coding", []string{";q=1"}, false},
	} {
		h := http.Header{"Authorization": {"Bearer oauth"}, "Anthropic-Beta": {"one", "two"}}
		if tc.in != nil {
			h["Accept-Encoding"] = append([]string(nil), tc.in...)
		}
		want := h.Clone()
		if tc.identity {
			want["Accept-Encoding"] = []string{"identity"}
		}
		preferIdentityEncoding(h)
		if !equalHeader(h, want) {
			t.Errorf("%s: got %v, want %v", tc.name, h, want)
		}
	}
	// Every case variant is read, and none survives beside the replacement.
	h := http.Header{"accept-encoding": {"gzip"}, "ACCEPT-ENCODING": {"br"}}
	if preferIdentityEncoding(h); !equalHeader(h, http.Header{"Accept-Encoding": {"identity"}}) {
		t.Errorf("case variants: got %v", h)
	}
	h = http.Header{"accept-encoding": {"gzip"}, "ACCEPT-ENCODING": {"identity;q=0"}}
	if preferIdentityEncoding(h); !equalHeader(h, http.Header{"accept-encoding": {"gzip"}, "ACCEPT-ENCODING": {"identity;q=0"}}) {
		t.Errorf("excluded identity in a case variant: got %v", h)
	}
}
