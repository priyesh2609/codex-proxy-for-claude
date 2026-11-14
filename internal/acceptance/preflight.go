package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/httpserver"
)

type RuntimeState struct {
	StartupID   string
	ProRPMLimit int
	ProRPMUsed  int
}

// ProbeRuntime obtains the non-secret, loopback-only facts that arm a live
// acceptance run. It owns a fresh transport and performs exactly one GET.
func ProbeRuntime(ctx context.Context, baseURL string, limits Limits) (RuntimeState, error) {
	parsed, err := parseLoopbackBaseURL(baseURL)
	if err != nil || !validLimits(limits) {
		return RuntimeState{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: "preflight"}
	}
	transport := newTransport(limits)
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errRedirectRefused
		},
	}
	requestContext, cancel := context.WithTimeout(ctx, limits.RequestTimeout)
	defer cancel()
	endpoint := *parsed
	endpoint.Path = "/health"
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return RuntimeState{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: "preflight"}
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, errRedirectRefused) {
			return RuntimeState{}, &AcceptanceError{code: ErrorRedirect, scenario: "preflight"}
		}
		return RuntimeState{}, contextOrTransportError("preflight", 0, requestContext, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return RuntimeState{}, &AcceptanceError{code: ErrorRedirect, scenario: "preflight"}
	}
	if response.StatusCode != http.StatusOK {
		return RuntimeState{}, &AcceptanceError{code: ErrorHTTPStatus, scenario: "preflight"}
	}
	startupValues := response.Header.Values(httpserver.StartupIDHeader)
	limitValues := response.Header.Values(httpserver.ProRPMLimitHeader)
	usedValues := response.Header.Values(httpserver.ProRPMUsedHeader)
	if len(startupValues) != 1 || !validStartupID(startupValues[0]) || len(limitValues) != 1 || len(usedValues) != 1 {
		return RuntimeState{}, &AcceptanceError{code: ErrorEvidence, scenario: "preflight"}
	}
	limit, limitOK := parseNonNegativeDecimal(limitValues[0])
	used, usedOK := parseNonNegativeDecimal(usedValues[0])
	if !limitOK || !usedOK {
		return RuntimeState{}, &AcceptanceError{code: ErrorEvidence, scenario: "preflight"}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limits.MaxBodyBytes+1))
	if err != nil || int64(len(body)) > limits.MaxBodyBytes {
		return RuntimeState{}, &AcceptanceError{code: ErrorResponse, scenario: "preflight"}
	}
	// The liveness body is exactly {"ok":true,"startup_id":"<32 hex>"}, and
	// its startup ID must equal the header's: a controller can then never
	// arm against a different loopback process than the one that answered.
	var health struct {
		OK        bool    `json:"ok"`
		StartupID *string `json:"startup_id"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&health); err != nil || !health.OK || decoder.Decode(&struct{}{}) != io.EOF {
		return RuntimeState{}, &AcceptanceError{code: ErrorResponse, scenario: "preflight"}
	}
	if health.StartupID == nil || !httpserver.ValidStartupID(*health.StartupID) || *health.StartupID != startupValues[0] {
		return RuntimeState{}, &AcceptanceError{code: ErrorEvidence, scenario: "preflight"}
	}
	return RuntimeState{StartupID: startupValues[0], ProRPMLimit: limit, ProRPMUsed: used}, nil
}

func newTransport(limits Limits) *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: limits.ResponseHeaderTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           2,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    limits.ResponseHeaderTimeout,
		ResponseHeaderTimeout:  limits.ResponseHeaderTimeout,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: limits.MaxResponseHeaderBytes,
		DisableCompression:     true,
	}
}

func parseLoopbackBaseURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("invalid base URL")
	}
	host := parsed.Hostname()
	address := net.ParseIP(host)
	if address == nil || !address.IsLoopback() {
		return nil, errors.New("base URL is not local")
	}
	return parsed, nil
}

func parseNonNegativeDecimal(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for _, character := range raw {
		if character < '0' || character > '9' {
			return 0, false
		}
	}
	value, err := strconv.Atoi(raw)
	return value, err == nil && value >= 0
}
