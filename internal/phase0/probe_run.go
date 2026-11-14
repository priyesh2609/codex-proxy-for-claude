package phase0

import (
	"codex-proxy-for-claude/internal/claudecli"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/security"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/transition"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"golang.org/x/sys/unix"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var errProbeUnsupported = errors.New("phase0_probe_unsupported")
var ErrProbeRejected = errors.New("phase0_probe_rejected")
var errProbeSourceChanged = errors.New("changed")

type ProbeOptions struct {
	Listen, Stage, ProAuthFile string
	Command                    []string
	Timeout                    time.Duration
}

func RunProbe(ctx context.Context, options ProbeOptions) error {
	if ctx == nil {
		return ErrProbeRejected
	}
	repo, err := os.Getwd()
	if err != nil {
		return ErrProbeRejected
	}
	owned, err := readProbeOwnership(options.Stage, os.NewFile(4, "phase0-ownership"), [3]*os.File{os.NewFile(5, "phase0-native"), os.NewFile(6, "phase0-pro"), os.NewFile(7, "phase0-stage")})
	if err != nil {
		return ErrProbeRejected
	}
	defer owned.destroy()
	owned.supervisor, err = inheritedProbeSupervisor()
	if err != nil {
		return ErrProbeRejected
	}
	binary := "/private/tmp/codex-proxy-phase0-scanner." + options.Stage[len(options.Stage)-6:] + "/secret-scan"
	if security.ValidateScannerBinding(repo, options.Stage, binary) != nil {
		return ErrProbeRejected
	}
	// Losing the wrapper is cancellation, not authority to continue provider
	// work. The guardian separately observes its private controller pipe.
	ctx, cancel := context.WithCancel(ctx)
	joined := make(chan struct{})
	parent := os.Getppid()
	go func() {
		defer close(joined)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if os.Getppid() != parent {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-joined }()
	return runProbe(ctx, options, probeRunHooks{repo: repo, inspect: inspectProbeClaude, drive: driveProbeScenario, ownership: owned})
}

func inspectProbeClaude(ctx context.Context, o ProbeOptions) error {
	path, err := exec.LookPath("claude")
	if err != nil {
		return ErrProbeRejected
	}
	env, err := closedEnvironment(os.Environ(), "http://"+o.Listen+"/anthropic", "native")
	if err != nil {
		return ErrProbeRejected
	}
	version, err := runOwnedProcess(ctx, processOptions{Path: path, Args: []string{"--version"}, Env: env, Timeout: 10 * time.Second}, nil)
	if err != nil {
		return ErrProbeRejected
	}
	defer version.Destroy()
	help, err := runOwnedProcess(ctx, processOptions{Path: path, Args: []string{"--help"}, Env: env, Timeout: 10 * time.Second}, nil)
	if err != nil {
		return ErrProbeRejected
	}
	defer help.Destroy()
	return claudecli.ValidateInstalled(o.Command, nil, version.bytes, help.bytes)
}

type probePhase struct {
	mode, data   string
	cwd, fixture string
	executable   func() (string, error)
	options      ProbeOptions
	server       *probeServing
	key          *clientkeys.IssuedSecret
	observe      func(probeExchange) error
	supervisor   *probeSupervisor
}
type probeRunHooks struct {
	repo                string
	inspect             func(context.Context, ProbeOptions) error
	drive               func(context.Context, *probePhase) (*ownedOutput, error)
	nativeHTTP, proHTTP *http.Client
	ownership           *probeOwnership
}

func runProbe(parent context.Context, o ProbeOptions, hooks probeRunHooks) (result error) {
	result = ErrProbeRejected
	if parent == nil || parent.Err() != nil || len(o.Command) != 1 || o.Command[0] != "claude" || o.Timeout <= 0 || o.Timeout > 30*time.Minute || !lcStagePath.MatchString(o.Stage) || hooks.inspect == nil || hooks.drive == nil {
		return result
	}
	if _, err := closedEnvironment(nil, "http://"+o.Listen+"/anthropic", "native"); err != nil {
		return result
	}
	ctx, cancel := context.WithTimeout(parent, o.Timeout)
	defer cancel()
	stage, err := lcOpenDir(o.Stage)
	if err != nil {
		return result
	}
	defer stage.close()
	var st unix.Stat_t
	names, err := stage.names()
	if err != nil || len(names) != 0 || unix.Fstat(stage.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 {
		return result
	}
	defer func() {
		if recover() != nil {
			result = ErrProbeRejected
		}
		if result != nil && stage.check() == nil {
			// Invalidate the manifest first. Nothing in a failed capture is an
			// installation authority, including a prefix of publication.
			_ = unix.Unlinkat(stage.fd(), "stage.json", 0)
			if entries, e := stage.names(); e == nil {
				for _, name := range entries {
					_ = unix.Unlinkat(stage.fd(), name, 0)
				}
			}
			_ = unix.Fsync(stage.fd())
		}
	}()
	engine := &legacyCompatEngine{repo: hooks.repo, now: time.Now}
	root, err := engine.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(string(root)) != hooks.repo {
		return result
	}
	dest, err := lcOpenDir(filepath.Join(hooks.repo, lcCompat))
	if err != nil {
		return result
	}
	current, err := lcReadDestination(dest)
	dest.close()
	policy, policyErr := transition.ValidateCompatibilityFS(current)
	if err != nil || policyErr != nil || policy.State() != transition.LegacyStatePending || hooks.inspect(ctx, o) != nil {
		return result
	}
	if hooks.ownership == nil {
		hooks.ownership, err = newProbeOwnership(o.Stage)
		if err != nil {
			return result
		}
		defer hooks.ownership.destroy()
	}
	if hooks.ownership.used {
		return result
	}
	hooks.ownership.used = true
	for _, d := range hooks.ownership.dirs {
		if d == nil || d.check() != nil {
			return result
		}
		names, e := d.names()
		if e != nil || len(names) != 0 {
			return result
		}
	}
	source, err := openProbeAuth(o.ProAuthFile, time.Now())
	if err != nil {
		return result
	}
	defer func() {
		// A canceled request must not short-circuit the held-file equality check.
		// This local read is bounded and intentionally independent of ctx.
		if source.verify() != nil {
			result = errProbeSourceChanged
		}
		source.Destroy()
	}()
	fields, err := authRawFields(source.bytes)
	if err != nil {
		return result
	}
	tokens, err := authRawFields(fields["tokens"])
	if err != nil {
		return result
	}
	var needles [][]byte
	for _, field := range []string{"access_token", "refresh_token", "id_token", "account_id"} {
		b := tokens[field]
		if len(b) < 3 || b[0] != '"' || b[len(b)-1] != '"' {
			return result
		}
		needles = append(needles, b[1:len(b)-1])
	}
	var reducer probeReducer
	var mu sync.Mutex
	var observeErr error
	observe := func(x probeExchange) error {
		mu.Lock()
		defer mu.Unlock()
		if observeErr == nil {
			observeErr = reducer.add(x)
		}
		return observeErr
	}
	for _, mode := range []string{"native", "pro"} {
		if err = runProbePhase(ctx, o, hooks, mode, source, needles, observe); err != nil {
			return result
		}
		mu.Lock()
		failed := observeErr != nil
		mu.Unlock()
		if failed || source.verify() != nil {
			return result
		}
	}
	mu.Lock()
	proof, err := reducer.proof()
	mu.Unlock()
	if err != nil || !proof.complete() || source.verify() != nil || stage.check() != nil {
		return result
	}
	// Every phase has stopped/joined, scanned, zeroed and removed its owned
	// material before any persistent classification is emitted.
	return emitProbeStage(ctx, hooks.repo, o.Stage, proof)
}

func runProbePhase(ctx context.Context, o ProbeOptions, hooks probeRunHooks, mode string, source *probeAuthSource, needles [][]byte, observe func(probeExchange) error) (result error) {
	result = ErrProbeRejected
	index := 0
	if mode == "pro" {
		index = 1
	}
	if hooks.ownership == nil || hooks.ownership.dirs[index] == nil {
		return result
	}
	owned := hooks.ownership.dirs[index]
	dir := owned.path
	defer func() {
		if recover() != nil {
			result = ErrProbeRejected
		}
		if hooks.ownership.remove(index) != nil {
			result = ErrProbeRejected
		}
	}()
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return result
	}
	cfg := config.Config{ModelNamespaceSeparator: ":"}
	cfg.Settings.MaxRequestBody = 1 << 20
	if mode == "pro" {
		cfg.Subscriptions = []config.Subscription{{Name: "pro", Type: "chatgpt_codex", Plan: "pro", Models: config.Models{Auto: true}}}
	}
	options := ProbeServeOptions{Listen: o.Listen, DataDir: dir, StartupIDFile: filepath.Join(dir, "startup-id"), ControllerID: hex.EncodeToString(id[:]), Mode: mode, Origin: AnthropicOrigin, NoRefresh: true, Config: cfg}
	capability, err := newProbeCapability(options)
	if err != nil {
		return result
	}
	defer capability.dir.close()
	options.Capability = capability
	db, err := store.Open(dir)
	if err != nil {
		return result
	}
	defer db.Close()
	keys := clientkeys.New(db)
	key, err := keys.IssueSecret(ctx, clientkeys.Attributes{User: "phase0", Device: "isolated", Application: "probe"})
	if err != nil {
		return result
	}
	defer key.Destroy()
	keyNeedle := append([]byte(nil), key.Bytes...)
	defer clear(keyNeedle)
	scanner := security.Scanner{Secrets: append(append([][]byte(nil), needles...), keyNeedle)}
	childDir := filepath.Join(dir, "claude")
	if owned.check() != nil || os.Mkdir(childDir, 0700) != nil {
		return result
	}
	fixture := filepath.Join(childDir, "fixture.txt")
	fixtureFile, err := os.OpenFile(fixture, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return result
	}
	_, writeErr := fixtureFile.Write([]byte("PHASE0_FIXTURE_SENTINEL_7e54\n"))
	syncErr := fixtureFile.Sync()
	closeErr := fixtureFile.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil || owned.check() != nil {
		return result
	}
	gateway := &probeGateway{mode: mode, keys: keys, client: hooks.nativeHTTP, observe: observe, tools: &probeToolPolicy{fixture: fixture}, control: &probeScenarioControl{generation: 1}}
	if mode == "native" {
		if gateway.client == nil {
			gateway.client = nativeProbeClient()
		}
		// Registered before the server teardown defer: stop/join runs first,
		// then provider idle sockets close, then the owned tree is removed.
		defer gateway.client.CloseIdleConnections()
	}
	if mode == "pro" {
		manager, err := credentials.Open(ctx, db, dir)
		if err != nil || source.importPro(ctx, manager) != nil || source.verify() != nil {
			return result
		}
		handler, destroy, err := newProbePro(ctx, db, manager, cfg, hooks.proHTTP)
		if err != nil {
			return result
		}
		defer destroy()
		gateway.pro = handler
	}
	capability.gateway = gateway
	server := &probeServing{options: options}
	defer server.stop()
	if server.start(ctx) != nil {
		return result
	}
	out, driveErr := hooks.drive(ctx, &probePhase{mode: mode, data: dir, cwd: childDir, fixture: fixture, server: server, key: key, observe: observe, options: o, supervisor: hooks.ownership.supervisor})
	if out != nil {
		defer out.Destroy()
	}
	stopErr := server.stop()
	if driveErr != nil || stopErr != nil || out == nil || gateway.failed.Load() || ctx.Err() != nil || source.verify() != nil {
		return result
	}
	out.mu.Lock()
	scanErr := scanner.ScanBytes(ctx, out.bytes)
	out.mu.Unlock()
	if scanErr != nil || db.Close() != nil || scanner.Scan(ctx, security.ScanOptions{Repo: dir}) != nil {
		return result
	}
	return nil
}

func emitProbeStage(ctx context.Context, repo, path string, p probeProof) error {
	if !p.complete() || !lcStagePath.MatchString(path) || ctx.Err() != nil {
		return ErrProbeRejected
	}
	// R24: a valid five-entry Task 3 stage may never be published unless the
	// durable scanner lifecycle journal for this exact identity is already
	// held, validated, and bound.
	scannerBinary := "/private/tmp/codex-proxy-phase0-scanner." + path[len(path)-6:] + "/secret-scan"
	if state, err := security.ReadScannerLifecycle(repo, path, scannerBinary); err != nil || state != security.ScannerBound {
		return ErrProbeRejected
	}
	stage, err := lcOpenDir(path)
	if err != nil {
		return ErrProbeRejected
	}
	defer stage.close()
	var st unix.Stat_t
	if unix.Fstat(stage.fd(), &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 {
		return ErrProbeRejected
	}
	names, err := stage.names()
	if err != nil || len(names) != 0 {
		return ErrProbeRejected
	}
	e := &legacyCompatEngine{repo: repo, now: time.Now}
	actual, err := e.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(string(actual)) != repo {
		return ErrProbeRejected
	}
	root, err := lcOpenDir(repo)
	if err != nil {
		return ErrProbeRejected
	}
	defer root.close()
	gitPath, err := e.git(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ErrProbeRejected
	}
	gitDir, err := lcOpenDir(strings.TrimSpace(string(gitPath)))
	if err != nil {
		return ErrProbeRejected
	}
	defer gitDir.close()
	lock, err := lcLock(ctx, gitDir)
	if err != nil {
		return ErrProbeRejected
	}
	defer lock.Close()
	dest, err := lcOpenDir(filepath.Join(repo, lcCompat))
	if err != nil {
		return ErrProbeRejected
	}
	defer dest.close()
	inventory, err := lcCurrentInventory(dest)
	if err != nil {
		return ErrProbeRejected
	}
	current, err := lcReadDestination(dest)
	if err != nil {
		return ErrProbeRejected
	}
	policy, err := transition.ValidateCompatibilityFS(current)
	if err != nil || policy.State() != transition.LegacyStatePending {
		return ErrProbeRejected
	}
	evidenceDir, err := lcOpenDir(filepath.Dir(filepath.Join(repo, lcEvidence)))
	if err != nil {
		return ErrProbeRejected
	}
	defer evidenceDir.close()
	evidence, err := evidenceDir.read(filepath.Base(lcEvidence), 0, 1)
	if err != nil {
		return ErrProbeRejected
	}
	fixture := lcCanonical(map[string]any{"claude_code_build": p.Build, "native_model_ids": p.Models, "native_redacted_thinking_observed": p.NativeRedacted, "native_thinking_all_signed": p.NativeSigned, "native_thinking_legacy_hex_observed": p.NativeLegacy, "native_unsigned_thinking_observed": p.NativeUnsigned, "pro_codex_thinking_signed": p.ProSigned, "schema": "codex-proxy/legacy-thinking-probe/v1"})
	fixtureSHA := lcSHA(fixture)
	record := lcCanonical(map[string]any{"claude_code_build": p.Build, "epoch": 1, "native_model_ids": p.Models, "not_after": "2026-10-31T23:59:59Z", "probe_fixture_sha256": fixtureSHA, "schema": "codex-proxy/legacy-thinking-compat/v1"})
	recordSHA := lcSHA(record)
	state := lcCanonical(map[string]any{"fixture": "fixture-" + fixtureSHA + ".json", "record": "record-" + recordSHA + ".json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1"})
	target := lcSnapshot{"fixture-" + fixtureSHA + ".json": fixture, "record-" + recordSHA + ".json": record, "state.json": state}
	if _, err = transition.ValidateCompatibilityFS(target); err != nil {
		return ErrProbeRejected
	}
	inv := lcCanonical(inventory)
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return ErrProbeRejected
	}
	manifest := lcCanonical(lcManifest{PrefixLength: int64(len(evidence.data)), PrefixSHA: lcSHA(evidence.data), Fixture: fixtureSHA, Operation: "install", Inventory: lcSHA(inv), Record: recordSHA, Schema: "codex-proxy/phase0-stage/v1", ID: hex.EncodeToString(id[:]), State: lcSHA(state)})
	files := map[string][]byte{"fixture-" + fixtureSHA + ".json": fixture, "record-" + recordSHA + ".json": record, "state.json": state, "prior-inventory.json": inv, "stage.json": manifest}
	for _, b := range files {
		if (security.Scanner{}).ScanBytes(ctx, b) != nil {
			return ErrProbeRejected
		}
	}
	writer := lcWriter{engine: e, guard: func() error {
		if ctx.Err() != nil || root.check() != nil || stage.check() != nil || dest.check() != nil {
			return ErrProbeRejected
		}
		return nil
	}}
	if writer.watch(dest, func() []string {
		n := make([]string, 0, len(current))
		for name := range current {
			n = append(n, name)
		}
		return n
	}()) != nil {
		return ErrProbeRejected
	}
	for _, name := range []string{"fixture-" + fixtureSHA + ".json", "record-" + recordSHA + ".json", "prior-inventory.json", "state.json", "stage.json"} {
		if writer.publish(stage, name, files[name], false) != nil {
			return ErrProbeRejected
		}
	}
	return nil
}
