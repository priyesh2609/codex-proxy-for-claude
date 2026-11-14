package anthropictransport

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"codex-proxy-for-claude/internal/config"
)

// Origin is the only production Anthropic origin. It is validated exactly
// and never derived from ANTHROPIC_BASE_URL or any environment variable.
const Origin = "https://api.anthropic.com"

// MaxResponseMetadataBytes is both the per-block response header limit given
// to net/http and the aggregate response-metadata policy across headers,
// declared trailer names, and trailer values.
const MaxResponseMetadataBytes int64 = 1 << 20

const (
	maxIdleConns    = 16
	idleConnTimeout = 90 * time.Second
)

// Operation names one native Anthropic call class for diagnostics.
type Operation string

const (
	OpInference Operation = "inference"
	OpCount     Operation = "count_tokens"
	OpDetail    Operation = "model_detail"
	OpDiscovery Operation = "discovery"
)

// Report is the sanitized per-call transport diagnostic delivered to the
// injected Options.Report callback. It carries no header, body, credential,
// or model content; Result and Reason are closed strings.
type Report struct {
	Operation         Operation
	Result            string
	Reason            string
	Status            int
	UpstreamRequestID string // grammar-validated or empty
}

// Options are the validated transport limits, normally from
// config.Anthropic via OptionsFromConfig.
type Options struct {
	MaxConcurrency          int
	DiscoveryMaxConcurrency int
	// CountMaxConcurrency is the separate native count pool size
	// (settings.count_request_slots); zero when count shares MaxConcurrency.
	CountMaxConcurrency       int
	DiscoveryTimeout          time.Duration
	DiscoveryMaxBodyBytes     int64
	DiscoveryMaxModels        int
	ConnectTimeout            time.Duration
	TLSHandshakeTimeout       time.Duration
	ResponseHeaderTimeout     time.Duration
	ResponseBodyIdleTimeout   time.Duration
	DownstreamWriteTimeout    time.Duration
	NonstreamObservationBytes int64
	SSEObserverLineBytes      int64
	SSEObserverEventBytes     int64
	SSEObserverTotalBytes     int64
	// Report, when set, receives one sanitized report per call,
	// synchronously, before the operation returns.
	Report func(Report)
}

func (o Options) validate() error {
	if o.MaxConcurrency <= 0 || o.DiscoveryMaxConcurrency <= 0 || o.DiscoveryMaxModels <= 0 ||
		o.DiscoveryTimeout <= 0 || o.ConnectTimeout <= 0 || o.TLSHandshakeTimeout <= 0 ||
		o.ResponseHeaderTimeout <= 0 || o.ResponseBodyIdleTimeout <= 0 || o.DownstreamWriteTimeout <= 0 ||
		o.DiscoveryMaxBodyBytes <= 0 || o.NonstreamObservationBytes <= 0 || o.SSEObserverLineBytes <= 0 ||
		o.SSEObserverEventBytes < o.SSEObserverLineBytes || o.SSEObserverTotalBytes < o.SSEObserverEventBytes {
		return errors.New("anthropictransport: invalid options")
	}
	if int64(o.DiscoveryMaxModels) > o.DiscoveryMaxBodyBytes || o.DiscoveryMaxBodyBytes >= 1<<31 {
		return errors.New("anthropictransport: invalid discovery bounds")
	}
	return nil
}

// OptionsFromConfig converts an already validated config block. The base
// URL must be the exact production origin.
func OptionsFromConfig(cfg config.Anthropic) (Options, error) {
	if err := validateOrigin(cfg.BaseURL); err != nil {
		return Options{}, err
	}
	var o Options
	for _, d := range []struct {
		raw string
		dst *time.Duration
	}{
		{cfg.DiscoveryTimeout, &o.DiscoveryTimeout},
		{cfg.ConnectTimeout, &o.ConnectTimeout},
		{cfg.TLSHandshakeTimeout, &o.TLSHandshakeTimeout},
		{cfg.ResponseHeaderTimeout, &o.ResponseHeaderTimeout},
		{cfg.ResponseBodyIdleTimeout, &o.ResponseBodyIdleTimeout},
		{cfg.DownstreamWriteTimeout, &o.DownstreamWriteTimeout},
	} {
		v, err := time.ParseDuration(d.raw)
		if err != nil {
			return Options{}, errors.New("anthropictransport: invalid duration")
		}
		*d.dst = v
	}
	o.MaxConcurrency = cfg.MaxConcurrency
	o.DiscoveryMaxConcurrency = cfg.DiscoveryMaxConcurrency
	o.DiscoveryMaxBodyBytes = cfg.DiscoveryMaxBodyBytes
	o.DiscoveryMaxModels = cfg.DiscoveryMaxModels
	o.NonstreamObservationBytes = cfg.NonstreamObservationBytes
	o.SSEObserverLineBytes = cfg.SSEObserverLineBytes
	o.SSEObserverEventBytes = cfg.SSEObserverEventBytes
	o.SSEObserverTotalBytes = cfg.SSEObserverTotalBytes
	return o, o.validate()
}

// validateOrigin accepts only the exact production origin string.
func validateOrigin(origin string) error {
	if origin != Origin {
		return errors.New("anthropictransport: origin must be exactly " + Origin)
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Path != "" ||
		u.RawQuery != "" || u.Fragment != "" {
		return errors.New("anthropictransport: invalid origin")
	}
	return nil
}

// Client is the isolated native Anthropic HTTP client. It shares no client,
// transport, cookie state, or credential bag with the Codex transport.
type Client struct {
	origin    *url.URL
	http      *http.Client
	transport http.RoundTripper
	opts      Options
}

// NewClient builds the production client: fixed origin, its own transport,
// no proxy, no cookie jar, no automatic decompression, refused redirects. It
// never accepts an injected round tripper.
func NewClient(opts Options) (*Client, error) {
	if err := validateOrigin(Origin); err != nil {
		return nil, err
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return newClient(Origin, newTransport(opts), opts)
}

// newClient is the shared constructor. Only NewClient (production origin)
// and package tests (local origins and transports) call it.
func newClient(origin string, rt http.RoundTripper, opts Options) (*Client, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || rt == nil {
		return nil, errors.New("anthropictransport: invalid origin or transport")
	}
	u.Path = ""
	return &Client{
		origin:    u,
		transport: rt,
		opts:      opts,
		http: &http.Client{
			Transport:     rt,
			Jar:           nil,
			CheckRedirect: refuseRedirect,
		},
	}, nil
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// newTransport returns the fixed transport. MaxResponseHeaderBytes bounds
// each HTTP/1.1 header block and, through net/http's HTTP/2 integration, each
// HTTP/2 header list.
func newTransport(opts Options) *http.Transport {
	dialer := &net.Dialer{Timeout: opts.ConnectTimeout, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    opts.TLSHandshakeTimeout,
		ResponseHeaderTimeout:  opts.ResponseHeaderTimeout,
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           maxIdleConns,
		MaxIdleConnsPerHost:    maxIdleConns,
		MaxConnsPerHost:        opts.MaxConcurrency + opts.DiscoveryMaxConcurrency + max(opts.CountMaxConcurrency, 0),
		IdleConnTimeout:        idleConnTimeout,
		MaxResponseHeaderBytes: MaxResponseMetadataBytes,
	}
}

// CloseIdleConnections closes idle upstream connections; shutdown calls it
// after canceling active requests.
func (c *Client) CloseIdleConnections() {
	if c != nil {
		c.http.CloseIdleConnections()
	}
}

func (c *Client) report(r Report) {
	if c.opts.Report != nil {
		c.opts.Report(r)
	}
}

// upstreamURL builds an origin-relative URL; path and query are fixed or
// caller-validated.
func (c *Client) upstreamURL(path, rawPath, rawQuery string) *url.URL {
	u := *c.origin
	u.Path, u.RawPath, u.RawQuery = path, rawPath, rawQuery
	return &u
}
