package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/oauth"
)

const (
	ResponsesURL = "https://chatgpt.com/backend-api/codex/responses"
	CatalogURL   = "https://chatgpt.com/backend-api/codex/models?client_version=0.152.1"
	Originator   = "codex_cli_rs"
	UserAgent    = "codex_cli_rs/0.152.1"
	Version      = "0.152.1"

	// A Responses response.completed event can echo the request's instructions
	// and tool definitions in one SSE data line. Claude Code compaction requests
	// can carry hundreds of tool schemas, so the per-line and per-frame bounds
	// must exceed the proxy's 10 MiB default inbound-request bound while still
	// leaving a separate aggregate cap for deltas plus the terminal response.
	MaxLineBytes  = 16 << 20
	MaxFrameBytes = 16 << 20
	MaxBodyBytes  = 32 << 20

	ErrorAuth              = "auth"
	ErrorRateLimit         = "rate_limit"
	ErrorUpstream4xx       = "upstream_4xx"
	ErrorUpstream5xx       = "upstream_5xx"
	ErrorMalformedStream   = "malformed_stream"
	ErrorTransport         = "transport"
	ErrorCredentialChanged = "credential_changed"

	maxErrorBodyBytes = 64 << 10
	maxRetrySeconds   = int64(1<<63-1) / int64(time.Second)

	upstreamDialTimeout           = 30 * time.Second
	upstreamKeepAlive             = 30 * time.Second
	upstreamTLSHandshakeTimeout   = 10 * time.Second
	upstreamResponseHeaderTimeout = 30 * time.Second
	upstreamExpectContinueTimeout = 1 * time.Second
	upstreamIdleConnTimeout       = 90 * time.Second
)

type Frame struct {
	Event string
	Data  []byte
}

type ProviderError struct {
	StatusCode int
	Kind       string
	RetryAfter time.Duration
	// Message is populated only for a small allowlist of bounded provider
	// capability/context errors. Error deliberately never includes it.
	Message string
	// Type and Code are populated only from bounded identifier-shaped provider
	// fields. Error deliberately never includes them.
	Type string
	Code string
	// Param is populated only for a bounded field-path-shaped provider value.
	Param string
	// Usage contains only validated numeric provider accounting. It is set
	// when a failed response includes a non-null usage object.
	Usage        canonical.ProviderUsage
	UsagePresent bool
}

func (e *ProviderError) Error() string {
	if e == nil {
		return "provider error"
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("provider %s error (status %d)", e.Kind, e.StatusCode)
	}
	return fmt.Sprintf("provider %s error", e.Kind)
}

type ResponsesRequest struct {
	SessionID string
	Body      []byte
	// OnAttempt is invoked immediately before each actual Responses POST. It
	// is local instrumentation only and is never serialized or sent upstream.
	OnAttempt func()
}

type ClientOptions struct {
	// HTTPClient supplies timeout and transport settings. A standard
	// *http.Transport is cloned; callers injecting a custom RoundTripper own it
	// and must not share mutable transport state between subscriptions.
	HTTPClient *http.Client
	Catalog    *Catalog
	Health     *health.Registry
	SessionID  func() string
	Now        func() time.Time
}

type Client struct {
	subscription credentials.Subscription
	refresher    *oauth.Refresher
	httpClient   *http.Client
	catalog      *Catalog
	health       *health.Registry
	sessionID    func() string
	now          func() time.Time
}

func NewClient(subscription credentials.Subscription, refresher *oauth.Refresher, options ClientOptions) (*Client, error) {
	if !validSubscription(subscription) {
		return nil, errors.New("unsupported client subscription")
	}
	if refresher == nil {
		return nil, errors.New("OAuth refresher unavailable")
	}
	httpClient, err := isolatedHTTPClient(options.HTTPClient)
	if err != nil {
		return nil, err
	}
	sessionID := options.SessionID
	if sessionID == nil {
		sessionID = generatedSessionID
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Client{
		subscription: subscription,
		refresher:    refresher,
		httpClient:   httpClient,
		catalog:      options.Catalog,
		health:       options.Health,
		sessionID:    sessionID,
		now:          now,
	}, nil
}

func isolatedHTTPClient(source *http.Client) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, errors.New("create subscription cookie jar")
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var transport http.RoundTripper
	if source != nil {
		client.Timeout = source.Timeout
		transport = source.Transport
		if standard, ok := transport.(*http.Transport); ok {
			clone := standard.Clone()
			applyUpstreamTransportBounds(clone)
			transport = clone
		}
	}
	if transport == nil {
		transport = defaultUpstreamTransport()
	}
	client.Transport = cookieStrippingTransport{next: transport}
	return client, nil
}

func defaultUpstreamTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: upstreamKeepAlive}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       upstreamIdleConnTimeout,
		TLSHandshakeTimeout:   upstreamTLSHandshakeTimeout,
		ResponseHeaderTimeout: upstreamResponseHeaderTimeout,
		ExpectContinueTimeout: upstreamExpectContinueTimeout,
	}
}

func applyUpstreamTransportBounds(transport *http.Transport) {
	if transport.DialContext == nil {
		dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: upstreamKeepAlive}
		transport.DialContext = dialer.DialContext
	}
	transport.TLSHandshakeTimeout = boundedUpstreamDuration(transport.TLSHandshakeTimeout, upstreamTLSHandshakeTimeout)
	transport.ResponseHeaderTimeout = boundedUpstreamDuration(transport.ResponseHeaderTimeout, upstreamResponseHeaderTimeout)
	transport.ExpectContinueTimeout = boundedUpstreamDuration(transport.ExpectContinueTimeout, upstreamExpectContinueTimeout)
	transport.IdleConnTimeout = boundedUpstreamDuration(transport.IdleConnTimeout, upstreamIdleConnTimeout)
}

func boundedUpstreamDuration(value, maximum time.Duration) time.Duration {
	if value <= 0 || value > maximum {
		return maximum
	}
	return value
}

type cookieStrippingTransport struct{ next http.RoundTripper }

func (transport cookieStrippingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	requestCopy := request.Clone(request.Context())
	requestCopy.Header = request.Header.Clone()
	requestCopy.Header.Del("Cookie")
	return transport.next.RoundTrip(requestCopy)
}

func (transport cookieStrippingTransport) CloseIdleConnections() {
	if closer, ok := transport.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (c *Client) StreamResponses(ctx context.Context, request ResponsesRequest) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body := append([]byte(nil), request.Body...)
	if len(body) == 0 || !json.Valid(body) {
		return nil, errors.New("responses request body must be valid JSON")
	}
	sessionID := request.SessionID
	if sessionID == "" {
		sessionID = c.sessionID()
	}
	response, err := c.refresher.Do(ctx, c.subscription, func(attemptCtx context.Context, credential *credentials.Credential) (*http.Response, error) {
		return c.do(attemptCtx, http.MethodPost, ResponsesURL, sessionID, body, credential, true, request.OnAttempt)
	})
	zero(body)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if durableAuthFailure(err) {
			c.markRuntimeNeedsReauth()
		}
		return nil, classifyOperationError(err)
	}
	if response == nil {
		return nil, &ProviderError{Kind: ErrorTransport}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusUnauthorized {
			c.markRuntimeNeedsReauth()
		}
		details := readProviderErrorDetails(response.Body)
		errorValue := classifyResponseError(response.StatusCode, response.Header, c.now())
		var provider *ProviderError
		if errors.As(errorValue, &provider) {
			provider.Message = details.message
			provider.Type = details.errorType
			provider.Code = details.code
			provider.Param = details.param
			provider.Usage = details.usage
			provider.UsagePresent = details.usagePresent
		}
		return nil, errorValue
	}
	return newStream(ctx, response.Body)
}

func (c *Client) RefreshCatalog(ctx context.Context) ([]Model, error) {
	sessionID := c.sessionID()
	response, err := c.refresher.Do(ctx, c.subscription, func(attemptCtx context.Context, credential *credentials.Credential) (*http.Response, error) {
		return c.do(attemptCtx, http.MethodGet, CatalogURL, sessionID, nil, credential, false, nil)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if durableAuthFailure(err) {
			c.markRuntimeNeedsReauth()
		}
		return nil, classifyOperationError(err)
	}
	if response == nil {
		return nil, &ProviderError{Kind: ErrorTransport}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusUnauthorized {
			c.markRuntimeNeedsReauth()
		}
		discardBounded(response.Body)
		return nil, classifyResponseError(response.StatusCode, response.Header, c.now())
	}
	defer response.Body.Close()
	models, err := ParseCatalog(response.Body)
	if err != nil {
		return nil, &ProviderError{Kind: ErrorMalformedStream}
	}
	if c.catalog != nil {
		if err := c.catalog.Replace(ctx, c.subscription, models, c.now()); err != nil {
			return nil, errors.New("persist model catalog")
		}
	}
	return append([]Model(nil), models...), nil
}

func (c *Client) Catalog() []Model {
	if c.catalog == nil {
		return nil
	}
	return c.catalog.Models(c.subscription)
}

func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}

func (c *Client) markRuntimeNeedsReauth() {
	if c.health == nil {
		return
	}
	plan := ""
	for _, status := range c.health.All() {
		if status.Name == string(c.subscription) {
			plan = status.Plan
			break
		}
	}
	_ = c.health.Set(string(c.subscription), credentials.StatusNeedsReauth, plan)
}

func durableAuthFailure(err error) bool {
	return errors.Is(err, oauth.ErrPermanentRefresh) && !errors.Is(err, oauth.ErrAuthStatePersistence)
}

func (c *Client) do(ctx context.Context, method, endpoint, sessionID string, body []byte, credential *credentials.Credential, contentType bool, onAttempt func()) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, errors.New("build upstream request")
	}
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("Authorization", "Bearer "+string(credential.AccessToken))
	request.Header.Set("chatgpt-account-id", string(credential.AccountID))
	request.Header.Set("originator", Originator)
	request.Header.Set("session-id", sessionID)
	request.Header.Set("thread-id", sessionID)
	request.Header.Set("User-Agent", UserAgent)
	request.Header.Set("version", Version)
	if contentType {
		request.Header.Set("Accept", "text/event-stream")
		request.Header.Set("Content-Type", "application/json")
	} else {
		request.Header.Set("Accept", "application/json")
	}
	if method == http.MethodPost && onAttempt != nil {
		onAttempt()
	}
	response, err := c.httpClient.Do(request)
	scrubIdentityHeaders(request.Header)
	if response != nil && response.Request != nil {
		scrubIdentityHeaders(response.Request.Header)
	}
	if err != nil {
		if response != nil {
			discardBounded(response.Body)
		}
		return nil, errors.New("upstream transport failed")
	}
	return response, nil
}

func scrubIdentityHeaders(headers http.Header) {
	if headers == nil {
		return
	}
	headers.Del("Authorization")
	headers.Del("chatgpt-account-id")
}

func generatedSessionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

func classifyResponseError(status int, headers http.Header, now time.Time) error {
	kind := ErrorUpstream4xx
	switch {
	case status == http.StatusUnauthorized:
		kind = ErrorAuth
	case status == http.StatusTooManyRequests:
		kind = ErrorRateLimit
	case status >= 500:
		kind = ErrorUpstream5xx
	case status < 400:
		kind = ErrorTransport
	}
	errorValue := &ProviderError{StatusCode: status, Kind: kind}
	if status == http.StatusTooManyRequests {
		errorValue.RetryAfter = retryAfter(headers, now)
	}
	return errorValue
}

func classifyOperationError(err error) error {
	if errors.Is(err, oauth.ErrCredentialSuperseded) {
		return &ProviderError{Kind: ErrorCredentialChanged}
	}
	if errors.Is(err, oauth.ErrPermanentRefresh) || errors.Is(err, credentials.ErrNotImported) {
		return &ProviderError{StatusCode: http.StatusUnauthorized, Kind: ErrorAuth}
	}
	return &ProviderError{Kind: ErrorTransport}
}

func retryAfter(headers http.Header, now time.Time) time.Duration {
	if value := strings.TrimSpace(headers.Get("Retry-After")); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= maxRetrySeconds {
			return time.Duration(seconds) * time.Second
		}
		if when, err := http.ParseTime(value); err == nil && when.After(now) {
			return when.Sub(now)
		}
	}
	var earliest time.Duration
	for name, values := range headers {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "x-codex-") || !strings.HasSuffix(lower, "-reset-at") {
			continue
		}
		for _, value := range values {
			seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				continue
			}
			delta := time.Unix(seconds, 0).Sub(now)
			if delta > 0 && (earliest == 0 || delta < earliest) {
				earliest = delta
			}
		}
	}
	if earliest > 0 {
		return earliest
	}
	return 5 * time.Second
}

func discardBounded(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxErrorBodyBytes))
	_ = body.Close()
}

type providerErrorDetails struct {
	message      string
	errorType    string
	code         string
	param        string
	usage        canonical.ProviderUsage
	usagePresent bool
}

func readProviderErrorDetails(body io.ReadCloser) providerErrorDetails {
	if body == nil {
		return providerErrorDetails{}
	}
	data, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes+1))
	_ = body.Close()
	if err != nil || len(data) > maxErrorBodyBytes {
		zero(data)
		return providerErrorDetails{}
	}
	defer zero(data)
	return parseProviderErrorDetails(data)
}

func parseProviderErrorDetails(data []byte) providerErrorDetails {
	var envelope struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
		Param   string `json:"param"`
		Error   struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    string          `json:"code"`
			Param   string          `json:"param"`
			Usage   json.RawMessage `json:"usage"`
		} `json:"error"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return providerErrorDetails{}
	}
	details := providerErrorDetails{
		errorType: safeProviderIdentifier(envelope.Error.Type),
		code:      safeProviderIdentifier(envelope.Error.Code),
		param:     safeProviderParameter(envelope.Error.Param),
	}
	if details.errorType == "" {
		details.errorType = safeProviderIdentifier(envelope.Type)
	}
	if details.code == "" {
		details.code = safeProviderIdentifier(envelope.Code)
	}
	if details.param == "" {
		details.param = safeProviderParameter(envelope.Param)
	}
	message := strings.TrimSpace(envelope.Error.Message)
	if message == "" {
		message = strings.TrimSpace(envelope.Message)
	}
	if details.code == "missing_required_parameter" && details.param != "" {
		details.message = "Missing required parameter: '" + details.param + "'."
	} else if safeProviderDetail(message) {
		details.message = message
	}
	usage := envelope.Usage
	if !providerUsageSupplied(usage) {
		usage = envelope.Error.Usage
	}
	if parsed, present, err := canonical.ParseProviderUsage(usage); err == nil {
		details.usage, details.usagePresent = parsed, present
	}
	return details
}

func providerUsageSupplied(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// ClassifyFailureEvent maps a provider failure delivered inside an HTTP 200
// Responses stream. Unknown failures fail closed as request rejections so an
// overflow alias cannot spend a sibling subscription without an explicit
// retryable provider signal.
func ClassifyFailureEvent(event string, payload []byte) error {
	if event != "response.failed" && event != "error" {
		return nil
	}

	var envelope struct {
		Error json.RawMessage `json:"error"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return &ProviderError{Kind: ErrorMalformedStream}
	}
	var errorPayload, usagePayload json.RawMessage
	if event == "response.failed" {
		response, err := terminalResponse(payload)
		if err != nil {
			return err
		}
		var failed struct {
			Error json.RawMessage `json:"error"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(response, &failed) != nil {
			return &ProviderError{Kind: ErrorMalformedStream}
		}
		errorPayload = failed.Error
		usagePayload = failed.Usage
	} else {
		errorPayload = envelope.Error
		usagePayload = envelope.Usage
		if !jsonObject(errorPayload) {
			errorPayload = payload
		}
	}
	details := parseProviderErrorDetails(errorPayload)
	usage, usagePresent, usageErr := canonical.ParseProviderUsage(usagePayload)
	if usageErr != nil {
		usage, usagePresent = canonical.ProviderUsage{}, false
	}
	if !usagePresent && details.usagePresent {
		usage, usagePresent = details.usage, true
	}
	if usageLimitEvent(event, payload) {
		return &ProviderError{
			StatusCode: http.StatusTooManyRequests, Kind: ErrorRateLimit, RetryAfter: 5 * time.Second,
			Usage: usage, UsagePresent: usagePresent,
		}
	}
	status, kind := http.StatusBadRequest, ErrorUpstream4xx
	if retryableStreamFailure(details.errorType, details.code) {
		status, kind = http.StatusBadGateway, ErrorUpstream5xx
	}
	return &ProviderError{
		StatusCode:   status,
		Kind:         kind,
		Message:      details.message,
		Type:         details.errorType,
		Code:         details.code,
		Param:        details.param,
		Usage:        usage,
		UsagePresent: usagePresent,
	}
}

func retryableStreamFailure(_ string, code string) bool {
	return strings.EqualFold(code, "upstream_error")
}

func safeProviderIdentifier(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return ""
	}
	lower := strings.ToLower(value)
	for _, forbidden := range []string{"bearer", "authorization", "refresh", "access", "id_token", "cdx", "secret", "eyj"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '_' || character == '-' || character == '.' {
			continue
		}
		return ""
	}
	return value
}

func safeProviderParameter(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 256 {
		return ""
	}
	lower := strings.ToLower(value)
	for _, forbidden := range []string{"bearer", "authorization", "refresh_token", "access_token", "id_token", "api_key", "apikey", "cdx", "secret", "eyj"} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("-_.:[]/", character) {
			continue
		}
		return ""
	}
	return value
}

func safeProviderDetail(message string) bool {
	if message == "" || len(message) > 512 || strings.ContainsAny(message, "\r\n\x00") {
		return false
	}
	lower := strings.ToLower(message)
	for _, forbidden := range []string{"bearer ", "authorization", "refresh_token", "access_token", "id_token", "cdx_", "sk-", "eyj"} {
		if strings.Contains(lower, forbidden) {
			return false
		}
	}
	contextError := strings.Contains(lower, "context window") || strings.Contains(lower, "maximum context length") || strings.Contains(lower, "too many tokens")
	imageError := (strings.Contains(lower, "image input") || strings.Contains(lower, "images")) &&
		(strings.Contains(lower, "not supported") || strings.Contains(lower, "unsupported") || strings.Contains(lower, "does not support"))
	return contextError || imageError
}

type Stream struct {
	ctx        context.Context
	body       io.ReadCloser
	reader     *bufio.Reader
	stopCancel func() bool
	closeOnce  sync.Once
	closed     atomic.Bool
	terminal   bool
	totalBytes int
	frameBytes int
	event      string
	data       []string
	seenItems  map[string]struct{}
}

func newStream(ctx context.Context, body io.ReadCloser) (*Stream, error) {
	if body == nil {
		return nil, &ProviderError{Kind: ErrorTransport}
	}
	stream := &Stream{
		ctx:       ctx,
		body:      body,
		reader:    bufio.NewReaderSize(body, 64<<10),
		seenItems: make(map[string]struct{}),
	}
	stream.stopCancel = context.AfterFunc(ctx, func() { _ = stream.Close() })
	return stream, nil
}

func (s *Stream) Next() (Frame, error) {
	if s.terminal || s.closed.Load() {
		if err := s.ctx.Err(); err != nil {
			return Frame{}, err
		}
		return Frame{}, io.EOF
	}
	for {
		if err := s.ctx.Err(); err != nil {
			_ = s.Close()
			return Frame{}, err
		}
		line, eof, err := s.readLine()
		if err != nil {
			if contextErr := s.ctx.Err(); contextErr != nil {
				return Frame{}, contextErr
			}
			_ = s.Close()
			return Frame{}, err
		}
		if eof && len(line) == 0 {
			if len(s.data) != 0 || s.event != "" || s.frameBytes != 0 {
				frame, frameErr := s.dispatch()
				if frameErr != nil {
					return Frame{}, frameErr
				}
				return frame, nil
			}
			_ = s.Close()
			return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_eof_before_terminal"}
		}
		content := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		if content == "" {
			if len(s.data) == 0 {
				s.event = ""
				s.frameBytes = 0
				if eof {
					_ = s.Close()
					return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_eof_before_terminal"}
				}
				continue
			}
			frame, frameErr := s.dispatch()
			if frameErr != nil {
				return Frame{}, frameErr
			}
			return frame, nil
		}
		if strings.HasPrefix(content, ":") {
			if eof {
				_ = s.Close()
				return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_eof_before_terminal"}
			}
			continue
		}
		key, value, found := strings.Cut(content, ":")
		if !found {
			_ = s.Close()
			return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_invalid_field"}
		}
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "event":
			if s.event != "" {
				_ = s.Close()
				return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_duplicate_event_field"}
			}
			s.event = value
		case "data":
			s.data = append(s.data, value)
		case "id", "retry":
		default:
			_ = s.Close()
			return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_invalid_field"}
		}
		if eof {
			if len(s.data) == 0 {
				_ = s.Close()
				return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_eof_before_terminal"}
			}
			frame, frameErr := s.dispatch()
			if frameErr != nil {
				return Frame{}, frameErr
			}
			return frame, nil
		}
	}
}

func (s *Stream) readLine() ([]byte, bool, error) {
	line := make([]byte, 0, 256)
	for {
		part, err := s.reader.ReadSlice('\n')
		line = append(line, part...)
		s.totalBytes += len(part)
		s.frameBytes += len(part)
		if s.totalBytes > MaxBodyBytes {
			return nil, false, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_body_too_large"}
		}
		if len(line) > MaxLineBytes {
			return nil, false, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_line_too_large"}
		}
		if s.frameBytes > MaxFrameBytes {
			return nil, false, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_frame_too_large"}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return line, true, nil
		}
		if err != nil {
			code := "sse_read_error"
			var netError net.Error
			if errors.As(err, &netError) && netError.Timeout() {
				code = "sse_read_timeout"
			} else if errors.Is(err, syscall.ECONNRESET) {
				code = "sse_connection_reset"
			}
			return nil, false, &ProviderError{Kind: ErrorTransport, Code: code}
		}
		return line, false, nil
	}
}

func (s *Stream) dispatch() (Frame, error) {
	payload := []byte(strings.Join(s.data, "\n"))
	event := s.event
	s.data = nil
	s.event = ""
	s.frameBytes = 0
	if bytes.Equal(payload, []byte("[DONE]")) {
		_ = s.Close()
		return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_done_before_terminal"}
	}
	var shape struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &shape) != nil || shape.Type == "" {
		_ = s.Close()
		return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_invalid_json"}
	}
	if event != "" && event != shape.Type {
		_ = s.Close()
		return Frame{}, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_event_mismatch"}
	}
	if event == "" {
		event = shape.Type
	}
	if err := s.validateIdentities(shape.Type, payload); err != nil {
		_ = s.Close()
		return Frame{}, err
	}
	if failure := ClassifyFailureEvent(shape.Type, payload); failure != nil {
		_ = s.Close()
		return Frame{}, failure
	}
	frame := Frame{Event: event, Data: append([]byte(nil), payload...)}
	if terminalEvent(shape.Type) {
		s.terminal = true
		_ = s.Close()
	}
	return frame, nil
}

func (s *Stream) validateIdentities(event string, payload []byte) error {
	if event == "response.output_item.done" {
		var envelope struct {
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(payload, &envelope) != nil || !jsonObject(envelope.Item) {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_output_item_invalid"}
		}
		var item struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(envelope.Item, &item) != nil || strings.TrimSpace(item.ID) == "" {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_output_item_invalid"}
		}
		if _, duplicate := s.seenItems[item.ID]; duplicate {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_duplicate_item"}
		}
		s.seenItems[item.ID] = struct{}{}
	}
	if event == "response.completed" {
		response, err := terminalResponse(payload)
		if err != nil {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
		}
		var completed struct {
			Output json.RawMessage `json:"output"`
		}
		if json.Unmarshal(response, &completed) != nil || !jsonArray(completed.Output) {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
		}
		var items []json.RawMessage
		if json.Unmarshal(completed.Output, &items) != nil {
			return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
		}
		seen := make(map[string]struct{}, len(items))
		for _, rawItem := range items {
			if !jsonObject(rawItem) {
				return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
			}
			var item struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(rawItem, &item) != nil || strings.TrimSpace(item.ID) == "" {
				return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
			}
			if _, duplicate := seen[item.ID]; duplicate {
				return &ProviderError{Kind: ErrorMalformedStream, Code: "sse_duplicate_terminal_item"}
			}
			seen[item.ID] = struct{}{}
		}
	}
	if event == "response.failed" || event == "response.incomplete" {
		if _, err := terminalResponse(payload); err != nil {
			return err
		}
	}
	return nil
}

func terminalResponse(payload []byte) (json.RawMessage, error) {
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(payload, &envelope) != nil || !jsonObject(envelope.Response) {
		return nil, &ProviderError{Kind: ErrorMalformedStream, Code: "sse_terminal_shape_invalid"}
	}
	return envelope.Response, nil
}

func jsonObject(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

func jsonArray(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) >= 2 && trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']'
}

func terminalEvent(event string) bool {
	return event == "response.completed" || event == "response.failed" || event == "response.incomplete"
}

func usageLimited(payload []byte) bool {
	var value any
	if json.Unmarshal(payload, &value) != nil {
		return false
	}
	return findUsageLimit(value)
}

func usageLimitEvent(event string, payload []byte) bool {
	if event != "error" && !terminalEvent(event) {
		return false
	}
	return usageLimited(payload)
}

func findUsageLimit(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			if key == "code" || key == "type" || key == "reason" {
				if text, ok := nested.(string); ok {
					normalized := strings.ToLower(strings.ReplaceAll(text, "-", "_"))
					if strings.Contains(normalized, "usage_limit") {
						return true
					}
				}
			}
			if key == "message" {
				if text, ok := nested.(string); ok {
					normalized := strings.ToLower(strings.ReplaceAll(text, "-", "_"))
					for _, marker := range []string{"usage limit", "usage_limit", "usage quota", "quota exceeded", "weekly limit", "plan limit"} {
						if strings.Contains(normalized, marker) {
							return true
						}
					}
				}
			}
			if findUsageLimit(nested) {
				return true
			}
		}
	case []any:
		for _, nested := range typed {
			if findUsageLimit(nested) {
				return true
			}
		}
	}
	return false
}

func (s *Stream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.stopCancel != nil {
			s.stopCancel()
		}
		closeErr = s.body.Close()
	})
	return closeErr
}

func zero(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
