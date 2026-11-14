package provider_test

import (
	"errors"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/provider"
)

type validator interface{ Valid() bool }

func TestEnumExactValues(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]validator
	}{
		{"Kind", map[string]validator{"openai": provider.KindOpenAI, "anthropic": provider.KindAnthropic}},
		{"AccountRoute", map[string]validator{"pro": provider.RoutePro, "enterprise": provider.RouteEnterprise, "active-oauth": provider.RouteActiveOAuth}},
		{"FailureClass", map[string]validator{
			"upstream_status": provider.FailureUpstreamStatus, "transport": provider.FailureTransport,
			"translation": provider.FailureTranslation, "canceled": provider.FailureCanceled,
			"acceptance_conflict": provider.FailureAcceptanceConflict, "commit_invariant": provider.FailureCommitInvariant,
			"internal_panic": provider.FailureInternalPanic,
		}},
		{"PostCommitOutcome", map[string]validator{
			"complete": provider.PostComplete, "stream_failure": provider.PostStreamFailure,
			"client_canceled": provider.PostClientCanceled, "downstream_stall": provider.PostDownstreamStall,
			"internal_panic": provider.PostInternalPanic,
		}},
		{"AcceptanceResult", map[string]validator{
			"committed": provider.AcceptCommitted, "canceled": provider.AcceptCanceled,
			"conflict": provider.AcceptConflict, "write_failed": provider.AcceptWriteFailed,
		}},
		{"RejectionResult", map[string]validator{"recorded": provider.RejectRecorded, "canceled": provider.RejectCanceled, "conflict": provider.RejectConflict}},
		{"PanicTermination", map[string]validator{
			"rejected_before_accept": provider.PanicRejectedBeforeAccept, "finished_after_accept": provider.PanicFinishedAfterAccept,
			"already_terminal": provider.PanicAlreadyTerminal,
		}},
		{"CapacityResult", map[string]validator{
			"acquired": provider.CapacityAcquired, "exhausted": provider.CapacityExhausted,
			"canceled": provider.CapacityCanceled, "not_required": provider.CapacityNotRequired,
		}},
		{"DiscoveryStatus", map[string]validator{"native": provider.DiscoveryNative, "fallback": provider.DiscoveryFallback, "canceled": provider.DiscoveryCanceled}},
		{"RelayOutcome", map[string]validator{
			"complete": provider.RelayComplete, "local_error": provider.RelayLocalError, "stream_failure": provider.RelayStreamFailure,
			"client_canceled": provider.RelayClientCanceled, "downstream_stall": provider.RelayDownstreamStall,
		}},
	}
	for _, tc := range cases {
		for want, value := range tc.values {
			if got := stringOf(value); got != want {
				t.Errorf("%s value = %q, want %q", tc.name, got, want)
			}
			if !value.Valid() {
				t.Errorf("%s(%q).Valid() = false", tc.name, want)
			}
		}
	}
}

func TestEnumZeroAndUnknownInvalid(t *testing.T) {
	for name, value := range map[string]validator{
		"Kind zero": provider.Kind(""), "Kind unknown": provider.Kind("OpenAI"),
		"AccountRoute zero": provider.AccountRoute(""), "AccountRoute unknown": provider.AccountRoute("max"),
		"FailureClass zero": provider.FailureClass(""), "FailureClass unknown": provider.FailureClass("timeout"),
		"PostCommitOutcome zero": provider.PostCommitOutcome(""), "PostCommitOutcome unknown": provider.PostCommitOutcome("done"),
		"AcceptanceResult zero": provider.AcceptanceResult(""), "AcceptanceResult unknown": provider.AcceptanceResult("ok"),
		"RejectionResult zero": provider.RejectionResult(""), "RejectionResult unknown": provider.RejectionResult("rejected"),
		"PanicTermination zero": provider.PanicTermination(""), "PanicTermination unknown": provider.PanicTermination("panic"),
		"CapacityResult zero": provider.CapacityResult(""), "CapacityResult unknown": provider.CapacityResult("busy"),
		"DiscoveryStatus zero": provider.DiscoveryStatus(""), "DiscoveryStatus unknown": provider.DiscoveryStatus("merged"),
		"RelayOutcome zero": provider.RelayOutcome(""), "RelayOutcome unknown": provider.RelayOutcome("ok"),
		"Binding zero": provider.Binding{}, "UsageObservation zero": provider.UsageObservation{},
		"Outcome zero": provider.Outcome{}, "DownstreamCommit zero": provider.DownstreamCommit{},
		"DiscoveryResult zero": provider.DiscoveryResult{}, "RelayResult zero": provider.RelayResult{},
	} {
		if value.Valid() {
			t.Errorf("%s is valid", name)
		}
	}
}

func TestContractsNotImplementedIsValueFree(t *testing.T) {
	var err error = provider.ErrNotImplemented
	if err.Error() != "not_implemented" || !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("not_implemented error = %q", err)
	}
}

func TestContractsModelID(t *testing.T) {
	for id, want := range map[string]bool{
		"claude-opus-4-1": true, "gpt-claude-pro-5-5[1m]": true, strings.Repeat("m", 512): true, "é": true,
		"": false, " ": false, "\u00a0\t": false, strings.Repeat("m", 513): false, "a\nb": false, "a\x00": false, "a\x7f": false,
		"a\u0085": false, string([]byte{0xff}): false,
	} {
		if got := provider.ValidModelID(id); got != want {
			t.Errorf("ValidModelID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestContractsBindingMatrix(t *testing.T) {
	base := func(kind provider.Kind, route provider.AccountRoute, subscription credentials.Subscription) provider.Binding {
		return provider.Binding{Provider: kind, RequestedModel: "requested", ActualModel: "actual", AccountRoute: route, Subscription: subscription}
	}
	cases := []struct {
		binding provider.Binding
		want    bool
	}{
		{base(provider.KindOpenAI, provider.RoutePro, credentials.Pro), true},
		{base(provider.KindOpenAI, provider.RouteEnterprise, credentials.Enterprise), true},
		{base(provider.KindAnthropic, provider.RouteActiveOAuth, ""), true},
		{base(provider.KindOpenAI, provider.RoutePro, credentials.Enterprise), false},
		{base(provider.KindOpenAI, provider.RoutePro, ""), false},
		{base(provider.KindOpenAI, provider.RouteActiveOAuth, ""), false},
		{base(provider.KindAnthropic, provider.RouteActiveOAuth, credentials.Pro), false},
		{base(provider.KindAnthropic, provider.RoutePro, credentials.Pro), false},
		{base("", provider.RoutePro, credentials.Pro), false},
		{provider.Binding{Provider: provider.KindAnthropic, ActualModel: "a", AccountRoute: provider.RouteActiveOAuth}, false},
		{provider.Binding{Provider: provider.KindAnthropic, RequestedModel: "r", AccountRoute: provider.RouteActiveOAuth}, false},
	}
	for i, tc := range cases {
		if got := tc.binding.Valid(); got != tc.want {
			t.Errorf("case %d: Binding%+v.Valid() = %v, want %v", i, tc.binding, got, tc.want)
		}
	}
}

func TestContractsUsageObservation(t *testing.T) {
	negative, zero := int64(-1), int64(0)
	valid := provider.UsageObservation{Input: 10, Output: 2, Status: 200, TTFTMillis: &zero, UpstreamRequestID: "req_01.A:b-c"}
	if !valid.Valid() {
		t.Fatal("valid usage rejected")
	}
	for name, mutate := range map[string]func(*provider.UsageObservation){
		"negative input":      func(u *provider.UsageObservation) { u.Input = -1 },
		"negative output":     func(u *provider.UsageObservation) { u.Output = -1 },
		"negative cache read": func(u *provider.UsageObservation) { u.CacheRead = -1 },
		"negative cache write": func(u *provider.UsageObservation) {
			u.CacheWrite = -1
		},
		"negative reasoning": func(u *provider.UsageObservation) { u.Reasoning = -1 },
		"negative ttft":      func(u *provider.UsageObservation) { u.TTFTMillis = &negative },
		"status 99":          func(u *provider.UsageObservation) { u.Status = 99 },
		"status 600":         func(u *provider.UsageObservation) { u.Status = 600 },
		"request id space":   func(u *provider.UsageObservation) { u.UpstreamRequestID = "req 1" },
		"request id long":    func(u *provider.UsageObservation) { u.UpstreamRequestID = strings.Repeat("a", 129) },
	} {
		usage := valid
		mutate(&usage)
		if usage.Valid() {
			t.Errorf("%s accepted", name)
		}
	}
	if !provider.ValidUpstreamRequestID("") || !provider.ValidUpstreamRequestID(strings.Repeat("a", 128)) {
		t.Fatal("empty or 128-byte upstream request ID rejected")
	}
}

func TestContractsOutcomeShape(t *testing.T) {
	cases := []struct {
		outcome provider.Outcome
		want    bool
	}{
		{provider.Outcome{Accepted: true, Status: 200, Stream: true, PostCommit: provider.PostComplete}, true},
		{provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostClientCanceled}, true},
		{provider.Outcome{Accepted: true, Status: 0, PostCommit: provider.PostComplete}, false},
		{provider.Outcome{Accepted: true, Status: 200, Failure: provider.FailureTransport, PostCommit: provider.PostComplete}, false},
		{provider.Outcome{Accepted: true, Status: 200}, false},
		{provider.Outcome{Status: 529, Failure: provider.FailureUpstreamStatus}, true},
		{provider.Outcome{Failure: provider.FailureTransport}, true},
		{provider.Outcome{Status: 0, Failure: provider.FailureCanceled}, true},
		{provider.Outcome{Status: 42, Failure: provider.FailureTransport}, false},
		{provider.Outcome{Failure: provider.FailureTransport, PostCommit: provider.PostComplete}, false},
		// Internal-panic terminal states come only from TerminateInternalPanic.
		{provider.Outcome{Failure: provider.FailureInternalPanic}, false},
		{provider.Outcome{Accepted: true, Status: 200, PostCommit: provider.PostInternalPanic}, false},
	}
	for i, tc := range cases {
		if got := tc.outcome.Valid(); got != tc.want {
			t.Errorf("case %d: Outcome%+v.Valid() = %v, want %v", i, tc.outcome, got, tc.want)
		}
	}
	if !(provider.DownstreamCommit{WriteHeader: func() {}, Committed: func() bool { return false }}).Valid() {
		t.Fatal("complete downstream commit rejected")
	}
	if (provider.DownstreamCommit{WriteHeader: func() {}}).Valid() {
		t.Fatal("downstream commit without Committed accepted")
	}
}

type fakeCatalog struct{}

func (fakeCatalog) Len() int                           { return 0 }
func (fakeCatalog) Range(func(id, record []byte) bool) {}
func (fakeCatalog) Release()                           {}

func TestContractsDiscoveryResult(t *testing.T) {
	cases := []struct {
		result provider.DiscoveryResult
		want   bool
	}{
		{provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityAcquired, Catalog: fakeCatalog{}}, true},
		{provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityAcquired}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityExhausted, Catalog: fakeCatalog{}}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityExhausted}, true},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityAcquired}, true},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityCanceled}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityAcquired, Catalog: fakeCatalog{}}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: provider.CapacityCanceled}, true},
		{provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: provider.CapacityAcquired}, true},
		{provider.DiscoveryResult{Status: provider.DiscoveryCanceled, Capacity: provider.CapacityCanceled, Catalog: fakeCatalog{}}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryFallback, Capacity: provider.CapacityNotRequired}, false},
		{provider.DiscoveryResult{Status: provider.DiscoveryNative, Capacity: provider.CapacityNotRequired, Catalog: fakeCatalog{}}, false},
	}
	for i, tc := range cases {
		if got := tc.result.Valid(); got != tc.want {
			t.Errorf("case %d: DiscoveryResult.Valid() = %v, want %v", i, got, tc.want)
		}
	}
}

func TestContractsRelayResult(t *testing.T) {
	cases := []struct {
		result provider.RelayResult
		want   bool
	}{
		{provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: 404}, true},
		{provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired}, false},
		{provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityExhausted, Status: 200}, false},
		{provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityExhausted, Status: 429}, true},
		{provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: 504}, true},
		{provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: 200}, false},
		{provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityCanceled, Status: 499}, false},
		{provider.RelayResult{Outcome: provider.RelayStreamFailure, Capacity: provider.CapacityAcquired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayDownstreamStall, Capacity: provider.CapacityAcquired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityCanceled}, true},
		{provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityAcquired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityAcquired, Status: 7}, false},
		{provider.RelayResult{Outcome: provider.RelayComplete, Status: 200}, false},
		// Codex local count: no slot is acquired, today or after the refactor.
		{provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityNotRequired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: 400}, true},
		{provider.RelayResult{Outcome: provider.RelayDownstreamStall, Capacity: provider.CapacityNotRequired, Status: 200}, true},
		{provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityNotRequired}, true},
	}
	for i, tc := range cases {
		if got := tc.result.Valid(); got != tc.want {
			t.Errorf("case %d: RelayResult%+v.Valid() = %v, want %v", i, tc.result, got, tc.want)
		}
	}
}

func stringOf(value validator) string {
	switch v := value.(type) {
	case provider.Kind:
		return string(v)
	case provider.AccountRoute:
		return string(v)
	case provider.FailureClass:
		return string(v)
	case provider.PostCommitOutcome:
		return string(v)
	case provider.AcceptanceResult:
		return string(v)
	case provider.RejectionResult:
		return string(v)
	case provider.PanicTermination:
		return string(v)
	case provider.CapacityResult:
		return string(v)
	case provider.DiscoveryStatus:
		return string(v)
	case provider.RelayOutcome:
		return string(v)
	}
	return ""
}
