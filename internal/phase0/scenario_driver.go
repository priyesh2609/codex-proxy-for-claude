package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/transition"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const probeScenarioSentinel = "PHASE0_FIXTURE_SENTINEL_7e54"

func driveProbeScenario(ctx context.Context, phase *probePhase) (*ownedOutput, error) {
	if ctx == nil || phase == nil || phase.key == nil || phase.options.Timeout <= 0 || phase.options.Timeout > 30*time.Minute || phase.options.Listen == "" || phase.cwd == "" {
		return nil, ErrProbeRejected
	}
	executable := phase.executable
	if executable == nil {
		executable = os.Executable
	}
	path, err := executable()
	if err != nil {
		return nil, ErrProbeRejected
	}
	env, err := closedEnvironment(os.Environ(), "http://"+phase.options.Listen+"/anthropic", phase.mode)
	if err != nil {
		return nil, ErrProbeRejected
	}
	discovery := probeScenarioArm{Item: 1, Step: "discovery", Method: "GET", Path: "/v1/models", Generation: phase.generation()}
	if err := phase.arm(discovery); err != nil {
		return nil, err
	}
	// The child is driven only through the supervised PTY.  Credentials remain
	// in the inherited anonymous pipe owned by runOwnedProcess.
	return runOwnedProcess(ctx, processOptions{Path: path, Args: []string{"probe-secret-launch", "claude"}, Env: env, Dir: phase.cwd, PTY: true, Timeout: phase.options.Timeout, Supervisor: phase.supervisor, Drive: func(ctx context.Context, terminal io.Writer, out *ownedOutput) error {
		type action struct {
			arms   []probeScenarioArm
			input  string
			cancel bool
		}
		post := func(item int, step, input string) action {
			return action{arms: []probeScenarioArm{{Item: item, Step: step, Method: "POST", Path: "/v1/messages"}}, input: input}
		}
		chain := func(input string, items ...probeScenarioArm) action {
			for i := range items {
				items[i].Method = "POST"
				items[i].Path = "/v1/messages"
			}
			return action{arms: items, input: input}
		}
		fixture := phase.fixture
		actions := []action{
			post(2, "model", "PHASE0_ITEM2_MODEL "+probeScenarioSentinel),
			post(2, "retry", "PHASE0_ITEM2_RETRY "+probeScenarioSentinel),
			chain("Read "+fixture+" once, then reply PHASE0_ITEM2_READ_DONE.", probeScenarioArm{Item: 2, Step: "ordinary"}, probeScenarioArm{Item: 2, Step: "tool"}),
			post(2, "compact", "/compact Preserve "+probeScenarioSentinel),
			chain("Launch Agent with prompt: Phase0 fixture A: use only Read on "+fixture+" once, then reply DONE. Do not use any other tool.",
				probeScenarioArm{Item: 2, Step: "agent-a-start"}, probeScenarioArm{Item: 2, Step: "subagent-a"},
				probeScenarioArm{Item: 2, Step: "subagent-a-read-result"}, probeScenarioArm{Item: 2, Step: "agent-a-parent-result"}),
			chain("Launch Agent with prompt: Phase0 fixture B: use only Read on "+fixture+" once, then reply DONE. Do not use any other tool.",
				probeScenarioArm{Item: 2, Step: "agent-b-start"}, probeScenarioArm{Item: 2, Step: "subagent-b"},
				probeScenarioArm{Item: 2, Step: "subagent-b-read-result"}, probeScenarioArm{Item: 2, Step: "agent-b-parent-result"}),
			chain("PHASE0_ITEM3_ORDINARY "+probeScenarioSentinel+" then Read the fixture once.", probeScenarioArm{Item: 3, Step: "ordinary"}, probeScenarioArm{Item: 3, Step: "tool"}),
			post(3, "cache-moved", "PHASE0_ITEM3_CACHE_MOVED "+probeScenarioSentinel),
			post(3, "compact", "/compact Preserve post-compaction "+probeScenarioSentinel),
			post(4, "catalog", "PHASE0_ITEM4_CATALOG"),
			post(4, "detail", "PHASE0_ITEM4_DETAIL"),
			post(5, "headers", "PHASE0_ITEM5_HEADERS"),
			post(6, "stream", "PHASE0_ITEM6_STREAM"),
			post(7, "count", "PHASE0_ITEM7_COUNT"),
			{arms: []probeScenarioArm{{Item: 8, Step: "cancel", Method: "POST", Path: "/v1/messages"}}, input: "PHASE0_ITEM8_CANCEL produce a long fixture response", cancel: true},
			post(8, "error", "PHASE0_ITEM8_ERROR"),
			// 2.1.282 requests adaptive thinking; "ultrathink" asks the client for
			// maximum effort so the item-9 turns actually carry thinking.
			chain("PHASE0_ITEM9_ORDINARY_THINKING ultrathink, then Read the fixture once.", probeScenarioArm{Item: 9, Step: "ordinary"}, probeScenarioArm{Item: 9, Step: "tool"}),
			chain("PHASE0_ITEM10_TOOL_CONTINUATION with the suspended anchor and one Read.", probeScenarioArm{Item: 10, Step: "tool"}, probeScenarioArm{Item: 10, Step: "suspended"}),
			chain("PHASE0_ITEM11_MARKER_SEED with one Read.", probeScenarioArm{Item: 11, Step: "marker-seed"}, probeScenarioArm{Item: 11, Step: "marker-return"}),
			post(12, "before-restart", "PHASE0_ITEM12_BEFORE_RESTART"),
			post(10, "restart", "PHASE0_ITEM10_AFTER_RESTART"),
			post(12, "native-after-restart", "PHASE0_ITEM12_NATIVE_AFTER_RESTART"),
		}
		for i := range actions {
			for j := range actions[i].arms {
				switch actions[i].arms[j].Step {
				case "retry":
					actions[i].arms[j].SyntheticRetry = true
				case "catalog", "detail", "count", "error":
					actions[i].arms[j].Auxiliary = actions[i].arms[j].Step
				}
			}
		}
		if phase.mode == "pro" {
			// A bare token invites the Codex model to investigate it with tools;
			// the gate allows only the scripted Read/Agent calls.
			actions = []action{post(9, "pro-signing", "PHASE0_ITEM9_PRO_SIGNING: reason briefly, then reply with the single word DONE. Do not use any tools.")}
		}
		cursor := 0
		if err := phase.wait(ctx); err != nil {
			return err
		}
		model, err := phase.discoveredModel(ctx)
		if err != nil {
			return err
		}
		if err := waitProbeIdle(ctx, out, &cursor); err != nil {
			return err
		}
		if err := typeProbeLine(ctx, terminal, "/model "+model); err != nil {
			return err
		}
		for _, next := range actions {
			if err := waitProbeIdle(ctx, out, &cursor); err != nil {
				return err
			}
			if next.arms[0].Step == "restart" {
				if err := phase.restart(ctx); err != nil {
					return err
				}
			}
			for i := range next.arms {
				next.arms[i].Generation = phase.generation()
			}
			var armErr error
			if len(next.arms) == 1 {
				armErr = phase.arm(next.arms[0])
			} else {
				armErr = phase.armSequence(next.arms)
			}
			if armErr != nil {
				return armErr
			}
			if err := typeProbeLine(ctx, terminal, next.input); err != nil {
				return err
			}
			if next.cancel {
				if err := phase.waitStarted(ctx); err != nil {
					return err
				}
				if _, err := terminal.Write([]byte{0x03}); err != nil {
					return err
				}
			}
			for range next.arms {
				if err := phase.wait(ctx); err != nil {
					return err
				}
			}
		}
		if err := waitProbeIdle(ctx, out, &cursor); err != nil {
			return err
		}
		return typeProbeLine(ctx, terminal, "/exit")
	}}, phase.key)
}

// Claude Code 2.1.282 draws its idle input prompt as U+276F followed by a
// no-break space; "> " remains for the legacy prompt shape.
var probePromptMarkers = [][]byte{[]byte("\u276f\u00a0"), []byte("> ")}

// The client draws its prompt while a turn is still running and queues input
// typed then, so idleness is the prompt plus a bounded quiet terminal.
var probeQuietPeriod, probeSubmitGap = time.Second, 200 * time.Millisecond

func waitProbeIdle(ctx context.Context, out *ownedOutput, cursor *int) error {
	if err := waitProbePrompt(ctx, out, cursor); err != nil {
		return err
	}
	size, since := -1, time.Now()
	for {
		out.mu.Lock()
		if *cursor < 0 || *cursor > len(out.bytes) {
			out.mu.Unlock()
			return ErrProbeRejected
		}
		if probeForbiddenOutput(out.bytes[*cursor:]) {
			out.mu.Unlock()
			return ErrProbeRejected
		}
		if len(out.bytes) != size {
			size, since = len(out.bytes), time.Now()
		} else if time.Since(since) >= probeQuietPeriod {
			*cursor = len(out.bytes)
			out.mu.Unlock()
			return nil
		}
		out.mu.Unlock()
		select {
		case <-ctx.Done():
			return ErrProbeRejected
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Text and submit are separate writes: one burst ending in CR is treated by
// the client as a paste and the CR is absorbed into the draft. The line is
// cleared first because an interrupted prompt is restored into the input.
func typeProbeLine(ctx context.Context, terminal io.Writer, line string) error {
	for _, part := range []string{"\x15", line, "\r"} {
		if _, err := io.WriteString(terminal, part); err != nil {
			return err
		}
		if part == "\r" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ErrProbeRejected
		case <-time.After(probeSubmitGap):
		}
	}
	return nil
}

func probeForbiddenOutput(view []byte) bool {
	lower := bytes.ToLower(view)
	for _, forbidden := range [][]byte{[]byte("permission required"), []byte("allow this tool"), []byte("approve this action"), []byte("hook error"), []byte("mcp server"), []byte("update available"), []byte("trust this folder")} {
		if bytes.Contains(lower, forbidden) {
			return true
		}
	}
	return false
}

func waitProbePrompt(ctx context.Context, out *ownedOutput, cursor *int) error {
	return waitProbeOutput(ctx, out, cursor, probePromptMarkers...)
}

func waitProbeOutput(ctx context.Context, out *ownedOutput, cursor *int, wants ...[]byte) error {
	if ctx == nil || out == nil || cursor == nil || len(wants) == 0 {
		return ErrProbeRejected
	}
	for _, want := range wants {
		if len(want) == 0 {
			return ErrProbeRejected
		}
	}
	for {
		out.mu.Lock()
		if *cursor < 0 || *cursor > len(out.bytes) {
			out.mu.Unlock()
			return ErrProbeRejected
		}
		view := out.bytes[*cursor:]
		if probeForbiddenOutput(view) {
			out.mu.Unlock()
			return ErrProbeRejected
		}
		best, width := -1, 0
		for _, want := range wants {
			if at := bytes.Index(view, want); at >= 0 && (best < 0 || at < best) {
				best, width = at, len(want)
			}
		}
		if best >= 0 {
			*cursor += best + width
			out.mu.Unlock()
			return nil
		}
		out.mu.Unlock()
		select {
		case <-ctx.Done():
			return ErrProbeRejected
		case <-time.After(time.Millisecond):
		}
	}
}

type probeToolPolicy struct {
	mu      sync.Mutex
	fixture string
	agents  int
}
type probeToolGate struct {
	output               io.Writer
	policy               *probeToolPolicy
	pending, held, input []byte
	id                   []byte
	onTool               func(string, []byte) error
	active, failed       bool
	index                int
	name                 string
	total                int
}

func newProbeToolGate(w io.Writer, p *probeToolPolicy) *probeToolGate {
	return &probeToolGate{output: w, policy: p}
}
func (g *probeToolGate) Write(b []byte) (int, error) {
	if g.failed || len(b) > 2<<20-g.total {
		g.failed = true
		return 0, ErrProbeRejected
	}
	g.total += len(b)
	g.pending = append(g.pending, b...)
	for {
		end, width := bytes.Index(g.pending, []byte("\n\n")), 2
		if cr := bytes.Index(g.pending, []byte("\r\n\r\n")); cr >= 0 && (end < 0 || cr < end) {
			end, width = cr, 4
		}
		if end < 0 {
			if len(g.pending) > 1<<20 {
				g.failed = true
				return 0, ErrProbeRejected
			}
			break
		}
		frame := g.pending[:end+width]
		if len(frame) > 1<<20 || g.frame(frame) != nil {
			g.failed = true
			return 0, ErrProbeRejected
		}
		copy(g.pending, g.pending[end+width:])
		clear(g.pending[len(g.pending)-end-width:])
		g.pending = g.pending[:len(g.pending)-end-width]
	}
	return len(b), nil
}
func (g *probeToolGate) frame(frame []byte) error {
	var payload []byte
	for _, line := range bytes.Split(frame, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if bytes.HasPrefix(line, []byte("data:")) {
			if payload != nil {
				return ErrProbeRejected
			}
			payload = bytes.TrimPrefix(line[5:], []byte{' '})
		}
	}
	var fields map[string][]byte
	if len(payload) > 0 {
		var err error
		fields, err = authRawFields(payload)
		if err != nil {
			return ErrProbeRejected
		}
	}
	typ := fields["type"]
	index := func() (int, error) {
		v := fields["index"]
		if len(v) == 0 || len(v) > 5 {
			return 0, ErrProbeRejected
		}
		n, err := strconv.Atoi(string(v))
		if err != nil || n < 0 || n > 1024 {
			return 0, ErrProbeRejected
		}
		return n, nil
	}
	if bytes.Equal(typ, []byte(`"content_block_start"`)) {
		block, err := authRawFields(fields["content_block"])
		if err != nil {
			return ErrProbeRejected
		}
		if bytes.Equal(block["type"], []byte(`"tool_use"`)) {
			if g.active {
				return ErrProbeRejected
			}
			g.index, err = index()
			if err != nil {
				return err
			}
			switch {
			case bytes.Equal(block["name"], []byte(`"Read"`)):
				g.name = "Read"
			case bytes.Equal(block["name"], []byte(`"Agent"`)):
				g.name = "Agent"
			default:
				return ErrProbeRejected
			}
			g.id, err = probeJSONString(block["id"])
			if err != nil || len(g.id) == 0 || len(g.id) > 256 {
				clear(g.id)
				g.id = nil
				return ErrProbeRejected
			}
			if !bytes.Equal(bytes.TrimSpace(block["input"]), []byte("{}")) {
				g.input = append(g.input, block["input"]...)
			}
			g.active = true
		}
	}
	if !g.active {
		return g.flush(frame)
	}
	if len(frame) > 1<<20-len(g.held) {
		return ErrProbeRejected
	}
	g.held = append(g.held, frame...)
	if bytes.Equal(typ, []byte(`"content_block_delta"`)) {
		i, err := index()
		if err != nil {
			return err
		}
		if i == g.index {
			delta, err := authRawFields(fields["delta"])
			if err != nil || !bytes.Equal(delta["type"], []byte(`"input_json_delta"`)) {
				return ErrProbeRejected
			}
			part, err := probeJSONString(delta["partial_json"])
			if err != nil {
				return err
			}
			g.input = append(g.input, part...)
			clear(part)
			if len(g.input) > 64<<10 {
				return ErrProbeRejected
			}
		}
	}
	if bytes.Equal(typ, []byte(`"content_block_stop"`)) {
		i, err := index()
		if err != nil {
			return err
		}
		if i == g.index {
			if g.policy == nil || g.policy.allow(g.name, g.input) != nil {
				return ErrProbeRejected
			}
			if g.onTool != nil && g.onTool(g.name, g.id) != nil {
				return ErrProbeRejected
			}
			if err = g.flush(g.held); err != nil {
				return err
			}
			clear(g.held)
			g.held = nil
			clear(g.input)
			g.input = nil
			clear(g.id)
			g.id = nil
			g.active = false
			g.name = ""
		}
	}
	return nil
}
func (g *probeToolGate) flush(b []byte) error {
	n, err := g.output.Write(b)
	if err != nil || n != len(b) {
		return ErrProbeRejected
	}
	if f, ok := g.output.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}
func (g *probeToolGate) Close() error {
	if g.failed || g.active || len(g.pending) > 0 {
		return ErrProbeRejected
	}
	return nil
}
func (g *probeToolGate) Destroy() {
	clear(g.pending)
	clear(g.held)
	clear(g.input)
	clear(g.id)
	g.pending = nil
	g.held = nil
	g.input = nil
	g.id = nil
}

// Tool arguments have a closed ASCII fixture grammar. No untrusted argument is
// decoded into an immutable string; even rejected partial JSON is destroyable.
func probeJSONString(raw []byte) (out []byte, err error) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, ErrProbeRejected
	}
	defer func() {
		if err != nil {
			clear(out)
			out = nil
		}
	}()
	for i := 1; i < len(raw)-1; i++ {
		c := raw[i]
		if c == '\\' {
			i++
			if i >= len(raw)-1 {
				return out, ErrProbeRejected
			}
			switch raw[i] {
			case '"', '\\', '/':
				c = raw[i]
			case 'n':
				c = '\n'
			case 'r':
				c = '\r'
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			default:
				return out, ErrProbeRejected
			}
		} else if c < ' ' || c == '"' {
			return out, ErrProbeRejected
		}
		out = append(out, c)
	}
	return out, nil
}
func (p *probeToolPolicy) allow(name string, input []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	fields, err := authRawFields(input)
	if err != nil {
		return ErrProbeRejected
	}
	if name == "Read" {
		if len(fields) != 1 {
			return ErrProbeRejected
		}
		path, err := probeJSONString(fields["file_path"])
		defer clear(path)
		if err != nil || p.fixture == "" || !bytes.Equal(path, []byte(p.fixture)) {
			return ErrProbeRejected
		}
		return nil
	}
	// subagent_type may be omitted: the Agent tool defaults to general-purpose.
	want := 2
	if kind, ok := fields["subagent_type"]; ok {
		if !bytes.Equal(kind, []byte(`"general-purpose"`)) {
			return ErrProbeRejected
		}
		want = 3
	}
	if name != "Agent" || p.agents >= 2 || len(fields) != want {
		return ErrProbeRejected
	}
	letter := string(rune('A' + p.agents))
	prompt, err := probeJSONString(fields["prompt"])
	defer clear(prompt)
	description, e := probeJSONString(fields["description"])
	defer clear(description)
	// The prompt is fixed; the description is a model-chosen UI label, so it
	// is held to the fixture prefix plus a short printable-ASCII suffix.
	if err != nil || e != nil || !bytes.Equal(prompt, []byte("Phase0 fixture "+letter+": use only Read on "+p.fixture+" once, then reply DONE. Do not use any other tool.")) || !probeAgentDescription(description, letter) {
		return ErrProbeRejected
	}
	p.agents++
	return nil
}

// probeExchange is an ephemeral view over gateway-owned bounded buffers.
// It never crosses the stage boundary and cannot be marshaled as evidence.
type probeExchange struct {
	Source                                string
	Item                                  int
	Step, Mode, Path, Query               string
	Request, Forwarded, Response, Relayed []byte
	Incoming, Outgoing                    http.Header
	Status                                int
	Canceled                              bool
	Generation                            uint64
}

type probeProof struct {
	Items                                                                  [12]bool
	Build                                                                  string
	Models                                                                 []string
	NativeSigned, NativeLegacy, NativeUnsigned, NativeRedacted, ProSigned  bool
	SimultaneousObserved, MultiBetaObserved, PingObserved, UnknownObserved bool
	HeaderRelayVerified, UnknownRelayVerified                              bool
}

type probeFact struct {
	source                                                                               string
	item                                                                                 int
	step, mode, build, model                                                             string
	session, anchor, thinking, visible                                                   [32]byte
	sessionValid, sentinel, discovery, catalog, detail, headers, simultaneous, multibeta bool
	stream, ping, unknown, count, canceled, errorPreserved                               bool
	signed, unsigned, legacy, redacted, thinkingPresent, thinkingUnchanged, tools        bool
	marker, cleaned, continuity                                                          bool
	generation                                                                           uint64
	cache                                                                                [32]byte
	cachePresent                                                                         bool
	thinkingBlocks                                                                       [][32]byte
}
type probeReducer struct{ facts []probeFact }

func (r *probeReducer) add(x probeExchange) error {
	if len(r.facts) >= 128 || x.Item < 1 || x.Item > 12 || len(x.Request) > 1<<20 || len(x.Response) > 2<<20 || len(x.Forwarded) > 1<<20 || len(x.Relayed) > 2<<20 {
		return ErrProbeRejected
	}
	if x.Source != "" && x.Source != "client_observed" && x.Source != "gateway_probe" && x.Source != "synthetic_retry_injected" && x.Source != "synthetic_fixture" {
		return ErrProbeRejected
	}
	f := probeFact{item: x.Item, step: x.Step, mode: x.Mode, generation: x.Generation, source: x.Source}
	if len(f.step) > 32 || (f.mode != "native" && f.mode != "pro") {
		return ErrProbeRejected
	}
	if x.Source == "synthetic_fixture" {
		if x.Item != 11 || x.Step != "marker-seed" || x.Mode != "native" || x.Generation == 0 {
			return ErrProbeRejected
		}
		r.facts = append(r.facts, f)
		return nil
	}
	builds := 0
	for _, field := range strings.Fields(x.Incoming.Get("User-Agent")) {
		if strings.HasPrefix(field, "claude-cli/") || strings.HasPrefix(field, "claude-code/") {
			builds++
			if builds > 1 || len(field) > 128 || !regexp.MustCompile(`^claude-(cli|code)/[A-Za-z0-9._+-]+$`).MatchString(field) {
				return ErrProbeRejected
			}
			f.build = field
		}
	}
	if x.Mode == "native" && len(x.Request) > 0 {
		var root struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(x.Request, &root) != nil {
			return ErrProbeRejected
		}
		if root.Model != "" {
			if len(root.Model) > 256 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`).MatchString(root.Model) {
				return ErrProbeRejected
			}
			f.model = root.Model
		}
	}
	switch x.Item {
	case 1:
		f.discovery = x.Path == "/v1/models" && x.Incoming.Get("Authorization") != "" && x.Incoming.Get("X-Codex-Proxy-Key") != ""
	case 2:
		f.session, f.sessionValid = probeConversationIdentity(x.Incoming)
	case 3:
		anchor := probeAnchor(x.Request)
		f.anchor = sha256.Sum256(anchor)
		f.sentinel = bytes.Contains(anchor, []byte("PHASE0_FIXTURE_SENTINEL_7e54"))
		clear(anchor)
		f.cache, f.cachePresent = probeCachePositions(x.Request)
	case 4:
		if x.Step == "catalog" {
			var v struct {
				Data    []struct{ ID, Type string }
				HasMore *bool `json:"has_more"`
			}
			f.catalog = x.Status == 200 && x.Query == "limit=1000" && json.Unmarshal(x.Response, &v) == nil && v.HasMore != nil && !*v.HasMore && len(v.Data) > 0
			for _, m := range v.Data {
				f.catalog = f.catalog && m.ID != "" && m.Type == "model"
			}
		}
		if x.Step == "detail" {
			var v struct{ ID, Type string }
			f.detail = x.Status == 200 && json.Unmarshal(x.Response, &v) == nil && v.ID != "" && x.Path == "/v1/models/"+v.ID && v.Type == "model"
		}
	case 5:
		f.headers = x.Outgoing.Get("X-Codex-Proxy-Key") == ""
		f.simultaneous = len(x.Incoming.Values("Authorization")) > 0 && len(x.Incoming.Values("X-Api-Key")) > 0
		f.multibeta = len(x.Incoming.Values("Anthropic-Beta")) > 1
		for name, values := range x.Incoming {
			if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "X-Api-Key") || strings.HasPrefix(strings.ToLower(name), "anthropic-") {
				f.headers = f.headers && slices.Equal(values, x.Outgoing.Values(name))
			}
		}
	case 6:
		f.stream, f.ping, f.unknown = probeStreamFacts(x.Response, x.Relayed)
	case 7:
		var v struct {
			InputTokens *int64 `json:"input_tokens"`
		}
		f.count = x.Status == 200 && x.Path == "/v1/messages/count_tokens" && json.Unmarshal(x.Response, &v) == nil && v.InputTokens != nil && *v.InputTokens >= 0
	case 8:
		f.canceled = x.Canceled
		f.errorPreserved = x.Status >= 400 && len(x.Response) > 0 && bytes.Equal(x.Response, x.Relayed)
	case 9:
		var n int
		f.signed, f.unsigned, f.legacy, f.redacted, n = probeThinking(x.Response)
		f.thinkingPresent = n > 0
	case 10:
		// Fixture-signed thinking is a proxy artifact that native forwards
		// remove; unchanged-thinking is judged over the client's own blocks.
		request, err := cleanProbeFixtureThinking(x.Request)
		if err != nil {
			return ErrProbeRejected
		}
		defer clear(request)
		thinking, visible, tools := probeHistoryProjection(request)
		forwarded, _, _ := probeHistoryProjection(x.Forwarded)
		f.thinkingPresent = len(thinking) > 0
		f.thinking = sha256.Sum256(thinking)
		f.thinkingBlocks = probeBlockHashes(thinking)
		f.visible = sha256.Sum256(visible)
		f.tools = tools
		f.thinkingUnchanged = bytes.Equal(thinking, forwarded) && x.Status >= 200 && x.Status < 300
		clear(thinking)
		clear(visible)
		clear(forwarded)
	case 11, 12:
		marker, key := fixtureMarker()
		defer clear(key)
		f.marker = probeContainsMarker(x.Request, marker) && transition.VerifyMarker(key, marker).Valid()
		if x.Item == 12 {
			thoughts, visible, tools := probeHistoryProjection(x.Request)
			forwardedThoughts, forwardedVisible, forwardedTools := probeHistoryProjection(x.Forwarded)
			cleaned, err := cleanProbeFixtureThinking(x.Request)
			if err != nil {
				return ErrProbeRejected
			}
			expectedThoughts, expectedVisible, expectedTools := probeHistoryProjection(cleaned)
			f.cleaned = !probeContainsMarker(x.Forwarded, marker) && bytes.Equal(forwardedThoughts, expectedThoughts)
			f.continuity = tools && expectedTools && forwardedTools && len(visible) > 0 && bytes.Equal(visible, expectedVisible) && bytes.Equal(forwardedVisible, expectedVisible)
			clear(thoughts)
			clear(visible)
			clear(forwardedThoughts)
			clear(forwardedVisible)
			clear(cleaned)
			clear(expectedThoughts)
			clear(expectedVisible)
		}
	}
	r.facts = append(r.facts, f)
	return nil
}

func (r *probeReducer) proof() (probeProof, error) {
	var p probeProof
	p.HeaderRelayVerified, p.UnknownRelayVerified = verifyProbeRelayFixtures()
	groups := [12]map[string]probeFact{}
	models := map[string]bool{}
	for i := range groups {
		groups[i] = map[string]probeFact{}
	}
	for _, f := range r.facts {
		if f.build != "" {
			if p.Build != "" && p.Build != f.build {
				return p, ErrProbeRejected
			}
			p.Build = f.build
		}
		if f.model != "" {
			models[f.model] = true
		}
		key := f.step
		if f.item == 1 && f.step == "discovery" {
			key += ":" + f.mode
		}
		if _, exists := groups[f.item-1][key]; exists {
			return p, ErrProbeRejected
		}
		groups[f.item-1][key] = f
	}
	for model := range models {
		p.Models = append(p.Models, model)
	}
	slices.Sort(p.Models)
	for _, f := range groups[0] {
		p.Items[0] = p.Items[0] || f.discovery
	}
	session := groups[1]["ordinary"]
	p.Items[1] = session.sessionValid
	for _, step := range []string{"model", "retry", "tool", "compact"} {
		f := groups[1][step]
		p.Items[1] = p.Items[1] && f.sessionValid && f.session == session.session
	}
	a, b := groups[1]["subagent-a"], groups[1]["subagent-b"]
	p.Items[1] = p.Items[1] && a.sessionValid && b.sessionValid && a.session != b.session && a.session != session.session && b.session != session.session
	for _, guard := range []struct {
		step    string
		session [32]byte
	}{
		{"agent-a-start", session.session},
		{"subagent-a-read-result", a.session},
		{"agent-a-parent-result", session.session},
		{"agent-b-start", session.session},
		{"subagent-b-read-result", b.session},
		{"agent-b-parent-result", session.session},
	} {
		f := groups[1][guard.step]
		p.Items[1] = p.Items[1] && f.sessionValid && f.session == guard.session
	}
	anchor := groups[2]["ordinary"]
	p.Items[2] = anchor.sentinel
	// The retry precedes the item-2 compaction, which rewrites the first user
	// turn in Claude Code 2.1.282; its byte identity with the retried request
	// is enforced by the gateway, so it is held to the sentinel here.
	p.Items[2] = p.Items[2] && groups[2]["retry"].sentinel
	for _, step := range []string{"tool", "cache-moved"} {
		f := groups[2][step]
		p.Items[2] = p.Items[2] && f.sentinel && f.anchor == anchor.anchor
	}
	p.Items[2] = p.Items[2] && groups[2]["compact"].sentinel
	moved := groups[2]["cache-moved"]
	p.Items[2] = p.Items[2] && anchor.cachePresent && moved.cachePresent && anchor.cache != moved.cache
	p.Items[3] = groups[3]["catalog"].catalog && groups[3]["detail"].detail
	p.Items[4] = len(groups[4]) > 0
	for _, f := range groups[4] {
		p.Items[4] = p.Items[4] && f.headers
		p.SimultaneousObserved = p.SimultaneousObserved || f.simultaneous
		p.MultiBetaObserved = p.MultiBetaObserved || f.multibeta
	}
	p.Items[4] = p.Items[4] && p.HeaderRelayVerified
	p.Items[5] = len(groups[5]) > 0
	for _, f := range groups[5] {
		p.Items[5] = p.Items[5] && f.stream
		p.PingObserved = p.PingObserved || f.ping
		p.UnknownObserved = p.UnknownObserved || f.unknown
	}
	p.Items[5] = p.Items[5] && p.UnknownRelayVerified
	for _, f := range groups[6] {
		p.Items[6] = p.Items[6] || f.count
	}
	canceled, preserved := false, false
	for _, f := range groups[7] {
		canceled = canceled || f.canceled
		preserved = preserved || f.errorPreserved
	}
	p.Items[7] = canceled && preserved
	nativeSteps := map[string]bool{}
	p.NativeSigned = true
	for _, f := range groups[8] {
		if f.mode == "pro" {
			p.ProSigned = p.ProSigned || f.signed && !f.unsigned && f.thinkingPresent
		} else {
			p.NativeSigned = p.NativeSigned && f.signed && !f.unsigned && !f.legacy && f.thinkingPresent
			p.NativeUnsigned = p.NativeUnsigned || f.unsigned
			p.NativeLegacy = p.NativeLegacy || f.legacy
			p.NativeRedacted = p.NativeRedacted || f.redacted
			nativeSteps[f.step] = f.thinkingPresent
		}
	}
	p.NativeSigned = p.NativeSigned && nativeSteps["ordinary"] && nativeSteps["tool"]
	p.Items[8] = p.NativeSigned && p.ProSigned
	initial := groups[9]["tool"]
	p.Items[9] = initial.thinkingPresent && initial.tools
	for _, step := range []string{"tool", "suspended", "restart"} {
		f := groups[9][step]
		// 2.1.282 keeps every earlier thinking block (server-side context
		// management clears them), so continuity is an unchanged prefix.
		p.Items[9] = p.Items[9] && f.thinkingPresent && probeHashPrefix(initial.thinkingBlocks, f.thinkingBlocks) && f.thinkingUnchanged && f.tools
	}
	p.Items[9] = p.Items[9] && groups[9]["restart"].generation > initial.generation
	for _, f := range groups[10] {
		p.Items[10] = p.Items[10] || f.marker
	}
	before, after := groups[11]["before-restart"], groups[11]["native-after-restart"]
	p.Items[11] = before.marker && after.marker && after.cleaned && after.continuity && after.generation > before.generation
	return p, nil
}

func probeAgentDescription(description []byte, letter string) bool {
	label := []byte("Phase0 fixture " + letter)
	if len(description) > 64 || !bytes.HasPrefix(description, label) {
		return false
	}
	rest := description[len(label):]
	if len(rest) > 0 && rest[0] != ' ' {
		return false
	}
	for _, c := range rest {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return true
}

// probeBlockHashes reduces a JSON array to per-element hashes.
func probeBlockHashes(array []byte) [][32]byte {
	var blocks []json.RawMessage
	if len(array) == 0 || json.Unmarshal(array, &blocks) != nil {
		return nil
	}
	hashes := make([][32]byte, 0, len(blocks))
	for _, b := range blocks {
		hashes = append(hashes, sha256.Sum256(b))
		clear(b)
	}
	return hashes
}

func probeHashPrefix(prefix, full [][32]byte) bool {
	if len(prefix) == 0 || len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

func probeCachePositions(body []byte) (sum [32]byte, present bool) {
	root, err := authRawFields(body)
	if err != nil {
		return sum, false
	}
	var messages []json.RawMessage
	if json.Unmarshal(root["messages"], &messages) != nil {
		return sum, false
	}
	defer func() {
		for _, m := range messages {
			clear(m)
		}
	}()
	var positions []byte
	defer func() { clear(positions) }()
	for i, message := range messages {
		fields, err := authRawFields(message)
		if err != nil {
			return sum, false
		}
		var blocks []json.RawMessage
		if json.Unmarshal(fields["content"], &blocks) != nil {
			continue
		}
		for j, block := range blocks {
			f, e := authRawFields(block)
			if e == nil && len(f["cache_control"]) > 0 && !bytes.Equal(f["cache_control"], []byte("null")) {
				positions = strconv.AppendInt(positions, int64(i), 10)
				positions = append(positions, ':')
				positions = strconv.AppendInt(positions, int64(j), 10)
				positions = append(positions, ';')
				present = true
			}
			clear(block)
		}
	}
	return sha256.Sum256(positions), present
}

func verifyProbeRelayFixtures() (headers, events bool) {
	in := http.Header{"Authorization": {"Bearer fixture-only"}, "X-Api-Key": {"fixture-only"}, "Anthropic-Beta": {"fixture-one", "fixture-two"}, "X-Codex-Proxy-Key": {"fixture-local-only"}}
	out := probeHeaders(in, false)
	headers = out.Get("X-Codex-Proxy-Key") == ""
	for _, key := range []string{"Authorization", "X-Api-Key", "Anthropic-Beta"} {
		headers = headers && slices.Equal(in.Values(key), out.Values(key))
	}
	fixture := []byte("event: future_fixture\r\ndata: {\"type\":\"future_fixture\"}\r\n\r\nevent: ping\ndata: {\"type\":\"ping\"}\n\n")
	defer clear(fixture)
	var result bytes.Buffer
	defer func() { clear(result.Bytes()) }()
	gate := newProbeToolGate(&result, nil)
	defer gate.Destroy()
	_, err := gate.Write(fixture)
	events = err == nil && gate.Close() == nil && bytes.Equal(result.Bytes(), fixture)
	return headers, events
}

func classifyProbe(exchanges []probeExchange) (probeProof, error) {
	var reducer probeReducer
	for _, x := range exchanges {
		if err := reducer.add(x); err != nil {
			return probeProof{}, err
		}
	}
	return reducer.proof()
}

func probeStreamFacts(upstream, relayed []byte) (valid, ping, unknown bool) {
	start, delta, stop, usage := false, false, false, false
	order := true
	for _, line := range bytes.Split(upstream, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("event: ")) {
			switch string(bytes.TrimSpace(line[7:])) {
			case "message_start":
				order = order && !start && !delta && !stop
				start = true
			case "message_delta":
				order = order && start && !stop
				delta = true
			case "message_stop":
				order = order && start && delta
				stop = true
			case "ping":
				ping = true
			case "content_block_start", "content_block_delta", "content_block_stop":
				order = order && start && !stop
			default:
				unknown = true
			}
		}
		if bytes.HasPrefix(line, []byte("data: ")) && bytes.Contains(line, []byte(`"usage"`)) {
			if json.Valid(line[6:]) {
				usage = true
			}
		}
	}
	return order && start && delta && stop && usage && bytes.Equal(upstream, relayed), ping, unknown
}

func probeHistoryProjection(b []byte) (thinking, visible []byte, tools bool) {
	var root struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(b, &root) != nil {
		return
	}
	defer func() {
		for _, message := range root.Messages {
			for _, value := range message {
				clear(value)
			}
		}
	}()
	var thoughts []json.RawMessage
	use, result := false, false
	for _, message := range root.Messages {
		var blocks []json.RawMessage
		if json.Unmarshal(message["content"], &blocks) != nil {
			continue
		}
		defer func(values []json.RawMessage) {
			for _, value := range values {
				clear(value)
			}
		}(blocks)
		kept := make([]json.RawMessage, 0, len(blocks))
		for _, block := range blocks {
			fields, err := authRawFields(block)
			if err != nil {
				return nil, nil, false
			}
			if bytes.Equal(fields["type"], []byte(`"thinking"`)) {
				thoughts = append(thoughts, block)
				continue
			}
			use = use || bytes.Equal(fields["type"], []byte(`"tool_use"`))
			result = result || bytes.Equal(fields["type"], []byte(`"tool_result"`))
			kept = append(kept, block)
		}
		clear(message["content"])
		message["content"], _ = json.Marshal(kept)
	}
	if len(thoughts) > 0 {
		thinking, _ = json.Marshal(thoughts)
	}
	visible, _ = json.Marshal(root.Messages)
	return thinking, visible, use && result
}

func probeContainsMarker(b []byte, marker string) bool {
	want, _ := json.Marshal(marker)
	defer clear(want)
	found := false
	err := walkProbeJSON(b, 0, func(fields map[string][]byte) {
		found = found || bytes.Equal(fields["type"], []byte(`"thinking"`)) && bytes.Equal(fields["signature"], want)
	})
	return err == nil && found
}

func (p probeProof) complete() bool {
	if p.Build == "" || len(p.Models) == 0 || !p.NativeSigned || p.NativeLegacy || p.NativeUnsigned || !p.ProSigned {
		return false
	}
	for _, ok := range p.Items {
		if !ok {
			return false
		}
	}
	return p.HeaderRelayVerified && p.UnknownRelayVerified
}

func probeAnchor(b []byte) []byte {
	var root struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(b, &root) != nil {
		return nil
	}
	defer func() {
		for _, message := range root.Messages {
			for _, value := range message {
				clear(value)
			}
		}
	}()
	for _, message := range root.Messages {
		if !bytes.Equal(message["role"], []byte(`"user"`)) {
			continue
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(message["content"], &blocks) == nil {
			defer func() {
				for _, block := range blocks {
					for _, value := range block {
						clear(value)
					}
				}
			}()
			for _, block := range blocks {
				clear(block["cache_control"])
				delete(block, "cache_control")
			}
			clear(message["content"])
			message["content"], _ = json.Marshal(blocks)
		}
		out, _ := json.Marshal(message)
		return out
	}
	return nil
}

func probeThinking(b []byte) (signed, unsigned, legacy, redacted bool, count int) {
	signed = true
	type signatureState struct {
		n           int
		hex, closed bool
	}
	fragment := func(raw []byte, s *signatureState) {
		if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' || bytes.ContainsRune(raw, '\\') {
			s.hex = false
			return
		}
		for _, c := range raw[1 : len(raw)-1] {
			s.n++
			s.hex = s.hex && (c >= '0' && c <= '9' || c >= 'a' && c <= 'f')
		}
	}
	finish := func(s signatureState) {
		count++
		signed = signed && s.n > 0 && s.closed
		unsigned = unsigned || s.n == 0 || !s.closed
		legacy = legacy || s.n == 64 && s.hex
	}
	if json.Valid(b) {
		_ = walkProbeJSON(b, 0, func(fields map[string][]byte) {
			if bytes.Equal(fields["type"], []byte(`"redacted_thinking"`)) {
				redacted = true
			}
			if bytes.Equal(fields["type"], []byte(`"thinking"`)) {
				s := signatureState{hex: true, closed: true}
				fragment(fields["signature"], &s)
				finish(s)
			}
		})
		return
	}
	states := map[int]signatureState{}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		fields, err := authRawFields(line[6:])
		if err != nil {
			continue
		}
		index, err := strconv.Atoi(string(fields["index"]))
		if err != nil || index < 0 || index > 4096 {
			continue
		}
		switch {
		case bytes.Equal(fields["type"], []byte(`"content_block_start"`)):
			block, err := authRawFields(fields["content_block"])
			if err != nil {
				continue
			}
			if bytes.Equal(block["type"], []byte(`"redacted_thinking"`)) {
				redacted = true
			}
			if bytes.Equal(block["type"], []byte(`"thinking"`)) {
				s := signatureState{hex: true}
				fragment(block["signature"], &s)
				states[index] = s
			}
		case bytes.Equal(fields["type"], []byte(`"content_block_delta"`)):
			s, ok := states[index]
			if !ok {
				continue
			}
			delta, err := authRawFields(fields["delta"])
			if err == nil && bytes.Equal(delta["type"], []byte(`"signature_delta"`)) {
				fragment(delta["signature"], &s)
				states[index] = s
			}
		case bytes.Equal(fields["type"], []byte(`"content_block_stop"`)):
			if s, ok := states[index]; ok {
				s.closed = true
				finish(s)
				delete(states, index)
			}
		}
	}
	for _, s := range states {
		finish(s)
	}
	return
}

// Object values are borrowed. Arrays use temporary owned RawMessages which are
// wiped before returning; no prompt/signature is decoded into a Go string.
func walkProbeJSON(b []byte, depth int, visit func(map[string][]byte)) error {
	if depth > 64 || !json.Valid(b) {
		return ErrProbeRejected
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return ErrProbeRejected
	}
	if b[0] == '{' {
		fields, err := authRawFields(b)
		if err != nil {
			return err
		}
		visit(fields)
		for _, v := range fields {
			if err = walkProbeJSON(v, depth+1, visit); err != nil {
				return err
			}
		}
	} else if b[0] == '[' {
		var values []json.RawMessage
		if json.Unmarshal(b, &values) != nil {
			return ErrProbeRejected
		}
		defer func() {
			for _, v := range values {
				clear(v)
			}
		}()
		for _, v := range values {
			if err := walkProbeJSON(v, depth+1, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func fixtureMarker() (string, []byte) {
	key := make([]byte, 40)
	for i := range key {
		key[i] = byte(i)
	}
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i + 16)
	}
	marker, err := transition.MintMarker(key, transition.MarkerRoutePro, bytes.NewReader(nonce))
	clear(nonce)
	if err != nil {
		clear(key)
		return "", nil
	}
	return marker.String(), key
}
