package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxConfigurationBytes int64 = 8 << 20

type Anthropic struct {
	BaseURL                   string `yaml:"base_url"`
	MaxConcurrency            int    `yaml:"max_concurrency"`
	DiscoveryMaxConcurrency   int    `yaml:"discovery_max_concurrency"`
	DiscoveryTimeout          string `yaml:"discovery_timeout"`
	DiscoveryMaxBodyBytes     int64  `yaml:"discovery_max_body_bytes"`
	DiscoveryMaxModels        int    `yaml:"discovery_max_models"`
	DiscoveryMaxResponseBytes int64  `yaml:"discovery_max_response_bytes"`
	LocalCatalogueMaxAliases  int    `yaml:"local_catalogue_max_aliases"`
	LocalCatalogueMaxBytes    int64  `yaml:"local_catalogue_max_bytes"`
	ConnectTimeout            string `yaml:"connect_timeout"`
	TLSHandshakeTimeout       string `yaml:"tls_handshake_timeout"`
	ResponseHeaderTimeout     string `yaml:"response_header_timeout"`
	ResponseBodyIdleTimeout   string `yaml:"response_body_idle_timeout"`
	DownstreamWriteTimeout    string `yaml:"downstream_write_timeout"`
	NonstreamObservationBytes int64  `yaml:"nonstream_observation_bytes"`
	SSEObserverLineBytes      int64  `yaml:"sse_observer_line_bytes"`
	SSEObserverEventBytes     int64  `yaml:"sse_observer_event_bytes"`
	SSEObserverTotalBytes     int64  `yaml:"sse_observer_total_bytes"`
}

type Handoff struct {
	Enabled                  bool   `yaml:"enabled"`
	Timeout                  string `yaml:"timeout"`
	MaxOutputTokens          int    `yaml:"max_output_tokens"`
	MaxConcurrency           int    `yaml:"max_concurrency"`
	MaxWaitersPerSession     int    `yaml:"max_waiters_per_session"`
	MaxEntries               int    `yaml:"max_entries"`
	MaxTotalBytes            int64  `yaml:"max_total_bytes"`
	MaxSummaryContentBytes   int64  `yaml:"max_summary_content_bytes"`
	MaxSummaryResponseBytes  int64  `yaml:"max_summary_response_bytes"`
	MaxMutationOverheadBytes int64  `yaml:"max_mutation_overhead_bytes"`
	IdleTTL                  string `yaml:"idle_ttl"`
}

func defaultAnthropic() Anthropic {
	return Anthropic{
		BaseURL:                   "https://api.anthropic.com",
		MaxConcurrency:            8,
		DiscoveryMaxConcurrency:   2,
		DiscoveryTimeout:          "2s",
		DiscoveryMaxBodyBytes:     2097152,
		DiscoveryMaxModels:        2048,
		DiscoveryMaxResponseBytes: 8388608,
		LocalCatalogueMaxAliases:  4096,
		LocalCatalogueMaxBytes:    5242880,
		ConnectTimeout:            "10s",
		TLSHandshakeTimeout:       "10s",
		ResponseHeaderTimeout:     "30s",
		ResponseBodyIdleTimeout:   "90s",
		DownstreamWriteTimeout:    "30s",
		NonstreamObservationBytes: 4194304,
		SSEObserverLineBytes:      1048576,
		SSEObserverEventBytes:     2097152,
		SSEObserverTotalBytes:     8388608,
	}
}
func defaultHandoff() Handoff {
	return Handoff{
		Enabled:                  true,
		Timeout:                  "60s",
		MaxOutputTokens:          8192,
		MaxConcurrency:           2,
		MaxWaitersPerSession:     4,
		MaxEntries:               1024,
		MaxTotalBytes:            33554432,
		MaxSummaryContentBytes:   65536,
		MaxSummaryResponseBytes:  262144,
		MaxMutationOverheadBytes: 262144,
		IdleTTL:                  "24h",
	}
}

func (cfg Config) validateMultiProvider() error {
	a, h, s := cfg.Anthropic, cfg.Handoff, cfg.Settings
	if a.BaseURL != "https://api.anthropic.com" {
		return errors.New("anthropic.base_url must be https://api.anthropic.com")
	}
	for _, f := range []struct {
		name       string
		value, max int64
	}{
		{"settings.max_request_body", s.MaxRequestBody, 64 << 20},
		{"settings.protected_request_slots", int64(s.ProtectedRequestSlots), 64},
		{"settings.count_request_slots", int64(s.CountRequestSlots), 63},
		{"settings.max_inbound_connections", int64(s.MaxInboundConnections), 512},
		{"anthropic.max_concurrency", int64(a.MaxConcurrency), 32},
		{"anthropic.discovery_max_concurrency", int64(a.DiscoveryMaxConcurrency), 8},
		{"anthropic.discovery_max_body_bytes", a.DiscoveryMaxBodyBytes, 64 << 20},
		{"anthropic.discovery_max_models", int64(a.DiscoveryMaxModels), 8192},
		{"anthropic.discovery_max_response_bytes", a.DiscoveryMaxResponseBytes, 64 << 20},
		{"anthropic.local_catalogue_max_aliases", int64(a.LocalCatalogueMaxAliases), 4096},
		{"anthropic.local_catalogue_max_bytes", a.LocalCatalogueMaxBytes, 64 << 20},
		{"anthropic.nonstream_observation_bytes", a.NonstreamObservationBytes, 64 << 20},
		{"anthropic.sse_observer_line_bytes", a.SSEObserverLineBytes, 8 << 20},
		{"anthropic.sse_observer_event_bytes", a.SSEObserverEventBytes, 16 << 20},
		{"anthropic.sse_observer_total_bytes", a.SSEObserverTotalBytes, 64 << 20},
		{"handoff.max_output_tokens", int64(h.MaxOutputTokens), 65536},
		{"handoff.max_concurrency", int64(h.MaxConcurrency), 8},
		{"handoff.max_waiters_per_session", int64(h.MaxWaitersPerSession), 64},
		{"handoff.max_entries", int64(h.MaxEntries), 4096},
		{"handoff.max_total_bytes", h.MaxTotalBytes, 128 << 20},
		{"handoff.max_summary_content_bytes", h.MaxSummaryContentBytes, 64 << 10},
		{"handoff.max_summary_response_bytes", h.MaxSummaryResponseBytes, 1 << 20},
		{"handoff.max_mutation_overhead_bytes", h.MaxMutationOverheadBytes, 1 << 20},
	} {
		if f.value <= 0 || f.value > f.max {
			return fmt.Errorf("%s must be positive and at most %d", f.name, f.max)
		}
	}
	for _, f := range []struct {
		name, value string
		max         time.Duration
	}{
		{"anthropic.discovery_timeout", a.DiscoveryTimeout, 5 * time.Minute},
		{"anthropic.connect_timeout", a.ConnectTimeout, 5 * time.Minute},
		{"anthropic.tls_handshake_timeout", a.TLSHandshakeTimeout, 5 * time.Minute},
		{"anthropic.response_header_timeout", a.ResponseHeaderTimeout, 5 * time.Minute},
		{"anthropic.response_body_idle_timeout", a.ResponseBodyIdleTimeout, 5 * time.Minute},
		{"anthropic.downstream_write_timeout", a.DownstreamWriteTimeout, 5 * time.Minute},
		{"handoff.timeout", h.Timeout, 5 * time.Minute},
		{"handoff.idle_ttl", h.IdleTTL, 7 * 24 * time.Hour},
	} {
		d, e := time.ParseDuration(f.value)
		if e != nil || d <= 0 || d > f.max {
			return fmt.Errorf("%s must be a positive duration at most %s", f.name, f.max)
		}
	}
	// All operands have small positive range bounds above, so these sums cannot overflow.
	for _, rule := range []struct {
		invalid bool
		name    string
	}{
		{h.MaxSummaryContentBytes > h.MaxTotalBytes, "handoff summary content exceeds total"},
		{h.MaxSummaryContentBytes >= h.MaxSummaryResponseBytes, "handoff summary content must be smaller than response"},
		{h.MaxConcurrency > s.ProtectedRequestSlots, "handoff concurrency exceeds protected slots"},
		{h.MaxWaitersPerSession > s.ProtectedRequestSlots, "handoff waiters exceed protected slots"},
		{a.MaxConcurrency+a.DiscoveryMaxConcurrency > 64, "provider concurrency exceeds 64"},
		{a.SSEObserverLineBytes > a.SSEObserverEventBytes || a.SSEObserverEventBytes > a.SSEObserverTotalBytes, "SSE line/event/total order"},
		{a.LocalCatalogueMaxBytes+a.DiscoveryMaxBodyBytes+65536 > a.DiscoveryMaxResponseBytes, "discovery response envelope reserve"},
		{h.MaxMutationOverheadBytes < 2*h.MaxSummaryContentBytes+16384, "mutation overhead escape reserve"},
		{s.MaxInboundConnections < s.ProtectedRequestSlots+a.DiscoveryMaxConcurrency+4, "inbound connection reserve"},
		// F-203: counts hold at most count_request_slots of the protected
		// slots; at least one must stay free of counts for inference (default
		// 8 of 12 leaves 4).
		{s.CountRequestSlots >= s.ProtectedRequestSlots, "count_request_slots must be below protected_request_slots"},
	} {
		if rule.invalid {
			return fmt.Errorf("cross-field: %s", rule.name)
		}
	}
	if len(cfg.Aliases) > a.LocalCatalogueMaxAliases {
		return errors.New("configured aliases exceed anthropic.local_catalogue_max_aliases")
	}
	if len(cfg.Denylist) > 8192 {
		return errors.New("denylist exceeds 8192 entries")
	}
	for name, alias := range cfg.Aliases {
		if !validModelIdentifier(name) {
			return errors.New("invalid configured alias identifier")
		}
		if len(alias.Targets) > 64 {
			return errors.New("configured alias exceeds 64 targets")
		}
		for _, target := range alias.Targets {
			_, id, ok := strings.Cut(target.Target, ":")
			if !ok || !validModelIdentifier(id) {
				return errors.New("invalid configured target model identifier")
			}
		}
	}
	for _, sub := range cfg.Subscriptions {
		for _, id := range sub.Models.IDs {
			if !validModelIdentifier(id) {
				return errors.New("invalid configured model identifier")
			}
		}
	}
	retained, err := cfg.RetainedBufferBytes()
	if err != nil {
		return err
	}
	if retained > RetainedBufferCeiling {
		return errors.New("retained buffer envelope exceeds 512 MiB")
	}
	return nil
}

func validModelIdentifier(s string) bool {
	if s == "" || len(s) > 512 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
