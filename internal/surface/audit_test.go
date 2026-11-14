package surface_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/httpserver"
)

func TestEveryAnthropicAttemptGetsOneFinalAuditRow(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())

	missing := httptest.NewRequest(http.MethodGet, "/anthropic/v1/models", nil)
	missingResponse := httptest.NewRecorder()
	h.handler.ServeHTTP(missingResponse, missing)
	if missingResponse.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status=%d", missingResponse.Code)
	}

	unknown := h.request(http.MethodGet, "/anthropic/v1/unknown", nil)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown status=%d body=%s", unknown.Code, unknown.Body.String())
	}

	var total int
	if err := h.db.QueryRow(`SELECT count(*) FROM request_log`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("request log rows=%d, want one per attempt", total)
	}
	rows, err := h.db.Query(`SELECT status,user,subscription FROM request_log ORDER BY ts,request_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var sawPreAuth, sawPreRoute bool
	for rows.Next() {
		var status int
		var user, subscription sql.NullString
		if err := rows.Scan(&status, &user, &subscription); err != nil {
			t.Fatal(err)
		}
		if status == 401 && !user.Valid && !subscription.Valid {
			sawPreAuth = true
		}
		if status == 404 && user.String == "operator" && !subscription.Valid {
			sawPreRoute = true
		}
	}
	if !sawPreAuth || !sawPreRoute {
		t.Fatalf("pre-auth=%t pre-route=%t", sawPreAuth, sawPreRoute)
	}
}

func TestProtectedBodyLimitRunsAfterKeyAndReturnsNativeEnvelope(t *testing.T) {
	cfg := testConfig()
	cfg.Settings.MaxRequestBody = 8
	h := newHarness(t, cfg, testCatalogs())
	request := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", bytes.NewBufferString(strings.Repeat("x", 9)))
	request.Header.Set(httpserver.LocalKeyHeader, h.token)
	request.Header.Set("content-type", "application/json")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("response=%d %s", response.Code, response.Body.String())
	}
	var user string
	var subscription sql.NullString
	if err := h.db.QueryRow(`SELECT user,subscription FROM request_log`).Scan(&user, &subscription); err != nil {
		t.Fatal(err)
	}
	if user != "operator" || subscription.Valid {
		t.Fatalf("audit user=%q subscription=%#v", user, subscription)
	}
}

func TestPinnedModelAuditRetainsProxySubscriptionIdentity(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	response := h.request(http.MethodGet, "/s/enterprise/anthropic/v1/models", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d", response.Code)
	}
	var subscription string
	if err := h.db.QueryRow(`SELECT subscription FROM request_log`).Scan(&subscription); err != nil {
		t.Fatal(err)
	}
	if subscription != string(credentials.Enterprise) {
		t.Fatalf("subscription=%q", subscription)
	}
}

type cancelingBody struct {
	cancel context.CancelFunc
}

func (body *cancelingBody) Read([]byte) (int, error) {
	body.cancel()
	return 0, context.Canceled
}

func (*cancelingBody) Close() error { return nil }

var _ io.ReadCloser = (*cancelingBody)(nil)

func TestCanceledBodyReadIsClient499AndRetainsPinnedSubscription(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/s/enterprise/anthropic/v1/messages", nil).WithContext(ctx)
	request.Body = &cancelingBody{cancel: cancel}
	request.Header.Set("x-api-key", h.token)
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != 499 || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("response=%d ctx=%v body=%s", response.Code, ctx.Err(), response.Body.String())
	}
	var status int
	var origin, subscription string
	if err := h.db.QueryRow(`SELECT status,origin,subscription FROM request_log`).Scan(&status, &origin, &subscription); err != nil {
		t.Fatal(err)
	}
	if status != 499 || origin != "client" || subscription != "enterprise" {
		t.Fatalf("audit status=%d origin=%q subscription=%q", status, origin, subscription)
	}
}

func TestPinnedInvalidJSONAuditRetainsPathSubscription(t *testing.T) {
	h := newHarness(t, testConfig(), testCatalogs())
	response := h.request(http.MethodPost, "/s/enterprise/anthropic/v1/messages", []byte(`{"model":`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var subscription string
	if err := h.db.QueryRow(`SELECT subscription FROM request_log`).Scan(&subscription); err != nil {
		t.Fatal(err)
	}
	if subscription != "enterprise" {
		t.Fatalf("subscription=%q", subscription)
	}
}
