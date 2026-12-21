// wtmcp is an MCP server with a language-agnostic plugin protocol.
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/LeGambiArt/wtmcp/internal/audit"
	"github.com/LeGambiArt/wtmcp/internal/auth"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/credentials"
	"github.com/LeGambiArt/wtmcp/internal/diagnostic"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/ratelimit"
	"github.com/LeGambiArt/wtmcp/internal/sandbox"
	"github.com/LeGambiArt/wtmcp/internal/secrets"
	"github.com/LeGambiArt/wtmcp/internal/server"
	"github.com/LeGambiArt/wtmcp/internal/stats"
	"github.com/LeGambiArt/wtmcp/internal/transport"
)

// Version and BuildDate are set via ldflags at build time.
var (
	Version   = "dev"
	BuildDate = "unknown"
)

// Flags shared across root/serve/check commands.
var (
	configPath string
	workdir    string
	readOnly   bool

	transportFlag string
	hostFlag      string
	portFlag      int
	profileFlag   string
)

var rootCmd = &cobra.Command{
	Use:           "wtmcp",
	Short:         "MCP server with language-agnostic plugin protocol",
	Version:       Version,
	SilenceUsage:  true,
	SilenceErrors: true,
	// Default action: run the server (backward compatible with MCP clients).
	RunE: func(_ *cobra.Command, _ []string) error {
		return run(true)
	},
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start MCP server (default)",
	RunE: func(_ *cobra.Command, _ []string) error {
		return run(false)
	},
}

var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "Print diagnostic info about config and plugins",
	RunE: func(_ *cobra.Command, _ []string) error {
		return runCheck()
	},
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(_ *cobra.Command, _ []string) {
		// Write to stderr to protect MCP stdio protocol.
		fmt.Fprintf(os.Stderr, "wtmcp %s (built %s)\n", Version, BuildDate)
	},
}

func init() {
	rootCmd.PersistentFlags().StringVar(&configPath, "config", "", "Config file path")
	rootCmd.PersistentFlags().StringVar(&workdir, "workdir", "", "Working directory")
	rootCmd.PersistentFlags().BoolVar(&readOnly, "read-only", false, "Only register read-access tools (no write tools)")
	rootCmd.PersistentFlags().StringVar(&profileFlag, "profile", "", "Apply a named profile's tool filter on stdio (overrides profiles.default from config)")
	if err := rootCmd.MarkPersistentFlagDirname("workdir"); err != nil {
		panic(err)
	}
	if err := rootCmd.MarkPersistentFlagFilename("config", "yaml", "yml"); err != nil {
		panic(err)
	}

	// DO NOT use rootCmd.SetOut(os.Stderr) — this would break cobra's
	// hidden __complete command, which must write to stdout for shell
	// completion to work. Instead, commands that produce non-protocol
	// output (version) write to stderr explicitly.

	rootCmd.SetVersionTemplate(
		fmt.Sprintf("wtmcp %s (built %s)\n", Version, BuildDate))
	rootCmd.DisableAutoGenTag = true

	serveCmd.Flags().StringVar(&transportFlag, "transport", "", "Transport: stdio, streamable-http")
	serveCmd.Flags().StringVar(&hostFlag, "host", "", "Bind address (default: localhost)")
	serveCmd.Flags().IntVar(&portFlag, "port", 0, "Listen port (default: 8080)")

	rootCmd.AddCommand(serveCmd, checkCmd, versionCmd)
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(forceStdio bool) error {
	// Cgroup trampoline: when a non-root user inherits a root-owned
	// cgroup (common after su/sudo), re-exec through systemd-run so
	// the process starts in the user's cgroup tree where sandbox
	// resource limits work. Must run before any resource allocation
	// since syscall.Exec replaces the process without running defers.
	if reexecErr := maybeCgroupTrampoline(); reexecErr != nil {
		log.Printf("cgroup trampoline: %v (continuing without cgroup resource limits)", reexecErr)
	}

	// Capture the caller's CWD for file I/O before anything changes it.
	sessionDir, err := os.Getwd()
	switch {
	case err != nil || !filepath.IsAbs(sessionDir):
		log.Printf("WARNING: could not determine session directory: %v", err)
		log.Printf("WARNING: file I/O operations (file_path, save_to_file) will be unavailable")
		sessionDir = ""
	case sessionDir == "/" || strings.Count(filepath.Clean(sessionDir), string(os.PathSeparator)) < 2:
		log.Printf("WARNING: session directory %q is too broad for file confinement", sessionDir)
		log.Printf("WARNING: file I/O operations will be unavailable — start wtmcp from a project directory")
		sessionDir = ""
	case isHomeDir(sessionDir):
		log.Printf("WARNING: session directory is the user's home directory")
		log.Printf("WARNING: file I/O operations will be unavailable — start wtmcp from a project directory, not $HOME")
		sessionDir = ""
	}

	// Resolve workdir
	wd := config.WorkDir()
	if workdir != "" {
		wd = workdir
	}

	// Load config first so we can use cfg.LogFile.
	cfg, err := config.Load(configPath, wd)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Set up file logging (from config or default path).
	logPath := cfg.LogFile
	if logPath != "" {
		logPath = config.ResolveEnvVars(logPath)
	} else {
		logPath = filepath.Join(wd, "logs", "server.log")
	}
	logsDir := filepath.Dir(logPath)
	_ = os.MkdirAll(logsDir, 0o700)                                                      // a failed mkdir falls through to the OpenFile error below
	logFile, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // log file in user's config dir
	if openErr != nil {
		// The configured log path is unusable: fall back to a temp
		// file, never the inherited stderr — under the stdio
		// transport os.Stderr is the MCP client's pipe, and failure
		// paths log verbatim broker detail (argv, stderr tails) that
		// the masked texts deliberately keep away from
		// client-visible surfaces. Both paths unusable (vanishingly
		// rare) keeps stderr: the process must log somewhere.
		if tmp, tmpErr := os.CreateTemp("", "wtmcp-server-*.log"); tmpErr == nil {
			logFile = tmp
			logPath = tmp.Name()
			openErr = nil
		}
	}
	if openErr == nil {
		log.SetOutput(logFile)
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		log.SetPrefix(fmt.Sprintf("[%d] ", os.Getpid()))
		fmt.Fprintf(os.Stderr, "wtmcp %s, log file at %s\n", Version, logPath)
	}

	// Load scoped env.d groups (not into process env)
	envDir := config.ResolveEnvDir(cfg, wd)
	vaultResolver, vaultCloser := config.ResolveVaultPassword(cfg)
	defer func() { _ = vaultCloser.Close() }()

	// Construct VaultDecryptor for both $ANSIBLE_VAULT and $WTMCP_VAULT.
	// decryptorCtx bounds pinentry prompts: TLS credential prep in a
	// cold-start flight can park on a pinentry dialog no one answers
	// during shutdown. The cleanup goroutine cancels it at signal
	// time (before ShutdownAll joins in-flight flights); this defer
	// is the backstop when run() returns without reaching it.
	decryptorCtx, decryptorCancel := context.WithCancel(context.Background())
	defer decryptorCancel()
	decryptor, err := secrets.NewMultiDecryptor(secrets.MultiDecryptorConfig{
		AnsibleResolver: vaultResolver,
		UsePinentry:     true,
		ShutdownCtx:     decryptorCtx,
	})
	if err != nil {
		log.Printf("WARNING: vault decryptor unavailable: %v", err)
	}
	if decryptor != nil {
		defer func() { _ = decryptor.Close() }()
		if decryptor.HasPinentry() {
			log.Println("pinentry available for vault password prompting")
		}
	}

	envOpts := config.EnvLoadOptions{
		VaultPassword:         vaultResolver,
		VaultPasswordEnvFiles: vaultCloser.ConsumedEnvFiles,
		Decryptor:             decryptor,
	}

	// Signal handling must exist before the first decrypt that can
	// park on a child: the broker exec runs in its own process group
	// (Setpgid), so a SIGTERM that reaches wtmcp BEFORE this point
	// kills it with the default disposition — the Close() defers
	// below never run, the broker never sees the signal, and it
	// stays parked on the hardware-token prompt until its timeout,
	// burning a retry strike for the next process. The watcher
	// cancels the resolver so the eager LoadEnvGroups below unwinds
	// promptly; returning ctx.Err() afterward lets the defers reap
	// the broker.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The watcher covers ONLY the env section: the manager does not
	// exist yet, so its cancels fire without BeginShutdown — past
	// this section that would race the flag-first observers (a
	// parked decrypt unwinding as "context canceled" while
	// shuttingDown is still false). Retire it once the section
	// completes; every later signal belongs to the observer before
	// LoadAll, which flips the flag BEFORE cancelling.
	envDone := make(chan struct{})
	retireWatcher := sync.OnceFunc(func() { close(envDone) })
	defer retireWatcher()
	go func() {
		select {
		case <-ctx.Done():
			vaultCloser.Cancel()
			decryptorCancel()
		case <-envDone:
		}
	}()
	// With lazy start, no bulk env.d decryption: groups load
	// per-plugin on first use (Manager.StartCold), so startup never
	// costs the vault unlock ceremony for plugins the session may
	// not use.
	var envGroups config.EnvGroups
	var envErrors map[string]string
	var envDirError string
	if cfg.Plugins.LazyStart {
		envGroups = make(config.EnvGroups)
		envErrors = make(map[string]string)
	} else {
		envResult, err := config.LoadEnvGroups(envDir, envOpts)
		if err != nil {
			return fmt.Errorf("load env: %w", err)
		}
		envGroups = envResult.Groups
		envErrors = envResult.Errors
		envDirError = envResult.DirError
		if envResult.DirError != "" {
			msg := fmt.Sprintf("WARNING: env.d directory error, all credential plugins disabled: %s", envResult.DirError)
			log.Println(msg)
			fmt.Fprintln(os.Stderr, msg)
		}
		for group, msg := range envResult.Errors {
			log.Printf("WARNING: env group %s disabled: %s", group, msg)
		}
	}
	retireWatcher()
	// A signal during the eager unlock must not continue building
	// the server: return the cancellation so the deferred Close()
	// calls reap the broker instead of leaving it parked on the
	// hardware-token prompt.
	if err := ctx.Err(); err != nil {
		return err
	}

	// CLI flag escalates to read-only (one-way: cannot disable via CLI
	// if config.yaml enables it).
	if readOnly {
		cfg.ReadOnly = true
	}

	authReg := auth.NewRegistry()

	// Initialize Kerberos if available and not disabled.
	if slices.Contains(cfg.Providers.Disabled, "kerberos/spnego") {
		log.Println("kerberos/spnego disabled via config")
	} else if err := auth.InitKerberos(); err != nil {
		log.Printf("kerberos not available: %v", err)
	} else if auth.KerberosAvailable() {
		defer auth.CloseKerberos()
		log.Println("kerberos/spnego auth available")
	}

	cacheStore := cache.NewMemoryStoreWithConfig(cache.MemoryStoreConfig{
		MaxEntriesPerPlugin: cfg.Cache.MaxEntriesPerPlugin,
		MaxEntrySize:        cfg.Cache.MaxEntrySize,
		CleanupInterval:     cfg.Cache.CleanupInterval,
	})
	httpProxy := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	if cfg.ReadOnly {
		httpProxy.SetReadOnly(true)
	}

	// Initialize credential service for keyring-backed credential
	// resolution. Non-fatal: if it fails, plugins continue using
	// env.d files and environment variables.
	var mgrOpts plugin.ManagerOptions
	paths := config.Paths(wd)
	migrationFile := filepath.Join(paths.CredentialsDir, ".migration.yaml")

	credService, err := credentials.NewService(envDir, migrationFile)
	if err != nil {
		log.Printf("WARNING: credential service unavailable: %v", err)
	} else {
		mgrOpts.CredentialService = credService

		// Enable encrypted token storage when the keyring is accessible.
		if credService.IsKeyringAvailable() {
			mgrOpts.TokenEncryption = credentials.NewTokenEncryption(
				credService.KeyringStore(), credService.GetMigrationState(), paths.CredentialsDir)
			log.Println("keyring credential storage available")
		} else {
			log.Println("keyring unavailable, using env.d/envvar credentials only")
		}
	}

	mgrOpts.Decryptor = decryptor
	mgrOpts.VaultReset = vaultCloser.ResetNegativeCache

	dataDir := filepath.Join(wd, "data")
	sbMgr, err := sandbox.NewManager(cfg.Sandbox, dataDir)
	if err != nil {
		return fmt.Errorf("sandbox init: %w", err)
	}
	defer sbMgr.Close()

	// The session directory is granted to every sandboxed plugin's
	// Landlock read profile. If credentials or env.d resolve under
	// it, that grant would hand every plugin every group's secrets,
	// bypassing the env allowlist entirely — drop the session grant
	// (same fallback as a too-broad session directory).
	if sessionDir != "" && sbMgr.Enabled() {
		for _, dir := range []string{cfg.CredentialsDir, envDir} {
			if dirWithin(sessionDir, dir) {
				log.Printf("WARNING: session directory %s contains %s", sessionDir, dir)
				log.Printf("WARNING: the sandbox grants the session directory to every plugin; file I/O disabled to keep credentials isolated")
				sessionDir = ""
				break
			}
		}
	}

	mgr := plugin.NewManager(authReg, httpProxy, cacheStore, cfg, envGroups, envErrors, envDirError, wd, envDir, envOpts, sessionDir, mgrOpts)
	// Non-lazy startup resolves env.d before the manager exists, and
	// the resolver consumes WTMCP_VAULT_PASSWORD_FILE on first read.
	// Hand the consumed path to the reason sanitizer — it must keep
	// the path out of LLM-visible disable reasons, and the env var is
	// gone by the time NewManager could snapshot it.
	mgr.SetSandbox(sbMgr)

	// Startup window: the cleanup goroutine below needs the watcher
	// and cache store, which do not exist yet. A signal during the
	// startup vault unlocks (auth-provider credential groups, eager
	// TLS/OAuth2 prep) must still unwind the decrypt dependencies
	// immediately — the broker/keyring/pinentry waits are bounded by
	// these cancels, not by LoadAll's context — and flip the manager
	// flag so the LoadAll guards fire. All three calls are idempotent;
	// the later goroutine repeats them alongside its own work.
	go func() {
		<-ctx.Done()
		mgr.BeginShutdown()
		vaultCloser.Cancel()
		decryptorCancel()
	}()

	if err := mgr.Discover(cfg.PluginDirs, cfg.UserPluginDir); err != nil {
		return fmt.Errorf("plugin discovery: %w", err)
	}

	// Phase 1 (synchronous): resolve dependencies, load auth providers,
	// filter disabled plugins, prepare handles. After this, m.disabled
	// is fully populated and all tools can be registered.
	if err := mgr.LoadAll(ctx); err != nil {
		return fmt.Errorf("plugin loading: %w", err)
	}

	// Create stats collector if enabled.
	var collector *stats.Collector
	if cfg.Stats.Enabled {
		collector = stats.NewCollector(stats.CharsTokenizer{}, cfg.Stats.LogCalls)
		collector.SetRetentionDays(cfg.Stats.RetentionDays)
		if cfg.Stats.Persist {
			statsPath := filepath.Join(cfg.Cache.Dir, "stats.json")
			if err := collector.SetPersistPath(statsPath); err != nil {
				log.Printf("stats persistence disabled: %v", err)
			}
		}
	}

	auditLogFile := config.ResolveEnvVars(cfg.Audit.LogFile)
	if auditLogFile == "" {
		auditLogFile = filepath.Join(wd, "logs", "audit.log")
	}
	// Resolve the effective transport before the audit guard below:
	// the CLI flag and forced-stdio mode change it, and the guard
	// must see the same value the transport will use. The configured
	// transport is kept for warnForcedStdio, which exists to warn
	// that a config written for network agents is being forced to
	// stdio.
	configuredTransport := cfg.Server.Transport
	if forceStdio {
		cfg.Server.Transport = config.TransportStdio
	} else if transportFlag != "" {
		cfg.Server.Transport = transportFlag
	}
	auditStdout := cfg.Audit.Stdout
	if auditStdout && cfg.Server.Transport == "stdio" {
		// The audit log carries verbatim vault failure reasons (broker
		// argv, stderr tails) by design — the server log is the
		// designated channel. On stdio that channel is the same pipe
		// as the JSON-RPC protocol: echoing audit entries there both
		// corrupts the protocol and hands the model the raw chains
		// the LLM-visible texts deliberately mask. Force the entries
		// to the log file only.
		log.Println("WARNING: audit.stdout disabled: stdio transport shares the audit channel with the protocol; audit entries go to the log file")
		auditStdout = false
	}
	auditor, err := audit.New(audit.Config{
		LogFile:     auditLogFile,
		Stdout:      auditStdout,
		ScrubFields: cfg.Audit.ScrubFields,
		FullParams:  cfg.Audit.FullParams,
		MaxSizeMB:   cfg.Audit.MaxSizeMB,
		MaxBackups:  cfg.Audit.MaxBackups,
		MaxAgeDays:  cfg.Audit.MaxAgeDays,
	})
	if err != nil {
		return fmt.Errorf("audit logger: %w", err)
	}

	httpProxy.SetAuditor(auditor)

	rlCfg := cfg.HTTP.RateLimit
	pluginRL, err := ratelimit.New(rlCfg.Default, rlCfg.PerPlugin, rlCfg.Global)
	if err != nil {
		return fmt.Errorf("plugin rate limiter: %w", err)
	}
	domainRL, err := ratelimit.New(rlCfg.Default, rlCfg.PerDomain, rlCfg.Global)
	if err != nil {
		return fmt.Errorf("domain rate limiter: %w", err)
	}
	httpProxy.SetRateLimiter(domainRL)
	httpProxy.SetRetryConfig(cfg.HTTP.Retries)

	framer, err := server.NewOutputFramer(cfg.Security.TagToolOutputEnabled(), cfg.Security.SanitizeContentEnabled())
	if err != nil {
		return fmt.Errorf("output framer: %w", err)
	}

	index := server.NewToolIndex(mgr, cfg.ReadOnly)
	if !sandbox.Built() {
		log.Println("WARNING: binary built without sandbox support — plugins run without OS-level isolation. This mode is intended for development and debugging only.")
	}

	// Load and validate agent profiles before the server is built.
	// Transport-dependent validation (client_auth) happens later, after
	// CLI flag overrides, via profileTransportOptions. Discovery has
	// finished, so plugin references can be checked too.
	resolver, err := setupProfiles(cfg, wd, mgr)
	if err != nil {
		return err
	}

	srv, toolOwners := server.New(Version, mgr, cfg, index, collector, auditor, pluginRL, framer, sandbox.Built())

	// Phase 2 (background): start plugin processes. The MCP server
	// accepts requests immediately; tools for still-loading plugins
	// return "plugin still loading" until their init completes.
	go func() {
		mgr.StartPending(ctx)
		// Post-load: swap tools for plugins that failed to start
		// from normal registrations to [DISABLED] stubs, register
		// plugin-provided resources, and rebuild the tool index.
		server.ReconcileStartupRegistrations(srv, mgr, cfg, index, collector, auditor, toolOwners)
		log.Printf("all plugins loaded (%d)", len(mgr.LoadedPlugins()))
	}()

	// Apply CLI flag overrides for serve command. The transport
	// itself was already resolved before the audit guard; host and
	// port apply here.
	if !forceStdio {
		if hostFlag != "" {
			cfg.Server.Host = hostFlag
		}
		if portFlag != 0 {
			cfg.Server.Port = portFlag
		}
	} else {
		// The log goes to a file here, so a config set up for network
		// agents with profiles would otherwise lose them silently.
		warnForcedStdio(os.Stderr, configuredTransport, resolver, profileFlag)
	}

	if err := cfg.Server.Validate(); err != nil {
		return fmt.Errorf("server config: %w", err)
	}

	// Build the transport options that inject per-connection tool filters
	// from the resolver loaded above. Must come after CLI flag overrides
	// so the client_auth check sees the real transport.
	transportOpts, err := profileTransportOptions(cfg, resolver, profileFlag)
	if err != nil {
		return err
	}

	// Start control directory watcher for external reload triggers.
	// Must come after CLI flag overrides so listenURL reflects the actual transport.
	listenURL := transport.ListenURL(&cfg.Server)
	controlWatcher := server.NewControlWatcher(wd, srv, mgr, cfg, index, collector, auditor, pluginRL, framer, toolOwners, listenURL)
	if err := controlWatcher.Start(); err != nil {
		log.Printf("control watcher disabled: %v", err)
	}

	// Non-plugin cleanup runs on context cancellation.
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		<-ctx.Done()
		// Flag shutdown BEFORE cancelling the decrypt dependencies:
		// a start or reload unwound by the cancels must bail at its
		// re-checks (ErrShuttingDown), not fail attribution with
		// "context canceled" while the flag is still unset — the
		// disable records would reach the operator through control
		// results and the audit log while the server still serves.
		mgr.BeginShutdown()
		// Cancel the vault resolver and the decryptor BEFORE joining
		// the watcher: a control reload parked behind a broker-blocked
		// cold start holds the manager locks Stop() waits on, and the
		// cancels are what unwind the blocked resolves (broker exec
		// kill, keyring read select, pinentry prompt kill) so the
		// reload can finish and Stop() return. Close() after
		// serveAndWait still does the full teardown (joining execs,
		// zeroing caches); both cancels are idempotent.
		vaultCloser.Cancel()
		decryptorCancel()
		controlWatcher.Stop()
		cacheStore.Close() //nolint:errcheck,gosec // best-effort on shutdown
	}()

	log.Printf("wtmcp %s starting (workdir: %s, transport: %s)", Version, wd, cfg.Server.Transport)

	logger := slog.New(slog.NewTextHandler(log.Writer(), &slog.HandlerOptions{Level: slog.LevelInfo}))
	err = serveAndWait(stop, cleanupDone, func() error {
		return transport.ListenAndServe(ctx, srv, &cfg.Server, logger, os.Stdin, os.Stdout, transportOpts...)
	})

	// Sequential shutdown: transport drained, now safe to tear down.
	log.Println("shutting down plugins...")
	// Close the vault resolver BEFORE the plugin shutdown: a
	// resolve may be parked in a broker exec or a keyring read,
	// and the closer's cancel is what interrupts both (Close also
	// joins in-flight execs, bounded). ShutdownAll's join timeout
	// can only bound waits that end.
	if err := vaultCloser.Close(); err != nil {
		log.Printf("vault resolver close: %v", err)
	}
	mgr.WaitLoaded()
	mgr.ShutdownAll(context.Background())
	if collector != nil {
		collector.Close()
	}
	auditor.Close() //nolint:errcheck,gosec // best-effort on shutdown

	return err
}

// serveAndWait runs serve and then guarantees the context-driven cleanup
// goroutine can finish before returning. serve may return before any shutdown
// signal — e.g. a TLS misconfiguration fails during startup — so stop() is
// called unconditionally to cancel the signal context; without it the receive
// on cleanupDone would block until a signal arrives (or forever), leaving
// startup hung on an early error. stop() is idempotent, so the normal
// signal-driven shutdown path is unaffected.
func serveAndWait(stop context.CancelFunc, cleanupDone <-chan struct{}, serve func() error) error {
	err := serve()
	stop()
	<-cleanupDone
	return err
}

// runCheck prints diagnostic info about the config and discovered plugins.
func runCheck() error {
	result, err := plugin.Discover(plugin.DiscoveryOptions{
		ConfigPath:      configPath,
		WorkdirOverride: workdir,
	})
	if err != nil {
		return err
	}
	defer result.Close()

	if readOnly {
		result.Config.ReadOnly = true
	}

	fmt.Printf("wtmcp %s\n", Version)
	if sandbox.Built() {
		sbMgr, err := sandbox.NewManager(result.Config.Sandbox, "")
		if err != nil {
			fmt.Printf("sandbox: built-in (runtime init FAILED: %v)\n", err)
		} else {
			fmt.Println("sandbox: built-in (ok)")
			sbMgr.Close()
		}
	} else {
		fmt.Println("sandbox: NOT AVAILABLE (built without libarapuca)")
	}
	fmt.Printf("workdir: %s\n", result.Workdir)
	if result.Config.ReadOnly {
		fmt.Printf("read-only: true (write tools will not be registered)\n")
	}
	if len(result.Config.Plugins.Enabled) > 0 {
		fmt.Printf("plugin mode: allowlist (%d plugins)\n", len(result.Config.Plugins.Enabled))
	} else {
		fmt.Printf("plugin mode: default\n")
	}
	fmt.Printf("user plugins: %v\n", result.Config.Plugins.UserPlugins)
	if result.Config.Plugins.LazyStart {
		fmt.Printf("lazy start: enabled (plugins start on first use)\n")
	}

	diagnostic.PrintVaultStatus(os.Stdout, result)
	diagnostic.PrintEnvGroups(os.Stdout, result)

	fmt.Printf("\nplugin search path:\n")
	for i, dir := range result.Config.PluginDirs {
		exists := "missing"
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			exists = "ok"
		}
		fmt.Printf("  %d. %s [%s]\n", i+1, dir, exists)
	}

	manifests := result.Manager.Manifests()
	fmt.Printf("\ndiscovered plugins: %d\n", len(manifests))
	var totalPrimary, totalDeferred int
	for _, m := range manifests {
		var primaryCount, deferredCount int
		for _, t := range m.Tools {
			if t.IsPrimary() {
				primaryCount++
			} else {
				deferredCount++
			}
		}
		totalPrimary += primaryCount
		totalDeferred += deferredCount
		fmt.Printf("  - %s v%s (%s)\n", m.Name, m.Version, m.Dir)
		fmt.Printf("    handler: %s | execution: %s | tools: %d (primary: %d, deferred: %d)\n",
			m.Handler, m.Execution, len(m.Tools), primaryCount, deferredCount)
	}

	fmt.Printf("\ntool discovery: %s\n", result.Config.Tools.Discovery)
	fmt.Printf("primary tools: %d\n", totalPrimary)
	fmt.Printf("deferred tools: %d\n", totalDeferred)

	if len(manifests) == 0 {
		fmt.Println("\nno plugins found. check that plugin directories contain")
		fmt.Println("subdirectories with plugin.yaml files.")
	}

	return nil
}

// isHomeDir reports whether dir is the user's home directory,
// comparing canonical paths to handle symlinked homes.
// dirWithin reports whether dir is parent itself or lies inside
// parent (both must be absolute, clean paths).
func dirWithin(parent, dir string) bool {
	if parent == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(parent, dir)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func isHomeDir(dir string) bool {
	canonDir, dirErr := filepath.EvalSymlinks(dir)

	// Check os.UserHomeDir (prefers $HOME, falls back to passwd).
	if home, err := os.UserHomeDir(); err == nil {
		if canonHome, err := filepath.EvalSymlinks(home); err == nil && dirErr == nil {
			if canonDir == canonHome {
				return true
			}
		} else if dir == home {
			return true
		}
	}

	// Also check the system account database directly, which may
	// differ from $HOME (e.g., HOME=/tmp).
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		if canonPasswd, err := filepath.EvalSymlinks(u.HomeDir); err == nil && dirErr == nil {
			if canonDir == canonPasswd {
				return true
			}
		} else if dir == u.HomeDir {
			return true
		}
	}

	return false
}
