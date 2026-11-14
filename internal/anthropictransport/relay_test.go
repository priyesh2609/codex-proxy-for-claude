package anthropictransport

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/store"
)

// rawUpstream serves hand-written HTTP/1.1 responses. serve is called once
// per request read from a connection; returning false closes it.
func rawUpstream(t *testing.T, serve func(conn net.Conn, req *http.Request, n int) bool) (string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var conns, reqs atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					io.Copy(io.Discard, req.Body)
					if !serve(conn, req, int(reqs.Add(1))) {
						return
					}
				}
			}()
		}
	}()
	return "http://" + ln.Addr().String(), &conns, &reqs
}

type responseFixture struct {
	Status  int         `json:"status"`
	Body    string      `json:"body"`
	Headers [][2]string `json:"headers"`
	Want    [][2]string `json:"want"`
}

func loadResponseFixture(t *testing.T, name string) responseFixture {
	var f responseFixture
	if err := json.Unmarshal(readFixture(t, name), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func writeRaw(conn net.Conn, f responseFixture) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", f.Status, http.StatusText(f.Status))
	for _, h := range f.Headers {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(f.Body), f.Body)
	conn.Write(b.Bytes())
}

// withoutFraming drops headers the downstream Go server always generates.
func withoutFraming(h http.Header) http.Header {
	out := h.Clone()
	delete(out, "Date")
	return out
}

func TestRelayResponseHeaderDenylist(t *testing.T) {
	f := loadResponseFixture(t, "response_headers.json")
	origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool { writeRaw(conn, f); return false })
	c := testClientFor(t, testOptions(), origin, nil)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != f.Status || string(run.body) != f.Body {
		t.Fatalf("status=%v body=%q err=%v", run.resp, run.body, run.err)
	}
	if got, want := withoutFraming(run.resp.Header), pairsHeader(f.Want); !equalHeader(got, want) {
		t.Fatalf("headers\n got %v\nwant %v", got, want)
	}
	if run.resp.ContentLength != -1 {
		t.Fatalf("upstream Content-Length must not be forwarded, got %d", run.resp.ContentLength)
	}
	if run.result != (provider.RelayResult{Outcome: provider.RelayComplete, Capacity: provider.CapacityAcquired, Status: f.Status}) {
		t.Fatalf("result = %+v", run.result)
	}
}

func TestRelay3xxPreservedWithoutTargets(t *testing.T) {
	f := loadResponseFixture(t, "response_3xx.json")
	origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool { writeRaw(conn, f); return false })
	c := testClientFor(t, testOptions(), origin, nil)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != 307 || string(run.body) != f.Body ||
		!equalHeader(withoutFraming(run.resp.Header), pairsHeader(f.Want)) {
		t.Fatalf("resp=%v body=%q err=%v", run.resp, run.body, run.err)
	}
}

func TestRedirectFollowingClientCannotLeakCredentials(t *testing.T) {
	var attacker atomic.Int32
	attackerSrv := downstream(t, func(w http.ResponseWriter, r *http.Request) { attacker.Add(1) })
	attackerURL := attackerSrv.URL
	f := loadResponseFixture(t, "response_3xx.json")
	for i := range f.Headers {
		v := strings.ReplaceAll(f.Headers[i][1], "ATTACKER_HOSTPORT", strings.TrimPrefix(attackerURL, "http://"))
		f.Headers[i][1] = strings.ReplaceAll(v, "ATTACKER", attackerURL)
	}
	var upstreamAuth, upstreamKey, upstreamLocal atomic.Value
	origin, _, _ := rawUpstream(t, func(conn net.Conn, r *http.Request, _ int) bool {
		upstreamAuth.Store(r.Header.Get("Authorization"))
		upstreamKey.Store(r.Header.Get("X-Api-Key"))
		upstreamLocal.Store(r.Header.Get("X-Codex-Proxy-Key"))
		writeRaw(conn, f)
		return false
	})
	c := testClientFor(t, testOptions(), origin, nil)
	for _, op := range []string{"count", "detail"} {
		attacker.Store(0)
		models := NewModels(c, newTestPool(1), newTestPool(1))
		counter := NewCounter(c, newTestPool(1))
		results := make(chan provider.RelayResult, 4)
		ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if op == "count" {
				results <- counter.Count(r.Context(), w, r, &testBody{b: raw}, anthropicTarget(), nil)
			} else {
				results <- models.ServeDetail(r.Context(), w, r, "claude-opus-4-1")
			}
		})
		// A default client follows redirects and would resend credentials.
		follower := &http.Client{Transport: &http.Transport{Proxy: nil}}
		method, body := http.MethodPost, io.Reader(strings.NewReader(`{"model":"m"}`))
		if op == "detail" {
			method, body = http.MethodGet, nil
		}
		req, _ := http.NewRequest(method, ds.URL+"/anthropic/v1/x", body)
		req.Header.Set("Authorization", "Bearer oauth-canary")
		req.Header.Set("X-Api-Key", "sk-ant-canary")
		req.Header.Set("X-Codex-Proxy-Key", "cdx_local_canary")
		resp, err := follower.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		res := <-results
		if attacker.Load() != 0 {
			t.Fatalf("%s: attacker endpoint received %d requests", op, attacker.Load())
		}
		if resp.StatusCode != 307 || string(got) != f.Body || resp.Request.URL.Host != strings.TrimPrefix(ds.URL, "http://") {
			t.Fatalf("%s: status=%d body=%q final=%v", op, resp.StatusCode, got, resp.Request.URL)
		}
		for _, h := range []string{"Location", "Refresh", "Alt-Svc"} {
			if resp.Header.Get(h) != "" {
				t.Fatalf("%s: %s leaked", op, h)
			}
		}
		if res.Outcome != provider.RelayComplete || res.Status != 307 {
			t.Fatalf("%s: result %+v", op, res)
		}
		if upstreamAuth.Load() != "Bearer oauth-canary" || upstreamKey.Load() != "sk-ant-canary" || upstreamLocal.Load() != "" {
			t.Fatalf("%s: upstream credentials %v %v %v", op, upstreamAuth.Load(), upstreamKey.Load(), upstreamLocal.Load())
		}
	}
}

// ---- trailers ----

func TestTrailerHTTP1Raw(t *testing.T) {
	// The fixture is stored with LF line endings; the wire uses CRLF.
	raw := bytes.ReplaceAll(readStreamFixture(t, "h1_trailers.raw"), []byte("\n"), []byte("\r\n"))
	origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool { conn.Write(raw); return false })
	c := testClientFor(t, testOptions(), origin, nil)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || string(run.body) != `{"a":42}` {
		t.Fatalf("body=%q err=%v", run.body, run.err)
	}
	want := http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"identity"}, "X-Multi": {"one", "two"}}
	if got := withoutFraming(run.resp.Header); !equalHeader(got, want) {
		t.Fatalf("headers %v", got)
	}
	if !equalHeader(run.resp.Trailer, http.Header{"X-Checksum": {"c1", "c2"}}) {
		t.Fatalf("trailers %v", run.resp.Trailer)
	}
}

func TestTrailerHTTP2(t *testing.T) {
	var f struct {
		Status       int         `json:"status"`
		Body         string      `json:"body"`
		Headers      [][2]string `json:"headers"`
		Declared     []string    `json:"declared_trailers"`
		Trailers     [][2]string `json:"trailers"`
		WantHeaders  [][2]string `json:"want_headers"`
		WantDeclared []string    `json:"want_declared"`
		WantTrailers [][2]string `json:"want_trailers"`
	}
	if err := json.Unmarshal(readFixture(t, "h2_trailers.json"), &f); err != nil {
		t.Fatal(err)
	}
	up := startUpstream(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("upstream proto %s", r.Proto)
		}
		for _, h := range f.Headers {
			w.Header().Add(h[0], h[1])
		}
		w.Header()["Date"] = nil
		w.Header().Set("Trailer", strings.Join(f.Declared, ", "))
		w.WriteHeader(f.Status)
		io.WriteString(w, f.Body)
		for _, tr := range f.Trailers {
			w.Header().Add(tr[0], tr[1])
		}
	})
	run := runCount(t, NewCounter(testClient(t, testOptions(), up), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != f.Status || string(run.body) != f.Body {
		t.Fatalf("resp=%v body=%q err=%v", run.resp, run.body, run.err)
	}
	want := pairsHeader(f.WantHeaders)
	if got := withoutFraming(run.resp.Header); !equalHeader(got, want) {
		t.Fatalf("headers %v", got)
	}
	if len(run.resp.Trailer) != len(f.WantDeclared) || !equalHeader(run.resp.Trailer, pairsHeader(f.WantTrailers)) {
		t.Fatalf("trailers %v", run.resp.Trailer)
	}
}

// ---- aggregate response metadata ----

func TestMetadataBudgetBoundaries(t *testing.T) {
	h := http.Header{"Ab": {"xyz", "q"}} // (2+3+4)+(2+1+4) = 16
	if fieldsCost(h) != 16 {
		t.Fatalf("fieldsCost = %d", fieldsCost(h))
	}
	if trailerNamesCost(http.Header{"X-T": nil}) != int64(len("Trailer")+3+4) {
		t.Fatal("declared trailer name cost")
	}
	for _, tc := range []struct {
		limit int64
		ok    bool
	}{{15, false}, {16, true}, {17, true}} {
		b := metadataBudget{limit: tc.limit}
		if b.addFields(h) != tc.ok {
			t.Errorf("limit %d: ok != %v", tc.limit, tc.ok)
		}
	}
	// Not reset between headers and trailers.
	b := metadataBudget{limit: 32}
	if !b.addFields(h) || !b.addFields(h) || b.addFields(http.Header{"A": {""}}) {
		t.Fatal("aggregate must span blocks")
	}
}

// padServer declares one padded trailer plus extra declared-but-unsent
// trailer names, and pads one header. Each extra declared name costs the
// accountant more than its raw bytes, which lets HTTP/1.1 reach the exact
// aggregate boundary below net/http's raw per-block header limit.
func padServer(hp, tp *atomic.Int64, extraNames int) http.HandlerFunc {
	declared := "X-Tpad"
	for i := 0; i < extraNames; i++ {
		declared += fmt.Sprintf(", X-D%03d", i)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header()["Date"] = nil
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Pad", strings.Repeat("h", int(hp.Load())))
		if tp.Load() >= 0 {
			w.Header().Set("Trailer", declared)
		}
		w.WriteHeader(200)
		io.WriteString(w, "{}")
		if tp.Load() >= 0 {
			w.(http.Flusher).Flush()
			w.Header().Set("X-Tpad", strings.Repeat("t", int(tp.Load())))
		}
	}
}

// lastReason captures the reason of the most recent transport report.
func lastReason(opts *Options) *atomic.Value {
	var v atomic.Value
	v.Store("")
	opts.Report = func(r Report) { v.Store(r.Reason) }
	return &v
}

// probeCost measures the accountant's view of one padded response through
// the client's real transport.
func probeCost(t *testing.T, c *Client, origin string) int64 {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, origin+"/v1/messages/count_tokens", strings.NewReader("{}"))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cost := fieldsCost(resp.Header) + trailerNamesCost(resp.Trailer)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return cost + fieldsCost(resp.Trailer)
}

func TestMetadataAggregateBoundaries(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		var hp, tp atomic.Int64
		// The downstream is HTTP/1.1, whose clients cap a trailer block at a
		// 4 KiB read buffer, so the initial block carries the padding and
		// the one-byte delta lands in the trailer value after commitment.
		up := startUpstream(t, h2, padServer(&hp, &tp, 300))
		opts := testOptions()
		reason := lastReason(&opts)
		c := testClient(t, opts, up)
		hp.Store(10)
		tp.Store(10)
		base := probeCost(t, c, up.URL) - 20
		header := MaxResponseMetadataBytes - base - 100
		for _, delta := range []int64{-1, 0, 1} {
			hp.Store(header)
			tp.Store(MaxResponseMetadataBytes - base - header + delta)
			run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
			if delta <= 0 {
				if run.err != nil || run.result.Outcome != provider.RelayComplete || len(run.resp.Trailer.Get("X-Tpad")) != int(tp.Load()) {
					t.Fatalf("h2=%v delta=%d: err=%v result=%+v", h2, delta, run.err, run.result)
				}
				continue
			}
			if run.resp == nil || run.resp.StatusCode != 200 || run.err == nil ||
				run.result != (provider.RelayResult{Outcome: provider.RelayStreamFailure, Capacity: provider.CapacityAcquired, Status: 200}) {
				t.Fatalf("h2=%v one byte over: resp=%v err=%v result=%+v", h2, run.resp, run.err, run.result)
			}
			if reason.Load() != "metadata" {
				t.Fatalf("h2=%v one byte over failed for %v, not the aggregate accountant", h2, reason.Load())
			}
		}
	}
}

func TestMetadataInitialBlockOverflow(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		var hp, tp atomic.Int64
		tp.Store(-1)
		up := startUpstream(t, h2, padServer(&hp, &tp, 0))
		opts := testOptions()
		reason := lastReason(&opts)
		c := testClient(t, opts, up)
		hp.Store(10)
		base := probeCost(t, c, up.URL) - 10
		sizes := []int64{MaxResponseMetadataBytes + 64} // per-block transport limit
		if h2 {
			// HTTP/2's header-list allowance exceeds the aggregate policy,
			// so exact and one-over isolate the proxy's own accountant.
			sizes = append(sizes, MaxResponseMetadataBytes-base, MaxResponseMetadataBytes-base+1)
		}
		for _, size := range sizes {
			hp.Store(size)
			run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
			if size == MaxResponseMetadataBytes-base {
				if run.err != nil || run.resp.StatusCode != 200 || run.result.Outcome != provider.RelayComplete {
					t.Fatalf("h2=%v exact: status=%v result=%+v", h2, run.resp, run.result)
				}
				continue
			}
			if run.err != nil || run.resp.StatusCode != 502 ||
				run.result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: 502}) {
				t.Fatalf("h2=%v size=%d: resp=%v result=%+v", h2, size, run.resp, run.result)
			}
			// HTTP/1.1's raw per-block limit trips inside net/http first;
			// HTTP/2's header-list slack leaves every case to the accountant.
			want := "metadata"
			if !h2 && size == MaxResponseMetadataBytes+64 {
				want = "transport"
			}
			if reason.Load() != want {
				t.Fatalf("h2=%v size=%d: reason %v, want %s", h2, size, reason.Load(), want)
			}
		}
	}
}

// TestMetadataRetainedAllocationHTTP2 presents a near-cap initial block and a
// near-cap trailer block: each is individually accepted by the transport, so
// the standard library retains both (the E_peak term), and the aggregate
// policy rejects the response after commitment without a third copy.
func TestMetadataRetainedAllocationHTTP2(t *testing.T) {
	var hp, tp atomic.Int64
	hp.Store(900_000)
	tp.Store(900_000)
	up := startUpstream(t, true, padServer(&hp, &tp, 0))
	opts := testOptions()
	reason := lastReason(&opts)
	c := testClient(t, opts, up)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err == nil || run.result.Outcome != provider.RelayStreamFailure || reason.Load() != "metadata" {
		t.Fatalf("err=%v result=%+v", run.err, run.result)
	}
}

// ---- failures before commitment ----

func TestRelayNoRetry(t *testing.T) {
	origin, conns, reqs := rawUpstream(t, func(conn net.Conn, _ *http.Request, n int) bool {
		if n == 1 {
			io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
			return true
		}
		return false // read the request, then drop the reused connection
	})
	c := testClientFor(t, testOptions(), origin, nil)
	counter := NewCounter(c, newTestPool(1))
	if run := runCount(t, counter, countRequest(`{"model":"m"}`, nil)); run.result.Status != 200 {
		t.Fatalf("first: %+v", run.result)
	}
	run := runCount(t, counter, countRequest(`{"model":"m"}`, nil))
	if run.resp.StatusCode != 502 || run.result.Outcome != provider.RelayLocalError {
		t.Fatalf("second: status=%d result=%+v", run.resp.StatusCode, run.result)
	}
	time.Sleep(50 * time.Millisecond)
	if reqs.Load() != 2 || conns.Load() != 1 {
		t.Fatalf("retry detected: requests=%d conns=%d", reqs.Load(), conns.Load())
	}
}

func TestRelayConnectFailureAndHeaderTimeout(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	c := testClientFor(t, testOptions(), "http://"+addr, nil)
	run := runCount(t, NewCounter(c, newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.resp.StatusCode != 502 || run.result.Outcome != provider.RelayLocalError {
		t.Fatalf("connect failure: %d %+v", run.resp.StatusCode, run.result)
	}
	for _, h2 := range []bool{false, true} {
		up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})
		opts := testOptions()
		opts.ResponseHeaderTimeout = 100 * time.Millisecond
		run := runCount(t, NewCounter(testClient(t, opts, up), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
		if run.resp.StatusCode != 504 || run.result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: 504}) {
			t.Fatalf("h2=%v header timeout: %d %+v", h2, run.resp.StatusCode, run.result)
		}
	}
}

// ---- idle, downstream stall, cancellation ----

func TestIdleTimeoutAfterCommit(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		canceled := make(chan struct{})
		up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: ping\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-time.After(5 * time.Second):
			}
		})
		opts := testOptions()
		opts.ResponseBodyIdleTimeout = 150 * time.Millisecond
		run := runCount(t, NewCounter(testClient(t, opts, up), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
		if run.resp == nil || run.resp.StatusCode != 200 || run.err == nil || string(run.body) != "event: ping\ndata: {}\n\n" ||
			run.result != (provider.RelayResult{Outcome: provider.RelayStreamFailure, Capacity: provider.CapacityAcquired, Status: 200}) {
			t.Fatalf("h2=%v: err=%v body=%q result=%+v", h2, run.err, run.body, run.result)
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatalf("h2=%v: upstream not canceled", h2)
		}
	}
}

func TestIdleProgressResetsDeadline(t *testing.T) {
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 8; i++ {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
	})
	opts := testOptions()
	opts.ResponseBodyIdleTimeout = 150 * time.Millisecond
	run := runCount(t, NewCounter(testClient(t, opts, up), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || string(run.body) != "xxxxxxxx" || run.result.Outcome != provider.RelayComplete {
		t.Fatalf("err=%v body=%q result=%+v", run.err, run.body, run.result)
	}
}

func TestDownstreamBlockedWriter(t *testing.T) {
	canceled := make(chan struct{})
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		defer close(canceled)
		for i := 0; i < 512; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if r.Context().Err() != nil {
				return
			}
		}
		t.Error("upstream never canceled")
	})
	opts := testOptions()
	opts.DownstreamWriteTimeout = 200 * time.Millisecond
	pool := newTestPool(1)
	counter := NewCounter(testClient(t, opts, up), pool)
	results := make(chan provider.RelayResult, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		results <- counter.Count(r.Context(), w, r, &testBody{b: raw}, anthropicTarget(), nil)
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(ds.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	io.WriteString(conn, "POST /anthropic/v1/messages/count_tokens HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	select {
	case res := <-results:
		if res != (provider.RelayResult{Outcome: provider.RelayDownstreamStall, Capacity: provider.CapacityAcquired, Status: 200}) {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked writer never detected")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not canceled after downstream stall")
	}
	if inUse, _, rel := pool.counts(); inUse != 0 || rel != 1 {
		t.Fatal("capacity not released after stall")
	}
}

// cancelOnce streams from upstream and cancels the downstream client after
// the first event.
func cancelOnce(t *testing.T, counter *Counter, ds string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ds+"/anthropic/v1/messages/count_tokens", strings.NewReader(`{}`))
	resp, err := plainClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
}

func streamingUpstream(canceled chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := io.WriteString(w, "event: ping\ndata: {}\n\n"); err != nil {
				break
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				if canceled != nil {
					canceled <- struct{}{}
				}
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func TestCancellationPropagates(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		canceled := make(chan struct{}, 1)
		up := startUpstream(t, h2, streamingUpstream(canceled))
		pool := newTestPool(1)
		counter := NewCounter(testClient(t, testOptions(), up), pool)
		results := make(chan provider.RelayResult, 1)
		ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
			io.ReadAll(r.Body)
			results <- counter.Count(r.Context(), w, r, &testBody{b: []byte(`{}`)}, anthropicTarget(), nil)
		})
		cancelOnce(t, counter, ds.URL)
		select {
		case res := <-results:
			if res.Outcome != provider.RelayClientCanceled || !res.Valid() {
				t.Fatalf("h2=%v result %+v", h2, res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not observe cancellation")
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatalf("h2=%v upstream not canceled", h2)
		}
		if inUse, _, _ := pool.counts(); inUse != 0 {
			t.Fatal("slot leaked on cancellation")
		}
	}
}

func openFDs() int {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

func TestCancellationConvergence(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		up := startUpstream(t, h2, streamingUpstream(nil))
		c := testClient(t, testOptions(), up)
		counter := NewCounter(c, newTestPool(4))
		done := make(chan struct{}, 64)
		ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
			io.ReadAll(r.Body)
			counter.Count(r.Context(), w, r, &testBody{b: []byte(`{}`)}, anthropicTarget(), nil)
			done <- struct{}{}
		})
		settle := func() {
			c.CloseIdleConnections()
			plainClient().CloseIdleConnections()
		}
		cancelOnce(t, counter, ds.URL)
		<-done
		settle()
		time.Sleep(100 * time.Millisecond)
		baseG, baseFD := runtime.NumGoroutine(), openFDs()
		for i := 0; i < 15; i++ {
			cancelOnce(t, counter, ds.URL)
			<-done
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			settle()
			g, fd := runtime.NumGoroutine(), openFDs()
			if g <= baseG+2 && fd <= baseFD+2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("h2=%v no convergence: goroutines %d->%d fds %d->%d", h2, baseG, g, baseFD, fd)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// ---- inference relay with usage observation ----

func relayVia(t *testing.T, c *Client, spec func(r *http.Request, raw []byte) relaySpec) (chan relayResult, string) {
	t.Helper()
	results := make(chan relayResult, 1)
	ds := downstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		results <- c.relay(r.Context(), w, spec(r, raw))
	})
	return results, ds.URL
}

func inferenceSpec(r *http.Request, raw []byte) relaySpec {
	h, _ := nativeRequestHeaders(r.Header, nil)
	return relaySpec{Operation: OpInference, Method: http.MethodPost, Path: "/v1/messages", RawQuery: r.URL.RawQuery,
		Header: h, Body: &testBody{b: raw}, Observe: true}
}

func TestRelaySSEPassthroughAndObservation(t *testing.T) {
	stream := readStreamFixture(t, "sse_cumulative_usage.txt")
	split := bytes.Index(stream, []byte("event: content_block_start"))
	for _, h2 := range []bool{false, true} {
		gate := make(chan struct{})
		up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Request-Id", "req_stream")
			w.Write(stream[:split])
			w.(http.Flusher).Flush()
			select {
			case <-gate:
			case <-time.After(5 * time.Second):
				return
			}
			w.Write(stream[split:])
		})
		results, ds := relayVia(t, testClient(t, testOptions(), up), inferenceSpec)
		resp, err := plainClient().Post(ds+"/anthropic/v1/messages?beta=true", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, split)
		if _, err := io.ReadFull(resp.Body, first); err != nil || !bytes.Equal(first, stream[:split]) {
			t.Fatalf("h2=%v first flush: %q %v", h2, first, err)
		}
		close(gate)
		rest, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !bytes.Equal(append(first, rest...), stream) || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
			t.Fatalf("h2=%v stream bytes changed", h2)
		}
		res := <-results
		if res.Outcome != provider.RelayComplete || res.Status != 200 || !res.Committed || res.UpstreamRequestID != "req_stream" {
			t.Fatalf("h2=%v result %+v", h2, res)
		}
		if res.Observation.Outcome != ObservationRecorded || sseUsage(res.Observation) != [4]int64{120, 15, 400, 30} ||
			res.Observation.Usage.UpstreamRequestID != "req_stream" || res.Observation.Usage.Status != 200 {
			t.Fatalf("h2=%v observation %+v", h2, res.Observation)
		}
	}
}

func TestObserverNonstreamCapDetachesWithoutAffectingRelay(t *testing.T) {
	body := `{"id":"msg","content":[{"type":"text","text":"` + strings.Repeat("a", 1000) + `"}],"usage":{"input_tokens":3,"output_tokens":4}}`
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "bad id with spaces")
		io.WriteString(w, body)
	})
	for _, tc := range []struct {
		cap  int64
		want ObservationOutcome
	}{{int64(len(body)), ObservationRecorded}, {int64(len(body) - 1), ObservationOverflow}} {
		opts := testOptions()
		opts.NonstreamObservationBytes = tc.cap
		results, ds := relayVia(t, testClient(t, opts, up), inferenceSpec)
		resp, err := plainClient().Post(ds+"/anthropic/v1/messages", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		res := <-results
		if string(got) != body || res.Outcome != provider.RelayComplete {
			t.Fatalf("cap=%d relay changed: %+v", tc.cap, res)
		}
		if res.Observation.Outcome != tc.want || res.UpstreamRequestID != "" {
			t.Fatalf("cap=%d observation %+v id=%q", tc.cap, res.Observation, res.UpstreamRequestID)
		}
		if tc.want == ObservationRecorded && sseUsage(res.Observation) != [4]int64{3, 4, 0, 0} {
			t.Fatalf("usage %+v", res.Observation)
		}
	}
}

// ---- behind the real internal/httpserver middleware chain ----

// middlewareServer mounts handler as the Anthropic surface behind the
// production admission chain (request ID, audit, recovery, local key,
// protected slot, bounded body) and returns its URL and a local key.
func middlewareServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body provider.BodyView)) (string, string) {
	t.Helper()
	database, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	keys := clientkeys.New(database)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "u", Device: "d", Application: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	chain := httpserver.NewHandlerWithOptions(health.NewRegistry(), 1<<20, httpserver.HandlerOptions{
		Keys: keys,
		Anthropic: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, ok := httpserver.BodyFromContext(r.Context())
			if !ok {
				t.Error("no body view in context")
				return
			}
			handler(w, r, body)
		}),
	})
	srv := httptest.NewServer(chain)
	t.Cleanup(srv.Close)
	return srv.URL, issued.Plaintext
}

func TestDownstreamStallBehindMiddleware(t *testing.T) {
	canceled := make(chan struct{})
	chunk := bytes.Repeat([]byte("z"), 1<<20)
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		defer close(canceled)
		for i := 0; i < 512 && r.Context().Err() == nil; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	opts := testOptions()
	opts.DownstreamWriteTimeout = 200 * time.Millisecond
	reason := lastReason(&opts)
	pool := newTestPool(1)
	counter := NewCounter(testClient(t, opts, up), pool)
	results := make(chan provider.RelayResult, 1)
	ds, key := middlewareServer(t, func(w http.ResponseWriter, r *http.Request, body provider.BodyView) {
		results <- counter.Count(r.Context(), w, r, body, anthropicTarget(), nil)
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(ds, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(conn, "POST /anthropic/v1/messages/count_tokens HTTP/1.1\r\nHost: x\r\n%s: %s\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}",
		httpserver.LocalKeyHeader, key)
	select {
	case res := <-results:
		if res != (provider.RelayResult{Outcome: provider.RelayDownstreamStall, Capacity: provider.CapacityAcquired, Status: 200}) {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stall never detected behind the middleware chain")
	}
	if inUse, _, rel := pool.counts(); inUse != 0 || rel != 1 || reason.Load() != "downstream_stall" {
		t.Fatalf("inUse=%d released=%d reason=%v", inUse, rel, reason.Load())
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not canceled")
	}
}

// resetAfterCommit commits a chunked SSE response upstream, sends one
// partial chunk, then resets the connection.
func resetAfterCommit(t *testing.T) string {
	origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool {
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n6\r\nevent:\r\n")
		time.Sleep(50 * time.Millisecond)
		conn.(*net.TCPConn).SetLinger(0)
		return false
	})
	return origin
}

// noHijackWriter supports write deadlines and flushing but not hijacking,
// forcing the http.ErrAbortHandler abort path.
type noHijackWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w noHijackWriter) SetWriteDeadline(d time.Time) error { return w.rc.SetWriteDeadline(d) }
func (w noHijackWriter) FlushError() error                  { return w.rc.Flush() }

func TestDownstreamAbortAfterUpstreamResetBehindMiddleware(t *testing.T) {
	for _, hijack := range []bool{true, false} {
		opts := testOptions()
		reason := lastReason(&opts)
		pool := newTestPool(1)
		counter := NewCounter(testClientFor(t, opts, resetAfterCommit(t), nil), pool)
		results := make(chan provider.RelayResult, 1)
		finished := make(chan struct{})
		ds, key := middlewareServer(t, func(w http.ResponseWriter, r *http.Request, body provider.BodyView) {
			defer close(finished)
			if !hijack {
				w = noHijackWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
			}
			results <- counter.Count(r.Context(), w, r, body, anthropicTarget(), nil)
		})
		req, _ := http.NewRequest(http.MethodPost, ds+"/anthropic/v1/messages/count_tokens", strings.NewReader(`{}`))
		req.Header.Set(httpserver.LocalKeyHeader, key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := plainClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(got) != "event:" || rerr == nil {
			t.Fatalf("hijack=%v: client saw a clean end: status=%d body=%q err=%v", hijack, resp.StatusCode, got, rerr)
		}
		<-finished
		if hijack {
			if res := <-results; res != (provider.RelayResult{Outcome: provider.RelayStreamFailure, Capacity: provider.CapacityAcquired, Status: 200}) {
				t.Fatalf("result %+v", res)
			}
		} else if len(results) != 0 {
			t.Fatal("abort-handler path must unwind instead of returning")
		}
		if inUse, _, rel := pool.counts(); inUse != 0 || rel != 1 || reason.Load() != "upstream_body" {
			t.Fatalf("hijack=%v inUse=%d released=%d reason=%v", hijack, inUse, rel, reason.Load())
		}
	}
}

func TestRelayWriteDeadlineUnsupportedIsContractFailure(t *testing.T) {
	var hits atomic.Int32
	up := startUpstream(t, false, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	pool := newTestPool(1)
	rec := httptest.NewRecorder() // no SetWriteDeadline support
	req := countRequest(`{}`, nil)
	res := NewCounter(testClient(t, testOptions(), up), pool).Count(context.Background(), rec, req,
		&testBody{b: []byte(`{}`)}, anthropicTarget(), nil)
	if res != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: 500}) ||
		rec.Code != 500 || hits.Load() != 0 {
		t.Fatalf("result=%+v code=%d hits=%d", res, rec.Code, hits.Load())
	}
	if inUse, _, rel := pool.counts(); inUse != 0 || rel != 1 {
		t.Fatal("capacity not released")
	}
}

func TestObserverEncodedResponseNotApplicable(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, `{"usage":{"input_tokens":3,"output_tokens":4}}`)
	zw.Close()
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz.Bytes())
	})
	results, ds := relayVia(t, testClient(t, testOptions(), up), inferenceSpec)
	req, _ := http.NewRequest(http.MethodPost, ds+"/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := plainClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	res := <-results
	if !bytes.Equal(got, gz.Bytes()) || resp.Header.Get("Content-Encoding") != "gzip" || res.Outcome != provider.RelayComplete {
		t.Fatalf("encoded relay changed: %+v", res)
	}
	if res.Observation.Outcome != ObservationNotApplicable || res.Observation.Usage != (provider.UsageObservation{}) {
		t.Fatalf("observation %+v", res.Observation)
	}
}

// Go's client accepts any three-digit status, but only 100-599 is a valid
// HTTP status and the only range RelayResult and Outcome admit; WriteHeader
// even panics outside 100-999. An upstream "HTTP/1.1 999" or "042" used to be
// relayed (999, an invalid RelayResult) or to abort the connection (042, a
// WriteHeader panic). It is now the local 502 of an invalid upstream response.
func TestRelayRejectsUpstreamStatusOutsideValidRange(t *testing.T) {
	for _, status := range []string{"999", "042", "600"} {
		origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool {
			io.WriteString(conn, "HTTP/1.1 "+status+" Odd\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
			return false
		})
		run := runCount(t, NewCounter(testClientFor(t, testOptions(), origin, nil), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
		if run.err != nil || run.resp.StatusCode != http.StatusBadGateway || !run.result.Valid() ||
			run.result != (provider.RelayResult{Outcome: provider.RelayLocalError, Capacity: provider.CapacityAcquired, Status: http.StatusBadGateway}) {
			t.Fatalf("upstream %s: err=%v result=%+v", status, run.err, run.result)
		}
	}
	// A valid non-2xx status is still relayed unchanged.
	origin, _, _ := rawUpstream(t, func(conn net.Conn, _ *http.Request, _ int) bool {
		io.WriteString(conn, "HTTP/1.1 404 Not Found\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
		return false
	})
	run := runCount(t, NewCounter(testClientFor(t, testOptions(), origin, nil), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != http.StatusNotFound || run.result.Status != http.StatusNotFound {
		t.Fatalf("upstream 404: err=%v result=%+v", run.err, run.result)
	}
}

// With the shipped 1:1 ratio of response_header_timeout to
// downstream_write_timeout, the header timeout fires after the write
// deadline armed at relay start (its timer starts only once the request is
// written). The local 504, and a 502 after a slow upstream failure, must
// still reach the client; they used to be flushed past that stale deadline
// and dropped, leaving the client an EOF while the result claimed 504.
func TestRelayLocalErrorsAfterSlowUpstreamAreDelivered(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		up := startUpstream(t, h2, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		})
		opts := testOptions()
		opts.ResponseHeaderTimeout, opts.DownstreamWriteTimeout = 300*time.Millisecond, 300*time.Millisecond
		run := runCount(t, NewCounter(testClient(t, opts, up), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
		if run.err != nil || run.resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(run.body), "upstream unavailable") {
			t.Fatalf("h2=%v header timeout: err=%v result=%+v body=%q", h2, run.err, run.result, run.body)
		}
	}
	origin, _, _ := rawUpstream(t, func(net.Conn, *http.Request, int) bool {
		time.Sleep(500 * time.Millisecond)
		return false // close without a response, after the write deadline
	})
	opts := testOptions()
	opts.DownstreamWriteTimeout = 300 * time.Millisecond
	run := runCount(t, NewCounter(testClientFor(t, opts, origin, nil), newTestPool(1)), countRequest(`{"model":"m"}`, nil))
	if run.err != nil || run.resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("late upstream close: err=%v result=%+v", run.err, run.result)
	}
}

// cloneCountingBody is a borrowed view whose Clone the relay must never use.
type cloneCountingBody struct {
	testBody
	clones atomic.Int32
}

func (b *cloneCountingBody) Clone() []byte { b.clones.Add(1); return b.testBody.Clone() }

// The relay streams the upstream request from the borrowed view's Reader;
// cloning it would add an unzeroed request-sized copy per native call, outside
// the section 11.1 envelope. Nothing asserted that.
func TestRelayStreamsBorrowedViewWithoutClone(t *testing.T) {
	const payload = `{"model":"m","messages":[]}`
	var got []byte
	up := startUpstream(t, false, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	})
	body := &cloneCountingBody{testBody: testBody{b: []byte(payload)}}
	results, ds := relayVia(t, testClient(t, testOptions(), up), func(r *http.Request, raw []byte) relaySpec {
		spec := inferenceSpec(r, raw)
		spec.Body = body
		return spec
	})
	resp, err := plainClient().Post(ds+"/anthropic/v1/messages", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if res := <-results; res.Status != http.StatusOK || string(got) != payload {
		t.Fatalf("status=%d upstream got %q", res.Status, got)
	}
	if n := body.clones.Load(); n != 0 {
		t.Fatalf("relay cloned the borrowed body %d time(s)", n)
	}
}
