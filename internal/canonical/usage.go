package canonical

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
)

// ParseProviderUsage validates a Responses usage object. Missing and null are
// distinct from an explicit zero-valued object because only the latter proves
// that the provider produced accounting data.
func ParseProviderUsage(raw json.RawMessage) (ProviderUsage, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ProviderUsage{}, false, nil
	}
	var wire struct {
		InputTokens  json.RawMessage `json:"input_tokens"`
		OutputTokens json.RawMessage `json:"output_tokens"`
		CachedTokens json.RawMessage `json:"cached_tokens"`
		CacheWrite   json.RawMessage `json:"cache_write_tokens"`
		InputDetails struct {
			CachedTokens json.RawMessage `json:"cached_tokens"`
			CacheWrite   json.RawMessage `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails struct {
			Reasoning json.RawMessage `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	if json.Unmarshal(trimmed, &wire) != nil || missingUsageNumber(wire.InputTokens) || missingUsageNumber(wire.OutputTokens) {
		return ProviderUsage{}, false, errors.New("invalid usage")
	}
	values := []*json.RawMessage{&wire.InputTokens, &wire.OutputTokens, &wire.CachedTokens, &wire.CacheWrite, &wire.InputDetails.CachedTokens, &wire.InputDetails.CacheWrite, &wire.OutputDetails.Reasoning}
	parsed := make([]int64, len(values))
	for index, value := range values {
		number, err := safeUsageNumber(*value)
		if err != nil {
			return ProviderUsage{}, false, err
		}
		parsed[index] = number
	}
	read := parsed[2]
	if len(wire.InputDetails.CachedTokens) != 0 {
		read = parsed[4]
	}
	write := parsed[3]
	if len(wire.InputDetails.CacheWrite) != 0 {
		write = parsed[5]
	}
	return ProviderUsage{InputTokens: parsed[0], OutputTokens: parsed[1], CacheReadTokens: read, CacheWriteTokens: write, ReasoningTokens: parsed[6]}, true, nil
}

func missingUsageNumber(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func safeUsageNumber(raw json.RawMessage) (int64, error) {
	if missingUsageNumber(raw) {
		return 0, nil
	}
	text := string(bytes.TrimSpace(raw))
	if strings.ContainsAny(text, ".eE") {
		return 0, errors.New("invalid usage number")
	}
	value, ok := new(big.Int).SetString(text, 10)
	if !ok {
		return 0, errors.New("invalid usage number")
	}
	if value.Sign() < 0 {
		return 0, nil
	}
	if !value.IsInt64() {
		return math.MaxInt64, nil
	}
	return value.Int64(), nil
}
