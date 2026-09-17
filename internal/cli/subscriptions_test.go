package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/router"
)

const subscriptionsHealthOutput = "name\tstatus\tplan\n" +
	"pro\tok\tpro\n" +
	"enterprise\tneeds-reauth\t-\n" +
	"target\tbreaker\n" +
	"enterprise:gpt-5.5\thalf_open\n" +
	"pro:gpt-5.5\tclosed\n" +
	"pro:gpt-5.6\topen\n"

func TestSubscriptionsHealthPrintsDeterministicProviderAndBreakerTables(t *testing.T) {
	payload := []byte(`{
  "providers": [
    {"name":"enterprise","status":"needs-reauth"},
    {"name":"pro","status":"ok","plan":"pro"}
  ],
  "breakers": {
    "pro:gpt-5.6": {"state":"open","retry_after_ms":1200},
    "pro:gpt-5.5": {"state":"closed"},
    "enterprise:gpt-5.5": {"state":"half_open","half_open_in_flight":1}
  }
}`)
	var stdout, stderr bytes.Buffer

	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
		AuthSnapshot: func(context.Context) ([]byte, error) { return payload, nil },
	})

	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("subscriptions health code=%d stderr=%q", code, stderr.String())
	}
	if got := stdout.String(); got != subscriptionsHealthOutput {
		t.Fatalf("subscriptions health output = %q, want %q", got, subscriptionsHealthOutput)
	}
}

func TestSubscriptionsHealthAcceptsCompactBreakerStateValues(t *testing.T) {
	payload := []byte(`{
  "providers": [
    {"name":"pro","status":"ok","plan":"pro"},
    {"name":"enterprise","status":"needs-reauth"}
  ],
  "breakers": {
    "pro:gpt-5.6": "open",
    "enterprise:gpt-5.5": "half_open",
    "pro:gpt-5.5": "closed"
  }
}`)
	var stdout, stderr bytes.Buffer

	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
		AuthSnapshot: func(context.Context) ([]byte, error) { return payload, nil },
	})

	if code != 0 || stderr.Len() != 0 || stdout.String() != subscriptionsHealthOutput {
		t.Fatalf("compact snapshot code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestSubscriptionsHealthProductionFetchIsLoopbackAndBounded(t *testing.T) {
	var requested atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requested.Store(true)
		if request.Method != http.MethodGet || request.URL.Path != "/providers/auth" {
			t.Errorf("request = %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", request.Header.Get("Accept"))
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{
  "providers":[{"name":"pro","status":"ok","plan":"pro"},{"name":"enterprise","status":"ok","plan":"business"}],
  "breakers":{"pro:gpt-5.5":{"state":"closed"}}
}`)
	}))
	defer server.Close()
	setHealthPort(t, server)
	var stdout, stderr bytes.Buffer

	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{})

	if !requested.Load() || code != 0 || stderr.Len() != 0 {
		t.Fatalf("production fetch requested=%v code=%d stderr=%q", requested.Load(), code, stderr.String())
	}
	want := "name\tstatus\tplan\npro\tok\tpro\nenterprise\tok\tbusiness\ntarget\tbreaker\npro:gpt-5.5\tclosed\n"
	if stdout.String() != want {
		t.Fatalf("production output = %q, want %q", stdout.String(), want)
	}
}

func TestSubscriptionsHealthConsumesRealHandlerBreakerSnapshot(t *testing.T) {
	now := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	breaker, err := router.NewBreaker(router.BreakerOptions{Clock: func() time.Time { return now }, StrikeThreshold: 1})
	if err != nil {
		t.Fatal(err)
	}
	openTarget := router.TargetID("pro:gpt-5.6")
	halfTarget := router.TargetID("enterprise:gpt-5.5")
	for target, retry := range map[router.TargetID]time.Duration{openTarget: time.Hour, halfTarget: time.Second} {
		permit, admitted := breaker.Attempt(target)
		if !admitted {
			t.Fatalf("target %s was not admitted", target)
		}
		if _, struck := breaker.Strike(permit, router.FailureRateLimit, retry); !struck {
			t.Fatalf("target %s was not struck", target)
		}
	}
	now = now.Add(2 * time.Second)
	statuses := health.NewRegistry()
	if err := statuses.Set("pro", "ok", "pro"); err != nil {
		t.Fatal(err)
	}
	if err := statuses.Set("enterprise", "needs-reauth", ""); err != nil {
		t.Fatal(err)
	}
	handler := httpserver.NewHandlerWithOptions(statuses, 1024, httpserver.HandlerOptions{
		BreakerSnapshot: breaker.Snapshot,
		BreakerTargets:  []router.TargetID{openTarget, halfTarget, "pro:gpt-5.5"},
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	setHealthPort(t, server)
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{})
	if code != 0 || stderr.Len() != 0 || stdout.String() != subscriptionsHealthOutput {
		t.Fatalf("real handler health code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestSubscriptionsHealthSnapshotFetcherReceivesBoundedContext(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
		AuthSnapshot: func(ctx context.Context) ([]byte, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 6*time.Second {
				t.Fatalf("snapshot deadline = %v, ok=%v", deadline, ok)
			}
			return []byte(`{
  "providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}],
  "breakers":{}
}`), nil
		},
	})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("bounded snapshot code=%d stderr=%q", code, stderr.String())
	}
}

func TestSubscriptionsHealthProductionFetchRefusesRedirectsDespiteInjectedClient(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		redirected.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{
  "providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}],
  "breakers":{}
}`)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+"/providers/auth?secret=bearer-token", http.StatusFound)
	}))
	defer source.Close()
	setHealthPort(t, source)

	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
		HTTPClient: http.DefaultClient,
	})

	if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
		t.Fatalf("redirect code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := redirected.Load(); got != 0 {
		t.Fatalf("redirect target calls = %d, want 0", got)
	}
}

func TestSubscriptionsHealthProductionFetchBypassesProxyDespiteInjectedClient(t *testing.T) {
	actual := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{
  "providers":[{"name":"pro","status":"ok","plan":"pro"},{"name":"enterprise","status":"ok","plan":"business"}],
  "breakers":{}
}`)
	}))
	defer actual.Close()
	setHealthPort(t, actual)

	var proxyCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		proxyCalls.Add(1)
		http.Error(writer, "secret bearer-token", http.StatusBadGateway)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTP_PROXY", proxy.URL)
	unsafeClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	var stdout, stderr bytes.Buffer
	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
		HTTPClient: unsafeClient,
	})

	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("proxy bypass code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if got := proxyCalls.Load(); got != 0 {
		t.Fatalf("proxy calls = %d, want 0", got)
	}
}

func TestSubscriptionsHealthRejectsWrongArguments(t *testing.T) {
	for _, args := range [][]string{
		{"subscriptions"},
		{"subscriptions", "other"},
		{"subscriptions", "health", "extra"},
	} {
		var stdout, stderr bytes.Buffer
		code := cli.RunWithOptions(context.Background(), args, &stdout, &stderr, cli.Options{})
		if code != 2 || stdout.Len() != 0 || stderr.String() != "usage: codex-proxy subscriptions health\n" {
			t.Fatalf("args=%v code=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestSubscriptionsHealthSnapshotFailuresAreSanitized(t *testing.T) {
	validProviders := `"providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}]`
	tests := []struct {
		name    string
		payload string
		err     error
	}{
		{name: "fetch error", err: errors.New("GET http://secret.invalid bearer-token")},
		{name: "invalid json", payload: `{"providers":[secret bearer-token`},
		{name: "trailing json", payload: `{` + validProviders + `}{"secret":"bearer-token"}`},
		{name: "missing provider", payload: `{"providers":[{"name":"pro","status":"ok"}],"breakers":{}}`},
		{name: "duplicate provider", payload: `{"providers":[{"name":"pro","status":"ok"},{"name":"pro","status":"ok"}],"breakers":{}}`},
		{name: "unknown provider", payload: `{"providers":[{"name":"pro","status":"ok"},{"name":"other","status":"ok"}],"breakers":{}}`},
		{name: "unknown status", payload: `{"providers":[{"name":"pro","status":"broken"},{"name":"enterprise","status":"ok"}],"breakers":{}}`},
		{name: "invalid plan", payload: `{"providers":[{"name":"pro","status":"ok","plan":"safe\\nunsafe"},{"name":"enterprise","status":"ok"}],"breakers":{}}`},
		{name: "invalid target", payload: `{"providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}],"breakers":{"other:gpt-5.5":{"state":"open"}}}`},
		{name: "missing breaker state", payload: `{"providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}],"breakers":{"pro:gpt-5.5":{}}}`},
		{name: "unknown breaker state", payload: `{"providers":[{"name":"pro","status":"ok"},{"name":"enterprise","status":"ok"}],"breakers":{"pro:gpt-5.5":{"state":"surprise"}}}`},
		{name: "oversized", payload: `{"secret":"bearer-token","padding":"` + strings.Repeat("x", 70<<10) + `"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{
				AuthSnapshot: func(context.Context) ([]byte, error) { return []byte(test.payload), test.err },
			})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if strings.Contains(stderr.String(), "secret") || strings.Contains(stderr.String(), "bearer-token") || strings.Contains(stderr.String(), "http://") {
				t.Fatalf("stderr leaked snapshot data: %q", stderr.String())
			}
		})
	}
}

func TestSubscriptionsHealthNon2xxAndCancellationAreSanitized(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		cancel bool
	}{
		{name: "non-2xx", status: http.StatusUnauthorized},
		{name: "canceled", status: http.StatusOK, cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				http.Error(writer, "secret bearer-token response", test.status)
			}))
			defer server.Close()
			setHealthPort(t, server)
			ctx := context.Background()
			if test.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var stdout, stderr bytes.Buffer
			code := cli.RunWithOptions(ctx, []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func setHealthPort(t *testing.T, server *httptest.Server) {
	t.Helper()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PORT", port)
}
