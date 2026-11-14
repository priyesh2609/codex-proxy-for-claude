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
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

func TestDefaultRefreshClientOwnsBoundedTransport(t *testing.T) {
	refresher := New(nil, nil, "")
	if refresher.client == http.DefaultClient {
		t.Fatal("refresh client reused the process-global default client")
	}
	if refresher.client.Timeout != 30*time.Second {
		t.Fatalf("refresh client timeout = %s, want 30s", refresher.client.Timeout)
	}
	request, err := http.NewRequest(http.MethodGet, "https://redirect.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := refresher.client.CheckRedirect(request, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("refresh redirect policy error = %v, want ErrUseLastResponse", err)
	}
	transport, ok := refresher.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("refresh transport = %T, want *http.Transport", refresher.client.Transport)
	}
	if transport.DialContext == nil || transport.TLSHandshakeTimeout != 10*time.Second ||
		transport.ResponseHeaderTimeout != 10*time.Second || transport.ExpectContinueTimeout != time.Second ||
		transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("refresh transport bounds = TLS %s response-header %s expect %s idle %s dial-set=%t",
			transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout,
			transport.ExpectContinueTimeout, transport.IdleConnTimeout, transport.DialContext != nil)
	}
}

func TestAcceptanceNoRefreshOne401OneAttempt(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	calls := 0
	var held *credentials.Credential
	response, err := NewNoRefresh(manager).Do(context.Background(), credentials.Pro, func(_ context.Context, c *credentials.Credential) (*http.Response, error) {
		calls++
		held = c
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("synthetic denied"))}, nil
	})
	if err != nil || response == nil || response.StatusCode != 401 || calls != 1 {
		t.Fatalf("no-refresh must return original 401 after one call: calls=%d err=%v", calls, err)
	}
	response.Body.Close()
	if !bytes.Equal(held.AccessToken, make([]byte, len(held.AccessToken))) || !bytes.Equal(held.RefreshToken, make([]byte, len(held.RefreshToken))) {
		t.Fatal("credential snapshot retained")
	}
	after, err := manager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if after.Generation != before.Generation || after.Status != before.Status || !bytes.Equal(after.AccessToken, before.AccessToken) {
		t.Fatal("no-refresh mutated source credential")
	}
	calls = 0
	if _, err := NewNoRefresh(manager).Do(context.Background(), credentials.Enterprise, func(context.Context, *credentials.Credential) (*http.Response, error) { calls++; return nil, nil }); err == nil || calls != 0 {
		t.Fatal("Enterprise accepted")
	}
}

func TestRefreshCopiesProvidedClientAndOverridesOnlyOwnedRedirectPolicy(t *testing.T) {
	sourceTransport := &http.Transport{ResponseHeaderTimeout: 4 * time.Second, MaxIdleConnsPerHost: 7}
	allowRedirect := func(*http.Request, []*http.Request) error { return nil }
	source := &http.Client{Transport: sourceTransport, Timeout: 5 * time.Second, CheckRedirect: allowRedirect}
	refresher := New(nil, source, "")

	if refresher.client == source {
		t.Fatal("refresh retained the caller-owned client pointer")
	}
	if err := source.CheckRedirect(nil, nil); err != nil {
		t.Fatalf("refresh mutated caller redirect policy: %v", err)
	}
	if refresher.client.Timeout != 5*time.Second {
		t.Fatalf("refresh copied timeout = %s, want caller's shorter 5s timeout", refresher.client.Timeout)
	}
	owned, ok := refresher.client.Transport.(*http.Transport)
	if !ok || owned == sourceTransport {
		t.Fatalf("refresh transport = %#v, want independent standard transport clone", refresher.client.Transport)
	}
	sourceTransport.ResponseHeaderTimeout = 8 * time.Second
	source.Timeout = 9 * time.Second
	if owned.ResponseHeaderTimeout != 4*time.Second || refresher.client.Timeout != 5*time.Second {
		t.Fatalf("caller mutation changed owned client: response-header=%s timeout=%s", owned.ResponseHeaderTimeout, refresher.client.Timeout)
	}
	if err := refresher.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("owned redirect policy error = %v, want ErrUseLastResponse", err)
	}
}

func TestRefreshNeverReplaysCredentialPostAcrossRedirect(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	var destinationCalls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		destinationCalls.Add(1)
		_, _ = io.Copy(io.Discard, request.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	var sourceCalls atomic.Int32
	sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sourceCalls.Add(1)
		w.Header().Set("Location", destination.URL+"/capture")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer sourceServer.Close()

	caller := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	_, err := New(manager, caller, sourceServer.URL+"/token").Refresh(context.Background(), credentials.Pro)
	if !errors.Is(err, ErrTransientRefresh) {
		t.Fatalf("redirect refresh error = %v, want transient rejection", err)
	}
	if sourceCalls.Load() != 1 || destinationCalls.Load() != 0 {
		t.Fatalf("refresh requests source=%d destination=%d, want 1/0", sourceCalls.Load(), destinationCalls.Load())
	}
	if strings.Contains(err.Error(), string(before.RefreshToken)) {
		t.Fatal("redirect rejection disclosed the refresh token")
	}
	if caller.CheckRedirect == nil || caller.CheckRedirect(nil, nil) != nil {
		t.Fatal("refresh changed the caller's redirect policy")
	}
}

func TestRefreshResponseHeaderTimeoutIsTransientAndSecretFree(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	refresher := New(manager, nil, server.URL+"/token")
	transport := refresher.client.Transport.(*http.Transport)
	transport.ResponseHeaderTimeout = 25 * time.Millisecond
	started := time.Now()
	credential, err := refresher.Refresh(context.Background(), credentials.Pro)
	if credential != nil {
		credential.Destroy()
	}
	if !errors.Is(err, ErrTransientRefresh) {
		t.Fatalf("response-header timeout error = %v, want transient refresh", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("response-header timeout took %s", elapsed)
	}
	if strings.Contains(err.Error(), string(before.RefreshToken)) {
		t.Fatal("response-header timeout disclosed the refresh token")
	}
}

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

func TestRefreshPreservesOmittedIDToken(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	rotatedAccess := token(t)
	rotatedRefresh := token(t)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, map[string]string{
			"access_token": rotatedAccess, "refresh_token": rotatedRefresh,
		}), nil
	})}
	after, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if !bytes.Equal(after.AccessToken, []byte(rotatedAccess)) ||
		!bytes.Equal(after.RefreshToken, []byte(rotatedRefresh)) ||
		!bytes.Equal(after.IDToken, before.IDToken) {
		t.Fatal("omitted ID token was not preserved while returned tokens rotated")
	}
}

func TestRefreshPreservesOmittedRefreshToken(t *testing.T) {
	manager, _, before := credentialManager(t, credentials.Pro)
	defer before.Destroy()
	rotatedAccess := token(t)
	rotatedID := token(t)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, map[string]string{
			"access_token": rotatedAccess, "id_token": rotatedID,
		}), nil
	})}
	after, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if !bytes.Equal(after.AccessToken, []byte(rotatedAccess)) ||
		!bytes.Equal(after.RefreshToken, before.RefreshToken) ||
		!bytes.Equal(after.IDToken, []byte(rotatedID)) {
		t.Fatal("omitted refresh token was not preserved while returned tokens rotated")
	}
}

func TestRefreshRejectsExplicitlyEmptyAndFullyEmptyTokenResponses(t *testing.T) {
	for name, payload := range map[string]map[string]any{
		"empty access":  {"access_token": ""},
		"empty refresh": {"refresh_token": ""},
		"empty id":      {"id_token": ""},
		"fully empty":   {},
	} {
		t.Run(name, func(t *testing.T) {
			manager, _, before := credentialManager(t, credentials.Pro)
			defer before.Destroy()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, payload), nil
			})}
			credential, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
			if credential != nil {
				credential.Destroy()
			}
			if !errors.Is(err, ErrTransientRefresh) {
				t.Fatalf("invalid success response error = %v, want transient refresh", err)
			}
			after, err := manager.Snapshot(context.Background(), credentials.Pro)
			if err != nil {
				t.Fatal(err)
			}
			defer after.Destroy()
			if after.Generation != before.Generation ||
				!bytes.Equal(after.AccessToken, before.AccessToken) ||
				!bytes.Equal(after.RefreshToken, before.RefreshToken) ||
				!bytes.Equal(after.IDToken, before.IDToken) {
				t.Fatal("invalid refresh response changed stored credentials")
			}
		})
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
	var proCalls, enterpriseCalls, lateCalls atomic.Int32
	var released atomic.Bool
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
		// A waiter the scheduler starts only after the shared refresh has
		// finished begins a new, legitimate refresh with the rotated token.
		// That can only happen after the release, never as a duplicate of
		// the in-flight refresh.
		if !released.Load() {
			t.Error("refresh with a rotated token while the first was in flight")
		}
		lateCalls.Add(1)
		return successResponse(t), nil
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
	case <-time.After(5 * time.Second): // Pro is held until release, so any wait proves the point
		t.Fatal("slow Pro refresh blocked Enterprise")
	}
	released.Store(true)
	close(releasePro)
	for range waiters {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if proCalls.Load() != 1 || enterpriseCalls.Load() != 1 || lateCalls.Load() >= waiters {
		t.Fatalf("refresh calls pro=%d enterprise=%d late=%d, want one each and fewer late than waiters", proCalls.Load(), enterpriseCalls.Load(), lateCalls.Load())
	}
}

func TestRefreshCollapsesAcrossManagersSharingDataDirectory(t *testing.T) {
	firstManager, secondManager, initial := sharedCredentialManagers(t, credentials.Pro)
	defer initial.Destroy()

	rotatedAccess := token(t)
	rotatedRefresh := token(t)
	rotatedID := token(t)
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !bytes.Equal([]byte(body.RefreshToken), initial.RefreshToken) {
			t.Error("concurrent refresh used an unexpected token generation")
		}
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			select {
			case <-secondStarted:
			case <-time.After(100 * time.Millisecond):
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": rotatedAccess, "refresh_token": rotatedRefresh, "id_token": rotatedID,
			})
		default:
			close(secondStarted)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()

	firstDone := make(chan refreshResult, 1)
	go refreshInto(firstDone, New(firstManager, nil, server.URL), credentials.Pro)
	<-firstStarted
	secondDone := make(chan refreshResult, 1)
	go refreshInto(secondDone, New(secondManager, nil, server.URL), credentials.Pro)
	first := <-firstDone
	second := <-secondDone
	defer first.destroy()
	defer second.destroy()
	if first.err != nil || second.err != nil {
		t.Fatalf("cross-manager refresh errors = %v / %v", first.err, second.err)
	}
	if calls.Load() != 1 {
		t.Fatalf("OAuth rotations = %d, want one cross-process rotation", calls.Load())
	}
	for index, result := range []refreshResult{first, second} {
		if result.credential == nil || result.credential.Generation != initial.Generation+1 ||
			!bytes.Equal(result.credential.RefreshToken, []byte(rotatedRefresh)) ||
			result.credential.Status != credentials.StatusOK {
			t.Fatalf("result %d did not observe the single committed rotation", index+1)
		}
	}
}

func TestStalePermanentRefreshCannotQuarantineNewerGeneration(t *testing.T) {
	firstManager, secondManager, initial := sharedCredentialManagers(t, credentials.Pro)
	defer initial.Destroy()
	newAccess, newRefresh, newID := token(t), token(t), token(t)
	var endpointCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		endpointCalls.Add(1)
		updated, err := secondManager.UpdateTokens(
			context.Background(), credentials.Pro, initial.Generation,
			[]byte(newAccess), []byte(newRefresh), []byte(newID),
		)
		if err != nil {
			t.Fatal(err)
		}
		updated.Destroy()
		return emptyResponse(http.StatusUnauthorized), nil
	})}

	after, err := New(firstManager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatalf("stale permanent response overrode newer generation: %v", err)
	}
	defer after.Destroy()
	if endpointCalls.Load() != 1 || after.Generation != initial.Generation+1 ||
		after.Status != credentials.StatusOK || !bytes.Equal(after.RefreshToken, []byte(newRefresh)) {
		t.Fatal("newer valid credential generation was not preserved")
	}
}

func TestSuccessfulStaleRefreshReturnsNewerGeneration(t *testing.T) {
	firstManager, secondManager, initial := sharedCredentialManagers(t, credentials.Pro)
	defer initial.Destroy()
	newAccess, newRefresh, newID := token(t), token(t), token(t)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		updated, err := secondManager.UpdateTokens(
			context.Background(), credentials.Pro, initial.Generation,
			[]byte(newAccess), []byte(newRefresh), []byte(newID),
		)
		if err != nil {
			t.Fatal(err)
		}
		updated.Destroy()
		return successResponse(t), nil
	})}

	after, err := New(firstManager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatalf("stale successful response did not yield newer generation: %v", err)
	}
	defer after.Destroy()
	if after.Generation != initial.Generation+1 || after.Status != credentials.StatusOK ||
		!bytes.Equal(after.RefreshToken, []byte(newRefresh)) {
		t.Fatal("concurrent credential update was not preserved after stale success")
	}
}

func TestCanceledSingleflightLeaderDoesNotPoisonLiveWaiter(t *testing.T) {
	manager, _, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	leaderContext, cancelLeader := context.WithCancel(context.Background())
	t.Cleanup(cancelLeader)
	leaderDone := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(leaderContext, credentials.Pro)
		if credential != nil {
			credential.Destroy()
		}
		leaderDone <- err
	}()
	<-firstStarted

	waiterContext := &observedContext{Context: context.Background(), doneObserved: make(chan struct{})}
	waiterDone := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(waiterContext, credentials.Pro)
		if credential != nil {
			credential.Destroy()
		}
		waiterDone <- err
	}()
	<-waiterContext.doneObserved
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context cancellation", err)
	}
	if err := <-waiterDone; err != nil {
		t.Fatalf("live waiter inherited leader cancellation: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("OAuth calls = %d, want canceled leader plus one waiter retry", calls.Load())
	}
}

func TestCanceledRefreshBodyLeaderDoesNotPoisonLiveWaiter(t *testing.T) {
	manager, _, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	var calls atomic.Int32
	firstBodyReady := make(chan *contextErrorBody, 1)
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			firstBody := &contextErrorBody{ctx: request.Context(), started: make(chan struct{})}
			firstBodyReady <- firstBody
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: firstBody}, nil
		}
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	leaderContext, cancelLeader := context.WithCancel(context.Background())
	t.Cleanup(cancelLeader)
	leaderDone := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(leaderContext, credentials.Pro)
		if credential != nil {
			credential.Destroy()
		}
		leaderDone <- err
	}()
	firstBody := <-firstBodyReady
	<-firstBody.started

	waiterContext := &observedContext{Context: context.Background(), doneObserved: make(chan struct{})}
	waiterDone := make(chan error, 1)
	go func() {
		credential, err := refresher.Refresh(waiterContext, credentials.Pro)
		if credential != nil {
			credential.Destroy()
		}
		waiterDone <- err
	}()
	<-waiterContext.doneObserved
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("body-reading leader error = %v, want context cancellation", err)
	}
	if err := <-waiterDone; err != nil {
		t.Fatalf("live waiter inherited canceled body read: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("OAuth calls = %d, want canceled body read plus one waiter retry", calls.Load())
	}
	if !firstBody.closed.Load() {
		t.Fatal("canceled refresh response body was not closed")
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
	go func() {
		_, err := refresher.Refresh(context.Background(), credentials.Pro)
		errs <- err
	}()
	<-started
	waiting := make([]*observedContext, 0, waiters-1)
	for range waiters - 1 {
		waiterContext := &observedContext{Context: context.Background(), doneObserved: make(chan struct{})}
		waiting = append(waiting, waiterContext)
		go func() {
			_, err := refresher.Refresh(waiterContext, credentials.Pro)
			errs <- err
		}()
	}
	for _, waiterContext := range waiting {
		<-waiterContext.doneObserved
	}
	close(release)
	for range waiters {
		if err := <-errs; !errors.Is(err, ErrTransientRefresh) {
			t.Fatalf("singleflight failure = %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent failed refresh calls = %d, want 1", calls.Load())
	}

	metadataClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, map[string]any{
			"access_token": token(t), "refresh_token": token(t), "id_token": token(t),
			"token_type": "Bearer", "expires_in": 3600,
		}), nil
	})}
	refresher = New(manager, metadataClient, "https://oauth.test/token")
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

func TestPermanentResponseUsesExactOAuthErrorCodes(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
	}{
		"error string invalid grant": {http.StatusBadRequest, `{"error":"invalid_grant"}`},
		"top level expired code":     {http.StatusBadRequest, `{"code":"refresh_token_expired"}`},
		"nested reused code":         {http.StatusBadRequest, `{"error":{"code":"refresh_token_reused"}}`},
		"nested invalidated code":    {http.StatusBadRequest, `{"error":{"code":"refresh_token_invalidated"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			if !permanentResponse(test.status, []byte(test.body)) {
				t.Fatal("exact permanent OAuth code was classified as transient")
			}
		})
	}

	for name, test := range map[string]struct {
		status int
		body   string
	}{
		"substring suffix":      {http.StatusBadRequest, `{"error":"invalid_grant_extension"}`},
		"description only":      {http.StatusBadRequest, `{"error_description":"refresh_token_expired"}`},
		"nested message only":   {http.StatusBadRequest, `{"error":{"message":"refresh_token_reused"}}`},
		"malformed JSON":        {http.StatusBadRequest, `not-json invalid_grant`},
		"unlisted 400 code":     {http.StatusBadRequest, `{"error":"temporarily_unavailable"}`},
		"permanent code on 500": {http.StatusInternalServerError, `{"error":"invalid_grant"}`},
	} {
		t.Run(name, func(t *testing.T) {
			if permanentResponse(test.status, []byte(test.body)) {
				t.Fatal("non-exact OAuth error was classified as permanent")
			}
		})
	}
}

func TestRefreshTreatsEveryEndpoint401AsPermanentAndPersistsNeedsReauth(t *testing.T) {
	for name, body := range map[string][]byte{
		"bodyless":          nil,
		"malformed JSON":    []byte(`not-json`),
		"unrecognized code": []byte(`{"error":"temporarily_unavailable"}`),
	} {
		t.Run(name, func(t *testing.T) {
			manager, database, initial := credentialManager(t, credentials.Pro)
			initial.Destroy()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(body)),
				}, nil
			})}

			_, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
			if !errors.Is(err, ErrPermanentRefresh) {
				t.Fatalf("401 refresh error = %v, want permanent refresh", err)
			}
			var persistedStatus string
			if err := database.QueryRowContext(
				context.Background(),
				"SELECT status FROM encrypted_credentials WHERE subscription = ?",
				credentials.Pro,
			).Scan(&persistedStatus); err != nil {
				t.Fatal(err)
			}
			if persistedStatus != string(credentials.StatusNeedsReauth) {
				t.Fatalf("persisted status = %q, want needs-reauth", persistedStatus)
			}
		})
	}
}

func TestRefreshEndpoint401PersistsNeedsReauthWithoutReadingBody(t *testing.T) {
	for name, newBody := range map[string]func(string) *guardedBody{
		"read error": func(marker string) *guardedBody {
			return &guardedBody{readErr: errors.New("connection reset: " + marker)}
		},
		"over limit": func(marker string) *guardedBody {
			payload := bytes.Repeat([]byte("x"), maxResponseBody+1)
			copy(payload, marker)
			return &guardedBody{reader: bytes.NewReader(payload)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			manager, database, initial := credentialManager(t, credentials.Pro)
			initial.Destroy()
			marker := token(t)
			body := newBody(marker)
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       body,
				}, nil
			})}

			_, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
			if !errors.Is(err, ErrPermanentRefresh) {
				t.Error("401 with unreadable or oversized body did not return permanent refresh")
			}
			if err != nil && bytes.Contains([]byte(err.Error()), []byte(marker)) {
				t.Fatal("401 refresh error disclosed body or read-error data")
			}
			if body.reads.Load() != 0 {
				t.Errorf("401 response body reads = %d, want 0", body.reads.Load())
			}
			if !body.closed.Load() {
				t.Error("401 response body was not closed")
			}

			var persistedStatus string
			if err := database.QueryRowContext(
				context.Background(),
				"SELECT status FROM encrypted_credentials WHERE subscription = ?",
				credentials.Pro,
			).Scan(&persistedStatus); err != nil {
				t.Fatal(err)
			}
			if persistedStatus != string(credentials.StatusNeedsReauth) {
				t.Fatalf("persisted status = %q, want needs-reauth", persistedStatus)
			}
		})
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

func TestDoDoesNotRefreshGenerationThatChangedAfter401(t *testing.T) {
	firstManager, secondManager, initial := sharedCredentialManagers(t, credentials.Pro)
	defer initial.Destroy()
	newAccess, newRefresh, newID := token(t), token(t), token(t)
	var refreshCalls atomic.Int32
	refresher := New(firstManager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		refreshCalls.Add(1)
		return successResponse(t), nil
	})}, "https://oauth.test/token")
	var sends atomic.Int32
	response, err := refresher.Do(context.Background(), credentials.Pro, func(_ context.Context, credential *credentials.Credential) (*http.Response, error) {
		if sends.Add(1) == 1 {
			updated, updateErr := secondManager.UpdateTokens(
				context.Background(), credentials.Pro, credential.Generation,
				[]byte(newAccess), []byte(newRefresh), []byte(newID),
			)
			if updateErr != nil {
				t.Fatal(updateErr)
			}
			updated.Destroy()
			return emptyResponse(http.StatusUnauthorized), nil
		}
		if credential.Generation != initial.Generation+1 || !bytes.Equal(credential.RefreshToken, []byte(newRefresh)) {
			t.Fatal("401 retry did not use the already-rotated credential")
		}
		return emptyResponse(http.StatusOK), nil
	})
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		t.Fatalf("generation-aware 401 retry response=%v err=%v", responseStatus(response), err)
	}
	_ = response.Body.Close()
	if sends.Load() != 2 || refreshCalls.Load() != 0 {
		t.Fatalf("generation-aware retry sends=%d refreshes=%d, want 2/0", sends.Load(), refreshCalls.Load())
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
	secondBody := &trackingBody{Reader: bytes.NewReader(nil)}
	response, err := refresher.Do(context.Background(), credentials.Enterprise, func(context.Context, *credentials.Credential) (*http.Response, error) {
		if sends.Add(1) == 1 {
			return emptyResponse(http.StatusUnauthorized), nil
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: secondBody}, nil
	})
	if err != nil || response.StatusCode != http.StatusUnauthorized || sends.Load() != 2 {
		t.Fatalf("second 401 result status=%v sends=%d err=%v", responseStatus(response), sends.Load(), err)
	}
	if secondBody.closed.Load() {
		t.Fatal("returned second-401 response body was closed before its caller owned it")
	}
	_ = response.Body.Close()
	if !secondBody.closed.Load() {
		t.Fatal("caller could not close returned second-401 response body")
	}
	statuses, err := manager.Statuses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Status != credentials.StatusOK || statuses[1].Status != credentials.StatusNeedsReauth {
		t.Fatal("second Enterprise 401 changed the wrong subscription")
	}
}

func TestDoStaleSecond401CannotQuarantineNewerGeneration(t *testing.T) {
	firstManager, secondManager, initial := sharedCredentialManagers(t, credentials.Pro)
	defer initial.Destroy()
	refresher := New(firstManager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return successResponse(t), nil
	})}, "https://oauth.test/token")
	var sends atomic.Int32
	response, err := refresher.Do(context.Background(), credentials.Pro, func(_ context.Context, credential *credentials.Credential) (*http.Response, error) {
		if sends.Add(1) == 1 {
			return emptyResponse(http.StatusUnauthorized), nil
		}
		updated, updateErr := secondManager.UpdateTokens(
			context.Background(), credentials.Pro, credential.Generation,
			[]byte(token(t)), []byte(token(t)), []byte("x."+token(t)+".y"),
		)
		if updateErr != nil {
			t.Fatal(updateErr)
		}
		updated.Destroy()
		return emptyResponse(http.StatusUnauthorized), nil
	})
	if response != nil || !errors.Is(err, ErrCredentialSuperseded) {
		t.Fatalf("stale second 401 result response=%v err=%v, want superseded credential", responseStatus(response), err)
	}
	after, err := firstManager.Snapshot(context.Background(), credentials.Pro)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Destroy()
	if after.Generation != initial.Generation+2 || after.Status != credentials.StatusOK {
		t.Fatalf("newer generation after stale second 401 = %d/%s, want %d/ok",
			after.Generation, after.Status, initial.Generation+2)
	}
}

func TestPermanentRefreshPropagatesNeedsReauthPersistenceFailure(t *testing.T) {
	for name, blockStateWrite := range map[string]func(t *testing.T, database *store.Store) func(){
		"database closed": func(t *testing.T, database *store.Store) func() {
			if err := database.Close(); err != nil {
				t.Fatal(err)
			}
			return func() {}
		},
		"database locked": holdWriteLock,
	} {
		t.Run(name, func(t *testing.T) {
			manager, database, initial := credentialManager(t, credentials.Pro)
			initial.Destroy()
			responseMarker := token(t)
			var release func()
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				release = blockStateWrite(t, database)
				return jsonResponse(http.StatusBadRequest, map[string]string{
					"error": "invalid_grant", "diagnostic": responseMarker,
				}), nil
			})}
			_, err := New(manager, client, "https://oauth.test/token").Refresh(context.Background(), credentials.Pro)
			if release != nil {
				release()
			}
			if !errors.Is(err, ErrPermanentRefresh) || !errors.Is(err, ErrAuthStatePersistence) {
				t.Fatalf("permanent state-write error = %v", err)
			}
			if bytes.Contains([]byte(err.Error()), []byte(responseMarker)) {
				t.Fatal("state persistence error disclosed OAuth response data")
			}
		})
	}
}

func TestSecond401ClosesBodyAndPropagatesNeedsReauthPersistenceFailure(t *testing.T) {
	manager, database, initial := credentialManager(t, credentials.Pro)
	initial.Destroy()
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return successResponse(t), nil
	})}
	refresher := New(manager, client, "https://oauth.test/token")
	responseMarker := token(t)
	secondBody := &trackingBody{Reader: bytes.NewBufferString(responseMarker)}
	var sends atomic.Int32
	response, err := refresher.Do(context.Background(), credentials.Pro, func(context.Context, *credentials.Credential) (*http.Response, error) {
		if sends.Add(1) == 1 {
			return emptyResponse(http.StatusUnauthorized), nil
		}
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: secondBody}, nil
	})
	if response != nil {
		t.Fatal("second-401 response was returned together with a state persistence error")
	}
	if !errors.Is(err, ErrAuthStatePersistence) {
		t.Fatalf("second-401 state-write error = %v", err)
	}
	if !secondBody.closed.Load() {
		t.Fatal("second-401 body was not closed when returning a persistence error")
	}
	if bytes.Contains([]byte(err.Error()), []byte(responseMarker)) {
		t.Fatal("second-401 persistence error disclosed response data")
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

type trackingBody struct {
	io.Reader
	closed atomic.Bool
}

type contextErrorBody struct {
	ctx     context.Context
	started chan struct{}
	once    sync.Once
	closed  atomic.Bool
}

func (body *contextErrorBody) Read([]byte) (int, error) {
	body.once.Do(func() { close(body.started) })
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (body *contextErrorBody) Close() error {
	body.closed.Store(true)
	return nil
}

type guardedBody struct {
	reader  io.Reader
	readErr error
	reads   atomic.Int32
	closed  atomic.Bool
}

type observedContext struct {
	context.Context
	doneObserved chan struct{}
	once         sync.Once
}

func (ctx *observedContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.doneObserved) })
	return ctx.Context.Done()
}

func (body *trackingBody) Close() error {
	body.closed.Store(true)
	return nil
}

func (body *guardedBody) Read(buffer []byte) (int, error) {
	body.reads.Add(1)
	if body.readErr != nil {
		return 0, body.readErr
	}
	return body.reader.Read(buffer)
}

func (body *guardedBody) Close() error {
	body.closed.Store(true)
	return nil
}

func holdWriteLock(t *testing.T, database *store.Store) func() {
	t.Helper()
	database.SetMaxOpenConns(2)
	locker, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := locker.ExecContext(context.Background(), "PRAGMA busy_timeout = 10"); err != nil {
		_ = locker.Close()
		t.Fatal(err)
	}
	worker, err := database.Conn(context.Background())
	if err != nil {
		_ = locker.Close()
		t.Fatal(err)
	}
	if _, err := worker.ExecContext(context.Background(), "PRAGMA busy_timeout = 10"); err != nil {
		_ = worker.Close()
		_ = locker.Close()
		t.Fatal(err)
	}
	if err := worker.Close(); err != nil {
		_ = locker.Close()
		t.Fatal(err)
	}
	if _, err := locker.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		_ = locker.Close()
		t.Fatal(err)
	}
	return func() {
		_, _ = locker.ExecContext(context.Background(), "ROLLBACK")
		_ = locker.Close()
	}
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

type refreshResult struct {
	credential *credentials.Credential
	err        error
}

func (result refreshResult) destroy() {
	if result.credential != nil {
		result.credential.Destroy()
	}
}

func refreshInto(results chan<- refreshResult, refresher *Refresher, subscription credentials.Subscription) {
	credential, err := refresher.Refresh(context.Background(), subscription)
	results <- refreshResult{credential: credential, err: err}
}

func sharedCredentialManagers(t *testing.T, subscription credentials.Subscription) (*credentials.Manager, *credentials.Manager, *credentials.Credential) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	firstDatabase, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = firstDatabase.Close() })
	firstManager, err := credentials.Open(context.Background(), firstDatabase, dir)
	if err != nil {
		t.Fatal(err)
	}
	document := authDocument(t)
	path := filepath.Join(t.TempDir(), string(subscription)+".json")
	if err := os.WriteFile(path, document, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := firstManager.ImportFile(context.Background(), subscription, path); err != nil {
		t.Fatal(err)
	}
	secondDatabase, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secondDatabase.Close() })
	secondManager, err := credentials.Open(context.Background(), secondDatabase, dir)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := firstManager.Snapshot(context.Background(), subscription)
	if err != nil {
		t.Fatal(err)
	}
	return firstManager, secondManager, initial
}
