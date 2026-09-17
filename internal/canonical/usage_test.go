package canonical_test

import (
	"encoding/json"
	"math"
	"testing"

	"codex-proxy-for-claude/internal/canonical"
)

func TestParseProviderUsagePresenceAndRequiredTotals(t *testing.T) {
	for _, test := range []struct {
		name        string
		raw         string
		wantPresent bool
		wantErr     bool
	}{
		{name: "missing", raw: "", wantPresent: false},
		{name: "null", raw: "null", wantPresent: false},
		{name: "explicit zero", raw: `{"input_tokens":0,"output_tokens":0}`, wantPresent: true},
		{name: "empty object", raw: `{}`, wantErr: true},
		{name: "missing output", raw: `{"input_tokens":1}`, wantErr: true},
		{name: "missing input", raw: `{"output_tokens":1}`, wantErr: true},
		{name: "null input", raw: `{"input_tokens":null,"output_tokens":1}`, wantErr: true},
		{name: "fractional", raw: `{"input_tokens":1.5,"output_tokens":1}`, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, present, err := canonical.ParseProviderUsage(json.RawMessage(test.raw))
			if (err != nil) != test.wantErr || present != test.wantPresent {
				t.Fatalf("ParseProviderUsage(%q) present=%t err=%v", test.raw, present, err)
			}
		})
	}
}

func TestParseProviderUsageNormalizesBoundedCounters(t *testing.T) {
	usage, present, err := canonical.ParseProviderUsage(json.RawMessage(`{
  "input_tokens": 12,
  "output_tokens": 4,
  "cached_tokens": 2,
  "cache_write_tokens": 3,
  "input_tokens_details": {"cached_tokens": 5, "cache_write_tokens": 6},
  "output_tokens_details": {"reasoning_tokens": 7}
}`))
	if err != nil || !present {
		t.Fatalf("ParseProviderUsage present=%t err=%v", present, err)
	}
	if usage.InputTokens != 12 || usage.OutputTokens != 4 || usage.CacheReadTokens != 5 || usage.CacheWriteTokens != 6 || usage.ReasoningTokens != 7 {
		t.Fatalf("usage=%#v", usage)
	}

	usage, present, err = canonical.ParseProviderUsage(json.RawMessage(`{"input_tokens":-1,"output_tokens":999999999999999999999999}`))
	if err != nil || !present || usage.InputTokens != 0 || usage.OutputTokens != math.MaxInt64 {
		t.Fatalf("bounded usage=%#v present=%t err=%v", usage, present, err)
	}
}
