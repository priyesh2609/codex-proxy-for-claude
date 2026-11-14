package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/config"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckedInConfigIsCompleteAndDualSubscription(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if got, want := []string{cfg.Subscriptions[0].Name, cfg.Subscriptions[1].Name}, []string{"pro", "enterprise"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("subscription names = %#v, want %#v", got, want)
	}
	if cfg.Settings.AffinityIdleTTL != "30m" || cfg.Settings.MaxRequestBody != 10_485_760 ||
		!cfg.Settings.ErrorDiagnosticsEnabled || cfg.Settings.ErrorDiagnosticsRetention != "168h" || cfg.Settings.ErrorDiagnosticsMaxBytes != 10_485_760 {
		t.Fatalf("settings not loaded: %#v", cfg.Settings)
	}
	if len(cfg.Aliases) != 0 {
		t.Fatalf("checked-in config defines aliases %v; model IDs come from the live catalogues", cfg.Aliases)
	}
	if cfg.Settings.CodexClientVersion != config.DefaultCodexClientVersion {
		t.Fatalf("codex_client_version = %q, want the default %q", cfg.Settings.CodexClientVersion, config.DefaultCodexClientVersion)
	}
	defaults := defaultFixture(t)
	if !reflect.DeepEqual(cfg.Anthropic, defaults.Anthropic) || !reflect.DeepEqual(cfg.Handoff, defaults.Handoff) || cfg.Settings.ProtectedRequestSlots != 12 || cfg.Settings.MaxInboundConnections != 128 {
		t.Fatal("checked-in resource defaults drifted")
	}
	if n, e := cfg.RetainedBufferBytes(); e != nil || n != 534749184 {
		t.Fatalf("checked-in envelope %d %v", n, e)
	}
}

func TestLoadNormalizesBareAliasTargets(t *testing.T) {
	path := writeConfig(t, `
subscriptions:
  - name: pro
    type: chatgpt_codex
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases:
  gpt-pro:
    targets: ["pro:gpt-5.5"]
denylist: []
settings:
  keepalive_interval: 10m
  affinity_idle_ttl: 30m
`)

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []config.AliasTarget{{Target: "pro:gpt-5.5", Weight: 1}}
	if got := cfg.Aliases["gpt-pro"].Targets; !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %#v, want %#v", got, want)
	}
}

func TestLoadRequiresWeightForMappingAliasTarget(t *testing.T) {
	path := writeConfig(t, `
subscriptions:
  - name: pro
    type: chatgpt_codex
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases:
  gpt-pro:
    targets:
      - target: "pro:gpt-5.5"
denylist: []
settings: {}
`)

	_, err := config.Load(path)
	if err == nil || !strings.Contains(err.Error(), "weight") {
		t.Fatalf("Load error = %v, want missing mapping weight error", err)
	}
}

func TestLoadRejectsUnknownAndDiscardedKeys(t *testing.T) {
	cases := map[string]string{
		"root subscription_aliases": `subscriptions: []
aliases: {}
denylist: []
settings: {}
subscription_aliases: {}`,
		"alias teams": `subscriptions: []
aliases:
  gpt:
    targets: ["pro:gpt-5.5"]
    teams: [t1]
denylist: []
settings: {}`,
		"subscription extra": `subscriptions:
  - name: pro
    type: chatgpt_codex
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
    codex_home: /tmp/nope
aliases: {}
denylist: []
settings: {}`,
		"settings gemini": `subscriptions: []
aliases: {}
denylist: []
settings:
  gemini: {}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, body+"\n")
			_, err := config.Load(path)
			if err == nil {
				t.Fatal("Load succeeded, want an unknown-key error")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "field") {
				t.Fatalf("Load error = %q, want strict field error", err)
			}
		})
	}
}

func TestLoadRejectsGeminiSurface(t *testing.T) {
	path := writeConfig(t, `
subscriptions:
  - name: pro
    type: chatgpt_codex
    models: auto
    concurrency_limit: 0
    rpm_limit: 0
aliases:
  gpt:
    targets: ["pro:gpt-5.5"]
    surfaces: [gemini]
denylist: []
settings: {}
`)
	_, err := config.Load(path)
	if err == nil || !strings.Contains(err.Error(), "anthropic") {
		t.Fatalf("Load error = %v, want rejected non-Anthropic surface", err)
	}
}

func TestLoadRejectsInvalidRateLimitsAndBudgetAction(t *testing.T) {
	cases := map[string]struct {
		settings string
		want     string
	}{
		"negative global concurrency": {
			settings: "rate_limits: { global_concurrency: -1, global_rpm: 0 }",
			want:     "rate_limits.global_concurrency",
		},
		"negative global rpm": {
			settings: "rate_limits: { global_concurrency: 0, global_rpm: -1 }",
			want:     "rate_limits.global_rpm",
		},
		"misspelled global concurrent": {
			settings: "rate_limits: { global_concurrent: -1 }",
			want:     "global_concurrent",
		},
		"discarded global tpm": {
			settings: "rate_limits: { global_tpm: -1 }",
			want:     "global_tpm",
		},
		"unsupported budget action": {
			settings: "budget: { action: throttle }",
			want:     "budget.action",
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, `
subscriptions: []
aliases: {}
denylist: []
settings:
  `+test.settings+"\n")
			_, err := config.Load(path)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Load error = %v, want error containing %q", err, test.want)
			}
		})
	}
}

func TestLoadAcceptsSupportedBudgetActions(t *testing.T) {
	for _, action := range []string{"block", "warn"} {
		t.Run(action, func(t *testing.T) {
			path := writeConfig(t, `
subscriptions: []
aliases: {}
denylist: []
settings:
  budget: { action: `+action+` }
`)
			if _, err := config.Load(path); err != nil {
				t.Fatalf("Load budget action %q: %v", action, err)
			}
		})
	}
}

func TestLoadRequiresPositiveRetentionDurations(t *testing.T) {
	for _, field := range []string{"usage_retention", "log_retention", "error_diagnostics_retention"} {
		for _, value := range []string{"0", "0s", "-1h"} {
			t.Run(field+"="+value, func(t *testing.T) {
				path := writeConfig(t, `
subscriptions: []
aliases: {}
denylist: []
settings:
  `+field+`: "`+value+`"
`)
				_, err := config.Load(path)
				if err == nil || !strings.Contains(err.Error(), "settings."+field+" must be positive") {
					t.Fatalf("Load error = %v, want positive %s error", err, field)
				}
			})
		}
	}
}

func TestLoadRequiresPositiveErrorDiagnosticsFileLimit(t *testing.T) {
	path := writeConfig(t, `
subscriptions: []
aliases: {}
denylist: []
settings:
  error_diagnostics_max_bytes: 0
`)
	_, err := config.Load(path)
	if err == nil || !strings.Contains(err.Error(), "settings.error_diagnostics_max_bytes must be positive") {
		t.Fatalf("Load error = %v, want diagnostics max bytes error", err)
	}
}

func TestLoadRejectsInvalidBreakerAndAffinitySettings(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		want     string
	}{
		{name: "zero strike threshold", settings: "breaker_strike_threshold: 0", want: "breaker_strike_threshold"},
		{name: "zero open duration", settings: "circuit_open_ms: 0", want: "circuit_open_ms"},
		{name: "open duration overflow", settings: "circuit_open_ms: 9223372036854775807", want: "circuit_open_ms"},
		{name: "zero half open probes", settings: "circuit_half_open_probes: 0", want: "circuit_half_open_probes"},
		{name: "zero close successes", settings: "circuit_close_successes: 0", want: "circuit_close_successes"},
		{name: "backoff below one", settings: "circuit_backoff_factor: 0.5", want: "circuit_backoff_factor"},
		{name: "non finite backoff", settings: "circuit_backoff_factor: .nan", want: "circuit_backoff_factor"},
		{name: "zero maximum open", settings: "circuit_max_open_ms: 0", want: "circuit_max_open_ms"},
		{name: "maximum below initial", settings: "circuit_open_ms: 5000\n  circuit_max_open_ms: 4999", want: "circuit_max_open_ms"},
		{name: "negative jitter", settings: "circuit_jitter_fraction: -0.1", want: "circuit_jitter_fraction"},
		{name: "jitter above one", settings: "circuit_jitter_fraction: 1.1", want: "circuit_jitter_fraction"},
		{name: "non finite jitter", settings: "circuit_jitter_fraction: .nan", want: "circuit_jitter_fraction"},
		{name: "zero affinity", settings: `affinity_idle_ttl: "0"`, want: "affinity_idle_ttl"},
		{name: "negative affinity", settings: `affinity_idle_ttl: "-1m"`, want: "affinity_idle_ttl"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeConfig(t, `
subscriptions: []
aliases: {}
denylist: []
settings:
  `+test.settings+"\n")
			_, err := config.Load(path)
			if err == nil || !strings.Contains(err.Error(), "settings."+test.want) {
				t.Fatalf("Load error = %v, want error containing %q", err, "settings."+test.want)
			}
		})
	}
}

func TestParseDuration(t *testing.T) {
	for input, want := range map[string]time.Duration{
		"10m": 10 * time.Minute,
		"0s":  0,
		"0":   0,
		"-1s": 0,
	} {
		got, err := config.ParseDuration(input)
		if err != nil {
			t.Fatalf("ParseDuration(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("ParseDuration(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestApplyEnvironmentOverridesMaxRequestBodyStrictly(t *testing.T) {
	cfg := defaultFixture(t)
	lookup := func(name string) (string, bool) {
		if name == "MAX_REQUEST_BODY" {
			return "2048", true
		}
		return "", false
	}
	got, err := config.ApplyEnvironment(cfg, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings.MaxRequestBody != 2048 {
		t.Fatalf("max request body = %d, want 2048", got.Settings.MaxRequestBody)
	}

	_, err = config.ApplyEnvironment(cfg, func(string) (string, bool) { return "unlimited", true })
	if err == nil {
		t.Fatal("invalid MAX_REQUEST_BODY succeeded")
	}
}

func TestConfigurationFileBoundedStrictSingleDocument(t *testing.T) {
	prefix := "{}\n#"
	doc := prefix + strings.Repeat("x", int(config.MaxConfigurationBytes)-len(prefix))
	if _, err := config.Load(writeConfig(t, doc)); err != nil {
		t.Fatalf("exact limit: %v", err)
	}
	if _, err := config.Load(writeConfig(t, doc+"x")); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatalf("over limit: %v", err)
	}
	for _, doc := range []string{"{}\n---\n{}\n", "{}\n---\n", "{}\nunknown: 1\n"} {
		if _, err := config.Load(writeConfig(t, doc)); err == nil {
			t.Fatalf("accepted %q", doc)
		}
	}
}

func TestEnvironmentRevalidatesWholeConfiguration(t *testing.T) {
	for _, value := range []string{"0", "-1", "67108865", "11534336", "bad"} {
		c := defaultFixture(t)
		if _, err := config.ApplyEnvironment(c, func(string) (string, bool) { return value, true }); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, present := range []bool{false, true} {
		c := defaultFixture(t)
		c.Handoff.MaxConcurrency = 0
		if _, err := config.ApplyEnvironment(c, func(string) (string, bool) { return "", present }); err == nil {
			t.Fatal("empty override bypassed whole config validation")
		}
	}
	c := defaultFixture(t)
	got, err := config.ApplyEnvironment(c, func(string) (string, bool) { return "", false })
	if err != nil || !reflect.DeepEqual(got, c) {
		t.Fatal("absent override changed valid config")
	}
}

func TestMultiProviderProgrammaticZerosAreInvalid(t *testing.T) {
	for _, mutate := range []func(*config.Config){func(c *config.Config) { *c = config.Config{} }, func(c *config.Config) { c.Anthropic = config.Anthropic{} }, func(c *config.Config) { c.Handoff = config.Handoff{} }, func(c *config.Config) { c.Settings.ProtectedRequestSlots = 0 }} {
		c := defaultFixture(t)
		mutate(&c)
		if c.Validate() == nil {
			t.Fatal("programmatic zeros accepted")
		}
	}
	c := defaultFixture(t)
	c.Subscriptions = []config.Subscription{{Name: "pro", Type: "chatgpt_codex", ConcurrencyLimit: 0, RPMLimit: 0}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCodexClientVersionDefaultsAndIsValidated(t *testing.T) {
	cfg, err := config.Load(writeConfig(t, checkedInBaseline(t)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Settings.CodexClientVersion != "0.152.1" {
		t.Fatalf("default = %q", cfg.Settings.CodexClientVersion)
	}
	withVersion := func(value string) string {
		return strings.Replace(checkedInBaseline(t), "settings:\n", "settings:\n  codex_client_version: "+value+"\n", 1)
	}
	if cfg, err := config.Load(writeConfig(t, withVersion(`"0.164.0"`))); err != nil || cfg.Settings.CodexClientVersion != "0.164.0" {
		t.Fatalf("0.164.0 rejected: %v %q", err, cfg.Settings.CodexClientVersion)
	}
	for _, bad := range []string{`"0.164"`, `"v0.164.0"`, `"0.164.0-rc1"`, `""`, `"1234.0.0"`, `"0.164.0 "`} {
		if _, err := config.Load(writeConfig(t, withVersion(bad))); err == nil || !strings.Contains(err.Error(), "settings.codex_client_version") {
			t.Fatalf("%s: err=%v, want a codex_client_version error", bad, err)
		}
	}
}

// checkedInBaseline is the repository's config.yaml text, the smallest valid
// complete configuration the tests can modify.
func checkedInBaseline(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
