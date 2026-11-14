package acceptance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/phase0"
	"codex-proxy-for-claude/internal/security"
	"codex-proxy-for-claude/internal/store"
)

// The isolated gateway acceptance controller. runGatewayAcceptance is the one
// function the liveacceptance-tagged TestGatewayLiveAcceptance calls; every
// provider-, process-, and credential-touching step is an injected dependency
// so the identical control flow is proven hermetically with fakes. Its hard
// guards, in order: exact arming, a command-scoped environment, a fresh
// one-shot evidence stage, a read-only Pro auth source whose access token is
// valid for at least 20 minutes, the installed Claude Code surface, two fresh
// 0700 directories, a Pro-only configuration with no aliases, and a loopback
// listener that is never port 10001. It never reads any other auth path and
// never selects a bare or non-Pro Codex route: the only Codex alias it types
// comes from the generated Pro namespace.

// GatewayFailure is the closed, value-free failure classification.
type GatewayFailure string

const (
	GatewayArmingRejected   GatewayFailure = "arming_rejected"
	GatewayEnvironment      GatewayFailure = "environment_rejected"
	GatewayAttemptConsumed  GatewayFailure = "attempt_consumed"
	GatewayAuthSource       GatewayFailure = "auth_source_rejected"
	GatewayTokenLifetime    GatewayFailure = "token_lifetime_rejected"
	GatewayClaudeRejected   GatewayFailure = "claude_rejected"
	GatewayDirectories      GatewayFailure = "directory_rejected"
	GatewayConfig           GatewayFailure = "config_rejected"
	GatewayPort             GatewayFailure = "port_rejected"
	GatewayImport           GatewayFailure = "import_failed"
	GatewayKey              GatewayFailure = "ephemeral_key_failed"
	GatewayStart            GatewayFailure = "gateway_start_failed"
	GatewayHandshake        GatewayFailure = "startup_handshake_failed"
	GatewayDiscovery        GatewayFailure = "discovery_failed"
	GatewayNonPro           GatewayFailure = "non_pro_codex_detected"
	GatewayScenario         GatewayFailure = "scenario_failed"
	GatewayChildCleanup     GatewayFailure = "child_cleanup_failed"
	GatewayEvidence         GatewayFailure = "evidence_incomplete"
	GatewaySecretDetected   GatewayFailure = "secret_detected"
	GatewaySourceChanged    GatewayFailure = "auth_source_changed"
	GatewayCleanup          GatewayFailure = "cleanup_failed"
	GatewayPublish          GatewayFailure = "evidence_publish_failed"
	GatewayCanceled         GatewayFailure = "canceled"
	GatewayInternal         GatewayFailure = "internal_failure"
	GatewayRefreshAttempted GatewayFailure = "refresh_attempted"
	GatewayCrashCanaryFixed GatewayFailure = "crash_canary"
	// The operator's global Claude settings are only ever read (digested);
	// any difference after the run fails it with this fixed code.
	GatewayClaudeSettingsChanged    GatewayFailure = "global_claude_settings_changed"
	GatewayClaudeSettingsUnreadable GatewayFailure = "global_claude_settings_unreadable"
)

var gatewayFailureSet = map[GatewayFailure]bool{
	GatewayArmingRejected: true, GatewayEnvironment: true, GatewayAttemptConsumed: true, GatewayAuthSource: true,
	GatewayTokenLifetime: true, GatewayClaudeRejected: true, GatewayDirectories: true, GatewayConfig: true,
	GatewayPort: true, GatewayImport: true, GatewayKey: true, GatewayStart: true, GatewayHandshake: true,
	GatewayDiscovery: true, GatewayNonPro: true, GatewayScenario: true, GatewayChildCleanup: true,
	GatewayEvidence: true, GatewaySecretDetected: true, GatewaySourceChanged: true, GatewayCleanup: true,
	GatewayPublish: true, GatewayCanceled: true, GatewayInternal: true, GatewayRefreshAttempted: true, GatewayCrashCanaryFixed: true,
	GatewayClaudeSettingsChanged: true, GatewayClaudeSettingsUnreadable: true,
}

func validGatewayFailure(code GatewayFailure) bool { return gatewayFailureSet[code] }

type GatewayError struct{ code GatewayFailure }

func (e *GatewayError) Error() string {
	if e == nil {
		return "gateway_acceptance_failure " + string(GatewayInternal)
	}
	return "gateway_acceptance_failure " + string(e.code)
}

func (e *GatewayError) Code() GatewayFailure {
	if e == nil {
		return GatewayInternal
	}
	return e.code
}

func gatewayFail(code GatewayFailure) error { return &GatewayError{code: code} }

// GatewayFailureCode maps any error to exactly one closed code.
func GatewayFailureCode(err error) GatewayFailure {
	var typed *GatewayError
	if errors.As(err, &typed) && validGatewayFailure(typed.code) {
		return typed.code
	}
	return GatewayInternal
}

// Non-secret, command-scoped arming inputs. These are the only environment
// variables any live entry point reads, besides the fixed launcher role.
const (
	GatewayArmingEnv        = "CODEX_PROXY_GATEWAY_ACCEPTANCE"
	GatewayProAuthFileEnv   = "CODEX_PROXY_PRO_AUTH_FILE"
	GatewayEvidenceStageEnv = "CODEX_PROXY_LIVE_EVIDENCE_STAGE"
	GatewayRoleEnv          = "CODEX_PROXY_GATEWAY_ACCEPTANCE_ROLE"
	GatewayLaunchRole       = "launch-claude"
	gatewayArmingValue      = "1"

	gatewayIsolatedPort   = 11001
	gatewayProAliasPrefix = "gpt-claude-pro-"
	gatewayFixtureName    = "acceptance-fixture.txt"
	gatewayLocalKeyHeader = httpserver.LocalKeyHeader
	// gatewayMinTokenLifetime exceeds the 40-minute run context plus
	// teardown, so the copied access token cannot expire mid-run (refresh is
	// fail-closed). phase0.ValidateTokenLifetime itself requires 20 minutes
	// beyond the instant it is given, so it is asked about now+25m.
	gatewayMinTokenLifetime = 45 * time.Minute
	phase0TokenLifetime     = 20 * time.Minute
)

// gatewayForbiddenEnvironment names inherited variables that would weaken
// authentication, redirect state, or change the composed runtime. Any one of
// them present makes the run fail before an auth byte is read.
var gatewayForbiddenEnvironment = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_CUSTOM_HEADERS",
	"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_CUSTOM_MODEL_OPTION", "ANTHROPIC_MODEL",
	"SIGNATURE_KEY", "SENTRY_DSN", "SENTRY_ENVIRONMENT", "SENTRY_RELEASE", "MAX_REQUEST_BODY", "DEBUG_CAPTURE_BODIES",
	"DATA_DIR", "CONFIG_PATH", "PORT", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy",
	"CODEX_PROXY_ACCEPTANCE_SCENARIO", "CODEX_PROXY_ACCEPTANCE_BASE_URL", "CODEX_PROXY_ACCEPTANCE_ARM_FILE", "CODEX_PROXY_PRO_DIAGNOSTIC",
	"CODEX_PROXY_PHASE0_MODE", "CODEX_PROXY_PHASE0_CONTROLLER",
	// CLAUDE_CONFIG_DIR moves Claude Code's settings away from the files the
	// global-settings guard watches.
	"CLAUDE_CONFIG_DIR",
}

type gatewayOptions struct {
	Arming        string
	ProAuthFile   string
	EvidenceStage string
	Environ       []string
}

type gatewayLaunch struct {
	DataDir    string
	ConfigPath string
	Listener   net.Listener
	Output     io.Writer
}

// gatewayRun is a started gateway. Stop cancels it, waits for its complete
// shutdown, and reports whether it exited cleanly.
type gatewayRun interface {
	Stop() error
}

type claudeLaunch struct {
	BaseURL   string
	Workspace string
	Key       []byte
	Environ   []string
}

// claudeTerminal is the bounded interactive surface the scenario drives.
type claudeTerminal interface {
	WaitIdle(context.Context) error
	WaitFor(context.Context, []byte) error
	TypeLine(context.Context, string) error
	AllowApproval(string)
	Approvals() int
	Close() error
	ScanOutput(context.Context, security.Scanner) error
	Destroy()
}

type gatewayDeps struct {
	now           func() time.Time
	evidence      liveEvidenceEnv
	listen        func() (net.Listener, error)
	inspectClaude func(ctx context.Context, environ []string) (string, error) // returns the validated X.Y.Z build
	importPro     func(ctx context.Context, dataDir, authFile string) error
	startGateway  func(ctx context.Context, launch gatewayLaunch) (gatewayRun, error)
	launchClaude  func(ctx context.Context, launch claudeLaunch) (claudeTerminal, error)
	build         func() (LiveEvidenceBuild, error)
	limits        Limits
	// extraNeedles are planted canaries (tests only); trace records the
	// cleanup/scan order for canary tests. Both are nil in live use.
	extraNeedles [][]byte
	trace        func(string)
}

func (d gatewayDeps) usable() bool {
	return d.now != nil && d.listen != nil && d.inspectClaude != nil && d.importPro != nil && d.startGateway != nil &&
		d.launchClaude != nil && d.build != nil && validLimits(d.limits) && d.evidence.stageRoot != ""
}

func (d gatewayDeps) mark(event string) {
	if d.trace != nil {
		d.trace(event)
	}
}

// checkGatewayEnvironment enforces the command-scoped environment.
func checkGatewayEnvironment(environ []string) error {
	seen := map[string]bool{}
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || seen[key] {
			return gatewayFail(GatewayEnvironment)
		}
		seen[key] = true
		for _, forbidden := range gatewayForbiddenEnvironment {
			if key == forbidden {
				return gatewayFail(GatewayEnvironment)
			}
		}
		if strings.Contains(strings.ToUpper(key), "ENTERPRISE") {
			return gatewayFail(GatewayEnvironment)
		}
	}
	return nil
}

// Auth source ------------------------------------------------------------------

// proAuthSource holds only what the controller needs from the read-only Pro
// auth file: its identity for the immutability check and the credential
// needles for the secret scans. The document itself is zeroed immediately.
type proAuthSource struct {
	path    string
	stat    syscall.Stat_t
	digest  [32]byte
	needles [][]byte
}

func (s *proAuthSource) destroy() {
	if s == nil {
		return
	}
	for _, needle := range s.needles {
		clear(needle)
	}
	s.needles = nil
	clear(s.digest[:])
}

func openProAuthSource(path string, now time.Time) (*proAuthSource, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return nil, gatewayFail(GatewayAuthSource)
	}
	document, st, err := readPrivateFile(path, 0, phase0.MaxAuthBytes)
	if err != nil || st.Mode&0o077 != 0 || st.Size == 0 {
		clear(document)
		return nil, gatewayFail(GatewayAuthSource)
	}
	defer clear(document)
	// The Phase 0 exp-claim parser (local parse only, no network, refresh,
	// persistence, or logging; temporary payload bytes are zeroed), shifted
	// so the token must stay valid for at least gatewayMinTokenLifetime.
	if phase0.ValidateTokenLifetime(document, now.Add(gatewayMinTokenLifetime-phase0TokenLifetime)) != nil {
		return nil, gatewayFail(GatewayTokenLifetime)
	}
	needles, err := authNeedles(document)
	if err != nil || len(needles) == 0 {
		return nil, gatewayFail(GatewayAuthSource)
	}
	return &proAuthSource{path: path, stat: st, digest: sha256.Sum256(document), needles: needles}, nil
}

// authNeedles copies every non-empty credential string span (tokens and the
// top-level API key) into owned buffers without creating Go strings.
func authNeedles(document []byte) ([][]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(document, &root); err != nil {
		return nil, err
	}
	defer func() {
		for _, value := range root {
			clear(value)
		}
	}()
	var needles [][]byte
	take := func(raw json.RawMessage) error {
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			return nil
		}
		if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' || bytes.ContainsRune(raw, '\\') {
			return errors.New("credential value")
		}
		if len(raw) > 2 {
			needles = append(needles, append([]byte(nil), raw[1:len(raw)-1]...))
		}
		return nil
	}
	if key, ok := root["OPENAI_API_KEY"]; ok {
		if err := take(key); err != nil {
			return nil, err
		}
	}
	var tokens map[string]json.RawMessage
	if err := json.Unmarshal(root["tokens"], &tokens); err != nil {
		return nil, err
	}
	defer func() {
		for _, value := range tokens {
			clear(value)
		}
	}()
	for _, name := range []string{"access_token", "refresh_token", "id_token", "account_id"} {
		if err := take(tokens[name]); err != nil {
			return nil, err
		}
	}
	return needles, nil
}

// unchanged proves the source file is byte-for-byte and inode-for-inode the
// file that was preflighted: the import is read-only.
func (s *proAuthSource) unchanged() bool {
	document, st, err := readPrivateFile(s.path, 0, phase0.MaxAuthBytes)
	defer clear(document)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(document)
	return st.Ino == s.stat.Ino && st.Dev == s.stat.Dev && st.Size == s.stat.Size && st.Mode == s.stat.Mode && digest == s.digest
}

// Global Claude settings guard ------------------------------------------------

type claudeSettingsFile struct {
	exists, link bool
	size         int64
	mode         os.FileMode
	digest       [32]byte
}

// claudeSettingsSnapshot is the preimage of the two global settings files.
// For regular files it keeps the exact bytes and mode so a run that makes
// Claude Code persist a /model choice can be undone (spec amendment S115).
type claudeSettingsSnapshot struct {
	files  [2]claudeSettingsFile
	paths  [2]string
	bodies [2][]byte
}

// snapshotClaudeSettings reads $HOME/.claude/settings.json and
// settings.local.json without following links and without ever opening them
// for writing. It keeps existence, kind, size, mode, SHA-256, and the bytes
// of each regular file; call zero when done.
func snapshotClaudeSettings(environ []string) (claudeSettingsSnapshot, error) {
	var snapshot claudeSettingsSnapshot
	home := ""
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = value
		}
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
	}
	for index, name := range []string{"settings.json", "settings.local.json"} {
		path := filepath.Join(home, ".claude", name)
		snapshot.paths[index] = path
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			snapshot.zero()
			return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
		}
		file := claudeSettingsFile{exists: true, size: info.Size(), mode: info.Mode()}
		var body []byte
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				snapshot.zero()
				return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
			}
			file.link = true
			file.digest = sha256.Sum256([]byte(target))
		case info.Mode().IsRegular() && info.Size() <= 16<<20:
			handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				snapshot.zero()
				return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
			}
			body, err = io.ReadAll(io.LimitReader(handle, 16<<20+1))
			_ = handle.Close()
			if err != nil || int64(len(body)) != info.Size() {
				clear(body)
				snapshot.zero()
				return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
			}
			file.digest = sha256.Sum256(body)
			snapshot.bodies[index] = body
		default:
			snapshot.zero()
			return snapshot, gatewayFail(GatewayClaudeSettingsUnreadable)
		}
		snapshot.files[index] = file
	}
	return snapshot, nil
}

// zero clears the retained settings bytes (they may hold env secrets).
func (s *claudeSettingsSnapshot) zero() {
	for i := range s.bodies {
		clear(s.bodies[i])
		s.bodies[i] = nil
	}
}

func (s *claudeSettingsSnapshot) unchanged(environ []string) bool {
	after, err := snapshotClaudeSettings(environ)
	after.zero()
	return err == nil && after.files == s.files && after.paths == s.paths
}

// restore undoes exactly one kind of change, the one Claude Code makes when
// it persists a /model choice: a regular settings file whose only difference
// from the preimage is its top-level "model" value, or a newly created file
// holding nothing but that key. Example: an 812-byte settings.json that
// became 859 bytes because "model":"gpt-claude-pro-..." was added gets its
// exact 812 bytes and mode back through a same-directory temporary file and
// rename, and the whole preimage is re-verified. Anything else (another
// edit, perhaps the operator's own from a concurrent session, a removed
// file, invalid JSON, or any symlink before or after) is left untouched and
// reports false, so the run fails closed without losing that edit.
func (s *claudeSettingsSnapshot) restore(environ []string) bool {
	after, err := snapshotClaudeSettings(environ)
	defer after.zero()
	if err != nil || after.paths != s.paths {
		return false
	}
	for i := range s.files {
		before, now := s.files[i], after.files[i]
		if before == now {
			continue
		}
		if before.link || now.link || !now.exists || !onlyModelChanged(s.bodies[i], before.exists, after.bodies[i]) {
			return false
		}
	}
	for i := range s.files {
		before, now := s.files[i], after.files[i]
		if before == now {
			continue
		}
		path := s.paths[i]
		if !before.exists {
			if os.Remove(path) != nil {
				return false
			}
			continue
		}
		if writeRestoredFile(path, s.bodies[i], before.mode.Perm()) != nil {
			return false
		}
	}
	return s.unchanged(environ)
}

// onlyModelChanged reports whether after differs from before only in the
// top-level "model" member, comparing the other members as compacted JSON
// so a reformatted rewrite still matches. A file that did not exist before
// may hold only "model".
func onlyModelChanged(before []byte, existed bool, after []byte) bool {
	members := func(doc []byte) (map[string][]byte, bool) {
		var raw map[string]json.RawMessage
		if json.Unmarshal(doc, &raw) != nil || raw == nil {
			return nil, false
		}
		out := make(map[string][]byte, len(raw))
		for k, v := range raw {
			if k == "model" {
				continue
			}
			var b bytes.Buffer
			if json.Compact(&b, v) != nil {
				return nil, false
			}
			out[k] = b.Bytes()
		}
		return out, true
	}
	a, ok := members(after)
	if !ok {
		return false
	}
	defer func() {
		for _, v := range a {
			clear(v)
		}
	}()
	if !existed {
		return len(a) == 0
	}
	b, ok := members(before)
	if !ok {
		return false
	}
	defer func() {
		for _, v := range b {
			clear(v)
		}
	}()
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if w, ok := a[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

// writeRestoredFile replaces path with body and perm through an exclusive
// temporary file in the same directory, fsync, and rename.
func writeRestoredFile(path string, body []byte, perm os.FileMode) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".restore-"+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(body)
	if werr == nil {
		werr = f.Chmod(perm)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
	return werr
}

// Isolated configuration -----------------------------------------------------

const gatewayIsolatedConfig = `model_namespace_separator: ":"
subscriptions:
  - name: pro
    type: chatgpt_codex
    plan: pro
    models: auto
    concurrency_limit: 2
    rpm_limit: 30
aliases: {}
denylist: []
settings:
  debug_capture_bodies: false
  error_diagnostics_enabled: true
handoff:
  enabled: true
`

// validateIsolatedConfig proves the loaded configuration is Pro-only with no
// configured aliases, so the only callable Codex models are the generated,
// hard-pinned Pro aliases, and no bare or cross-subscription route exists.
func validateIsolatedConfig(cfg config.Config) error {
	if len(cfg.Subscriptions) != 1 || len(cfg.Aliases) != 0 || len(cfg.Denylist) != 0 || cfg.Settings.DebugCaptureBodies || !cfg.Handoff.Enabled {
		return gatewayFail(GatewayConfig)
	}
	s := cfg.Subscriptions[0]
	if s.Name != "pro" || s.Type != "chatgpt_codex" || s.Plan != "pro" || s.ConcurrencyLimit < 1 || s.RPMLimit < 1 || s.RPMLimit > 60 {
		return gatewayFail(GatewayConfig)
	}
	if cfg.Anthropic.BaseURL != phase0.AnthropicOrigin {
		return gatewayFail(GatewayConfig)
	}
	return nil
}

// validateGatewayListener requires a bound loopback TCP listener that is not
// the operator's normal port.
func validateGatewayListener(listener net.Listener) (string, error) {
	if listener == nil {
		return "", gatewayFail(GatewayPort)
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || address.IP == nil || !address.IP.IsLoopback() || address.IP.To4() == nil || address.Port <= 0 || address.Port > 65535 || address.Port == 10001 {
		return "", gatewayFail(GatewayPort)
	}
	return net.JoinHostPort(address.IP.String(), strconv.Itoa(address.Port)), nil
}

// freshPrivateDirectory creates a new 0700 directory under parent and returns
// its physical path.
func freshPrivateDirectory(parent, pattern string) (string, error) {
	path, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		return "", gatewayFail(GatewayDirectories)
	}
	if os.Chmod(path, 0o700) != nil {
		_ = os.Remove(path)
		return "", gatewayFail(GatewayDirectories)
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path {
		_ = os.Remove(path)
		return "", gatewayFail(GatewayDirectories)
	}
	if _, err := privateDirectoryStat(path); err != nil {
		_ = os.Remove(path)
		return "", gatewayFail(GatewayDirectories)
	}
	return path, nil
}

// boundedCapture is the in-memory sink for gateway output; overflow is a
// failure, never a truncation.
type boundedCapture struct {
	mu       sync.Mutex
	bytes    []byte
	limit    int
	overflow bool
}

func (c *boundedCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bytes)+len(p) > c.limit {
		c.overflow = true
		return len(p), nil
	}
	c.bytes = append(c.bytes, p...)
	return len(p), nil
}

func (c *boundedCapture) scan(ctx context.Context, scanner security.Scanner) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overflow {
		return security.ErrScanRejected
	}
	return scanner.ScanBytes(ctx, c.bytes)
}

func (c *boundedCapture) destroy() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.bytes[:cap(c.bytes)])
	c.bytes = nil
}

// errRefreshAttempted is the fixed fail-closed result of the no-refresh
// executor: the isolated gateway's OAuth client can never reach a token
// endpoint, so any refresh attempt fails without network and fails the run.
var errRefreshAttempted = errors.New("acceptance_no_refresh")

type noRefreshTransport struct {
	mu       sync.Mutex
	attempts int
}

func (t *noRefreshTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request != nil && request.Body != nil {
		_ = request.Body.Close()
	}
	t.mu.Lock()
	t.attempts++
	t.mu.Unlock()
	return nil, errRefreshAttempted
}

func (t *noRefreshTransport) Attempts() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attempts
}

// Direct loopback probes ------------------------------------------------------

type gatewayHTTP struct {
	base      *url.URL
	key       string
	startupID string
	limits    Limits
	client    *http.Client
	transport *http.Transport
}

func newGatewayHTTP(address, key, startupID string, limits Limits) (*gatewayHTTP, error) {
	base, err := parseLoopbackBaseURL("http://" + address)
	if err != nil || !validStartupID(startupID) {
		return nil, gatewayFail(GatewayHandshake)
	}
	transport := newTransport(limits)
	return &gatewayHTTP{base: base, key: key, startupID: startupID, limits: limits, transport: transport, client: &http.Client{
		Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirectRefused },
	}}, nil
}

func (g *gatewayHTTP) close() {
	g.transport.CloseIdleConnections()
	g.key = ""
}

// get performs one GET with the local key header, refuses redirects, and
// requires the handshake startup ID on the response, so every probe provably
// reached the isolated process this controller started.
func (g *gatewayHTTP) get(ctx context.Context, path string) (int, http.Header, []byte, error) {
	requestContext, cancel := context.WithTimeout(ctx, g.limits.RequestTimeout)
	defer cancel()
	endpoint := *g.base
	endpoint.Path = path
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header.Set(gatewayLocalKeyHeader, g.key)
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("User-Agent", "codex-proxy-gateway-acceptance/1")
	response, err := g.client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	if !singleHeader(response.Header, startupIDHeader, g.startupID) {
		return 0, nil, nil, errors.New("startup mismatch")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, g.limits.MaxBodyBytes+1))
	if err != nil || int64(len(body)) > g.limits.MaxBodyBytes {
		clear(body)
		return 0, nil, nil, errors.New("body")
	}
	return response.StatusCode, response.Header, body, nil
}

type discoveryFacts struct {
	proAlias     string
	nativeListed int
	proListed    int
	envelopeOK   bool
	detailOK     bool
}

// probeDiscovery reads the merged discovery endpoint by a direct
// authenticated call (amendment A1) and chooses the Pro alias. Any generated
// ID outside the Pro namespace is a hard failure.
func probeDiscovery(ctx context.Context, g *gatewayHTTP) (discoveryFacts, error) {
	status, header, body, err := g.get(ctx, "/anthropic/v1/models")
	defer clear(body)
	if err != nil || status != http.StatusOK || !jsonMedia(header) {
		return discoveryFacts{}, gatewayFail(GatewayDiscovery)
	}
	var envelope struct {
		Data    []struct{ ID string } `json:"data"`
		HasMore *bool                 `json:"has_more"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.HasMore == nil || *envelope.HasMore || len(envelope.Data) == 0 || len(envelope.Data) > 4096 {
		return discoveryFacts{}, gatewayFail(GatewayDiscovery)
	}
	facts := discoveryFacts{envelopeOK: true}
	var candidates []string
	for _, record := range envelope.Data {
		id := record.ID
		switch {
		case modelregistry.IsGeneratedID(id):
			if !strings.HasPrefix(id, gatewayProAliasPrefix) {
				return discoveryFacts{}, gatewayFail(GatewayNonPro)
			}
			facts.proListed++
			if liveEvidenceProAlias.MatchString(id) && strings.HasSuffix(id, "-normal") && len(id) <= 128 {
				candidates = append(candidates, id)
			}
		case liveEvidenceNative.MatchString(id):
			facts.nativeListed++
		}
	}
	if len(candidates) == 0 {
		return discoveryFacts{}, gatewayFail(GatewayDiscovery)
	}
	sort.Strings(candidates)
	facts.proAlias = candidates[0]
	status, header, detail, err := g.get(ctx, "/anthropic/v1/models/"+facts.proAlias)
	defer clear(detail)
	var record struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err != nil || status != http.StatusOK || !jsonMedia(header) || json.Unmarshal(detail, &record) != nil || record.ID != facts.proAlias || record.Type != "model" {
		return discoveryFacts{}, gatewayFail(GatewayDiscovery)
	}
	facts.detailOK = true
	return facts, nil
}

var anthropicErrorTypes = map[string]bool{
	"invalid_request_error": true, "authentication_error": true, "permission_error": true, "not_found_error": true,
	"request_too_large": true, "rate_limit_error": true, "api_error": true, "overloaded_error": true,
}

// probeNativeError requests detail for a model ID that is not a Codex alias.
// The gateway passes it to Anthropic without the Claude OAuth token, and the
// original Anthropic error must come back unmodified: a 4xx JSON error
// envelope of a known Anthropic type plus Anthropic's own request ID. No body
// byte is retained.
func probeNativeError(ctx context.Context, g *gatewayHTTP) bool {
	status, header, body, err := g.get(ctx, "/anthropic/v1/models/claude-acceptance-absent-model")
	defer clear(body)
	if err != nil || status < 400 || status > 499 || !jsonMedia(header) {
		return false
	}
	requestID := header.Values("Request-Id")
	if len(requestID) != 1 || !strings.HasPrefix(requestID[0], "req_") || len(requestID[0]) > 128 {
		return false
	}
	var envelope struct {
		Type  string `json:"type"`
		Error *struct {
			Type    string  `json:"type"`
			Message *string `json:"message"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &envelope) == nil && envelope.Type == "error" && envelope.Error != nil &&
		anthropicErrorTypes[envelope.Error.Type] && envelope.Error.Message != nil
}

func jsonMedia(header http.Header) bool {
	media, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	return err == nil && strings.EqualFold(media, "application/json")
}

// Scenario --------------------------------------------------------------------

type scenarioFacts struct {
	nativeReady, codexReady, codexTool, nativeRecall, contextShown bool
	approvals                                                      int
}

// Marker words are asked for as a concatenation, so the expected bytes never
// appear in the echoed input line.
const (
	gatewayNativePrompt = "Reply with the word NATIVE immediately followed by the word READY, written as one word, and nothing else. Do not use any tools."
	gatewayCodexPrompt  = "Reply with the word CODEX immediately followed by the word READY, written as one word, and nothing else. Do not use any tools."
	gatewayToolPrompt   = "Use the Read tool exactly once to read the file " + gatewayFixtureName + " in the current directory, then reply with only the file's exact contents. Do not use any other tool."
	gatewayRecallPrompt = "Without using any tools, reply with only the exact file contents you read earlier in this conversation, immediately followed by the word RECALL with no space."
)

// driveGatewayScenario runs the fixed Claude Code conversation: native turn,
// typed switch to the exact Pro alias, Codex turn, one Codex tool turn over the
// workspace fixture, typed switch back to native, a native turn that must
// recall the Codex tool result across the provider boundary, /context, /exit.
func driveGatewayScenario(ctx context.Context, term claudeTerminal, alias string, nonce []byte) (scenarioFacts, error) {
	var facts scenarioFacts
	if !liveEvidenceProAlias.MatchString(alias) || !strings.HasPrefix(alias, gatewayProAliasPrefix) || len(nonce) == 0 {
		return facts, gatewayFail(GatewayScenario)
	}
	step := func(err error) error {
		if err != nil {
			if ctx.Err() != nil {
				return gatewayFail(GatewayCanceled)
			}
			return gatewayFail(GatewayScenario)
		}
		return nil
	}
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	if err := step(term.TypeLine(ctx, gatewayNativePrompt)); err != nil {
		return facts, err
	}
	if err := step(term.WaitFor(ctx, []byte("NATIVEREADY"))); err != nil {
		return facts, err
	}
	facts.nativeReady = true
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	if err := step(term.TypeLine(ctx, "/model "+alias)); err != nil {
		return facts, err
	}
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	if err := step(term.TypeLine(ctx, gatewayCodexPrompt)); err != nil {
		return facts, err
	}
	if err := step(term.WaitFor(ctx, []byte("CODEXREADY"))); err != nil {
		return facts, err
	}
	facts.codexReady = true
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	term.AllowApproval(gatewayFixtureName)
	if err := step(term.TypeLine(ctx, gatewayToolPrompt)); err != nil {
		return facts, err
	}
	if err := step(term.WaitFor(ctx, nonce)); err != nil {
		return facts, err
	}
	facts.codexTool = true
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	term.AllowApproval("")
	if err := step(term.TypeLine(ctx, "/model default")); err != nil {
		return facts, err
	}
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	if err := step(term.TypeLine(ctx, gatewayRecallPrompt)); err != nil {
		return facts, err
	}
	if err := step(term.WaitFor(ctx, append(append([]byte(nil), nonce...), []byte("RECALL")...))); err != nil {
		return facts, err
	}
	facts.nativeRecall = true
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	if err := step(term.TypeLine(ctx, "/context")); err != nil {
		return facts, err
	}
	if err := step(term.WaitIdle(ctx)); err != nil {
		return facts, err
	}
	facts.contextShown = true
	if err := step(term.TypeLine(ctx, "/exit")); err != nil {
		return facts, err
	}
	facts.approvals = term.Approvals()
	return facts, nil
}

// Store evidence ---------------------------------------------------------------

type usageRow struct {
	ts                                                     time.Time
	provider, route, subscription, requested, actual, kind string
	status                                                 int
}

type requestRow struct {
	ts                                            time.Time
	endpoint, subscription, route, provider, kind string
	status                                        int
}

type storeFacts struct {
	nativeInference, proInference, handoffs, countTokens, nonPro int
	nativeModel, proTarget                                       string
	ordered, countAfterHandoff, consistentTarget                 bool
}

// readStoreFacts opens the stopped gateway's SQLite store and derives closed
// counts and model IDs. Every non-Pro Codex route, subscription, or pinned
// path is counted as a violation.
func readStoreFacts(ctx context.Context, dataDir, alias string) (storeFacts, error) {
	database, err := store.Open(dataDir)
	if err != nil {
		return storeFacts{}, gatewayFail(GatewayEvidence)
	}
	defer database.Close()
	var usage []usageRow
	rows, err := database.QueryContext(ctx, `SELECT ts, provider, account_route, COALESCE(subscription, ''), requested_model, actual_model, request_kind, status FROM usage_records LIMIT 4097`)
	if err != nil {
		return storeFacts{}, gatewayFail(GatewayEvidence)
	}
	for rows.Next() {
		var row usageRow
		var ts string
		if rows.Scan(&ts, &row.provider, &row.route, &row.subscription, &row.requested, &row.actual, &row.kind, &row.status) != nil {
			rows.Close()
			return storeFacts{}, gatewayFail(GatewayEvidence)
		}
		if row.ts, err = time.Parse(time.RFC3339Nano, ts); err != nil {
			rows.Close()
			return storeFacts{}, gatewayFail(GatewayEvidence)
		}
		usage = append(usage, row)
	}
	if rows.Err() != nil || rows.Close() != nil || len(usage) > 4096 {
		return storeFacts{}, gatewayFail(GatewayEvidence)
	}
	var requests []requestRow
	rows, err = database.QueryContext(ctx, `SELECT ts, incoming_endpoint, COALESCE(subscription, ''), COALESCE(account_route, ''), COALESCE(provider, ''), request_kind, status FROM request_log LIMIT 4097`)
	if err != nil {
		return storeFacts{}, gatewayFail(GatewayEvidence)
	}
	for rows.Next() {
		var row requestRow
		var ts string
		if rows.Scan(&ts, &row.endpoint, &row.subscription, &row.route, &row.provider, &row.kind, &row.status) != nil {
			rows.Close()
			return storeFacts{}, gatewayFail(GatewayEvidence)
		}
		if row.ts, err = time.Parse(time.RFC3339Nano, ts); err != nil {
			rows.Close()
			return storeFacts{}, gatewayFail(GatewayEvidence)
		}
		requests = append(requests, row)
	}
	if rows.Err() != nil || rows.Close() != nil || len(requests) > 4096 {
		return storeFacts{}, gatewayFail(GatewayEvidence)
	}
	return deriveStoreFacts(usage, requests, alias), nil
}

func deriveStoreFacts(usage []usageRow, requests []requestRow, alias string) storeFacts {
	var facts storeFacts
	var firstNative, lastNative, firstPro, firstHandoff time.Time
	nativeModels := map[string]bool{}
	targets := map[string]bool{}
	for _, row := range usage {
		if row.provider == "openai" && (row.route != "pro" || row.subscription != "pro") {
			facts.nonPro++
			continue
		}
		if row.provider == "anthropic" && (row.route != "active-oauth" || row.subscription != "") {
			facts.nonPro++
			continue
		}
		if row.status != http.StatusOK {
			continue
		}
		switch {
		case row.kind == "handoff":
			facts.handoffs++
			if firstHandoff.IsZero() || row.ts.Before(firstHandoff) {
				firstHandoff = row.ts
			}
		case row.kind == "inference" && row.provider == "anthropic":
			facts.nativeInference++
			nativeModels[row.actual] = true
			if firstNative.IsZero() || row.ts.Before(firstNative) {
				firstNative = row.ts
			}
			if row.ts.After(lastNative) {
				lastNative = row.ts
			}
		case row.kind == "inference" && row.provider == "openai":
			if row.requested != alias {
				facts.nonPro++
				continue
			}
			facts.proInference++
			targets[row.actual] = true
			if firstPro.IsZero() || row.ts.Before(firstPro) {
				firstPro = row.ts
			}
		}
	}
	for _, row := range requests {
		// The harness uses only the unpinned multi-provider route; any
		// pinned or unknown route in the log is a violation.
		if (row.subscription != "" && row.subscription != "pro") || (row.route != "" && row.route != "pro" && row.route != "active-oauth") ||
			!strings.HasPrefix(row.endpoint, "/anthropic/") {
			facts.nonPro++
			continue
		}
		if row.endpoint == "/anthropic/v1/messages/count_tokens" && row.status == http.StatusOK {
			facts.countTokens++
			if !firstHandoff.IsZero() && row.ts.After(firstHandoff) {
				facts.countAfterHandoff = true
			}
		}
	}
	facts.ordered = !firstNative.IsZero() && !firstPro.IsZero() && firstNative.Before(firstPro) && firstPro.Before(lastNative)
	if len(nativeModels) >= 1 {
		names := make([]string, 0, len(nativeModels))
		for name := range nativeModels {
			names = append(names, name)
		}
		sort.Strings(names)
		if liveEvidenceNative.MatchString(names[0]) && len(names[0]) <= 128 {
			facts.nativeModel = names[0]
		}
	}
	if len(targets) == 1 {
		for target := range targets {
			if liveEvidenceTarget.MatchString(target) && !modelregistry.IsGeneratedID(target) && len(target) <= 128 {
				facts.proTarget = target
				facts.consistentTarget = true
			}
		}
	}
	return facts
}

// isNilInterface catches a typed nil pointer wrapped in an interface.
func isNilInterface(value any) bool {
	if value == nil {
		return true
	}
	switch typed := value.(type) {
	case *ptySession:
		return typed == nil
	}
	return false
}

// Controller --------------------------------------------------------------------

// runGatewayAcceptance performs one complete guarded attempt and, only when
// every scenario, cleanup, and secret scan passed, publishes one evidence
// record into the stage. It returns the published record or a closed error.
func runGatewayAcceptance(ctx context.Context, o gatewayOptions, d gatewayDeps) (record LiveEvidenceRecord, resultErr error) {
	defer func() {
		if recover() != nil {
			record, resultErr = LiveEvidenceRecord{}, gatewayFail(GatewayInternal)
		}
	}()
	if ctx == nil || !d.usable() {
		return record, gatewayFail(GatewayInternal)
	}
	if o.Arming != gatewayArmingValue {
		return record, gatewayFail(GatewayArmingRejected)
	}
	if err := checkGatewayEnvironment(o.Environ); err != nil {
		return record, err
	}
	// Preimage of the operator's global Claude settings, taken before the
	// attempt is consumed so an unreadable file costs no attempt, and
	// restored and re-verified after teardown on every path (success or
	// failure).
	settings, err := snapshotClaudeSettings(o.Environ)
	if err != nil {
		return record, err
	}
	// One-shot: the attempt is consumed before any auth byte is read.
	if err := consumeGatewayAttempt(d.evidence, o.EvidenceStage); err != nil {
		settings.zero()
		return record, err
	}
	d.mark("attempt-consumed")
	defer func() {
		restored := settings.restore(o.Environ)
		settings.zero()
		if !restored {
			record, resultErr = LiveEvidenceRecord{}, gatewayFail(GatewayClaudeSettingsChanged)
		}
	}()
	source, err := openProAuthSource(o.ProAuthFile, d.now())
	if err != nil {
		return record, err
	}
	defer source.destroy()
	claudeBuild, err := d.inspectClaude(ctx, o.Environ)
	if err != nil {
		return record, gatewayFail(GatewayClaudeRejected)
	}
	// The evidence records whichever Claude Code build was installed; no
	// build is pinned (S116).
	build, err := d.build()
	build.ClaudeCodeBuild = claudeBuild
	if err != nil || !liveEvidenceClaudeBuild.MatchString(build.ClaudeCodeBuild) || !liveEvidenceGoVersion.MatchString(build.GoVersion) || !liveEvidenceHex.MatchString(build.TestBinarySHA256) {
		return record, gatewayFail(GatewayClaudeRejected)
	}

	dataDir, err := freshPrivateDirectory(o.EvidenceStage, "gateway-data.")
	if err != nil {
		return record, err
	}
	workspace, err := freshPrivateDirectory(o.EvidenceStage, "gateway-workspace.")
	if err != nil {
		_ = os.RemoveAll(dataDir)
		return record, err
	}
	d.mark("directories")

	// Everything below funnels into one ordered teardown: children stop and
	// are reaped, both trees and every in-memory capture are scanned, buffers
	// are zeroed, and only then are the directories deleted.
	var (
		gateway     gatewayRun
		terminal    claudeTerminal
		listener    net.Listener
		key         *clientkeys.IssuedSecret
		gatewayOut  = &boundedCapture{limit: 8 << 20}
		keyID       string
		stepErr     error
		facts       scenarioFacts
		discovery   discoveryFacts
		nativeError bool
		stored      storeFacts
		configSum   [32]byte
		fixtureSum  [32]byte
		nonce       []byte
		address     string
	)
	defer func() {
		if nonce != nil {
			clear(nonce)
		}
		if key != nil {
			key.Destroy()
		}
	}()
	fail := func(code GatewayFailure) {
		if stepErr == nil {
			stepErr = gatewayFail(code)
		}
	}
	func() {
		// A panic here must still reach the ordered teardown below.
		defer func() {
			if recover() != nil {
				fail(GatewayInternal)
			}
		}()
		configPath := filepath.Join(dataDir, "config.yaml")
		if err := createExclusiveFile(dataDir, configPath, []byte(gatewayIsolatedConfig)); err != nil {
			fail(GatewayConfig)
			return
		}
		cfg, err := config.Load(configPath)
		if err != nil || validateIsolatedConfig(cfg) != nil {
			fail(GatewayConfig)
			return
		}
		configSum = sha256.Sum256([]byte(gatewayIsolatedConfig))

		random := make([]byte, 12)
		if _, err := rand.Read(random); err != nil {
			fail(GatewayInternal)
			return
		}
		nonce = []byte(hex.EncodeToString(random))
		fixture := append([]byte("ACCEPTANCEFIXTURE"), nonce...)
		fixture = append(fixture, '\n')
		if err := createExclusiveFile(workspace, filepath.Join(workspace, gatewayFixtureName), fixture); err != nil {
			fail(GatewayDirectories)
			return
		}
		fixtureSum = sha256.Sum256(fixture)

		listener, err = d.listen()
		if err != nil {
			fail(GatewayPort)
			return
		}
		if address, err = validateGatewayListener(listener); err != nil {
			fail(GatewayPort)
			return
		}

		if err := d.importPro(ctx, dataDir, source.path); err != nil {
			fail(GatewayImport)
			return
		}
		if !source.unchanged() {
			fail(GatewaySourceChanged)
			return
		}
		database, err := store.Open(dataDir)
		if err != nil {
			fail(GatewayKey)
			return
		}
		key, err = clientkeys.New(database).IssueSecret(ctx, clientkeys.Attributes{User: "acceptance", Device: "isolated", Application: "gateway-acceptance", Label: "live-acceptance"})
		if closeErr := database.Close(); err != nil || closeErr != nil {
			fail(GatewayKey)
			return
		}
		keyID = key.ID

		started, err := d.startGateway(ctx, gatewayLaunch{DataDir: dataDir, ConfigPath: configPath, Listener: listener, Output: gatewayOut})
		if err != nil || isNilInterface(started) {
			fail(GatewayStart)
			return
		}
		gateway = started
		listener = nil // owned by the gateway now
		d.mark("gateway-started")
		runtimeState, err := ProbeRuntime(ctx, "http://"+address, d.limits)
		if err != nil {
			fail(GatewayHandshake)
			return
		}
		client, err := newGatewayHTTP(address, string(key.Bytes), runtimeState.StartupID, d.limits)
		if err != nil {
			fail(GatewayHandshake)
			return
		}
		defer client.close()
		if discovery, err = probeDiscovery(ctx, client); err != nil {
			stepErr = err
			return
		}

		launched, err := d.launchClaude(ctx, claudeLaunch{BaseURL: "http://" + address + "/anthropic", Workspace: workspace, Key: key.Bytes, Environ: o.Environ})
		if err != nil || isNilInterface(launched) {
			if ctx.Err() != nil {
				fail(GatewayCanceled)
			}
			fail(GatewayScenario)
			return
		}
		terminal = launched
		d.mark("claude-started")
		if facts, err = driveGatewayScenario(ctx, terminal, discovery.proAlias, nonce); err != nil {
			stepErr = err
			return
		}
		nativeError = probeNativeError(ctx, client)
	}()

	// Teardown, in order. Claude first (it holds the only live session), then
	// the gateway, then key revocation through a separate store handle.
	if terminal != nil {
		if terminal.Close() != nil {
			fail(GatewayChildCleanup)
		}
		d.mark("claude-reaped")
	}
	if gateway != nil {
		if err := gateway.Stop(); errors.Is(err, errRefreshAttempted) {
			fail(GatewayRefreshAttempted)
		} else if err != nil {
			fail(GatewayChildCleanup)
		}
		d.mark("gateway-stopped")
	}
	if listener != nil {
		_ = listener.Close()
	}
	if keyID != "" {
		func() {
			database, err := store.Open(dataDir)
			if err != nil {
				fail(GatewayKey)
				return
			}
			defer database.Close()
			revokeContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if clientkeys.New(database).Revoke(revokeContext, keyID) != nil {
				fail(GatewayKey)
			}
		}()
	}
	if stepErr == nil {
		if stored, err = readStoreFacts(ctx, dataDir, discovery.proAlias); err != nil {
			fail(GatewayEvidence)
		} else if stored.nonPro != 0 {
			fail(GatewayNonPro)
		}
	}
	if !source.unchanged() {
		fail(GatewaySourceChanged)
	}

	// Secret scans strictly precede zeroing and deletion.
	needles := append(append([][]byte(nil), source.needles...), d.extraNeedles...)
	if key != nil {
		needles = append(needles, key.Bytes)
	}
	scanner := security.Scanner{Secrets: needles}
	scanContext, cancelScan := context.WithTimeout(context.Background(), 2*time.Minute)
	scanClean := true
	for _, tree := range []string{dataDir, workspace} {
		if scanner.Scan(scanContext, security.ScanOptions{Repo: tree}) != nil {
			scanClean = false
		}
	}
	d.mark("scan-trees")
	if terminal != nil && terminal.ScanOutput(scanContext, scanner) != nil {
		scanClean = false
	}
	if gatewayOut.scan(scanContext, scanner) != nil {
		scanClean = false
	}
	d.mark("scan-output")
	cancelScan()
	if !scanClean {
		stepErr = gatewayFail(GatewaySecretDetected)
	}
	if terminal != nil {
		terminal.Destroy()
	}
	gatewayOut.destroy()
	if key != nil {
		key.Destroy()
	}
	d.mark("zeroed")
	if os.RemoveAll(dataDir) != nil || os.RemoveAll(workspace) != nil {
		fail(GatewayCleanup)
	}
	d.mark("directories-removed")
	if stepErr != nil {
		return LiveEvidenceRecord{}, stepErr
	}
	// Restored and verified here so evidence is never published while a
	// global setting differs from its preimage.
	if !settings.restore(o.Environ) {
		return LiveEvidenceRecord{}, gatewayFail(GatewayClaudeSettingsChanged)
	}
	if ctx.Err() != nil {
		return LiveEvidenceRecord{}, gatewayFail(GatewayCanceled)
	}

	record = LiveEvidenceRecord{
		Schema: liveEvidenceRecordSchema,
		Build:  build,
		Counts: LiveEvidenceCounts{
			CountTokens: stored.countTokens, Handoffs: stored.handoffs, NativeInference: stored.nativeInference,
			NonProCodex: stored.nonPro, ProInference: stored.proInference, ToolApprovals: facts.approvals,
		},
		Digests: LiveEvidenceDigests{ConfigSHA256: hex.EncodeToString(configSum[:]), FixtureSHA256: hex.EncodeToString(fixtureSum[:])},
		Models:  LiveEvidenceModels{NativeModel: stored.nativeModel, ProAlias: discovery.proAlias, ProTarget: stored.proTarget},
		Scenarios: LiveEvidenceScenarios{
			NativeDiscovery:  discovery.envelopeOK && stored.nativeModel != "",
			NativeStream:     facts.nativeReady && stored.nativeInference >= 1,
			CodexDiscovery:   discovery.detailOK && discovery.proListed >= 1,
			CodexStream:      facts.codexReady && stored.proInference >= 1,
			SwitchRoundTrip:  facts.nativeReady && facts.codexReady && facts.nativeRecall && stored.ordered && stored.nativeInference >= 2,
			ToolContinuation: facts.codexTool && facts.nativeRecall && facts.approvals <= 1,
			EffortMapping:    stored.consistentTarget,
			ContextCount:     facts.contextShown && stored.countTokens >= 1 && stored.countAfterHandoff,
			NativeError:      nativeError,
			SecretScanClean:  scanClean,
		},
	}
	if !validLiveEvidenceRecord(record) {
		return LiveEvidenceRecord{}, gatewayFail(GatewayEvidence)
	}
	if _, err := d.evidence.publishLiveEvidenceRecord(o.EvidenceStage, record); err != nil {
		return LiveEvidenceRecord{}, gatewayFail(GatewayPublish)
	}
	d.mark("published")
	return record, nil
}
