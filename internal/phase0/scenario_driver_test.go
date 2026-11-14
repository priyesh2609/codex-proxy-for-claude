package phase0

import (
	"bufio"
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/store"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type probeDriverCancelBody struct{ ctx context.Context }

func (b *probeDriverCancelBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}
func (*probeDriverCancelBody) Close() error { return nil }

func TestProbeDriverFakeClaudeProcess(t *testing.T) {
	mode := os.Getenv("CODEX_PROXY_PHASE0_MODE")
	if mode != "native" && mode != "pro" {
		return
	}
	_ = os.WriteFile("fake-pid", []byte(strconv.Itoa(os.Getpid())), 0600)
	base := os.Getenv("ANTHROPIC_BASE_URL")
	key, ok := strings.CutPrefix(os.Getenv("ANTHROPIC_CUSTOM_HEADERS"), "X-Codex-Proxy-Key: ")
	if !ok || !strings.HasPrefix(key, "cdx_") || len(key) != 36 || os.Getenv("CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY") != "1" || os.Getenv("GOTRACEBACK") != "none" || os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("ANTHROPIC_AUTH_TOKEN") != "" {
		os.Exit(92)
	}
	cwd, err := os.Getwd()
	if err != nil {
		os.Exit(98)
	}
	fixture := filepath.Join(cwd, "fixture.txt")
	if content, err := os.ReadFile(fixture); err != nil || string(content) != fixtureSentinel+"\n" {
		os.Exit(99)
	}
	input := bufio.NewReader(os.Stdin)
	modern := os.Getenv("PHASE0_FAKE_CLIENT") == "modern"
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	agentHeader := ""
	request := func(ctx context.Context, method, path, payload, session string) ([]byte, int, error) {
		var body io.Reader
		if payload != "" {
			body = strings.NewReader(payload)
		}
		if modern && method == http.MethodPost && strings.HasPrefix(path, "/v1/messages") {
			path += "?beta=true"
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, body)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("X-Codex-Proxy-Key", key)
		req.Header.Set("Authorization", "Bearer fixture-oauth")
		req.Header.Set("X-Api-Key", "fixture-api")
		req.Header["Anthropic-Beta"] = []string{"beta-one", "beta-two"}
		req.Header.Set("User-Agent", "claude-cli/2.1.273")
		if session != "" {
			req.Header.Set("X-Claude-Code-Session-Id", session)
		}
		if agentHeader != "" {
			req.Header.Set("X-Claude-Code-Agent-Id", agentHeader)
		}
		response, err := client.Do(req)
		if err != nil {
			return nil, 0, err
		}
		responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		_ = response.Body.Close()
		return responseBody, response.StatusCode, nil
	}
	post := func(payload, session string) []byte {
		body, status, err := request(context.Background(), http.MethodPost, "/v1/messages", payload, session)
		if status == 529 {
			body, status, err = request(context.Background(), http.MethodPost, "/v1/messages", payload, session)
		}
		if err != nil || status < 200 || status >= 300 {
			os.Exit(95)
		}
		return body
	}
	var model string
	message := func(command string) string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}]}]}`, model, command)
	}
	readLine := func(want string) {
		line, err := input.ReadString('\n')
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if err != nil || line != want {
			os.Exit(93)
		}
	}
	background := func(payload string) {
		body, status, err := request(context.Background(), http.MethodPost, "/v1/messages", payload, fixtureSession)
		if err != nil || status != 200 || !bytes.Contains(body, []byte("message_stop")) {
			os.Exit(79)
		}
	}
	if modern {
		// 2.1.282 shape: unauthenticated hello, then a quota probe, and no
		// client-side gateway model discovery on a subscription login.
		hello, err := http.NewRequest(http.MethodHead, base+"/api/hello", nil)
		if err != nil {
			os.Exit(78)
		}
		response, err := client.Do(hello)
		if err != nil || response.StatusCode != 200 {
			os.Exit(78)
		}
		_ = response.Body.Close()
		if _, status, err := request(context.Background(), http.MethodPost, "/v1/messages", `{"model":"claude-default","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`, fixtureSession); err != nil || status != 200 {
			os.Exit(77)
		}
		fmt.Print("PHASE0_PROMPT> ")
		line, err := input.ReadString('\n')
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if err != nil || !strings.HasPrefix(line, "/model ") {
			os.Exit(76)
		}
		model = strings.TrimPrefix(line, "/model ")
		if _, status, err := request(context.Background(), http.MethodPost, "/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]}`, model), fixtureSession); err != nil || status != 200 {
			os.Exit(75)
		}
	} else {
		discovery, status, err := request(context.Background(), http.MethodGet, "/v1/models", "", fixtureSession)
		if err != nil || status != 200 {
			os.Exit(94)
		}
		var catalog struct{ Data []struct{ ID string } }
		if json.Unmarshal(discovery, &catalog) != nil || len(catalog.Data) == 0 {
			os.Exit(92)
		}
		model = catalog.Data[0].ID
		fmt.Print("PHASE0_PROMPT> ")
		readLine("/model " + model)
	}
	fmt.Print("PHASE0_PROMPT> ")
	if mode == "pro" {
		readLine("PHASE0_ITEM9_PRO_SIGNING: reason briefly, then reply with the single word DONE. Do not use any tools.")
		post(message("PHASE0_ITEM9_PRO_SIGNING: reason briefly, then reply with the single word DONE. Do not use any tools."), fixtureSession)
		fmt.Print("PHASE0_PROMPT> ")
		readLine("/exit")
		fmt.Print("PHASE0_EXITED\n")
		return
	}
	type terminalAction struct {
		command string
		run     func(string)
	}
	simple := func(command string) { post(message(command), fixtureSession) }
	toolResult := func(tag string) string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":%q}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":%q}]}]}`, model, fixture, tag)
	}
	agentRun := func(letter, command, childSession string) {
		post(message(command), fixtureSession)
		prompt := "Phase0 fixture " + letter + ": use only Read on " + fixture + " once, then reply DONE. Do not use any other tool."
		childPrompt := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, prompt)
		if letter == "B" {
			childPrompt = fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":[{"type":"text","text":%q}]}]}`, model, prompt)
		}
		if modern {
			// 2.1.282: subagents keep the parent session and add an agent id.
			childSession, agentHeader = fixtureSession, "ae5e633089eb593c"+strings.ToLower(letter)
		}
		post(childPrompt, childSession)
		readID := "fixture-agent-" + strings.ToLower(letter) + "-read"
		readResult := fmt.Sprintf("%q", fixtureSentinel)
		if letter == "B" {
			readResult = fmt.Sprintf(`[{"type":"text","text":%q}]`, "1→"+fixtureSentinel)
		}
		post(fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Read","input":{"file_path":%q}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%s}]}]}`, model, readID, fixture, readID, readResult), childSession)
		agentHeader = ""
		agentID := "fixture-agent-" + strings.ToLower(letter)
		agentResult := `"DONE"`
		if letter == "B" {
			agentResult = `[{"type":"text","text":"Result: DONE (completed)"}]`
		}
		post(fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Agent","input":{"prompt":%q,"description":%q,"subagent_type":"general-purpose"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%s}]}]}`, model, agentID, prompt, "Phase0 fixture "+letter, agentID, agentResult), fixtureSession)
	}
	actions := []terminalAction{
		{"PHASE0_ITEM2_MODEL " + fixtureSentinel, simple},
		{"PHASE0_ITEM2_RETRY " + fixtureSentinel, simple},
		{"Read " + fixture + " once, then reply PHASE0_ITEM2_READ_DONE.", func(command string) {
			post(message(command), fixtureSession)
			post(toolResult("PHASE0_ITEM2_TOOL_RESULT"), fixtureSession)
		}},
		{"/compact Preserve " + fixtureSentinel, simple},
		{"Launch Agent with prompt: Phase0 fixture A: use only Read on " + fixture + " once, then reply DONE. Do not use any other tool.", func(command string) { agentRun("A", command, "22345678-1234-4123-8123-123456789abc") }},
		{"Launch Agent with prompt: Phase0 fixture B: use only Read on " + fixture + " once, then reply DONE. Do not use any other tool.", func(command string) { agentRun("B", command, "32345678-1234-4123-8123-123456789abc") }},
		{"PHASE0_ITEM3_ORDINARY " + fixtureSentinel + " then Read the fixture once.", func(command string) {
			post(message(command), fixtureSession)
			post(toolResult("PHASE0_ITEM3_TOOL_CONTINUATION "+fixtureSentinel), fixtureSession)
		}},
		{"PHASE0_ITEM3_CACHE_MOVED " + fixtureSentinel, simple},
		{"/compact Preserve post-compaction " + fixtureSentinel, simple},
		{"PHASE0_ITEM4_CATALOG", simple}, {"PHASE0_ITEM4_DETAIL", simple}, {"PHASE0_ITEM5_HEADERS", simple}, {"PHASE0_ITEM6_STREAM", simple}, {"PHASE0_ITEM7_COUNT", simple},
		{"PHASE0_ITEM8_CANCEL produce a long fixture response", func(command string) {
			requestContext, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			go func() {
				_, _, err := request(requestContext, http.MethodPost, "/v1/messages", message(command), fixtureSession)
				result <- err
			}()
			select {
			case <-interrupts:
				cancel()
			case <-time.After(time.Second):
				os.Exit(86)
			}
			if err := <-result; err == nil {
				os.Exit(85)
			}
		}},
		{"PHASE0_ITEM8_ERROR", simple},
		{"PHASE0_ITEM9_ORDINARY_THINKING ultrathink, then Read the fixture once.", func(command string) {
			post(message(command), fixtureSession)
			post(toolResult("PHASE0_ITEM9_TOOL_CONTINUATION"), fixtureSession)
		}},
		{"PHASE0_ITEM10_TOOL_CONTINUATION with the suspended anchor and one Read.", func(command string) {
			post(message(command), fixtureSession)
			post(toolResult("PHASE0_ITEM10_SUSPENDED_ANCHOR"), fixtureSession)
		}},
	}
	marker := ""
	actions = append(actions, terminalAction{"PHASE0_ITEM11_MARKER_SEED with one Read.", func(command string) {
		seed := post(message(command), fixtureSession)
		prefix := []byte(`"signature":"`)
		at := bytes.Index(seed, prefix)
		if at < 0 {
			os.Exit(88)
		}
		rest := seed[at+len(prefix):]
		end := bytes.IndexByte(rest, '"')
		if end <= 0 {
			os.Exit(87)
		}
		marker = string(rest[:end])
		post(fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"fixture-only","signature":%q},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":%q}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`, model, marker, fixture), fixtureSession)
	}})
	marked := func() string {
		return fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"native-visible","signature":"native-signature-fixture"},{"type":"thinking","thinking":"fixture-only","signature":%q},{"type":"text","text":"fixture-visible"},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":%q}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`, model, marker, fixture)
	}
	actions = append(actions,
		terminalAction{"PHASE0_ITEM12_BEFORE_RESTART", func(string) { post(marked(), fixtureSession) }},
		terminalAction{"PHASE0_ITEM10_AFTER_RESTART", func(command string) { post(message(command), fixtureSession) }},
		terminalAction{"PHASE0_ITEM12_NATIVE_AFTER_RESTART", func(string) { post(marked(), fixtureSession) }},
	)
	for index, action := range actions {
		_ = os.WriteFile("fake-progress", []byte(fmt.Sprint(index)), 0600)
		readLine(action.command)
		action.run(action.command)
		if modern {
			if index == 0 {
				background(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"<session>\nfixture\n</session>\n\nWrite the title in the predominant language."}]}]}`, model))
			}
			background(fmt.Sprintf(`{"model":%q,"stream":true,"tools":[{"name":"Read"}],"messages":[{"role":"user","content":"fixture"},{"role":"assistant","content":"ok"},{"role":"user","content":"[SUGGESTION MODE: Suggest what the user might naturally type next.]"}]}`, model))
		}
		fmt.Print("PHASE0_PROMPT> ")
	}
	readLine("/exit")
	fmt.Print("PHASE0_EXITED\n")
}

func TestProbeDriverRunsBoundedFakeClaudeSequence(t *testing.T) {
	quiet, gap := probeQuietPeriod, probeSubmitGap
	probeQuietPeriod, probeSubmitGap = 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { probeQuietPeriod, probeSubmitGap = quiet, gap })
	for _, run := range []struct{ mode, client string }{{"native", "legacy"}, {"pro", "legacy"}, {"native", "modern"}, {"pro", "modern"}} {
		mode := run.mode
		t.Run(mode+"-"+run.client, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			fixtureDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			fixture := filepath.Join(fixtureDir, "fixture.txt")
			if err = os.WriteFile(fixture, []byte(fixtureSentinel+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			fakeDir := t.TempDir()
			testBinary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			fake := filepath.Join(fakeDir, "claude")
			script := fmt.Sprintf("#!/bin/sh\nprintf shell > fake-shell-status\ntest \"$#\" -eq 0 || exit 90\nexec %q -test.run=^TestProbeDriverFakeClaudeProcess$ -test.v=false\n", testBinary)
			if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
			launcher := filepath.Join(t.TempDir(), "phase0-capture")
			launcherScript := fmt.Sprintf("#!/bin/sh\nprintf launcher > launcher-status\ntest \"$#\" -eq 2 || exit 80\ntest \"$1\" = probe-secret-launch -a \"$2\" = claude || exit 81\nkey=$(/bin/cat <&3) || exit 82\ntest \"${#key}\" -eq 36 || exit 83\nexport ANTHROPIC_CUSTOM_HEADERS=\"X-Codex-Proxy-Key: $key\"\nexport PHASE0_FAKE_CLIENT=%s\nexec %q\n", run.client, fake)
			if err = os.WriteFile(launcher, []byte(launcherScript), 0700); err != nil {
				t.Fatal(err)
			}

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := listener.Addr().String()
			_ = listener.Close()
			o := ProbeServeOptions{Listen: address, DataDir: root, StartupIDFile: filepath.Join(root, "startup-id"), ControllerID: "0123456789abcdef0123456789abcdef", Mode: mode, Origin: AnthropicOrigin, NoRefresh: true, Config: config.Config{ModelNamespaceSeparator: ":"}}
			if mode == "pro" {
				o.Config.Subscriptions = []config.Subscription{{Name: "pro", Type: "chatgpt_codex", Plan: "pro", Models: config.Models{Auto: true}}}
			}
			capability, err := newProbeCapability(o)
			if err != nil {
				t.Fatal(err)
			}
			defer capability.dir.close()
			o.Capability = capability
			db, err := store.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			keys := clientkeys.New(db)
			key, err := keys.IssueSecret(context.Background(), clientkeys.Attributes{User: "phase0", Device: "fixture", Application: "probe"})
			if err != nil {
				t.Fatal(err)
			}
			if len(key.Bytes) != 36 {
				t.Fatalf("test key length=%d", len(key.Bytes))
			}
			response := func(path string, requestBody []byte) *http.Response {
				header := make(http.Header)
				body := `{"data":[{"id":"claude-fixture","type":"model"}],"has_more":false}`
				if mode == "pro" {
					body = `{"data":[{"id":"pro:gpt-fixture","type":"model"}],"has_more":false}`
				}
				if strings.Contains(path, "/v1/models/") {
					body = `{"id":"claude-fixture","type":"model"}`
				} else if strings.Contains(path, "count_tokens") {
					body = `{"input_tokens":3}`
				} else if strings.Contains(path, "/messages") {
					header.Set("Content-Type", "text/event-stream")
					body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
					if (bytes.Contains(requestBody, []byte("fixture-agent-a-read")) || bytes.Contains(requestBody, []byte("fixture-agent-b-read"))) && bytes.Contains(requestBody, []byte(fixtureSentinel)) {
						body = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"DONE\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
					}
					toolName, toolInput := "", ""
					if !bytes.Contains(requestBody, []byte(`"type":"tool_result"`)) {
						switch {
						case bytes.Contains(requestBody, []byte("PHASE0_ITEM2_READ_DONE")), bytes.Contains(requestBody, []byte("PHASE0_ITEM3_ORDINARY")), bytes.Contains(requestBody, []byte("PHASE0_ITEM9_ORDINARY_THINKING")), bytes.Contains(requestBody, []byte("PHASE0_ITEM10_TOOL_CONTINUATION")):
							toolName, toolInput = "Read", fmt.Sprintf(`{"file_path":%q}`, fixture)
						case bytes.Contains(requestBody, []byte("Launch Agent with prompt: Phase0 fixture A:")):
							toolName, toolInput = "Agent", fmt.Sprintf(`{"prompt":%q,"description":"Phase0 fixture A","subagent_type":"general-purpose"}`, "Phase0 fixture A: use only Read on "+fixture+" once, then reply DONE. Do not use any other tool.")
						case bytes.Contains(requestBody, []byte("Launch Agent with prompt: Phase0 fixture B:")):
							toolName, toolInput = "Agent", fmt.Sprintf(`{"prompt":%q,"description":"Phase0 fixture B","subagent_type":"general-purpose"}`, "Phase0 fixture B: use only Read on "+fixture+" once, then reply DONE. Do not use any other tool.")
						case bytes.Contains(requestBody, []byte("Phase0 fixture A:")), bytes.Contains(requestBody, []byte("Phase0 fixture B:")):
							toolName, toolInput = "Read", fmt.Sprintf(`{"file_path":%q}`, fixture)
						}
					}
					if toolName != "" {
						toolID := "fixture-tool"
						switch {
						case toolName == "Agent" && strings.Contains(toolInput, "fixture A"):
							toolID = "fixture-agent-a"
						case toolName == "Agent" && strings.Contains(toolInput, "fixture B"):
							toolID = "fixture-agent-b"
						case toolName == "Read" && bytes.Contains(requestBody, []byte("Phase0 fixture A:")):
							toolID = "fixture-agent-a-read"
						case toolName == "Read" && bytes.Contains(requestBody, []byte("Phase0 fixture B:")):
							toolID = "fixture-agent-b-read"
						}
						body = fmt.Sprintf("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q,\"input\":%s}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n", toolID, toolName, toolInput)
					}
				}
				return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}
			}
			var observedMu sync.Mutex
			var observed []string
			gateway := &probeGateway{mode: mode, keys: keys, tools: &probeToolPolicy{fixture: fixture}, control: &probeScenarioControl{generation: 1}, observe: func(x probeExchange) error {
				semantic := map[string]string{
					"2/ordinary": "PHASE0_ITEM2_READ_DONE", "2/model": "PHASE0_ITEM2_MODEL", "2/retry": "PHASE0_ITEM2_RETRY",
					"2/tool": "PHASE0_ITEM2_TOOL_RESULT", "2/compact": "/compact Preserve",
					"2/agent-a-start": "Launch Agent with prompt: Phase0 fixture A:", "2/subagent-a": "Phase0 fixture A:",
					"2/subagent-a-read-result": "fixture-agent-a-read", "2/agent-a-parent-result": "fixture-agent-a",
					"2/agent-b-start": "Launch Agent with prompt: Phase0 fixture B:", "2/subagent-b": "Phase0 fixture B:",
					"2/subagent-b-read-result": "fixture-agent-b-read", "2/agent-b-parent-result": "fixture-agent-b",
					"3/ordinary": "PHASE0_ITEM3_ORDINARY", "3/tool": "PHASE0_ITEM3_TOOL_CONTINUATION", "3/cache-moved": "PHASE0_ITEM3_CACHE_MOVED", "3/compact": "/compact Preserve post-compaction",
					"5/headers": "PHASE0_ITEM5_HEADERS", "6/stream": "PHASE0_ITEM6_STREAM", "8/cancel": "PHASE0_ITEM8_CANCEL",
					"9/ordinary": "PHASE0_ITEM9_ORDINARY_THINKING", "9/tool": "PHASE0_ITEM9_TOOL_CONTINUATION", "9/pro-signing": "PHASE0_ITEM9_PRO_SIGNING",
					"10/tool": "PHASE0_ITEM10_TOOL_CONTINUATION", "10/suspended": "PHASE0_ITEM10_SUSPENDED_ANCHOR", "10/restart": "PHASE0_ITEM10_AFTER_RESTART",
				}
				if want := semantic[fmt.Sprintf("%d/%s", x.Item, x.Step)]; want != "" && !bytes.Contains(x.Request, []byte(want)) {
					return ErrProbeRejected
				}
				if x.Item == 8 && x.Step == "cancel" && !x.Canceled {
					return ErrProbeRejected
				}
				observedMu.Lock()
				defer observedMu.Unlock()
				observed = append(observed, fmt.Sprintf("%d/%s/%s/g%d", x.Item, x.Step, x.Source, x.Generation))
				return nil
			}}
			gateway.client = &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				if err != nil {
					return nil, err
				}
				if bytes.Contains(body, []byte("PHASE0_ITEM8_CANCEL")) {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: &probeDriverCancelBody{ctx: r.Context()}, Request: r}, nil
				}
				return response(r.URL.Path, body), nil
			})}
			gateway.pro = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got := response(r.URL.Path, nil)
				for name, values := range got.Header {
					w.Header()[name] = values
				}
				w.WriteHeader(got.StatusCode)
				_, _ = io.Copy(w, got.Body)
				_ = got.Body.Close()
			})
			capability.gateway = gateway
			server := &probeServing{options: o}
			if err = server.start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer server.stop()
			selected := false
			phase := &probePhase{mode: mode, data: root, cwd: fixtureDir, fixture: fixture, executable: func() (string, error) { selected = true; return launcher, nil }, server: server, key: key, options: ProbeOptions{Listen: address, Timeout: 10 * time.Second}}
			closed, envErr := closedEnvironment(os.Environ(), "http://"+address+"/anthropic", mode)
			if envErr != nil {
				t.Fatalf("test child environment rejected: %v", err)
			}
			if !slices.Contains(closed, "PATH="+os.Getenv("PATH")) {
				t.Fatal("fake Claude PATH was not retained")
			}
			output, err := driveProbeScenario(context.Background(), phase)
			var transcript string
			if output != nil {
				output.mu.Lock()
				transcript = string(output.bytes)
				output.mu.Unlock()
				output.Destroy()
			}
			if err != nil {
				observedMu.Lock()
				defer observedMu.Unlock()
				status, _ := os.ReadFile(filepath.Join(fixtureDir, "fake-shell-status"))
				launcherStatus, _ := os.ReadFile(filepath.Join(fixtureDir, "launcher-status"))
				progress, _ := os.ReadFile(filepath.Join(fixtureDir, "fake-progress"))
				t.Fatalf("fake Claude sequence failed: %v transcript=%q observed=%v shell=%q launcher=%q selected=%t progress=%q", err, transcript, observed, status, launcherStatus, selected, progress)
			}
			if err = server.stop(); err != nil {
				t.Fatalf("server cleanup failed: %v", err)
			}
			observedMu.Lock()
			got := append([]string(nil), observed...)
			observedMu.Unlock()
			want := []string{"1/discovery/client_observed/g1", "9/pro-signing/client_observed/g1"}
			if mode == "native" {
				want = []string{
					"1/discovery/client_observed/g1", "2/model/client_observed/g1",
					"2/synthetic-retry/synthetic_retry_injected/g1", "2/retry/client_observed/g1", "3/retry/client_observed/g1",
					"2/ordinary/client_observed/g1", "2/tool/client_observed/g1", "2/compact/client_observed/g1",
					"2/agent-a-start/client_observed/g1", "2/subagent-a/client_observed/g1", "2/subagent-a-read-result/client_observed/g1", "2/agent-a-parent-result/client_observed/g1",
					"2/agent-b-start/client_observed/g1", "2/subagent-b/client_observed/g1", "2/subagent-b-read-result/client_observed/g1", "2/agent-b-parent-result/client_observed/g1",
					"3/ordinary/client_observed/g1",
					"3/tool/client_observed/g1", "3/cache-moved/client_observed/g1", "3/compact/client_observed/g1",
					"4/catalog/gateway_probe/g1", "4/detail/gateway_probe/g1", "5/headers/client_observed/g1",
					"6/stream/client_observed/g1", "7/count/gateway_probe/g1", "8/cancel/client_observed/g1",
					"8/error/gateway_probe/g1", "9/ordinary/client_observed/g1", "9/tool/client_observed/g1",
					"10/tool/client_observed/g1", "10/suspended/client_observed/g1",
					"11/marker-seed/synthetic_fixture/g1", "11/marker-return/client_observed/g1",
					"12/before-restart/client_observed/g1", "10/restart/client_observed/g2",
					"12/native-after-restart/client_observed/g2",
				}
			}
			if run.client == "modern" {
				want[0] = "1/discovery/gateway_probe/g1"
			}
			if !slices.Equal(got, want) {
				t.Fatalf("driver observation order=%v, want %v", got, want)
			}
			pidBytes, err := os.ReadFile(filepath.Join(fixtureDir, "fake-pid"))
			if err != nil {
				t.Fatal("fake Claude did not publish process identity")
			}
			pid, err := strconv.Atoi(string(pidBytes))
			if err != nil || syscall.Kill(pid, 0) != syscall.ESRCH {
				t.Fatal("fake Claude process survived successful driver completion")
			}
		})
	}
}

func TestProbeDriverProductionPhaseCannotInjectExecutable(t *testing.T) {
	o, hooks, _, _ := controllerFixture(t)
	original := hooks.drive
	checked := 0
	hooks.drive = func(ctx context.Context, phase *probePhase) (*ownedOutput, error) {
		if phase.executable != nil {
			t.Fatal("production phase accepted executable override")
		}
		checked++
		return original(ctx, phase)
	}
	if err := runProbe(context.Background(), o, hooks); err != nil {
		t.Fatalf("production phase construction failed: %v", err)
	}
	if checked != 2 {
		t.Fatalf("checked %d production phases, want 2", checked)
	}
}

func TestProbeDriverRejectsUnexpectedInteractivePrompts(t *testing.T) {
	for _, output := range []string{
		"Permission required before continuing > ",
		"Allow this tool? > ",
		"Approve this action > ",
		"Hook error: fixture > ",
		"MCP server needs login > ",
		"Update available > ",
		"Trust this folder > ",
	} {
		t.Run(strings.Fields(output)[0], func(t *testing.T) {
			owned := &ownedOutput{bytes: []byte(output), limit: 4 << 20}
			cursor := 0
			if err := waitProbePrompt(context.Background(), owned, &cursor); err == nil {
				t.Fatal("unexpected interactive prompt accepted")
			}
		})
	}
	owned := &ownedOutput{bytes: []byte("Claude fixture ready> "), limit: 4 << 20}
	cursor := 0
	if err := waitProbePrompt(context.Background(), owned, &cursor); err != nil || cursor != len(owned.bytes) {
		t.Fatal("bounded ordinary prompt was not consumed exactly once")
	}
	modern := "\x1b[39m\r\r\n❯ \x1b[2mTry\x1b[7G\"fix lint errors\"\r\n❯ next"
	owned = &ownedOutput{bytes: []byte(modern), limit: 4 << 20}
	cursor = 0
	if err := waitProbePrompt(context.Background(), owned, &cursor); err != nil || cursor != strings.Index(modern, " ")+len(" ") {
		t.Fatalf("2.1.282 idle prompt was not consumed at its first occurrence: cursor=%d", cursor)
	}
	if err := waitProbePrompt(context.Background(), owned, &cursor); err != nil || cursor != strings.LastIndex(modern, " ")+len(" ") {
		t.Fatal("second 2.1.282 idle prompt was not consumed")
	}
	owned = &ownedOutput{bytes: []byte("Trust this folder ❯ "), limit: 4 << 20}
	cursor = 0
	if err := waitProbePrompt(context.Background(), owned, &cursor); err == nil {
		t.Fatal("forbidden prompt accepted behind the 2.1.282 marker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	owned = &ownedOutput{bytes: []byte("unterminated ❯ output"), limit: 4 << 20}
	cursor = 0
	if err := waitProbePrompt(ctx, owned, &cursor); err == nil {
		t.Fatal("missing prompt state did not fail closed")
	}
}

type probeWriteLog struct{ writes []string }

func (w *probeWriteLog) Write(b []byte) (int, error) {
	w.writes = append(w.writes, string(b))
	return len(b), nil
}

func TestProbeDriverTypesClearedLineThenSeparateSubmit(t *testing.T) {
	gap := probeSubmitGap
	probeSubmitGap = time.Millisecond
	t.Cleanup(func() { probeSubmitGap = gap })
	w := &probeWriteLog{}
	if err := typeProbeLine(context.Background(), w, "PHASE0_ITEM8_ERROR"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.writes, []string{"\x15", "PHASE0_ITEM8_ERROR", "\r"}) {
		t.Fatalf("writes=%q", w.writes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w = &probeWriteLog{}
	if typeProbeLine(ctx, w, "x") == nil || len(w.writes) != 1 {
		t.Fatalf("canceled typing continued: %q", w.writes)
	}
}

func TestProbeDriverIdleWaitsForQuietPrompt(t *testing.T) {
	quiet := probeQuietPeriod
	probeQuietPeriod = 80 * time.Millisecond
	t.Cleanup(func() { probeQuietPeriod = quiet })
	owned := &ownedOutput{bytes: []byte("❯ busy"), limit: 4 << 20}
	stop := make(chan struct{})
	busyUntil := time.Now().Add(250 * time.Millisecond)
	go func() {
		for time.Now().Before(busyUntil) {
			owned.mu.Lock()
			owned.bytes = append(owned.bytes, '.')
			owned.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		close(stop)
	}()
	cursor := 0
	started := time.Now()
	if err := waitProbeIdle(context.Background(), owned, &cursor); err != nil {
		t.Fatal(err)
	}
	<-stop
	owned.mu.Lock()
	total := len(owned.bytes)
	owned.mu.Unlock()
	if time.Since(started) < 250*time.Millisecond || cursor != total {
		t.Fatalf("idle accepted while output was still streaming: elapsed=%v cursor=%d total=%d", time.Since(started), cursor, total)
	}
	owned = &ownedOutput{bytes: []byte("❯  Allow this tool?"), limit: 4 << 20}
	cursor = 0
	if waitProbeIdle(context.Background(), owned, &cursor) == nil {
		t.Fatal("forbidden prompt after the idle marker was accepted")
	}
}

func TestProbeGatewayToolGateIncrementalAndClosed(t *testing.T) {
	start := []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"fixture\",\"name\":\"Read\",\"input\":{}}}\n\n")
	delta := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\\\"/fixture/one.txt\\\"}\"}}\n\n")
	stop := []byte("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
	ping := []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")
	for _, bad := range []bool{false, true} {
		var output bytes.Buffer
		gate := newProbeToolGate(&output, &probeToolPolicy{fixture: "/fixture/one.txt"})
		if _, err := gate.Write(ping); err != nil || !bytes.Equal(output.Bytes(), ping) {
			t.Fatal("safe SSE did not stream immediately")
		}
		if bad {
			delta = bytes.ReplaceAll(delta, []byte("one.txt"), []byte("other.txt"))
		}
		for _, frame := range [][]byte{start, ping, delta} {
			for _, c := range frame {
				if _, err := gate.Write([]byte{c}); err != nil {
					t.Fatal("bounded incomplete tool frame rejected")
				}
			}
		}
		if !bytes.Equal(output.Bytes(), ping) {
			t.Fatal("tool block leaked before validation")
		}
		_, err := gate.Write(stop)
		if bad {
			if err == nil || !bytes.Equal(output.Bytes(), ping) {
				t.Fatal("unapproved tool reached child")
			}
		} else {
			want := bytes.Join([][]byte{ping, start, ping, delta, stop}, nil)
			if err != nil || !bytes.Equal(output.Bytes(), want) || gate.Close() != nil {
				t.Fatal("approved tool bytes/order changed")
			}
		}
		gate.Destroy()
	}
}

func TestProbeGatewayToolGateReportsValidatedOwnedID(t *testing.T) {
	var output bytes.Buffer
	called := false
	gate := newProbeToolGate(&output, &probeToolPolicy{fixture: "/fixture/one.txt"})
	gate.onTool = func(name string, id []byte) error {
		called = name == "Read" && string(id) == "fixture-read-id"
		id[0] = 'X'
		return nil
	}
	stream := []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"fixture-read-id\",\"name\":\"Read\",\"input\":{\"file_path\":\"/fixture/one.txt\"}}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	if _, err := gate.Write(stream); err != nil || gate.Close() != nil || !called || !bytes.Equal(output.Bytes(), stream) {
		t.Fatal("validated tool identity was not reported before relay")
	}
	gate.Destroy()
}

func TestProbeGatewayToolGateRejectsCallbackBeforeRelay(t *testing.T) {
	var output bytes.Buffer
	gate := newProbeToolGate(&output, &probeToolPolicy{fixture: "/fixture/one.txt"})
	gate.onTool = func(string, []byte) error { return ErrProbeRejected }
	stream := []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"fixture-read-id\",\"name\":\"Read\",\"input\":{\"file_path\":\"/fixture/one.txt\"}}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	if _, err := gate.Write(stream); err == nil || output.Len() != 0 {
		t.Fatal("rejected tool identity escaped the pre-relay callback")
	}
	gate.Destroy()
}

func TestProbeGatewayExactlyTwoRestrictedAgents(t *testing.T) {
	p := &probeToolPolicy{fixture: "/fixture/one.txt"}
	for _, letter := range []string{"A", "B"} {
		input, _ := json.Marshal(map[string]string{"prompt": "Phase0 fixture " + letter + ": use only Read on /fixture/one.txt once, then reply DONE. Do not use any other tool.", "description": "Phase0 fixture " + letter, "subagent_type": "general-purpose"})
		if p.allow("Agent", input) != nil {
			t.Fatal("exact restricted Agent rejected")
		}
		if letter == "B" && p.allow("Agent", input) == nil {
			t.Fatal("third Agent accepted")
		}
	}
	for name, input := range map[string]string{"Bash": `{"command":"true"}`, "Read": `{"file_path":"/fixture/other.txt"}`, "Agent": `{"prompt":"other","description":"Phase0 fixture A","subagent_type":"general-purpose"}`} {
		if p.allow(name, []byte(input)) == nil {
			t.Fatal("tool scope widened")
		}
	}
}

const fixtureSession = "12345678-1234-4123-8123-123456789abc"
const fixtureSentinel = "PHASE0_FIXTURE_SENTINEL_7e54"

func TestProbeGatewayThinkingSignatureDeltas(t *testing.T) {
	stream := []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"native-signature-fixture\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	signed, unsigned, legacy, _, count := probeThinking(stream)
	if !signed || unsigned || legacy || count != 1 {
		t.Fatal("signed SSE thinking was misclassified")
	}
	stream = bytes.ReplaceAll(stream, []byte("native-signature-fixture"), nil)
	signed, unsigned, _, _, count = probeThinking(stream)
	if signed || !unsigned || count != 1 {
		t.Fatal("unsigned SSE thinking was accepted")
	}
}

func matrixExchanges(t *testing.T) []probeExchange {
	t.Helper()
	header := http.Header{"Authorization": {"Bearer fixture-oauth"}, "X-Api-Key": {"fixture-api"}, "X-Codex-Proxy-Key": {"fixture-key"}, "Anthropic-Beta": {"beta-one", "beta-two"}, "User-Agent": {"claude-cli/2.1.273"}, "X-Claude-Code-Session-Id": {fixtureSession}}
	outgoing := header.Clone()
	outgoing.Del("X-Codex-Proxy-Key")
	body := []byte(`{"model":"claude-fixture","messages":[{"role":"user","content":[{"type":"text","text":"PHASE0_FIXTURE_SENTINEL_7e54","cache_control":{"type":"ephemeral"}}]}]}`)
	base := func(item int, step string) probeExchange {
		return probeExchange{Item: item, Step: step, Mode: "native", Path: "/v1/messages", Incoming: header.Clone(), Outgoing: outgoing.Clone(), Request: append([]byte(nil), body...), Forwarded: append([]byte(nil), body...), Status: 200, Generation: 1}
	}
	var out []probeExchange
	add := func(item int, step string) { out = append(out, base(item, step)) }
	add(1, "discovery")
	out[len(out)-1].Path = "/v1/models"
	add(1, "discovery")
	out[len(out)-1].Path = "/v1/models"
	out[len(out)-1].Mode = "pro"
	for _, step := range []string{"ordinary", "model", "retry", "tool", "compact", "subagent-a", "subagent-b"} {
		add(2, step)
	}
	out[len(out)-2].Incoming.Set("X-Claude-Code-Session-Id", "22345678-1234-4123-8123-123456789abc")
	out[len(out)-1].Incoming.Set("X-Claude-Code-Session-Id", "32345678-1234-4123-8123-123456789abc")
	for _, fixture := range []struct{ step, session string }{
		{"agent-a-start", fixtureSession}, {"subagent-a-read-result", "22345678-1234-4123-8123-123456789abc"}, {"agent-a-parent-result", fixtureSession},
		{"agent-b-start", fixtureSession}, {"subagent-b-read-result", "32345678-1234-4123-8123-123456789abc"}, {"agent-b-parent-result", fixtureSession},
	} {
		add(2, fixture.step)
		out[len(out)-1].Incoming.Set("X-Claude-Code-Session-Id", fixture.session)
	}
	for _, step := range []string{"ordinary", "retry", "tool", "cache-moved", "compact"} {
		add(3, step)
	}
	out[len(out)-2].Request = []byte(`{"model":"claude-fixture","messages":[{"role":"user","content":[{"type":"text","text":"PHASE0_FIXTURE_SENTINEL_7e54"}]},{"role":"user","content":[{"type":"text","text":"fixture next turn","cache_control":{"type":"ephemeral"}}]}]}`)
	add(4, "catalog")
	out[len(out)-1].Path = "/v1/models"
	out[len(out)-1].Query = "limit=1000"
	out[len(out)-1].Response = []byte(`{"data":[{"id":"claude-fixture","type":"model"}],"has_more":false,"first_id":"claude-fixture","last_id":"claude-fixture"}`)
	add(4, "detail")
	out[len(out)-1].Path = "/v1/models/claude-fixture"
	out[len(out)-1].Response = []byte(`{"id":"claude-fixture","type":"model"}`)
	add(5, "headers")
	stream := []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\nevent: future_fixture\ndata: {\"type\":\"future_fixture\"}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	add(6, "stream")
	out[len(out)-1].Response = stream
	out[len(out)-1].Relayed = append([]byte(nil), stream...)
	add(7, "count")
	out[len(out)-1].Path = "/v1/messages/count_tokens"
	out[len(out)-1].Response = []byte(`{"input_tokens":3}`)
	add(8, "cancel")
	out[len(out)-1].Canceled = true
	add(8, "error")
	out[len(out)-1].Status = 429
	out[len(out)-1].Response = []byte(`{"error":{"type":"rate_limit_error","message":"fixture only"}}`)
	out[len(out)-1].Relayed = append([]byte(nil), out[len(out)-1].Response...)
	for _, step := range []string{"ordinary", "tool"} {
		add(9, step)
		out[len(out)-1].Response = []byte(`{"content":[{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"},{"type":"redacted_thinking","data":"fixture"}]}`)
	}
	add(9, "pro-signing")
	out[len(out)-1].Mode = "pro"
	out[len(out)-1].Response = []byte(`{"content":[{"type":"thinking","thinking":"fixture-only","signature":"codex-fixture-signature"}]}`)
	nativeHistory := []byte(`{"model":"claude-fixture","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":"fixture.txt"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`)
	for _, step := range []string{"tool", "suspended", "restart"} {
		add(10, step)
		out[len(out)-1].Request = append([]byte(nil), nativeHistory...)
		out[len(out)-1].Forwarded = append([]byte(nil), nativeHistory...)
	}
	out[len(out)-1].Generation = 2
	goldenBytes, err := os.ReadFile("../transition/testdata/marker_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden []struct {
		Marker string `json:"marker"`
	}
	if json.Unmarshal(goldenBytes, &golden) != nil || len(golden) == 0 {
		t.Fatal("marker golden unavailable")
	}
	marked := []byte(fmt.Sprintf(`{"model":"claude-fixture","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"native-visible","signature":"native-signature-fixture"},{"type":"thinking","thinking":"fixture-only","signature":%q},{"type":"text","text":"fixture-visible"},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`, golden[0].Marker))
	add(11, "marker-seed")
	out[len(out)-1].Source = "synthetic_fixture"
	add(11, "marker-return")
	out[len(out)-1].Request = marked
	add(12, "before-restart")
	out[len(out)-1].Request = marked
	add(12, "native-after-restart")
	out[len(out)-1].Generation = 2
	out[len(out)-1].Request = marked
	out[len(out)-1].Forwarded = []byte(`{"model":"claude-fixture","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"native-visible","signature":"native-signature-fixture"},{"type":"text","text":"fixture-visible"},{"type":"tool_use","id":"fixture-tool","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`)
	return out
}

func TestProbeReducerSyntheticFixtureSourceIsSeedOnly(t *testing.T) {
	seed := matrixExchanges(t)
	for _, exchange := range seed {
		if exchange.Source == "synthetic_fixture" {
			if _, err := classifyProbe(seed); err != nil {
				t.Fatalf("exact synthetic seed rejected: %v", err)
			}
			for _, mutate := range []func(*probeExchange){
				func(x *probeExchange) { x.Item = 12 },
				func(x *probeExchange) { x.Step = "marker-return" },
				func(x *probeExchange) { x.Mode = "pro" },
			} {
				changed := exchange
				mutate(&changed)
				if reducer := (&probeReducer{}); reducer.add(changed) == nil {
					t.Fatal("synthetic fixture source escaped marker-seed scope")
				}
			}
			return
		}
	}
	t.Fatal("matrix missing synthetic marker seed")
}

func TestProbeGatewayItems1To12(t *testing.T) {
	exchanges := matrixExchanges(t)
	proof, err := classifyProbe(exchanges)
	if err != nil {
		t.Fatalf("item 1 discovery assertion reached unsupported classifier: %v", err)
	}
	for item := 1; item <= 12; item++ {
		t.Run(fmt.Sprintf("item-%02d", item), func(t *testing.T) {
			if !proof.Items[item-1] {
				t.Fatalf("item %d classification failed", item)
			}
		})
	}
	if !proof.complete() {
		t.Fatal("complete cross-mode proof rejected")
	}
}

func TestProbeReducerRequiresAgentGuardSteps(t *testing.T) {
	for _, missing := range []string{"agent-a-start", "subagent-a-read-result", "agent-a-parent-result", "agent-b-start", "subagent-b-read-result", "agent-b-parent-result"} {
		t.Run(missing, func(t *testing.T) {
			var kept []probeExchange
			for _, exchange := range matrixExchanges(t) {
				if exchange.Step != missing {
					kept = append(kept, exchange)
				}
			}
			proof, err := classifyProbe(kept)
			if err != nil || proof.Items[1] {
				t.Fatal("missing Agent causal guard was accepted")
			}
		})
	}
}

func TestProbeRunAggregation(t *testing.T) {
	for item := 1; item <= 12; item++ {
		t.Run(fmt.Sprintf("reject-item-%02d", item), func(t *testing.T) {
			exchanges := matrixExchanges(t)
			kept := exchanges[:0]
			for _, exchange := range exchanges {
				if exchange.Item != item {
					kept = append(kept, exchange)
				}
			}
			proof, err := classifyProbe(kept)
			if err != nil {
				t.Fatalf("classification must return a closed failed proof: %v", err)
			}
			if proof.complete() || proof.Items[item-1] {
				t.Fatal("missing mandatory observation accepted")
			}
			for other := 1; other <= 12; other++ {
				if other != item && !proof.Items[other-1] {
					t.Fatalf("item %d removal flipped unrelated item %d", item, other)
				}
			}
		})
	}
}

func TestProbeRunRejectsMalformedAndExtraObservations(t *testing.T) {
	for name, mutate := range map[string]func([]probeExchange) []probeExchange{
		"extra duplicate": func(in []probeExchange) []probeExchange {
			return append(in, in[0])
		},
		"item outside matrix": func(in []probeExchange) []probeExchange {
			in[0].Item = 13
			return in
		},
		"response over bound": func(in []probeExchange) []probeExchange {
			in[0].Response = make([]byte, (2<<20)+1)
			return in
		},
	} {
		t.Run(name, func(t *testing.T) {
			if proof, err := classifyProbe(mutate(matrixExchanges(t))); err == nil || proof.complete() {
				t.Fatal("invalid observation matrix reached a complete proof")
			}
		})
	}
}

func TestProbeRunHermeticRelayIsNotUpstreamObservation(t *testing.T) {
	exchanges := matrixExchanges(t)
	var kept []probeExchange
	for _, x := range exchanges {
		if x.Item != 5 && x.Item != 6 {
			kept = append(kept, x)
		}
	}
	proof, err := classifyProbe(kept)
	if err != nil || proof.Items[4] || proof.Items[5] || proof.UnknownObserved || proof.MultiBetaObserved || proof.SimultaneousObserved || !proof.HeaderRelayVerified || !proof.UnknownRelayVerified {
		t.Fatal("hermetic verification was conflated with upstream observations")
	}
}

func TestProbeGatewayCacheMovementRequiresObservedPositionChange(t *testing.T) {
	exchanges := matrixExchanges(t)
	var original []byte
	for _, x := range exchanges {
		if x.Item == 3 && x.Step == "ordinary" {
			original = x.Request
		}
	}
	for i := range exchanges {
		if exchanges[i].Item == 3 && exchanges[i].Step == "cache-moved" {
			exchanges[i].Request = original
		}
	}
	proof, err := classifyProbe(exchanges)
	if err != nil || proof.Items[2] {
		t.Fatal("step label fabricated observed cache-control movement")
	}
}

func TestProbeRunReducerErasesRawOwnership(t *testing.T) {
	var reducer probeReducer
	for _, exchange := range matrixExchanges(t) {
		exchange.Request = bytes.Clone(exchange.Request)
		exchange.Forwarded = bytes.Clone(exchange.Forwarded)
		exchange.Response = bytes.Clone(exchange.Response)
		exchange.Relayed = bytes.Clone(exchange.Relayed)
		if err := reducer.add(exchange); err != nil {
			t.Fatalf("bounded exchange reduction rejected: %v", err)
		}
		clear(exchange.Request)
		clear(exchange.Response)
		clear(exchange.Forwarded)
		clear(exchange.Relayed)
		for key := range exchange.Incoming {
			exchange.Incoming.Del(key)
		}
	}
	proof, err := reducer.proof()
	if err != nil || !proof.complete() {
		t.Fatal("reducer retained borrowed exchange buffers")
	}
	rendered := fmt.Sprintf("%#v", reducer)
	for _, needle := range []string{"fixture-oauth", "fixture-api", "fixture-visible", "native-fixture-signature", fixtureSentinel, fixtureSession} {
		if strings.Contains(rendered, needle) {
			t.Fatal("raw exchange retained in reducer")
		}
	}
}

func TestProbeReducerItem3RetryFlips(t *testing.T) {
	x := matrixExchanges(t)
	for i := range x {
		if x[i].Item == 3 && x[i].Step == "retry" {
			x[i].Request = []byte(`{"model":"claude-fixture","messages":[{"role":"user","content":[{"type":"text","text":"no sentinel"}]}]}`)
		}
	}
	p, err := classifyProbe(x)
	if err != nil || p.Items[2] {
		t.Fatal("retry without sentinel accepted")
	}
	x = matrixExchanges(t)
	var kept []probeExchange
	for _, e := range x {
		if !(e.Item == 3 && e.Step == "retry") {
			kept = append(kept, e)
		}
	}
	p, err = classifyProbe(kept)
	if err != nil || p.Items[2] {
		t.Fatal("missing retry accepted")
	}
}

func TestProbeReducerItem10ThinkingPrefixFlips(t *testing.T) {
	x := matrixExchanges(t)
	for i := range x {
		if x[i].Item == 10 && x[i].Step == "suspended" {
			x[i].Request = bytes.Replace(x[i].Request, []byte(`"thinking":"fixture-only"`), []byte(`"thinking":"fixture-changed"`), 1)
			x[i].Forwarded = append([]byte(nil), x[i].Request...)
		}
	}
	p, err := classifyProbe(x)
	if err != nil || p.Items[9] {
		t.Fatal("changed initial thinking accepted")
	}
	x = matrixExchanges(t)
	for i := range x {
		if x[i].Item == 10 && x[i].Step == "suspended" {
			x[i].Request = bytes.Replace(x[i].Request, []byte(`{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"}`), []byte(`{"type":"thinking","thinking":"new-first","signature":"s"},{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"}`), 1)
			x[i].Forwarded = append([]byte(nil), x[i].Request...)
		}
	}
	p, err = classifyProbe(x)
	if err != nil || p.Items[9] {
		t.Fatal("prepended thinking accepted as prefix")
	}
	x = matrixExchanges(t)
	for i := range x {
		if x[i].Item == 10 && x[i].Step == "suspended" {
			x[i].Request = bytes.Replace(x[i].Request, []byte(`{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"}`), []byte(`{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"},{"type":"thinking","thinking":"later","signature":"s"}`), 1)
			x[i].Forwarded = append([]byte(nil), x[i].Request...)
		}
	}
	p, err = classifyProbe(x)
	if err != nil || !p.Items[9] {
		t.Fatal("appended thinking rejected")
	}
}

func TestProbeToolPolicyAgentDescriptionLabel(t *testing.T) {
	prompt := "Phase0 fixture A: use only Read on /fixture/one.txt once, then reply DONE. Do not use any other tool."
	for description, want := range map[string]bool{
		"Phase0 fixture A":                            true,
		"Phase0 fixture A read":                       true,
		"Phase0 fixture A: read the fixture once":     false,
		"Phase0 fixture AB":                           false,
		"Phase0 fixture B":                            false,
		"phase0 fixture A":                            false,
		"Phase0 fixture A — read":                     false,
		"Phase0 fixture A " + strings.Repeat("x", 48): false,
	} {
		p := &probeToolPolicy{fixture: "/fixture/one.txt"}
		input, _ := json.Marshal(map[string]string{"prompt": prompt, "description": description, "subagent_type": "general-purpose"})
		if got := p.allow("Agent", input) == nil; got != want {
			t.Errorf("description %q allowed=%v want %v", description, got, want)
		}
	}
	p := &probeToolPolicy{fixture: "/fixture/one.txt"}
	input, _ := json.Marshal(map[string]string{"prompt": prompt + " ", "description": "Phase0 fixture A", "subagent_type": "general-purpose"})
	if p.allow("Agent", input) == nil {
		t.Fatal("prompt drift accepted")
	}
	for fields, want := range map[string]bool{
		`{"prompt":%q,"description":"Phase0 fixture A"}`:                                         true,
		`{"prompt":%q,"description":"Phase0 fixture A","subagent_type":"general-purpose"}`:       true,
		`{"prompt":%q,"description":"Phase0 fixture A","subagent_type":"Explore"}`:               false,
		`{"prompt":%q,"description":"Phase0 fixture A","run_in_background":true}`:                false,
		`{"prompt":%q,"description":"Phase0 fixture A","subagent_type":"general-purpose","x":1}`: false,
	} {
		p := &probeToolPolicy{fixture: "/fixture/one.txt"}
		if got := p.allow("Agent", []byte(fmt.Sprintf(fields, prompt))) == nil; got != want {
			t.Errorf("%s allowed=%v want %v", fields, got, want)
		}
	}
}

func TestProbeReducerItem10FixtureInHistoryFlips(t *testing.T) {
	m, key := fixtureMarker()
	clear(key)
	client := `{"type":"thinking","thinking":"fixture-only","signature":"native-fixture-signature"}`
	fixture := fmt.Sprintf(`{"type":"thinking","thinking":"fixture-only","signature":%q}`, m)
	hist := func(blocks string) []byte {
		return []byte(`{"model":"claude-fixture","messages":[{"role":"assistant","content":[` + blocks + `,{"type":"tool_use","id":"fixture-tool","name":"Read","input":{"file_path":"fixture.txt"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-tool","content":"fixture-visible"}]}]}`)
	}
	run := func(req, fwd []byte) bool {
		x := matrixExchanges(t)
		for i := range x {
			if x[i].Item == 10 && x[i].Step == "restart" {
				x[i].Request, x[i].Forwarded = req, fwd
			}
		}
		p, err := classifyProbe(x)
		if err != nil {
			t.Fatalf("classify err %v", err)
		}
		return p.Items[9]
	}
	req := hist(client + "," + fixture)
	cleaned, err := cleanProbeFixtureThinking(req)
	if err != nil || bytes.Contains(cleaned, []byte(m)) || !bytes.Contains(cleaned, []byte("native-fixture-signature")) {
		t.Fatal("clean wrong")
	}
	if !run(req, cleaned) {
		t.Fatal("honest cleaned forward rejected")
	}
	if run(req, req) {
		t.Fatal("uncleaned forward (fixture relayed) accepted")
	}
	if run(req, bytes.Replace(cleaned, []byte("native-fixture-signature"), []byte("native-fixture-tampered"), 1)) {
		t.Fatal("tampered client signature accepted")
	}
	if run(req, hist(`{"type":"thinking","thinking":"other","signature":"s"}`)) {
		t.Fatal("replaced client thinking accepted")
	}
	// fixture-signed block with extra field must be rejected by cleaner
	bad := hist(client + "," + fmt.Sprintf(`{"type":"thinking","thinking":"fixture-only","signature":%q,"x":1}`, m))
	if _, err := cleanProbeFixtureThinking(bad); err == nil {
		t.Fatal("malformed fixture block cleaned")
	}
}
