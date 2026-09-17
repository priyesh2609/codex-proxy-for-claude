package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/cli"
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
	t.Setenv("PORT", "14321")
	var requested bool
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requested = true
		if request.Method != http.MethodGet || request.URL.String() != "http://127.0.0.1:14321/providers/auth" {
			t.Fatalf("request = %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Accept") != "application/json" {
			t.Fatalf("Accept = %q", request.Header.Get("Accept"))
		}
		deadline, ok := request.Context().Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 6*time.Second {
			t.Fatalf("request deadline = %v, ok=%v", deadline, ok)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{
  "providers":[{"name":"pro","status":"ok","plan":"pro"},{"name":"enterprise","status":"ok","plan":"business"}],
  "breakers":{"pro:gpt-5.5":{"state":"closed"}}
}`)),
		}, nil
	})}
	var stdout, stderr bytes.Buffer

	code := cli.RunWithOptions(context.Background(), []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{HTTPClient: client})

	if !requested || code != 0 || stderr.Len() != 0 {
		t.Fatalf("production fetch requested=%v code=%d stderr=%q", requested, code, stderr.String())
	}
	want := "name\tstatus\tplan\npro\tok\tpro\nenterprise\tok\tbusiness\ntarget\tbreaker\npro:gpt-5.5\tclosed\n"
	if stdout.String() != want {
		t.Fatalf("production output = %q, want %q", stdout.String(), want)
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
		{name: "canceled", cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				if err := request.Context().Err(); err != nil {
					return nil, errors.New("secret upstream: " + err.Error())
				}
				return &http.Response{
					StatusCode: test.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("secret bearer-token response")),
				}, nil
			})}
			var stdout, stderr bytes.Buffer
			code := cli.RunWithOptions(ctx, []string{"subscriptions", "health"}, &stdout, &stderr, cli.Options{HTTPClient: client})
			if code != 1 || stdout.Len() != 0 || stderr.String() != "subscriptions health: snapshot unavailable\n" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}
