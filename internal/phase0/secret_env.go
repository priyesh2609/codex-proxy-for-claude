package phase0

import (
	"bytes"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// launchClaude is entered only in the short-lived same-binary launcher. This
// is the sole place the owned key becomes the required command environment
// string; successful exec replaces the entire launcher address space.
func launchClaude(args []string) error {
	if len(args) != 1 || args[0] != "claude" {
		return ErrProbeRejected
	}
	env, err := closedEnvironment(os.Environ(), os.Getenv("ANTHROPIC_BASE_URL"), os.Getenv("CODEX_PROXY_PHASE0_MODE"))
	if err != nil {
		return ErrProbeRejected
	}
	f := os.NewFile(3, "phase0-key-pipe")
	if f == nil {
		return ErrProbeRejected
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return ErrProbeRejected
	}
	key, err := io.ReadAll(io.LimitReader(f, 37))
	defer clear(key)
	if err != nil || len(key) != 36 || !bytes.HasPrefix(key, []byte("cdx_")) {
		return ErrProbeRejected
	}
	for _, c := range key[4:] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return ErrProbeRejected
		}
	}
	if f.Close() != nil {
		return ErrProbeRejected
	}
	entry := append([]byte("ANTHROPIC_CUSTOM_HEADERS=X-Codex-Proxy-Key: "), key...)
	defer clear(entry)
	env = append(env, string(entry))
	path, err := exec.LookPath("claude")
	if err != nil {
		return ErrProbeRejected
	}
	_ = syscall.Exec(path, probeClaudeArgv, env)
	return ErrProbeRejected
}

// probeClaudeArgv isolates the probe session from user-level settings (hooks,
// plugins, status line) and user MCP servers without writing any settings
// file; OAuth, keychain, and workspace trust still apply. Manual permission
// mode replaces 2.1.282's default auto mode, whose model-graded tool monitor
// would add unscripted calls; any permission prompt stays fail-closed output.
var probeClaudeArgv = []string{"claude", "--setting-sources", "project,local", "--strict-mcp-config", "--permission-mode", "manual"}

func closedEnvironment(inherited []string, baseURL, mode string) ([]string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "/anthropic" || (mode != "native" && mode != "pro") {
		return nil, ErrProbeRejected
	}
	port, err := strconv.Atoi(u.Port())
	ip := net.ParseIP(u.Hostname())
	if err != nil || port < 1 || port > 65535 || port == 10001 || ip == nil || !ip.IsLoopback() {
		return nil, ErrProbeRejected
	}
	env := []string{}
	seen := map[string]bool{}
	for _, entry := range inherited {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "HOME", "PATH", "TERM", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "USER", "LOGNAME", "SHELL":
			if seen[key] || strings.ContainsAny(value, "\x00\r\n") {
				return nil, ErrProbeRejected
			}
			seen[key] = true
			env = append(env, entry)
		}
	}
	// Claude Code 2.1.282 runs subagents in the background by default; the
	// item-2 agent chain is defined over the synchronous Agent hand-back.
	// No self-update may happen mid-capture (the installed build is pinned by
	// the version guard); this also removes the "Update available" notice.
	env = append(env, "GOTRACEBACK=none", "NO_PROXY=127.0.0.1,::1,localhost", "ANTHROPIC_BASE_URL="+baseURL, "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1", "DISABLE_AUTOUPDATER=1")
	if mode == "native" {
		// Native thinking is adaptive; maximum effort makes the item-9 turns
		// carry thinking. Codex models reject "max", so Pro keeps its default.
		env = append(env, "CLAUDE_CODE_EFFORT_LEVEL=max")
	}
	return append(env, "CODEX_PROXY_PHASE0_MODE="+mode), nil
}
