package surface

import (
	"context"
	"net/http"

	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// CodexCounter is the Codex exact-payload token estimator behind
// gateway.ProviderCounter. It never routes through Adapter.Serve, receives no
// observer, acquires no provider capacity (it reports CapacityNotRequired, as
// the local estimator always has), and retains no request, header, body, or
// selection view.
type CodexCounter struct{ h *Handler }

func NewCodexCounter(h *Handler) *CodexCounter { return &CodexCounter{h: h} }

// Count owns the ResponseWriter for the whole call and writes every
// response, including local errors.
func (c *CodexCounter) Count(ctx context.Context, w http.ResponseWriter, r *http.Request,
	body provider.BodyView, target transition.Target, selection *modelregistry.Selection) provider.RelayResult {
	if c == nil || c.h == nil || r == nil || body == nil || selection == nil ||
		target.Provider != provider.KindOpenAI || !target.Valid() || !selection.Valid() ||
		selection.Fingerprint != target.SelectionFingerprint || selection.RequestedID != target.RequestedModel {
		writeError(w, http.StatusInternalServerError, "api_error", "internal error")
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusInternalServerError}
	}
	if ctx.Err() != nil {
		return provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityNotRequired}
	}
	key, ok := httpserver.ClientKeyFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusInternalServerError, "api_error", "internal error")
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusInternalServerError}
	}
	if ctx != r.Context() {
		r = r.WithContext(ctx)
	}
	if _, ok := canonicalizeClaudeSessionID(r.Header); !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid request")
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusBadRequest}
	}
	status := c.h.countCore(w, r, key, nil, body, selection)
	if status == http.StatusOK {
		return provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityNotRequired, Status: status}
	}
	return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: status}
}
