package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/meter"
	"codex-proxy-for-claude/internal/oauth"
	"codex-proxy-for-claude/internal/phase0"
	"codex-proxy-for-claude/internal/router"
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
}

func RunWithOptions(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	return dispatch(ctx, args, stdout, stderr, options, false)
}

func dispatch(ctx context.Context, args []string, stdout, stderr io.Writer, options Options, enforce bool) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "usage: %s <serve|version|auth|keys|subscriptions|usage>\n", binaryName)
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
	default:
		if futureCommands[args[0]] {
			fmt.Fprintf(stderr, "%s: not implemented\n", args[0])
			return 2
		}
		fmt.Fprintf(stderr, "%s: unknown command\n", binaryName)
		return 2
	}
}

func serve(ctx context.Context, options Options, stderr io.Writer) error {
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
		var err error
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
	usageRetention, err := config.ParseDuration(cfg.Settings.UsageRetention)
	if err != nil {
		return fmt.Errorf("usage retention: %w", err)
	}
	logRetention, err := config.ParseDuration(cfg.Settings.LogRetention)
	if err != nil {
		return fmt.Errorf("log retention: %w", err)
	}
	diagnosticRetention, err := config.ParseDuration(cfg.Settings.ErrorDiagnosticsRetention)
	if err != nil {
		return fmt.Errorf("error diagnostics retention: %w", err)
	}
	retention := meter.Retention{Usage: usageRetention, RequestLog: logRetention}
	database, err := openStore(options)
	if err != nil {
		return err
	}
	defer closeStore(database, options)
	diagnosticReporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: dataDir, Enabled: cfg.Settings.ErrorDiagnosticsEnabled,
		Retention: diagnosticRetention, MaxBytes: cfg.Settings.ErrorDiagnosticsMaxBytes,
		SentryDSN: os.Getenv("SENTRY_DSN"), SentryEnvironment: os.Getenv("SENTRY_ENVIRONMENT"), SentryRelease: os.Getenv("SENTRY_RELEASE"),
	})
	if err != nil {
		return err
	}
	defer func() {
		closeContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = diagnosticReporter.Close(closeContext)
	}()
	runtimeLog := newRuntimeLogger(stderr, diagnosticReporter)
	warn := runtimeLog.warning
	prune := options.RetentionPrune
	if prune == nil {
		prune = meter.NewRecorder(database, meter.RecorderOptions{}).Prune
	}
	retentionTimeout := positiveOrDefault(options.RetentionTimeout, defaultRetentionTimeout)
	pruneRetention(ctx, retentionTimeout, retention, prune, warn)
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
		client, err := codex.NewClient(subscription, refresher, codex.ClientOptions{HTTPClient: upstreamClient, Catalog: catalog, Health: statuses})
		if err != nil {
			return err
		}
		lifecycleClients[subscription] = client
		runtimeClients[subscription] = client
	}
	keepalive, err := config.ParseDuration(cfg.Settings.KeepaliveInterval)
	if err != nil {
		return fmt.Errorf("keepalive interval: %w", err)
	}
	modelsRefresh, err := config.ParseDuration(cfg.Settings.ModelsRefresh)
	if err != nil {
		return fmt.Errorf("models refresh: %w", err)
	}
	lifecycle, err := codex.NewLifecycle(credentialStore, statuses, lifecycleClients, codex.LifecycleOptions{
		KeepaliveInterval: keepalive,
		ModelsRefresh:     modelsRefresh,
		Warn:              warn,
	})
	if err != nil {
		return err
	}
	runtimeContext, stopRuntime := context.WithCancel(ctx)
	defer stopRuntime()
	if err := lifecycle.Boot(runtimeContext); err != nil {
		return err
	}
	lifecycleDone := make(chan error, 1)
	go func() { lifecycleDone <- lifecycle.Run(runtimeContext) }()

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
		stopRuntime()
		<-lifecycleDone
		return err
	}
	limits, err := meter.LimitsFromConfig(cfg)
	if err != nil {
		stopRuntime()
		<-lifecycleDone
		return err
	}
	affinityTTL := 30 * time.Minute
	if cfg.Settings.AffinityIdleTTL != "" {
		affinityTTL, err = config.ParseDuration(cfg.Settings.AffinityIdleTTL)
		if err != nil || affinityTTL <= 0 {
			stopRuntime()
			<-lifecycleDone
			return errors.New("affinity idle TTL must be positive")
		}
	}
	sigStore, err := translate.NewSigStore(affinityTTL, translate.SigStoreOptions{})
	if err != nil {
		stopRuntime()
		<-lifecycleDone
		return err
	}
	signature := translate.LoadSignatureKey(dataDir, os.Getenv("SIGNATURE_KEY"))
	if signature.Warning != "" {
		warn("signature_key_missing")
	}
	recorder := meter.NewRecorder(database, meter.RecorderOptions{Warn: warn})
	limiter := meter.NewLimiter(meter.LimiterOptions{})
	runtimeEvidence, err := httpserver.NewRuntimeEvidence(func() (meter.RPMSnapshot, bool) {
		return limiter.RPMSnapshot(credentials.Pro, limits)
	})
	if err != nil {
		stopRuntime()
		<-lifecycleDone
		return err
	}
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
		SigStore: sigStore, SignatureKey: signature.Key,
		Scale: translate.NewScaleDiagnostics(func() { warn("one_million_usage_scaling_skipped") }),
	})
	if err != nil {
		stopRuntime()
		<-lifecycleDone
		return err
	}
	breakerTargets := configuredTargets(cfg)

	listener := options.Listener
	if listener == nil {
		listener, err = net.Listen("tcp", listenAddress)
		if err != nil {
			stopRuntime()
			<-lifecycleDone
			return fmt.Errorf("listen: %w", err)
		}
	}
	retentionDone := make(chan struct{})
	go func() {
		defer close(retentionDone)
		runRetention(runtimeContext, positiveOrDefault(options.RetentionInterval, defaultRetentionInterval), retentionTimeout, retention, prune, warn)
	}()
	serveErr := httpserver.Serve(runtimeContext, listener, httpserver.NewHandlerWithOptions(statuses, cfg.Settings.MaxRequestBody, httpserver.HandlerOptions{
		Keys: clientkeys.New(database), Anthropic: anthropicSurface, Recorder: recorder,
		RuntimeEvidence: runtimeEvidence, BreakerSnapshot: routes.BreakerSnapshot, BreakerTargets: breakerTargets,
		RequestComplete: runtimeLog.request,
	}), 10*time.Second)
	stopRuntime()
	lifecycleErr := <-lifecycleDone
	<-retentionDone
	if serveErr != nil {
		return serveErr
	}
	return lifecycleErr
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
	summaries, err := meter.NewRecorder(database, meter.RecorderOptions{}).UsageSummary(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "usage summary: usage summary unavailable")
		return 1
	}
	fmt.Fprintln(stdout, "subscription\tactual_model\trequests\tinput\toutput\tcache_read\tcache_write\treasoning\thit_ratio")
	for _, summary := range summaries {
		fmt.Fprintf(stdout, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%.6f\n",
			summary.Subscription, summary.ActualModel, summary.Requests,
			summary.InputTokens, summary.OutputTokens, summary.CacheReadTokens,
			summary.CacheWriteTokens, summary.ReasoningTokens, summary.CacheHitRatio)
	}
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
