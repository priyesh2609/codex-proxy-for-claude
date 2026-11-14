package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	ModelNamespaceSeparator string           `yaml:"model_namespace_separator"`
	Subscriptions           []Subscription   `yaml:"subscriptions"`
	Aliases                 map[string]Alias `yaml:"aliases"`
	Denylist                []string         `yaml:"denylist"`
	Settings                Settings         `yaml:"settings"`
	Anthropic               Anthropic        `yaml:"anthropic"`
	Handoff                 Handoff          `yaml:"handoff"`
}

type Subscription struct {
	Name             string `yaml:"name"`
	Type             string `yaml:"type"`
	Plan             string `yaml:"plan,omitempty"`
	Models           Models `yaml:"models"`
	ConcurrencyLimit int    `yaml:"concurrency_limit"`
	RPMLimit         int    `yaml:"rpm_limit"`
}

type Models struct {
	Auto bool
	IDs  []string
}

func (m *Models) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Value != "auto" {
			return fmt.Errorf("models scalar must be auto, got %q", node.Value)
		}
		m.Auto = true
		m.IDs = nil
		return nil
	case yaml.SequenceNode:
		var ids []string
		if err := node.Decode(&ids); err != nil {
			return fmt.Errorf("models: %w", err)
		}
		m.Auto = false
		m.IDs = ids
		return nil
	default:
		return errors.New("models must be auto or a list of model ids")
	}
}

type Alias struct {
	DisplayName string        `yaml:"display_name,omitempty"`
	Targets     []AliasTarget `yaml:"targets"`
	Surfaces    []string      `yaml:"surfaces,omitempty"`
}

type AliasTarget struct {
	Target string `yaml:"target"`
	Weight int    `yaml:"weight"`
}

func (t *AliasTarget) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Value == "" {
			return errors.New("alias target must not be empty")
		}
		t.Target = node.Value
		t.Weight = 1
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("alias target must be a string or mapping")
	}
	seenTarget := false
	seenWeight := false
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		switch key {
		case "target":
			if err := value.Decode(&t.Target); err != nil {
				return fmt.Errorf("alias target: %w", err)
			}
			seenTarget = true
		case "weight":
			if err := value.Decode(&t.Weight); err != nil {
				return fmt.Errorf("alias weight: %w", err)
			}
			seenWeight = true
		default:
			return fmt.Errorf("field %q not found in alias target", key)
		}
	}
	if !seenTarget || t.Target == "" {
		return errors.New("alias target mapping requires target")
	}
	if !seenWeight {
		return errors.New("alias target mapping requires weight")
	}
	return nil
}

type Settings struct {
	KeepaliveInterval string `yaml:"keepalive_interval"`
	// CodexClientVersion is the Codex CLI release the gateway declares to the
	// Codex backend (catalogue request, User-Agent, and version header). The
	// backend lists models according to it, so an old value hides newer models.
	CodexClientVersion    string `yaml:"codex_client_version"`
	ModelsRefresh         string `yaml:"models_refresh"`
	CatalogUnionTTL       string `yaml:"catalog_union_ttl"`
	DebugMaxWindow        string `yaml:"debug_max_window"`
	DebugCaptureBodies    bool   `yaml:"debug_capture_bodies"`
	DebugBodyMaxBytes     int64  `yaml:"debug_body_max_bytes"`
	MaxRequestBody        int64  `yaml:"max_request_body"`
	ProtectedRequestSlots int    `yaml:"protected_request_slots"`
	// CountRequestSlots is how many protected slots count_tokens requests may
	// hold at once (F-203); validated below ProtectedRequestSlots.
	CountRequestSlots         int        `yaml:"count_request_slots"`
	MaxInboundConnections     int        `yaml:"max_inbound_connections"`
	BreakerStrikeThreshold    int        `yaml:"breaker_strike_threshold"`
	CircuitOpenMS             int64      `yaml:"circuit_open_ms"`
	CircuitHalfOpenProbes     int        `yaml:"circuit_half_open_probes"`
	CircuitCloseSuccesses     int        `yaml:"circuit_close_successes"`
	CircuitBackoffFactor      float64    `yaml:"circuit_backoff_factor"`
	CircuitMaxOpenMS          int64      `yaml:"circuit_max_open_ms"`
	CircuitJitterFraction     float64    `yaml:"circuit_jitter_fraction"`
	AffinityIdleTTL           string     `yaml:"affinity_idle_ttl"`
	LogFormat                 string     `yaml:"log_format"`
	UsageRetention            string     `yaml:"usage_retention"`
	LogRetention              string     `yaml:"log_retention"`
	ErrorDiagnosticsEnabled   bool       `yaml:"error_diagnostics_enabled"`
	ErrorDiagnosticsRetention string     `yaml:"error_diagnostics_retention"`
	ErrorDiagnosticsMaxBytes  int64      `yaml:"error_diagnostics_max_bytes"`
	RateLimits                RateLimits `yaml:"rate_limits"`
	Budget                    Budget     `yaml:"budget"`
}

type RateLimits struct {
	GlobalConcurrency int `yaml:"global_concurrency"`
	GlobalRPM         int `yaml:"global_rpm"`
}

type Budget struct {
	Unit   string  `yaml:"unit"`
	Amount float64 `yaml:"amount"`
	Window string  `yaml:"window"`
	Action string  `yaml:"action"`
}

func defaultConfig() Config {
	return Config{
		ModelNamespaceSeparator: ":",
		Aliases:                 make(map[string]Alias),
		Denylist:                []string{},
		Anthropic:               defaultAnthropic(),
		Handoff:                 defaultHandoff(),
		Settings: Settings{
			KeepaliveInterval:         "10m",
			CodexClientVersion:        DefaultCodexClientVersion,
			ModelsRefresh:             "1h",
			CatalogUnionTTL:           "6h",
			DebugMaxWindow:            "1h",
			DebugBodyMaxBytes:         4096,
			MaxRequestBody:            10_485_760,
			ProtectedRequestSlots:     12,
			CountRequestSlots:         8,
			MaxInboundConnections:     128,
			BreakerStrikeThreshold:    5,
			CircuitOpenMS:             5000,
			CircuitHalfOpenProbes:     1,
			CircuitCloseSuccesses:     1,
			CircuitBackoffFactor:      2,
			CircuitMaxOpenMS:          120_000,
			CircuitJitterFraction:     0.15,
			AffinityIdleTTL:           "30m",
			LogFormat:                 "auto",
			UsageRetention:            "13152h",
			LogRetention:              "720h",
			ErrorDiagnosticsRetention: "168h",
			ErrorDiagnosticsMaxBytes:  10_485_760,
			Budget:                    Budget{Window: "monthly", Action: "block"},
		},
	}
}

func Load(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, MaxConfigurationBytes+1))
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	if int64(len(data)) > MaxConfigurationBytes {
		return Config{}, errors.New("configuration exceeds 8 MiB")
	}
	cfg := defaultConfig()
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return Config{}, errors.New("decode config: multiple YAML documents are not allowed")
		}
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (cfg Config) validate() error { return cfg.Validate() }

// Validate enforces legacy and provider settings together, including the memory ceiling.
func (cfg Config) Validate() error {
	if cfg.ModelNamespaceSeparator != ":" {
		return fmt.Errorf("model_namespace_separator must be %q", ":")
	}
	seen := make(map[string]bool)
	for _, subscription := range cfg.Subscriptions {
		if subscription.Name != "pro" && subscription.Name != "enterprise" {
			return fmt.Errorf("subscription name %q must be pro or enterprise", subscription.Name)
		}
		if seen[subscription.Name] {
			return fmt.Errorf("duplicate subscription %q", subscription.Name)
		}
		seen[subscription.Name] = true
		if subscription.Type != "chatgpt_codex" {
			return fmt.Errorf("subscription %q type must be chatgpt_codex", subscription.Name)
		}
		if subscription.Plan != "" && subscription.Plan != "pro" && subscription.Plan != "enterprise" && subscription.Plan != "auto" {
			return fmt.Errorf("subscription %q plan is invalid", subscription.Name)
		}
		if subscription.ConcurrencyLimit < 0 || subscription.RPMLimit < 0 {
			return fmt.Errorf("subscription %q limits must be non-negative", subscription.Name)
		}
	}
	for aliasName, alias := range cfg.Aliases {
		for _, surface := range alias.Surfaces {
			if surface != "anthropic" {
				return fmt.Errorf("alias %q surfaces may contain only anthropic", aliasName)
			}
		}
		for _, target := range alias.Targets {
			parts := strings.SplitN(target.Target, cfg.ModelNamespaceSeparator, 2)
			if len(parts) != 2 || parts[1] == "" || (parts[0] != "pro" && parts[0] != "enterprise") {
				return fmt.Errorf("alias %q has invalid target %q", aliasName, target.Target)
			}
			if target.Weight < 0 {
				return fmt.Errorf("alias %q target %q weight must be non-negative", aliasName, target.Target)
			}
		}
	}
	if cfg.Settings.MaxRequestBody <= 0 {
		return errors.New("settings.max_request_body must be positive")
	}
	if cfg.Settings.BreakerStrikeThreshold <= 0 {
		return errors.New("settings.breaker_strike_threshold must be positive")
	}
	maxDurationMilliseconds := int64(math.MaxInt64 / int64(time.Millisecond))
	if cfg.Settings.CircuitOpenMS <= 0 || cfg.Settings.CircuitOpenMS > maxDurationMilliseconds {
		return errors.New("settings.circuit_open_ms must be a positive duration in range")
	}
	if cfg.Settings.CircuitHalfOpenProbes <= 0 {
		return errors.New("settings.circuit_half_open_probes must be positive")
	}
	if cfg.Settings.CircuitCloseSuccesses <= 0 {
		return errors.New("settings.circuit_close_successes must be positive")
	}
	if math.IsNaN(cfg.Settings.CircuitBackoffFactor) || math.IsInf(cfg.Settings.CircuitBackoffFactor, 0) || cfg.Settings.CircuitBackoffFactor < 1 {
		return errors.New("settings.circuit_backoff_factor must be finite and at least one")
	}
	if cfg.Settings.CircuitMaxOpenMS <= 0 || cfg.Settings.CircuitMaxOpenMS > maxDurationMilliseconds {
		return errors.New("settings.circuit_max_open_ms must be a positive duration in range")
	}
	if cfg.Settings.CircuitMaxOpenMS < cfg.Settings.CircuitOpenMS {
		return errors.New("settings.circuit_max_open_ms must be at least settings.circuit_open_ms")
	}
	if math.IsNaN(cfg.Settings.CircuitJitterFraction) || math.IsInf(cfg.Settings.CircuitJitterFraction, 0) || cfg.Settings.CircuitJitterFraction < 0 || cfg.Settings.CircuitJitterFraction > 1 {
		return errors.New("settings.circuit_jitter_fraction must be finite and between zero and one")
	}
	if cfg.Settings.RateLimits.GlobalConcurrency < 0 {
		return errors.New("settings.rate_limits.global_concurrency must be non-negative")
	}
	if cfg.Settings.RateLimits.GlobalRPM < 0 {
		return errors.New("settings.rate_limits.global_rpm must be non-negative")
	}
	if cfg.Settings.Budget.Action != "block" && cfg.Settings.Budget.Action != "warn" {
		return errors.New("settings.budget.action must be block or warn")
	}
	if !ValidCodexClientVersion(cfg.Settings.CodexClientVersion) {
		return errors.New("settings.codex_client_version must be MAJOR.MINOR.PATCH with one to three digits each, for example 0.152.1")
	}
	for name, value := range map[string]string{
		"keepalive_interval": cfg.Settings.KeepaliveInterval,
		"models_refresh":     cfg.Settings.ModelsRefresh,
		"catalog_union_ttl":  cfg.Settings.CatalogUnionTTL,
		"debug_max_window":   cfg.Settings.DebugMaxWindow,
		"affinity_idle_ttl":  cfg.Settings.AffinityIdleTTL,
	} {
		duration, err := ParseDuration(value)
		if err != nil {
			return fmt.Errorf("settings.%s: %w", name, err)
		}
		if name == "affinity_idle_ttl" && duration <= 0 {
			return errors.New("settings.affinity_idle_ttl must be positive")
		}
	}
	for _, retention := range []struct {
		name  string
		value string
	}{
		{name: "usage_retention", value: cfg.Settings.UsageRetention},
		{name: "log_retention", value: cfg.Settings.LogRetention},
		{name: "error_diagnostics_retention", value: cfg.Settings.ErrorDiagnosticsRetention},
	} {
		duration, err := ParseDuration(retention.value)
		if err != nil {
			return fmt.Errorf("settings.%s: %w", retention.name, err)
		}
		if duration <= 0 {
			return fmt.Errorf("settings.%s must be positive", retention.name)
		}
	}
	if cfg.Settings.ErrorDiagnosticsMaxBytes <= 0 {
		return errors.New("settings.error_diagnostics_max_bytes must be positive")
	}
	return cfg.validateMultiProvider()
}

func ParseDuration(value string) (time.Duration, error) {
	if value == "0" {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if duration <= 0 {
		return 0, nil
	}
	return duration, nil
}

func ApplyEnvironment(cfg Config, lookup func(string) (string, bool)) (Config, error) {
	value, ok := lookup("MAX_REQUEST_BODY")
	if ok && value != "" {
		maxRequestBody, err := strconv.ParseInt(value, 10, 64)
		if err != nil || maxRequestBody <= 0 {
			return Config{}, fmt.Errorf("MAX_REQUEST_BODY must be a positive integer")
		}
		cfg.Settings.MaxRequestBody = maxRequestBody
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// DefaultCodexClientVersion is the Codex CLI release declared when the config
// does not say otherwise.
const DefaultCodexClientVersion = "0.152.1"

// ValidCodexClientVersion accepts MAJOR.MINOR.PATCH with one to three ASCII
// digits each. The value is sent upstream in a header and a URL query, so
// nothing else (no prefix, suffix, or whitespace) is allowed.
func ValidCodexClientVersion(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if len(part) < 1 || len(part) > 3 {
			return false
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return false
			}
		}
	}
	return true
}
