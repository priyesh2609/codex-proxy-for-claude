package transition_test

import (
	"bytes"
	tr "codex-proxy-for-claude/internal/transition"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

var (
	_ func() (tr.Policy, error)                                  = tr.EmbeddedPolicy
	_ func(fs.FS) (tr.Policy, error)                             = tr.ValidateCompatibilityFS
	_ func([]byte, tr.MarkerRoute, io.Reader) (tr.Marker, error) = tr.MintMarker
	_ func(string) tr.Marker                                     = tr.ParseMarker
	_ func([]byte, string) tr.Marker                             = tr.VerifyMarker
)

func TestCompatibilityAPIScaffold(t *testing.T) {
	p := tr.Policy{}
	if p.Valid() || p.State() != tr.LegacyStateInvalid || p.Epoch() != 0 || p.RecordSHA256() != "" || p.FixtureSHA256() != "" || p.DecideLegacyThinking(time.Now(), true, "claude-cli/1", "model") != tr.LegacyDecisionRejectAmbiguous {
		t.Fatal("unsafe zero policy")
	}
	m := tr.Marker{}
	if m.Valid() || m.Route() != tr.MarkerRouteInvalid || m.String() != "" || tr.ParseMarker("").Valid() || tr.VerifyMarker(nil, "").Valid() {
		t.Fatal("unsafe zero marker")
	}
}

const pending = "{\"schema\":\"codex-proxy/legacy-thinking-state/v1\",\"state\":\"pending\"}\n"
const disabled = "{\"schema\":\"codex-proxy/legacy-thinking-state/v1\",\"state\":\"legacy_disabled\"}\n"

func canon(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return b.Bytes()
}
func sha(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func epochFixture(t *testing.T, changeFixture, changeRecord func(map[string]any)) fstest.MapFS {
	t.Helper()
	f := map[string]any{"claude_code_build": "claude-cli/2.1.0", "native_model_ids": []string{"model-a", "model-b"}, "native_redacted_thinking_observed": false, "native_thinking_all_signed": true, "native_thinking_legacy_hex_observed": false, "native_unsigned_thinking_observed": false, "pro_codex_thinking_signed": true, "schema": "codex-proxy/legacy-thinking-probe/v1"}
	if changeFixture != nil {
		changeFixture(f)
	}
	fb := canon(f)
	r := map[string]any{"claude_code_build": f["claude_code_build"], "epoch": 1, "native_model_ids": f["native_model_ids"], "not_after": "2026-10-31T23:59:59Z", "probe_fixture_sha256": sha(fb), "schema": "codex-proxy/legacy-thinking-compat/v1"}
	if changeRecord != nil {
		changeRecord(r)
	}
	rb := canon(r)
	s := canon(map[string]any{"fixture": "fixture-" + sha(fb) + ".json", "record": "record-" + sha(rb) + ".json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1"})
	return fstest.MapFS{"state.json": {Data: s}, "fixture-" + sha(fb) + ".json": {Data: fb}, "record-" + sha(rb) + ".json": {Data: rb}}
}
func TestLegacyCompatibilityPendingCanonical(t *testing.T) {
	// Task 4 installed the reviewed Phase 0 evidence (a9d5853), so the embedded
	// policy is the frozen epoch-1 state; a revert to pending must fail here.
	p, e := tr.EmbeddedPolicy()
	if e != nil || !p.Valid() || p.State() != tr.LegacyStateEpoch1 || p.Epoch() != 1 {
		t.Fatalf("embedded policy is not the installed epoch1: %v, %v", p, e)
	}
	p, e = tr.ValidateCompatibilityFS(fstest.MapFS{"state.json": {Data: []byte(pending)}})
	if e != nil || !p.Valid() || p.Epoch() != 0 {
		t.Fatalf("canonical pending: %v", e)
	}
}
func TestLegacyCompatibilityDisabledCanonical(t *testing.T) {
	f := fstest.MapFS{"state.json": {Data: []byte(disabled)}}
	p, e := tr.ValidateCompatibilityFS(f)
	if e != nil || p.State() != tr.LegacyStateDisabled {
		t.Fatalf("canonical disabled: %v", e)
	}
	for _, mode := range []fs.FileMode{0, fs.ModeDir, fs.ModeSymlink, fs.ModeNamedPipe} {
		f["extra"] = &fstest.MapFile{Mode: mode}
		if _, e := tr.ValidateCompatibilityFS(f); e == nil {
			t.Fatal("extra accepted")
		}
	}
}
func TestLegacyCompatibilityEpoch1Canonical(t *testing.T) {
	f := epochFixture(t, nil, nil)
	p, e := tr.ValidateCompatibilityFS(f)
	if e != nil || !p.Valid() || p.Epoch() != 1 || p.State() != tr.LegacyStateEpoch1 {
		t.Fatalf("canonical epoch1: %v", e)
	}
	if f["fixture-"+p.FixtureSHA256()+".json"] == nil || f["record-"+p.RecordSHA256()+".json"] == nil {
		t.Fatal("identity mismatch")
	}
	f["state.json"].Data = []byte(disabled)
	if p.State() != tr.LegacyStateEpoch1 {
		t.Fatal("mutable policy")
	}
}
func TestLegacyCompatibilityRejectsMalformedState(t *testing.T) {
	for _, s := range []string{"", strings.TrimSpace(pending), pending + "\n", pending + "{}", " " + pending, strings.Replace(pending, ",", ", ", 1), strings.Replace(pending, "pending", "other", 1), strings.Replace(pending, "\"state\":", "\"unknown\":0,\"state\":", 1), strings.Replace(pending, "\"state\":", "\"state\":\"pending\",\"state\":", 1), strings.Replace(pending, "schema", "schem\\u0061", 1), strings.Replace(pending, "codex-proxy/", "codex-proxy\\/", 1), "null\n"} {
		if p, e := tr.ValidateCompatibilityFS(fstest.MapFS{"state.json": {Data: []byte(s)}}); e == nil || p.Valid() {
			t.Fatalf("accepted %q", s)
		}
	}
	for _, mode := range []fs.FileMode{fs.ModeSymlink, fs.ModeDir, fs.ModeNamedPipe} {
		if _, e := tr.ValidateCompatibilityFS(fstest.MapFS{"state.json": {Data: []byte(pending), Mode: mode}}); e == nil {
			t.Fatal("nonregular accepted")
		}
	}
	f := epochFixture(t, nil, nil)
	for n, v := range f {
		if n != "state.json" {
			v.Data = append(v.Data, ' ')
			break
		}
	}
	if _, e := tr.ValidateCompatibilityFS(f); e == nil {
		t.Fatal("digest mismatch accepted")
	}
}
func TestLegacyCompatibilityRejectsMalformedArtifacts(t *testing.T) {
	cases := []struct {
		name    string
		fixture bool
		key     string
		value   any
	}{
		{"build", true, "claude_code_build", "claude-cli/1 other"}, {"build-empty", true, "claude_code_build", ""}, {"build-long", true, "claude_code_build", "claude-code/" + strings.Repeat("a", 129)}, {"build-control", true, "claude_code_build", "claude-cli/1\n"},
		{"models-order", true, "native_model_ids", []string{"b", "a"}}, {"models-duplicate", true, "native_model_ids", []string{"a", "a"}}, {"models-empty", true, "native_model_ids", []string{}}, {"models-empty-id", true, "native_model_ids", []string{""}},
		{"signed", true, "native_thinking_all_signed", false}, {"hex", true, "native_thinking_legacy_hex_observed", true}, {"unsigned", true, "native_unsigned_thinking_observed", true}, {"pro", true, "pro_codex_thinking_signed", false}, {"redacted-string", true, "native_redacted_thinking_observed", "true"}, {"redacted-null", true, "native_redacted_thinking_observed", nil}, {"unknown", true, "unknown", true},
		{"epoch", false, "epoch", 2}, {"cutoff", false, "not_after", "2026-11-01T00:00:00Z"}, {"offset", false, "not_after", "2026-10-31T23:59:59+00:00"}, {"fraction", false, "not_after", "2026-10-31T23:59:59.0Z"}, {"cross-build", false, "claude_code_build", "claude-cli/2"}, {"cross-model", false, "native_model_ids", []string{"other"}}, {"cross-digest", false, "probe_fixture_sha256", strings.Repeat("0", 64)}, {"unknown", false, "unknown", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			change := func(m map[string]any) { m[c.key] = c.value }
			var f fstest.MapFS
			if c.fixture {
				f = epochFixture(t, change, nil)
			} else {
				f = epochFixture(t, nil, change)
			}
			if p, e := tr.ValidateCompatibilityFS(f); e == nil || p.Valid() {
				t.Fatal("malformed artifact accepted")
			}
		})
	}
	for _, key := range []string{"native_redacted_thinking_observed", "schema", "native_model_ids"} {
		f := epochFixture(t, func(m map[string]any) { delete(m, key) }, nil)
		if _, e := tr.ValidateCompatibilityFS(f); e == nil {
			t.Fatal("missing key accepted")
		}
	}
	f := epochFixture(t, func(m map[string]any) { m["native_model_ids"] = []string{strings.Repeat("x", 8192)} }, nil)
	if _, e := tr.ValidateCompatibilityFS(f); e == nil {
		t.Fatal("oversize accepted")
	}
}
func TestLegacyCompatibilityExactBuildAndModel(t *testing.T) {
	p, e := tr.ValidateCompatibilityFS(epochFixture(t, nil, nil))
	if e != nil {
		t.Fatal(e)
	}
	cutoff, _ := time.Parse(time.RFC3339, "2026-10-31T23:59:59Z")
	for _, c := range []struct {
		at           time.Time
		session      bool
		build, model string
		want         tr.LegacyDecision
	}{
		{cutoff.Add(-time.Nanosecond), true, "claude-cli/2.1.0", "model-a", tr.LegacyDecisionTreatAsProxy},
		{cutoff, true, "claude-cli/2.1.0", "model-a", tr.LegacyDecisionRejectAmbiguous}, {cutoff.Add(time.Nanosecond), true, "claude-cli/2.1.0", "model-a", tr.LegacyDecisionRejectAmbiguous},
		{cutoff.Add(-time.Second), false, "claude-cli/2.1.0", "model-a", tr.LegacyDecisionRejectAmbiguous}, {cutoff.Add(-time.Second), true, "claude-cli/2.1.0 other", "model-a", tr.LegacyDecisionRejectAmbiguous}, {cutoff.Add(-time.Second), true, "claude-cli/2.1.0", "other", tr.LegacyDecisionRejectAmbiguous},
	} {
		if p.DecideLegacyThinking(c.at, c.session, c.build, c.model) != c.want {
			t.Fatalf("wrong decision: %+v", c)
		}
	}
}
func TestLegacyCompatibilityAmbiguousBlockPolicy(t *testing.T) {
	for _, s := range []string{pending, disabled} {
		p, e := tr.ValidateCompatibilityFS(fstest.MapFS{"state.json": {Data: []byte(s)}})
		if e != nil {
			t.Fatal(e)
		}
		if p.DecideLegacyThinking(time.Now(), true, "claude-cli/2.1.0", "model-a") != tr.LegacyDecisionRejectAmbiguous {
			t.Fatal("unsafe policy")
		}
	}
}

func TestLegacyCompatibilityLiteralUnicodeEscapeInModel(t *testing.T) {
	f := epochFixture(t, func(m map[string]any) { m["native_model_ids"] = []string{`literal\u2028`} }, nil)
	p, err := tr.ValidateCompatibilityFS(f)
	if err != nil || p.DecideLegacyThinking(time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC), true, "claude-cli/2.1.0", `literal\u2028`) != tr.LegacyDecisionTreatAsProxy {
		t.Fatalf("literal unicode escape rejected: %v", err)
	}
}

func TestLegacyCompatibilityNativeRedactedObservation(t *testing.T) {
	for _, observed := range []bool{false, true} {
		f := epochFixture(t, func(m map[string]any) { m["native_redacted_thinking_observed"] = observed }, nil)
		p, err := tr.ValidateCompatibilityFS(f)
		if err != nil || !p.Valid() {
			t.Fatalf("native redacted observation %v: %v", observed, err)
		}
	}
}

func TestLegacyCompatibilityArtifactCanonicalRejections(t *testing.T) {
	for _, kind := range []string{"fixture", "record"} {
		for _, mutation := range []string{"duplicate", "unknown", "trailing", "reordered", "whitespace", "missing"} {
			t.Run(kind+mutation, func(t *testing.T) {
				f := epochFixture(t, nil, nil)
				var state map[string]any
				json.Unmarshal(f["state.json"].Data, &state)
				old := state[kind].(string)
				b := f[old].Data
				switch mutation {
				case "duplicate":
					b = bytes.Replace(b, []byte(`"schema":`), []byte(`"schema":"duplicate","schema":`), 1)
				case "unknown":
					b = bytes.Replace(b, []byte(`"schema":`), []byte(`"extra":true,"schema":`), 1)
				case "trailing":
					b = append(b, []byte("{}\n")...)
				case "reordered":
					var obj map[string]any
					json.Unmarshal(b, &obj)
					build, _ := json.Marshal(obj["claude_code_build"])
					delete(obj, "claude_code_build")
					rest := canon(obj)
					b = append(append(append([]byte(nil), rest[:len(rest)-2]...), []byte(`,"claude_code_build":`)...), build...)
					b = append(b, []byte("}\n")...)
				case "whitespace":
					b = bytes.Replace(b, []byte(","), []byte(", "), 1)
				case "missing":
					var obj map[string]any
					json.Unmarshal(b, &obj)
					delete(obj, "schema")
					b = canon(obj)
				}
				delete(f, old)
				name := kind + "-" + sha(b) + ".json"
				f[name] = &fstest.MapFile{Data: b}
				state[kind] = name
				f["state.json"].Data = canon(state)
				if _, err := tr.ValidateCompatibilityFS(f); err == nil {
					t.Fatal("noncanonical artifact accepted")
				}
			})
		}
	}
}
