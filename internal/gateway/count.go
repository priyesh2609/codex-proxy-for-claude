package gateway

import (
	"net/http"

	"codex-proxy-for-claude/internal/provider"
)

// serveCount dispatches one token count with the same admission rules and
// provider resolution as inference. It makes exactly one ProjectForCount
// call (an empty session is the coordinator's stateless branch), hands the
// projected body to the provider counter, and never creates an inference
// observer or panic terminator.
//
// Release order on success, error, cancellation, and panic alike: provider
// capacity (inside Count), CountProjection.Release, Snapshot.Release, then
// the outer body after the handler returns.
func (h *Handler) serveCount(w http.ResponseWriter, r *http.Request) {
	d, ok := h.admit(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	snapshot := h.cfg.Registry.Snapshot()
	defer snapshot.Release()
	target, selection := route(snapshot, d.model)
	counter := h.cfg.NativeCounter
	if target.Provider == provider.KindOpenAI {
		counter = h.cfg.CodexCounter
	}
	projection, err := h.cfg.Coordinator.ProjectForCount(ctx, h.prepareInput(r, d, target))
	if err != nil || projection == nil {
		if err == nil {
			err = provider.Error("gateway_projection_nil")
		}
		writeCoordinatorError(ctx, w, err)
		return
	}
	defer projection.Release()
	if result := counter.Count(ctx, w, r, projection.Body(), target, selection); !result.Valid() {
		// The counter owned the writer; an invalid result is diagnosed only.
		h.diagnose(ctx, "gateway_invalid_count_result")
	}
}
