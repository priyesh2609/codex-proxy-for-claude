package anthropictransport

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/transition"
)

// ---- shared test helpers ----

type testBody struct{ b []byte }

func (b *testBody) Len() int          { return len(b.b) }
func (b *testBody) Reader() io.Reader { return bytes.NewReader(b.b) }
func (b *testBody) Clone() []byte     { return append([]byte(nil), b.b...) }

type testPool struct {
	mu                 sync.Mutex
	capacity, inUse    int
	acquired, released int
}

func newTestPool(n int) *testPool { return &testPool{capacity: n} }

func (p *testPool) Acquire(ctx context.Context) (provider.CapacityToken, provider.CapacityResult) {
	if ctx.Err() != nil {
		return nil, provider.CapacityCanceled
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse >= p.capacity {
		return nil, provider.CapacityExhausted
	}
	p.inUse++
	p.acquired++
	return &testToken{pool: p}, provider.CapacityAcquired
}

func (p *testPool) counts() (inUse, acquired, released int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse, p.acquired, p.released
}

type testToken struct {
	pool *testPool
	done atomic.Bool
}

func (t *testToken) Release() {
	if !t.done.CompareAndSwap(false, true) {
		panic("capacity token released twice")
	}
	t.pool.mu.Lock()
	t.pool.inUse--
	t.pool.released++
	t.pool.mu.Unlock()
}

func testOptions() Options {
	return Options{
		MaxConcurrency: 4, DiscoveryMaxConcurrency: 2,
		DiscoveryTimeout: 2 * time.Second, DiscoveryMaxBodyBytes: 1 << 20, DiscoveryMaxModels: 64,
		ConnectTimeout: 2 * time.Second, TLSHandshakeTimeout: 2 * time.Second,
		ResponseHeaderTimeout: 2 * time.Second, ResponseBodyIdleTimeout: 2 * time.Second,
		DownstreamWriteTimeout: 2 * time.Second, NonstreamObservationBytes: 1 << 20,
		SSEObserverLineBytes: 1 << 16, SSEObserverEventBytes: 1 << 17, SSEObserverTotalBytes: 1 << 22,
	}
}

// startUpstream starts a local upstream. h2 selects TLS with HTTP/2.
func startUpstream(t *testing.T, h2 bool, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	if !h2 {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return srv
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// testClient builds a client through the test-only constructor, using the
// production transport settings plus the local server's root certificate.
func testClient(t *testing.T, opts Options, srv *httptest.Server) *Client {
	t.Helper()
	return testClientFor(t, opts, srv.URL, srv.Certificate())
}

func testClientFor(t *testing.T, opts Options, origin string, cert *x509.Certificate) *Client {
	t.Helper()
	tr := newTransport(opts)
	if cert != nil {
		pool := x509.NewCertPool()
		pool.AddCert(cert)
		tr.TLSClientConfig.RootCAs = pool
	}
	c, err := newClient(origin, tr, opts)
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

// downstream runs fn as the proxy handler on a real HTTP/1.1 server so the
// response controller, write deadlines and hijacking behave as in production.
func downstream(t *testing.T, fn func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fn))
	t.Cleanup(srv.Close)
	return srv
}

func plainClient() *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: nil, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func anthropicTarget() transition.Target {
	return transition.Target{Provider: provider.KindAnthropic, RequestedModel: "claude-sonnet-4-5"}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func pairsHeader(pairs [][2]string) http.Header {
	h := http.Header{}
	for _, p := range pairs {
		h.Add(p[0], p[1])
	}
	return h
}

// countVia runs one Counter.Count behind a real downstream server.
type countRun struct {
	result provider.RelayResult
	resp   *http.Response
	body   []byte
	err    error
}

func runCount(t *testing.T, counter *Counter, req *http.Request) countRun {
	t.Helper()
	results := make(chan provider.RelayResult, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		results <- counter.Count(r.Context(), w, r, &testBody{b: raw}, anthropicTarget(), nil)
	})
	u := ds.URL + req.URL.Path
	if req.URL.RawQuery != "" {
		u += "?" + req.URL.RawQuery
	}
	var body io.Reader = http.NoBody
	if req.Body != nil {
		body = req.Body
	}
	out, err := http.NewRequest(req.Method, u, body)
	if err != nil {
		t.Fatal(err)
	}
	out.Header = req.Header.Clone()
	if out.Header == nil {
		out.Header = http.Header{}
	}
	if _, ok := out.Header["User-Agent"]; !ok {
		out.Header["User-Agent"] = []string{""} // no test-client user agent
	}
	resp, err := plainClient().Do(out)
	run := countRun{err: err, resp: resp}
	if err == nil {
		run.body, run.err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	select {
	case run.result = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not finish")
	}
	return run
}

func countRequest(body string, h http.Header) *http.Request {
	r, _ := http.NewRequest(http.MethodPost, "http://local/anthropic/v1/messages/count_tokens?beta=true&x=%20y", strings.NewReader(body))
	if h != nil {
		r.Header = h
	}
	return r
}

// ---- origin / production client ----

func TestOriginValidation(t *testing.T) {
	if err := validateOrigin("https://api.anthropic.com"); err != nil {
		t.Fatalf("exact origin rejected: %v", err)
	}
	for _, bad := range []string{
		"", "http://api.anthropic.com", "https://api.anthropic.com/", "https://api.anthropic.com:443",
		"https://user@api.anthropic.com", "https://api.anthropic.com?x=1", "https://api.anthropic.com#f",
		"https://API.anthropic.com", "https://api.anthropic.com.evil.example", "https://127.0.0.1:10001",
	} {
		if validateOrigin(bad) == nil {
			t.Errorf("origin %q accepted", bad)
		}
	}
}

func TestClientProductionTransport(t *testing.T) {
	opts := testOptions()
	opts.MaxConcurrency, opts.DiscoveryMaxConcurrency = 8, 2
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()
	if c.origin.String() != Origin {
		t.Fatalf("origin = %q", c.origin)
	}
	tr, ok := c.transport.(*http.Transport)
	if !ok {
		t.Fatalf("production transport is %T", c.transport)
	}
	if tr.Proxy != nil || !tr.DisableCompression || tr.MaxIdleConns != 16 || tr.MaxIdleConnsPerHost != 16 ||
		tr.MaxConnsPerHost != 10 || tr.IdleConnTimeout != 90*time.Second ||
		tr.MaxResponseHeaderBytes != MaxResponseMetadataBytes || !tr.ForceAttemptHTTP2 ||
		tr.TLSHandshakeTimeout != opts.TLSHandshakeTimeout || tr.ResponseHeaderTimeout != opts.ResponseHeaderTimeout {
		t.Fatalf("transport settings wrong: %+v", tr)
	}
	if c.http.Jar != nil || c.http.Transport != c.transport || c.http.Timeout != 0 {
		t.Fatal("client must have no jar, the fixed transport, and no overall timeout")
	}
	if c.http.CheckRedirect == nil || !errors.Is(c.http.CheckRedirect(nil, nil), http.ErrUseLastResponse) {
		t.Fatal("redirects must be refused")
	}
	bad := opts
	bad.MaxConcurrency = 0
	if _, err := NewClient(bad); err == nil {
		t.Fatal("invalid options accepted")
	}
}

func TestClientOptionsFromConfig(t *testing.T) {
	cfg := config.Anthropic{
		BaseURL: "https://api.anthropic.com", MaxConcurrency: 8, DiscoveryMaxConcurrency: 2,
		DiscoveryTimeout: "2s", DiscoveryMaxBodyBytes: 2 << 20, DiscoveryMaxModels: 2048,
		ConnectTimeout: "10s", TLSHandshakeTimeout: "10s", ResponseHeaderTimeout: "30s",
		ResponseBodyIdleTimeout: "90s", DownstreamWriteTimeout: "30s", NonstreamObservationBytes: 4 << 20,
		SSEObserverLineBytes: 1 << 20, SSEObserverEventBytes: 2 << 20, SSEObserverTotalBytes: 8 << 20,
	}
	opts, err := OptionsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if opts.DiscoveryTimeout != 2*time.Second || opts.ResponseBodyIdleTimeout != 90*time.Second ||
		opts.MaxConcurrency != 8 || opts.SSEObserverTotalBytes != 8<<20 {
		t.Fatalf("options = %+v", opts)
	}
	cfg.BaseURL = "http://127.0.0.1:9"
	if _, err := OptionsFromConfig(cfg); err == nil {
		t.Fatal("non-production base_url accepted")
	}
}

func TestProxyEnvironmentIgnored(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(599)
	}))
	defer proxy.Close()
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"input_tokens":3}`) })
	tr := newTransport(testOptions())
	if tr.Proxy != nil {
		t.Fatal("transport consults a proxy function")
	}
	c := testClient(t, testOptions(), up)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != 200 || proxied.Load() != 0 {
		t.Fatalf("status=%v err=%v proxied=%d", run.resp, run.err, proxied.Load())
	}
}

func TestClientNoCookieJarNoDecompression(t *testing.T) {
	var sawCookie, sawAcceptEncoding atomic.Int32
	gz := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff, 0x01, 0x00, 0x00, 0xff, 0xff}
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			sawCookie.Add(1)
		}
		if r.Header.Get("Accept-Encoding") != "" {
			sawAcceptEncoding.Add(1)
		}
		http.SetCookie(w, &http.Cookie{Name: "upstream", Value: "canary"})
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		w.Write(gz)
	})
	c := testClient(t, testOptions(), up)
	counter := NewCounter(c, newTestPool(1))
	for i := 0; i < 2; i++ {
		run := runCount(t, counter, countRequest(`{"model":"m"}`, nil))
		if run.err != nil || !bytes.Equal(run.body, gz) || run.resp.Header.Get("Content-Encoding") != "gzip" ||
			run.resp.Header.Get("Set-Cookie") != "" {
			t.Fatalf("run %d: err=%v body=%x headers=%v", i, run.err, run.body, run.resp.Header)
		}
	}
	if sawCookie.Load() != 0 || sawAcceptEncoding.Load() != 0 {
		t.Fatalf("cookie=%d accept-encoding=%d", sawCookie.Load(), sawAcceptEncoding.Load())
	}
}

func TestRedirectRefused(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer target.Close()
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x", http.StatusFound)
	})
	c := testClient(t, testOptions(), up)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != http.StatusFound || run.resp.Header.Get("Location") != "" ||
		followed.Load() != 0 || run.result.Outcome != provider.RelayComplete || run.result.Status != 302 {
		t.Fatalf("resp=%v err=%v followed=%d result=%+v", run.resp, run.err, followed.Load(), run.result)
	}
}

// ---- native count ----

func TestClientCountPassthrough(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		var gotPath, gotQuery string
		var gotBody []byte
		var gotLen int64
		up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotQuery, gotLen = r.URL.Path, r.URL.RawQuery, r.ContentLength
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Request-Id", "req_count")
			w.WriteHeader(201)
			io.WriteString(w, `{"input_tokens": 42}`)
		})
		var reports []Report
		opts := testOptions()
		opts.Report = func(r Report) { reports = append(reports, r) }
		c := testClient(t, opts, up)
		pool := newTestPool(1)
		body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi é"}]}` + "  "
		run := runCount(t, NewCounter(c, pool), countRequest(body, pairsHeader([][2]string{{"Content-Type", "application/json"}})))
		if run.err != nil || run.resp.StatusCode != 201 || string(run.body) != `{"input_tokens": 42}` {
			t.Fatalf("h2=%v resp=%v body=%q err=%v", h2, run.resp, run.body, run.err)
		}
		if gotPath != "/v1/messages/count_tokens" || gotQuery != "beta=true&x=%20y" || string(gotBody) != body || gotLen != int64(len(body)) {
			t.Fatalf("h2=%v upstream path=%q query=%q len=%d body=%q", h2, gotPath, gotQuery, gotLen, gotBody)
		}
		want := provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: 201}
		if run.result != want || !run.result.Valid() {
			t.Fatalf("result = %+v", run.result)
		}
		if inUse, acq, rel := pool.counts(); inUse != 0 || acq != 1 || rel != 1 {
			t.Fatalf("pool inUse=%d acquired=%d released=%d", inUse, acq, rel)
		}
		if len(reports) != 1 || reports[0].Operation != OpCount || reports[0].UpstreamRequestID != "req_count" || reports[0].Status != 201 {
			t.Fatalf("reports = %+v", reports)
		}
	}
}

func TestClientCountCapacityAndContract(t *testing.T) {
	var hits atomic.Int32
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	c := testClient(t, testOptions(), up)

	exhausted := newTestPool(0)
	run := runCount(t, NewCounter(c, exhausted), countRequest(`{"model":"m"}`, nil))
	if run.resp.StatusCode != 429 || run.resp.Header.Get("Retry-After") != "1" ||
		run.result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityExhausted, Status: 429}) {
		t.Fatalf("exhausted: status=%d result=%+v", run.resp.StatusCode, run.result)
	}
	var env struct {
		Type  string                `json:"type"`
		Error struct{ Type string } `json:"error"`
	}
	if json.Unmarshal(run.body, &env) != nil || env.Type != "error" || env.Error.Type != "rate_limit_error" {
		t.Fatalf("429 envelope = %s", run.body)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	req := countRequest(`{"model":"m"}`, nil)
	res := NewCounter(c, newTestPool(1)).Count(ctx, rec, req, &testBody{b: []byte(`{"model":"m"}`)}, anthropicTarget(), nil)
	if res != (provider.RelayResult{Outcome: provider.RelayClientCanceled, Capacity: provider.CapacityCanceled}) || rec.Body.Len() != 0 {
		t.Fatalf("canceled: %+v body=%q", res, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	wrong := transition.Target{Provider: provider.KindOpenAI, RequestedModel: "gpt", SelectionFingerprint: [32]byte{1}}
	pool := newTestPool(1)
	res = NewCounter(c, pool).Count(context.Background(), rec, req, &testBody{b: []byte(`{}`)}, wrong, &modelregistry.Selection{})
	if res.Outcome != provider.RelayLocalError || res.Status != 500 || !res.Valid() {
		t.Fatalf("wrong target: %+v", res)
	}
	if _, acq, _ := pool.counts(); acq != 0 || hits.Load() != 0 {
		t.Fatalf("contract failure acquired=%d hits=%d", acq, hits.Load())
	}
}

// ---- native model detail ----

func TestClientDetailPassthrough(t *testing.T) {
	var gotURI string
	var gotHeader http.Header
	up := startUpstream(t, true, func(w http.ResponseWriter, r *http.Request) {
		gotURI, gotHeader = r.RequestURI, r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "identity")
		w.WriteHeader(404)
		io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"upstream"}}`)
	})
	c := testClient(t, testOptions(), up)
	pool := newTestPool(1)
	models := NewModels(c, newTestPool(1), pool)
	results := make(chan provider.RelayResult, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		results <- models.ServeDetail(r.Context(), w, r, "claude-opus-4-1 [1m]")
	})
	req, _ := http.NewRequest(http.MethodGet, ds.URL+"/anthropic/v1/models/x?beta=true", nil)
	req.Header.Set("Authorization", "Bearer oauth")
	req.Header.Set("X-Codex-Proxy-Key", "cdx_canary")
	resp, err := plainClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	res := <-results
	if resp.StatusCode != 404 || !strings.Contains(string(body), "not_found_error") || resp.Header.Get("Content-Encoding") != "identity" {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if gotURI != "/v1/models/claude-opus-4-1%20%5B1m%5D?beta=true" || gotHeader.Get("Authorization") != "Bearer oauth" ||
		gotHeader.Get("X-Codex-Proxy-Key") != "" {
		t.Fatalf("upstream uri=%q header=%v", gotURI, gotHeader)
	}
	if res != (provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: 404}) {
		t.Fatalf("result = %+v", res)
	}
	if inUse, acq, rel := pool.counts(); inUse != 0 || acq != 1 || rel != 1 {
		t.Fatalf("pool %d %d %d", inUse, acq, rel)
	}
}

// ---- discovery ----

func discover(t *testing.T, m *Models, h http.Header) provider.DiscoveryResult {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://local/anthropic/v1/models", nil)
	if h != nil {
		req.Header = h
	}
	res := m.Discover(req.Context(), req)
	if !res.Valid() {
		t.Fatalf("invalid discovery result %+v", res)
	}
	return res
}

func TestClientDiscoveryValid(t *testing.T) {
	fixture := readFixture(t, "discovery_valid.json")
	var gotURI string
	var gotHeader http.Header
	up := startUpstream(t, true, func(w http.ResponseWriter, r *http.Request) {
		gotURI, gotHeader = r.RequestURI, r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Write(fixture)
	})
	c := testClient(t, testOptions(), up)
	dpool, npool := newTestPool(1), newTestPool(1)
	m := NewModels(c, dpool, npool)
	res := discover(t, m, pairsHeader([][2]string{
		{"Authorization", "Bearer oauth"}, {"Anthropic-Beta", "b1"}, {"Anthropic-Beta", "b2"},
		{"Accept", "text/event-stream"}, {"Accept-Encoding", "gzip"}, {"X-Claude-Code-Session-Id", "s"},
		{"Cookie", "c=1"}, {"If-None-Match", "x"},
	}))
	if res.Status != provider.DiscoveryNative || res.Capacity != provider.CapacityAcquired {
		t.Fatalf("result = %+v", res)
	}
	if gotURI != "/v1/models?limit=1000" {
		t.Fatalf("upstream uri = %q", gotURI)
	}
	delete(gotHeader, "Content-Length")
	want := http.Header{
		"Authorization": {"Bearer oauth"}, "Anthropic-Beta": {"b1", "b2"},
		"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Accept-Encoding": {"identity"},
	}
	if !equalHeader(gotHeader, want) {
		t.Fatalf("discovery headers = %v", gotHeader)
	}
	if res.Catalog.Len() != 3 {
		t.Fatalf("len = %d", res.Catalog.Len())
	}
	var ids []string
	res.Catalog.Range(func(id, record []byte) bool {
		ids = append(ids, string(id))
		if !bytes.Contains(fixture, record) || record[0] != '{' || record[len(record)-1] != '}' ||
			!bytes.Contains(record, []byte(`"id": "`+string(id)+`"`)) {
			t.Errorf("record for %s = %s", id, record)
		}
		return true
	})
	if strings.Join(ids, ",") != "claude-haiku-4-5,claude-opus-4-1,claude-sonnet-4-5" {
		t.Fatalf("order = %v", ids)
	}
	if inUse, _, _ := dpool.counts(); inUse != 1 {
		t.Fatal("discovery slot must stay held until Release")
	}
	if _, acq, _ := npool.counts(); acq != 0 {
		t.Fatal("discovery must not use the native pool")
	}
	cat := res.Catalog.(*Catalog)
	retained := cat.body
	res.Catalog.Release()
	res.Catalog.Release()
	if inUse, _, rel := dpool.counts(); inUse != 0 || rel != 1 {
		t.Fatal("release must free the slot exactly once")
	}
	for _, b := range retained {
		if b != 0 {
			t.Fatal("discovery body not zeroed on release")
		}
	}
}

func equalHeader(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || strings.Join(v, "\x00") != strings.Join(w, "\x00") {
			return false
		}
	}
	return true
}

func TestClientDiscoveryEncoding(t *testing.T) {
	var cases struct {
		Cases []struct {
			Name            string   `json:"name"`
			ContentEncoding []string `json:"content_encoding"`
			Want            string   `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(readFixture(t, "discovery_invalid_encoding.json"), &cases); err != nil {
		t.Fatal(err)
	}
	fixture := readFixture(t, "discovery_valid.json")
	for _, tc := range cases.Cases {
		up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
			for _, v := range tc.ContentEncoding {
				w.Header().Add("Content-Encoding", v)
			}
			w.Write(fixture)
		})
		pool := newTestPool(1)
		res := discover(t, NewModels(testClient(t, testOptions(), up), pool, newTestPool(1)), nil)
		if string(res.Status) != tc.Want {
			t.Errorf("%s: status = %s", tc.Name, res.Status)
		}
		if res.Catalog != nil {
			res.Catalog.Release()
		}
		if inUse, _, _ := pool.counts(); inUse != 0 {
			t.Errorf("%s: slot leaked", tc.Name)
		}
	}
}

func TestClientDiscoveryFallbacks(t *testing.T) {
	fixture := readFixture(t, "discovery_valid.json")
	var hits atomic.Int32
	mode := atomic.Value{}
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch mode.Load().(string) {
		case "status":
			w.WriteHeader(500)
			w.Write(fixture)
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "big":
			w.Write(bytes.Repeat([]byte(" "), 4096))
			w.Write(fixture)
		default:
			w.Write(fixture)
		}
	})
	opts := testOptions()
	opts.DiscoveryTimeout = 150 * time.Millisecond
	opts.DiscoveryMaxBodyBytes = 2048
	c := testClient(t, opts, up)

	res := discover(t, NewModels(c, newTestPool(0), newTestPool(1)), nil)
	if res.Status != provider.DiscoveryFallback || res.Capacity != provider.CapacityExhausted || hits.Load() != 0 {
		t.Fatalf("exhausted: %+v hits=%d", res, hits.Load())
	}
	for _, m := range []string{"status", "slow", "big"} {
		mode.Store(m)
		pool := newTestPool(1)
		res := discover(t, NewModels(c, pool, newTestPool(1)), nil)
		if res.Status != provider.DiscoveryFallback || res.Capacity != provider.CapacityAcquired {
			t.Fatalf("%s: %+v", m, res)
		}
		if inUse, acq, rel := pool.counts(); inUse != 0 || acq != 1 || rel != 1 {
			t.Fatalf("%s: slot %d %d %d", m, inUse, acq, rel)
		}
	}
	// Transport failure: closed port.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	res = discover(t, NewModels(testClientFor(t, opts, "http://"+addr, nil), newTestPool(1), newTestPool(1)), nil)
	if res.Status != provider.DiscoveryFallback {
		t.Fatalf("transport failure: %+v", res)
	}
	// Client cancellation.
	mode.Store("slow")
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "http://local/anthropic/v1/models", nil).WithContext(ctx)
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	pool := newTestPool(1)
	res = NewModels(c, pool, newTestPool(1)).Discover(ctx, req)
	if res.Status != provider.DiscoveryCanceled || !res.Valid() {
		t.Fatalf("canceled: %+v", res)
	}
	if inUse, _, _ := pool.counts(); inUse != 0 {
		t.Fatal("canceled discovery leaked its slot")
	}
}

func TestClientDiscoveryEnvelope(t *testing.T) {
	rec := func(id string) string { return `{"id":"` + id + `","type":"model"}` }
	valid := func(data string, extra string) string {
		return `{"data":[` + data + `],"has_more":false` + extra + `}`
	}
	cases := []struct {
		name string
		body string
		ok   bool
		n    int
	}{
		{"valid", valid(rec("b")+","+rec("a"), `,"first_id":"b","last_id":"a"`), true, 2},
		{"empty_null_ids", valid("", `,"first_id":null,"last_id":null`), true, 0},
		{"unknown_root_discarded", valid(rec("a"), `,"x":{"y":[1,2,"z"]}`), true, 1},
		{"escaped_key_counts_as_data", `{"d\u0061ta":[],"has_more":false}`, true, 0},
		{"trailing_data", valid(rec("a"), "") + " {}", false, 0},
		{"has_more_true", `{"data":[],"has_more":true}`, false, 0},
		{"missing_has_more", `{"data":[]}`, false, 0},
		{"missing_data", `{"has_more":false}`, false, 0},
		{"has_more_not_bool", `{"data":[],"has_more":0}`, false, 0},
		{"duplicate_data", `{"data":[],"data":[],"has_more":false}`, false, 0},
		{"duplicate_escaped_data", `{"data":[],"d\u0061ta":[],"has_more":false}`, false, 0},
		{"duplicate_has_more", `{"data":[],"has_more":false,"has_more":false}`, false, 0},
		{"duplicate_first_id", valid(rec("a"), `,"first_id":"a","first_id":"a"`), false, 0},
		{"first_id_mismatch", valid(rec("a")+","+rec("b"), `,"first_id":"b"`), false, 0},
		{"last_id_mismatch", valid(rec("a")+","+rec("b"), `,"last_id":"a"`), false, 0},
		{"empty_data_with_id", valid("", `,"first_id":"a"`), false, 0},
		{"empty_first_id", valid(rec("a"), `,"first_id":""`), false, 0},
		{"record_not_object", valid(`"a"`, ""), false, 0},
		{"record_missing_id", valid(`{"type":"model"}`, ""), false, 0},
		{"record_duplicate_id_key", valid(`{"id":"a","id":"b"}`, ""), false, 0},
		{"record_empty_id", valid(rec(""), ""), false, 0},
		{"record_numeric_id", valid(`{"id":1}`, ""), false, 0},
		{"record_escaped_id", valid(`{"id":"cl\u0061ude"}`, ""), false, 0},
		{"record_control_id", valid(`{"id":"a\tb"}`, ""), false, 0},
		{"duplicate_native_id", valid(rec("a")+","+rec("a"), ""), false, 0},
		{"invalid_utf8", valid(`{"id":"a","n":"`+"\xff"+`"}`, ""), false, 0},
		{"bad_escape", valid(`{"id":"a","n":"\q"}`, ""), false, 0},
		{"bad_number", valid(`{"id":"a","n":01}`, ""), false, 0},
		{"root_array", `[]`, false, 0},
		{"truncated", `{"data":[`, false, 0},
		{"too_deep", valid(`{"id":"a","n":`+strings.Repeat("[", 100)+strings.Repeat("]", 100)+`}`, ""), false, 0},
		{"too_many_models", valid(rec("a")+","+rec("b")+","+rec("c"), ""), false, 0},
	}
	for _, tc := range cases {
		spans, ok := parseDiscovery([]byte(tc.body), 2+boolInt(tc.name != "too_many_models"))
		if ok != tc.ok || (ok && len(spans) != tc.n) {
			t.Errorf("%s: ok=%v n=%d", tc.name, ok, len(spans))
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestClientDetailRejectsDotSegments(t *testing.T) {
	var hits atomic.Int32
	up := startUpstream(t, false, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	pool := newTestPool(1)
	m := NewModels(testClient(t, testOptions(), up), newTestPool(1), pool)
	for _, model := range []string{".", ".."} {
		rec := httptest.NewRecorder()
		res := m.ServeDetail(context.Background(), rec, httptest.NewRequest(http.MethodGet, "http://local/anthropic/v1/models/x", nil), model)
		if rec.Code != 400 || res.Outcome != provider.RelayLocalError || res.Status != 400 || !res.Valid() {
			t.Fatalf("%q: code=%d result=%+v", model, rec.Code, res)
		}
	}
	if _, acq, _ := pool.counts(); acq != 0 || hits.Load() != 0 {
		t.Fatalf("acquired=%d hits=%d", acq, hits.Load())
	}
}

type panicTransport struct{}

func (panicTransport) RoundTrip(*http.Request) (*http.Response, error) { panic("transport panic") }

func TestClientDiscoveryReleasesSlotOnPanic(t *testing.T) {
	c, err := newClient("http://127.0.0.1:9", panicTransport{}, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	pool := newTestPool(1)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected the fetch panic to propagate")
			}
		}()
		discover(t, NewModels(c, pool, newTestPool(1)), nil)
	}()
	if inUse, acq, rel := pool.counts(); inUse != 0 || acq != 1 || rel != 1 {
		t.Fatalf("slot after panic: inUse=%d acquired=%d released=%d", inUse, acq, rel)
	}
}

func TestClientAmbiguousHeadersBeforeCapacity(t *testing.T) {
	up := startUpstream(t, false, func(http.ResponseWriter, *http.Request) {})
	exhausted := newTestPool(0)
	h := pairsHeader([][2]string{{"Authorization", "Bearer a"}, {"Authorization", "Bearer b"}})
	run := runCount(t, NewCounter(testClient(t, testOptions(), up), exhausted), countRequest(`{}`, h))
	if run.resp.StatusCode != 400 ||
		run.result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityNotRequired, Status: 400}) {
		t.Fatalf("status=%d result=%+v", run.resp.StatusCode, run.result)
	}
}
