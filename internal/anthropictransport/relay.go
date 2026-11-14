package anthropictransport

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-proxy-for-claude/internal/provider"
)

var (
	errBodyIdle        = errors.New("anthropictransport: upstream body idle")
	errMetadataOverrun = errors.New("anthropictransport: response metadata overflow")
	errDownstream      = errors.New("anthropictransport: downstream write failed")
	errInvalidStatus   = errors.New("anthropictransport: upstream status outside 100-599")
)

const relayBufferBytes = 32 << 10

// relaySpec describes one transparent native call. Header is already built
// by nativeRequestHeaders. Body is borrowed and never retained past relay.
type relaySpec struct {
	Operation Operation
	Method    string
	Path      string
	RawPath   string
	RawQuery  string
	Header    http.Header
	Body      provider.BodyView
	// Observe enables best-effort Anthropic usage observation (SSE when the
	// response is text/event-stream, otherwise the capped non-stream tee).
	Observe bool
	// BeforeCommit, when set, runs synchronously after the upstream response
	// headers are accepted and immediately before the downstream commit. A
	// false return abandons the upstream without writing anything.
	BeforeCommit func(status int) bool
}

type relayResult struct {
	Outcome           provider.RelayOutcome
	Status            int // committed or locally written status; 0 if none
	Committed         bool
	Observation       Observation
	UpstreamRequestID string
	reason            string
}

// guardedBody lends the borrowed BodyView to the transport and revokes it
// when the relay returns, so no late transport read touches the view.
type guardedBody struct {
	mu     sync.Mutex
	r      io.Reader
	closed bool
}

func (g *guardedBody) Read(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return 0, io.ErrClosedPipe
	}
	return g.r.Read(p)
}

func (g *guardedBody) Close() error {
	g.mu.Lock()
	g.closed, g.r = true, nil
	g.mu.Unlock()
	return nil
}

// relay performs one transparent call: raw status, entity bytes, permitted
// headers and trailers are relayed; bytes are written before observation.
// The proxy never retries.
func (c *Client) relay(parent context.Context, w http.ResponseWriter, spec relaySpec) (res relayResult) {
	defer func() {
		c.report(Report{Operation: spec.Operation, Result: string(res.Outcome), Reason: res.reason,
			Status: res.Status, UpstreamRequestID: res.UpstreamRequestID})
	}()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	// Downstream write liveness is mandatory: a writer that cannot take a
	// write deadline is a contract failure, answered before any upstream call.
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(c.opts.DownstreamWriteTimeout)); err != nil {
		writeLocalError(w, http.StatusInternalServerError, "api_error", "internal error")
		return relayResult{Outcome: provider.RelayLocalError, Status: http.StatusInternalServerError, reason: "write_deadline_unsupported"}
	}

	var wrote atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	})
	req, err := http.NewRequestWithContext(traced, spec.Method,
		c.upstreamURL(spec.Path, spec.RawPath, spec.RawQuery).String(), nil)
	if err != nil {
		writeLocalError(w, http.StatusInternalServerError, "api_error", "internal error")
		return relayResult{Outcome: provider.RelayLocalError, Status: http.StatusInternalServerError, reason: "request"}
	}
	req.Header = spec.Header
	if spec.Body != nil && spec.Body.Len() > 0 {
		guard := &guardedBody{r: spec.Body.Reader()}
		defer guard.Close()
		req.Body, req.ContentLength, req.GetBody = guard, int64(spec.Body.Len()), nil
	}

	resp, err := c.http.Do(req)
	// Re-arm before any precommit local write. The deadline armed above only
	// proved the writer supports one; Do can outlast it (the 30 s default
	// response-header timeout starts after the request is written, so it
	// fires past a 30 s write deadline armed before the dial), and net/http
	// flushes a buffered local 502/503/504 only after the handler returns,
	// which then failed with the client seeing EOF instead of the error.
	_ = rc.SetWriteDeadline(time.Now().Add(c.opts.DownstreamWriteTimeout))
	if err != nil {
		if parent.Err() != nil {
			return relayResult{Outcome: provider.RelayClientCanceled, reason: "canceled"}
		}
		status, reason := http.StatusBadGateway, "transport"
		var ne net.Error
		if wrote.Load() && errors.As(err, &ne) && ne.Timeout() {
			status, reason = http.StatusGatewayTimeout, "response_header_timeout"
		}
		writeLocalError(w, status, "api_error", "upstream unavailable")
		return relayResult{Outcome: provider.RelayLocalError, Status: status, reason: reason}
	}
	defer resp.Body.Close()
	res.UpstreamRequestID = sanitizeRequestID(resp.Header.Get("Request-Id"))

	budget := metadataBudget{limit: MaxResponseMetadataBytes}
	if !budget.addFields(resp.Header) || !budget.addTrailerNames(resp.Trailer) {
		cancel(errMetadataOverrun)
		writeLocalError(w, http.StatusBadGateway, "api_error", "upstream response metadata too large")
		res.Outcome, res.Status, res.reason = provider.RelayLocalError, http.StatusBadGateway, "metadata"
		return res
	}
	// net/http's client accepts any three-digit status, but only 100-599 is a
	// valid HTTP status (RFC 9110 section 15), the only range the Outcome,
	// RelayResult, and persisted-status contracts admit, and the only range
	// relayable at all: WriteHeader(42) or WriteHeader(1000) panics. An
	// upstream "HTTP/1.1 999" therefore becomes the local 502 an invalid
	// upstream response gets, before anything is committed.
	if resp.StatusCode < 100 || resp.StatusCode > 599 {
		cancel(errInvalidStatus)
		writeLocalError(w, http.StatusBadGateway, "api_error", "upstream unavailable")
		res.Outcome, res.Status, res.reason = provider.RelayLocalError, http.StatusBadGateway, "status"
		return res
	}
	if spec.BeforeCommit != nil && !spec.BeforeCommit(resp.StatusCode) {
		cancel(context.Canceled)
		res.Outcome, res.reason = provider.RelayClientCanceled, "commit_rejected"
		return res
	}
	declared := copyResponseHeaders(w.Header(), resp.Header, resp.Trailer)

	var obs usageObserver
	if spec.Observe && !identityEncoded(resp.Header) {
		// Encoded entity bytes are relayed unchanged but never decoded or
		// parsed: observation is not applicable and records no row.
		// Inference reaches this only when the client excluded identity
		// (Adapter.Serve otherwise asks for it; preferIdentityEncoding) or
		// the upstream encoded despite that request.
		spec.Observe = false
	}
	if spec.Observe {
		if isEventStream(resp.Header.Get("Content-Type")) {
			obs = newSSEObserver(c.opts.SSEObserverLineBytes, c.opts.SSEObserverEventBytes, c.opts.SSEObserverTotalBytes)
		} else {
			obs = newNonstreamObserver(c.opts.NonstreamObservationBytes)
		}
	}
	finish := func(outcome provider.RelayOutcome, reason string) relayResult {
		res.Outcome, res.reason = outcome, reason
		if obs != nil {
			res.Observation = obs.Finish(resp.StatusCode, outcome == provider.RelayComplete)
			if res.Observation.Outcome == ObservationRecorded {
				res.Observation.Usage.UpstreamRequestID = res.UpstreamRequestID
			}
		} else {
			res.Observation.Outcome = ObservationNotApplicable
		}
		return res
	}

	res.Committed, res.Status = true, resp.StatusCode
	werr := c.commit(rc, w, resp.StatusCode)
	buf := make([]byte, relayBufferBytes)
	idleTimeout := c.opts.ResponseBodyIdleTimeout
	idle := time.AfterFunc(idleTimeout, func() { cancel(errBodyIdle) })
	idle.Stop()
	defer idle.Stop()
	remaining := idleTimeout
	for werr == nil {
		start := time.Now()
		idle.Reset(remaining)
		n, rerr := resp.Body.Read(buf)
		idle.Stop()
		if n > 0 {
			remaining = idleTimeout
			if werr = c.writeChunk(rc, w, buf[:n]); werr != nil {
				break
			}
			if obs != nil {
				obs.Write(buf[:n])
			}
		} else if rerr == nil {
			if remaining -= time.Since(start); remaining <= 0 {
				cancel(errBodyIdle)
				rerr = errBodyIdle
			}
		}
		switch {
		case rerr == nil:
			continue
		case errors.Is(rerr, io.EOF):
			if !budget.addFields(resp.Trailer) {
				cancel(errMetadataOverrun)
				return abortDownstream(rc, finish(provider.RelayStreamFailure, "metadata"))
			}
			for _, name := range declared {
				if v := resp.Trailer[name]; len(v) > 0 {
					w.Header()[name] = append([]string(nil), v...)
				} else {
					delete(w.Header(), name)
				}
			}
			_ = rc.SetWriteDeadline(time.Now().Add(c.opts.DownstreamWriteTimeout))
			return finish(provider.RelayComplete, "")
		case parent.Err() != nil:
			return finish(provider.RelayClientCanceled, "canceled")
		default:
			reason := "upstream_body"
			if errors.Is(context.Cause(ctx), errBodyIdle) {
				reason = "upstream_idle"
			}
			cancel(rerr)
			return abortDownstream(rc, finish(provider.RelayStreamFailure, reason))
		}
	}
	cancel(errDownstream)
	if errors.Is(werr, os.ErrDeadlineExceeded) {
		return abortDownstream(rc, finish(provider.RelayDownstreamStall, "downstream_stall"))
	}
	return finish(provider.RelayClientCanceled, "downstream_closed")
}

// commit writes the status line and headers and flushes them immediately.
func (c *Client) commit(rc *http.ResponseController, w http.ResponseWriter, status int) error {
	deadline := time.Now().Add(c.opts.DownstreamWriteTimeout)
	if err := rc.SetWriteDeadline(deadline); err != nil {
		return os.ErrDeadlineExceeded // no liveness guarantee: treat as stalled
	}
	w.WriteHeader(status)
	return c.flush(rc, deadline)
}

// writeChunk writes and flushes one chunk under a fresh write deadline,
// which is therefore reset only after a successful nonzero write.
func (c *Client) writeChunk(rc *http.ResponseController, w http.ResponseWriter, p []byte) error {
	deadline := time.Now().Add(c.opts.DownstreamWriteTimeout)
	if err := rc.SetWriteDeadline(deadline); err != nil {
		return os.ErrDeadlineExceeded
	}
	if _, err := w.Write(p); err != nil {
		return classifyWrite(err, deadline)
	}
	return c.flush(rc, deadline)
}

func (c *Client) flush(rc *http.ResponseController, deadline time.Time) error {
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return classifyWrite(err, deadline)
	}
	return nil
}

func classifyWrite(err error, deadline time.Time) error {
	if errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	return err
}

// abortDownstream closes the client connection without a clean terminator
// so no success framing is fabricated after a post-commit failure. When the
// writer cannot be hijacked it panics with http.ErrAbortHandler, which the
// recovery middleware re-panics and net/http turns into a connection abort.
// The result (and the relay report) is settled before either path.
func abortDownstream(rc *http.ResponseController, res relayResult) relayResult {
	conn, _, err := rc.Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	_ = conn.Close()
	return res
}

// serveNative runs one capacity-bounded transparent call that owns the
// ResponseWriter for the whole call (native count and model detail).
func (c *Client) serveNative(ctx context.Context, w http.ResponseWriter, r *http.Request,
	pool provider.CapacityPool, spec relaySpec) provider.RelayResult {
	header, lerr := nativeRequestHeaders(r.Header, r.Trailer)
	if lerr != nil {
		writeLocalError(w, lerr.status, lerr.errType, lerr.message)
		c.report(Report{Operation: spec.Operation, Result: string(provider.RelayLocalError), Reason: "request_headers", Status: lerr.status})
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: lerr.status}
	}
	token, capacity := pool.Acquire(ctx)
	switch {
	case capacity == provider.CapacityAcquired && token != nil:
		defer token.Release()
	case capacity == provider.CapacityExhausted:
		writeLocalError(w, http.StatusTooManyRequests, "rate_limit_error", "native provider capacity exhausted")
		c.report(Report{Operation: spec.Operation, Result: string(provider.RelayLocalError), Reason: "capacity", Status: http.StatusTooManyRequests})
		return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: capacity, Status: http.StatusTooManyRequests}
	case capacity == provider.CapacityCanceled:
		c.report(Report{Operation: spec.Operation, Result: string(provider.RelayClientCanceled), Reason: "capacity"})
		return provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: capacity}
	default:
		return contractFailure(w, c, spec.Operation)
	}
	spec.Header = header
	res := c.relay(ctx, w, spec)
	return provider.RelayResult{Outcome: res.Outcome, Capacity: capacity, Status: res.Status}
}

// contractFailure answers a gateway contract violation with a fixed 500
// without acquiring capacity or contacting the upstream.
func contractFailure(w http.ResponseWriter, c *Client, op Operation) provider.RelayResult {
	writeLocalError(w, http.StatusInternalServerError, "api_error", "internal error")
	if c != nil {
		c.report(Report{Operation: op, Result: string(provider.RelayLocalError), Reason: "contract", Status: http.StatusInternalServerError})
	}
	return provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: http.StatusInternalServerError}
}

// writeLocalError writes the fixed Anthropic-compatible error envelope.
// Every argument is a package constant; nothing upstream-derived is echoed.
func writeLocalError(w http.ResponseWriter, status int, errType, message string) {
	body := `{"type":"error","error":{"type":"` + errType + `","message":"` + message + `"}}`
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if status == http.StatusTooManyRequests {
		h.Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func sanitizeRequestID(id string) string {
	if provider.ValidUpstreamRequestID(id) {
		return id
	}
	return ""
}

func isEventStream(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/event-stream"
}

// identityEncoded reports an absent or single identity Content-Encoding.
func identityEncoded(h http.Header) bool {
	enc := headerValues(h, "Content-Encoding")
	return len(enc) == 0 || (len(enc) == 1 && strings.EqualFold(strings.TrimSpace(enc[0]), "identity"))
}
