package config_test

import (
	"codex-proxy-for-claude/internal/config"
	"math"
	"testing"
)

func TestRetainedBufferBytesDefaultAndExactCeiling(t *testing.T) {
	c := defaultFixture(t)
	n, e := c.RetainedBufferBytes()
	if e != nil || n != 534749184 {
		t.Fatalf("default %d %v", n, e)
	}
	c.Handoff.MaxTotalBytes += 2121728
	n, e = c.RetainedBufferBytes()
	if e != nil || n != 536870912 {
		t.Fatalf("exact %d %v", n, e)
	}
	if e = c.Validate(); e != nil {
		t.Fatal(e)
	}
	c.Handoff.MaxTotalBytes++
	n, e = c.RetainedBufferBytes()
	if e != nil || n != 536870913 {
		t.Fatalf("over %d %v", n, e)
	}
	if c.Validate() == nil {
		t.Fatal("accepted one byte over")
	}
}
func TestRetainedBufferBytesOverflowAndNoConfiguredAllocation(t *testing.T) {
	for _, f := range resourceFields {
		if f.block == "handoff" && (f.key == "max_entries" || f.key == "max_output_tokens" || f.key == "max_waiters_per_session") {
			continue
		}
		if f.block == "anthropic" && (f.key == "local_catalogue_max_aliases" || f.key == "sse_observer_total_bytes") {
			continue
		}
		if f.block == "settings" && f.key == "count_request_slots" {
			continue // a subset of protected_request_slots: no envelope term (F-203)
		}
		t.Run(f.block+f.key, func(t *testing.T) {
			c := defaultFixture(t)
			fieldValue(&c, f.block, f.key).SetInt(math.MaxInt64)
			allocs := testing.AllocsPerRun(10, func() {
				if _, e := c.RetainedBufferBytes(); e == nil {
					t.Fatal("overflow accepted")
				}
			})
			if allocs > 20 {
				t.Fatalf("unexpected allocations %f", allocs)
			}
		})
	}
	c := config.Config{}
	c.Settings.MaxRequestBody = -1
	if _, e := c.RetainedBufferBytes(); e == nil {
		t.Fatal("negative arithmetic accepted")
	}
}
func TestRetainedBufferBytesMaximumObserver(t *testing.T) {
	c := defaultFixture(t)
	c.Anthropic.NonstreamObservationBytes = 1 << 20
	n, e := c.RetainedBufferBytes()
	if e != nil || n != 526360576 {
		t.Fatalf("SSE maximum %d %v", n, e)
	}
	c.Anthropic.NonstreamObservationBytes = 4 << 20
	n, e = c.RetainedBufferBytes()
	if e != nil || n != 534749184 {
		t.Fatalf("nonstream maximum %d %v", n, e)
	}
}
