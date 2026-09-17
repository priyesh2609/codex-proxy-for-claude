package codex

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/oauth"
)

type CatalogRefresher interface {
	RefreshCatalog(context.Context) ([]Model, error)
}

type LifecycleTicker interface {
	C() <-chan time.Time
	Stop()
}

type LifecycleOptions struct {
	KeepaliveInterval time.Duration
	ModelsRefresh     time.Duration
	ProbeTimeout      time.Duration
	NewTicker         func(time.Duration) LifecycleTicker
	Warn              func(string)
}

type Lifecycle struct {
	manager       *credentials.Manager
	registry      *health.Registry
	clients       map[credentials.Subscription]CatalogRefresher
	keepalive     time.Duration
	modelsRefresh time.Duration
	probeTimeout  time.Duration
	newTicker     func(time.Duration) LifecycleTicker
	warn          func(string)

	mu    sync.RWMutex
	plans map[credentials.Subscription]string
}

func NewLifecycle(manager *credentials.Manager, registry *health.Registry, clients map[credentials.Subscription]CatalogRefresher, options LifecycleOptions) (*Lifecycle, error) {
	if manager == nil {
		return nil, errors.New("credential manager unavailable")
	}
	if registry == nil {
		return nil, errors.New("health registry unavailable")
	}
	clientCopy := make(map[credentials.Subscription]CatalogRefresher, len(clients))
	for subscription, client := range clients {
		if !validSubscription(subscription) || client == nil {
			return nil, errors.New("invalid lifecycle client")
		}
		clientCopy[subscription] = client
	}
	probeTimeout := options.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 10 * time.Second
	}
	newTicker := options.NewTicker
	if newTicker == nil {
		newTicker = func(interval time.Duration) LifecycleTicker {
			return &realTicker{Ticker: time.NewTicker(interval)}
		}
	}
	warn := options.Warn
	if warn == nil {
		warn = func(string) {}
	}
	return &Lifecycle{
		manager:       manager,
		registry:      registry,
		clients:       clientCopy,
		keepalive:     options.KeepaliveInterval,
		modelsRefresh: options.ModelsRefresh,
		probeTimeout:  probeTimeout,
		newTicker:     newTicker,
		warn:          warn,
		plans:         make(map[credentials.Subscription]string),
	}, nil
}

func (l *Lifecycle) Boot(ctx context.Context) error {
	statuses, err := l.manager.Statuses(ctx)
	if err != nil {
		return errors.New("load credential state for boot probes")
	}
	type target struct {
		subscription credentials.Subscription
		client       CatalogRefresher
	}
	var targets []target
	for _, status := range statuses {
		l.mu.Lock()
		l.plans[status.Subscription] = status.Plan
		l.mu.Unlock()
		if status.Status == credentials.StatusPending {
			if err := l.registry.Set(string(status.Subscription), credentials.StatusPending, status.Plan); err != nil {
				return err
			}
			continue
		}
		client := l.clients[status.Subscription]
		if client == nil {
			if err := l.registry.Set(string(status.Subscription), "unknown", status.Plan); err != nil {
				return err
			}
			l.warn(fmt.Sprintf("subscription=%s catalog_probe=unavailable", status.Subscription))
			continue
		}
		targets = append(targets, target{subscription: status.Subscription, client: client})
	}

	var wait sync.WaitGroup
	errorsFound := make(chan error, len(targets))
	for _, item := range targets {
		item := item
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := l.probe(ctx, item.subscription, item.client); err != nil {
				errorsFound <- err
			}
		}()
	}
	wait.Wait()
	close(errorsFound)
	for probeErr := range errorsFound {
		if probeErr != nil {
			return probeErr
		}
	}
	return nil
}

func (l *Lifecycle) Run(ctx context.Context) error {
	defer l.closeIdleConnections()
	if ctx.Err() != nil {
		return nil
	}
	statuses, err := l.manager.Statuses(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("load credential state for scheduled probes")
	}
	type loop struct {
		subscription credentials.Subscription
		client       CatalogRefresher
		ticker       LifecycleTicker
		purpose      string
	}
	loops := make([]loop, 0, 4)
	for _, status := range statuses {
		if status.Status == credentials.StatusPending {
			continue
		}
		client := l.clients[status.Subscription]
		if client == nil {
			continue
		}
		if l.keepalive > 0 {
			loops = append(loops, loop{status.Subscription, client, l.newTicker(l.keepalive), "keepalive"})
		}
		if l.modelsRefresh > 0 {
			loops = append(loops, loop{status.Subscription, client, l.newTicker(l.modelsRefresh), "models_refresh"})
		}
	}
	var wait sync.WaitGroup
	for _, item := range loops {
		item := item
		wait.Add(1)
		go func() {
			defer wait.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-item.ticker.C():
					if err := l.probe(ctx, item.subscription, item.client); err != nil {
						l.warn(fmt.Sprintf("subscription=%s %s=failed", item.subscription, item.purpose))
					}
				}
			}
		}()
	}
	<-ctx.Done()
	for _, item := range loops {
		item.ticker.Stop()
	}
	wait.Wait()
	return nil
}

func (l *Lifecycle) closeIdleConnections() {
	for _, client := range l.clients {
		if closer, ok := client.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

func (l *Lifecycle) probe(parent context.Context, subscription credentials.Subscription, client CatalogRefresher) error {
	ctx, cancel := context.WithTimeout(parent, l.probeTimeout)
	defer cancel()
	before, err := l.manager.Snapshot(ctx, subscription)
	if err != nil {
		return errors.New("load subscription state for probe")
	}
	expectedGeneration := before.Generation
	expectedStatus := before.Status
	before.Destroy()
	_, err = client.RefreshCatalog(ctx)
	if err == nil {
		if markErr := l.manager.MarkOKIfState(context.WithoutCancel(ctx), subscription, expectedGeneration, expectedStatus); markErr != nil && !errors.Is(markErr, credentials.ErrStateChanged) {
			return errors.New("persist successful subscription probe")
		}
		return l.syncRegistry(context.WithoutCancel(ctx), subscription)
	}
	if authFailure(err) {
		if markErr := l.manager.MarkNeedsReauthIfState(context.WithoutCancel(ctx), subscription, expectedGeneration, expectedStatus); markErr != nil && !errors.Is(markErr, credentials.ErrStateChanged) {
			return errors.New("persist failed subscription authentication")
		}
		if setErr := l.syncRegistry(context.WithoutCancel(ctx), subscription); setErr != nil {
			return setErr
		}
		l.warn(fmt.Sprintf("subscription=%s catalog_probe=auth", subscription))
		return nil
	}
	if setErr := l.registry.Set(string(subscription), "unknown", l.plan(subscription)); setErr != nil {
		return setErr
	}
	l.warn(fmt.Sprintf("subscription=%s catalog_probe=unknown", subscription))
	return nil
}

func (l *Lifecycle) syncRegistry(ctx context.Context, subscription credentials.Subscription) error {
	statuses, err := l.manager.Statuses(ctx)
	if err != nil {
		return errors.New("load durable subscription state")
	}
	for _, status := range statuses {
		if status.Subscription == subscription {
			return l.registry.Set(string(subscription), status.Status, status.Plan)
		}
	}
	return errors.New("durable subscription state unavailable")
}

func (l *Lifecycle) plan(subscription credentials.Subscription) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.plans[subscription]
}

func authFailure(err error) bool {
	if errors.Is(err, oauth.ErrPermanentRefresh) {
		return true
	}
	var provider *ProviderError
	return errors.As(err, &provider) && provider.Kind == ErrorAuth
}

type realTicker struct{ *time.Ticker }

func (t *realTicker) C() <-chan time.Time { return t.Ticker.C }
