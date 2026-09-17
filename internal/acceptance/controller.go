// Package acceptance provides deliberately non-retrying, bounded live probes
// for the final local proxy acceptance run. It is not part of the public CLI.
package acceptance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/httpserver"
)

const (
	subscriptionHeader       = "X-Codex-Proxy-Subscription"
	upstreamAttemptsHeader   = "X-Codex-Proxy-Upstream-Attempts"
	startupIDHeader          = httpserver.StartupIDHeader
	claudeSessionHeader      = "X-Claude-Code-Session-ID"
	enterpriseSessionID      = "00000000-0000-4000-8000-000000000001"
	overflowSessionID        = "00000000-0000-4000-8000-000000000002"
	enterpriseRetrySessionID = "00000000-0000-4000-8000-000000000003"
	proDiagnosticSessionID   = "00000000-0000-4000-8000-000000000004"
)

type Limits struct {
	RequestTimeout         time.Duration
	ResponseHeaderTimeout  time.Duration
	MaxResponseHeaderBytes int64
	MaxBodyBytes           int64
	MaxSSELineBytes        int
	MaxSSEFrames           int
}

func DefaultLimits() Limits {
	return Limits{
		RequestTimeout:         90 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		MaxBodyBytes:           2 << 20,
		MaxSSELineBytes:        256 << 10,
		MaxSSEFrames:           20_000,
	}
}

type Config struct {
	BaseURL   string `json:"-"`
	APIKey    string `json:"-"`
	StartupID string `json:"-"`
	Limits    Limits `json:"limits"`
}

func (Config) String() string          { return "acceptance.Config{BaseURL:[configured] APIKey:[redacted]}" }
func (config Config) GoString() string { return config.String() }
func (config Config) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		BaseURL   string `json:"base_url"`
		APIKey    string `json:"api_key"`
		StartupID string `json:"startup_id"`
		Limits    Limits `json:"limits"`
	}{"[configured]", "[redacted]", "[configured]", config.Limits})
}

type ErrorCode string

const (
	ErrorInvalidConfiguration ErrorCode = "invalid_configuration"
	ErrorAlreadyRun           ErrorCode = "already_run"
	ErrorCanceled             ErrorCode = "canceled"
	ErrorTimeout              ErrorCode = "timeout"
	ErrorTransport            ErrorCode = "transport_failure"
	ErrorRedirect             ErrorCode = "redirect_refused"
	ErrorHTTPStatus           ErrorCode = "unexpected_http_status"
	ErrorEvidence             ErrorCode = "invalid_evidence_headers"
	ErrorContentType          ErrorCode = "invalid_content_type"
	ErrorStream               ErrorCode = "invalid_stream"
	ErrorResponse             ErrorCode = "invalid_response"
	ErrorEphemeralKey         ErrorCode = "ephemeral_key_failure"
	ErrorArming               ErrorCode = "arming_failure"
)

type AcceptanceError struct {
	code     ErrorCode
	scenario string
	step     int
}

func (err *AcceptanceError) Error() string {
	if err == nil {
		return "acceptance failure"
	}
	if err.step > 0 {
		return fmt.Sprintf("acceptance %s step %d: %s", err.scenario, err.step, err.code)
	}
	return fmt.Sprintf("acceptance %s: %s", err.scenario, err.code)
}

func (err *AcceptanceError) Code() ErrorCode {
	if err == nil {
		return ""
	}
	return err.code
}

type Result struct {
	LocalPOSTs       int      `json:"local_posts"`
	UpstreamAttempts int      `json:"upstream_attempts"`
	Subscriptions    []string `json:"subscriptions"`
}

type Controller struct {
	baseURL   *url.URL
	apiKey    string
	startupID string
	limits    Limits
	client    *http.Client
	transport *http.Transport
	posts     atomic.Int64
	attempts  atomic.Int64
	mu        sync.Mutex
	started   bool
}

var errRedirectRefused = errors.New("acceptance redirect refused")

func New(config Config) (*Controller, error) {
	baseURL, err := validateConfig(config)
	if err != nil {
		return nil, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: "configuration"}
	}
	transport := newTransport(config.Limits)
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errRedirectRefused
		},
	}
	return &Controller{
		baseURL: baseURL, apiKey: config.APIKey, startupID: config.StartupID, limits: config.Limits,
		client: client, transport: transport,
	}, nil
}

func validateConfig(config Config) (*url.URL, error) {
	parsed, err := parseLoopbackBaseURL(config.BaseURL)
	if err != nil {
		return nil, err
	}
	if len(config.APIKey) != 36 || !strings.HasPrefix(config.APIKey, "cdx_") {
		return nil, errors.New("invalid client key")
	}
	decodedKey, decodeErr := base64.RawURLEncoding.DecodeString(config.APIKey[4:])
	validKey := decodeErr == nil && len(decodedKey) == 24
	for index := range decodedKey {
		decodedKey[index] = 0
	}
	if !validKey {
		return nil, errors.New("invalid client key")
	}
	if !validStartupID(config.StartupID) {
		return nil, errors.New("invalid startup ID")
	}
	if !validLimits(config.Limits) {
		return nil, errors.New("invalid limits")
	}
	return parsed, nil
}

func validLimits(limits Limits) bool {
	return !(limits.RequestTimeout <= 0 || limits.ResponseHeaderTimeout <= 0 || limits.MaxResponseHeaderBytes <= 0 ||
		limits.MaxBodyBytes <= 0 || limits.MaxSSELineBytes < 64 || limits.MaxSSEFrames <= 0 ||
		limits.RequestTimeout > 10*time.Minute || limits.ResponseHeaderTimeout > 10*time.Minute ||
		limits.MaxResponseHeaderBytes > 1<<20 || limits.MaxBodyBytes > 64<<20 ||
		limits.MaxSSELineBytes > 2<<20 || limits.MaxSSEFrames > 1_000_000)
}

func validStartupID(value string) bool {
	decoded, err := hex.DecodeString(value)
	valid := err == nil && len(decoded) == 16 && value == strings.ToLower(value)
	for index := range decoded {
		decoded[index] = 0
	}
	return valid
}

func (controller *Controller) Close() {
	if controller == nil {
		return
	}
	controller.transport.CloseIdleConnections()
	controller.apiKey = ""
}

func (controller *Controller) String() string   { return "acceptance.Controller{APIKey:[redacted]}" }
func (controller *Controller) GoString() string { return controller.String() }

func (controller *Controller) begin(scenario string) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.started {
		return &AcceptanceError{code: ErrorAlreadyRun, scenario: scenario}
	}
	controller.started = true
	return nil
}

func (controller *Controller) result(subscriptions []string) Result {
	return Result{
		LocalPOSTs: int(controller.posts.Load()), UpstreamAttempts: int(controller.attempts.Load()),
		Subscriptions: append([]string(nil), subscriptions...),
	}
}

func (controller *Controller) Counts() (localPOSTs, upstreamAttempts int) {
	if controller == nil {
		return 0, 0
	}
	return int(controller.posts.Load()), int(controller.attempts.Load())
}

func (controller *Controller) postStream(ctx context.Context, scenario string, step int, path, expectedSubscription string, body any) (streamResponse, error) {
	if err := ctx.Err(); err != nil {
		return streamResponse{}, contextError(scenario, step, err)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return streamResponse{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenario, step: step}
	}
	requestContext, cancel := context.WithTimeout(ctx, controller.limits.RequestTimeout)
	defer cancel()
	endpoint := *controller.baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + path
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, endpoint.String(), nil)
	if err != nil {
		return streamResponse{}, &AcceptanceError{code: ErrorInvalidConfiguration, scenario: scenario, step: step}
	}
	// Setting Body manually keeps GetBody nil, making this non-idempotent POST
	// ineligible for net/http's transparent retry path.
	request.Body = io.NopCloser(bytes.NewReader(encoded))
	request.ContentLength = int64(len(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("x-api-key", controller.apiKey)
	request.Header.Set(claudeSessionHeader, acceptanceSessionID(scenario))
	request.Header.Set("User-Agent", "codex-proxy-acceptance/1")

	controller.posts.Add(1)
	response, err := controller.client.Do(request)
	if err != nil {
		if errors.Is(err, errRedirectRefused) {
			return streamResponse{}, &AcceptanceError{code: ErrorRedirect, scenario: scenario, step: step}
		}
		return streamResponse{}, contextOrTransportError(scenario, step, requestContext, err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return streamResponse{}, &AcceptanceError{code: ErrorRedirect, scenario: scenario, step: step}
	}
	if response.StatusCode != http.StatusOK {
		return streamResponse{}, &AcceptanceError{code: ErrorHTTPStatus, scenario: scenario, step: step}
	}
	if !singleHeader(response.Header, subscriptionHeader, expectedSubscription) ||
		!singleHeader(response.Header, upstreamAttemptsHeader, "1") ||
		!singleHeader(response.Header, startupIDHeader, controller.startupID) {
		return streamResponse{}, &AcceptanceError{code: ErrorEvidence, scenario: scenario, step: step}
	}
	controller.attempts.Add(1)
	mediaType, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaErr != nil || !strings.EqualFold(mediaType, "text/event-stream") {
		return streamResponse{}, &AcceptanceError{code: ErrorContentType, scenario: scenario, step: step}
	}
	parsed, err := parseStream(response.Body, controller.limits)
	if err != nil {
		return streamResponse{}, contextOrStreamError(scenario, step, requestContext, err)
	}
	return parsed, nil
}

func acceptanceSessionID(scenario string) string {
	if scenario == string(ScenarioEnterprisePinned) {
		return enterpriseSessionID
	}
	if scenario == string(ScenarioEnterprisePinnedRetry) {
		return enterpriseRetrySessionID
	}
	if scenario == proDiagnosticScenario {
		return proDiagnosticSessionID
	}
	return overflowSessionID
}

func singleHeader(header http.Header, name, expected string) bool {
	values := header.Values(name)
	return len(values) == 1 && values[0] == expected
}

func contextError(scenario string, step int, err error) error {
	code := ErrorCanceled
	if errors.Is(err, context.DeadlineExceeded) {
		code = ErrorTimeout
	}
	return &AcceptanceError{code: code, scenario: scenario, step: step}
}

func contextOrTransportError(scenario string, step int, ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return contextError(scenario, step, ctx.Err())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return contextError(scenario, step, err)
	}
	return &AcceptanceError{code: ErrorTransport, scenario: scenario, step: step}
}

func contextOrStreamError(scenario string, step int, ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return contextOrTransportError(scenario, step, ctx, err)
	}
	return &AcceptanceError{code: ErrorStream, scenario: scenario, step: step}
}
