package codex

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/oauth"
)

type probeFunc func(context.Context) ([]Model, error)

func (f probeFunc) RefreshCatalog(ctx context.Context) ([]Model, error) { return f(ctx) }

func TestBootProbeStateMatrixAndSiblingIsolation(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	registry := health.NewRegistry()
	warnings := make(chan string, 2)
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: probeFunc(func(context.Context) ([]Model, error) {
			return []Model{{ID: "pro-model"}}, nil
		}),
		credentials.Enterprise: probeFunc(func(context.Context) ([]Model, error) {
			return nil, &ProviderError{StatusCode: 401, Kind: ErrorAuth}
		}),
	}, LifecycleOptions{Warn: func(message string) { warnings <- message }})
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	statuses := registry.All()
	if statuses[0].Status != "ok" || statuses[0].Plan != "pro" || statuses[1].Status != "needs-reauth" || statuses[1].Plan != "business" {
		t.Fatalf("boot statuses = %#v", statuses)
	}
	persisted, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if persisted[0].Status != credentials.StatusOK || persisted[1].Status != credentials.StatusNeedsReauth {
		t.Fatalf("persisted statuses = %#v", persisted)
	}
	select {
	case warning := <-warnings:
		if warning == "" {
			t.Fatal("warning omitted failing subscription")
		}
	default:
		t.Fatal("auth probe failure did not warn")
	}
}

func TestBootProbeLeavesMissingPendingAndOtherFailuresUnknown(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	registry := health.NewRegistry()
	var enterpriseCalls int
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: probeFunc(func(context.Context) ([]Model, error) {
			return nil, errors.New("synthetic transport failure")
		}),
		credentials.Enterprise: probeFunc(func(context.Context) ([]Model, error) {
			enterpriseCalls++
			return nil, nil
		}),
	}, LifecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	statuses := registry.All()
	if statuses[0].Status != "unknown" || statuses[1].Status != "pending" || enterpriseCalls != 0 {
		t.Fatalf("boot statuses=%#v enterpriseCalls=%d", statuses, enterpriseCalls)
	}
}

func TestProbeAuthFailureCannotQuarantineNewerCredentialGeneration(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	before, err := manager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Destroy()
	newAccess := []byte("newer-access")
	newRefresh := []byte("newer-refresh")
	newID := []byte("x.newer-id.y")
	registry := health.NewRegistry()
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{}, LifecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	client := probeFunc(func(context.Context) ([]Model, error) {
		updated, updateErr := manager.UpdateTokens(
			context.Background(), credentials.Pro, before.Generation, newAccess, newRefresh, newID,
		)
		if updateErr != nil {
			t.Fatal(updateErr)
		}
		updated.Destroy()
		return nil, &ProviderError{StatusCode: http.StatusUnauthorized, Kind: ErrorAuth}
	})
	if err := lifecycle.probe(context.Background(), credentials.Pro, client); err != nil {
		t.Fatal(err)
	}
	after, err := manager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if after.Generation != before.Generation+1 || after.Status != credentials.StatusOK ||
		!bytes.Equal(after.RefreshToken, newRefresh) {
		t.Fatal("stale lifecycle auth failure quarantined the newer credential")
	}
	statuses := registry.All()
	if len(statuses) != 2 || statuses[0].Name != string(credentials.Pro) || statuses[0].Status != credentials.StatusOK {
		t.Fatalf("registry did not mirror newer durable state: %#v", statuses)
	}
}

func TestProbeSuccessCannotClearConcurrentNeedsReauthState(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	registry := health.NewRegistry()
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{}, LifecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	client := probeFunc(func(context.Context) ([]Model, error) {
		if markErr := manager.MarkNeedsReauth(context.Background(), credentials.Pro); markErr != nil {
			t.Fatal(markErr)
		}
		return []Model{{ID: "gpt"}}, nil
	})
	if err := lifecycle.probe(context.Background(), credentials.Pro, client); err != nil {
		t.Fatal(err)
	}
	persisted, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if persisted[0].Status != credentials.StatusNeedsReauth {
		t.Fatal("stale successful lifecycle probe cleared concurrent needs-reauth state")
	}
	statuses := registry.All()
	if len(statuses) != 2 || statuses[0].Name != string(credentials.Pro) || statuses[0].Status != credentials.StatusNeedsReauth {
		t.Fatalf("registry did not mirror concurrent durable state: %#v", statuses)
	}
}

func TestBootProbesSubscriptionsConcurrently(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	registry := health.NewRegistry()
	proStarted := make(chan struct{})
	releasePro := make(chan struct{})
	enterpriseDone := make(chan struct{})
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: probeFunc(func(context.Context) ([]Model, error) {
			close(proStarted)
			<-releasePro
			return []Model{{ID: "pro"}}, nil
		}),
		credentials.Enterprise: probeFunc(func(context.Context) ([]Model, error) {
			close(enterpriseDone)
			return []Model{{ID: "enterprise"}}, nil
		}),
	}, LifecycleOptions{ProbeTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- lifecycle.Boot(context.Background()) }()
	<-proStarted
	select {
	case <-enterpriseDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("slow Pro boot probe blocked Enterprise")
	}
	close(releasePro)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDisabledIntervalsStillRunBootProbe(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	registry := health.NewRegistry()
	var probes int
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: probeFunc(func(context.Context) ([]Model, error) {
			probes++
			return []Model{{ID: "pro"}}, nil
		}),
	}, LifecycleOptions{
		KeepaliveInterval: 0,
		ModelsRefresh:     -time.Second,
		NewTicker: func(time.Duration) LifecycleTicker {
			panic("disabled interval created a ticker")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Boot(context.Background()); err != nil || probes != 1 {
		t.Fatalf("boot err=%v probes=%d", err, probes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lifecycle.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDisabledSchedulesDoNotDelayTransportAuthHealthTransition(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	registry := health.NewRegistry()
	refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("private OAuth rejection"))), nil
	})}, "https://oauth.test/token")
	proRequests := 0
	pro, err := NewClient(credentials.Pro, refresher, ClientOptions{
		Health: registry,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			proRequests++
			if proRequests == 1 {
				return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"models":[]}`))), nil
			}
			return response(http.StatusUnauthorized, nil, io.NopCloser(strings.NewReader("private upstream rejection"))), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	enterprise, err := NewClient(credentials.Enterprise, refresher, ClientOptions{
		Health: registry,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"models":[]}`))), nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := NewLifecycle(manager, registry, map[credentials.Subscription]CatalogRefresher{
		credentials.Pro:        pro,
		credentials.Enterprise: enterprise,
	}, LifecycleOptions{
		KeepaliveInterval: 0,
		ModelsRefresh:     0,
		NewTicker: func(time.Duration) LifecycleTicker {
			panic("disabled schedule created a ticker")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.Run(ctx) }()
	_, err = pro.RefreshCatalog(context.Background())
	var provider *ProviderError
	if !errors.As(err, &provider) || provider.Kind != ErrorAuth {
		t.Fatalf("runtime Pro probe error = %#v, want auth", err)
	}
	statuses := registry.All()
	if statuses[0].Status != credentials.StatusNeedsReauth || statuses[0].Plan != "pro" || statuses[1].Status != credentials.StatusOK || statuses[1].Plan != "business" {
		t.Fatalf("runtime statuses after Pro auth failure = %#v", statuses)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPositiveSchedulesAreIndependentAndStopOnCancellation(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro, credentials.Enterprise)
	registry := health.NewRegistry()
	var mu sync.Mutex
	counts := map[credentials.Subscription]int{}
	proRelease := make(chan struct{})
	proBlocked := make(chan struct{}, 1)
	clients := map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: probeFunc(func(context.Context) ([]Model, error) {
			proBlocked <- struct{}{}
			<-proRelease
			mu.Lock()
			counts[credentials.Pro]++
			mu.Unlock()
			return nil, nil
		}),
		credentials.Enterprise: probeFunc(func(context.Context) ([]Model, error) {
			mu.Lock()
			counts[credentials.Enterprise]++
			mu.Unlock()
			return nil, nil
		}),
	}
	tickerCreated := make(chan *manualTicker, 4)
	lifecycle, err := NewLifecycle(manager, registry, clients, LifecycleOptions{
		KeepaliveInterval: time.Minute,
		ModelsRefresh:     time.Hour,
		NewTicker: func(time.Duration) LifecycleTicker {
			ticker := &manualTicker{ticks: make(chan time.Time, 1)}
			tickerCreated <- ticker
			return ticker
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.Run(ctx) }()
	tickers := make([]*manualTicker, 0, 4)
	deadline := time.After(time.Second)
	for len(tickers) < 4 {
		select {
		case ticker := <-tickerCreated:
			tickers = append(tickers, ticker)
		case <-deadline:
			t.Fatalf("created %d tickers, want 4", len(tickers))
		}
	}
	// Deterministic construction order is pro keepalive, pro model refresh,
	// enterprise keepalive, enterprise model refresh.
	tickers[0].ticks <- time.Now()
	<-proBlocked
	tickers[2].ticks <- time.Now()
	deadline = time.After(time.Second)
	for {
		mu.Lock()
		enterpriseCalls := counts[credentials.Enterprise]
		mu.Unlock()
		if enterpriseCalls == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("slow Pro scheduled probe blocked Enterprise")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(proRelease)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("lifecycle did not stop after cancellation")
	}
	for _, ticker := range tickers {
		if !ticker.stopped {
			t.Fatal("lifecycle leaked a ticker")
		}
	}
}

func TestBootFailsExplicitlyWhenDatabaseIsClosed(t *testing.T) {
	database, manager, _ := testManager(t, credentials.Pro)
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	lifecycle, err := NewLifecycle(manager, health.NewRegistry(), nil, LifecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Boot(context.Background()); err == nil {
		t.Fatal("boot succeeded with closed database")
	}
}

func TestRunClosesPerSubscriptionIdleConnectionsOnShutdown(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	client := &closingProbe{closed: make(chan struct{})}
	lifecycle, err := NewLifecycle(manager, health.NewRegistry(), map[credentials.Subscription]CatalogRefresher{
		credentials.Pro: client,
	}, LifecycleOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.Run(ctx) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.closed:
	default:
		t.Fatal("lifecycle did not close per-subscription idle connections")
	}
}

type manualTicker struct {
	ticks   chan time.Time
	stopped bool
}

func (t *manualTicker) C() <-chan time.Time { return t.ticks }
func (t *manualTicker) Stop()               { t.stopped = true }

type closingProbe struct {
	closed chan struct{}
	once   sync.Once
}

func (*closingProbe) RefreshCatalog(context.Context) ([]Model, error) { return nil, nil }
func (p *closingProbe) CloseIdleConnections() {
	p.once.Do(func() { close(p.closed) })
}
