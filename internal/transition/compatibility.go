// Package transition owns validated compatibility policy and proxy provenance.
package transition

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type LegacyState uint8

const (
	LegacyStateInvalid LegacyState = iota
	LegacyStatePending
	LegacyStateEpoch1
	LegacyStateDisabled
)

type LegacyDecision uint8

const (
	LegacyDecisionInvalid LegacyDecision = iota
	LegacyDecisionTreatAsProxy
	LegacyDecisionRejectAmbiguous
)

// Policy contains only validated identity and immutable decision inputs.
type Policy struct {
	state                  LegacyState
	record, fixture, build string
	models                 []string
}

const cutoffText = "2026-10-31T23:59:59Z"

var cutoff = time.Date(2026, 10, 31, 23, 59, 59, 0, time.UTC)
var artifactName = regexp.MustCompile(`^(fixture|record)-[0-9a-f]{64}\.json$`)
var buildToken = regexp.MustCompile(`^claude-(cli|code)/[!-~]+$`)
var invalidArtifact = errors.New("legacy_compatibility_artifact_invalid")

//go:embed compatibility/*
var embedded embed.FS

type stateDocument struct {
	Fixture string `json:"fixture,omitempty"`
	Record  string `json:"record,omitempty"`
	Schema  string `json:"schema"`
	State   string `json:"state"`
}
type fixtureDocument struct {
	Build     string   `json:"claude_code_build"`
	Models    []string `json:"native_model_ids"`
	Redacted  bool     `json:"native_redacted_thinking_observed"`
	Signed    bool     `json:"native_thinking_all_signed"`
	Hex       bool     `json:"native_thinking_legacy_hex_observed"`
	Unsigned  bool     `json:"native_unsigned_thinking_observed"`
	ProSigned bool     `json:"pro_codex_thinking_signed"`
	Schema    string   `json:"schema"`
}
type recordDocument struct {
	Build    string   `json:"claude_code_build"`
	Epoch    int      `json:"epoch"`
	Models   []string `json:"native_model_ids"`
	NotAfter string   `json:"not_after"`
	Fixture  string   `json:"probe_fixture_sha256"`
	Schema   string   `json:"schema"`
}

func decodeCanonical(b []byte, v any) error {
	if !utf8.Valid(b) || json.Unmarshal(b, v) != nil {
		return invalidArtifact
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return invalidArtifact
	}
	canonical := shortestUnicodeJSON(out.Bytes())
	if !bytes.Equal(b, canonical) {
		return invalidArtifact
	}
	return nil
}
func shortestUnicodeJSON(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && i+1 < len(b) {
			if b[i+1] == '\\' {
				out = append(out, b[i], b[i+1])
				i++
				continue
			}
			if bytes.HasPrefix(b[i:], []byte(`\u2028`)) {
				out = append(out, []byte("\u2028")...)
				i += 5
				continue
			}
			if bytes.HasPrefix(b[i:], []byte(`\u2029`)) {
				out = append(out, []byte("\u2029")...)
				i += 5
				continue
			}
		}
		out = append(out, b[i])
	}
	return out
}
func artifactDigest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func validBuild(b string) bool       { return len(b) <= 128 && buildToken.MatchString(b) }
func validModels(m []string) bool {
	if len(m) == 0 || len(m) > 8192 {
		return false
	}
	for i, s := range m {
		if s == "" || !utf8.ValidString(s) || (i > 0 && m[i-1] >= s) {
			return false
		}
	}
	return true
}

func EmbeddedPolicy() (Policy, error) {
	f, e := fs.Sub(embedded, "compatibility")
	if e != nil {
		return Policy{}, invalidArtifact
	}
	return ValidateCompatibilityFS(f)
}

// ValidateCompatibilityFS validates a closed snapshot. Physical security (FDs,
// symlinks, hard links, ownership and TOCTOU) belongs to its phase0 caller.
func ValidateCompatibilityFS(fsys fs.FS) (Policy, error) {
	fail := func() (Policy, error) { return Policy{}, invalidArtifact }
	if fsys == nil {
		return fail()
	}
	entries, e := fs.ReadDir(fsys, ".")
	if e != nil || len(entries) < 1 || len(entries) > 3 {
		return fail()
	}
	data := map[string][]byte{}
	for _, d := range entries {
		info, e := d.Info()
		if e != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
			return fail()
		}
		n := d.Name()
		if n != "state.json" && !artifactName.MatchString(n) {
			return fail()
		}
		b, e := fs.ReadFile(fsys, n)
		if e != nil || len(b) > 8192 {
			return fail()
		}
		if n != "state.json" && !strings.HasSuffix(n, "-"+artifactDigest(b)+".json") {
			return fail()
		}
		data[n] = b
	}
	var s stateDocument
	if decodeCanonical(data["state.json"], &s) != nil || s.Schema != "codex-proxy/legacy-thinking-state/v1" {
		return fail()
	}
	if s.State == "pending" || s.State == "legacy_disabled" {
		if len(data) != 1 || s.Fixture != "" || s.Record != "" {
			return fail()
		}
		state := LegacyStatePending
		if s.State == "legacy_disabled" {
			state = LegacyStateDisabled
		}
		return Policy{state: state}, nil
	}
	if s.State != "epoch1" || len(data) != 3 || !strings.HasPrefix(s.Fixture, "fixture-") || !strings.HasPrefix(s.Record, "record-") || !artifactName.MatchString(s.Fixture) || !artifactName.MatchString(s.Record) {
		return fail()
	}
	var f fixtureDocument
	var r recordDocument
	if decodeCanonical(data[s.Fixture], &f) != nil || decodeCanonical(data[s.Record], &r) != nil {
		return fail()
	}
	// Native redacted thinking is observational, not an unsigned-thinking proof.
	// Both boolean values are valid; canonical decoding still rejects null,
	// missing fields, strings, and every other type.
	if f.Schema != "codex-proxy/legacy-thinking-probe/v1" || !validBuild(f.Build) || !validModels(f.Models) || !f.Signed || f.Hex || f.Unsigned || !f.ProSigned {
		return fail()
	}
	fd := artifactDigest(data[s.Fixture])
	rd := artifactDigest(data[s.Record])
	if r.Schema != "codex-proxy/legacy-thinking-compat/v1" || r.Epoch != 1 || r.NotAfter != cutoffText || r.Fixture != fd || r.Build != f.Build || !slices.Equal(r.Models, f.Models) {
		return fail()
	}
	return Policy{state: LegacyStateEpoch1, record: rd, fixture: fd, build: f.Build, models: slices.Clone(f.Models)}, nil
}
func (p Policy) Valid() bool        { return p.state >= LegacyStatePending && p.state <= LegacyStateDisabled }
func (p Policy) State() LegacyState { return p.state }
func (p Policy) Epoch() int {
	if p.state == LegacyStateEpoch1 {
		return 1
	}
	return 0
}
func (p Policy) RecordSHA256() string  { return p.record }
func (p Policy) FixtureSHA256() string { return p.fixture }
func (p Policy) DecideLegacyThinking(now time.Time, session bool, build, model string) LegacyDecision {
	if p.state != LegacyStateEpoch1 || !session || !now.Before(cutoff) || build != p.build || !validBuild(build) || !slices.Contains(p.models, model) {
		return LegacyDecisionRejectAmbiguous
	}
	return LegacyDecisionTreatAsProxy
}
