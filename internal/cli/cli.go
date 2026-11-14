package cli

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"codex-proxy-for-claude/internal/anthropictransport"
	"codex-proxy-for-claude/internal/canonical"
	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/gateway"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/modelregistry"
	"codex-proxy-for-claude/internal/oauth"
	"codex-proxy-for-claude/internal/phase0"
	"codex-proxy-for-claude/internal/provider"
	"codex-proxy-for-claude/internal/router"
	"codex-proxy-for-claude/internal/settingsbackup"
	"codex-proxy-for-claude/internal/store"
	"codex-proxy-for-claude/internal/surface"
	"codex-proxy-for-claude/internal/transition"
	"codex-proxy-for-claude/internal/translate"
)

const (
	binaryName = "codex-proxy"
	// Retention runs once at startup, then daily from the end of each bounded
	// pass so a slow prune cannot create a catch-up loop.
	defaultRetentionInterval = 24 * time.Hour
	defaultRetentionTimeout  = 30 * time.Second
	retentionWarning         = "meter retention prune failed"
)

var futureCommands = map[string]bool{
	"login":  true,
	"reauth": true,
	"logout": true,
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return dispatch(ctx, args, stdout, stderr, Options{}, true)
}

type Options struct {
	ProbeCapability *phase0.ProbeCapability
	DataDir         string
	ConfigPath      string
	HTTPClient      *http.Client
	OAuthEndpoint   string
	Listener        net.Listener
	UpstreamClients map[credentials.Subscription]*http.Client
	Store           *store.Store

	// RetentionInterval and RetentionTimeout are test/operator hooks. Zero
	// values select the bounded production defaults.
	RetentionInterval time.Duration
	RetentionTimeout  time.Duration
	RetentionPrune    func(context.Context, meter.Retention) (meter.PruneResult, error)
	AuthSnapshot      func(context.Context) ([]byte, error)

	// AnthropicOrigin is a test-only loopback origin for the native
	// transport (http://127.0.0.1:<port>). Configuration can never select
	// it; production always uses the fixed https://api.anthropic.com.
	AnthropicOrigin string

	// DataLsof is a test hook for the `data backup` legacy open-handle
	// preflight. Nil selects the fixed /usr/sbin/lsof runner.
	DataLsof settingsbackup.LsofRunner
}

func RunWithOptions(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	return dispatch(ctx, args, stdout, stderr, options, false)
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer, options Options, enforce bool) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "usage: %s <serve|version|auth|keys|subscriptions|usage|data>\n", binaryName)
		return 2
	}
	if enforce && args[0] != "version" {
		policy, err := transition.EmbeddedPolicy()
		if err != nil {
			fmt.Fprintln(stderr, "legacy_compatibility_artifact_invalid")
			return 1
		}
		if policy.State() == transition.LegacyStatePending {
			f, flagErr := parseServeFlags(args[1:])
			if args[0] != "serve" || flagErr != nil || !f.probe {
				fmt.Fprintln(stderr, "legacy_compatibility_pending")
				return 1
			}
		}
	}
	switch args[0] {
	case "version":
		fmt.Fprintf(stdout, "%s dev\n", binaryName)
		return 0
	case "serve":
		f, err := parseServeFlags(args[1:])
		if err != nil {
			fmt.Fprintln(stderr, "probe_flags_rejected")
			return 1
		}
		if f.probe {
			if options.ProbeCapability == nil {
				fmt.Fprintln(stderr, "phase0_probe_rejected")
				return 1
			}
			configPath := options.ConfigPath
			if configPath == "" {
				configPath = envOrDefault("CONFIG_PATH", "./config.yaml")
			}
			cfg, e := config.Load(configPath)
			if e != nil {
				fmt.Fprintln(stderr, "phase0_probe_rejected")
				return 1
			}
			listen := ""
			if options.Listener != nil {
				listen = options.Listener.Addr().String()
			} else {
				listen, e = loopbackAddress(os.LookupEnv)
			}
			if e != nil {
				fmt.Fprintln(stderr, "phase0_probe_rejected")
				return 1
			}
			dataDir := options.DataDir
			if dataDir == "" {
				dataDir = os.Getenv("DATA_DIR")
			}
			err = phase0.ServeProbe(ctx, phase0.ProbeServeOptions{Capability: options.ProbeCapability, Listen: listen, DataDir: dataDir, StartupIDFile: f.startupIDFile, ControllerID: os.Getenv("CODEX_PROXY_PHASE0_CONTROLLER"), Mode: os.Getenv("CODEX_PROXY_PHASE0_MODE"), Origin: cfg.Anthropic.BaseURL, NoRefresh: f.noRefresh, Config: cfg})
			if err != nil {
				fmt.Fprintln(stderr, "phase0_probe_rejected")
				return 1
			}
			return 0
		}
		if err := serve(ctx, options, stderr); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return 1
		}
		return 0
	case "auth":
		return runAuth(ctx, args[1:], stdout, stderr, options)
	case "keys":
		return runKeys(ctx, args[1:], stdout, stderr, options)
	case "usage":
		return runUsage(ctx, args[1:], stdout, stderr, options)
	case "subscriptions":
		return runSubscriptions(ctx, args[1:], stdout, stderr, options)
	case "data":
		return runData(ctx, args[1:], stdout, stderr, options)
	default:
		if futureCommands[args[0]] {
			fmt.Fprintf(stderr, "%s: not implemented\n", args[0])
			return 2
		}
		fmt.Fprintf(stderr, "%s: unknown command\n", binaryName)
		return 2
	}
}

// lifecycleTrace, when set by package tests, receives each composition and
// shutdown step name in order. Production never sets it.
var lifecycleTrace func(step string)

// embeddedPolicy is the compatibility policy source; package tests replace
// it to prove an invalid or pending artifact never reaches the data
// directory or a listener.
var embeddedPolicy = transition.EmbeddedPolicy

func trace(step string) {
	if lifecycleTrace != nil {
		lifecycleTrace(step)
	}
}

// Fixed, value-free startup failures of the composed runtime.
var (
	errCompatibilityArtifactInvalid = errors.New("legacy_compatibility_artifact_invalid")
	errCompatibilityPending         = errors.New("legacy_compatibility_pending")
)

const (
	serverShutdownTimeout      = 10 * time.Second
	coordinatorShutdownTimeout = 5 * time.Second
)

// cleanupStack runs registered shutdown steps once, in reverse registration
// order, on every exit path including a panic.
type cleanupStack []func()

func (s *cleanupStack) push(fn func()) { *s = append(*s, fn) }

func (s *cleanupStack) run() {
	for i := len(*s) - 1; i >= 0; i-- {
		fn := (*s)[i]
		(*s)[i] = nil
		if fn != nil {
			fn()
		}
	}
	*s = nil
}

// serve composes the runtime. Construction order: configuration and the
// compatibility policy (no data directory is touched when either is
// invalid); the exclusive data-directory lock; SQLite; the strict gateway
// signature key; diagnostics; credentials, catalogue, and Codex clients;
// the fixed Anthropic transport; capacity pools; registry, surface, adapters,
// coordinator, and gateway; readiness; then the listener, and only after a
// successful bind the startup ID and the server.
//
// Shutdown order is the reverse: stop intake (the server closes its
// listener and idle connections) while active request contexts are
// canceled, stop the coordinator (zeroing session state and keys), stop the
// catalogue subscription and background lifecycle, close both transports,
// close diagnostics and SQLite, and release the data-directory lock last.
func serve(ctx context.Context, options Options, stderr io.Writer) (err error) {
	configPath := options.ConfigPath
	if configPath == "" {
		configPath = envOrDefault("CONFIG_PATH", "./config.yaml")
	}
	dataDir := options.DataDir
	if dataDir == "" {
		dataDir = envOrDefault("DATA_DIR", "./data")
	}
	listenAddress := ""
	if options.Listener == nil {
		listenAddress, err = loopbackAddress(os.LookupEnv)
		if err != nil {
			return err
		}
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	cfg, err = config.ApplyEnvironment(cfg, os.LookupEnv)
	if err != nil {
		return err
	}
	// Normal serve requires a valid, non-pending compatibility policy; the
	// phase 0 probe is the only pending exception and never reaches here.
	policy, err := embeddedPolicy()
	if err != nil || !policy.Valid() {
		return errCompatibilityArtifactInvalid
	}
	if policy.State() == transition.LegacyStatePending {
		return errCompatibilityPending
	}
	settings, err := parseRuntimeSettings(cfg)
	if err != nil {
		return err
	}
	anthropicOptions, err := anthropictransport.OptionsFromConfig(cfg.Anthropic)
	if err != nil {
		return errors.New("anthropic transport configuration invalid")
	}
	anthropicOptions.CountMaxConcurrency = cfg.Settings.CountRequestSlots
	trace("config")

	var cleanup cleanupStack
	defer cleanup.run()

	// The lock is taken before the data directory, its keys, SQLite files,
	// or logs are inspected, and held for the whole runtime lifetime.
	lock, err := store.LockDataDir(ctx, dataDir)
	if err != nil {
		return err
	}
	cleanup.push(func() { lock.Release(); trace("lock_release") })
	trace("lock")

	database, err := openStore(options)
	if err != nil {
		return err
	}
	cleanup.push(func() { closeStore(database, options); trace("store_close") })
	trace("store")

	// The strict loader fails closed: the gateway never emits an unmarked
	// Codex thinking block, and pinned routes share the same key.
	signature, err := translate.LoadGatewaySignatureKey(dataDir, os.Getenv("SIGNATURE_KEY"))
	if err != nil {
		return err
	}
	signatureKey := signature.Key
	cleanup.push(func() { clear(signatureKey) })
	trace("signature_key")

	diagnosticReporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: cfg.Settings.ErrorDiagnosticsEnabled,
		Retention: settings.diagnosticRetention, MaxBytes: cfg.Settings.ErrorDiagnosticsMaxBytes,
		SentryDSN: os.Getenv("SENTRY_DSN"), SentryEnvironment: os.Getenv("SENTRY_ENVIRONMENT"), SentryRelease: os.Getenv("SENTRY_RELEASE"),
	})
	if err != nil {
		return err
	}
	cleanup.push(func() {
		closeContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = diagnosticReporter.Close(closeContext)
		trace("diagnostics_close")
	})
	runtimeLog := newRuntimeLogger(stderr, diagnosticReporter)
	warn := runtimeLog.warning
	prune := options.RetentionPrune
	if prune == nil {
		prune = meter.NewRecorder(database, meter.RecorderOptions{}).Prune
	}
	retentionTimeout := positiveOrDefault(options.RetentionTimeout, defaultRetentionTimeout)
	pruneRetention(ctx, retentionTimeout, settings.retention, prune, warn)
	if ctx.Err() != nil {
		return nil
	}
	credentialStore, err := credentials.Open(ctx, database, dataDir)
	if err != nil {
		return err
	}
	statuses := health.NewRegistry()
	credentialStatuses, err := credentialStore.Statuses(ctx)
	if err != nil {
		return err
	}
	for _, status := range credentialStatuses {
		if err := statuses.Set(string(status.Subscription), status.Status, status.Plan); err != nil {
			return err
		}
	}
	catalog, err := codex.NewCatalog(ctx, database)
	if err != nil {
		return err
	}
	refresher := oauth.New(credentialStore, options.HTTPClient, options.OAuthEndpoint)
	lifecycleClients := make(map[credentials.Subscription]codex.CatalogRefresher, len(cfg.Subscriptions))
	runtimeClients := make(map[credentials.Subscription]*codex.Client, len(cfg.Subscriptions))
	var providedClient *http.Client
	for _, subscriptionConfig := range cfg.Subscriptions {
		subscription := credentials.Subscription(subscriptionConfig.Name)
		upstreamClient := options.UpstreamClients[subscription]
		if upstreamClient != nil {
			if providedClient != nil && providedClient == upstreamClient {
				return errors.New("subscriptions must not share an HTTP client")
			}
			providedClient = upstreamClient
		}
		client, err := codex.NewClient(subscription, refresher, codex.ClientOptions{HTTPClient: upstreamClient, Catalog: catalog, Health: statuses, ClientVersion: cfg.Settings.CodexClientVersion})
		if err != nil {
			return err
		}
		lifecycleClients[subscription] = client
		runtimeClients[subscription] = client
	}
	// The native client is fully independent of the Codex clients: its own
	// fixed-origin transport, no proxy, cookies, or credential bag.
	var anthropicClient *anthropictransport.Client
	if options.AnthropicOrigin != "" {
		anthropicClient, err = anthropictransport.NewLoopbackClient(options.AnthropicOrigin, anthropicOptions)
	} else {
		anthropicClient, err = anthropictransport.NewClient(anthropicOptions)
	}
	if err != nil {
		return errors.New("anthropic transport unavailable")
	}
	cleanup.push(func() {
		anthropicClient.CloseIdleConnections()
		for _, client := range runtimeClients {
			client.CloseIdleConnections()
		}
		trace("transports_close")
	})
	trace("transports")

	lifecycle, err := codex.NewLifecycle(credentialStore, statuses, lifecycleClients, codex.LifecycleOptions{
		KeepaliveInterval: settings.keepalive,
		ModelsRefresh:     settings.modelsRefresh,
		Warn:              warn,
	})
	if err != nil {
		return err
	}
	runtimeContext, stopRuntime := context.WithCancel(ctx)
	lifecycleDone := make(chan error, 1)
	retentionDone := make(chan struct{})
	backgroundStarted := false
	var lifecycleErr error
	cleanup.push(func() {
		stopRuntime()
		if backgroundStarted {
			lifecycleErr = <-lifecycleDone
			<-retentionDone
		}
		trace("background_stop")
	})
	if err := lifecycle.Boot(runtimeContext); err != nil {
		return err
	}

	routes, err := router.New(router.Options{
		Config:  cfg,
		Catalog: catalog.Models,
		AuthStatus: func(subscription credentials.Subscription) string {
			for _, status := range statuses.All() {
				if status.Name == string(subscription) {
					return status.Status
				}
			}
			return "unknown"
		},
	})
	if err != nil {
		return err
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		return err
	}
	sigStore, err := translate.NewSigStore(settings.affinityTTL, translate.SigStoreOptions{})
	if err != nil {
		return err
	}
	recorder := meter.NewRecorder(database, meter.RecorderOptions{Warn: warn})
	// One limiter holds the one normal pool per Codex subscription: Codex
	// inference and the Codex-source summary share it.
	limiter := meter.NewLimiter(meter.LimiterOptions{})
	pools := newProviderPools(cfg)
	trace("pools")

	streamers := make(map[credentials.Subscription]surface.StreamResponses, len(runtimeClients))
	for subscription, client := range runtimeClients {
		client := client
		streamers[subscription] = func(requestContext context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
			return client.StreamResponses(requestContext, request)
		}
	}
	anthropicSurface, err := surface.New(surface.Dependencies{
		Config: cfg, Catalog: catalog.Models, Router: routes, Clients: streamers,
		Limiter: limiter, Limits: limits, Recorder: recorder,
		SigStore: sigStore, SignatureKey: signatureKey,
		Scale:            translate.NewScaleDiagnostics(func() { warn("one_million_usage_scaling_skipped") }),
		RegistryRejected: runtimeLog.registryRejected,
	})
	if err != nil {
		return err
	}
	// The gateway and the Codex adapter share the surface's registry, so the
	// immutable local catalogue exists and is counted once; it follows
	// every catalogue publication in version order.
	registry := anthropicSurface.Registry()
	stopFollowing, err := registry.Follow(catalog, func(err error) {
		runtimeLog.registryRejected(modelregistry.RejectionCode(err))
	})
	if err != nil {
		if stopFollowing != nil {
			stopFollowing()
		}
		return err
	}
	cleanup.push(func() { stopFollowing(); trace("registry_stop") })
	trace("registry")

	native, err := anthropictransport.NewNativeWithOptions(anthropicClient, pools.discovery, pools.native, anthropictransport.NativeOptions{
		Count:                  pools.count,
		Usage:                  nativeUsageReporter(recorder),
		Dispatch:               nativeDispatchReporter,
		SummaryMaxOutputTokens: cfg.Handoff.MaxOutputTokens,
	})
	if err != nil {
		return err
	}
	codexAdapter, err := surface.NewCodexAdapter(anthropicSurface, codexUsageReporter(recorder))
	if err != nil {
		return err
	}
	anchorKey, err := transition.NewAnchorKey(rand.Reader)
	if err != nil {
		return errors.New("transition key unavailable")
	}
	coordinator, err := transition.NewSessionCoordinator(transition.CoordinatorConfig{
		Stateless: transition.NewStateless(policy, signatureKey),
		Policy:    policy,
		MarkerKey: signatureKey,
		AnchorKey: anchorKey,
		Summaries: map[provider.Kind]transition.SummaryGenerator{
			provider.KindAnthropic: native.Summary,
			provider.KindOpenAI:    surface.NewCodexSummaryGenerator(anthropicSurface),
		},
		Handoff:            pools.handoff,
		RecordSummaryUsage: handoffUsageRecorder(recorder),
		OnHandoff:          recordHandoffDiagnostics,
		OnTerminal:         recordTerminalDiagnostics,
		Limits:             settings.coordinator,
		HandoffDisabled:    !cfg.Handoff.Enabled,
	})
	if err != nil {
		anchorKey.Zero()
		return err
	}
	cleanup.push(func() {
		closeContext, cancel := context.WithTimeout(context.Background(), coordinatorShutdownTimeout)
		defer cancel()
		if coordinator.Close(closeContext) != nil {
			warn("transition_coordinator_close_timeout")
		}
		trace("coordinator_close")
	})
	gatewayHandler, err := gateway.New(gateway.Config{
		Registry: registry, Coordinator: coordinator,
		Native: native.Adapter, Codex: codexAdapter,
		Discovery: native.Models, Detail: attributedDetail{inner: native.Models},
		NativeCounter: attributedCounter{inner: native.Counter}, CodexCounter: surface.NewCodexCounter(anthropicSurface),
		NativeHeaders: anthropictransport.NewNativeHeaderView,
		Body:          httpserver.BodyFromContext,
		ClientKeyID: func(requestContext context.Context) (string, bool) {
			record, ok := httpserver.ClientKeyFromContext(requestContext)
			if !ok || record == nil {
				return "", false
			}
			return record.ID, record.ID != ""
		},
		RequestID:               httpserver.RequestIDFromContext,
		RegisterPanicTerminator: httpserver.RegisterPanicTerminator,
		Diagnose:                func(_ context.Context, code string) { runtimeLog.code(code) },
		MaxModelListBytes:       int(cfg.Anthropic.DiscoveryMaxResponseBytes),
	})
	if err != nil {
		return err
	}
	trace("gateway")
	keys := clientkeys.New(database)
	readiness, err := health.NewReadiness(localReadinessChecks(database, gatewayHandler, anthropicClient))
	if err != nil {
		return err
	}
	trace("readiness")

	listener, _, err := bindLoopback(options.Listener, listenAddress)
	if err != nil {
		return err
	}
	// Closing is idempotent: the server closes the listener on a normal
	// stop, and this closes it on any earlier exit, including a panic.
	cleanup.push(func() { _ = listener.Close() })
	trace("listen")
	// The startup ID exists only once the listener is bound.
	runtimeEvidence, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) {
		return limiter.RPMSnapshot(credentials.Pro, limits)
	})
	if err != nil {
		return err
	}
	trace("startup_id")

	backgroundStarted = true
	go func() { lifecycleDone <- lifecycle.Run(runtimeContext) }()
	go func() {
		defer close(retentionDone)
		runRetention(runtimeContext, positiveOrDefault(options.RetentionInterval, defaultRetentionInterval), retentionTimeout, settings.retention, prune, warn)
	}()
	handler := httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: keys, Anthropic: anthropicSurface, Gateway: gatewayHandler, Recorder: recorder,
		RuntimeEvidence: runtimeEvidence, BreakerSnapshot: routes.BreakerSnapshot, BreakerTargets: configuredTargets(cfg),
		RequestComplete: runtimeLog.request,
		ProtectedSlots:  cfg.Settings.ProtectedRequestSlots,
		// F-203: counts hold at most count_request_slots protected slots and
		// may queue; the waiter cap keeps the inbound reserve that validation
		// guarantees: 128 - 12 - 2 - 4 = 110 waiters at the defaults, enough
		// for the 86-count /context burst seen live (86 - 8 = 78 waiters).
		CountSlots:   cfg.Settings.CountRequestSlots,
		CountWaiters: cfg.Settings.MaxInboundConnections - cfg.Settings.ProtectedRequestSlots - cfg.Anthropic.DiscoveryMaxConcurrency - 4,
		Readiness:    readiness,
	})
	inflight := &inflightRequests{}
	trace("serve")
	serveErr := httpserver.ServeWithOptions(runtimeContext, listener, cancelOnShutdown(runtimeContext, inflight, handler), serverShutdownTimeout, httpserver.ServeOptions{
		MaxInboundConnections: cfg.Settings.MaxInboundConnections,
		ServerErrors:          runtimeLog.serverError,
	})
	// On every return path, including the server stopping on its own (a
	// permanent accept error) while ctx is live: stop intake, cancel every
	// active request, and wait (bounded) for the handlers to return before
	// the coordinator, transports, SQLite, or the lock are torn down.
	stopRuntime()
	_ = listener.Close()
	trace("intake_stop")
	if !inflight.wait(serverShutdownTimeout) {
		warn("request_drain_timeout")
	}
	trace("requests_drained")
	cleanup.run()
	if serveErr != nil {
		return serveErr
	}
	return lifecycleErr
}

// inflightRequests counts running handlers so shutdown can drain them
// before tearing down what they use.
type inflightRequests struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

func (f *inflightRequests) enter() {
	f.mu.Lock()
	f.active++
	f.mu.Unlock()
}

func (f *inflightRequests) exit() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active--
	if f.active == 0 && f.idle != nil {
		close(f.idle)
		f.idle = nil
	}
}

// wait reports whether every handler returned within timeout.
func (f *inflightRequests) wait(timeout time.Duration) bool {
	f.mu.Lock()
	if f.active == 0 {
		f.mu.Unlock()
		return true
	}
	if f.idle == nil {
		f.idle = make(chan struct{})
	}
	idle := f.idle
	f.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}

// cancelOnShutdown ties every request context to the runtime context, so
// shutdown cancels active requests at once while the server stops intake,
// instead of letting a long stream hold the bounded grace period. It also
// counts the handler as in flight until it returns.
func cancelOnShutdown(runtimeContext context.Context, inflight *inflightRequests, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inflight.enter()
		defer inflight.exit()
		requestContext, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(runtimeContext, cancel)
		defer stop()
		next.ServeHTTP(w, r.WithContext(requestContext))
	})
}

// runtimeSettings are the parsed durations and limits of one configuration.
type runtimeSettings struct {
	retention           meter.Retention
	diagnosticRetention time.Duration
	keepalive           time.Duration
	modelsRefresh       time.Duration
	affinityTTL         time.Duration
	coordinator         transition.Limits
}

func parseRuntimeSettings(cfg config.Config) (runtimeSettings, error) {
	var out runtimeSettings
	usageRetention, err := config.ParseDuration(cfg.Settings.UsageRetention)
	if err != nil {
		return out, fmt.Errorf("usage retention: %w", err)
	}
	logRetention, err := config.ParseDuration(cfg.Settings.LogRetention)
	if err != nil {
		return out, fmt.Errorf("log retention: %w", err)
	}
	out.diagnosticRetention, err = config.ParseDuration(cfg.Settings.ErrorDiagnosticsRetention)
	if err != nil {
		return out, fmt.Errorf("error diagnostics retention: %w", err)
	}
	out.retention = meter.Retention{Usage: usageRetention, RequestLog: logRetention}
	out.keepalive, err = config.ParseDuration(cfg.Settings.KeepaliveInterval)
	if err != nil {
		return out, fmt.Errorf("keepalive interval: %w", err)
	}
	out.modelsRefresh, err = config.ParseDuration(cfg.Settings.ModelsRefresh)
	if err != nil {
		return out, fmt.Errorf("models refresh: %w", err)
	}
	out.affinityTTL = 30 * time.Minute
	if cfg.Settings.AffinityIdleTTL != "" {
		out.affinityTTL, err = config.ParseDuration(cfg.Settings.AffinityIdleTTL)
		if err != nil || out.affinityTTL <= 0 {
			return out, errors.New("affinity idle TTL must be positive")
		}
	}
	summaryTimeout, err := time.ParseDuration(cfg.Handoff.Timeout)
	if err != nil || summaryTimeout <= 0 {
		return out, errors.New("handoff timeout must be positive")
	}
	idleTTL, err := time.ParseDuration(cfg.Handoff.IdleTTL)
	if err != nil || idleTTL <= 0 {
		return out, errors.New("handoff idle TTL must be positive")
	}
	requestBytes := cfg.Settings.MaxRequestBody + cfg.Handoff.MaxMutationOverheadBytes
	if cfg.Settings.MaxRequestBody <= 0 || cfg.Handoff.MaxMutationOverheadBytes <= 0 || requestBytes > math.MaxInt32 ||
		cfg.Handoff.MaxSummaryResponseBytes > math.MaxInt32 || cfg.Handoff.MaxSummaryContentBytes > math.MaxInt32 {
		return out, errors.New("handoff byte limits invalid")
	}
	out.coordinator = transition.Limits{
		MaxEntries: cfg.Handoff.MaxEntries, MaxBytes: cfg.Handoff.MaxTotalBytes, TTL: idleTTL,
		MaxWaiters:              cfg.Handoff.MaxWaitersPerSession,
		MaxRequestBytes:         int(requestBytes),
		MaxSummaryResponseBytes: int(cfg.Handoff.MaxSummaryResponseBytes),
		MaxSummaryContentBytes:  int(cfg.Handoff.MaxSummaryContentBytes),
		SummaryTimeout:          summaryTimeout,
	}
	return out, nil
}

// capacityPool is one non-blocking provider capacity semaphore. Exhaustion
// is answered at once (a local 429, a local-only catalogue, or a fail-open
// handoff) rather than queued; each token releases exactly once.
type capacityPool struct {
	slots chan struct{}
}

func newCapacityPool(size int) *capacityPool {
	if size < 1 {
		size = 1
	}
	return &capacityPool{slots: make(chan struct{}, size)}
}

func (p *capacityPool) Acquire(ctx context.Context) (provider.CapacityToken, provider.CapacityResult) {
	if ctx == nil || ctx.Err() != nil {
		return nil, provider.CapacityCanceled
	}
	select {
	case p.slots <- struct{}{}:
		return &capacityToken{pool: p}, provider.CapacityAcquired
	default:
		return nil, provider.CapacityExhausted
	}
}

// inUse reports the currently held tokens (tests and diagnostics only).
func (p *capacityPool) inUse() int { return len(p.slots) }

type capacityToken struct {
	pool *capacityPool
	once sync.Once
}

func (t *capacityToken) Release() {
	t.once.Do(func() { <-t.pool.slots })
}

// providerPools are the shared capacity pools: exactly one normal native
// pool (native inference, native model detail, and the Anthropic-source
// summary), native count's own pool (settings.count_request_slots, F-203: a
// /context burst never takes native inference capacity), a dedicated
// discovery pool, and the global handoff-generation semaphore. The one normal
// pool per Codex subscription is the shared meter limiter.
type providerPools struct {
	native, count, discovery, handoff *capacityPool
}

func newProviderPools(cfg config.Config) providerPools {
	return providerPools{
		native:    newCapacityPool(cfg.Anthropic.MaxConcurrency),
		count:     newCapacityPool(cfg.Settings.CountRequestSlots),
		discovery: newCapacityPool(cfg.Anthropic.DiscoveryMaxConcurrency),
		handoff:   newCapacityPool(cfg.Handoff.MaxConcurrency),
	}
}

// localReadinessChecks are the closed local dependencies behind GET /ready.
// None probes a provider or an incoming credential.
func localReadinessChecks(database *store.Store, dispatcher http.Handler, client *anthropictransport.Client) map[health.Component]health.Check {
	return map[health.Component]health.Check{
		health.ComponentStorage: func(ctx context.Context) bool {
			return database != nil && database.PingContext(ctx) == nil
		},
		// Configuration is validated before the listener exists; an invalid
		// configuration never produces a listening process.
		health.ComponentConfiguration: func(context.Context) bool { return true },
		health.ComponentClientKeys: func(ctx context.Context) bool {
			if database == nil {
				return false
			}
			var one int
			err := database.QueryRowContext(ctx, `SELECT 1 FROM api_keys LIMIT 1`).Scan(&one)
			return err == nil || errors.Is(err, sql.ErrNoRows)
		},
		health.ComponentDispatcher:         func(context.Context) bool { return dispatcher != nil },
		health.ComponentAnthropicTransport: func(context.Context) bool { return client != nil },
	}
}

// ---- provider-aware metering ----

// clientIdentity returns the authenticated local client identity that every
// usage row, including a handoff row, inherits.
func clientIdentity(ctx context.Context) (*clientkeys.Record, bool) {
	record, ok := httpserver.ClientKeyFromContext(ctx)
	return record, ok && record != nil
}

func providerUsage(usage provider.UsageObservation) canonical.ProviderUsage {
	return canonical.ProviderUsage{
		InputTokens: usage.Input, OutputTokens: usage.Output,
		CacheReadTokens: usage.CacheRead, CacheWriteTokens: usage.CacheWrite, ReasoningTokens: usage.Reasoning,
	}
}

// usageRow builds one provider-aware usage row; nothing is left for the
// legacy Codex normalization to infer.
func usageRow(ctx context.Context, requestID string, binding provider.Binding, usage provider.UsageObservation, kind meter.RequestKind, parent *string) (meter.UsageRow, bool) {
	record, ok := clientIdentity(ctx)
	if !ok || requestID == "" || !binding.Valid() || !usage.Valid() {
		return meter.UsageRow{}, false
	}
	return meter.UsageRow{
		RequestID: requestID, User: record.User, Device: record.Device, Application: record.Application,
		Surface: meter.SurfaceAnthropic, Subscription: binding.Subscription,
		RequestedModel: binding.RequestedModel, ActualModel: binding.ActualModel,
		ProviderUsage: providerUsage(usage), TTFTMillis: usage.TTFTMillis, Status: usage.Status,
		Provider: meter.Provider(binding.Provider), AccountRoute: meter.AccountRoute(binding.AccountRoute),
		RequestKind: kind, ParentRequestID: parent,
	}, true
}

// recordDetached writes one row on a context that survives client
// cancellation but is bounded, as every optional meter write is.
func recordDetached(ctx context.Context, recorder *meter.Recorder, row meter.UsageRow) bool {
	recordContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	return recorder.RecordUsage(recordContext, row)
}

var errUsageNotRecorded = errors.New("usage_not_recorded")

// nativeUsageReporter records one native inference row under the request's
// own ID: provider anthropic, route active-oauth, no Codex subscription.
func nativeUsageReporter(recorder *meter.Recorder) anthropictransport.UsageReporter {
	return func(ctx context.Context, binding provider.Binding, usage provider.UsageObservation) error {
		requestID, _ := httpserver.RequestIDFromContext(ctx)
		row, ok := usageRow(ctx, requestID, binding, usage, meter.KindInference, nil)
		if !ok || !recordDetached(ctx, recorder, row) {
			return errUsageNotRecorded
		}
		return nil
	}
}

// codexUsageReporter records one unpinned Codex inference row under the
// request (or retried-attempt) ID with explicit openai/<subscription>.
func codexUsageReporter(recorder *meter.Recorder) surface.CodexUsageReporter {
	return func(ctx context.Context, usageRequestID string, binding provider.Binding, usage provider.UsageObservation) error {
		row, ok := usageRow(ctx, usageRequestID, binding, usage, meter.KindInference, nil)
		if !ok || !recordDetached(ctx, recorder, row) {
			return errUsageNotRecorded
		}
		return nil
	}
}

// handoffUsageRecorder records one summary call as its own handoff row: a
// fresh internal request ID, the committed source binding that generated
// it (provider, route, subscription, requested and actual model), the
// initiating target request as parent, and the target's client identity.
func handoffUsageRecorder(recorder *meter.Recorder) func(context.Context, transition.SummaryUsage) {
	return func(ctx context.Context, summary transition.SummaryUsage) {
		if summary.ParentRequestID == "" {
			return
		}
		parent := summary.ParentRequestID
		row, ok := usageRow(ctx, httpserver.NewRequestID(), summary.Source, summary.Usage, meter.KindHandoff, &parent)
		if ok {
			recordDetached(ctx, recorder, row)
		}
	}
}

// nativeDispatchReporter moves the native adapter's value-free dispatch
// report into the request audit: a dispatched request is attributed to
// anthropic/active-oauth, a local failure before dispatch is not.
func nativeDispatchReporter(ctx context.Context, report anthropictransport.DispatchReport) {
	if report.Dispatched {
		httpserver.SetRequestAttribution(ctx, report.Binding)
	}
	commit := diagnostics.CommitPrecommit
	if report.Committed {
		commit = diagnostics.CommitCommitted
	}
	httpserver.SetRequestDispatch(ctx, httpserver.RequestDispatch{
		UpstreamRequestID: report.UpstreamRequestID,
		CommitState:       commit,
		TransportOutcome:  diagnostics.TransportOutcome(report.Transport),
		ObserverOutcome:   diagnostics.ObserverOutcome(report.Observer),
		Upstream:          report.Upstream,
		CacheReadTokens:   report.CacheRead,
		CacheWriteTokens:  report.CacheWrite,
	})
}

// attributedCounter attributes a native token count that acquired native
// capacity, and therefore went to Anthropic, to anthropic/active-oauth in
// the request log. A local failure before acquisition stays unattributed.
type attributedCounter struct{ inner gateway.ProviderCounter }

func (c attributedCounter) Count(ctx context.Context, w http.ResponseWriter, r *http.Request,
	body provider.BodyView, target transition.Target, selection *modelregistry.Selection) provider.RelayResult {
	res := c.inner.Count(ctx, w, r, body, target, selection)
	attributeNativeRelay(ctx, target.RequestedModel, res)
	return res
}

// attributedDetail does the same for a native model-detail relay.
type attributedDetail struct{ inner gateway.NativeModelDetail }

func (d attributedDetail) ServeDetail(ctx context.Context, w http.ResponseWriter, r *http.Request, model string) provider.RelayResult {
	res := d.inner.ServeDetail(ctx, w, r, model)
	attributeNativeRelay(ctx, model, res)
	return res
}

func attributeNativeRelay(ctx context.Context, model string, res provider.RelayResult) {
	if res.Capacity != provider.CapacityAcquired {
		return
	}
	httpserver.SetRequestAttribution(ctx, provider.Binding{Provider: provider.KindAnthropic,
		RequestedModel: model, ActualModel: model, AccountRoute: provider.RouteActiveOAuth})
	report := httpserver.RequestDispatch{
		Upstream: res.Outcome != provider.RelayLocalError && res.Status >= 100,
	}
	switch res.Outcome {
	case provider.RelayComplete:
		report.TransportOutcome = diagnostics.TransportComplete
		if res.Status < 200 || res.Status > 299 {
			report.TransportOutcome = diagnostics.TransportUpstreamError
		}
	case provider.RelayStreamFailure:
		report.TransportOutcome = diagnostics.TransportStreamError
	case provider.RelayClientCanceled:
		report.TransportOutcome = diagnostics.TransportClientCanceled
	case provider.RelayDownstreamStall:
		report.TransportOutcome = diagnostics.TransportDownstreamStall
	case provider.RelayLocalError:
		report.TransportOutcome = diagnostics.TransportConnectError
	}
	httpserver.SetRequestDispatch(ctx, report)
}

func recordHandoffDiagnostics(ctx context.Context, report transition.HandoffReport) {
	if direction, outcome, failure, ok := gateway.HandoffDiagnostics(report); ok {
		httpserver.SetRequestHandoff(ctx, direction, outcome, failure)
	}
}

func recordTerminalDiagnostics(ctx context.Context, event transition.TerminalEvent) {
	if outcome, committed, ok := gateway.TerminalTransport(event); ok {
		httpserver.SetRequestTerminal(ctx, outcome, committed)
	}
}

func configuredTargets(cfg config.Config) []router.TargetID {
	seen := make(map[router.TargetID]struct{})
	for _, alias := range cfg.Aliases {
		for _, configured := range alias.Targets {
			target, err := router.ParseTarget(configured.Target, cfg.ModelNamespaceSeparator)
			if err == nil {
				seen[target.ID(cfg.ModelNamespaceSeparator)] = struct{}{}
			}
		}
	}
	targets := make([]router.TargetID, 0, len(seen))
	for target := range seen {
		targets = append(targets, target)
	}
	slices.Sort(targets)
	return targets
}

func runAuth(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: codex-proxy auth <import|status|probe>")
		return 2
	}
	switch args[0] {
	case "import":
		flags := flag.NewFlagSet("auth import", flag.ContinueOnError)
		flags.SetOutput(stderr)
		subscription := flags.String("subscription", "", "pro or enterprise")
		authFile := flags.String("auth-file", "", "source auth file")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || !validSubscription(*subscription) || *authFile == "" {
			fmt.Fprintln(stderr, "usage: codex-proxy auth import --subscription <pro|enterprise> --auth-file <path>")
			return 2
		}
		database, manager, err := openCredentialStore(ctx, options)
		if err != nil {
			fmt.Fprintf(stderr, "auth import: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		status, err := manager.ImportFile(ctx, credentials.Subscription(*subscription), *authFile)
		if err != nil {
			fmt.Fprintf(stderr, "auth import: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "subscription=%s status=%s plan=%s generation=%d account=%s...\n",
			status.Subscription, status.Status, masked(status.Plan), status.Generation, masked(status.AccountFingerprint))
		return 0
	case "status":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "usage: codex-proxy auth status")
			return 2
		}
		database, manager, err := openCredentialStore(ctx, options)
		if err != nil {
			fmt.Fprintf(stderr, "auth status: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		statuses, err := manager.Statuses(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "auth status: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "subscription\tstatus\tplan\tgeneration\taccount")
		for _, status := range statuses {
			account := "-"
			if status.AccountFingerprint != "" {
				account = status.AccountFingerprint + "..."
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%d\t%s\n", status.Subscription, status.Status, masked(status.Plan), status.Generation, account)
		}
		return 0
	case "probe":
		flags := flag.NewFlagSet("auth probe", flag.ContinueOnError)
		flags.SetOutput(stderr)
		subscription := flags.String("subscription", "", "pro or enterprise")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || !validSubscription(*subscription) {
			fmt.Fprintln(stderr, "usage: codex-proxy auth probe --subscription <pro|enterprise>")
			return 2
		}
		database, manager, err := openCredentialStore(ctx, options)
		if err != nil {
			fmt.Fprintf(stderr, "auth probe: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		credential, err := oauth.New(manager, options.HTTPClient, options.OAuthEndpoint).Refresh(ctx, credentials.Subscription(*subscription))
		if err != nil {
			fmt.Fprintf(stderr, "auth probe: %v\n", err)
			return 1
		}
		defer credential.Destroy()
		fmt.Fprintf(stdout, "subscription=%s status=%s plan=%s generation=%d\n",
			credential.Subscription, credential.Status, masked(credential.Plan), credential.Generation)
		return 0
	default:
		fmt.Fprintln(stderr, "usage: codex-proxy auth <import|status|probe>")
		return 2
	}
}

func runKeys(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: codex-proxy keys <issue|list|revoke>")
		return 2
	}
	switch args[0] {
	case "issue":
		flags := flag.NewFlagSet("keys issue", flag.ContinueOnError)
		flags.SetOutput(stderr)
		user := flags.String("user", "", "user identity")
		device := flags.String("device", "", "device identity")
		application := flags.String("application", "", "application identity")
		label := flags.String("label", "", "optional label")
		pin := flags.String("pin-subscription", "", "optional subscription metadata")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *user == "" || *device == "" || *application == "" || (*pin != "" && !validSubscription(*pin)) {
			fmt.Fprintln(stderr, "usage: codex-proxy keys issue --user <name> --device <name> --application <name> [--label <label>] [--pin-subscription <pro|enterprise>]")
			return 2
		}
		database, err := openStore(options)
		if err != nil {
			fmt.Fprintf(stderr, "keys issue: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		issued, err := clientkeys.New(database).Issue(ctx, clientkeys.Attributes{
			User: *user, Device: *device, Application: *application, Label: *label, PinSubscription: *pin,
		})
		if err != nil {
			fmt.Fprintf(stderr, "keys issue: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "key=%s\nid=%s\nprefix=%s\n", issued.Plaintext, issued.ID, issued.Prefix)
		return 0
	case "list":
		if len(args) != 1 {
			fmt.Fprintln(stderr, "usage: codex-proxy keys list")
			return 2
		}
		database, err := openStore(options)
		if err != nil {
			fmt.Fprintf(stderr, "keys list: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		records, err := clientkeys.New(database).List(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "keys list: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "id\tprefix\tuser\tdevice\tapplication\tlabel\tpin\tstatus")
		for _, record := range records {
			status := "active"
			if record.RevokedAt != "" {
				status = "revoked"
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				record.ID, record.Prefix, record.User, record.Device, record.Application,
				record.Label, masked(record.PinSubscription), status)
		}
		return 0
	case "revoke":
		flags := flag.NewFlagSet("keys revoke", flag.ContinueOnError)
		flags.SetOutput(stderr)
		id := flags.String("id", "", "key id")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *id == "" {
			fmt.Fprintln(stderr, "usage: codex-proxy keys revoke --id <id>")
			return 2
		}
		database, err := openStore(options)
		if err != nil {
			fmt.Fprintf(stderr, "keys revoke: %v\n", err)
			return 1
		}
		defer closeStore(database, options)
		if err := clientkeys.New(database).Revoke(ctx, *id); err != nil {
			fmt.Fprintf(stderr, "keys revoke: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "id=%s status=revoked\n", *id)
		return 0
	default:
		fmt.Fprintln(stderr, "usage: codex-proxy keys <issue|list|revoke>")
		return 2
	}
}

// usageSummaryHeader is the exact provider-aware usage summary header.
const usageSummaryHeader = "PROVIDER  ACCOUNT_ROUTE  KIND  MODEL  REQUESTS  INPUT  OUTPUT  CACHE_READ  CACHE_WRITE  REASONING  CACHE_HIT_RATIO"

func runUsage(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	if len(args) != 1 || args[0] != "summary" {
		fmt.Fprintln(stderr, "usage: codex-proxy usage summary")
		return 2
	}
	database, err := openStore(options)
	if err != nil {
		fmt.Fprintln(stderr, "usage summary: usage summary unavailable")
		return 1
	}
	defer closeStore(database, options)
	rows, err := meter.NewRecorder(database, meter.RecorderOptions{}).ProviderUsageSummary(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "usage summary: usage summary unavailable")
		return 1
	}
	// Rows arrive ordered OpenAI Pro, OpenAI Enterprise, then Anthropic
	// active OAuth; inference before handoff; models by raw bytes. Fields
	// are separated exactly as the header is, with two spaces.
	var out []byte
	out = append(out, usageSummaryHeader...)
	out = append(out, '\n')
	for _, row := range rows {
		for index, field := range []string{
			string(row.Provider), string(row.AccountRoute), string(row.RequestKind), row.Model,
			strconv.FormatInt(row.Requests, 10), strconv.FormatInt(row.InputTokens, 10),
			strconv.FormatInt(row.OutputTokens, 10), strconv.FormatInt(row.CacheReadTokens, 10),
			strconv.FormatInt(row.CacheWriteTokens, 10), strconv.FormatInt(row.ReasoningTokens, 10),
			strconv.FormatFloat(row.CacheHitRatio, 'f', 6, 64),
		} {
			if index > 0 {
				out = append(out, "  "...)
			}
			out = append(out, field...)
		}
		out = append(out, '\n')
	}
	_, _ = stdout.Write(out)
	return 0
}

func runRetention(
	ctx context.Context,
	interval time.Duration,
	timeout time.Duration,
	retention meter.Retention,
	prune func(context.Context, meter.Retention) (meter.PruneResult, error),
	warn func(string),
) {
	if retention.Usage == 0 && retention.RequestLog == 0 {
		<-ctx.Done()
		return
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			pruneRetention(ctx, timeout, retention, prune, warn)
			timer.Reset(interval)
		}
	}
}

func pruneRetention(
	parent context.Context,
	timeout time.Duration,
	retention meter.Retention,
	prune func(context.Context, meter.Retention) (meter.PruneResult, error),
	warn func(string),
) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if _, err := prune(ctx, retention); err != nil && parent.Err() == nil {
		warn(retentionWarning)
	}
}

func positiveOrDefault(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}

func openCredentialStore(ctx context.Context, options Options) (*store.Store, *credentials.Manager, error) {
	database, err := openStore(options)
	if err != nil {
		return nil, nil, err
	}
	dataDir := options.DataDir
	if dataDir == "" {
		dataDir = envOrDefault("DATA_DIR", "./data")
	}
	manager, err := credentials.Open(ctx, database, dataDir)
	if err != nil {
		closeStore(database, options)
		return nil, nil, err
	}
	return database, manager, nil
}

func openStore(options Options) (*store.Store, error) {
	if options.Store != nil {
		return options.Store, nil
	}
	dataDir := options.DataDir
	if dataDir == "" {
		dataDir = envOrDefault("DATA_DIR", "./data")
	}
	return store.Open(dataDir)
}

func closeStore(database *store.Store, options Options) {
	if database != nil && options.Store == nil {
		_ = database.Close()
	}
}

func validSubscription(value string) bool { return value == "pro" || value == "enterprise" }

func masked(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
