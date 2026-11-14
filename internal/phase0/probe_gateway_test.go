package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProbeGatewayScenarioArmOneShotAndStale(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	var observed []probeExchange
	gateway := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { observed = append(observed, x); return nil }, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-observed","type":"model"}]}`))}, nil
	})}}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: gateway}}}}
	arm := probeScenarioArm{Item: 1, Step: "discovery", Method: "GET", Path: "/v1/models", Generation: 1}
	if p.arm(arm) != nil {
		t.Fatal("valid controller arm rejected")
	}
	if p.arm(arm) == nil {
		t.Fatal("duplicate arm accepted")
	}
	request := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}
	if request("/anthropic/v1/models").Code != 200 || len(observed) != 1 || observed[0].Item != 1 || observed[0].Step != "discovery" || observed[0].Generation != 1 {
		t.Fatal("armed observation not gateway-labeled")
	}
	if request("/anthropic/v1/models").Code == 200 {
		t.Fatal("arm was reusable")
	}
	gateway.failed.Store(false)
	arm.Generation = 0
	if p.arm(arm) == nil {
		t.Fatal("stale generation accepted")
	}
	arm.Generation = 1
	var mu sync.Mutex
	accepted := 0
	var work sync.WaitGroup
	for i := 0; i < 8; i++ {
		work.Add(1)
		go func() {
			defer work.Done()
			if p.arm(arm) == nil {
				mu.Lock()
				accepted++
				mu.Unlock()
			}
		}()
	}
	work.Wait()
	if accepted != 1 {
		t.Fatal("concurrent arm did not have exactly one owner")
	}
	if request("/anthropic/v1/models?limit=1").Code == 200 || !gateway.failed.Load() {
		t.Fatal("mismatching request escaped arm")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if p.wait(ctx) == nil || time.Since(started) > 50*time.Millisecond {
		t.Fatal("rejected arm did not immediately wake waiter")
	}
}

func TestProbeGatewayHelloPreflightBypassesArmState(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	var observed []probeExchange
	gateway := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { observed = append(observed, x); return nil }, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-observed","type":"model"}]}`))}, nil
	})}}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: gateway}}}}
	arm := probeScenarioArm{Item: 1, Step: "discovery", Method: "GET", Path: "/v1/models", Generation: 1}
	if p.arm(arm) != nil {
		t.Fatal("valid controller arm rejected")
	}
	for _, method := range []string{"HEAD", "GET", "HEAD"} {
		r := httptest.NewRequest(method, "/anthropic/api/hello", nil)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s hello preflight got %d, want 200", method, w.Code)
		}
		if gateway.failed.Load() {
			t.Fatalf("%s hello preflight without a proxy key failed the arm", method)
		}
	}
	for _, r := range []*http.Request{httptest.NewRequest("POST", "/anthropic/api/hello", nil), httptest.NewRequest("HEAD", "/anthropic/api/hello/x", nil)} {
		probe := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}}
		probe.ServeHTTP(httptest.NewRecorder(), r)
		if !probe.failed.Load() {
			t.Fatalf("%s %s escaped the narrow hello carve-out", r.Method, r.URL.Path)
		}
	}
	discovery := httptest.NewRequest("GET", "/anthropic/v1/models", nil)
	discovery.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	w := httptest.NewRecorder()
	gateway.ServeHTTP(w, discovery)
	if w.Code != 200 || len(observed) != 1 || observed[0].Item != 1 || observed[0].Step != "discovery" {
		t.Fatal("hello preflight consumed or corrupted the still-armed discovery slot")
	}
}

func TestProbeBackgroundClassIsExact(t *testing.T) {
	cases := []struct {
		name, method, target, body, want string
	}{
		{"quota", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, "quota"},
		{"quota no query", "POST", "/anthropic/v1/messages", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, "quota"},
		{"model check", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]}`, "model-check"},
		{"title", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nx\n</session>\n\nWrite the title in the predominant language"}]}]}`, "title"},
		{"suggestion", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","stream":true,"tools":[{"name":"Read"}],"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"[SUGGESTION MODE: next]"}]}`, "suggestion"},
		{"suggestion blocks", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"[SUGGESTION MODE: next]"}]}]}`, "suggestion"},
		{"quota streaming", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"quota two tokens", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":2,"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"quota with tools", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":1,"tools":[{"name":"Read"}],"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"quota history", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"quota"}]}`, ""},
		{"quota other query", "POST", "/anthropic/v1/messages?beta=false", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"quota other path", "POST", "/anthropic/v1/messages/count_tokens", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"quota get", "GET", "/anthropic/v1/messages", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, ""},
		{"hi with more text", "POST", "/anthropic/v1/messages", `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi there"}]}]}`, ""},
		{"title with tools", "POST", "/anthropic/v1/messages", `{"model":"m","stream":true,"tools":[{"name":"Read"}],"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nx\n</session>\n\nWrite the title"}]}]}`, ""},
		{"scenario prompt", "POST", "/anthropic/v1/messages?beta=true", `{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"PHASE0_ITEM2_MODEL"}]}]}`, ""},
		{"assistant last", "POST", "/anthropic/v1/messages", `{"model":"m","max_tokens":1,"messages":[{"role":"assistant","content":"quota"}]}`, ""},
		{"not json", "POST", "/anthropic/v1/messages", `quota`, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
		if got := probeBackgroundClass(r, []byte(c.body)); got != c.want {
			t.Errorf("%s: class=%q want %q", c.name, got, c.want)
		}
	}
}

func TestProbeGatewayBackgroundCallsLeaveScenarioArmed(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	var observed []probeExchange
	var upstream []string
	gateway := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { observed = append(observed, x); return nil }, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		upstream = append(upstream, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" auth="+r.Header.Get("Authorization"))
		if r.URL.Path == "/v1/models" {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-observed","type":"model"}]}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"message","content":[]}`))}, nil
	})}}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: gateway}}}}
	if p.arm(probeScenarioArm{Item: 1, Step: "discovery", Method: "GET", Path: "/v1/models", Generation: 1}) != nil {
		t.Fatal("discovery arm rejected")
	}
	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/anthropic/v1/messages?beta=true", strings.NewReader(body))
		r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
		r.Header.Set("Authorization", "Bearer fixture-oauth")
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}
	for _, body := range []string{
		`{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nx\n</session>\n\nWrite the title"}]}]}`,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"[SUGGESTION MODE: next]"}]}`,
	} {
		if w := post(body); w.Code != 200 || !strings.Contains(w.Body.String(), "message_stop") || gateway.failed.Load() {
			t.Fatalf("local background answer failed: %d %q", w.Code, w.Body.String())
		}
	}
	if len(upstream) != 0 || len(observed) != 0 {
		t.Fatalf("local background calls reached upstream or evidence: %v %d", upstream, len(observed))
	}
	quota := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`
	if w := post(quota); w.Code != 200 || gateway.failed.Load() {
		t.Fatalf("quota probe failed: %d", w.Code)
	}
	if len(observed) != 1 || observed[0].Item != 1 || observed[0].Step != "discovery" || observed[0].Source != "gateway_probe" || observed[0].Incoming.Get("Authorization") == "" {
		t.Fatalf("quota did not drive one gateway discovery: %+v", observed)
	}
	want := []string{"GET /v1/models? auth=Bearer fixture-oauth", "POST /v1/messages?beta=true auth=Bearer fixture-oauth"}
	if !reflect.DeepEqual(upstream, want) {
		t.Fatalf("upstream=%v want %v", upstream, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if model, err := p.discoveredModel(ctx); err != nil || model != "claude-observed" {
		t.Fatalf("discovered model=%q err=%v", model, err)
	}
	if w := post(quota); w.Code != http.StatusServiceUnavailable || len(observed) != 1 || len(upstream) != 2 || gateway.failed.Load() {
		t.Fatal("a repeated quota probe re-ran discovery, was forwarded twice, or failed the scenario")
	}
	hi := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi"}]}]}`
	if w := post(`{"model":"m","stream":true,"messages":[{"role":"user","content":"unscripted"}]}`); w.Code == 200 || !gateway.failed.Load() {
		t.Fatal("unrecognized unarmed request escaped fail-closed handling")
	}
	if w := post(hi); w.Code != http.StatusServiceUnavailable || len(upstream) != 2 {
		t.Fatal("background call forwarded after the scenario failed")
	}
}

type probeImmediateWriter struct {
	*httptest.ResponseRecorder
	next func()
}

func (w *probeImmediateWriter) WriteHeader(status int) {
	w.ResponseRecorder.WriteHeader(status)
	if w.next != nil {
		next := w.next
		w.next = nil
		next()
	}
}

func TestProbeGatewaySequenceHasNoUnarmedContinuationGap(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	labels := []string{}
	g := &probeGateway{mode: "native", keys: keys, tools: &probeToolPolicy{fixture: "/fixture/one.txt"}, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { mu.Lock(); defer mu.Unlock(); labels = append(labels, x.Step); return nil }, client: &http.Client{Transport: probeRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"fixture"}`))}, nil
	})}}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
	arm := func(step string) probeScenarioArm {
		return probeScenarioArm{Item: 2, Step: step, Method: "POST", Path: "/v1/messages", Generation: 1}
	}
	if p.armSequence([]probeScenarioArm{arm("ordinary"), arm("model")}) == nil {
		t.Fatal("generic queue accepted")
	}
	chain := []probeScenarioArm{arm("ordinary"), arm("tool")}
	if p.armSequence(chain) != nil {
		t.Fatal("closed chain rejected")
	}
	request := func(body, sid string, w http.ResponseWriter) {
		r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(body))
		r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
		r.Header.Set("X-Claude-Code-Session-Id", sid)
		g.ServeHTTP(w, r)
	}
	mainID := "12345678-1234-4123-8123-123456789abc"
	first := &probeImmediateWriter{ResponseRecorder: httptest.NewRecorder()}
	second := &probeImmediateWriter{ResponseRecorder: httptest.NewRecorder()}
	first.next = func() {
		request(`{"model":"claude-fixture","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture","content":"fixture"}]}]}`, mainID, second)
	}
	request(`{"model":"claude-fixture","messages":[{"role":"user","content":"fixture"}]}`, mainID, first)
	if g.failed.Load() || len(labels) != 2 {
		t.Fatal("immediate continuation hit unarmed gap")
	}
	for range chain {
		if p.wait(context.Background()) != nil {
			t.Fatal("ordered completion failed")
		}
	}
	request(`{"model":"claude-fixture","messages":[]}`, mainID, httptest.NewRecorder())
	if !g.failed.Load() {
		t.Fatal("extra request accepted")
	}
	g.failed.Store(false)
	if p.armSequence(chain[:2]) != nil {
		t.Fatal("second closed chain rejected")
	}
	g.control.mu.Lock()
	g.control.generation = 2
	g.control.mu.Unlock()
	request(`{"model":"claude-fixture","messages":[]}`, mainID, httptest.NewRecorder())
	for range chain[:2] {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		started := time.Now()
		err := p.wait(ctx)
		cancel()
		if err == nil || time.Since(started) > 50*time.Millisecond {
			t.Fatal("stale generation did not fail/wake entire chain")
		}
	}
}

type probeContinuationWriter struct {
	*httptest.ResponseRecorder
	next func()
}

func (w *probeContinuationWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	if bytes.Contains(b, []byte(`"message_stop"`)) && w.next != nil {
		next := w.next
		w.next = nil
		next()
	}
	return n, err
}

func TestProbeGatewayAgentContinuationIdentity(t *testing.T) {
	for _, fault := range []string{"", "sid", "id", "result", "path", "order", "extra-tool", "missing-tool"} {
		t.Run(fault, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			mainSID := "12345678-1234-4123-8123-123456789abc"
			g := &probeGateway{mode: "native", keys: keys, tools: &probeToolPolicy{fixture: "/fixture/one.txt"}, control: &probeScenarioControl{generation: 1, mainSession: sha256.Sum256([]byte(mainSID))}}
			p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
			responses := []string{}
			labels := 0
			g.observe = func(probeExchange) error { labels++; return nil }
			g.client = &http.Client{Transport: probeRoundTrip(func(*http.Request) (*http.Response, error) {
				s := responses[0]
				responses = responses[1:]
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(s))}, nil
			})}
			for n, letter := range []string{"a", "b"} {
				steps := []string{"agent-" + letter + "-start", "subagent-" + letter, "subagent-" + letter + "-read-result", "agent-" + letter + "-parent-result"}
				arms := []probeScenarioArm{}
				for _, step := range steps {
					arms = append(arms, probeScenarioArm{Item: 2, Step: step, Method: "POST", Path: "/v1/messages", Generation: 1})
				}
				if p.armSequence(arms) != nil {
					t.Fatal("exact Agent continuation rejected")
				}
				prompt := "Phase0 fixture " + strings.ToUpper(letter) + ": use only Read on /fixture/one.txt once, then reply DONE. Do not use any other tool."
				agentInput, _ := json.Marshal(map[string]string{"description": "Phase0 fixture " + strings.ToUpper(letter), "prompt": prompt, "subagent_type": "general-purpose"})
				readInput := `{"file_path":"/fixture/one.txt"}`
				if fault == "path" {
					readInput = `{"file_path":"/fixture/other.txt"}`
				}
				responses = []string{agentTestStream("Agent", "agent_"+letter, string(agentInput)), agentTestStream("Read", "read_"+letter, readInput), agentTestStream("", "", ""), agentTestStream("", "", "")}
				if fault == "missing-tool" {
					responses[0] = agentTestStream("", "", "")
				}
				if fault == "extra-tool" {
					responses[2] = agentTestStream("Read", "extra", readInput)
				}
				childSID := fmt.Sprintf("%d2345678-1234-4123-8123-123456789abc", n+2)
				id, result := "read_"+letter, "PHASE0_FIXTURE_SENTINEL_7e54"
				if fault == "id" {
					id = "wrong"
				}
				if fault == "result" {
					result = "wrong"
				}
				bodies := []string{`{"messages":[{"role":"user","content":"start"}]}`, fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, prompt), fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}]}`, id, result), fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"agent_%s","content":"DONE"}]}]}`, letter)}
				sids := []string{mainSID, childSID, childSID, mainSID}
				if fault == "sid" {
					sids[2] = mainSID
				}
				if fault == "order" {
					bodies[1], bodies[2] = bodies[2], bodies[1]
				}
				var send func(int)
				send = func(i int) {
					body := bodies[i]
					r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(body))
					r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
					r.Header.Set("X-Claude-Code-Session-Id", sids[i])
					w := &probeContinuationWriter{ResponseRecorder: httptest.NewRecorder()}
					if i < 3 {
						w.next = func() { send(i + 1) }
					}
					g.ServeHTTP(w, r)
				}
				send(0)
				if fault != "" {
					if !g.failed.Load() {
						t.Fatal("invalid continuation accepted")
					}
					return
				}
				for range arms {
					if p.wait(context.Background()) != nil {
						t.Fatal("valid continuation failed")
					}
				}
			}
			if labels != 8 {
				t.Fatal("missing continuation observation")
			}
		})
	}
}

func TestProbeGatewayAgentResultGrammar(t *testing.T) {
	for _, agent := range []bool{false, true} {
		value := "PHASE0_FIXTURE_SENTINEL_7e54"
		if agent {
			value = "DONE"
		}
		for _, shape := range []string{"string", "array", "merged-history", "duplicate", "wrong-id", "error", "extra-image", "double-result", "extra-key", "oversized", "forbidden", "nonprintable"} {
			t.Run(fmt.Sprintf("%t/%s", agent, shape), func(t *testing.T) {
				var content any = "1→" + value + " (completed)"
				if shape == "array" {
					content = []any{map[string]any{"type": "text", "text": "Result: " + value + "\n(completed)"}}
				}
				if shape == "duplicate" {
					content = value + " " + value
				}
				if shape == "oversized" {
					content = strings.Repeat("x", 4096) + value
				}
				if shape == "forbidden" {
					content = value + " permission denied"
				}
				if shape == "nonprintable" {
					content = value + "\x00"
				}
				block := map[string]any{"type": "tool_result", "tool_use_id": "expected", "content": content, "is_error": false, "cache_control": map[string]string{"type": "ephemeral"}}
				if shape == "wrong-id" {
					block["tool_use_id"] = "other"
				}
				if shape == "error" {
					block["is_error"] = true
				}
				if shape == "extra-key" {
					block["permission"] = "allow"
				}
				blocks := []any{block}
				switch shape {
				case "merged-history":
					// 2.1.282 merges an earlier result and the next typed prompt
					// into the same user turn.
					blocks = []any{map[string]any{"type": "tool_result", "tool_use_id": "earlier", "content": "anything"}, block, map[string]string{"type": "text", "text": "next typed prompt"}}
				case "extra-image":
					blocks = append(blocks, map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": "image/png", "data": "AA=="}})
				case "double-result":
					blocks = append(blocks, block)
				}
				body, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": blocks}}})
				got := probeExpectedToolResult(body, sha256.Sum256([]byte("expected")), agent)
				if got != (shape == "string" || shape == "array" || shape == "merged-history") {
					t.Fatal("result grammar mismatch")
				}
			})
		}
	}
}

func TestProbeGatewayAgentPromptAndToolScope(t *testing.T) {
	prompt := "fixed prompt"
	for _, body := range []string{`{"messages":[{"role":"user","content":[{"type":"text","text":"fixed prompt"},{"type":"text","text":"extra"}]}]}`, `{"messages":[{"role":"user","content":{"value":"fixed prompt"}}]}`} {
		if probeLastUserContains([]byte(body), prompt) {
			t.Fatal("non-exact child prompt accepted")
		}
	}
	g := &probeGateway{control: &probeScenarioControl{generation: 1}}
	if g.bindScenarioTool(&probeScenarioSlot{arm: probeScenarioArm{Item: 2, Step: "ordinary"}}, "Agent", []byte("unexpected")) == nil {
		t.Fatal("Agent outside declared chain accepted")
	}
}

func TestProbeGatewayAgentDoneMaySpanDeltas(t *testing.T) {
	g := &probeGateway{control: &probeScenarioControl{generation: 1}}
	slot := &probeScenarioSlot{arm: probeScenarioArm{Item: 2, Step: "subagent-a-read-result"}}
	body := []byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"DO\"}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"NE\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
	if g.validateScenarioResponse(slot, body, 200) != nil {
		t.Fatal("split DONE rejected")
	}
}

func agentTestStream(name, id, input string) string {
	if name == "" {
		return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"DONE\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	b, _ := json.Marshal(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": json.RawMessage(input)}})
	return "event: content_block_start\ndata: " + string(b) + "\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func TestProbeGatewayDiscoveredModelIsBoundedAndValidated(t *testing.T) {
	for _, model := range []string{"claude-observed", "pro:gpt-observed", "gpt-claude-pro-5-5-observed", "gpt-claude-ent-5-5-rejected", "untrusted/path", ""} {
		t.Run(model, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			mode := "native"
			if strings.HasPrefix(model, "pro:") || strings.HasPrefix(model, "gpt-claude-") {
				mode = "pro"
			}
			response := fmt.Sprintf(`{"data":[{"id":%q,"type":"model"}]}`, model)
			if model == "gpt-claude-pro-5-5-observed" {
				// A [1m] picker variant listed first is valid but never selected.
				response = fmt.Sprintf(`{"data":[{"id":"gpt-claude-pro-5-6-sol-fast-extended[1m]","type":"model"},{"id":%q,"type":"model"}]}`, model)
			}
			g := &probeGateway{mode: mode, keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(probeExchange) error { return nil }, client: &http.Client{Transport: probeRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
			})}, pro: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, response) })}
			p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
			if p.arm(probeScenarioArm{Item: 1, Step: "discovery", Method: "GET", Path: "/v1/models", Generation: 1}) != nil {
				t.Fatal("discovery arm")
			}
			r := httptest.NewRequest("GET", "/anthropic/v1/models", nil)
			r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
			g.ServeHTTP(httptest.NewRecorder(), r)
			got, err := p.discoveredModel(context.Background())
			if strings.Contains(model, "observed") {
				if err != nil || got != model {
					t.Fatal("actual catalog model unavailable")
				}
			} else if err == nil {
				t.Fatal("invalid catalog model retained")
			}
		})
	}
}

type probeCancelReader struct {
	cancel context.CancelFunc
	done   bool
}

type probeWaitingReader struct{ ctx context.Context }

func (r probeWaitingReader) Read([]byte) (int, error) { <-r.ctx.Done(); return 0, r.ctx.Err() }
func (probeWaitingReader) Close() error               { return nil }

func TestProbeGatewayWaitStartedIsBoundedAndUpstreamBound(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	g := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(probeExchange) error { return nil }}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
	if p.waitStarted(context.Background()) == nil {
		t.Fatal("no arm accepted")
	}
	a := probeScenarioArm{Item: 8, Step: "cancel", Method: "POST", Path: "/v1/messages", Generation: 1}
	if p.arm(a) != nil {
		t.Fatal("arm")
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	if p.waitStarted(ctx) == nil {
		t.Fatal("unconsumed arm started")
	}
	stop()
	started := make(chan error, 1)
	go func() { started <- p.waitStarted(context.Background()) }()
	g.failArm()
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("failed arm started")
		}
	case <-time.After(time.Second):
		t.Fatal("failed arm waiter hung")
	}
	g.failed.Store(false)
	if p.arm(a) != nil {
		t.Fatal("next arm")
	}
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	g.client = &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: probeWaitingReader{ctx: r.Context()}}, nil
	})}
	r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-fixture","messages":[]}`)).WithContext(requestContext)
	r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	done := make(chan struct{})
	go func() { defer close(done); g.ServeHTTP(httptest.NewRecorder(), r) }()
	<-entered
	ctx, stop = context.WithTimeout(context.Background(), 10*time.Millisecond)
	if p.waitStarted(ctx) == nil {
		t.Fatal("headers not received but start signaled")
	}
	stop()
	close(release)
	ctx, stop = context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if p.waitStarted(ctx) != nil {
		t.Fatal("actual upstream stream did not start")
	}
	cancel()
	<-done
	if p.wait(context.Background()) != nil {
		t.Fatal("cancellation did not complete")
	}
	if p.waitStarted(context.Background()) == nil {
		t.Fatal("completed arm accepted")
	}
}

func (r *probeCancelReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, context.Canceled
	}
	r.done = true
	r.cancel()
	return copy(p, []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")), context.Canceled
}
func (*probeCancelReader) Close() error { return nil }

func TestProbeGatewayCanceledStreamIsObservedAndWakesWaiter(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var upstream context.Context
	observed := 0
	g := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error {
		if x.Item != 8 || x.Step != "cancel" || !x.Canceled || x.Source != "client_observed" || !bytes.Equal(x.Response, x.Relayed) {
			return ErrProbeRejected
		}
		observed++
		return nil
	}, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		upstream = r.Context()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: &probeCancelReader{cancel: cancel}}, nil
	})}}
	p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
	if p.arm(probeScenarioArm{Item: 8, Step: "cancel", Method: "POST", Path: "/v1/messages", Generation: 1}) != nil {
		t.Fatal("arm")
	}
	r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-fixture","messages":[]}`)).WithContext(ctx)
	r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	g.ServeHTTP(httptest.NewRecorder(), r)
	if observed != 1 || upstream == nil || upstream.Err() != context.Canceled {
		t.Fatal("actual cancellation was not reduced")
	}
	wait, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if p.wait(wait) != nil {
		t.Fatal("canceled scenario did not finish")
	}
}

func TestProbeGatewaySyntheticRetryIdentityAndBound(t *testing.T) {
	for _, duplicateSession := range []bool{false, true} {
		t.Run(fmt.Sprint(duplicateSession), func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var sources []string
			var items []int
			g := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error {
				sources = append(sources, x.Source)
				items = append(items, x.Item)
				return nil
			}, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"fixture"}`))}, nil
			})}}
			p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
			a := probeScenarioArm{Item: 2, Step: "retry", Method: "POST", Path: "/v1/messages", Generation: 1, SyntheticRetry: true}
			if p.arm(a) != nil {
				t.Fatal("retry arm")
			}
			request := func(duplicate bool) int {
				r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-fixture","messages":[]}`))
				r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
				r.Header.Set("X-Claude-Code-Session-Id", "12345678-1234-4123-8123-123456789abc")
				if duplicate {
					r.Header.Add("X-Claude-Code-Session-Id", "22345678-1234-4123-8123-123456789abc")
				}
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				return w.Code
			}
			if request(false) != 529 || calls != 0 || len(sources) != 1 || sources[0] != "synthetic_retry_injected" {
				t.Fatal("synthetic fixture reached provider or mislabeled")
			}
			request(duplicateSession)
			if duplicateSession {
				if calls != 0 || !g.failed.Load() {
					t.Fatal("changed retry identity forwarded")
				}
			} else {
				if calls != 1 || len(sources) != 3 || sources[1] != "client_observed" || sources[2] != "client_observed" || items[1] != 2 || items[2] != 3 {
					t.Fatal("matching retry not forwarded exactly once")
				}
			}
			if p.arm(a) == nil {
				t.Fatal("second synthetic retry armed")
			}
		})
	}
}

func TestProbeGatewayAuxiliaryFixedOriginAndLabels(t *testing.T) {
	for _, kind := range []string{"catalog", "detail", "count", "error"} {
		t.Run(kind, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var evidence []probeExchange
			g := &probeGateway{mode: "native", keys: keys, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { evidence = append(evidence, x); return nil }, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "api.anthropic.com" || r.URL.Scheme != "https" || r.Header.Get("Authorization") != "Bearer fixture-native" || r.Header.Get("X-Codex-Proxy-Key") != "" {
					t.Fatal("auxiliary origin/credential boundary")
				}
				if calls == 1 {
					want := map[string]string{"catalog": "/v1/models?limit=1000", "detail": "/v1/models/claude-fixture", "count": "/v1/messages/count_tokens", "error": "/v1/messages"}[kind]
					if r.URL.RequestURI() != want {
						t.Fatal("auxiliary path drift")
					}
				}
				return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"fixture"}`))}, nil
			})}}
			p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
			item := 4
			if kind == "count" {
				item = 7
			}
			if kind == "error" {
				item = 8
			}
			if p.arm(probeScenarioArm{Item: item, Step: kind, Method: "POST", Path: "/v1/messages", Generation: 1, Auxiliary: kind}) != nil {
				t.Fatal("aux arm")
			}
			r := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-fixture","messages":[{"role":"user","content":"fixture"}],"max_tokens":32,"stream":true}`))
			r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
			r.Header.Set("Authorization", "Bearer fixture-native")
			g.ServeHTTP(httptest.NewRecorder(), r)
			if calls != 2 || len(evidence) != 1 || evidence[0].Source != "gateway_probe" || evidence[0].Step != kind || evidence[0].Item != item {
				t.Fatal("auxiliary absent or classified as Claude observation")
			}
		})
	}
}

func TestProbeGatewayProRejectsToolBeforeRelay(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &probeGateway{mode: "pro", keys: keys, tools: &probeToolPolicy{fixture: "/fixture/one.txt"}, pro: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"name\":\"Bash\",\"input\":{}}}\n\n")
	})}
	request := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"pro:fixture"}`))
	request.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if !gateway.failed.Load() || strings.Contains(recorder.Body.String(), "Bash") || strings.Contains(recorder.Body.String(), "tool_use") {
		t.Fatal("Pro tool escaped incremental approval gate")
	}
}

func TestProbeGatewayProIsolationAndOne401(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := credentials.Open(ctx, db, dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture.json")
	id := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(`{"plan_type":"pro"}`)) + ".fixture"
	if os.WriteFile(path, []byte(strings.Replace(syntheticAuth, "synthetic-id", id, 1)), 0600) != nil {
		t.Fatal("fixture auth write")
	}
	if _, err = manager.ImportFile(ctx, credentials.Pro, path); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{ModelNamespaceSeparator: ":", Subscriptions: []config.Subscription{{Name: "pro", Type: "chatgpt_codex", Plan: "pro", Models: config.Models{Auto: true}}}, Aliases: map[string]config.Alias{"claude-pro-fixture": {Targets: []config.AliasTarget{{Target: "pro:gpt-fixture", Weight: 1}}}}}
	cfg.Settings.MaxRequestBody = 1 << 20
	calls := 0
	client := &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer synthetic-access" || r.Header.Get("ChatGPT-Account-ID") != "synthetic-account" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Beta") != "" || r.Header.Get("X-Codex-Proxy-Key") != "" {
			t.Fatal("provider credential crossover")
		}
		if r.URL.String() == codex.CatalogURL {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-fixture","context_window":32768}]}`))}, nil
		}
		if r.URL.String() != codex.ResponsesURL {
			t.Fatal("Pro origin drift")
		}
		calls++
		return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unauthorized"}}`))}, nil
	})}
	handler, destroy, err := newProbePro(ctx, db, manager, cfg, client)
	if err != nil {
		t.Fatalf("Pro surface failed: %v", err)
	}
	defer destroy()
	keys := clientkeys.New(db)
	key, err := keys.Issue(ctx, clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "phase0"})
	if err != nil {
		t.Fatal(err)
	}
	gateway := &probeGateway{mode: "pro", keys: keys, pro: handler}
	request := httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(`{"model":"claude-pro-fixture","messages":[{"role":"user","content":"fixture"}],"max_tokens":32,"stream":true}`))
	request.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	request.Header.Set("Authorization", "Bearer native-fixture")
	request.Header.Set("X-Api-Key", "native-api-fixture")
	request.Header.Set("Anthropic-Beta", "native-beta")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	// The existing Codex surface reports exhausted authentication as 503;
	// probe no-refresh preserves that surface while making exactly one call.
	if recorder.Code != 503 || calls != 1 {
		t.Fatalf("no-refresh 401 changed: status=%d calls=%d", recorder.Code, calls)
	}
}

func TestProbeGatewayFixtureOnlyRestartCleanup(t *testing.T) {
	for _, x := range matrixExchanges(t) {
		if x.Item != 12 || x.Step != "native-after-restart" {
			continue
		}
		cleaned, err := cleanProbeFixtureThinking(x.Request)
		if err != nil {
			t.Fatalf("fixture cleanup failed: %v", err)
		}
		defer clear(cleaned)
		thoughts, visible, tools := probeHistoryProjection(cleaned)
		defer clear(thoughts)
		defer clear(visible)
		expectedThoughts, want, expectedTools := probeHistoryProjection(x.Forwarded)
		defer clear(expectedThoughts)
		defer clear(want)
		marker, key := fixtureMarker()
		clear(key)
		if probeContainsMarker(cleaned, marker) || len(expectedThoughts) == 0 || !bytes.Equal(thoughts, expectedThoughts) || !bytes.Equal(visible, want) || !tools || !expectedTools {
			t.Fatal("fixture cleanup lost visible/tool continuation")
		}
	}
	original := []byte(` { "model":"claude-native", "messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"fixture","signature":"native-signature"}]}] } `)
	cleaned, err := cleanProbeFixtureThinking(original)
	if err != nil || !bytes.Equal(cleaned, original) {
		t.Fatal("native body was changed without a verified fixture marker")
	}
	clear(cleaned)
}

func TestProbeGatewayMarkerSeedRoundTripAndCleanup(t *testing.T) {
	for _, alteration := range []string{"none", "missing", "altered", "thinking"} {
		t.Run(alteration, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var sent []byte
			var labels []string
			g := &probeGateway{mode: "native", keys: keys, tools: &probeToolPolicy{fixture: "/fixture/one.txt"}, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error { labels = append(labels, x.Source+"/"+x.Step); return nil }, client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				sent, _ = io.ReadAll(r.Body)
				return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"fixture"}`))}, nil
			})}}
			p := &probePhase{server: &probeServing{generation: 1, options: ProbeServeOptions{Capability: &ProbeCapability{gateway: g}}}}
			request := func(item int, step string, body []byte) *httptest.ResponseRecorder {
				t.Helper()
				if p.arm(probeScenarioArm{Item: item, Step: step, Method: "POST", Path: "/v1/messages", Generation: p.generation()}) != nil {
					t.Fatal("arm rejected " + step)
				}
				r := httptest.NewRequest("POST", "/anthropic/v1/messages", bytes.NewReader(body))
				r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				return w
			}
			seed := request(11, "marker-seed", []byte(`{"model":"claude-fixture","messages":[]}`))
			marker, owned := fixtureMarker()
			clear(owned)
			if seed.Code != 200 || calls != 0 || !strings.Contains(seed.Body.String(), marker) || !reflect.DeepEqual(labels, []string{"synthetic_fixture/marker-seed"}) {
				t.Fatal("marker seed not fixture-only")
			}
			body := []byte(fmt.Sprintf(`{"model":"claude-fixture","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"fixture-only","signature":%q},{"type":"text","text":"fixture-visible"},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":"/fixture/one.txt"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`, marker))
			body = bytes.Replace(body, []byte(`"content":[`), []byte(`"content":[{"type":"thinking","thinking":"native-public-fixture","signature":"native-signature-fixture"},`), 1)
			switch alteration {
			case "missing":
				body = []byte(`{"model":"claude-fixture","messages":[]}`)
			case "altered":
				body = bytes.Replace(body, []byte(marker), []byte(marker+"x"), 1)
			case "thinking":
				body = bytes.Replace(body, []byte("fixture-only"), []byte("altered-thinking"), 1)
			}
			returned := request(11, "marker-return", body)
			if alteration != "none" {
				if calls != 0 || returned.Code != 400 || !g.failed.Load() {
					t.Fatal("altered fixture reached provider")
				}
				return
			}
			// R47: the fixture tool loop is closed locally; the real API rejects
			// the fixture signature and the client's retry cannot be scripted.
			if calls != 0 || returned.Code != 200 || !strings.Contains(returned.Body.String(), "fixture-visible") || !reflect.DeepEqual(labels, []string{"synthetic_fixture/marker-seed", "client_observed/marker-return"}) || g.failed.Load() {
				t.Fatalf("marker return not closed locally: calls=%d code=%d labels=%v", calls, returned.Code, labels)
			}
			request(12, "before-restart", body)
			// R48: the real API rejects the fixture signature anywhere in
			// history, so every native forward after seeding is cleaned.
			if calls != 1 || probeContainsMarker(sent, marker) || !bytes.Contains(sent, []byte("native-signature-fixture")) {
				t.Fatal("before restart forward not cleaned of the fixture only")
			}
			p.server.generation = 2
			g.control.generation = 2
			request(12, "native-after-restart", body)
			if calls != 2 || probeContainsMarker(sent, marker) {
				t.Fatal("fixture not cleaned after restart")
			}
			_, want, tools := probeHistoryProjection(body)
			defer clear(want)
			thoughts, got, gotTools := probeHistoryProjection(sent)
			defer clear(thoughts)
			defer clear(got)
			if len(thoughts) == 0 || !bytes.Contains(sent, []byte("native-signature-fixture")) || !bytes.Equal(want, got) || !tools || !gotTools {
				t.Fatal("visible/tool continuity lost")
			}
			if p.arm(probeScenarioArm{Item: 11, Step: "marker-seed", Method: "POST", Path: "/v1/messages", Generation: 2}) == nil {
				t.Fatal("second marker seed accepted")
			}
		})
	}
}

func TestPhase0ProbeOwnedServerHandshake(t *testing.T) {
	o := guardedProbeOptions(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o.Listen = listener.Addr().String()
	listener.Close()
	cap, err := newProbeCapability(o)
	if err != nil {
		t.Fatal(err)
	}
	defer cap.dir.close()
	o.Capability = cap
	db, err := store.Open(o.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cap.gateway = &probeGateway{keys: clientkeys.New(db), mode: "native"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ServeProbe(ctx, o) }()
	t.Cleanup(func() { cancel() })
	deadline := time.Now().Add(2 * time.Second)
	var id []byte
	for time.Now().Before(deadline) {
		id, err = os.ReadFile(o.StartupIDFile)
		if err == nil {
			break
		}
		select {
		case err = <-done:
			t.Fatalf("guarded serve failed: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if len(id) != 33 {
		t.Fatal("exclusive startup ID missing")
	}
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Get("http://" + o.Listen + "/health")
	if err != nil {
		t.Fatal("owned listener handshake failed")
	}
	response.Body.Close()
	if response.Header.Get("X-Codex-Proxy-Startup-ID") != strings.TrimSpace(string(id)) {
		t.Fatal("startup identity mismatch")
	}
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not join")
	}
	if ServeProbe(context.Background(), o) == nil {
		t.Fatal("replayed capability started listener")
	}
}

type probeRoundTrip func(*http.Request) (*http.Response, error)

func (f probeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeCodexClientNegotiatesHTTP2WithoutProxy(t *testing.T) {
	codexTransport := probeCodexClient().Transport.(*http.Transport)
	nativeTransport := nativeProbeClient().Transport.(*http.Transport)
	if !codexTransport.ForceAttemptHTTP2 || codexTransport.Proxy != nil || codexTransport.DisableCompression != true {
		t.Fatal("codex probe transport must negotiate HTTP/2, bypass proxies and stay identity-encoded")
	}
	if nativeTransport.ForceAttemptHTTP2 {
		t.Fatal("native probe transport changed")
	}
}

func TestProbeHeadersRequestUpstreamIsIdentityEncoded(t *testing.T) {
	in := http.Header{"Accept-Encoding": {"gzip, deflate, br, zstd"}, "Authorization": {"Bearer fixture"}, "Anthropic-Beta": {"one", "two"}, "X-Codex-Proxy-Key": {"cdx_fixture"}}
	out := probeHeaders(in, false)
	if out.Get("Accept-Encoding") != "" || out.Get("X-Codex-Proxy-Key") != "" || out.Get("Authorization") != "Bearer fixture" || len(out.Values("Anthropic-Beta")) != 2 {
		t.Fatalf("upstream request headers=%v", out)
	}
	response := probeHeaders(http.Header{"Content-Encoding": {"identity"}, "Content-Type": {"application/json"}}, true)
	if response.Get("Content-Encoding") != "identity" || response.Get("Content-Type") != "application/json" {
		t.Fatalf("relayed response headers=%v", response)
	}
}

func TestProbeGatewayFixedOriginByteRelay(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	issued, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "phase0"})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"claude-fixture","messages":[]}`)
	stream := []byte(":fixture-ping\r\nevent: future_fixture\r\ndata: {\"fixture\":true}\r\n\r\n")
	calls := 0
	gateway := &probeGateway{keys: keys, mode: "native", startup: "0123456789abcdef0123456789abcdef", client: &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://api.anthropic.com/v1/messages?fixture=1" || r.Host != "api.anthropic.com" {
			t.Fatal("native origin drift")
		}
		if r.Header.Get("X-Codex-Proxy-Key") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer fixture-oauth" || r.Header.Get("X-Api-Key") != "fixture-api" || !reflect.DeepEqual(r.Header.Values("Anthropic-Beta"), []string{"fixture-one", "fixture-two"}) {
			t.Fatal("credential/header isolation drift")
		}
		got, _ := io.ReadAll(r.Body)
		if !bytes.Equal(got, body) {
			t.Fatal("native body changed")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Fixture": {"one", "two"}, "Set-Cookie": {"forbidden"}, "Location": {"https://wrong.invalid"}}, Body: io.NopCloser(bytes.NewReader(stream))}, nil
	})}}
	request := httptest.NewRequest("POST", "http://127.0.0.1:11001/anthropic/v1/messages?fixture=1", bytes.NewReader(body))
	request.Header.Set("X-Codex-Proxy-Key", issued.Plaintext)
	request.Header.Set("Authorization", "Bearer fixture-oauth")
	request.Header.Set("X-Api-Key", "fixture-api")
	request.Header.Set("Content-Type", "application/json")
	request.Header["Anthropic-Beta"] = []string{"fixture-one", "fixture-two"}
	request.Header.Set("Cookie", "forbidden")
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != 200 || calls != 1 || !bytes.Equal(recorder.Body.Bytes(), stream) {
		t.Fatalf("native byte relay failed: status=%d calls=%d", recorder.Code, calls)
	}
	if recorder.Header().Get("Location") != "" || recorder.Header().Get("Set-Cookie") != "" || !reflect.DeepEqual(recorder.Header().Values("X-Fixture"), []string{"one", "two"}) {
		t.Fatal("response header relay drift")
	}
	request = httptest.NewRequest("POST", "/anthropic/v1/messages", strings.NewReader(string(body)))
	recorder = httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	if recorder.Code != 401 || calls != 1 {
		t.Fatal("missing local key reached provider")
	}
}

func TestProbeGatewayProObservationBufferDestroyed(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.Issue(context.Background(), clientkeys.Attributes{User: "fixture", Device: "fixture", Application: "phase0"})
	if err != nil {
		t.Fatal(err)
	}
	var borrowed []byte
	gateway := &probeGateway{mode: "pro", keys: keys, pro: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"fixture":true}`) }), observe: func(x probeExchange) error { borrowed = x.Response; return nil }}
	r := httptest.NewRequest("GET", "/anthropic/v1/models", nil)
	r.Header.Set("X-Codex-Proxy-Key", key.Plaintext)
	gateway.ServeHTTP(httptest.NewRecorder(), r)
	if len(borrowed) == 0 {
		t.Fatal("no observation")
	}
	for _, b := range borrowed {
		if b != 0 {
			t.Fatal("Pro response survives owned handler lifetime")
		}
	}
}
