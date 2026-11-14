package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/credentials"
)

const (
	ClientID        = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultEndpoint = "https://auth.openai.com/oauth/token"
	maxResponseBody = 1 << 20

	refreshDialTimeout           = 10 * time.Second
	refreshKeepAlive             = 30 * time.Second
	refreshTLSHandshakeTimeout   = 10 * time.Second
	refreshResponseHeaderTimeout = 10 * time.Second
	refreshExpectContinueTimeout = 1 * time.Second
	refreshIdleConnTimeout       = 90 * time.Second
	refreshRequestTimeout        = 30 * time.Second
)

var (
	ErrPermanentRefresh     = errors.New("OAuth refresh permanently rejected")
	ErrTransientRefresh     = errors.New("OAuth refresh temporarily unavailable")
	ErrAuthStatePersistence = errors.New("persist authentication state")
	ErrCredentialSuperseded = errors.New("credential changed during authenticated request")
)

type Refresher struct {
	credentials *credentials.Manager
	client      *http.Client
	endpoint    string

	mu       sync.Mutex
	inflight map[credentials.Subscription]*refreshCall
}

type refreshCall struct {
	done           chan struct{}
	err            error
	leaderCanceled bool
	generation     int64
}

func New(manager *credentials.Manager, client *http.Client, endpoint string) *Refresher {
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	return &Refresher{
		credentials: manager,
		client:      ownedHTTPClient(client),
		endpoint:    endpoint,
		inflight:    make(map[credentials.Subscription]*refreshCall),
	}
}

func ownedHTTPClient(source *http.Client) *http.Client {
	client := &http.Client{}
	if source != nil {
		*client = *source
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if client.Timeout <= 0 || client.Timeout > refreshRequestTimeout {
		client.Timeout = refreshRequestTimeout
	}
	switch transport := client.Transport.(type) {
	case nil:
		client.Transport = defaultRefreshTransport()
	case *http.Transport:
		clone := transport.Clone()
		applyRefreshTransportBounds(clone)
		client.Transport = clone
	}
	return client
}

func defaultRefreshTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: refreshDialTimeout, KeepAlive: refreshKeepAlive}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       refreshIdleConnTimeout,
		TLSHandshakeTimeout:   refreshTLSHandshakeTimeout,
		ResponseHeaderTimeout: refreshResponseHeaderTimeout,
		ExpectContinueTimeout: refreshExpectContinueTimeout,
	}
}

func applyRefreshTransportBounds(transport *http.Transport) {
	if transport.DialContext == nil {
		dialer := &net.Dialer{Timeout: refreshDialTimeout, KeepAlive: refreshKeepAlive}
		transport.DialContext = dialer.DialContext
	}
	transport.TLSHandshakeTimeout = boundedDuration(transport.TLSHandshakeTimeout, refreshTLSHandshakeTimeout)
	transport.ResponseHeaderTimeout = boundedDuration(transport.ResponseHeaderTimeout, refreshResponseHeaderTimeout)
	transport.ExpectContinueTimeout = boundedDuration(transport.ExpectContinueTimeout, refreshExpectContinueTimeout)
	transport.IdleConnTimeout = boundedDuration(transport.IdleConnTimeout, refreshIdleConnTimeout)
}

func boundedDuration(value, maximum time.Duration) time.Duration {
	if value <= 0 || value > maximum {
		return maximum
	}
	return value
}

func (r *Refresher) Refresh(ctx context.Context, subscription credentials.Subscription) (*credentials.Credential, error) {
	return r.refresh(ctx, subscription, nil)
}

func (r *Refresher) refreshExpected(ctx context.Context, subscription credentials.Subscription, expectedGeneration int64, expectedStatus string) (*credentials.Credential, error) {
	return r.refresh(ctx, subscription, &refreshExpectation{generation: expectedGeneration, status: expectedStatus})
}

type refreshExpectation struct {
	generation int64
	status     string
}

func (r *Refresher) refresh(ctx context.Context, subscription credentials.Subscription, expected *refreshExpectation) (*credentials.Credential, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		call := r.inflight[subscription]
		if call == nil {
			call = &refreshCall{done: make(chan struct{})}
			r.inflight[subscription] = call
			r.mu.Unlock()

			if expected == nil {
				current, err := r.credentials.Snapshot(ctx, subscription)
				if err != nil {
					call.err = err
				} else {
					call.generation = current.Generation
					currentStatus := current.Status
					current.Destroy()
					call.err = r.refreshOnce(ctx, subscription, call.generation, currentStatus)
				}
			} else {
				call.generation = expected.generation
				call.err = r.refreshOnce(ctx, subscription, expected.generation, expected.status)
			}
			if call.err != nil && ctx.Err() != nil && errors.Is(call.err, ctx.Err()) {
				call.leaderCanceled = true
			}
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
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-call.done:
			if call.err != nil {
				if call.leaderCanceled {
					continue
				}
				if expected == nil || call.generation == expected.generation {
					return nil, call.err
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			current, err := r.credentials.Snapshot(ctx, subscription)
			if err != nil {
				return nil, err
			}
			if expected == nil {
				return current, nil
			}
			if current.Generation != expected.generation {
				return current, nil
			}
			if expected.status != credentials.StatusNeedsReauth && current.Status == credentials.StatusNeedsReauth {
				current.Destroy()
				return nil, ErrPermanentRefresh
			}
			if call.generation == expected.generation {
				return current, nil
			}
			current.Destroy()
		}
	}
}

func (r *Refresher) refreshOnce(ctx context.Context, subscription credentials.Subscription, expectedGeneration int64, expectedStatus string) error {
	return r.credentials.WithRefreshLock(ctx, subscription, func() error {
		current, err := r.credentials.Snapshot(ctx, subscription)
		if err != nil {
			return err
		}
		defer current.Destroy()
		if current.Generation != expectedGeneration {
			return nil
		}
		if expectedStatus != credentials.StatusNeedsReauth && current.Status == credentials.StatusNeedsReauth {
			return ErrPermanentRefresh
		}
		return r.refreshCurrent(ctx, subscription, current)
	})
}

func (r *Refresher) refreshCurrent(ctx context.Context, subscription credentials.Subscription, current *credentials.Credential) error {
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
	if response.StatusCode == http.StatusUnauthorized {
		return r.permanentFailure(ctx, subscription, current.Generation)
	}
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBody+1))
	if err != nil {
		zero(responseBody)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrTransientRefresh
	}
	if len(responseBody) > maxResponseBody {
		zero(responseBody)
		return ErrTransientRefresh
	}
	defer zero(responseBody)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if permanentResponse(response.StatusCode, responseBody) {
			return r.permanentFailure(ctx, subscription, current.Generation)
		}
		return ErrTransientRefresh
	}
	var payload refreshResponse
	if err := json.Unmarshal(responseBody, &payload); err != nil {
		return ErrTransientRefresh
	}
	if !payload.AccessToken.present && !payload.RefreshToken.present && !payload.IDToken.present {
		return ErrTransientRefresh
	}
	access := append([]byte(nil), current.AccessToken...)
	refresh := append([]byte(nil), current.RefreshToken...)
	id := append([]byte(nil), current.IDToken...)
	defer func() {
		zero(access)
		zero(refresh)
		zero(id)
	}()
	if payload.AccessToken.present {
		zero(access)
		access = []byte(payload.AccessToken.value)
	}
	if payload.RefreshToken.present {
		zero(refresh)
		refresh = []byte(payload.RefreshToken.value)
	}
	if payload.IDToken.present {
		zero(id)
		id = []byte(payload.IDToken.value)
	}
	if len(access) == 0 || len(refresh) == 0 || len(id) == 0 {
		return ErrTransientRefresh
	}
	updated, err := r.credentials.UpdateTokens(
		context.WithoutCancel(ctx),
		subscription,
		current.Generation,
		access,
		refresh,
		id,
	)
	if errors.Is(err, credentials.ErrGenerationChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	updated.Destroy()
	return nil
}

func (r *Refresher) permanentFailure(ctx context.Context, subscription credentials.Subscription, expectedGeneration int64) error {
	if err := r.credentials.MarkNeedsReauthIfGeneration(context.WithoutCancel(ctx), subscription, expectedGeneration); errors.Is(err, credentials.ErrGenerationChanged) {
		return nil
	} else if err != nil {
		return errors.Join(ErrPermanentRefresh, ErrAuthStatePersistence)
	}
	return ErrPermanentRefresh
}

type refreshResponse struct {
	AccessToken  optionalToken `json:"access_token"`
	RefreshToken optionalToken `json:"refresh_token"`
	IDToken      optionalToken `json:"id_token"`
}

type optionalToken struct {
	present bool
	value   string
}

func (token *optionalToken) UnmarshalJSON(data []byte) error {
	token.present = true
	if err := json.Unmarshal(data, &token.value); err != nil || token.value == "" {
		return errors.New("invalid OAuth token field")
	}
	return nil
}

func permanentResponse(status int, body []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	var envelope struct {
		Code  string          `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return false
	}
	if permanentCode(envelope.Code) {
		return true
	}
	if len(envelope.Error) == 0 {
		return false
	}
	var errorCode string
	if json.Unmarshal(envelope.Error, &errorCode) == nil {
		return permanentCode(errorCode)
	}
	var nested struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(envelope.Error, &nested) == nil && permanentCode(nested.Code)
}

func permanentCode(code string) bool {
	switch code {
	case "invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated":
		return true
	default:
		return false
	}
}

type SendFunc func(context.Context, *credentials.Credential) (*http.Response, error)

// Executor owns credential snapshots and the retry policy for one provider call.
type Executor interface {
	Do(context.Context, credentials.Subscription, SendFunc) (*http.Response, error)
}

type NoRefresh struct{ manager *credentials.Manager }

func NewNoRefresh(manager *credentials.Manager) *NoRefresh { return &NoRefresh{manager: manager} }
func (n *NoRefresh) Do(ctx context.Context, subscription credentials.Subscription, send SendFunc) (*http.Response, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if n == nil || n.manager == nil || subscription != credentials.Pro || send == nil {
		return nil, errors.New("acceptance_no_refresh_rejected")
	}
	credential, err := n.manager.Snapshot(ctx, subscription)
	if err != nil {
		return nil, err
	}
	defer credential.Destroy()
	return send(ctx, credential)
}

func (r *Refresher) Do(ctx context.Context, subscription credentials.Subscription, send SendFunc) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credential, err := r.credentials.Snapshot(ctx, subscription)
	if err != nil {
		return nil, err
	}
	failedGeneration := credential.Generation
	failedStatus := credential.Status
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
	refreshed, err := r.refreshExpected(ctx, subscription, failedGeneration, failedStatus)
	if err != nil {
		return nil, err
	}
	response, err = send(ctx, refreshed)
	refreshed.Destroy()
	if err != nil {
		return response, err
	}
	if response != nil && response.StatusCode == http.StatusUnauthorized {
		if err := r.credentials.MarkNeedsReauthIfGeneration(context.WithoutCancel(ctx), subscription, refreshed.Generation); errors.Is(err, credentials.ErrGenerationChanged) {
			discardAndClose(response.Body)
			return nil, ErrCredentialSuperseded
		} else if err != nil {
			discardAndClose(response.Body)
			return nil, ErrAuthStatePersistence
		}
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
