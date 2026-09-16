package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"codex-proxy-for-claude/internal/credentials"
)

const (
	ClientID        = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultEndpoint = "https://auth.openai.com/oauth/token"
	maxResponseBody = 1 << 20
)

var (
	ErrPermanentRefresh = errors.New("OAuth refresh permanently rejected")
	ErrTransientRefresh = errors.New("OAuth refresh temporarily unavailable")
)

type Refresher struct {
	credentials *credentials.Manager
	client      *http.Client
	endpoint    string

	mu       sync.Mutex
	inflight map[credentials.Subscription]*refreshCall
}

type refreshCall struct {
	done chan struct{}
	err  error
}

func New(manager *credentials.Manager, client *http.Client, endpoint string) *Refresher {
	if client == nil {
		client = http.DefaultClient
	}
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	return &Refresher{
		credentials: manager,
		client:      client,
		endpoint:    endpoint,
		inflight:    make(map[credentials.Subscription]*refreshCall),
	}
}

func (r *Refresher) Refresh(ctx context.Context, subscription credentials.Subscription) (*credentials.Credential, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if call := r.inflight[subscription]; call != nil {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return r.credentials.Snapshot(ctx, subscription)
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	r.inflight[subscription] = call
	r.mu.Unlock()

	call.err = r.refreshOnce(ctx, subscription)
	r.mu.Lock()
	delete(r.inflight, subscription)
	close(call.done)
	r.mu.Unlock()
	if call.err != nil {
		return nil, call.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.credentials.Snapshot(ctx, subscription)
}

func (r *Refresher) refreshOnce(ctx context.Context, subscription credentials.Subscription) error {
	current, err := r.credentials.Snapshot(ctx, subscription)
	if err != nil {
		return err
	}
	defer current.Destroy()
	body, err := json.Marshal(struct {
		ClientID     string `json:"client_id"`
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
	}{
		ClientID:     ClientID,
		GrantType:    "refresh_token",
		RefreshToken: string(current.RefreshToken),
	})
	if err != nil {
		return ErrTransientRefresh
	}
	defer zero(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return ErrTransientRefresh
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrTransientRefresh
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBody+1))
	if err != nil || len(responseBody) > maxResponseBody {
		zero(responseBody)
		return ErrTransientRefresh
	}
	defer zero(responseBody)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if permanentResponse(response.StatusCode, responseBody) {
			_ = r.credentials.MarkNeedsReauth(context.WithoutCancel(ctx), subscription)
			return ErrPermanentRefresh
		}
		return ErrTransientRefresh
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	if err := json.Unmarshal(responseBody, &payload); err != nil || payload.AccessToken == "" || payload.RefreshToken == "" || payload.IDToken == "" {
		return ErrTransientRefresh
	}
	updated, err := r.credentials.UpdateTokens(
		context.WithoutCancel(ctx),
		subscription,
		current.Generation,
		[]byte(payload.AccessToken),
		[]byte(payload.RefreshToken),
		[]byte(payload.IDToken),
	)
	if err != nil {
		return err
	}
	updated.Destroy()
	return nil
}

func permanentResponse(status int, body []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	normalized := bytes.ToLower(body)
	defer zero(normalized)
	for _, marker := range [][]byte{[]byte("invalid_grant"), []byte("expired"), []byte("reused"), []byte("revoked")} {
		if bytes.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

type SendFunc func(context.Context, *credentials.Credential) (*http.Response, error)

func (r *Refresher) Do(ctx context.Context, subscription credentials.Subscription, send SendFunc) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credential, err := r.credentials.Snapshot(ctx, subscription)
	if err != nil {
		return nil, err
	}
	response, err := send(ctx, credential)
	credential.Destroy()
	if err != nil {
		return response, err
	}
	if response == nil || response.StatusCode != http.StatusUnauthorized {
		return response, nil
	}
	discardAndClose(response.Body)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	refreshed, err := r.Refresh(ctx, subscription)
	if err != nil {
		return nil, err
	}
	response, err = send(ctx, refreshed)
	refreshed.Destroy()
	if err != nil {
		return response, err
	}
	if response != nil && response.StatusCode == http.StatusUnauthorized {
		_ = r.credentials.MarkNeedsReauth(context.WithoutCancel(ctx), subscription)
	}
	return response, nil
}

func discardAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	_ = body.Close()
}

func zero(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
