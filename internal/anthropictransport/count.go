package anthropictransport

import (
	"context"
	"net/http"

	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// Counter relays native count_tokens: the already-projected body bytes and
// the caller's raw query go to Anthropic unchanged. It acquires and releases
// exactly one native provider slot and never receives a transition observer.
type Counter struct {
	client *Client
	native provider.CapacityPool
}

func NewCounter(client *Client, native provider.CapacityPool) *Counter {
	return &Counter{client: client, native: native}
}

// Count owns the ResponseWriter for the whole call and writes every
// response, including local errors. It retains no request, header, or body,
// and never forwards a local cdx_ proxy key to Anthropic.
func (c *Counter) Count(ctx context.Context, w http.ResponseWriter, r *http.Request,
	body provider.BodyView, target transition.Target, selection *modelregistry.Selection) provider.RelayResult {
	if c.client == nil || c.native == nil || r == nil || body == nil ||
		target.Provider != provider.KindAnthropic || !target.Valid() || selection != nil {
		return contractFailure(w, c.client, OpCount)
	}
	r = withoutLocalCredentials(r)
	return c.client.serveNative(ctx, w, r, c.native, relaySpec{
		Operation: OpCount, Method: http.MethodPost, Path: "/v1/messages/count_tokens",
		RawQuery: r.URL.RawQuery, Body: body,
	})
}
