package oauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

func TestRefreshPostsExactContractAndPersistsRotation(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	rotatedAccess := token(t)
	rotatedRefresh := token(t)
	rotatedID := token(t)
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		if request.Method != http.MethodPost || request.URL.String() != "https://oauth.test/token" {
			t.Fatal("refresh used the wrong method or endpoint")
		}
		if request.Header.Get("Content-Type") != "application/json" {
			t.Fatal("refresh did not send JSON")
		}
		var body struct {
			ClientID     string `json:"client_id"`
			GrantType    string `json:"grant_type"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.ClientID != ClientID || body.GrantType != "refresh_token" || !bytes.Equal([]byte(body.RefreshToken), before.RefreshToken) {
			t.Fatal("refresh request contract is incorrect")
		}
		return jsonResponse(http.StatusOK, map[string]string{
			"access_token": rotatedAccess, "refresh_token": rotatedRefresh, "id_token": rotatedID,
		}), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")

	after, err := refresher.Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if calls.Load() != 1 || after.Generation != before.Generation+1 ||
		!bytes.Equal(after.AccessToken, []byte(rotatedAccess)) ||
		!bytes.Equal(after.RefreshToken, []byte(rotatedRefresh)) ||
		!bytes.Equal(after.IDToken, []byte(rotatedID)) || after.Status != credentials.StatusOK {
		t.Fatal("rotated credential was not atomically persisted")
	}
	reloaded, err := manager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Destroy()
	if !bytes.Equal(reloaded.RefreshToken, []byte(rotatedRefresh)) || bytes.Equal(reloaded.RefreshToken, before.RefreshToken) {
		t.Fatal("superseded refresh token remained active")
	}
}

func TestRefreshSingleflightCollapsesPerSubscriptionWithoutCrossBlocking(t *testing.T) {
	manager, _, pro := credentialManager(t, credentials.Pro, credentials.Enterprise)
	defer pro.Destroy()
	enterprise, err := manager.Snapshot(context.Background(), credentials.Enterprise)
	if err != nil {
		t.Fatal(err)
	}
	defer enterprise.Destroy()
	proStarted := make(chan struct{})
	releasePro := make(chan struct{})
	var proCalls, enterpriseCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		if bytes.Equal([]byte(body.RefreshToken), pro.RefreshToken) {
			if proCalls.Add(1) == 1 {
				close(proStarted)
			}
			<-releasePro
			return successResponse(t), nil
		}
		if bytes.Equal([]byte(body.RefreshToken), enterprise.RefreshToken) {
			enterpriseCalls.Add(1)
			return successResponse(t), nil
		}
		return nil, errors.New("unexpected test credential")
	})}
	refresher := New(manager, client, "https://oauth.test/token")

	const waiters = 12
	errs := make(chan error, waiters)
	for range waiters {
		go func() {
			credential, err := refresher.Refresh(context.Background(), credentials.Pro)
			if credential != nil {
				credential.Destroy()
			}
			errs <- err
		}()
	}
	<-proStarted
	enterpriseDone := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(context.Background(), credentials.Enterprise)
		if credential != nil {
			credential.Destroy()
		}
		enterpriseDone <- err
	}()
	select {
	case err := <-enterpriseDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("slow Pro refresh blocked Enterprise")
	}
	close(releasePro)
	for range waiters {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if proCalls.Load() != 1 || enterpriseCalls.Load() != 1 {
		t.Fatalf("refresh calls pro=%d enterprise=%d, want one each", proCalls.Load(), enterpriseCalls.Load())
	}
}

func TestRefreshAcceptsStandardResponseMetadataAndCollapsesConcurrentFailure(t *testing.T) {
	manager, _, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return jsonResponse(http.StatusServiceUnavailable, map[string]any{
			"error": "temporarily_unavailable", "retry_after": 1,
		}), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	const waiters = 10
	errs := make(chan error, waiters)
	for range waiters {
		go func() {
			_, err := refresher.Refresh(context.Background(), credentials.Pro)
			errs <- err
		}()
	}
	<-started
	close(release)
	for range waiters {
		if err := <-errs; !errors.Is(err, ErrTransientRefresh) {
			t.Fatalf("singleflight failure = %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent failed refresh calls = %d, want 1", calls.Load())
	}

	client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, map[string]any{
			"access_token": token(t), "refresh_token": token(t), "id_token": token(t),
			"token_type": "Bearer", "expires_in": 3600,
		}), nil
	})
	credential, err := refresher.Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatalf("standard OAuth response metadata was rejected: %v", err)
	}
	credential.Destroy()
}

func TestRefreshClassifiesPermanentAndTransientFailuresPerSubscription(t *testing.T) {
	manager, _, first := credentialManager(t, credentials.Pro, credentials.Enterprise)
	first.Destroy()
	var mode atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		switch mode.Load() {
		case 0:
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "invalid_grant"}), nil
		case 1:
			return jsonResponse(http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"}), nil
		default:
			return nil, context.DeadlineExceeded
		}
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	if _, err := refresher.Refresh(context.Background(), credentials.Pro); !errors.Is(err, ErrPermanentRefresh) {
		t.Fatalf("permanent refresh error = %v", err)
	}
	statuses, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Status != credentials.StatusNeedsReauth || statuses[1].Status != credentials.StatusOK {
		t.Fatal("permanent Pro failure poisoned sibling status")
	}

	mode.Store(1)
	if _, err := refresher.Refresh(context.Background(), credentials.Enterprise); !errors.Is(err, ErrTransientRefresh) {
		t.Fatalf("server refresh error = %v", err)
	}
	mode.Store(2)
	if _, err := refresher.Refresh(context.Background(), credentials.Enterprise); !errors.Is(err, ErrTransientRefresh) {
		t.Fatalf("transport refresh error = %v", err)
	}
	statuses, err = manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[1].Status != credentials.StatusOK {
		t.Fatal("transient refresh failure changed authentication state")
	}
}

func TestDoRetriesOne401OnceAndDoesNotRefreshOtherStatuses(t *testing.T) {
	manager, _, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	var refreshCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		refreshCalls.Add(1)
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	var sends atomic.Int32
	response, err := refresher.Do(context.Background(), credentials.Pro, func(_ context.Context, credential *credentials.Credential) (*http.Response, error) {
		if len(credential.AccessToken) == 0 {
			t.Fatal("send received empty credential")
		}
		if sends.Add(1) == 1 {
			return emptyResponse(http.StatusUnauthorized), nil
		}
		return emptyResponse(http.StatusOK), nil
	})
	if err != nil || response.StatusCode != http.StatusOK || sends.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("401 retry result status=%v sends=%d refreshes=%d err=%v", responseStatus(response), sends.Load(), refreshCalls.Load(), err)
	}
	_ = response.Body.Close()

	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		before := refreshCalls.Load()
		response, err := refresher.Do(context.Background(), credentials.Pro, func(context.Context, *credentials.Credential) (*http.Response, error) {
			return emptyResponse(status), nil
		})
		if err != nil || response.StatusCode != status || refreshCalls.Load() != before {
			t.Fatalf("status %d unexpectedly refreshed", status)
		}
		_ = response.Body.Close()
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	before := refreshCalls.Load()
	if _, err := refresher.Do(canceled, credentials.Pro, func(ctx context.Context, _ *credentials.Credential) (*http.Response, error) {
		return nil, ctx.Err()
	}); !errors.Is(err, context.Canceled) || refreshCalls.Load() != before {
		t.Fatal("local cancellation triggered refresh")
	}
}

func TestDoSecond401MarksOnlySelectedSubscriptionNeedsReauth(t *testing.T) {
	manager, _, initial := credentialManager(t, credentials.Pro, credentials.Enterprise)
	initial.Destroy()
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	var sends atomic.Int32
	response, err := refresher.Do(context.Background(), credentials.Enterprise, func(context.Context, *credentials.Credential) (*http.Response, error) {
		sends.Add(1)
		return emptyResponse(http.StatusUnauthorized), nil
	})
	if err != nil || response.StatusCode != http.StatusUnauthorized || sends.Load() != 2 {
		t.Fatalf("second 401 result status=%v sends=%d err=%v", responseStatus(response), sends.Load(), err)
	}
	_ = response.Body.Close()
	statuses, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Status != credentials.StatusOK || statuses[1].Status != credentials.StatusNeedsReauth {
		t.Fatal("second Enterprise 401 changed the wrong subscription")
	}
}

func TestRefreshDatabaseCloseAndCanceledWaiterReturnWithoutPanicsOrLeaks(t *testing.T) {
	manager, database, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	started := make(chan struct{})
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	leader := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(context.Background(), credentials.Pro)
		if credential != nil {
			credential.Destroy()
		}
		leader <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := refresher.Refresh(ctx, credentials.Pro)
		waiter <- err
	}()
	cancel()
	if err := <-waiter; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-leader; err == nil {
		t.Fatal("refresh succeeded after database close")
	}
}

func TestRefreshPersistsRotationIfCancellationArrivesAfterOAuthSuccess(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	ctx, cancel := context.WithCancel(context.Background())
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		cancel()
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	credential, _ := refresher.Refresh(ctx, credentials.Pro)
	if credential != nil {
		credential.Destroy()
	}
	after, err := manager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if after.Generation != before.Generation+1 {
		t.Fatal("OAuth succeeded but rotated credential was not persisted after cancellation")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func credentialManager(t *testing.T, subscriptions ...credentials.Subscription) (*credentials.Manager, *store.Store, *credentials.Credential) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	manager, err := credentials.Open(context.Background(), database, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, subscription := range subscriptions {
		document := authDocument(t)
		path := filepath.Join(t.TempDir(), string(subscription)+".json")
		if err := os.WriteFile(path, document, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.ImportFile(context.Background(), subscription, path); err != nil {
			t.Fatal(err)
		}
	}
	first, err := manager.Snapshot(context.Background(), subscriptions[0])
	if err != nil {
		t.Fatal(err)
	}
	return manager, database, first
}

func authDocument(t *testing.T) []byte {
	t.Helper()
	type tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		ID      string `json:"id_token"`
		Account string `json:"account_id"`
	}
	document, err := json.Marshal(struct {
		Mode   string  `json:"auth_mode"`
		APIKey *string `json:"OPENAI_API_KEY"`
		Tokens tokens  `json:"tokens"`
		Last   string  `json:"last_refresh"`
	}{Mode: "chatgpt", Tokens: tokens{Access: token(t), Refresh: token(t), ID: "x." + token(t) + ".y", Account: token(t)}, Last: "2026-09-17T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func token(t *testing.T) string {
	t.Helper()
	value := make([]byte, 24)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func successResponse(t *testing.T) *http.Response {
	t.Helper()
	return jsonResponse(http.StatusOK, map[string]string{
		"access_token": token(t), "refresh_token": token(t), "id_token": token(t),
	})
}

func jsonResponse(status int, payload any) *http.Response {
	body, _ := json.Marshal(payload)
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
}

func emptyResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}
}

func responseStatus(response *http.Response) int {
	if response == nil {
		return 0
	}
	return response.StatusCode
}

var _ sync.Locker
