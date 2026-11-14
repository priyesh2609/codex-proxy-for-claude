package config

import (
	"errors"
	"math"
)

const RetainedBufferCeiling int64 = 512 << 20

// RetainedBufferBytes is a pure calculator; Validate separately enforces policy.
// No allocation size or loop bound is derived from configuration values.
func (cfg Config) RetainedBufferBytes() (int64, error) {
	var c checkedMemory
	a, h, s := cfg.Anthropic, cfg.Handoff, cfg.Settings
	r, p := s.MaxRequestBody, int64(s.ProtectedRequestSlots)
	m := c.add(r, h.MaxMutationOverheadBytes)
	hc, d := int64(h.MaxConcurrency), int64(a.DiscoveryMaxConcurrency)
	o := c.add(a.SSEObserverLineBytes, a.SSEObserverEventBytes)
	if a.NonstreamObservationBytes < 0 {
		c.invalid = true
	}
	if a.NonstreamObservationBytes > o {
		o = a.NonstreamObservationBytes
	}
	j := c.add(4096, c.mul(32, int64(a.DiscoveryMaxModels)))
	n := c.add(
		// Count slots (settings.count_request_slots) are a subset of p and a
		// waiting count has read no body, so they add no term (F-203).
		c.mul(r, p),               // original request bodies
		c.mul(c.add(m, 16384), p), // dispatch clone plus request scanner
		c.mul(m, hc),              // summary-generation clones
		h.MaxTotalBytes,
		c.mul(o, int64(a.MaxConcurrency)),
		c.mul(c.add(a.DiscoveryMaxBodyBytes, a.DiscoveryMaxResponseBytes, j), d),
		a.LocalCatalogueMaxBytes,
		c.mul(c.add(h.MaxSummaryResponseBytes, h.MaxSummaryContentBytes, 16384), hc),
		c.mul((1<<20)+4096, int64(s.MaxInboundConnections)),
		c.mul(2<<20, c.add(p, d)), // peak upstream metadata
	)
	if c.invalid {
		return 0, errors.New("retained buffer arithmetic overflow or negative operand")
	}
	return n, nil
}

type checkedMemory struct{ invalid bool }

func (c *checkedMemory) add(values ...int64) int64 {
	var n int64
	for _, v := range values {
		if v < 0 || n > math.MaxInt64-v {
			c.invalid = true
			return 0
		}
		n += v
	}
	return n
}
func (c *checkedMemory) mul(a, b int64) int64 {
	if a < 0 || b < 0 || (b != 0 && a > math.MaxInt64/b) {
		c.invalid = true
		return 0
	}
	return a * b
}
