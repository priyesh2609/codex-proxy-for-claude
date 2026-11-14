// Package gateway owns the provider-neutral multi-provider dispatch contracts.
//
// Every operation contract here is expressed only in provider, modelregistry,
// transition, and standard-library types, so the concrete adapters satisfy it
// without importing this package. Diagnostics for every operation flow
// through the injected request-scoped recorder, not through results.
package gateway

import (
	"context"
	"net/http"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// Adapter serves one inference request for a target provider. The body,
// request, selection, and observer are call-scoped and never retained;
// selection is nil only for Anthropic. The adapter receives a tracking wrapper
// around the prepared observer, calls CommitResponse or Reject exactly as the
// provider.Observer contract requires, never calls Finished, and returns the
// matching Outcome.
type Adapter interface {
	Serve(context.Context, http.ResponseWriter, *http.Request,
		provider.BodyView, transition.Target, *modelregistry.Selection,
		provider.Observer) provider.Outcome // selection nil only for Anthropic
}

// NativeDiscovery performs one bounded live native model-list request using
// the caller's validated headers through the closed internal header builder.
//
// Capacity: it acquires only its dedicated discovery slot; exhaustion yields
// DiscoveryFallback. Buffers: it owns only its bounded discovery body. On
// DiscoveryNative the slot and body stay held until the gateway calls
// Catalog.Release, exactly once, after the merged response buffer is built;
// on every other status both are released before Discover returns.
// Commitment: Discover never writes a response; the gateway always writes the
// locally generated list. Cancellation of ctx yields DiscoveryCanceled.
type NativeDiscovery interface {
	Discover(context.Context, *http.Request) provider.DiscoveryResult
}

// NativeModelDetail relays one native model-detail response unchanged, with no
// model reinterpretation. It acquires and releases exactly one native
// provider slot inside the call, owns the ResponseWriter for the whole call,
// and writes every response including local errors.
type NativeModelDetail interface {
	ServeDetail(ctx context.Context, w http.ResponseWriter, r *http.Request, model string) provider.RelayResult
}

// ProviderCounter counts tokens for the already-projected body. Native count
// acquires exactly one native provider slot; Codex count keeps its existing
// capacity behavior, which is the local estimator and acquires no slot, so it
// reports CapacityNotRequired. Capacity is acquired and released inside the
// call.
// It receives no transition observer, cannot initialise or mutate session
// state, call Finished, or generate a summary, and retains no request,
// header, body, or selection view. Selection is nil only for Anthropic.
//
// Release order is owned by the gateway: provider-capacity release (inside
// Count), then CountProjection.Release, then Snapshot.Release, then outer-body
// invalidation, on success, error, cancellation, and panic alike.
type ProviderCounter interface {
	Count(ctx context.Context, w http.ResponseWriter, r *http.Request,
		body provider.BodyView, target transition.Target, selection *modelregistry.Selection) provider.RelayResult
}
