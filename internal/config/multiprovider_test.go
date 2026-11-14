package config_test

import (
	"codex-proxy-for-claude/internal/config"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type resourceField struct {
	block, key string
	def, max   int64
}

var resourceFields = []resourceField{
	{"settings", "max_request_body", 10485760, 64 << 20}, {"settings", "protected_request_slots", 12, 64}, {"settings", "count_request_slots", 8, 63}, {"settings", "max_inbound_connections", 128, 512},
	{"anthropic", "max_concurrency", 8, 32}, {"anthropic", "discovery_max_concurrency", 2, 8}, {"anthropic", "discovery_max_body_bytes", 2097152, 64 << 20}, {"anthropic", "discovery_max_models", 2048, 8192}, {"anthropic", "discovery_max_response_bytes", 8388608, 64 << 20}, {"anthropic", "local_catalogue_max_aliases", 4096, 4096}, {"anthropic", "local_catalogue_max_bytes", 5242880, 64 << 20}, {"anthropic", "nonstream_observation_bytes", 4194304, 64 << 20}, {"anthropic", "sse_observer_line_bytes", 1048576, 8 << 20}, {"anthropic", "sse_observer_event_bytes", 2097152, 16 << 20}, {"anthropic", "sse_observer_total_bytes", 8388608, 64 << 20},
	{"handoff", "max_output_tokens", 8192, 65536}, {"handoff", "max_concurrency", 2, 8}, {"handoff", "max_waiters_per_session", 4, 64}, {"handoff", "max_entries", 1024, 4096}, {"handoff", "max_total_bytes", 33554432, 128 << 20}, {"handoff", "max_summary_content_bytes", 65536, 64 << 10}, {"handoff", "max_summary_response_bytes", 262144, 1 << 20}, {"handoff", "max_mutation_overhead_bytes", 262144, 1 << 20},
}
var durationFields = []struct{ block, key, def, max string }{
	{"anthropic", "discovery_timeout", "2s", "5m"}, {"anthropic", "connect_timeout", "10s", "5m"}, {"anthropic", "tls_handshake_timeout", "10s", "5m"}, {"anthropic", "response_header_timeout", "30s", "5m"}, {"anthropic", "response_body_idle_timeout", "90s", "5m"}, {"anthropic", "downstream_write_timeout", "30s", "5m"}, {"handoff", "timeout", "60s", "5m"}, {"handoff", "idle_ttl", "24h", "168h"},
}

func defaultFixture(t *testing.T) config.Config {
	t.Helper()
	c, e := config.Load(writeConfig(t, "{}\n"))
	if e != nil {
		t.Fatal(e)
	}
	return c
}
func fieldValue(c *config.Config, block, key string) reflect.Value {
	v := reflect.ValueOf(c).Elem()
	for i := 0; i < v.NumField(); i++ {
		if v.Type().Field(i).Tag.Get("yaml") == block {
			v = v.Field(i)
			for j := 0; j < v.NumField(); j++ {
				if v.Type().Field(j).Tag.Get("yaml") == key {
					return v.Field(j)
				}
			}
		}
	}
	panic("bad test field")
}
func TestMultiProviderDefaults(t *testing.T) {
	c := defaultFixture(t)
	for _, f := range resourceFields {
		if v := fieldValue(&c, f.block, f.key).Int(); v != f.def {
			t.Errorf("%s.%s=%d want %d", f.block, f.key, v, f.def)
		}
	}
	for _, f := range durationFields {
		if v := fieldValue(&c, f.block, f.key).String(); v != f.def {
			t.Errorf("%s.%s=%s", f.block, f.key, v)
		}
	}
	if c.Anthropic.BaseURL != "https://api.anthropic.com" || !c.Handoff.Enabled {
		t.Fatal("origin/enabled defaults")
	}
}
func TestMultiProviderNumericBoundaries(t *testing.T) {
	for _, f := range resourceFields {
		t.Run(f.block+"."+f.key, func(t *testing.T) {
			for _, n := range []int64{0, -1, f.max + 1} {
				_, err := config.Load(writeConfig(t, fmt.Sprintf("%s:\n  %s: %d\n", f.block, f.key, n)))
				if err == nil || !strings.Contains(err.Error(), f.block+"."+f.key) {
					t.Fatalf("%d: %v", n, err)
				}
			}
			c := defaultFixture(t)
			fieldValue(&c, f.block, f.key).SetInt(f.max)
			err := c.Validate()
			if err != nil && !strings.Contains(err.Error(), "cross-field") && !strings.Contains(err.Error(), "retained") {
				t.Fatalf("inclusive maximum rejected by local range: %v", err)
			}
		})
	}
}
func TestMultiProviderDurationBoundaries(t *testing.T) {
	for _, f := range durationFields {
		t.Run(f.key, func(t *testing.T) {
			for _, v := range []string{"0", "0s", "-1s", "168h1ns", "invalid"} {
				_, err := config.Load(writeConfig(t, fmt.Sprintf("%s:\n  %s: %q\n", f.block, f.key, v)))
				if err == nil || !strings.Contains(err.Error(), f.block+"."+f.key) {
					t.Fatalf("%s: %v", v, err)
				}
			}
			c := defaultFixture(t)
			fieldValue(&c, f.block, f.key).SetString(f.max)
			if err := c.Validate(); err != nil {
				t.Fatal(err)
			}
			if f.max == "5m" {
				fieldValue(&c, f.block, f.key).SetString("5m1ns")
				if c.Validate() == nil {
					t.Fatal("accepted 5m1ns")
				}
			}
		})
	}
}
func TestMultiProviderFixedOriginAndUnknownKeys(t *testing.T) {
	for _, s := range []string{"", "http://api.anthropic.com", "https://user@api.anthropic.com", "https://api.anthropic.com:443", "https://api.anthropic.com:8443", "https://api.anthropic.com/", "https://api.anthropic.com/a", "https://api.anthropic.com?q=1", "https://api.anthropic.com#x", "https://API.anthropic.com", "HTTPS://api.anthropic.com"} {
		_, e := config.Load(writeConfig(t, fmt.Sprintf("anthropic:\n  base_url: %q\n", s)))
		if e == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, block := range []string{"anthropic", "handoff"} {
		if _, e := config.Load(writeConfig(t, block+":\n  unknown: 1\n")); e == nil {
			t.Fatal(block)
		}
	}
	c := defaultFixture(t)
	c.Handoff.Enabled = false
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
}
func TestMultiProviderCrossFields(t *testing.T) {
	for name, mutate := range map[string]func(*config.Config){
		"content total": func(c *config.Config) { c.Handoff.MaxTotalBytes = 65535 }, "content response": func(c *config.Config) { c.Handoff.MaxSummaryResponseBytes = 65536 }, "handoff slots": func(c *config.Config) { c.Settings.ProtectedRequestSlots = 1 }, "waiter slots": func(c *config.Config) { c.Handoff.MaxWaitersPerSession = 13 }, "line event": func(c *config.Config) { c.Anthropic.SSEObserverLineBytes = 2097153 }, "event total": func(c *config.Config) { c.Anthropic.SSEObserverTotalBytes = 2097151 }, "discovery reserve": func(c *config.Config) { c.Anthropic.DiscoveryMaxResponseBytes = 7405567 }, "mutation escape": func(c *config.Config) { c.Handoff.MaxMutationOverheadBytes = 147455 }, "inbound reserve": func(c *config.Config) { c.Settings.MaxInboundConnections = 17 },
		// F-203: counts may hold at most P-1 protected slots, so inference always keeps one.
		"count slots": func(c *config.Config) { c.Settings.CountRequestSlots = c.Settings.ProtectedRequestSlots },
	} {
		t.Run(name, func(t *testing.T) {
			c := defaultFixture(t)
			mutate(&c)
			if e := c.Validate(); e == nil || !strings.Contains(e.Error(), "cross-field") {
				t.Fatalf("%v", e)
			}
		})
	}
	c := defaultFixture(t)
	c.Handoff.MaxTotalBytes = 65536
	c.Handoff.MaxSummaryResponseBytes = 65537
	c.Handoff.MaxConcurrency = 2
	c.Handoff.MaxWaitersPerSession = 2
	c.Settings.ProtectedRequestSlots = 2
	c.Settings.CountRequestSlots = 1
	c.Settings.MaxInboundConnections = 8
	c.Handoff.MaxMutationOverheadBytes = 147456
	c.Anthropic.DiscoveryMaxResponseBytes = 7405568
	c.Anthropic.SSEObserverEventBytes = c.Anthropic.SSEObserverLineBytes
	c.Anthropic.SSEObserverTotalBytes = c.Anthropic.SSEObserverLineBytes
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
func TestMultiProviderIdentifierAndListBounds(t *testing.T) {
	for _, id := range []string{"", strings.Repeat("x", 513), "bad\nname", "bad\x7fname", string([]byte{255})} {
		c := defaultFixture(t)
		c.Aliases = map[string]config.Alias{id: {}}
		if c.Validate() == nil {
			t.Errorf("alias accepted %q", id)
		}
		c = defaultFixture(t)
		c.Subscriptions = []config.Subscription{{Name: "pro", Type: "chatgpt_codex", Models: config.Models{IDs: []string{id}}}}
		if c.Validate() == nil {
			t.Errorf("model accepted %q", id)
		}
		c = defaultFixture(t)
		c.Aliases = map[string]config.Alias{"a": {Targets: []config.AliasTarget{{Target: "pro:" + id, Weight: 1}}}}
		if c.Validate() == nil {
			t.Errorf("target accepted %q", id)
		}
	}
	c := defaultFixture(t)
	c.Aliases = map[string]config.Alias{strings.Repeat("x", 512): {Targets: []config.AliasTarget{{Target: "pro:" + strings.Repeat("m", 512), Weight: 1}}}}
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	c = defaultFixture(t)
	c.Denylist = make([]string, 8193)
	if c.Validate() == nil {
		t.Fatal("denylist oversized")
	}
	c = defaultFixture(t)
	a := config.Alias{Targets: make([]config.AliasTarget, 65)}
	for i := range a.Targets {
		a.Targets[i] = config.AliasTarget{Target: "pro:m", Weight: 1}
	}
	c.Aliases = map[string]config.Alias{"x": a}
	if c.Validate() == nil {
		t.Fatal("targets oversized")
	}
	c = defaultFixture(t)
	for i := 0; i < 4097; i++ {
		c.Aliases[fmt.Sprint(i)] = config.Alias{}
	}
	if c.Validate() == nil {
		t.Fatal("aliases oversized")
	}
	delete(c.Aliases, "4096")
	c.Denylist = make([]string, 8192)
	for i := range c.Denylist {
		c.Denylist[i] = "model"
	}
	a.Targets = a.Targets[:64]
	c.Aliases["0"] = a
	if err := c.Validate(); err != nil {
		t.Fatalf("inclusive list maxima: %v", err)
	}
	c.Anthropic.LocalCatalogueMaxAliases = 4095
	if c.Validate() == nil {
		t.Fatal("configured alias count bypasses configured ceiling")
	}
}

func TestMultiProviderProviderConcurrencyCannotBypassLocalBounds(t *testing.T) {
	c := defaultFixture(t)
	c.Settings.MaxRequestBody = 1
	c.Anthropic.MaxConcurrency = 32
	c.Anthropic.DiscoveryMaxConcurrency = 8
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	// The 32 and 8 local maxima make the combined 64 cross bound unreachable
	// for a locally valid config. Values above 64 must still fail closed.
	c.Anthropic.MaxConcurrency = 57
	if c.Validate() == nil {
		t.Fatal("accepted combined concurrency above 64")
	}
}

// TestCountSlotsLeaveTheRetainedEnvelopeUnchanged pins the F-203 memory
// argument: count slots are a subset of the protected slots and a waiting
// count has read no body, so K adds no retained bytes. At defaults the
// envelope stays 509.9765625 MiB for K = 1, 8, and 11.
func TestCountSlotsLeaveTheRetainedEnvelopeUnchanged(t *testing.T) {
	c := defaultFixture(t)
	want, err := c.RetainedBufferBytes()
	if err != nil || want != 534749184 {
		t.Fatalf("default envelope = %d, %v (want 509.9765625 MiB = 534749184)", want, err)
	}
	for _, k := range []int{1, 8, 11} {
		c.Settings.CountRequestSlots = k
		if got, err := c.RetainedBufferBytes(); err != nil || got != want {
			t.Fatalf("K=%d envelope %d, %v", k, got, err)
		}
		if err := c.Validate(); err != nil {
			t.Fatalf("K=%d: %v", k, err)
		}
	}
}
