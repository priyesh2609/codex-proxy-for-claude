package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/oauth"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/translate"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"golang.org/x/sys/unix"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

type probeGateway struct {
	client  *http.Client
	keys    *clientkeys.Service
	startup string
	mode    string
	observe func(probeExchange) error
	pro     http.Handler
	tools   *probeToolPolicy
	failed  atomic.Bool
	control *probeScenarioControl
}

type probeScenarioArm struct {
	Item                      int
	Step, Method, Path, Query string
	Generation                uint64
	Auxiliary                 string
	SyntheticRetry            bool
}
type probeScenarioControl struct {
	mu                                                        sync.Mutex
	generation                                                uint64
	retryUsed                                                 bool
	retryPending                                              bool
	retryBody, retrySession                                   [32]byte
	markerSeeded, markerReturned, markerBefore, markerCleaned bool
	markerGeneration                                          uint64
	slots                                                     []*probeScenarioSlot
	waitAt                                                    int
	model                                                     string
	mainSession, childA, childB                               [32]byte
	agentID, readID                                           [32]byte
	agentAUsed, agentBUsed                                    bool
	discoveryIssued                                           bool
	backgroundForwarded                                       map[string]bool
}

type probeScenarioSlot struct {
	arm                                        probeScenarioArm
	index                                      int
	armed, accepted, exposed, finished, failed bool
	done, started                              chan struct{}
	startedClosed, startedOK                   bool
	toolCount                                  int
}

func (p *probePhase) arm(a probeScenarioArm) error {
	return p.installArms([]probeScenarioArm{a}, false)
}

func validProbeArm(a probeScenarioArm) error {
	allowed := map[int]string{1: "discovery", 2: "ordinary model retry tool compact subagent-a subagent-b agent-a-start agent-b-start subagent-a-read-result subagent-b-read-result agent-a-parent-result agent-b-parent-result", 3: "ordinary retry tool cache-moved compact", 4: "catalog detail", 5: "headers", 6: "stream", 7: "count", 8: "cancel error", 9: "ordinary tool pro-signing", 10: "tool suspended restart", 11: "marker-seed marker-return", 12: "before-restart native-after-restart"}
	if !strings.Contains(" "+allowed[a.Item]+" ", " "+a.Step+" ") || a.Item < 1 || a.Item > 12 || a.Step == "" || a.Generation == 0 || (a.Method != "GET" && a.Method != "POST") || a.Query != "" && a.Query != "limit=1000" {
		return ErrProbeRejected
	}
	if a.Path != "/v1/models" && a.Path != "/v1/messages" && a.Path != "/v1/messages/count_tokens" && !regexp.MustCompile(`^/v1/models/[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`).MatchString(a.Path) {
		return ErrProbeRejected
	}
	if a.Auxiliary != "" && a.Auxiliary != "catalog" && a.Auxiliary != "detail" && a.Auxiliary != "count" && a.Auxiliary != "error" {
		return ErrProbeRejected
	}
	if a.Auxiliary != "" {
		want := map[string]int{"catalog": 4, "detail": 4, "count": 7, "error": 8}
		if a.Item != want[a.Auxiliary] || a.Step != a.Auxiliary || a.SyntheticRetry {
			return ErrProbeRejected
		}
	}
	return nil
}
func (p *probePhase) wait(ctx context.Context) error {
	g := p.gateway()
	if ctx == nil || g == nil || g.control == nil {
		return ErrProbeRejected
	}
	c := g.control
	c.mu.Lock()
	if c.waitAt >= len(c.slots) {
		c.mu.Unlock()
		return ErrProbeRejected
	}
	slot := c.slots[c.waitAt]
	c.waitAt++
	c.mu.Unlock()
	select {
	case <-slot.done:
	case <-ctx.Done():
		return ErrProbeRejected
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot.failed || g.failed.Load() {
		return ErrProbeRejected
	}
	return nil
}

func (p *probePhase) waitStarted(ctx context.Context) error {
	if ctx == nil || p == nil || p.server == nil || p.server.options.Capability == nil || p.server.options.Capability.gateway == nil {
		return ErrProbeRejected
	}
	g := p.server.options.Capability.gateway
	c := g.control
	if c == nil {
		return ErrProbeRejected
	}
	c.mu.Lock()
	if c.waitAt >= len(c.slots) {
		c.mu.Unlock()
		return ErrProbeRejected
	}
	slot := c.slots[c.waitAt]
	started := slot.started
	c.mu.Unlock()
	if started == nil {
		return ErrProbeRejected
	}
	select {
	case <-ctx.Done():
		return ErrProbeRejected
	case <-started:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot.finished || !slot.accepted || !slot.startedOK || g.failed.Load() || slot.arm.Generation != c.generation {
		return ErrProbeRejected
	}
	return nil
}

func (g *probeGateway) markStarted(slot *probeScenarioSlot) {
	if g.control == nil || slot == nil {
		return
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot.accepted && !slot.finished && !g.failed.Load() && !slot.startedClosed {
		slot.startedOK = true
		slot.startedClosed = true
		close(slot.started)
	}
}
func (p *probePhase) restart(ctx context.Context) error {
	if p == nil || p.server == nil || p.server.options.Capability == nil {
		return ErrProbeRejected
	}
	c := p.server.options.Capability.gateway.control
	if c == nil {
		return ErrProbeRejected
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, slot := range c.slots {
		if !slot.finished {
			return ErrProbeRejected
		}
	}
	if p.server.restart(ctx) != nil {
		return ErrProbeRejected
	}
	c.generation = p.server.generation
	return nil
}

// The Claude Code client addresses every Messages call as ?beta=true. Arms are
// written query-free; the query is still relayed upstream unchanged.
func probeArmQuery(path, query string) string {
	if strings.HasPrefix(path, "/v1/messages") && query == "beta=true" {
		return ""
	}
	return query
}

func (g *probeGateway) takeArm(r *http.Request, body []byte) (*probeScenarioSlot, error) {
	if g.control == nil {
		return nil, nil
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	var selected *probeScenarioSlot
	for _, slot := range c.slots {
		a := slot.arm
		if !slot.armed || slot.accepted || slot.finished || a.Generation != c.generation || a.Method != r.Method || a.Path != strings.TrimPrefix(r.URL.Path, "/anthropic") || a.Query != probeArmQuery(a.Path, r.URL.RawQuery) {
			continue
		}
		if len(c.slots) > 1 && (a.Step == "subagent-a" || a.Step == "subagent-b") {
			if g.tools == nil {
				continue
			}
			letter := "A"
			if a.Step == "subagent-b" {
				letter = "B"
			}
			prompt := "Phase0 fixture " + letter + ": use only Read on " + g.tools.fixture + " once, then reply DONE. Do not use any other tool."
			if !probeLastUserContains(body, prompt) {
				continue
			}
		}
		if selected != nil {
			return nil, ErrProbeRejected
		}
		selected = slot
	}
	if selected == nil {
		return nil, ErrProbeRejected
	}
	if len(c.slots) > 1 && selected.arm.Item == 2 {
		sid, ok := probeConversationIdentity(r.Header)
		if !ok {
			return nil, ErrProbeRejected
		}
		switch selected.arm.Step {
		case "ordinary":
			if c.mainSession != [32]byte{} && c.mainSession != sid {
				return nil, ErrProbeRejected
			}
			c.mainSession = sid
		case "tool":
			if sid != c.mainSession || !probeLastUserToolResult(body) {
				return nil, ErrProbeRejected
			}
		case "subagent-a":
			if sid == c.mainSession || sid == c.childB || c.agentID == [32]byte{} {
				return nil, ErrProbeRejected
			}
			c.childA = sid
		case "subagent-b":
			if sid == c.mainSession || sid == c.childA || c.agentID == [32]byte{} {
				return nil, ErrProbeRejected
			}
			c.childB = sid
		case "agent-a-start", "agent-b-start":
			if c.mainSession == [32]byte{} || sid != c.mainSession {
				return nil, ErrProbeRejected
			}
		case "subagent-a-read-result", "subagent-b-read-result":
			want := c.childA
			if selected.arm.Step == "subagent-b-read-result" {
				want = c.childB
			}
			if sid != want || !probeExpectedToolResult(body, c.readID, false) {
				return nil, ErrProbeRejected
			}
		case "agent-a-parent-result", "agent-b-parent-result":
			if sid != c.mainSession || !probeExpectedToolResult(body, c.agentID, true) {
				return nil, ErrProbeRejected
			}
		}
	}
	selected.armed = false
	selected.accepted = true
	return selected, nil
}

func (g *probeGateway) failArm() {
	g.failed.Store(true)
	if g.control == nil {
		return
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, slot := range c.slots {
		slot.failed = true
		slot.armed = false
		if !slot.startedClosed {
			slot.startedClosed = true
			close(slot.started)
		}
		if !slot.finished {
			slot.finished = true
			close(slot.done)
		}
	}
	c.retryPending = false
	clear(c.retryBody[:])
	clear(c.retrySession[:])
}
func (g *probeGateway) finishArm(slot *probeScenarioSlot) {
	if g.control == nil || slot == nil {
		return
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slot.startedClosed {
		slot.startedClosed = true
		close(slot.started)
	}
	if !slot.finished {
		slot.failed = g.failed.Load()
		slot.finished = true
		close(slot.done)
	}
}
func (p *probePhase) generation() uint64 {
	if p == nil || p.server == nil {
		return 0
	}
	return p.server.generation
}

func (p *probePhase) armSequence(arms []probeScenarioArm) error { return p.installArms(arms, true) }
func (p *probePhase) gateway() *probeGateway {
	if p == nil || p.server == nil || p.server.options.Capability == nil {
		return nil
	}
	return p.server.options.Capability.gateway
}
func (p *probePhase) installArms(arms []probeScenarioArm, sequence bool) error {
	g := p.gateway()
	if g == nil || g.control == nil || len(arms) == 0 || len(arms) > 4 {
		return ErrProbeRejected
	}
	for _, a := range arms {
		if validProbeArm(a) != nil {
			return ErrProbeRejected
		}
	}
	if sequence {
		if g.mode != "native" || len(arms) < 2 {
			return ErrProbeRejected
		}
		key := ""
		for _, a := range arms {
			if a.Method != "POST" || a.Path != "/v1/messages" || a.Query != "" || a.Auxiliary != "" || a.SyntheticRetry {
				return ErrProbeRejected
			}
			key += strconv.Itoa(a.Item) + "/" + a.Step + ";"
		}
		switch key {
		case "2/ordinary;2/tool;", "2/agent-a-start;2/subagent-a;2/subagent-a-read-result;2/agent-a-parent-result;", "2/agent-b-start;2/subagent-b;2/subagent-b-read-result;2/agent-b-parent-result;", "3/ordinary;3/tool;", "9/ordinary;9/tool;", "10/tool;10/suspended;", "11/marker-seed;11/marker-return;":
		default:
			return ErrProbeRejected
		}
	} else if strings.HasPrefix(arms[0].Step, "agent-") || strings.HasPrefix(arms[0].Step, "subagent-") {
		return ErrProbeRejected
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, slot := range c.slots {
		if !slot.finished {
			return ErrProbeRejected
		}
	}
	for _, a := range arms {
		if a.Generation != c.generation || a.Generation != p.server.generation || a.SyntheticRetry && c.retryUsed || a.Item == 11 && a.Step == "marker-seed" && c.markerSeeded {
			return ErrProbeRejected
		}
	}
	if arms[0].Step == "agent-a-start" {
		if c.agentAUsed || c.agentBUsed {
			return ErrProbeRejected
		}
		c.agentAUsed = true
	}
	if arms[0].Step == "agent-b-start" {
		if !c.agentAUsed || c.agentBUsed {
			return ErrProbeRejected
		}
		c.agentBUsed = true
	}
	c.slots = nil
	c.waitAt = 0
	clear(c.agentID[:])
	clear(c.readID[:])
	for i, a := range arms {
		c.slots = append(c.slots, &probeScenarioSlot{arm: a, index: i, armed: i == 0, done: make(chan struct{}), started: make(chan struct{})})
	}
	return nil
}
func (g *probeGateway) exposeNext(slot *probeScenarioSlot) {
	if slot == nil || g.control == nil {
		return
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot.finished || slot.exposed || g.failed.Load() {
		return
	}
	slot.exposed = true
	i := slot.index + 1
	if i < len(c.slots) {
		c.slots[i].armed = true
	}
}
func (p *probePhase) discoveredModel(ctx context.Context) (string, error) {
	g := p.gateway()
	if ctx == nil || g == nil || g.control == nil {
		return "", ErrProbeRejected
	}
	c := g.control
	c.mu.Lock()
	var discovery *probeScenarioSlot
	for _, slot := range c.slots {
		if slot.arm.Item == 1 && slot.arm.Step == "discovery" {
			discovery = slot
		}
	}
	c.mu.Unlock()
	if discovery == nil {
		return "", ErrProbeRejected
	}
	select {
	case <-ctx.Done():
		return "", ErrProbeRejected
	case <-discovery.done:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.model == "" || discovery.failed || g.failed.Load() {
		return "", ErrProbeRejected
	}
	return c.model, nil
}
func (g *probeGateway) recordDiscovery(a *probeScenarioArm, body []byte, status int) error {
	if a == nil || a.Item != 1 || a.Step != "discovery" {
		return nil
	}
	var value struct{ Data []struct{ ID, Type string } }
	if status != 200 || json.Unmarshal(body, &value) != nil || len(value.Data) == 0 || len(value.Data) > 1000 {
		return ErrProbeRejected
	}
	model := ""
	for _, v := range value.Data {
		// Claude Code's 1M-context picker IDs carry a literal [1m] suffix.
		if v.Type != "model" || len(v.ID) > 256 || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*(\[1m\])?$`).MatchString(v.ID) {
			return ErrProbeRejected
		}
		// The Pro surface advertises generated gpt-claude-pro-* IDs alongside
		// any pro: aliases; Enterprise-generated IDs are never selectable here.
		if model == "" && !strings.HasSuffix(v.ID, "[1m]") && (g.mode == "native" && strings.HasPrefix(v.ID, "claude-") || g.mode == "pro" && (strings.HasPrefix(v.ID, "pro:") || strings.HasPrefix(v.ID, "gpt-claude-pro-"))) {
			model = v.ID
		}
	}
	if model == "" {
		return ErrProbeRejected
	}
	g.control.mu.Lock()
	g.control.model = model
	g.control.mu.Unlock()
	return nil
}

// probeConversationIdentity is the hashed conversation identity. Claude Code
// 2.1.282 gives subagents the parent's session id plus X-Claude-Code-Agent-Id,
// so the identity is the session alone for the main thread and the
// session/agent pair for a subagent.
func probeConversationIdentity(h http.Header) ([32]byte, bool) {
	sessions := h.Values("X-Claude-Code-Session-Id")
	if len(sessions) != 1 || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(sessions[0]) {
		return [32]byte{}, false
	}
	agents := h.Values("X-Claude-Code-Agent-Id")
	switch {
	case len(agents) == 0:
		return sha256.Sum256([]byte(sessions[0])), true
	case len(agents) == 1 && regexp.MustCompile(`^[0-9a-f]{8,64}$`).MatchString(agents[0]):
		return sha256.Sum256([]byte(sessions[0] + "\x00agent:" + agents[0])), true
	}
	return [32]byte{}, false
}

// probeFinalUser returns the final user turn. Claude Code 2.1.282 may append
// client-generated "system" messages after it (for example after compaction);
// only those are skipped.
func probeFinalUser(messages []json.RawMessage) (map[string][]byte, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		m, err := authRawFields(messages[i])
		if err != nil {
			return nil, false
		}
		if bytes.Equal(m["role"], []byte(`"system"`)) {
			continue
		}
		return m, bytes.Equal(m["role"], []byte(`"user"`))
	}
	return nil, false
}

func probeLastUserContains(body []byte, prompt string) bool {
	fields, err := authRawFields(body)
	if err != nil {
		return false
	}
	var messages []json.RawMessage
	defer func() {
		for _, b := range messages {
			clear(b)
		}
	}()
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 {
		return false
	}
	last, ok := probeFinalUser(messages)
	if !ok {
		return false
	}
	encoded, _ := json.Marshal(prompt)
	defer clear(encoded)
	if bytes.Equal(last["content"], encoded) {
		return true
	}
	var blocks []json.RawMessage
	defer func() {
		for _, b := range blocks {
			clear(b)
		}
	}()
	if json.Unmarshal(last["content"], &blocks) != nil || len(blocks) == 0 {
		return false
	}
	// Claude Code 2.1.282 prefixes the prompt with <system-reminder> context
	// blocks; exactly one block must be the prompt and every other block a
	// reminder.
	matched := 0
	for _, raw := range blocks {
		block, err := authRawFields(raw)
		if err != nil || !bytes.Equal(block["type"], []byte(`"text"`)) {
			return false
		}
		for key := range block {
			if key != "type" && key != "text" && key != "cache_control" {
				return false
			}
		}
		if bytes.Equal(block["text"], encoded) {
			matched++
			continue
		}
		if !bytes.HasPrefix(block["text"], []byte(`"<system-reminder>`)) {
			return false
		}
	}
	return matched == 1
}
func probeLastUserToolResult(body []byte) bool {
	fields, err := authRawFields(body)
	if err != nil {
		return false
	}
	var messages []json.RawMessage
	defer func() {
		for _, b := range messages {
			clear(b)
		}
	}()
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 {
		return false
	}
	last, ok := probeFinalUser(messages)
	if !ok {
		return false
	}
	found := false
	_ = walkProbeJSON(last["content"], 0, func(f map[string][]byte) { found = found || bytes.Equal(f["type"], []byte(`"tool_result"`)) })
	return found
}

// Result guards reduce the owned request to equality hashes and closed facts.
// No tool identifier or wrapper text survives this request.
func probeExpectedToolResult(body []byte, expected [32]byte, agent bool) bool {
	if expected == [32]byte{} {
		return false
	}
	fields, err := authRawFields(body)
	if err != nil {
		return false
	}
	var messages []json.RawMessage
	defer func() {
		for _, b := range messages {
			clear(b)
		}
	}()
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 {
		return false
	}
	last, ok := probeFinalUser(messages)
	if !ok {
		return false
	}
	var blocks []json.RawMessage
	defer func() {
		for _, b := range blocks {
			clear(b)
		}
	}()
	if json.Unmarshal(last["content"], &blocks) != nil || len(blocks) == 0 {
		return false
	}
	// Claude Code 2.1.282 merges consecutive same-role turns, so earlier
	// results and typed text may share the final user message. Exactly one
	// block must be the expected result; the rest may only be text or results
	// for other tool uses.
	matched := 0
	for _, raw := range blocks {
		f, err := authRawFields(raw)
		if err != nil {
			return false
		}
		switch {
		case bytes.Equal(f["type"], []byte(`"text"`)):
			continue
		case !bytes.Equal(f["type"], []byte(`"tool_result"`)):
			return false
		}
		id, err := probeJSONString(f["tool_use_id"])
		same := err == nil && len(id) <= 128 && sha256.Sum256(id) == expected
		clear(id)
		if err != nil {
			return false
		}
		if !same {
			continue
		}
		if !probeValidToolResult(f, expected, agent) {
			return false
		}
		matched++
	}
	return matched == 1
}

func probeValidToolResult(f map[string][]byte, expected [32]byte, agent bool) bool {
	for key := range f {
		switch key {
		case "type", "tool_use_id", "content", "is_error", "cache_control":
		default:
			return false
		}
	}
	if v, ok := f["is_error"]; ok && !bytes.Equal(v, []byte("false")) {
		return false
	}
	if v, ok := f["cache_control"]; ok {
		cache, e := authRawFields(v)
		if e != nil || !bytes.Equal(cache["type"], []byte(`"ephemeral"`)) {
			return false
		}
		// 2.1.282 adds the extended-cache ttl; nothing else is accepted.
		for key, value := range cache {
			if key != "type" && (key != "ttl" || !bytes.Equal(value, []byte(`"5m"`)) && !bytes.Equal(value, []byte(`"1h"`))) {
				return false
			}
		}
	}
	id, err := probeJSONString(f["tool_use_id"])
	defer clear(id)
	if err != nil || len(id) > 128 || sha256.Sum256(id) != expected {
		return false
	}
	content := f["content"]
	if len(content) > 4096 {
		return false
	}
	var owned []json.RawMessage
	defer func() {
		for _, b := range owned {
			clear(b)
		}
	}()
	if len(content) > 0 && content[0] == '[' {
		if json.Unmarshal(content, &owned) != nil || len(owned) != 1 {
			return false
		}
		text, e := authRawFields(owned[0])
		if e != nil || len(text) != 2 || !bytes.Equal(text["type"], []byte(`"text"`)) {
			return false
		}
		content = text["text"]
	}
	value, err := probeJSONString(content)
	defer clear(value)
	if err != nil || len(value) > 4096 || !utf8.Valid(value) {
		return false
	}
	for _, r := range string(value) {
		if !unicode.IsPrint(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	if regexp.MustCompile(`(?i)\b(tool(?:_use|_result)?|permission|error|denied|failed|failure)\b`).Match(value) {
		return false
	}
	if agent {
		return len(regexp.MustCompile(`\bDONE\b`).FindAllIndex(value, -1)) == 1
	}
	return bytes.Count(value, []byte("PHASE0_FIXTURE_SENTINEL_7e54")) == 1
}

func probeAgentSlot(slot *probeScenarioSlot) bool {
	return slot != nil && slot.arm.Item == 2 && (strings.HasPrefix(slot.arm.Step, "agent-") || strings.HasPrefix(slot.arm.Step, "subagent-"))
}
func (g *probeGateway) bindScenarioTool(slot *probeScenarioSlot, name string, id []byte) error {
	if !probeAgentSlot(slot) {
		if slot != nil && name == "Agent" {
			return ErrProbeRejected
		}
		return nil
	}
	if len(id) == 0 || len(id) > 128 || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).Match(id) {
		return ErrProbeRejected
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot.finished || slot.toolCount != 0 || g.failed.Load() {
		return ErrProbeRejected
	}
	switch slot.arm.Step {
	case "agent-a-start", "agent-b-start":
		if name != "Agent" {
			return ErrProbeRejected
		}
		c.agentID = sha256.Sum256(id)
	case "subagent-a", "subagent-b":
		if name != "Read" {
			return ErrProbeRejected
		}
		c.readID = sha256.Sum256(id)
	default:
		return ErrProbeRejected
	}
	slot.toolCount++
	return nil
}
func (g *probeGateway) validateScenarioResponse(slot *probeScenarioSlot, body []byte, status int) error {
	if !probeAgentSlot(slot) {
		return nil
	}
	if status != 200 {
		return ErrProbeRejected
	}
	g.control.mu.Lock()
	count := slot.toolCount
	g.control.mu.Unlock()
	wantTool := slot.arm.Step == "agent-a-start" || slot.arm.Step == "agent-b-start" || slot.arm.Step == "subagent-a" || slot.arm.Step == "subagent-b"
	if wantTool && count != 1 || !wantTool && count != 0 {
		return ErrProbeRejected
	}
	stop := false
	visible := make([]byte, 4096)
	defer clear(visible)
	visibleN := 0
	invalidText := false
	for _, line := range bytes.Split(body, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		f, err := authRawFields(line[6:])
		if err != nil {
			return ErrProbeRejected
		}
		if bytes.Equal(f["type"], []byte(`"message_delta"`)) {
			d, e := authRawFields(f["delta"])
			if e != nil {
				return ErrProbeRejected
			}
			expected := []byte(`"end_turn"`)
			if wantTool {
				expected = []byte(`"tool_use"`)
			}
			stop = bytes.Equal(d["stop_reason"], expected)
		}
		if err := walkProbeJSON(line[6:], 0, func(v map[string][]byte) {
			if bytes.Equal(v["type"], []byte(`"text"`)) || bytes.Equal(v["type"], []byte(`"text_delta"`)) {
				text, e := probeJSONString(v["text"])
				if e != nil || visibleN+len(text) > len(visible) {
					invalidText = true
				} else {
					visibleN += copy(visible[visibleN:], text)
				}
				clear(text)
			}
		}); err != nil {
			return ErrProbeRejected
		}
	}
	if !stop || invalidText || strings.HasSuffix(slot.arm.Step, "-read-result") && len(regexp.MustCompile(`\bDONE\b`).FindAllIndex(visible[:visibleN], -1)) != 1 {
		return ErrProbeRejected
	}
	return nil
}

func cleanProbeFixtureThinking(body []byte) ([]byte, error) {
	marker, key := fixtureMarker()
	defer clear(key)
	if !probeContainsMarker(body, marker) {
		return append([]byte(nil), body...), nil
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return nil, ErrProbeRejected
	}
	defer func() {
		for _, value := range root {
			clear(value)
		}
	}()
	var messages []map[string]json.RawMessage
	if json.Unmarshal(root["messages"], &messages) != nil {
		return nil, ErrProbeRejected
	}
	defer func() {
		for _, message := range messages {
			for _, value := range message {
				clear(value)
			}
		}
	}()
	want, _ := json.Marshal(marker)
	defer clear(want)
	for _, message := range messages {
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
				return nil, ErrProbeRejected
			}
			if bytes.Equal(fields["type"], []byte(`"thinking"`)) && bytes.Equal(fields["signature"], want) {
				if !bytes.Equal(fields["thinking"], []byte(`"fixture-only"`)) || len(fields) != 3 {
					return nil, ErrProbeRejected
				}
				continue
			}
			kept = append(kept, block)
		}
		clear(message["content"])
		message["content"], _ = json.Marshal(kept)
	}
	clear(root["messages"])
	root["messages"], _ = json.Marshal(messages)
	return json.Marshal(root)
}

func newProbePro(ctx context.Context, db *store.Store, manager *credentials.Manager, cfg config.Config, upstream *http.Client) (http.Handler, func(), error) {
	if manager == nil || len(cfg.Subscriptions) != 1 || cfg.Subscriptions[0].Name != "pro" || cfg.Subscriptions[0].Plan != "pro" {
		return nil, nil, ErrProbeRejected
	}
	statuses, err := manager.Statuses(ctx)
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	for _, s := range statuses {
		if s.Subscription == credentials.Pro && (!probeAcceptedPlan(s.Plan) || s.Status != credentials.StatusOK) || s.Subscription == credentials.Enterprise && s.Status != credentials.StatusPending {
			return nil, nil, ErrProbeRejected
		}
	}
	registry := health.NewRegistry()
	if registry.Set("pro", credentials.StatusOK, "pro") != nil {
		return nil, nil, ErrProbeRejected
	}
	catalog, err := codex.NewCatalog(ctx, db)
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	if upstream == nil {
		upstream = probeCodexClient()
	}
	client, err := codex.NewClient(credentials.Pro, oauth.NewNoRefresh(manager), codex.ClientOptions{HTTPClient: upstream, Catalog: catalog, Health: registry})
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	if _, err = client.RefreshCatalog(ctx); err != nil {
		return nil, nil, ErrProbeRejected
	}
	routes, err := router.New(router.Options{Config: cfg, Catalog: catalog.Models, AuthStatus: func(s credentials.Subscription) string {
		if s == credentials.Pro {
			return credentials.StatusOK
		}
		return credentials.StatusPending
	}})
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	var expiration atomic.Int64
	signatures, err := translate.NewSigStore(time.Minute, translate.SigStoreOptions{MaxEntries: 16, MaxTotalBytes: 4 << 20, Now: func() time.Time { return time.Now().Add(time.Duration(expiration.Load())) }})
	if err != nil {
		return nil, nil, ErrProbeRejected
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		clear(key)
		return nil, nil, ErrProbeRejected
	}
	destroy := func() {
		expiration.Store(int64(time.Hour))
		discard, _ := signatures.Lookup(strings.Repeat("0", 64), "pro", key, false)
		clear(discard)
		clear(key)
		upstream.CloseIdleConnections()
	}
	recorder := meter.NewRecorder(db, meter.RecorderOptions{})
	handler, err := surface.New(surface.Dependencies{Config: cfg, Catalog: catalog.Models, Router: routes, Clients: map[credentials.Subscription]surface.StreamResponses{credentials.Pro: func(ctx context.Context, r codex.ResponsesRequest) (surface.FrameStream, error) {
		return client.StreamResponses(ctx, r)
	}}, Limiter: meter.NewLimiter(meter.LimiterOptions{}), Limits: limits, Recorder: recorder, SigStore: signatures, SignatureKey: key})
	if err != nil {
		destroy()
		return nil, nil, ErrProbeRejected
	}
	return httpserver.NewHandlerWithOptions(registry, 1<<20, httpserver.HandlerOptions{Keys: clientkeys.New(db), Anthropic: handler, Recorder: recorder}), destroy, nil
}

func (g *probeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/health" {
		w.Header().Set("X-Codex-Proxy-Startup-ID", g.startup)
		w.WriteHeader(http.StatusOK)
		return
	}
	// The real Claude Code client issues an unauthenticated connectivity
	// preflight against {ANTHROPIC_BASE_URL}/api/hello before any scored
	// exchange, and may repeat it at any point in the session (e.g. after a
	// restart). It carries no proxy key and must never touch arm/slot state.
	if r.URL.Path == "/anthropic/api/hello" && (r.Method == "HEAD" || r.Method == "GET") {
		w.WriteHeader(http.StatusOK)
		return
	}
	if g.keys == nil || len(r.Header.Values("X-Codex-Proxy-Key")) != 1 {
		g.failArm()
		http.Error(w, "probe_unauthorized", http.StatusUnauthorized)
		return
	}
	record, err := g.keys.Lookup(r.Context(), r.Header.Get("X-Codex-Proxy-Key"))
	if err != nil || record == nil {
		g.failArm()
		http.Error(w, "probe_unauthorized", http.StatusUnauthorized)
		return
	}
	if (g.mode != "native" && g.mode != "pro") || !strings.HasPrefix(r.URL.Path, "/anthropic/v1/") || strings.Contains(r.URL.Path, "..") || r.URL.RawPath != "" || (r.Method != "GET" && r.Method != "POST") {
		g.failArm()
		http.Error(w, "probe_rejected", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	defer clear(body)
	if err != nil || len(body) > 1<<20 {
		g.failArm()
		http.Error(w, "probe_rejected", http.StatusRequestEntityTooLarge)
		return
	}
	if class := probeBackgroundClass(r, body); class != "" {
		g.serveBackground(w, r, body, class)
		return
	}
	slot, err := g.takeArm(r, body)
	if err != nil {
		g.failArm()
		http.Error(w, "probe_rejected", 400)
		return
	}
	var arm *probeScenarioArm
	if slot != nil {
		arm = &slot.arm
	}
	retryInjected := false
	verifiedRetry := false
	defer func() {
		if !retryInjected {
			g.finishArm(slot)
		}
	}()
	observe := func(x probeExchange) {
		if g.validateScenarioResponse(slot, x.Response, x.Status) != nil {
			g.failArm()
			return
		}
		if g.recordDiscovery(arm, x.Response, x.Status) != nil {
			g.failArm()
			return
		}
		if arm != nil && arm.Auxiliary != "" {
			return
		}
		if x.Source == "" {
			x.Source = "client_observed"
			if internal, _ := r.Context().Value(probeInternalDiscovery{}).(bool); internal {
				x.Source = "gateway_probe"
			}
		}
		if arm != nil {
			x.Item = arm.Item
			x.Step = arm.Step
			x.Generation = arm.Generation
		}
		if g.observe != nil {
			if g.observe(x) != nil {
				g.failArm()
				return
			}
			if verifiedRetry && arm != nil && arm.Item == 2 && arm.Step == "retry" && x.Source == "client_observed" {
				verifiedRetry = false
				x.Item = 3
				if g.observe(x) != nil {
					g.failArm()
				}
			}
		}
	}
	if arm != nil && arm.SyntheticRetry {
		c := g.control
		c.mu.Lock()
		if c.retryUsed || g.mode != "native" || arm.Step != "retry" || arm.Item != 2 || r.Method != "POST" || arm.Path != "/v1/messages" || len(r.Header.Values("X-Claude-Code-Session-Id")) != 1 {
			c.mu.Unlock()
			g.failArm()
			http.Error(w, "probe_rejected", 400)
			return
		}
		c.retryUsed = true
		c.retryPending = true
		c.retryBody = sha256.Sum256(body)
		c.retrySession = sha256.Sum256([]byte(r.Header.Get("X-Claude-Code-Session-Id")))
		next := *arm
		next.SyntheticRetry = false
		slot.arm = next
		slot.accepted = false
		slot.armed = true
		c.mu.Unlock()
		retryInjected = true
		response := []byte("{\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"phase0 fixture retry\"}}\n")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(529)
		_, _ = w.Write(response)
		if g.observe != nil && g.observe(probeExchange{Item: arm.Item, Step: "synthetic-retry", Source: "synthetic_retry_injected", Mode: g.mode, Path: arm.Path, Request: body, Incoming: r.Header, Status: 529, Response: response, Relayed: response, Generation: arm.Generation}) != nil {
			g.failArm()
		}
		return
	}
	if arm != nil && g.control != nil {
		c := g.control
		c.mu.Lock()
		if c.retryPending {
			matches := len(r.Header.Values("X-Claude-Code-Session-Id")) == 1 && c.retryBody == sha256.Sum256(body) && c.retrySession == sha256.Sum256([]byte(r.Header.Get("X-Claude-Code-Session-Id")))
			c.retryPending = false
			clear(c.retryBody[:])
			clear(c.retrySession[:])
			c.mu.Unlock()
			if !matches {
				g.failArm()
				http.Error(w, "probe_rejected", 400)
				return
			}
			verifiedRetry = true
		} else {
			c.mu.Unlock()
		}
	}
	if arm != nil && arm.Auxiliary != "" {
		if g.runAuxiliary(r, body, *arm) != nil {
			g.failArm()
			http.Error(w, "probe_rejected", 502)
			return
		}
	}
	forwarded := body
	if arm != nil && (arm.Item == 11 || arm.Item == 12) {
		if g.mode != "native" || r.Method != "POST" || arm.Path != "/v1/messages" || arm.Auxiliary != "" || arm.SyntheticRetry {
			g.failArm()
			http.Error(w, "probe_rejected", 400)
			return
		}
		if arm.Item == 11 && arm.Step == "marker-seed" {
			g.control.mu.Lock()
			if g.control.markerSeeded {
				g.control.mu.Unlock()
				g.failArm()
				http.Error(w, "probe_rejected", 400)
				return
			}
			g.control.markerSeeded = true
			g.control.markerGeneration = arm.Generation
			g.control.mu.Unlock()
			fixture, err := g.markerSeed(body)
			if err != nil {
				g.failArm()
				http.Error(w, "probe_rejected", 400)
				return
			}
			defer clear(fixture)
			w.Header().Set("Content-Type", "text/event-stream")
			g.exposeNext(slot)
			w.WriteHeader(200)
			gate := newProbeToolGate(w, g.tools)
			defer gate.Destroy()
			if _, err = gate.Write(fixture); err != nil || gate.Close() != nil {
				g.failArm()
				return
			}
			observe(probeExchange{Mode: g.mode, Path: arm.Path, Source: "synthetic_fixture", Request: body, Response: fixture, Relayed: fixture, Incoming: r.Header, Status: 200})
			return
		}
		marker, key := fixtureMarker()
		clear(key)
		valid := false
		count := 0
		want, _ := json.Marshal(marker)
		defer clear(want)
		if walkProbeJSON(body, 0, func(fields map[string][]byte) {
			if bytes.Equal(fields["signature"], want) {
				count++
				valid = bytes.Equal(fields["type"], []byte(`"thinking"`)) && bytes.Equal(fields["thinking"], []byte(`"fixture-only"`)) && len(fields) == 3
			}
		}) != nil || count != 1 || !valid {
			g.failArm()
			http.Error(w, "probe_rejected", 400)
			return
		}
		c := g.control
		c.mu.Lock()
		valid = c.markerSeeded
		switch {
		case arm.Item == 11 && arm.Step == "marker-return":
			valid = valid && !c.markerReturned && arm.Generation == c.markerGeneration
			if valid {
				c.markerReturned = true
			}
		case arm.Item == 12 && arm.Step == "before-restart":
			valid = valid && c.markerReturned && !c.markerBefore && arm.Generation == c.markerGeneration
			if valid {
				c.markerBefore = true
			}
		case arm.Item == 12 && arm.Step == "native-after-restart":
			valid = valid && c.markerBefore && !c.markerCleaned && arm.Generation > c.markerGeneration
			if valid {
				c.markerCleaned = true
			}
		default:
			valid = false
		}
		c.mu.Unlock()
		if !valid {
			g.failArm()
			http.Error(w, "probe_rejected", 400)
			return
		}
		if arm.Item == 12 && arm.Step == "native-after-restart" {
			forwarded, err = cleanProbeFixtureThinking(body)
			if err != nil {
				g.failArm()
				http.Error(w, "probe_rejected", 400)
				return
			}
			defer clear(forwarded)
		}
		if arm.Item == 11 && arm.Step == "marker-return" {
			// The real API rejects the fixture-signed thinking while its tool
			// loop is open. Item 11's evidence is the client's round-trip
			// request, so the fixture turn is closed locally, not forwarded.
			reply := probeLocalStream(body, "fixture-visible")
			defer clear(reply)
			w.Header().Set("Content-Type", "text/event-stream")
			g.exposeNext(slot)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(reply)
			observe(probeExchange{Mode: g.mode, Path: arm.Path, Query: r.URL.RawQuery, Request: body, Response: reply, Relayed: reply, Incoming: r.Header, Status: http.StatusOK})
			return
		}
	}
	if g.mode == "native" && arm != nil && g.control != nil && !(arm.Item == 12 && arm.Step == "native-after-restart") {
		// Once seeded, the fixture-signed thinking stays in the client's
		// history and the real API rejects every request carrying it, so it is
		// removed from all native forwards (after-restart already cleans).
		g.control.mu.Lock()
		seeded := g.control.markerSeeded
		g.control.mu.Unlock()
		if seeded {
			cleaned, err := cleanProbeFixtureThinking(body)
			if err != nil {
				g.failArm()
				http.Error(w, "probe_rejected", 400)
				return
			}
			defer clear(cleaned)
			forwarded = cleaned
		}
	}
	if g.mode == "pro" {
		if g.pro == nil {
			http.Error(w, "probe_rejected", 400)
			return
		}
		request := r.Clone(r.Context())
		request.Header = probeHeaders(r.Header, false)
		request.Header.Del("Authorization")
		request.Header.Del("X-Api-Key")
		// The Codex chain authenticates the unpinned route only by the local
		// key header (spec section 6.2).
		request.Header.Set("X-Codex-Proxy-Key", r.Header.Get("X-Codex-Proxy-Key"))
		request.Body = io.NopCloser(bytes.NewReader(body))
		capture := &probeResponseWriter{ResponseWriter: w, limit: 2 << 20, stream: strings.TrimPrefix(r.URL.Path, "/anthropic") == "/v1/messages", policy: g.tools}
		defer func() { clear(capture.bytes) }()
		defer func() {
			if capture.gate != nil {
				capture.gate.Destroy()
			}
		}()
		g.pro.ServeHTTP(capture, request)
		if capture.failed || capture.gate != nil && capture.gate.Close() != nil {
			g.failed.Store(true)
			return
		}
		observe(probeExchange{Mode: g.mode, Path: strings.TrimPrefix(r.URL.Path, "/anthropic"), Query: r.URL.RawQuery, Request: body, Response: capture.bytes, Relayed: capture.bytes, Incoming: r.Header, Status: capture.status, Canceled: r.Context().Err() != nil})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	target := AnthropicOrigin + strings.TrimPrefix(r.URL.Path, "/anthropic")
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	up, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(forwarded))
	if err != nil {
		http.Error(w, "probe_rejected", 400)
		return
	}
	up.Host = "api.anthropic.com"
	up.Header = probeHeaders(r.Header, false)
	client := g.client
	if client == nil {
		client = nativeProbeClient()
	}
	response, err := client.Do(up)
	if err != nil {
		if r.Context().Err() != nil && arm != nil && arm.Item == 8 && arm.Step == "cancel" {
			observe(probeExchange{Mode: g.mode, Path: strings.TrimPrefix(r.URL.Path, "/anthropic"), Request: body, Forwarded: body, Incoming: r.Header, Outgoing: up.Header, Canceled: true})
			return
		}
		g.failArm()
		http.Error(w, "probe_upstream_failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	g.markStarted(slot)
	var gate *probeToolGate
	if strings.TrimPrefix(r.URL.Path, "/anthropic") == "/v1/messages" && response.StatusCode >= 200 && response.StatusCode < 300 {
		if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
			g.failed.Store(true)
			http.Error(w, "probe_rejected", 502)
			return
		}
		gate = newProbeToolGate(w, g.tools)
		gate.onTool = func(name string, id []byte) error { return g.bindScenarioTool(slot, name, id) }
		defer gate.Destroy()
	}
	for name, values := range probeHeaders(response.Header, true) {
		w.Header()[name] = append([]string(nil), values...)
	}
	g.exposeNext(slot)
	w.WriteHeader(response.StatusCode)
	var observed []byte
	defer func() { clear(observed) }()
	observeCanceled := func() bool {
		if r.Context().Err() == nil || arm == nil || arm.Item != 8 || arm.Step != "cancel" {
			return false
		}
		// Cancellation is a closed observation, not proof that any buffered or
		// partially written frame was delivered. Do not fabricate relay equality.
		observe(probeExchange{Mode: g.mode, Path: strings.TrimPrefix(r.URL.Path, "/anthropic"), Request: body, Forwarded: body, Incoming: r.Header, Outgoing: up.Header, Status: response.StatusCode, Canceled: true})
		return true
	}
	chunk := make([]byte, 32<<10)
	defer clear(chunk)
	for {
		n, readErr := response.Body.Read(chunk)
		if n > 0 {
			if len(observed)+n > 2<<20 {
				g.failArm()
				cancel()
				return
			}
			observed = append(observed, chunk[:n]...)
			var sink io.Writer = w
			if gate != nil {
				sink = gate
			}
			if _, err = sink.Write(chunk[:n]); err != nil {
				g.failArm()
				cancel()
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				if !observeCanceled() {
					g.failArm()
				}
				return
			}
			break
		}
	}
	if gate != nil && gate.Close() != nil {
		g.failed.Store(true)
		return
	}
	observe(probeExchange{Mode: g.mode, Path: strings.TrimPrefix(r.URL.Path, "/anthropic"), Query: r.URL.RawQuery, Request: body, Forwarded: forwarded, Response: observed, Relayed: observed, Incoming: r.Header, Outgoing: up.Header, Status: response.StatusCode, Canceled: r.Context().Err() != nil})
}

func (g *probeGateway) markerSeed(body []byte) ([]byte, error) {
	if g.tools == nil || g.tools.fixture == "" {
		return nil, ErrProbeRejected
	}
	fields, err := authRawFields(body)
	if err != nil {
		return nil, err
	}
	model, err := strconv.Unquote(string(fields["model"]))
	if err != nil || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`).MatchString(model) {
		return nil, ErrProbeRejected
	}
	marker, key := fixtureMarker()
	defer clear(key)
	var out []byte
	frame := func(typ string, v map[string]any) {
		v["type"] = typ
		b, _ := json.Marshal(v)
		out = append(out, []byte("event: "+typ+"\ndata: ")...)
		out = append(out, b...)
		out = append(out, '\n', '\n')
		clear(b)
	}
	frame("message_start", map[string]any{"message": map[string]any{"id": "msg_phase0_fixture", "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0}}})
	frame("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "thinking", "thinking": ""}})
	frame("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "thinking_delta", "thinking": "fixture-only"}})
	frame("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "signature_delta", "signature": marker}})
	frame("content_block_stop", map[string]any{"index": 0})
	// Wire-canonical blocks: Claude Code 2.1.282 builds text and tool input
	// only from deltas, so a start-embedded input arrives as "unknown".
	frame("content_block_start", map[string]any{"index": 1, "content_block": map[string]string{"type": "text", "text": ""}})
	frame("content_block_delta", map[string]any{"index": 1, "delta": map[string]string{"type": "text_delta", "text": "fixture-visible"}})
	frame("content_block_stop", map[string]any{"index": 1})
	input, err := json.Marshal(map[string]string{"file_path": g.tools.fixture})
	if err != nil {
		return nil, ErrProbeRejected
	}
	frame("content_block_start", map[string]any{"index": 2, "content_block": map[string]any{"type": "tool_use", "id": "fixture-tool", "name": "Read", "input": map[string]any{}}})
	frame("content_block_delta", map[string]any{"index": 2, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(input)}})
	frame("content_block_stop", map[string]any{"index": 2})
	frame("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}})
	frame("message_stop", map[string]any{})
	return out, nil
}

func (g *probeGateway) runAuxiliary(r *http.Request, body []byte, a probeScenarioArm) error {
	if g.mode != "native" || g.observe == nil {
		return ErrProbeRejected
	}
	method, path, query := "GET", "/v1/models", "limit=1000"
	var request []byte
	defer func() { clear(request) }()
	if a.Auxiliary != "catalog" {
		fields, err := authRawFields(body)
		if err != nil {
			return ErrProbeRejected
		}
		model, err := strconv.Unquote(string(fields["model"]))
		if err != nil || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`).MatchString(model) {
			return ErrProbeRejected
		}
		query = ""
		switch a.Auxiliary {
		case "detail":
			path = "/v1/models/" + model
		case "count":
			method, path = "POST", "/v1/messages/count_tokens"
			selected := map[string]json.RawMessage{}
			for _, name := range []string{"model", "messages", "system", "tools", "thinking", "tool_choice"} {
				if value := fields[name]; len(value) > 0 {
					selected[name] = value
				}
			}
			request, err = json.Marshal(selected)
			if err != nil {
				return ErrProbeRejected
			}
		case "error":
			method, path = "POST", "/v1/messages"
			request = append([]byte(`{"model":`), fields["model"]...)
			request = append(request, []byte(`,"messages":[],"max_tokens":-1}`)...)
		default:
			return ErrProbeRejected
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	url := AnthropicOrigin + path
	if query != "" {
		url += "?" + query
	}
	up, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(request))
	if err != nil {
		return ErrProbeRejected
	}
	up.Header = probeHeaders(r.Header, false)
	up.Host = "api.anthropic.com"
	client := g.client
	if client == nil {
		client = nativeProbeClient()
		defer client.CloseIdleConnections()
	}
	response, err := client.Do(up)
	if err != nil {
		return ErrProbeRejected
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	defer clear(content)
	if err != nil || len(content) > 1<<20 {
		return ErrProbeRejected
	}
	return g.observe(probeExchange{Item: a.Item, Step: a.Step, Source: "gateway_probe", Mode: g.mode, Path: path, Query: query, Request: request, Forwarded: request, Response: content, Relayed: content, Incoming: r.Header, Outgoing: up.Header, Status: response.StatusCode, Generation: a.Generation})
}

type probeResponseWriter struct {
	http.ResponseWriter
	bytes          []byte
	limit, status  int
	stream, failed bool
	policy         *probeToolPolicy
	gate           *probeToolGate
}

func (w *probeResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *probeResponseWriter) Write(b []byte) (int, error) {
	if w.failed || len(b) > w.limit-len(w.bytes) {
		w.failed = true
		return 0, ErrProbeRejected
	}
	if w.status == 0 {
		w.WriteHeader(200)
	}
	w.bytes = append(w.bytes, b...)
	if w.stream && w.status >= 200 && w.status < 300 {
		if w.gate == nil {
			if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
				w.failed = true
				return 0, ErrProbeRejected
			}
			w.gate = newProbeToolGate(w.ResponseWriter, w.policy)
		}
		n, err := w.gate.Write(b)
		if err != nil {
			w.failed = true
		}
		return n, err
	}
	return w.ResponseWriter.Write(b)
}
func (w *probeResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// probeInternalDiscovery marks the gateway-issued item-1 request. It exists
// only as a context value, so no client request can claim it.
type probeInternalDiscovery struct{}

// probeBackgroundClass recognizes the exact client-generated background
// Messages calls that are not part of the scripted scenario: the startup quota
// probe, the /model availability check, session-title generation, and
// next-prompt suggestion. Anything else returns "" and stays fail-closed.
func probeBackgroundClass(r *http.Request, body []byte) string {
	if r.Method != "POST" || r.URL.Path != "/anthropic/v1/messages" || r.URL.RawPath != "" || (r.URL.RawQuery != "" && r.URL.RawQuery != "beta=true") {
		return ""
	}
	fields, err := authRawFields(body)
	if err != nil {
		return ""
	}
	var messages, tools []json.RawMessage
	defer func() {
		for _, m := range messages {
			clear(m)
		}
		for _, t := range tools {
			clear(t)
		}
	}()
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 {
		return ""
	}
	if len(fields["tools"]) > 0 && json.Unmarshal(fields["tools"], &tools) != nil {
		return ""
	}
	last, ok := probeFinalUser(messages)
	if !ok {
		return ""
	}
	content := bytes.TrimSpace(last["content"])
	stream := bytes.Equal(fields["stream"], []byte("true"))
	one := len(messages) == 1 && len(tools) == 0
	if !stream && one && bytes.Equal(fields["max_tokens"], []byte("1")) {
		if bytes.Equal(content, []byte(`"quota"`)) {
			return "quota"
		}
		if text, ok := probeSingleText(content); ok && bytes.Equal(text, []byte(`"Hi"`)) {
			return "model-check"
		}
		return ""
	}
	if !stream {
		return ""
	}
	if text, ok := probeSingleText(content); ok && one && bytes.HasPrefix(text, []byte(`"<session>\n`)) && bytes.Contains(text, []byte("Write the title")) {
		return "title"
	}
	if bytes.HasPrefix(content, []byte(`"[SUGGESTION MODE:`)) {
		return "suggestion"
	}
	if text, ok := probeLastText(content); ok && bytes.HasPrefix(text, []byte(`"[SUGGESTION MODE:`)) {
		return "suggestion"
	}
	return ""
}

// probeSingleText returns the raw JSON text value of a content array holding
// exactly one text block.
func probeSingleText(content []byte) ([]byte, bool) {
	var blocks []json.RawMessage
	if len(content) == 0 || content[0] != '[' || json.Unmarshal(content, &blocks) != nil || len(blocks) != 1 {
		return nil, false
	}
	block, err := authRawFields(blocks[0])
	if err != nil || !bytes.Equal(block["type"], []byte(`"text"`)) {
		return nil, false
	}
	return block["text"], true
}

func probeLastText(content []byte) ([]byte, bool) {
	var blocks []json.RawMessage
	if len(content) == 0 || content[0] != '[' || json.Unmarshal(content, &blocks) != nil || len(blocks) == 0 {
		return nil, false
	}
	block, err := authRawFields(blocks[len(blocks)-1])
	if err != nil || !bytes.Equal(block["type"], []byte(`"text"`)) {
		return nil, false
	}
	return block["text"], true
}

func (g *probeGateway) serveBackground(w http.ResponseWriter, r *http.Request, body []byte, class string) {
	switch class {
	case "title", "suggestion":
		// Answered locally: no provider spend and no scenario evidence.
		text := ""
		if class == "title" {
			text = `{"title":"Phase0 probe"}`
		}
		out := probeLocalStream(body, text)
		defer clear(out)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	case "quota":
		if g.backgroundDiscovery(r) != nil {
			g.failArm()
			http.Error(w, "probe_rejected", http.StatusBadGateway)
			return
		}
	}
	// Unscored provider spend is bounded: never after a failed scenario, and
	// at most one forwarded call per background class per phase.
	if g.failed.Load() || !g.claimBackgroundForward(class) {
		http.Error(w, "probe_background_unavailable", http.StatusServiceUnavailable)
		return
	}
	g.forwardBackground(w, r, body)
}

func (g *probeGateway) claimBackgroundForward(class string) bool {
	if g.control == nil {
		return false
	}
	c := g.control
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.backgroundForwarded[class] {
		return false
	}
	if c.backgroundForwarded == nil {
		c.backgroundForwarded = map[string]bool{}
	}
	c.backgroundForwarded[class] = true
	return true
}

// probeLocalStream is a minimal end_turn Messages stream answered by the
// gateway itself, echoing the request's validated model.
func probeLocalStream(body []byte, text string) []byte {
	model := "phase0"
	if fields, err := authRawFields(body); err == nil {
		if m, err := strconv.Unquote(string(fields["model"])); err == nil && regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`).MatchString(m) {
			model = m
		}
	}
	var out []byte
	frame := func(typ string, v map[string]any) {
		v["type"] = typ
		b, _ := json.Marshal(v)
		out = append(out, []byte("event: "+typ+"\ndata: ")...)
		out = append(out, b...)
		out = append(out, '\n', '\n')
	}
	frame("message_start", map[string]any{"message": map[string]any{"id": "msg_phase0_local", "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0}}})
	if text != "" {
		frame("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
		frame("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": text}})
		frame("content_block_stop", map[string]any{"index": 0})
	}
	frame("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 0}})
	frame("message_stop", map[string]any{})
	return out
}

// backgroundDiscovery performs item 1 once per phase, triggered by the
// client's first keyed request. It reuses that in-flight request's relayed
// headers and never retains them.
func (g *probeGateway) backgroundDiscovery(r *http.Request) error {
	if g.control == nil {
		return nil
	}
	c := g.control
	c.mu.Lock()
	pending := false
	for _, slot := range c.slots {
		if slot.arm.Item == 1 && slot.arm.Step == "discovery" && slot.armed && !slot.accepted && !slot.finished {
			pending = true
		}
	}
	if !pending || c.discoveryIssued {
		c.mu.Unlock()
		return nil
	}
	c.discoveryIssued = true
	c.mu.Unlock()
	request := r.Clone(context.WithValue(r.Context(), probeInternalDiscovery{}, true))
	u := *r.URL
	u.Path, u.RawPath, u.RawQuery = "/anthropic/v1/models", "", ""
	request.URL = &u
	request.RequestURI = ""
	request.Method = "GET"
	request.Body = http.NoBody
	request.ContentLength = 0
	request.Header = r.Header.Clone()
	request.Header.Del("Content-Type")
	request.Header.Del("Content-Length")
	recorder := &probeBufferWriter{header: make(http.Header)}
	defer func() { clear(recorder.body) }()
	g.ServeHTTP(recorder, request)
	if recorder.status != http.StatusOK || g.failed.Load() {
		return ErrProbeRejected
	}
	return nil
}

// forwardBackground relays a recognized background call upstream unscored.
func (g *probeGateway) forwardBackground(w http.ResponseWriter, r *http.Request, body []byte) {
	if g.mode == "pro" {
		if g.pro == nil {
			http.Error(w, "probe_rejected", http.StatusBadRequest)
			return
		}
		request := r.Clone(r.Context())
		request.Header = probeHeaders(r.Header, false)
		request.Header.Del("Authorization")
		request.Header.Del("X-Api-Key")
		// The Codex chain authenticates the unpinned route only by the local
		// key header (spec section 6.2).
		request.Header.Set("X-Codex-Proxy-Key", r.Header.Get("X-Codex-Proxy-Key"))
		request.Body = io.NopCloser(bytes.NewReader(body))
		g.pro.ServeHTTP(w, request)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	target := AnthropicOrigin + "/v1/messages"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	up, err := http.NewRequestWithContext(ctx, "POST", target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "probe_upstream_failed", http.StatusBadGateway)
		return
	}
	up.Host = "api.anthropic.com"
	up.Header = probeHeaders(r.Header, false)
	client := g.client
	if client == nil {
		client = nativeProbeClient()
		defer client.CloseIdleConnections()
	}
	response, err := client.Do(up)
	if err != nil {
		http.Error(w, "probe_upstream_failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	content, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	defer clear(content)
	if err != nil || len(content) > 1<<20 {
		http.Error(w, "probe_upstream_failed", http.StatusBadGateway)
		return
	}
	for name, values := range probeHeaders(response.Header, true) {
		w.Header()[name] = append([]string(nil), values...)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(content)
}

type probeBufferWriter struct {
	header http.Header
	body   []byte
	status int
}

func (w *probeBufferWriter) Header() http.Header { return w.header }
func (w *probeBufferWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *probeBufferWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if len(w.body)+len(b) > 1<<20 {
		return 0, ErrProbeRejected
	}
	w.body = append(w.body, b...)
	return len(b), nil
}

func nativeProbeClient() *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: nil, DisableCompression: true, MaxResponseHeaderBytes: 1 << 20, ResponseHeaderTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second}, Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// probeCodexClient is the bounded probe client for the Codex Responses
// origin, which speaks HTTP/2 (Phase 0 P0.1); over an HTTP/1.1-only transport
// chatgpt.com answers with HTTP/2 frames and every request fails.
func probeCodexClient() *http.Client {
	client := nativeProbeClient()
	client.Transport.(*http.Transport).ForceAttemptHTTP2 = true
	return client
}

func probeHeaders(source http.Header, response bool) http.Header {
	blocked := map[string]bool{"connection": true, "proxy-connection": true, "keep-alive": true, "transfer-encoding": true, "te": true, "trailer": true, "upgrade": true, "proxy-authorization": true, "proxy-authenticate": true, "cookie": true, "set-cookie": true, "location": true, "x-codex-proxy-key": true, "forwarded": true, "x-forwarded-for": true, "x-forwarded-host": true, "x-forwarded-proto": true}
	if !response {
		// The gateway must parse upstream bytes (tool gate, discovery,
		// auxiliary evidence); the real client offers br/zstd, so upstream
		// requests are identity-only and the client gets plain bytes.
		blocked["accept-encoding"] = true
	}
	for _, value := range source.Values("Connection") {
		for _, field := range strings.Split(value, ",") {
			blocked[strings.ToLower(strings.TrimSpace(field))] = true
		}
	}
	result := make(http.Header)
	for name, values := range source {
		if !blocked[strings.ToLower(name)] {
			result[name] = append([]string(nil), values...)
		}
	}
	return result
}

const AnthropicOrigin = "https://api.anthropic.com"

type ProbeServeOptions struct {
	Capability                                                 *ProbeCapability
	Listen, DataDir, StartupIDFile, ControllerID, Mode, Origin string
	NoRefresh                                                  bool
	Config                                                     config.Config
}

// ProbeCapability has no environment/argument representation or public issuer.
// It can be created only by the in-process Phase 0 controller before startup.
type ProbeCapability struct {
	dir                      *lcDir
	listen, mode, controller string
	used                     atomic.Bool
	gateway                  *probeGateway
}

func newProbeCapability(o ProbeServeOptions) (*ProbeCapability, error) {
	if ValidateProbeServe(o) != nil {
		return nil, ErrProbeRejected
	}
	d, err := lcOpenDir(o.DataDir)
	if err != nil {
		return nil, ErrProbeRejected
	}
	names, err := d.names()
	if err != nil || len(names) != 0 {
		d.close()
		return nil, ErrProbeRejected
	}
	return &ProbeCapability{dir: d, listen: o.Listen, mode: o.Mode, controller: o.ControllerID}, nil
}
func (c *ProbeCapability) consume(o ProbeServeOptions) error {
	if c == nil || c.dir == nil || c.dir.path != o.DataDir || c.listen != o.Listen || c.mode != o.Mode || c.controller != o.ControllerID || c.dir.check() != nil || !c.used.CompareAndSwap(false, true) {
		return ErrProbeRejected
	}
	return nil
}

func ValidateProbeServe(o ProbeServeOptions) error {
	if !o.NoRefresh || !lcStageID.MatchString(o.ControllerID) || o.Origin != AnthropicOrigin || (o.Mode != "native" && o.Mode != "pro") || o.Config.Settings.DebugCaptureBodies {
		return ErrProbeRejected
	}
	host, port, err := net.SplitHostPort(o.Listen)
	p, e := strconv.Atoi(port)
	if err != nil || e != nil || p < 1 || p > 65535 || p == 10001 || strconv.Itoa(p) != port || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return ErrProbeRejected
	}
	if filepath.Dir(o.StartupIDFile) != o.DataDir || filepath.Base(o.StartupIDFile) == "." {
		return ErrProbeRejected
	}
	d, err := lcOpenDir(o.DataDir)
	if err != nil {
		return ErrProbeRejected
	}
	defer d.close()
	var st unix.Stat_t
	if unix.Fstat(d.fd(), &st) != nil || st.Mode&07777 != 0700 || st.Uid != uint32(os.Geteuid()) {
		return ErrProbeRejected
	}
	if _, err := d.read(filepath.Base(o.StartupIDFile), 0600, 1); !os.IsNotExist(err) {
		return ErrProbeRejected
	}
	if o.Mode == "native" && len(o.Config.Subscriptions) != 0 || o.Mode == "pro" && len(o.Config.Subscriptions) != 1 {
		return ErrProbeRejected
	}
	for _, s := range o.Config.Subscriptions {
		if s.Name != "pro" || s.Plan != "pro" {
			return ErrProbeRejected
		}
	}
	for name, a := range o.Config.Aliases {
		if !strings.HasPrefix(name, "claude-pro-") || len(a.Targets) != 1 || !strings.HasPrefix(a.Targets[0].Target, "pro:") {
			return ErrProbeRejected
		}
	}
	return d.check()
}
func ServeProbe(ctx context.Context, o ProbeServeOptions) error {
	if ctx.Err() != nil || ValidateProbeServe(o) != nil || o.Capability == nil || o.Capability.gateway == nil || o.Capability.consume(o) != nil {
		return ErrProbeRejected
	}
	listener, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return ErrProbeRejected
	}
	defer listener.Close()
	id, err := PublishStartupID(o.DataDir, o.StartupIDFile)
	if err != nil {
		return ErrProbeRejected
	}
	gateway := o.Capability.gateway
	gateway.startup = id
	var handlers sync.WaitGroup
	var admission sync.Mutex
	closing := false
	tracked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admission.Lock()
		if closing {
			admission.Unlock()
			http.Error(w, "probe_stopping", 503)
			return
		}
		handlers.Add(1)
		admission.Unlock()
		defer handlers.Done()
		gateway.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: tracked, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10, ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		admission.Lock()
		closing = true
		admission.Unlock()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = server.Shutdown(shutdown)
		cancel()
		if err != nil {
			_ = server.Close()
		}
		<-done
		handlers.Wait()
		return nil
	case <-done:
		admission.Lock()
		closing = true
		admission.Unlock()
		_ = server.Close()
		handlers.Wait()
		return ErrProbeRejected
	}
}
