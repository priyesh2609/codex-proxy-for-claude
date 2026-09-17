package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultHealthTimeout   = 5 * time.Second
	maxHealthSnapshotBytes = 64 << 10
)

// providerAuthSnapshot is the GET /providers/auth integration contract. The
// server supplies its live router breaker states; this CLI never constructs a
// local breaker snapshot.
type providerAuthSnapshot struct {
	Providers []providerHealth           `json:"providers"`
	Breakers  map[string]breakerSnapshot `json:"breakers"`
}

type providerHealth struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Plan   string `json:"plan,omitempty"`
}

// breakerSnapshot accepts the preferred object form {"state":"open", ...}
// and the compact string form "open" so the CLI remains compatible while the
// server's additive diagnostic fields evolve.
type breakerSnapshot struct {
	State string
}

func (snapshot *breakerSnapshot) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.New("missing breaker state")
	}
	if data[0] == '"' {
		return json.Unmarshal(data, &snapshot.State)
	}
	var object struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	snapshot.State = object.State
	return nil
}

func runSubscriptions(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	if len(args) != 1 || args[0] != "health" {
		fmt.Fprintln(stderr, "usage: codex-proxy subscriptions health")
		return 2
	}

	requestContext, cancel := context.WithTimeout(ctx, defaultHealthTimeout)
	defer cancel()
	fetch := options.AuthSnapshot
	if fetch == nil {
		fetch = func(ctx context.Context) ([]byte, error) {
			return fetchAuthSnapshot(ctx)
		}
	}
	payload, err := fetch(requestContext)
	if err != nil || len(payload) > maxHealthSnapshotBytes {
		fmt.Fprintln(stderr, "subscriptions health: snapshot unavailable")
		return 1
	}
	snapshot, err := parseAuthSnapshot(payload)
	if err != nil {
		fmt.Fprintln(stderr, "subscriptions health: snapshot unavailable")
		return 1
	}

	fmt.Fprintln(stdout, "name\tstatus\tplan")
	providers := make(map[string]providerHealth, len(snapshot.Providers))
	for _, provider := range snapshot.Providers {
		providers[provider.Name] = provider
	}
	for _, name := range []string{"pro", "enterprise"} {
		provider := providers[name]
		fmt.Fprintf(stdout, "%s\t%s\t%s\n", provider.Name, provider.Status, masked(provider.Plan))
	}
	fmt.Fprintln(stdout, "target\tbreaker")
	targets := make([]string, 0, len(snapshot.Breakers))
	for target := range snapshot.Breakers {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	for _, target := range targets {
		fmt.Fprintf(stdout, "%s\t%s\n", target, snapshot.Breakers[target].State)
	}
	return 0
}

func fetchAuthSnapshot(ctx context.Context) ([]byte, error) {
	port := envOrDefault("PORT", "10001")
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return nil, errors.New("invalid port")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/providers/auth", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = defaultHealthTimeout
	transport.MaxResponseHeaderBytes = maxHealthSnapshotBytes
	client := &http.Client{
		Transport: transport,
		Timeout:   defaultHealthTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer transport.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, errors.New("unexpected status")
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxHealthSnapshotBytes+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxHealthSnapshotBytes {
		return nil, errors.New("snapshot too large")
	}
	return payload, nil
}

func parseAuthSnapshot(payload []byte) (providerAuthSnapshot, error) {
	var snapshot providerAuthSnapshot
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&snapshot); err != nil {
		return providerAuthSnapshot{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return providerAuthSnapshot{}, errors.New("trailing snapshot data")
	}
	if len(snapshot.Providers) != 2 || snapshot.Breakers == nil {
		return providerAuthSnapshot{}, errors.New("invalid snapshot shape")
	}
	seen := make(map[string]bool, 2)
	for _, provider := range snapshot.Providers {
		if !validSubscription(provider.Name) || seen[provider.Name] || !validAuthStatus(provider.Status) || !safeSnapshotIdentifier(provider.Plan, true) {
			return providerAuthSnapshot{}, errors.New("invalid provider")
		}
		seen[provider.Name] = true
	}
	if !seen["pro"] || !seen["enterprise"] {
		return providerAuthSnapshot{}, errors.New("missing provider")
	}
	for target, breaker := range snapshot.Breakers {
		subscription, model, ok := strings.Cut(target, ":")
		if !ok || !validSubscription(subscription) || strings.Contains(model, ":") || !safeSnapshotIdentifier(model, false) || !validBreakerState(breaker.State) {
			return providerAuthSnapshot{}, errors.New("invalid breaker")
		}
	}
	return snapshot, nil
}

func validAuthStatus(status string) bool {
	return status == "pending" || status == "ok" || status == "needs-reauth" || status == "unknown"
}

func validBreakerState(state string) bool {
	return state == "closed" || state == "open" || state == "half_open"
}

func safeSnapshotIdentifier(value string, optional bool) bool {
	if value == "" {
		return optional
	}
	if len(value) > 128 {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}
