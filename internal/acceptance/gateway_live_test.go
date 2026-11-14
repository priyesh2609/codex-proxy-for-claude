//go:build liveacceptance

package acceptance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/claudecli"
	"codex-proxy-for-claude/internal/cli"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/store"
)

// TestGatewayLiveAcceptance is the sole live entry point. It is unreachable
// without the liveacceptance build tag, fails (never skips) unless
// CODEX_PROXY_GATEWAY_ACCEPTANCE is exactly 1, and reads only the Pro auth
// path and the evidence stage path from its command-scoped environment. Every
// failure is reported as one closed gateway_acceptance_failure code.
func TestGatewayLiveAcceptance(t *testing.T) {
	if !liveArmed() {
		t.Fatal((&GatewayError{code: GatewayArmingRejected}).Error())
	}
	// Finishes (and cleans up) well inside the wrapper's -test.timeout=45m.
	ctx, cancel := context.WithTimeout(liveRootContext, 40*time.Minute)
	defer cancel()
	options := gatewayOptions{
		Arming:        os.Getenv(GatewayArmingEnv),
		ProAuthFile:   os.Getenv(GatewayProAuthFileEnv),
		EvidenceStage: os.Getenv(GatewayEvidenceStageEnv),
		Environ:       os.Environ(),
	}
	if _, err := runGatewayAcceptance(ctx, options, liveGatewayDeps()); err != nil {
		t.Fatal((&GatewayError{code: GatewayFailureCode(err)}).Error())
	}
}

func liveGatewayDeps() gatewayDeps {
	limits := DefaultLimits()
	limits.MaxBodyBytes = 8 << 20
	return gatewayDeps{
		now:           time.Now,
		evidence:      liveEvidenceEnv{stageRoot: "/private/tmp", now: time.Now},
		listen:        liveListen,
		inspectClaude: liveInspectClaude,
		importPro:     liveImportPro,
		startGateway:  liveStartGateway,
		launchClaude:  liveLaunchClaude,
		build:         liveBuildIdentity,
		limits:        limits,
	}
}

// liveListen binds the isolated port, or another verified free loopback
// port when it is taken. The operator's normal port is never attempted.
func liveListen() (net.Listener, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", "11001"))
	if err != nil {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	if _, err := validateGatewayListener(listener); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// liveClaudeEnvironment keeps only the inherited keys the installed client
// needs to find its own login and terminal; nothing credential-bearing.
func liveClaudeEnvironment(environ []string) []string {
	var env []string
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "HOME", "PATH", "TERM", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "USER", "LOGNAME", "SHELL":
			env = append(env, entry)
		}
	}
	return append(env, "GOTRACEBACK=none", "DISABLE_AUTOUPDATER=1")
}

// liveInspectClaude reuses the single internal/claudecli validator: a
// well-formed version (any build, S116), the launcher's options still in
// --help, and no Anthropic auth override inherited. It returns the build.
func liveInspectClaude(ctx context.Context, environ []string) (string, error) {
	path, err := exec.LookPath("claude")
	if err != nil {
		return "", err
	}
	run := func(arg string) ([]byte, error) {
		runContext, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(runContext, path, arg)
		cmd.Env = liveClaudeEnvironment(environ)
		cmd.Dir = os.TempDir()
		cmd.WaitDelay = time.Second
		collected := &collectBuffer{limit: 1 << 20}
		cmd.Stdout = collected
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil || collected.overflow {
			collected.destroy()
			return nil, errors.New("claude inspection")
		}
		return collected.bytes, nil
	}
	version, err := run("--version")
	if err != nil {
		return "", err
	}
	defer clear(version)
	help, err := run("--help")
	if err != nil {
		return "", err
	}
	defer clear(help)
	if err := claudecli.ValidateInstalled([]string{"claude"}, environ, version, help); err != nil {
		return "", err
	}
	build, _ := claudecli.InstalledVersion(version)
	return build, nil
}

type collectBuffer struct {
	mu       sync.Mutex
	bytes    []byte
	limit    int
	overflow bool
}

func (c *collectBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bytes)+len(p) > c.limit {
		c.overflow = true
		return 0, errors.New("overflow")
	}
	c.bytes = append(c.bytes, p...)
	return len(p), nil
}

func (c *collectBuffer) destroy() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.bytes)
	c.bytes = nil
}

// liveImportPro imports the Pro source read-only into the fresh store. The
// Enterprise subscription and any other auth path are never named.
func liveImportPro(ctx context.Context, dataDir, authFile string) error {
	database, err := store.Open(dataDir)
	if err != nil {
		return err
	}
	defer database.Close()
	manager, err := credentials.Open(ctx, database, dataDir)
	if err != nil {
		return err
	}
	status, err := manager.ImportFile(ctx, credentials.Pro, authFile)
	if err != nil || status.Subscription != credentials.Pro || status.Status != "ok" {
		return errors.New("pro import")
	}
	return nil
}

type liveGateway struct {
	cancel    context.CancelFunc
	done      chan int
	transport *noRefreshTransport
}

// Stop cancels the in-process gateway, waits for its complete shutdown, and
// fails when it did not exit cleanly or attempted any token refresh.
func (g *liveGateway) Stop() error {
	g.cancel()
	select {
	case code := <-g.done:
		if g.transport.Attempts() != 0 {
			return errRefreshAttempted
		}
		if code != 0 {
			return errors.New("gateway exit")
		}
		return nil
	case <-time.After(30 * time.Second):
		return errors.New("gateway shutdown")
	}
}

// liveStartGateway composes the production runtime through cli.RunWithOptions
// on the controller-bound listener and the fresh data directory. Its OAuth
// client is the fail-closed no-refresh transport, so a refresh can never
// reach the network or mutate the copied credential.
func liveStartGateway(ctx context.Context, launch gatewayLaunch) (gatewayRun, error) {
	runContext, cancel := context.WithCancel(ctx)
	transport := &noRefreshTransport{}
	gateway := &liveGateway{cancel: cancel, done: make(chan int, 1), transport: transport}
	go func() {
		gateway.done <- cli.RunWithOptions(runContext, []string{"serve"}, launch.Output, launch.Output, cli.Options{
			DataDir: launch.DataDir, ConfigPath: launch.ConfigPath, Listener: launch.Listener,
			HTTPClient: &http.Client{Transport: transport},
		})
	}()
	return gateway, nil
}

// liveLaunchClaude re-executes this bootstrapped test binary in the launcher
// role on a bounded PTY; the launcher execs plain interactive claude.
func liveLaunchClaude(ctx context.Context, launch claudeLaunch) (claudeTerminal, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	env := append(liveClaudeEnvironment(launch.Environ), "ANTHROPIC_BASE_URL="+launch.BaseURL, "CODEX_PROXY_PHASE0_MODE=pro", GatewayRoleEnv+"="+GatewayLaunchRole)
	session, err := startClaudePTY(ctx, ptyOptions{Path: executable, Args: []string{"-test.run=^$"}, Env: env, Dir: launch.Workspace, Key: launch.Key, OutputLimit: 8 << 20, Timing: defaultClaudeTiming()})
	if err != nil {
		return nil, err
	}
	return session, nil
}

func liveBuildIdentity() (LiveEvidenceBuild, error) {
	executable, err := os.Executable()
	if err != nil {
		return LiveEvidenceBuild{}, err
	}
	body, st, err := readPrivateFile(executable, 0, 512<<20)
	if err != nil || st.Mode&0o022 != 0 {
		return LiveEvidenceBuild{}, errors.New("build identity")
	}
	sum := sha256.Sum256(body)
	clear(body)
	// ClaudeCodeBuild is filled in by the controller from liveInspectClaude.
	return LiveEvidenceBuild{GoVersion: runtime.Version(), TestBinarySHA256: hex.EncodeToString(sum[:])}, nil
}
