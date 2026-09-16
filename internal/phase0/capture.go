package phase0

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Options struct {
	Subscription             string
	Auth                     *Auth
	ResponsesURL, CatalogURL string
	Request, Followup        []byte
	SessionID                string
	Headers                  http.Header
	Client                   *http.Client
	Limits                   Limits
	Timeout                  time.Duration
	AllowLoopback            bool
}
type Request struct {
	Method   string            `json:"method"`
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers"`
	BodyJSON string            `json:"body_json,omitempty"`
}
type Fixture struct {
	SchemaVersion               int               `json:"schema_version"`
	Subscription                string            `json:"subscription"`
	CapturedAt                  string            `json:"captured_at"`
	Transport                   string            `json:"transport"`
	Request                     Request           `json:"request"`
	Status                      int               `json:"status"`
	ResponseHeaders             map[string]string `json:"response_headers"`
	BodyJSON                    string            `json:"body_json,omitempty"`
	SSE                         []Frame           `json:"sse,omitempty"`
	Usage                       json.RawMessage   `json:"usage,omitempty"`
	Completion                  json.RawMessage   `json:"completion,omitempty"`
	CompletedOutputJSON         string            `json:"completed_output_json,omitempty"`
	CompletedOutputSource       string            `json:"completed_output_source,omitempty"`
	NonemptyEncryptedContinuity bool              `json:"nonempty_encrypted_continuity_observed"`
}
type Result struct {
	Turns            []Fixture
	Catalog          Fixture
	Refresh          string
	CacheKeyRelation string
}

func validateOptions(o Options) error {
	if o.Subscription != "pro" && o.Subscription != "enterprise" {
		return errors.New("subscription must be pro or enterprise")
	}
	if o.Auth == nil || o.Auth.access == "" || o.Auth.account == "" {
		return errors.New("auth input required")
	}
	if len(o.Request) > o.Limits.BodyBytes || len(o.Followup) > o.Limits.BodyBytes {
		return errors.New("request input exceeds byte limit")
	}
	inputs := []string{o.Subscription, o.SessionID, o.CatalogURL, o.ResponsesURL, string(o.Request), string(o.Followup)}
	for key, values := range o.Headers {
		inputs = append(inputs, key)
		inputs = append(inputs, values...)
	}
	for _, body := range [][]byte{o.Request, o.Followup} {
		_, spans, err := walkJSON(body)
		if err == nil {
			for _, span := range spans {
				inputs = append(inputs, span.value)
			}
		}
	}
	if err := rejectCredentialMaterial(o.Auth, inputs...); err != nil {
		return err
	}
	if o.Timeout <= 0 || o.Timeout > 10*time.Minute {
		return errors.New("timeout must be positive and at most 10 minutes")
	}
	if len(o.SessionID) < 1 || len(o.SessionID) > 200 || strings.ContainsAny(o.SessionID, " \t\r\n") {
		return errors.New("valid session ID required")
	}
	for _, endpoint := range []string{o.ResponsesURL, o.CatalogURL} {
		u, err := url.Parse(endpoint)
		if err != nil || u.User != nil || u.Fragment != "" {
			return errors.New("invalid capture endpoint")
		}
		loopback := false
		if ip := net.ParseIP(u.Hostname()); ip != nil {
			loopback = ip.IsLoopback()
		}
		if !(u.Scheme == "https" && u.Host == "chatgpt.com" && strings.HasPrefix(u.Path, "/backend-api/")) && !(o.AllowLoopback && loopback && (u.Scheme == "http" || u.Scheme == "https")) {
			return errors.New("capture endpoint must use the ChatGPT backend")
		}
		for key := range u.Query() {
			if secretClass(key) != "" {
				return errors.New("sensitive URL query field prohibited")
			}
		}
	}
	for key, values := range o.Headers {
		switch strings.ToLower(key) {
		case "originator", "openai-beta", "user-agent", "version":
		default:
			return errors.New("unsupported custom capture header")
		}
		if len(values) != 1 || strings.ContainsAny(values[0], "\r\n") || bearerPattern.MatchString(values[0]) || jwtPattern.MatchString(values[0]) {
			return errors.New("invalid custom capture header")
		}
	}
	if _, _, err := walkJSON(o.Request); err != nil {
		return errors.New("invalid ordered request JSON")
	}
	var req struct {
		Model     string            `json:"model"`
		Stream    bool              `json:"stream"`
		Input     []json.RawMessage `json:"input"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if json.Unmarshal(o.Request, &req) != nil || req.Model == "" || !req.Stream || req.Input == nil || req.Reasoning.Effort == "" {
		return errors.New("request must contain model, streaming input array, and reasoning effort")
	}
	if _, _, err := walkJSON(o.Followup); err != nil {
		return errors.New("invalid follow-up JSON")
	}
	var follow []json.RawMessage
	if json.Unmarshal(o.Followup, &follow) != nil || len(follow) == 0 {
		return errors.New("follow-up must be a nonempty JSON array")
	}
	return nil
}

func Capture(ctx context.Context, o Options) (*Result, error) {
	if o.Limits == (Limits{}) {
		o.Limits = DefaultLimits()
	}
	if err := validateOptions(o); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	client := http.Client{}
	if o.Client != nil {
		client = *o.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r := NewRedactor(o.Auth)
	r.Add(o.SessionID, "[REDACTED_SESSION_ID]")
	result := &Result{Refresh: "not_attempted/source_immutable"}
	var cache struct {
		Key *string `json:"prompt_cache_key"`
	}
	_ = json.Unmarshal(o.Request, &cache)
	result.CacheKeyRelation = "absent"
	if cache.Key != nil {
		switch *cache.Key {
		case o.SessionID:
			result.CacheKeyRelation = "same_session"
		case o.Subscription + ":" + o.SessionID:
			result.CacheKeyRelation = "subscription_prefixed_session"
		default:
			result.CacheKeyRelation = "other"
		}
	}
	catalog, err := captureRequest(ctx, &client, o, r, http.MethodGet, o.CatalogURL, nil, false)
	if err != nil {
		return nil, err
	}
	result.Catalog = catalog
	body := append([]byte(nil), o.Request...)
	for turn := 0; turn < 2; turn++ {
		fixture, err := captureRequest(ctx, &client, o, r, http.MethodPost, o.ResponsesURL, body, true)
		if err != nil {
			return nil, err
		}
		result.Turns = append(result.Turns, fixture)
		if turn == 0 {
			body, err = BuildSecondTurn(o.Request, []byte(fixture.CompletedOutputJSON), o.Followup)
			if err != nil {
				return nil, err
			}
			if len(body) > o.Limits.BodyBytes {
				return nil, errors.New("second request exceeds byte limit")
			}
		}
	}
	if err := result.redact(r); err != nil {
		return nil, errors.New("fixture redaction failed")
	}
	return result, nil
}

func captureRequest(ctx context.Context, client *http.Client, o Options, r *Redactor, method, endpoint string, body []byte, sse bool) (Fixture, error) {
	var fixture Fixture
	if len(body) > 0 {
		if err := r.DiscoverJSON(body); err != nil {
			return fixture, errors.New("invalid capture request JSON")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return fixture, errors.New("cannot construct capture request")
	}
	for key, values := range o.Headers {
		req.Header.Set(key, values[0])
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "phase0-capture/1")
	}
	req.Header.Set("Authorization", "Bearer "+o.Auth.access)
	req.Header.Set("Chatgpt-Account-Id", o.Auth.account)
	req.Header.Set("Session-Id", o.SessionID)
	req.Header.Set("Thread-Id", o.SessionID)
	req.Header.Set("Accept-Encoding", "identity")
	if sse {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	response, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fixture, ctx.Err()
		}
		return fixture, errors.New("capture HTTP request failed")
	}
	defer response.Body.Close()
	fixture = Fixture{SchemaVersion: 1, Subscription: o.Subscription, CapturedAt: time.Now().UTC().Format(time.RFC3339Nano), Transport: response.Proto, Request: Request{Method: method, URL: endpoint, Headers: headerMap(req.Header), BodyJSON: string(body)}, Status: response.StatusCode, ResponseHeaders: headerMap(response.Header)}
	discoverHeaders(r, fixture.Request.Headers)
	discoverHeaders(r, fixture.ResponseHeaders)
	for _, cookie := range response.Cookies() {
		r.Add(cookie.Value, "[REDACTED]")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fixture, unexpectedResponse(ctx, response, o.Limits.BodyBytes, sse)
	}
	if !sse {
		b, err := readBounded(ctx, response.Body, o.Limits.BodyBytes)
		if err != nil {
			return fixture, err
		}
		if _, _, err := walkJSON(b); err != nil {
			return fixture, errors.New("invalid model catalog JSON")
		}
		fixture.BodyJSON = string(b)
		if err := r.DiscoverJSON(b); err != nil {
			return fixture, errors.New("invalid catalog redaction input")
		}
		return fixture, nil
	}
	// Codex consumes successful Responses bodies as SSE without a media-type
	// gate. The strict parser and completed response, not an optional header,
	// establish the transport contract. Retain only a bounded diagnostic prefix.
	var prefix diagnosticPrefix
	fixture.SSE, err = CaptureSSE(ctx, io.TeeReader(response.Body, &prefix), o.Limits)
	if err != nil {
		return fixture, invalidResponseStream(response, prefix.body, err)
	}
	var output completedOutput
	for _, frame := range fixture.SSE {
		if ctx.Err() != nil {
			return fixture, ctx.Err()
		}
		if frame.Data == "[DONE]" {
			continue
		}
		if err := r.DiscoverJSON([]byte(frame.Data)); err != nil {
			return fixture, errors.New("invalid SSE redaction input")
		}
		fields, _, _ := walkJSON([]byte(frame.Data))
		for _, field := range fields {
			if secretClass(field.key) == "[REDACTED_ENCRYPTED_CONTENT]" {
				var value string
				if json.Unmarshal([]byte(frame.Data)[field.start:field.end], &value) == nil && value != "" {
					fixture.NonemptyEncryptedContinuity = true
				}
			}
		}
		var event struct {
			Type        string          `json:"type"`
			Response    json.RawMessage `json:"response"`
			Item        json.RawMessage `json:"item"`
			OutputIndex json.RawMessage `json:"output_index"`
		}
		_ = json.Unmarshal([]byte(frame.Data), &event)
		if event.Type == "response.failed" || event.Type == "response.incomplete" {
			return fixture, errors.New("Responses did not complete successfully")
		}
		if event.Type == "response.output_item.done" {
			if err := output.add(event.Item, event.OutputIndex, o.Limits.Events); err != nil {
				return fixture, err
			}
		}
		if event.Type == "response.completed" {
			var completed struct {
				Status string          `json:"status"`
				Output json.RawMessage `json:"output"`
				Usage  json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(event.Response, &completed) != nil || completed.Status != "completed" {
				return fixture, errors.New("malformed completed response")
			}
			fixture.CompletedOutputJSON, fixture.CompletedOutputSource, err = output.finish(completed.Output)
			if err != nil {
				return fixture, err
			}
			fixture.Completion = event.Response
			fixture.Usage = completed.Usage
		}
	}
	if fixture.Completion == nil {
		return fixture, errors.New("missing completed response")
	}
	return fixture, nil
}

func readBounded(ctx context.Context, reader io.Reader, limit int) ([]byte, error) {
	if limit < 1 {
		return nil, errors.New("invalid body limit")
	}
	b, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("HTTP body read failed")
	}
	if len(b) > limit {
		return nil, errors.New("HTTP body exceeds byte limit")
	}
	return b, nil
}
func headerMap(headers http.Header) map[string]string {
	out := map[string]string{}
	for key, values := range headers {
		out[strings.ToLower(key)] = strings.Join(values, "\n")
	}
	return out
}
func discoverHeaders(r *Redactor, headers map[string]string) {
	for key, value := range headers {
		if class := secretClass(key); class != "" {
			r.Add(value, class)
		}
	}
}
