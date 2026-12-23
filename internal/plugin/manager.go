package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LeGambiArt/wtmcp/internal/auth"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/credentials"
	"github.com/LeGambiArt/wtmcp/internal/fileio"
	"github.com/LeGambiArt/wtmcp/internal/protocol"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/sandbox"
	"github.com/LeGambiArt/wtmcp/internal/secrets"
	"github.com/LeGambiArt/wtmcp/internal/secrets/securefile"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
)

const dataDir = ".wtmcp-data"

// DisabledPlugin records a plugin that was discovered but could not
// be loaded due to a configuration issue (e.g., env.d file with bad
// permissions). Its tools are registered with [DISABLED] descriptions
// so the LLM can tell the user how to fix it.
type DisabledPlugin struct {
	Name     string
	Reason   string
	Manifest *Manifest
}

// Manager discovers, loads, and manages plugin lifecycles.
type Manager struct {
	reloadMu       sync.Mutex
	handlesMu      sync.RWMutex
	handles        map[string]*Handle
	manifests      map[string]*Manifest
	disabled       map[string]DisabledPlugin
	configDisabled map[string]*Manifest // plugins skipped via plugins.disabled config
	envGroups      config.EnvGroups
	envErrors      map[string]string // credential group → error message
	manifestErrors map[string]string // plugin dir name → manifest load error
	envDirError    string            // env.d directory-level error
	workdir        string
	sessionDir     string
	envDir         string
	envLoadOpts    config.EnvLoadOptions
	vaultPassword  func(vaultID string) ([]byte, error)
	// onStarted is the server's cold-start completion hook, set via
	// OnPluginStarted before the first dispatch; see notifyPluginStarted.
	onStarted func(name string, h *Handle)
	// onFlightDone fires once per cold-start flight (including
	// flights that started nothing), set via OnColdFlightDone.
	onFlightDone func()
	// vaultEnvFiles holds the value of WTMCP_VAULT_PASSWORD_FILE (a
	// file path), snapshotted at construction: the resolver consumes
	// and unsets it on first read, so at sanitize time it is gone
	// from the environment. sanitizeReason redacts it from
	// LLM-visible reasons. Per-ID vars (WTMCP_VAULT_PASSWORD_<ID>)
	// carry the password itself, never a path, and are deliberately
	// NOT collected: a password used as a redaction needle would be
	// disclosed by where the marker lands, and would break the
	// "vault password" mask when it is a substring of it.
	vaultEnvFiles []string
	secureTracker *securefile.Tracker
	authReg       *auth.Registry

	// Lazy-start state (cold plugins). Cold starts run under
	// coldCtx — manager-owned, cancelled by ShutdownAll — so a
	// caller giving up mid-unlock never poisons the start.
	coldMu       sync.Mutex
	coldInflight map[string]*coldFlight
	shuttingDown bool
	coldCtx      context.Context
	coldCancel   context.CancelFunc
	proxy        *proxy.Proxy
	cache        cache.Store
	cfg          *config.Config
	sbMgr        *sandbox.Manager
	svcHandler   *serviceHandlerImpl
	loadDone     chan struct{} // closed when LoadAll completes
	pending      [][]string    // prepared plugin levels awaiting Start

	// credentialService, if non-nil, resolves credentials from
	// keyring/env.d/envvar with migration-awareness. Initialized
	// at startup; nil when the keyring subsystem fails to start.
	credentialService *credentials.Service

	// tokenEncryption, if non-nil, handles AES-256-GCM encrypted
	// OAuth token storage with access tokens in the keyring.
	// Nil when the keyring is unavailable.
	tokenEncryption *credentials.TokenEncryption

	// decryptor handles both $ANSIBLE_VAULT and $WTMCP_VAULT files.
	// Nil when no decryptor is configured (falls back to vaultPassword).
	decryptor secrets.VaultDecryptor

	// vaultReset clears the vault resolver's negative cache and
	// strike counters (see ManagerOptions.VaultReset). Nil when
	// unwired.
	vaultReset func()
}

// ManagerOptions holds optional dependencies for the plugin manager.
// All fields are optional; nil values are handled gracefully.
type ManagerOptions struct {
	// CredentialService resolves credentials from keyring/env.d/envvar.
	// When nil, credentials are resolved from envGroups only (backward compat).
	CredentialService *credentials.Service

	// TokenEncryption handles encrypted OAuth token storage.
	// When nil, tokens are stored as plaintext (backward compat).
	TokenEncryption *credentials.TokenEncryption

	// Decryptor handles both $ANSIBLE_VAULT and $WTMCP_VAULT files.
	// When nil, falls back to VaultPassword callback (backward compat).
	Decryptor secrets.VaultDecryptor

	// VaultReset clears the vault resolver's negative cache and
	// strike counters. Wired to VaultPasswordCloser.ResetNegativeCache;
	// called by the reload recovery path so a deliberate
	// plugin_reload re-attempts the unlock instead of answering from
	// a latched negative until restart.
	VaultReset func()
}

// NewManager creates a plugin manager. envErrors maps credential
// group names to their load errors (from LoadEnvGroups). Plugins
// whose credential_group appears in envErrors will be disabled
// during LoadAll instead of loaded. envDirError, if non-empty,
// indicates the env.d directory itself has a problem (bad
// permissions, stat failure) — all credential-dependent plugins
// will be disabled. envDir is the resolved env.d directory path
// used to re-read env files on plugin reload. opts provides
// optional credential service and token encryption dependencies.
func NewManager(authReg *auth.Registry, p *proxy.Proxy, c cache.Store, cfg *config.Config, envGroups config.EnvGroups, envErrors map[string]string, envDirError, workdir, envDir string, envLoadOpts config.EnvLoadOptions, sessionDir string, opts ...ManagerOptions) *Manager {
	if envGroups == nil {
		envGroups = make(config.EnvGroups)
	}
	if envErrors == nil {
		envErrors = make(map[string]string)
	}

	m := &Manager{
		handles:        make(map[string]*Handle),
		manifests:      make(map[string]*Manifest),
		disabled:       make(map[string]DisabledPlugin),
		configDisabled: make(map[string]*Manifest),
		envGroups:      envGroups,
		envErrors:      envErrors,
		manifestErrors: make(map[string]string),
		envDirError:    envDirError,
		workdir:        workdir,
		sessionDir:     sessionDir,
		envDir:         envDir,
		envLoadOpts:    envLoadOpts,
		vaultPassword:  envLoadOpts.VaultPassword,
		vaultEnvFiles:  vaultPasswordEnvFilesFrom(envLoadOpts),
		secureTracker:  securefile.NewTracker(),
		authReg:        authReg,
		proxy:          p,
		cache:          c,
		cfg:            cfg,
		svcHandler:     &serviceHandlerImpl{proxy: p, cache: c},
		loadDone:       make(chan struct{}),
		coldInflight:   make(map[string]*coldFlight),
	}
	m.coldCtx, m.coldCancel = context.WithCancel(context.Background())

	if len(opts) > 0 {
		m.credentialService = opts[0].CredentialService
		m.tokenEncryption = opts[0].TokenEncryption
		m.decryptor = opts[0].Decryptor
		m.vaultReset = opts[0].VaultReset
	}

	return m
}

// SetSandbox configures the sandbox manager. When set, all plugin
// processes are launched in arapuca sandboxes. Must be called before
// LoadAll.
func (m *Manager) SetSandbox(sb *sandbox.Manager) {
	m.sbMgr = sb
}

// Discover scans directories for plugin.yaml files and loads manifests.
// First directory wins for a given plugin name; duplicates in later
// directories are skipped with a warning. userDir, if non-empty,
// identifies the user plugins directory — plugins from it are
// restricted (e.g., cannot declare provides.auth).
func (m *Manager) Discover(dirs []string, userDir string) error {
	// Track credential groups claimed by system plugins so user
	// plugins cannot steal credentials by declaring the same group.
	systemGroups := make(map[string]string)     // group → plugin name
	sanitizedTaskIDs := make(map[string]string) // sanitized → original name

	// Track all plugin names seen during discovery (including
	// manifest-disabled) for post-loop validation of plugins.disabled.
	seenNames := make(map[string]bool)
	m.manifestErrors = make(map[string]string)

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("WARNING: skipping plugin dir %s: %v", dir, err)
			}
			continue
		}
		isUserDir := userDir != "" && dir == userDir

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			manifestPath := filepath.Join(dir, entry.Name(), "plugin.yaml")
			if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
				continue
			}
			manifest, err := LoadManifest(manifestPath)
			if err != nil {
				log.Printf("WARNING: skipping plugin %s: %v", entry.Name(), err)
				m.manifestErrors[entry.Name()] = err.Error()
				continue
			}
			seenNames[manifest.Name] = true
			if !manifest.IsEnabled() {
				log.Printf("plugin %s is disabled", manifest.Name)
				continue
			}
			if len(m.cfg.Plugins.Enabled) > 0 {
				// Allowlist mode: only load plugins in the enabled list
				if !slices.Contains(m.cfg.Plugins.Enabled, manifest.Name) {
					log.Printf("plugin %s not in allowlist", manifest.Name)
					m.configDisabled[manifest.Name] = manifest
					continue
				}
			} else if slices.Contains(m.cfg.Plugins.Disabled, manifest.Name) {
				log.Printf("plugin %s is disabled via config", manifest.Name)
				m.configDisabled[manifest.Name] = manifest
				continue
			}
			if existing, ok := m.manifests[manifest.Name]; ok {
				log.Printf("WARNING: plugin %q in %s skipped — already registered from %s",
					manifest.Name, manifest.Dir, existing.Dir)
				continue
			}
			taskID, err := sandbox.SanitizeTaskID(manifest.Name)
			if err != nil {
				log.Printf("WARNING: plugin %q: %v — skipped", manifest.Name, err)
				continue
			}
			if owner, ok := sanitizedTaskIDs[taskID]; ok && owner != manifest.Name {
				log.Printf("WARNING: plugin %q skipped — sandbox task ID %q collides with %q",
					manifest.Name, taskID, owner)
				continue
			}
			sanitizedTaskIDs[taskID] = manifest.Name
			if isUserDir {
				manifest.IsUserPlugin = true
				if err := ValidateUserHandler(manifest); err != nil {
					log.Printf("WARNING: user plugin %q: %v — skipped", manifest.Name, err)
					continue
				}
				if manifest.ProvidesAuth() {
					log.Printf("WARNING: user plugin %q declares provides.auth — skipped (not allowed)",
						manifest.Name)
					continue
				}
				if manifest.CredentialGroup != "" {
					if owner, ok := systemGroups[manifest.CredentialGroup]; ok {
						log.Printf("WARNING: user plugin %q declares credential_group %q (owned by %s) — skipped",
							manifest.Name, manifest.CredentialGroup, owner)
						continue
					}
				}
			} else if manifest.CredentialGroup != "" {
				systemGroups[manifest.CredentialGroup] = manifest.Name
			}
			m.manifests[manifest.Name] = manifest
		}
	}

	// Warn about enabled/disabled entries that don't match any discovered plugin.
	if len(m.cfg.Plugins.Enabled) > 0 {
		if len(m.cfg.Plugins.Disabled) > 0 {
			log.Printf("WARNING: both plugins.enabled and plugins.disabled are set; using allowlist (plugins.enabled)")
		}
		for _, name := range m.cfg.Plugins.Enabled {
			if !seenNames[name] {
				log.Printf("WARNING: config enables plugin %q but no such plugin was found", name)
			}
		}
	} else {
		for _, name := range m.cfg.Plugins.Disabled {
			if !seenNames[name] {
				log.Printf("WARNING: config disables plugin %q but no such plugin was found", name)
			}
		}
	}

	return nil
}

// LoadAll prepares all discovered plugins synchronously: resolves
// dependencies, loads auth providers, filters disabled plugins, and
// prepares handles (config, proxy, TLS). This is the fast phase.
//
// After LoadAll returns, m.disabled is fully populated and all
// handles are prepared. Call StartPending to launch the plugin
// processes in the background (the slow phase).
func (m *Manager) LoadAll(ctx context.Context) error {
	sorted, skipped, err := m.topologicalSort()
	if err != nil {
		return fmt.Errorf("dependency resolution: %w", err)
	}

	// Disable plugins that were skipped due to dependency issues.
	for name, reason := range skipped {
		m.disablePlugin(name, reason)
	}

	// Pass 1: load auth-providing plugins fully (fast, typically 0-1).
	// With lazy start they stay eager (domain routing and auth
	// bindings are needed up front), including their credential
	// group decryption — an unlock at startup for auth providers is
	// the documented trade-off.
	lazy := m.lazy()
	for _, name := range sorted {
		manifest := m.manifests[name]
		if manifest.ProvidesAuth() {
			if manifest.CredentialGroup != "" {
				if lazy {
					if err := m.ensureEnvGroup(manifest.CredentialGroup); err != nil {
						if m.isShuttingDown() {
							// Shutdown cancelled the decrypt under the load;
							// the provider did not fail, the manager is
							// going away. No disable entry.
							continue
						}
						log.Printf("failed to load env for auth provider %s: %v", name, err)
						m.disablePlugin(name, err.Error())
						continue
					}
				} else if !m.authEnvFailClosed(name, manifest) {
					// Fail-closed parity with the lazy branch: an
					// auth provider whose credential group failed to
					// decrypt must be disabled with the reason, not
					// started credential-less — its auth bindings
					// would silently fail at use time.
					continue
				}
			}
			if err := m.Load(ctx, name); err != nil {
				log.Printf("failed to load auth provider %s: %v", name, err)
				if !errors.Is(err, ErrShuttingDown) && !m.isShuttingDown() {
					// Parity with the eager pass and the cold-start
					// path: a failed load disables the plugin with
					// the reason, instead of leaving it reading as
					// cold while the startup log says it failed.
					// A shutdown-unwound load is not a defect.
					m.disablePlugin(name, err.Error())
				}
			}
		}
	}

	// Lazy start: everything else stays cold — manifest only, no
	// handle, no decrypted env, no process. First tool call starts
	// the plugin (see StartCold). Dependency cycles were already
	// disabled by the topological sort above.
	if lazy {
		m.logColdSummary()
		return nil
	}

	// Pass 2: filter disabled plugins, prepare remaining.
	// After this loop, m.disabled is fully populated.
	var pass2 []string
	for _, name := range sorted {
		manifest := m.manifests[name]
		if manifest.ProvidesAuth() {
			continue
		}

		if manifest.CredentialGroup != "" {
			if m.envDirError != "" {
				m.disablePlugin(name, "[env.d directory] "+m.envDirError)
				continue
			}
			if errMsg, ok := m.envErrors[manifest.CredentialGroup]; ok {
				m.disablePlugin(name, errMsg)
				continue
			}
		}

		if reason := m.checkDisabledProvider(manifest); reason != "" {
			m.disablePlugin(name, reason)
			continue
		}

		pass2 = append(pass2, name)
	}

	// Prepare handles for all pass 2 plugins (config, proxy, TLS).
	// This is fast — no subprocess spawning. Store dependency levels
	// with prepared plugin names for StartPending.
	levels := m.dependencyLevels(pass2)
	for i, level := range levels {
		var prepared []string
		for _, name := range level {
			handle, err := m.preparePlugin(ctx, name)
			if err != nil {
				if m.isShuttingDown() {
					// A startup signal unwound the load: not a plugin
					// defect, and a dying process must not write disable
					// records (same rule as the auth-provider sites).
					continue
				}
				m.disablePlugin(name, err.Error())
				continue
			}

			// Store the handle so startLevel can find it.
			m.handlesMu.Lock()
			m.handles[name] = handle
			m.handlesMu.Unlock()

			// Non-persistent plugins are already fully loaded.
			if handle.manifest.Execution != "persistent" {
				m.registerPluginDirs(name, handle)
				log.Printf("loaded plugin %s (v%s, %s)", name, handle.manifest.Version, handle.manifest.Execution)
				continue
			}

			prepared = append(prepared, name)
		}
		levels[i] = prepared
	}
	m.pending = levels

	return nil
}

// StartPending starts all prepared plugin processes by dependency
// level. This is the slow phase — each plugin spawns a subprocess
// and blocks on the init handshake (up to InitTimeout per plugin).
// Independent plugins within a level start in parallel.
//
// Closes loadDone when complete. Safe to call from a goroutine.
func (m *Manager) StartPending(ctx context.Context) {
	defer close(m.loadDone)

	for _, level := range m.pending {
		if len(level) == 0 {
			continue
		}
		m.startLevel(ctx, level)
	}
	m.pending = nil
}

// IsLoading returns true if StartPending is still running.
func (m *Manager) IsLoading() bool {
	select {
	case <-m.loadDone:
		return false
	default:
		return true
	}
}

// WaitLoaded blocks until StartPending completes.
func (m *Manager) WaitLoaded() {
	<-m.loadDone
}

// startResult holds the outcome of a parallel plugin start.
type startResult struct {
	name     string
	handle   *Handle
	err      error
	duration time.Duration
}

// startLevel starts all pre-prepared plugins in a dependency level.
// Plugins are started in parallel using goroutines. Each goroutine
// writes its result to a pre-allocated slice at its own index.
// After all goroutines complete, results are collected sequentially.
func (m *Manager) startLevel(ctx context.Context, names []string) {
	// Start all plugins in parallel.
	results := make([]startResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		m.handlesMu.RLock()
		handle := m.handles[name]
		m.handlesMu.RUnlock()
		if handle == nil {
			results[i] = startResult{name: name, err: fmt.Errorf("handle not found")}
			continue
		}

		wg.Add(1)
		go func(idx int, n string, h *Handle) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					results[idx] = startResult{name: n, err: fmt.Errorf("panic: %v", r)}
				}
			}()
			start := time.Now()
			err := h.Start(ctx)
			results[idx] = startResult{name: n, handle: h, err: err, duration: time.Since(start)}
		}(i, name, handle)
	}

	wg.Wait()

	// Collect results sequentially (map writes, proxy cleanup).
	// Failed plugins are added to m.disabled so their tools appear
	// as [DISABLED] stubs after SwapStartFailedTools runs.
	m.handlesMu.Lock()
	for _, r := range results {
		if r.err != nil {
			log.Printf("failed to start plugin %s (%s): %v", r.name, r.duration.Round(time.Millisecond), r.err)
			m.proxy.UnregisterPlugin(r.name)
			delete(m.handles, r.name)
			m.disabled[r.name] = DisabledPlugin{
				Name:     r.name,
				Reason:   m.sanitizeReason(r.err.Error()),
				Manifest: m.manifests[r.name],
			}
			continue
		}
		log.Printf("loaded plugin %s (v%s, %s, %s)", r.name,
			r.handle.manifest.Version, r.handle.manifest.Execution, r.duration.Round(time.Millisecond))
		m.registerPluginDirs(r.name, r.handle)
		m.registerDynamicDomains(r.name, r.handle)
		if err := m.registerAuthBindings(r.name, r.handle); err != nil {
			// Same treatment as a start failure: the env var is
			// already in the running process, so stop it and disable
			// the plugin with the fix in the reason.
			log.Printf("failed to start plugin %s (%s): %v", r.name, r.duration.Round(time.Millisecond), err)
			_ = r.handle.Stop(ctx)
			m.proxy.UnregisterPlugin(r.name)
			delete(m.handles, r.name)
			m.disabled[r.name] = DisabledPlugin{
				Name:     r.name,
				Reason:   m.sanitizeReason(err.Error()),
				Manifest: m.manifests[r.name],
			}
			continue
		}
	}
	m.handlesMu.Unlock()
}

// Load starts a single plugin by name.
func (m *Manager) Load(ctx context.Context, name string) error {
	handle, err := m.preparePlugin(ctx, name)
	if err != nil {
		return err
	}

	start := time.Now()
	if handle.manifest.Execution == "persistent" {
		if m.isShuttingDown() {
			// Shutdown began between prepare and Start: do not exec a
			// child the shutdown join would then wait on. The exec is
			// not context-bound (Process.Start runs before doInit
			// inspects ctx), so the re-check is the only gate here.
			m.proxy.UnregisterPlugin(name)
			m.abortLoad(name, handle)
			return ErrShuttingDown
		}
		if err := handle.Start(ctx); err != nil {
			m.proxy.UnregisterPlugin(name)
			if m.isShuttingDown() {
				// The start context was cancelled by ShutdownAll
				// mid-init; the failure is a shutdown artifact, not a
				// plugin defect. Undo the registrations and abort.
				m.abortLoad(name, handle)
				return ErrShuttingDown
			}
			return err
		}
	}

	// Register file I/O directories after Start() so PrepareDirs has
	// created them and EvalSymlinks can resolve through symlinks.
	m.registerPluginDirs(name, handle)

	m.registerDynamicDomains(name, handle)
	if err := m.registerAuthBindings(name, handle); err != nil {
		_ = handle.Stop(ctx)
		m.proxy.UnregisterPlugin(name)
		return err
	}

	// Test seam: park a real load in the window between the
	// earlier re-checks and this insert-time guard (see
	// loadInsertGate in cold.go). Nil in production.
	if loadInsertGate != nil {
		loadInsertGate()
	}
	// The check and the insert are one critical section: ShutdownAll
	// sets the flag and snapshots handles under the same mutex, so a
	// Load either completes before the snapshot (and is stopped by
	// it) or aborts here — never a live handle inserted after the
	// snapshot left it orphaned.
	m.handlesMu.Lock()
	if m.shuttingDown {
		m.handlesMu.Unlock()
		m.abortLoad(name, handle)
		return ErrShuttingDown
	}
	m.handles[name] = handle
	// A successful (re)load supersedes any earlier failure record;
	// otherwise tool registration keeps picking the [DISABLED] stubs
	// and the plugin never recovers without a server restart.
	delete(m.disabled, name)
	m.handlesMu.Unlock()
	log.Printf("loaded plugin %s (v%s, %s, %s)", name,
		handle.manifest.Version, handle.manifest.Execution, time.Since(start).Round(time.Millisecond))
	return nil
}

// isShuttingDown reports whether ShutdownAll has begun.
func (m *Manager) isShuttingDown() bool {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	return m.shuttingDown
}

// BeginShutdown flips the shutdown flag before the process tears
// down its decrypt dependencies (vault resolver cancel, decryptor
// cancel at signal time). It must run BEFORE those cancels: any
// start or reload they unwind then fails at a re-check and aborts
// with ErrShuttingDown instead of writing a disable record with a
// "context canceled" reason — a record that reaches the operator
// through control results and the audit log while the server is
// still serving. It also cancels coldCtx, so a flight already
// parked in an init handshake (handle.Start/doInit/SAML) holding
// reloadMu unwinds in this window instead of stalling the watcher
// join for the init timeout. ShutdownAll sets the same flag and
// cancels the same context again; handles are still stopped by
// ShutdownAll, which keeps its snapshot and join semantics.
func (m *Manager) BeginShutdown() {
	m.handlesMu.Lock()
	m.shuttingDown = true
	m.handlesMu.Unlock()
	m.coldCancel()
}

// ResetVaultRetryState clears the vault resolver's negative cache
// and strike counters, so a deliberate recovery (plugin_reload of a
// vault-disabled plugin) re-attempts every source instead of
// answering from a latched negative until restart. The reset cannot
// be keyed: broker-served vault labels never appear in any config
// map. No-op when the reset hook is unwired.
func (m *Manager) ResetVaultRetryState() {
	if m.vaultReset == nil {
		return
	}
	m.vaultReset()
}

// abortLoad undoes a Load that raced ShutdownAll: unregisters
// proxy state, file I/O directories, and securefiles, and stops the
// process if one was started. Mirrors disablePlugin's cleanup minus
// the disable entry — shutdown is a process-lifecycle event, not a
// plugin defect. Caller must NOT hold handlesMu.
func (m *Manager) abortLoad(name string, handle *Handle) {
	m.svcHandler.unregisterPluginDirs(name)
	if m.proxy != nil {
		m.proxy.UnregisterPlugin(name)
	}
	m.secureTracker.ClosePlugin(name)
	// A fresh context: the start context is already cancelled, and
	// Stop's graceful-shutdown window should not be skipped. If the
	// process ignores it, Stop force-kills after shutdownTimeout.
	_ = handle.Stop(context.Background()) //nolint:errcheck // best-effort cleanup at shutdown
}

const maxDynamicDomains = 10

// registerPluginDirs resolves and registers file I/O directories for
// a plugin. Called after Start() so PrepareDirs has created the dirs
// and EvalSymlinks can resolve through any symlinks (e.g., container
// runtimes that symlink /tmp).
func (m *Manager) registerPluginDirs(name string, handle *Handle) {
	if handle.outputDir == "" {
		return
	}
	resolvedOutput, err := filepath.EvalSymlinks(handle.outputDir)
	if err != nil {
		resolvedOutput = handle.outputDir
	}
	var resolvedTmp string
	if m.sbMgr != nil && m.sbMgr.Enabled() {
		resolvedTmp, err = filepath.EvalSymlinks(m.sbMgr.TmpDir(name))
		if err != nil {
			resolvedTmp = m.sbMgr.TmpDir(name)
		}
	}
	m.svcHandler.registerPluginDirs(name, resolvedOutput, resolvedTmp)
}

// registerDynamicDomains validates and registers domains from the
// plugin's init_ok response with the proxy allowlist.
func (m *Manager) registerDynamicDomains(name string, handle *Handle) {
	domains := handle.InitDomains()
	if len(domains) == 0 {
		return
	}

	if len(domains) > maxDynamicDomains {
		log.Printf("[%s] WARNING: init_ok declared %d domains, capped at %d",
			name, len(domains), maxDynamicDomains)
		domains = domains[:maxDynamicDomains]
	}

	var valid []string
	for _, d := range domains {
		if err := validateDomain(d); err != nil {
			log.Printf("[%s] rejected dynamic domain %q: %v", name, d, err)
			continue
		}
		valid = append(valid, d)
	}

	if len(valid) > 0 {
		m.proxy.AddBaseDomains(name, valid)
		log.Printf("[%s] registered dynamic base domains: %v", name, valid)
	}
}

// registerAuthBindings resolves per-domain auth bindings from the
// plugin's init_ok response and installs a DomainProvider on the
// proxy. Must be called after registerDynamicDomains (ordering
// invariant: domains are allowed before auth is installed).
func (m *Manager) registerAuthBindings(name string, handle *Handle) error {
	bindings := handle.AuthBindings()
	if len(bindings) == 0 {
		return nil
	}

	if len(bindings) > maxDynamicDomains {
		log.Printf("[%s] WARNING: init_ok declared %d auth bindings, capped at %d",
			name, len(bindings), maxDynamicDomains)
		sorted := make([]string, 0, len(bindings))
		for d := range bindings {
			sorted = append(sorted, d)
		}
		sort.Strings(sorted)
		capped := make(map[string]string, maxDynamicDomains)
		for _, d := range sorted[:maxDynamicDomains] {
			capped[d] = bindings[d]
		}
		bindings = capped
	}

	manifest := handle.manifest
	authCfg := manifest.Services.Auth
	if authCfg.Type == "" {
		log.Printf("[%s] WARNING: auth_bindings present but no services.auth configured; ignoring", name)
		return nil
	}

	vars := m.pluginVars(manifest)
	resolve := func(s string) string { return config.ResolveVars(s, vars) }

	providers := make(map[string]auth.Provider, len(bindings))
	for domain, envVar := range bindings {
		if err := validateDomain(domain); err != nil {
			log.Printf("[%s] rejected auth binding domain %q: %v", name, domain, err)
			continue
		}

		token := resolve("${" + envVar + "}")
		if token == "" {
			log.Printf("[%s] WARNING: auth binding %q → $%s resolved to empty; skipping", name, domain, envVar)
			continue
		}

		// The load-time lint cannot see vars nominated here — they are
		// only known at runtime — so a manifest can pass them through
		// its env list while validating clean. The env var has already
		// been delivered to the running process, so the only remedy is
		// to refuse the plugin: stop it and let the operator remove the
		// env entry.
		if entry, delivers := manifest.envDelivers(envVar); delivers {
			return fmt.Errorf("auth binding %q uses %s, which env entry %q also passes to the handler; remove the env entry so the credential stays with the proxy", domain, envVar, entry)
		}

		p, err := auth.NewBearerProvider(token, authCfg.Header, authCfg.Prefix)
		if err != nil {
			log.Printf("[%s] WARNING: auth binding %q: %v", name, domain, err)
			continue
		}
		providers[domain] = p
	}

	if len(providers) == 0 {
		log.Printf("[%s] WARNING: no valid auth bindings resolved", name)
		return nil
	}

	dp, err := auth.NewDomainProvider(providers)
	if err != nil {
		log.Printf("[%s] WARNING: create domain provider: %v", name, err)
		return nil
	}

	m.proxy.SetPluginProvider(name, dp)
	log.Printf("[%s] installed per-domain auth for %d domain(s)", name, len(providers))
	return nil
}

// preparePlugin resolves config, registers with the proxy, and creates
// a Handle for the plugin — but does NOT start the process. This is the
// fast, sequential phase of plugin loading. The caller is responsible
// for calling handle.Start() and storing the handle in m.handles.
//
// IMPORTANT: This method writes to m.proxy (RegisterPlugin) and reads
// from m.manifests/m.envGroups — it must be called sequentially, never
// from concurrent goroutines.
func (m *Manager) preparePlugin(ctx context.Context, name string) (*Handle, error) {
	if m.isShuttingDown() {
		// A reload or cold start that raced ShutdownAll must stop
		// before creating securefiles or execing: the Load insert
		// check fires only after the exec.
		return nil, ErrShuttingDown
	}
	manifest, ok := m.manifests[name]
	if !ok {
		return nil, fmt.Errorf("unknown plugin: %s", name)
	}

	// Re-enforce the operator's provider policy on every (re)load.
	// LoadAll checks it once at discovery time, but Reload reaches
	// Load directly: without this gate a plugin_reload would revive
	// a plugin whose auth provider the operator disabled.
	if reason := m.checkDisabledProvider(manifest); reason != "" {
		return nil, fmt.Errorf("%s", reason)
	}

	// Resolve config
	resolvedCfg := m.resolveConfig(name, manifest)
	cfgJSON, err := json.Marshal(resolvedCfg)
	if err != nil {
		return nil, fmt.Errorf("marshal config for %s: %w", name, err)
	}
	m.handlesMu.Lock()
	manifest.SetResolvedConfig(cfgJSON)
	m.handlesMu.Unlock()

	// Register with proxy
	vars := m.pluginVars(manifest)
	resolve := func(s string) string { return config.ResolveVars(s, vars) }

	// Resolve allowed_domains from env.d, then extract hostnames
	// from any entries that resolved to full URLs.
	domains := make([]string, 0, len(manifest.Services.HTTP.AllowedDomains)+1)
	for _, d := range manifest.Services.HTTP.AllowedDomains {
		resolved := resolve(d)
		// Extract hostname from full URLs (e.g., https://host:8891 → host)
		if strings.Contains(resolved, "://") {
			if u, err := url.Parse(resolved); err == nil && u.Hostname() != "" {
				resolved = u.Hostname()
			}
		}
		domains = append(domains, resolved)
	}

	// Auto-add base_url hostname to allowed_domains. This bypasses
	// validateDomain() since it is derived from the already-configured
	// base_url, not user-declared (allows localhost from defaults).
	resolvedBaseURL := resolve(manifest.Services.HTTP.BaseURL)
	if resolvedBaseURL != "" {
		if u, err := url.Parse(resolvedBaseURL); err == nil && u.Hostname() != "" {
			domains = append(domains, u.Hostname())
		}
	}

	// Resolve TLS config paths from env.d
	tlsCfg := proxy.TLSConfig{
		CACert:             resolve(manifest.Services.HTTP.TLS.CACert),
		ClientCert:         resolve(manifest.Services.HTTP.TLS.ClientCert),
		ClientKey:          resolve(manifest.Services.HTTP.TLS.ClientKey),
		SkipHostnameVerify: manifest.Services.HTTP.TLS.SkipHostnameVerify,
	}

	// Load CA cert bytes once (TOCTOU prevention)
	if tlsCfg.CACert != "" {
		if err := config.RejectSymlink(tlsCfg.CACert); err != nil {
			return nil, fmt.Errorf("[%s] ca_cert: %w", name, err)
		}
		pem, err := os.ReadFile(tlsCfg.CACert) //nolint:gosec // path from env.d (permission-checked)
		if err != nil {
			return nil, fmt.Errorf("[%s] read ca_cert %s: %w", name, tlsCfg.CACert, err)
		}
		tlsCfg.CACertPEM = pem
		log.Printf("[%s] loaded CA cert from %s", name, tlsCfg.CACert)
	}

	// Validate and optionally decrypt TLS client cert/key
	if tlsCfg.ClientCert != "" {
		if err := config.RejectSymlink(tlsCfg.ClientCert); err != nil {
			return nil, fmt.Errorf("[%s] client_cert: %w", name, err)
		}
		decrypted, err := m.decryptCredentialIfVault(name, tlsCfg.ClientCert)
		if err != nil {
			return nil, fmt.Errorf("[%s] client_cert: %w", name, err)
		}
		tlsCfg.ClientCert = decrypted
	}
	if tlsCfg.ClientKey != "" {
		if err := config.RejectSymlink(tlsCfg.ClientKey); err != nil {
			return nil, fmt.Errorf("[%s] client_key: %w", name, err)
		}
		info, err := os.Lstat(tlsCfg.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("[%s] stat client_key %s: %w", name, tlsCfg.ClientKey, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("[%s] client_key %s mode %04o, must not be group/other accessible",
				name, tlsCfg.ClientKey, info.Mode().Perm())
		}
		decrypted, err := m.decryptCredentialIfVault(name, tlsCfg.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("[%s] client_key: %w", name, err)
		}
		tlsCfg.ClientKey = decrypted
	}

	pa := &proxy.PluginAuth{
		BaseURL:         resolvedBaseURL,
		AllowedDomains:  domains,
		AllowPrivateIPs: manifest.Services.HTTP.AllowPrivateIPs,
		AuthConfigured:  manifest.Services.Auth.Type != "" || len(manifest.Services.Auth.Variants) > 0,
		TLS:             tlsCfg,
	}

	// Build per-plugin HTTP client based on auth and TLS config.
	// Kerberos gets a cookie jar + SPNEGORoundTripper.
	// mTLS gets a client with custom TLS transport.
	// Both may include custom CA certs.
	switch {
	case m.isKerberosAuth(manifest):
		spn := config.ResolveVars(manifest.Services.Auth.SPN, vars)
		proactive := manifest.Services.Auth.SPNEGOProactive == nil || *manifest.Services.Auth.SPNEGOProactive
		client, err := proxy.NewKerberosClient(spn, proactive, pa.AllowPrivateIPs, pa.TLS, m.cfg.HTTP.Timeout)
		if err != nil {
			return nil, fmt.Errorf("[%s] create kerberos client: %w", name, err)
		}
		pa.Client = client
		pa.IsKerberos = true
		tlsTransport, err := proxy.SafeTransportWithTLS(pa.AllowPrivateIPs, pa.TLS)
		if err != nil {
			return nil, fmt.Errorf("[%s] create TLS transport for noAuth: %w", name, err)
		}
		pa.TLSClient = &http.Client{
			Transport:     tlsTransport,
			Timeout:       m.cfg.HTTP.Timeout,
			Jar:           client.Jar,
			CheckRedirect: proxy.StripAuthOnCrossDomainRedirect,
		}
		log.Printf("[%s] using kerberos client (spn=%q, proactive=%v)", name, spn, proactive)
	case pa.TLS.HasConfig():
		pa.Provider = m.resolveAuth(name, manifest)
		if kp, ok := pa.Provider.(*auth.KerberosProvider); ok {
			spn := kp.SPN()
			proactive := manifest.Services.Auth.SPNEGOProactive == nil || *manifest.Services.Auth.SPNEGOProactive
			client, err := proxy.NewKerberosClient(spn, proactive, pa.AllowPrivateIPs, pa.TLS, m.cfg.HTTP.Timeout)
			if err != nil {
				return nil, fmt.Errorf("[%s] create kerberos client: %w", name, err)
			}
			pa.Client = client
			pa.IsKerberos = true
			transport, err := proxy.SafeTransportWithTLS(pa.AllowPrivateIPs, pa.TLS)
			if err != nil {
				return nil, fmt.Errorf("[%s] create TLS transport for noAuth: %w", name, err)
			}
			pa.TLSClient = &http.Client{
				Transport:     transport,
				Timeout:       m.cfg.HTTP.Timeout,
				Jar:           client.Jar,
				CheckRedirect: proxy.StripAuthOnCrossDomainRedirect,
			}
			log.Printf("[%s] variant resolved to kerberos with TLS, using kerberos client (spn=%q, proactive=%v)", name, spn, proactive)
		} else {
			transport, err := proxy.SafeTransportWithTLS(pa.AllowPrivateIPs, pa.TLS)
			if err != nil {
				return nil, fmt.Errorf("[%s] create TLS transport: %w", name, err)
			}
			pa.TLSTransport = transport
			pa.TLSClient = &http.Client{
				Transport:     transport,
				Timeout:       m.cfg.HTTP.Timeout,
				CheckRedirect: proxy.StripAuthOnCrossDomainRedirect,
			}
			log.Printf("[%s] using TLS transport (ca=%v, mtls=%v, skip_hostname=%v)",
				name, pa.TLS.CACert != "", pa.TLS.ClientCert != "", pa.TLS.SkipHostnameVerify)
		}
	default:
		pa.Provider = m.resolveAuth(name, manifest)
		if kp, ok := pa.Provider.(*auth.KerberosProvider); ok {
			spn := kp.SPN()
			proactive := manifest.Services.Auth.SPNEGOProactive == nil || *manifest.Services.Auth.SPNEGOProactive
			client, err := proxy.NewKerberosClient(spn, proactive, pa.AllowPrivateIPs, pa.TLS, m.cfg.HTTP.Timeout)
			if err != nil {
				return nil, fmt.Errorf("[%s] create kerberos client: %w", name, err)
			}
			pa.Client = client
			pa.IsKerberos = true
			tlsTransport, err := proxy.SafeTransportWithTLS(pa.AllowPrivateIPs, pa.TLS)
			if err != nil {
				return nil, fmt.Errorf("[%s] create TLS transport for noAuth: %w", name, err)
			}
			pa.TLSClient = &http.Client{
				Transport:     tlsTransport,
				Timeout:       m.cfg.HTTP.Timeout,
				Jar:           client.Jar,
				CheckRedirect: proxy.StripAuthOnCrossDomainRedirect,
			}
			log.Printf("[%s] variant resolved to kerberos, using kerberos client (spn=%q, proactive=%v)", name, spn, proactive)
		}
	}

	// IMPORTANT: RegisterPlugin is a plain map write — it must be called
	// sequentially, never from concurrent goroutines.
	if m.isShuttingDown() {
		// Shutdown began while this load resolved auth/TLS: a
		// cancelled vault decrypt can be swallowed by auth variant
		// resolution (optional auth degrades to anonymous), so the
		// flag re-check — not the decrypt error — is what stops the
		// load. No registration, no SAML login, no exec; the caller's
		// Load branch converts the sentinel into a clean abort.
		return nil, ErrShuttingDown
	}
	m.proxy.RegisterPlugin(name, pa)

	if samlInit := manifest.Services.Auth.SAMLInit; samlInit != "" && pa.IsKerberos && pa.Client != nil {
		resolved := config.ResolveVars(samlInit, vars)
		if err := proxy.InitSAMLSession(ctx, pa.Client, resolved, pa.BaseURL, pa.AllowedDomains); err != nil {
			return nil, fmt.Errorf("[%s] SAML init login failed: %w", name, err)
		}
		log.Printf("[%s] SAML init login completed", name)
	}

	processCfg := ProcessConfig{
		InitTimeout:       m.cfg.Plugins.InitTimeout,
		ShutdownTimeout:   m.cfg.Plugins.ShutdownTimeout,
		ShutdownKillAfter: m.cfg.Plugins.ShutdownKillAfter,
		MaxMessageSize:    int(m.cfg.Plugins.MaxMessageSize),
	}

	handle := NewHandle(manifest, m.svcHandler, processCfg, m.cfg.Plugins.ToolCallTimeout, vars)
	handle.resolvedConfig = cfgJSON
	handle.sessionDir = m.sessionDir
	if m.sessionDir != "" {
		if err := fileio.ValidateOutputDir(m.sessionDir, dataDir, name); err != nil {
			log.Printf("WARNING: [%s] output directory rejected: %v — file I/O disabled for this plugin", name, err)
			// Strip _output_dir from the resolved config so plugins
			// cannot use a rejected symlinked path as a read root.
			var cfgMap map[string]any
			if json.Unmarshal(cfgJSON, &cfgMap) == nil {
				delete(cfgMap, "_output_dir")
				if patched, err := json.Marshal(cfgMap); err == nil {
					cfgJSON = patched
					handle.resolvedConfig = cfgJSON
				}
			}
		} else {
			handle.outputDir = filepath.Join(m.sessionDir, dataDir, name)
		}
	}
	if m.sbMgr != nil {
		handle.SetSandbox(m.sbMgr)
	}

	if handle.outputDir != "" {
		fileio.CleanupStaleTempFiles(handle.outputDir)
	}

	return handle, nil
}

// Unload stops a plugin. Removes the handle from the map before
// stopping the process so new tool calls are not dispatched to a
// stopping plugin.
func (m *Manager) Unload(ctx context.Context, name string) error {
	m.handlesMu.Lock()
	handle, ok := m.handles[name]
	if !ok {
		m.handlesMu.Unlock()
		return fmt.Errorf("plugin not loaded: %s", name)
	}
	delete(m.handles, name)
	m.handlesMu.Unlock()

	if err := handle.Stop(ctx); err != nil {
		return err
	}
	m.svcHandler.unregisterPluginDirs(name)
	log.Printf("unloaded plugin %s", name)
	return nil
}

// Reload stops and restarts a plugin. Re-reads the env.d file
// to pick up any changes (e.g., new IPA_CA_CERT added by
// create_config). If the plugin was disabled due to an env.d
// error, enables it if the issue is resolved.
func (m *Manager) Reload(ctx context.Context, name string) error {
	// Wait for initial loading to complete before reloading.
	m.WaitLoaded()

	// Reject names that were never discovered: proceeding would run
	// Load, fail, and record a disabled entry with a nil manifest,
	// which panics any later DisabledPlugins() caller.
	m.handlesMu.RLock()
	_, known := m.manifests[name]
	m.handlesMu.RUnlock()
	if !known {
		return fmt.Errorf("unknown plugin: %s", name)
	}

	// Serialize reloads: the control watcher and MCP dispatch can
	// both trigger Reload concurrently. The reloadMu serialization
	// makes the handlesMu lock gaps between helpers safe — no
	// concurrent reload can modify state between reads and writes.
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	// A cold plugin stays cold: no process to restart, no env to
	// re-read. This also keeps `reload all` (and an LLM calling
	// plugin_reload) from force-triggering the vault unlock
	// ceremony out of context.
	m.handlesMu.RLock()
	cold := m.isColdLocked(name)
	m.handlesMu.RUnlock()
	if cold {
		log.Printf("[%s] reload skipped: plugin is cold (lazy start)", name)
		// A flight admitted before this Reload took reloadMu is
		// mid-start right now; distinguish it so the caller's reply
		// cannot claim "nothing to reload" while an unlock ceremony
		// it triggered is still running.
		m.coldMu.Lock()
		_, starting := m.coldInflight[name]
		m.coldMu.Unlock()
		if starting {
			return ErrPluginStarting
		}
		return ErrPluginCold
	}

	// Lock the current handle to wait for in-flight tool calls.
	// Must be inside reloadMu to always see the current handle.
	m.handlesMu.Lock()
	handle := m.handles[name]
	m.handlesMu.Unlock()
	if handle != nil {
		handle.ReloadLock()
		defer handle.ReloadUnlock()
	}

	group, needEnvReread, envDirErr := m.reloadReadState(name)

	if needEnvReread {
		if envDirErr != "" {
			dirInfo, err := os.Stat(m.envDir)
			if err != nil {
				return fmt.Errorf("env.d directory still has issues: %w", err)
			}
			if err := config.CheckPermissions(m.envDir, dirInfo); err != nil {
				return fmt.Errorf("env.d directory still has issues: %w", err)
			}
			m.reloadClearEnvDirError(name)
		}

		vars, err := config.LoadSingleEnvGroup(m.envDir, group, m.envLoadOpts)
		if err := m.reloadUpdateEnv(name, group, vars, err); err != nil {
			return err
		}
	}

	if m.reloadIsLoaded(name) {
		if err := m.Unload(ctx, name); err != nil {
			return err
		}
	}
	m.secureTracker.ClosePlugin(name)
	if err := m.Load(ctx, name); err != nil {
		if errors.Is(err, ErrShuttingDown) {
			// Shutdown raced the reload; not a plugin defect.
			return err
		}
		if m.isShuttingDown() {
			// The load failed on a decrypt or securefile the shutdown
			// cancels out from under it (cancelled resolver, latched
			// tracker) — the manager is going away, not a plugin
			// defect, and the disable record below must not be written.
			return ErrShuttingDown
		}
		m.disablePlugin(name, err.Error())
		return err
	}
	return nil
}

// authEnvFailClosed disables an auth provider whose credential
// group failed at eager startup (directory error or group decrypt
// failure) and reports whether loading may continue. Eager parity
// with the lazy branch's ensureEnvGroup failure handling.
func (m *Manager) authEnvFailClosed(name string, manifest *Manifest) bool {
	if m.envDirError != "" {
		m.disablePlugin(name, "[env.d directory] "+m.envDirError)
		return false
	}
	if errMsg, ok := m.envErrors[manifest.CredentialGroup]; ok {
		m.disablePlugin(name, errMsg)
		return false
	}
	return true
}

// reloadReadState reads the credential group and env state for a
// plugin under handlesMu. Returns the group name, whether an env
// re-read is needed, and any env directory error.
func (m *Manager) reloadReadState(name string) (group string, needReread bool, envDirErr string) {
	m.handlesMu.Lock()
	defer m.handlesMu.Unlock()

	if dp, ok := m.disabled[name]; ok {
		group = dp.Manifest.CredentialGroup
	} else if manifest, ok := m.manifests[name]; ok {
		group = manifest.CredentialGroup
	}
	needReread = group != "" && m.envDir != ""
	envDirErr = m.envDirError
	return
}

// reloadClearEnvDirError clears the env directory error under handlesMu.
func (m *Manager) reloadClearEnvDirError(name string) {
	m.handlesMu.Lock()
	defer m.handlesMu.Unlock()
	m.envDirError = ""
	log.Printf("[%s] env.d directory permissions fixed", name)
}

// reloadUpdateEnv updates the env group state after a re-read attempt.
// If loadErr is non-nil and the plugin was disabled, returns the error.
// Otherwise logs a warning and continues.
func (m *Manager) reloadUpdateEnv(name, group string, vars map[string]string, loadErr error) error {
	m.handlesMu.Lock()
	defer m.handlesMu.Unlock()

	if loadErr != nil {
		if _, wasDisabled := m.disabled[name]; wasDisabled {
			return fmt.Errorf("env group %s still has issues: %w", group, loadErr)
		}
		log.Printf("[%s] warning: env group %s re-read failed: %v", name, group, loadErr)
		return nil
	}
	m.envGroups[group] = vars
	delete(m.envErrors, group)
	// The disabled record is deliberately left in place: only a
	// successful Load clears it, so the provider gate and every
	// other load-time check still run before a plugin is revived.
	log.Printf("[%s] env group %s re-read (%d vars)", name, group, len(vars))
	return nil
}

// reloadIsLoaded checks whether the plugin has an active handle.
func (m *Manager) reloadIsLoaded(name string) bool {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	_, loaded := m.handles[name]
	return loaded
}

// ShutdownAll stops all loaded plugins.
func (m *Manager) ShutdownAll(ctx context.Context) {
	// Flag shutdown before snapshotting so an in-flight cold start
	// aborts: Load re-checks the flag in the same critical section as
	// its handle insert (coldCtx only aborts pending init handshakes
	// — the exec itself is not context-bound), so no live handle is
	// inserted after the snapshot leaves it orphaned.
	m.handlesMu.Lock()
	m.shuttingDown = true
	snapshot := make(map[string]*Handle, len(m.handles))
	for name, handle := range m.handles {
		snapshot[name] = handle
	}
	m.handlesMu.Unlock()
	m.coldCancel()

	// Join admitted cold-start flights before tearing down. A flight
	// launched before the snapshot finishes launch-or-rollback on
	// its own — coldCtx aborts pending init handshakes and the Load
	// insert check aborts the rest — but without this wait its
	// cleanup (abortLoad stopping a just-spawned process, closing
	// securefiles) races the securefile and sandbox teardown below.
	// Bounded by the plugin shutdown timeout, the same knob that
	// bounds handle stops. The bound is real because the caller
	// closes the vault resolver first (cancelling broker execs and
	// keyring reads) and startColdLocked re-checks the flag after
	// the unlock: a flight still running past the timeout is logged
	// and left to bail at its next checkpoint instead of resuming
	// into teardown.
	m.coldMu.Lock()
	flights := make([]*coldFlight, 0, len(m.coldInflight))
	for _, call := range m.coldInflight {
		flights = append(flights, call)
	}
	m.coldMu.Unlock()
	if len(flights) > 0 {
		timeout := m.cfg.Plugins.ShutdownTimeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timedOut := false
		for _, call := range flights {
			if timedOut {
				break
			}
			select {
			case <-call.done:
			case <-timer.C:
				timedOut = true
				log.Printf("shutdown: timed out after %v waiting for in-flight cold starts (%d flight(s) not joined)", timeout, len(flights))
			}
		}
	}

	for name, handle := range snapshot {
		if err := handle.Stop(ctx); err != nil {
			log.Printf("error stopping %s: %v", name, err)
		}
	}
	m.secureTracker.CloseAll()
}

// CallTool dispatches a tool call to the appropriate plugin.
func (m *Manager) CallTool(_ context.Context, toolName string) (string, *Handle) {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	for name, manifest := range m.manifests {
		for _, tool := range manifest.Tools {
			if tool.Name == toolName {
				handle := m.handles[name]
				if handle == nil || !handle.IsReady() {
					return name, nil
				}
				return name, handle
			}
		}
	}
	return "", nil
}

// Manifests returns a snapshot of all discovered manifests.
func (m *Manager) Manifests() map[string]*Manifest {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	snapshot := make(map[string]*Manifest, len(m.manifests))
	for k, v := range m.manifests {
		snapshot[k] = v.Clone()
	}
	return snapshot
}

// ManifestErrors returns plugins whose manifest failed to load,
// keyed by plugin directory name, with the load error. Unlike
// disabled plugins these have no manifest and no tools — surfacing
// them keeps rejected plugins visible to plugin_list and reload.
func (m *Manager) ManifestErrors() map[string]string {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	snapshot := make(map[string]string, len(m.manifestErrors))
	for k, v := range m.manifestErrors {
		snapshot[k] = v
	}
	return snapshot
}

// DisabledPlugins returns a snapshot of plugins that were discovered
// but could not be loaded (e.g., bad env.d permissions, TLS/cert
// errors, missing dependencies, process start failures). Thread-safe.
func (m *Manager) DisabledPlugins() map[string]DisabledPlugin {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	snapshot := make(map[string]DisabledPlugin, len(m.disabled))
	for k, v := range m.disabled {
		dp := v
		dp.Manifest = v.Manifest.Clone()
		snapshot[k] = dp
	}
	return snapshot
}

// disablePlugin marks a plugin as disabled with an actionable reason.
// This is the single entry point for all failure paths — env.d errors,
// prepare failures, start failures, dependency issues. The plugin's
// tools are registered as [DISABLED] stubs so the LLM can inform the
// user and suggest fixes.
//
// Caller must NOT hold handlesMu.
func (m *Manager) disablePlugin(name, reason string) {
	m.handlesMu.Lock()
	manifest := m.manifests[name]
	m.disabled[name] = DisabledPlugin{
		Name:     name,
		Reason:   m.sanitizeReason(reason),
		Manifest: manifest,
	}
	delete(m.handles, name)
	m.svcHandler.unregisterPluginDirs(name)
	// Release decrypted credential memfds and shadow dirs tracked for
	// this plugin; without this a plugin that fails after prepare
	// keeps plaintext resident until shutdown.
	m.secureTracker.ClosePlugin(name)
	m.handlesMu.Unlock()

	if m.proxy != nil {
		m.proxy.UnregisterPlugin(name)
	}
	log.Printf("plugin %s disabled: %s", name, reason)
}

// SanitizeError redacts filesystem layout and broker details from
// an error string, the same way disable reasons are sanitized, for
// LLM-visible output. Used for cold-start failures that did not
// disable the plugin (e.g. dependency chains), where no sanitized
// disable reason exists.
func (m *Manager) SanitizeError(msg string) string {
	return m.sanitizeReason(msg)
}

// sanitizeReason strips the workdir and envDir prefixes from paths
// in error messages to avoid leaking the full filesystem layout
// (including username) in [DISABLED] stubs visible to the LLM.
func (m *Manager) sanitizeReason(reason string) string {
	if m.workdir != "" {
		reason = strings.ReplaceAll(reason, m.workdir+"/", "")
	}
	if m.envDir != "" && (m.workdir == "" || !strings.HasPrefix(m.envDir, m.workdir+"/")) {
		reason = strings.ReplaceAll(reason, m.envDir+"/", "env.d/")
		reason = strings.ReplaceAll(reason, m.envDir, "env.d")
	}
	if m.cfg != nil && m.cfg.Secrets.VaultPasswordFile != "" {
		reason = strings.ReplaceAll(reason, m.cfg.Secrets.VaultPasswordFile, "<vault-password-file>")
	}
	// Env-var password file paths never appear in cfg: the resolver
	// reads WTMCP_VAULT_PASSWORD_FILE (and per-ID variants) and
	// unsets them, so they were snapshotted at construction.
	for _, path := range m.vaultEnvFiles {
		reason = strings.ReplaceAll(reason, path, "<vault-password-file>")
	}
	if m.cfg == nil {
		return reason
	}
	if m.cfg.CredentialsDir != "" {
		reason = strings.ReplaceAll(reason, m.cfg.CredentialsDir+"/", "credentials/")
		reason = strings.ReplaceAll(reason, m.cfg.CredentialsDir, "credentials")
	}
	for _, path := range m.cfg.Secrets.VaultIDs {
		if path != "" {
			reason = strings.ReplaceAll(reason, path, "<vault-password-file>")
		}
	}
	// The command source's errors embed the tilde-expanded argv and
	// a broker stderr tail; both would leak the filesystem layout
	// (including the username) into LLM-visible disable reasons.
	// Redact every expanded argv element to its basename and drop
	// the stderr tail — full detail stays in the server log.
	if len(m.cfg.Secrets.VaultPasswordCommand) > 0 {
		home, _ := os.UserHomeDir() //nolint:errcheck // redaction is best-effort
		redactElem := func(elem string) {
			expanded := elem
			if home != "" {
				if elem == "~" {
					// Redact home to "~", never to its basename: the
					// basename of home IS the username.
					reason = strings.ReplaceAll(reason, home, "~")
					return
				}
				if strings.HasPrefix(elem, "~/") {
					expanded = filepath.Join(home, strings.TrimPrefix(elem, "~/"))
				}
			}
			// Only absolute paths leak the filesystem layout, and only
			// path-shaped needles redact safely: relative debris
			// ("--flag", "a/b") would corrupt unrelated reason text as
			// a substring needle while carrying no layout. A trailing
			// slash would leave the absolute form un-redacted inside
			// longer paths — trim it so "/etc/vault/" redacts
			// "/etc/vault" everywhere.
			expanded = strings.TrimSuffix(expanded, "/")
			if !strings.HasPrefix(expanded, "/") || expanded == "/" {
				return
			}
			reason = strings.ReplaceAll(reason, expanded, filepath.Base(expanded))
		}
		for _, arg := range m.cfg.Secrets.VaultPasswordCommand {
			// A flag element (--config=/abs/path) is not path-shaped,
			// but its VALUE is: redact the value, keeping the flag
			// prefix (--config=/etc/wtmcp/vault.conf →
			// --config=vault.conf) — skipping it would leak the whole
			// path.
			if eq := strings.LastIndex(arg, "="); eq >= 0 && strings.HasPrefix(arg[eq+1:], "/") {
				redactElem(arg[eq+1:])
				continue
			}
			redactElem(arg)
		}
		// Truncate at the LAST stderr marker: the broker's stderr
		// tail follows the exit status, and an argv element containing
		// the literal marker must not truncate the reason mid-argv
		// and drop the exit code.
		if i := strings.LastIndex(reason, "; stderr: "); i >= 0 {
			reason = reason[:i]
		}
	}
	return reason
}

type decryptedCredential struct {
	path       string
	secureFile *securefile.SecureFile
}

// decryptCredentialIfVault reads a credential file and, if it is
// vault-encrypted ($ANSIBLE_VAULT or $WTMCP_VAULT), decrypts it to a
// securefile. Returns the original path for plaintext files, or the
// securefile path for encrypted files.
func (m *Manager) decryptCredentialIfVault(pluginName, path string) (string, error) {
	result, err := m.decryptCredentialIfVaultResult(pluginName, path)
	return result.path, err
}

func (m *Manager) decryptCredentialIfVaultResult(pluginName, path string) (decryptedCredential, error) {
	info, err := os.Stat(path)
	if err != nil {
		return decryptedCredential{}, err
	}
	if info.Size() > 1<<20 {
		return decryptedCredential{}, fmt.Errorf("credential file too large: %d bytes (max 1MB)", info.Size())
	}
	data, err := os.ReadFile(path) //nolint:gosec // path from resolved plugin config
	if err != nil {
		return decryptedCredential{}, err
	}
	if !secrets.IsEncrypted(data) {
		return decryptedCredential{path: path}, nil
	}

	plaintext, err := m.decryptVaultData(data, pluginName)
	if err != nil {
		return decryptedCredential{}, err
	}

	sf, err := securefile.CreateCloexec(filepath.Base(path))
	if err != nil {
		vault.ZeroBytes(plaintext)
		return decryptedCredential{}, fmt.Errorf("create securefile: %w", err)
	}
	if err := sf.Write(plaintext); err != nil {
		vault.ZeroBytes(plaintext)
		_ = sf.Close()
		return decryptedCredential{}, fmt.Errorf("write securefile: %w", err)
	}
	vault.ZeroBytes(plaintext)
	m.secureTracker.TrackForPlugin(pluginName, sf)
	return decryptedCredential{path: sf.Path(), secureFile: sf}, nil
}

// ConfigDisabledPlugins returns a snapshot of plugins that were
// skipped during discovery because they are listed in
// plugins.disabled config.
func (m *Manager) ConfigDisabledPlugins() map[string]*Manifest {
	snapshot := make(map[string]*Manifest, len(m.configDisabled))
	for k, v := range m.configDisabled {
		snapshot[k] = v.Clone()
	}
	return snapshot
}

// decryptVaultData decrypts vault-encrypted data using the decryptor
// (if available) or falling back to the legacy vault password callback.
func (m *Manager) decryptVaultData(data []byte, context string) ([]byte, error) {
	if m.decryptor != nil {
		return m.decryptor.Decrypt(data, context)
	}

	if !vault.IsAnsibleVault(data) {
		return nil, fmt.Errorf("$WTMCP_VAULT file requires a vault decryptor — " +
			"upgrade your configuration")
	}

	if m.vaultPassword == nil {
		return nil, fmt.Errorf("encrypted credential file but no vault password configured")
	}

	header, err := vault.ParseHeader(strings.SplitN(string(data), "\n", 2)[0])
	if err != nil {
		return nil, fmt.Errorf("invalid vault file format")
	}

	password, err := m.vaultPassword(header.VaultID)
	if err != nil {
		return nil, err
	}

	plaintext, err := vault.Decrypt(data, password)
	vault.ZeroBytes(password)
	return plaintext, err
}

// LoadedPlugins returns the names of successfully loaded plugins.
func (m *Manager) LoadedPlugins() []string {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	names := make([]string, 0, len(m.handles))
	for name := range m.handles {
		names = append(names, name)
	}
	return names
}

// SessionDir returns the session directory (caller's CWD at startup).
// Empty if no session directory was determined.
func (m *Manager) SessionDir() string {
	return m.sessionDir
}

// ToolOwner returns the plugin name that owns a tool.
func (m *Manager) ToolOwner(toolName string) string {
	name, _ := m.CallTool(context.Background(), toolName)
	return name
}

// pluginVars returns the scoped variables for a plugin based on its
// credential_group. When a credential service is available, variables
// are resolved from keyring/env.d/envvar with migration-awareness.
// Otherwise, falls back to the legacy env.d groups loaded at startup.
// Returns nil if no group is declared or no matching credentials exist.
func (m *Manager) pluginVars(manifest *Manifest) map[string]string {
	if manifest.CredentialGroup == "" {
		return nil
	}

	// When a credential service is available, use it to resolve
	// variables from all sources (keyring, env.d, envvar) with
	// proper precedence based on migration state.
	if m.credentialService != nil {
		vars := m.credentialService.GetAll(manifest.CredentialGroup)
		if len(vars) > 0 {
			return vars
		}
		// Fall through to legacy env groups if credential service
		// returned nothing (backward compat).
	}

	return m.envGroups.Get(manifest.CredentialGroup)
}

func (m *Manager) resolveConfig(name string, manifest *Manifest) map[string]string {
	groupVars := m.pluginVars(manifest)
	resolved := config.ResolveVarsMap(manifest.Config, groupVars)
	if names := groupVarNames(groupVars); names != "" {
		resolved["_group_var_names"] = names
	}
	if m.cfg.CredentialsDir != "" && manifest.CredentialGroup != "" {
		credDir := filepath.Join(m.cfg.CredentialsDir, manifest.CredentialGroup)
		// With the sandbox active, nothing on the plugin side can read
		// the shadow dir — it is not in the read profile and its fds
		// are close-on-exec — so building it only keeps decrypted
		// plaintext in core memory serving no consumer. Keep
		// _credentials_dir as the real path hint. Nosandbox builds
		// keep the shadow dir, where it is the delivery mechanism for
		// vault-encrypted credential files.
		if hasVaultFiles(credDir) && (m.sbMgr == nil || !m.sbMgr.Enabled()) {
			shadowDir, err := m.buildShadowCredentialsDir(name, credDir)
			if err != nil {
				log.Printf("[%s] shadow dir failed, using original: %v", name, err)
				resolved["_credentials_dir"] = credDir
			} else {
				resolved["_credentials_dir"] = shadowDir
			}
		} else {
			resolved["_credentials_dir"] = credDir
		}
	}
	if m.workdir != "" {
		resolved["_work_dir"] = m.workdir
	}
	if m.sessionDir != "" {
		resolved["_session_dir"] = m.sessionDir
		resolved["_output_dir"] = filepath.Join(m.sessionDir, dataDir, name)
	}
	if name == "testing-farm" {
		if keys := discoverSSHPublicKeys(); keys != "" {
			resolved["_ssh_public_keys"] = keys
		}
	}
	return resolved
}

// envVarNamePattern matches environment variable names that are safe
// to embed in the comma-separated _group_var_names list. Keys that do
// not match (for example names containing commas) are skipped to keep
// the list unambiguous.
var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// groupVarNames renders the sorted, comma-separated list of
// non-empty group variable names injected as _group_var_names.
// Names only -- values never cross the process boundary. Variables
// with empty values are excluded so consumers cannot distinguish
// "declared but empty" from "configured".
func groupVarNames(vars map[string]string) string {
	if len(vars) == 0 {
		return ""
	}
	names := make([]string, 0, len(vars))
	var skipped []string
	for key, val := range vars {
		if val == "" {
			continue
		}
		if !envVarNamePattern.MatchString(key) {
			skipped = append(skipped, key)
			continue
		}
		names = append(names, key)
	}
	if len(skipped) > 0 {
		sort.Strings(skipped)
		log.Printf("credentials: excluding non-conforming variable names from _group_var_names: %s",
			strings.Join(skipped, ","))
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// discoverSSHPublicKeys reads SSH public keys from ~/.ssh/id_*.pub.
// Runs in the unsandboxed core process so plugins don't need
// filesystem access to ~/.ssh/.
func discoverSSHPublicKeys() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	pattern := filepath.Join(home, ".ssh", "id_*.pub")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return ""
	}

	const maxSSHKeys = 20

	var keys []string
	for _, m := range matches {
		// Skip symlinks — a symlink named id_evil.pub could point
		// to an arbitrary file, exfiltrating its contents to
		// Testing Farm. Note: Lstat-then-ReadFile TOCTOU gap exists
		// but is acceptable (same as source_other.go).
		info, err := os.Lstat(m)
		if err != nil || info.Mode().Type()&os.ModeSymlink != 0 {
			continue
		}
		if info.Size() > 4096 {
			continue
		}
		data, err := os.ReadFile(m) //nolint:gosec // reading public keys only, validated above
		if err != nil {
			continue
		}
		k := strings.TrimSpace(string(data))
		if k == "" {
			continue
		}
		if !hasSSHKeyPrefix(k) {
			continue
		}
		keys = append(keys, k)
		if len(keys) >= maxSSHKeys {
			log.Printf("WARNING: SSH key discovery capped at %d keys", maxSSHKeys)
			break
		}
	}
	if len(matches) > 0 && len(keys) == 0 {
		log.Printf("WARNING: found %d SSH .pub files but none passed validation", len(matches))
	}
	return strings.Join(keys, "\n")
}

func hasSSHKeyPrefix(s string) bool {
	for _, prefix := range []string{
		"ssh-rsa ", "ssh-ed25519 ", "ecdsa-sha2-", "ssh-dss ",
		"sk-ssh-ed25519 ", "sk-ecdsa-sha2-",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// hasVaultFiles reports whether any files in a directory start with
// a vault header ($ANSIBLE_VAULT; or $WTMCP_VAULT;). Only reads the
// first 15 bytes of each file to avoid loading full credential file
// contents.
func hasVaultFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		f, err := os.Open(path) //nolint:gosec // credential dir from config
		if err != nil {
			continue
		}
		header := make([]byte, 15)
		n, _ := f.Read(header)
		_ = f.Close()
		if secrets.IsEncrypted(header[:n]) {
			return true
		}
	}
	return false
}

// buildShadowCredentialsDir creates a per-plugin shadow directory
// with symlinks to credential files. Encrypted files are decrypted
// to memfd-backed securefiles (close-on-exec when the sandbox is
// active); plaintext files are symlinked to the originals. Token
// file writes follow the symlink back to the original file.
func (m *Manager) buildShadowCredentialsDir(pluginName, originalDir string) (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		var err error
		base, err = os.MkdirTemp(os.TempDir(), "wtmcp-")
		if err != nil {
			return "", fmt.Errorf("create shadow base: %w", err)
		}
		m.secureTracker.TrackDirForPlugin(pluginName+"-base", base)
	}

	shadowDir := filepath.Join(base, "wtmcp-shadow", pluginName)
	_ = os.RemoveAll(shadowDir)                           //nolint:gosec // shadowDir under XDG_RUNTIME_DIR
	if err := os.MkdirAll(shadowDir, 0o700); err != nil { //nolint:gosec
		return "", fmt.Errorf("create shadow dir: %w", err)
	}
	m.secureTracker.TrackDirForPlugin(pluginName, shadowDir)

	entries, err := os.ReadDir(originalDir)
	if err != nil {
		return "", fmt.Errorf("read credentials dir: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		originalPath := filepath.Join(originalDir, entry.Name())
		shadowPath := filepath.Join(shadowDir, entry.Name())

		fi, err := entry.Info()
		if err != nil {
			log.Printf("[%s] shadow dir: stat %s: %v", pluginName, entry.Name(), err)
			continue
		}
		if fi.Size() > 1<<20 {
			log.Printf("[%s] shadow dir: skipping oversized file %s (%d bytes)", pluginName, entry.Name(), fi.Size())
			continue
		}
		data, err := os.ReadFile(originalPath) //nolint:gosec // credential dir from config
		if err != nil {
			log.Printf("[%s] shadow dir: read %s: %v", pluginName, entry.Name(), err)
			continue
		}

		if secrets.IsEncrypted(data) {
			sfPath, err := m.decryptCredentialToSecurefile(pluginName, entry.Name(), data)
			if err != nil {
				log.Printf("[%s] shadow decrypt %s: %v", pluginName, entry.Name(), err)
				continue
			}
			if err := os.Symlink(sfPath, shadowPath); err != nil {
				return "", fmt.Errorf("symlink %s: %w", entry.Name(), err)
			}
		} else {
			if err := os.Symlink(originalPath, shadowPath); err != nil {
				return "", fmt.Errorf("symlink %s: %w", entry.Name(), err)
			}
		}
	}

	return shadowDir, nil
}

// decryptCredentialToSecurefile decrypts vault data to a
// memfd-backed securefile and returns its /proc/self/fd path for
// the shadow directory.
//
// When the sandbox is active the fd is close-on-exec: all plugins
// are prepared before any process spawns, so inheritable fds would
// place every group's decrypted credentials in every handler's fd
// table, readable via /proc/self (which the sandbox allows). In
// nosandbox builds the fd stays inheritable -- there the shadow
// dir symlink is the delivery mechanism for vault-encrypted
// credential files, and there is no sandbox boundary to defend.
func (m *Manager) decryptCredentialToSecurefile(pluginName, fileName string, data []byte) (string, error) {
	plaintext, err := m.decryptVaultData(data, pluginName)
	if err != nil {
		return "", err
	}

	var sf *securefile.SecureFile
	if m.sbMgr != nil && m.sbMgr.Enabled() {
		sf, err = securefile.CreateCloexec(fileName)
	} else {
		sf, err = securefile.Create(fileName)
	}
	if err != nil {
		vault.ZeroBytes(plaintext)
		return "", fmt.Errorf("create securefile: %w", err)
	}
	if err := sf.Write(plaintext); err != nil {
		vault.ZeroBytes(plaintext)
		_ = sf.Close()
		return "", fmt.Errorf("write securefile: %w", err)
	}
	vault.ZeroBytes(plaintext)
	m.secureTracker.TrackForPlugin(pluginName, sf)
	return sf.Path(), nil
}

// Handle returns the handle for a loaded plugin, or nil if not loaded.
func (m *Manager) Handle(name string) *Handle {
	m.handlesMu.RLock()
	defer m.handlesMu.RUnlock()
	return m.handles[name]
}

// isKerberosAuth checks if a plugin uses Kerberos auth (without variants).
// Variant-based Kerberos (like Jira's server-kerberos) goes through the
// normal resolveAuth path; only pure Kerberos plugins get a per-plugin client.
func (m *Manager) isKerberosAuth(manifest *Manifest) bool {
	authCfg := manifest.Services.Auth
	if len(authCfg.Variants) > 0 {
		return false
	}
	return authCfg.Type == "kerberos" || authCfg.Type == "kerberos/spnego"
}

// isProviderDisabled checks whether a provider type is in the disabled list,
// normalizing aliases (e.g., "kerberos" → "kerberos/spnego").
func (m *Manager) isProviderDisabled(typeName string) bool {
	return slices.Contains(m.cfg.Providers.Disabled, auth.NormalizeProviderType(typeName))
}

// checkDisabledProvider returns a reason string if the plugin's auth
// depends entirely on disabled providers. Returns "" if the plugin
// can still operate.
func (m *Manager) checkDisabledProvider(manifest *Manifest) string {
	authCfg := manifest.Services.Auth

	// No auth configured — not affected
	if authCfg.Type == "" && len(authCfg.Variants) == 0 {
		return ""
	}

	// Single-type plugin (no variants)
	if len(authCfg.Variants) == 0 {
		normalized := auth.NormalizeProviderType(authCfg.Type)
		if m.isProviderDisabled(normalized) {
			return fmt.Sprintf("auth provider %q is disabled", normalized)
		}
		return ""
	}

	// Variant-based plugin: check if the explicit selection uses a disabled provider
	vars := m.pluginVars(manifest)
	sel := config.ResolveVars(authCfg.Select, vars)

	if sel != "auto" && sel != "" {
		if v, ok := authCfg.Variants[sel]; ok {
			normalized := auth.NormalizeProviderType(v.Type)
			if m.isProviderDisabled(normalized) {
				return fmt.Sprintf("auth variant %q uses disabled provider %q", sel, normalized)
			}
		}
		return ""
	}

	// Auto-select: check if ALL variants use disabled providers
	for _, name := range authCfg.VariantOrder {
		v := authCfg.Variants[name]
		if !m.isProviderDisabled(auth.NormalizeProviderType(v.Type)) {
			return "" // at least one variant is still viable
		}
	}
	return "all auth variants use disabled providers"
}

func (m *Manager) resolveAuth(pluginName string, manifest *Manifest) auth.Provider {
	authCfg := manifest.Services.Auth
	if authCfg.Type == "" && len(authCfg.Variants) == 0 {
		return nil
	}

	credDir := m.cfg.CredentialsDir
	if credDir != "" && manifest.CredentialGroup != "" {
		credDir = filepath.Join(credDir, manifest.CredentialGroup)
	}

	vars := m.pluginVars(manifest)
	resolve := func(s string) string { return config.ResolveVars(s, vars) }
	rejectManifestFDPath := func(path string) error {
		if path != "" && auth.IsCurrentProcessFDPath(path) {
			return fmt.Errorf("fd-backed credential paths are not permitted in plugin configuration")
		}
		return nil
	}

	resolveCredPath := func(path string) (string, error) {
		if path == "" {
			return "", nil
		}
		resolved, err := auth.ResolveCredentialPath(path, credDir)
		if err != nil {
			return "", err
		}
		if auth.IsCurrentProcessFDPath(resolved) {
			return "", fmt.Errorf("fd-backed credential paths are not permitted in plugin configuration")
		}
		return resolved, nil
	}

	decryptCredFile := func(path string) (decryptedCredential, error) {
		if path == "" {
			return decryptedCredential{}, nil
		}
		decrypted, err := m.decryptCredentialIfVaultResult(pluginName, path)
		if err != nil {
			return decryptedCredential{}, err
		}
		return decrypted, nil
	}

	var safeTransport http.RoundTripper
	prepareAuthConfig := func(v AuthServiceConfig) (auth.SingleAuthConfig, error) {
		providerType := auth.NormalizeProviderType(v.Type)
		var credentialsResult, privateKeyResult decryptedCredential

		credentialsInput := resolve(v.CredentialsFile)
		if err := rejectManifestFDPath(credentialsInput); err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("credentials_file: %w", err)
		}
		credentialsFile, err := resolveCredPath(credentialsInput)
		if err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("credentials_file: %w", err)
		}
		if providerType == "oauth2" {
			credentialsResult, err = decryptCredFile(credentialsFile)
			if err != nil {
				return auth.SingleAuthConfig{}, fmt.Errorf("credentials_file: %w", err)
			}
		}

		tokenInput := resolve(v.TokenFile)
		if err := rejectManifestFDPath(tokenInput); err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("token_file: %w", err)
		}
		tokenFile, err := resolveCredPath(tokenInput)
		if err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("token_file: %w", err)
		}

		privateKeyInput := resolve(v.PrivateKeyFile)
		if err := rejectManifestFDPath(privateKeyInput); err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("private_key_file: %w", err)
		}
		privateKeyFile, err := resolveCredPath(privateKeyInput)
		if err != nil {
			return auth.SingleAuthConfig{}, fmt.Errorf("private_key_file: %w", err)
		}
		if providerType == "github_app" {
			privateKeyResult, err = decryptCredFile(privateKeyFile)
			if err != nil {
				return auth.SingleAuthConfig{}, fmt.Errorf("private_key_file: %w", err)
			}
		}

		return auth.SingleAuthConfig{
			Type:                  v.Type,
			Token:                 resolve(v.Token),
			Header:                v.Header,
			Prefix:                v.Prefix,
			Username:              resolve(v.Username),
			Password:              resolve(v.Password),
			SPN:                   resolve(v.SPN),
			Scopes:                v.Scopes,
			CredentialsFile:       credentialsResult.path,
			CredentialsSecureFile: credentialsResult.secureFile,
			TokenFile:             tokenFile,
			CredentialsDir:        credDir,
			TokenURL:              resolve(v.TokenURL),
			ClientID:              resolve(v.ClientID),
			AppID:                 resolve(v.AppID),
			InstallationID:        resolve(v.InstallationID),
			PrivateKey:            resolve(v.PrivateKey),
			PrivateKeyFile:        privateKeyResult.path,
			PrivateKeySecureFile:  privateKeyResult.secureFile,
			BaseURL:               resolve(manifest.Services.HTTP.BaseURL),
			Transport:             safeTransport,
		}, nil
	}

	// Build OAuth2 options from token encryption (if available).
	var oauth2Opts *auth.OAuth2Options
	if m.tokenEncryption != nil && manifest.CredentialGroup != "" {
		oauth2Opts = &auth.OAuth2Options{
			TokenEncryption: m.tokenEncryption,
			CredentialGroup: manifest.CredentialGroup,
			PluginName:      manifest.Name,
			TokenFileName:   manifest.Services.Auth.TokenFile,
		}
	}

	safeTransport, err := proxy.SafeTransportWithTLS(false, proxy.TLSConfig{})
	if err != nil {
		log.Printf("[%s] auth disabled: could not create safe transport: %v", manifest.Name, err)
		return nil
	}

	var variantCfg auth.VariantConfig
	variantCfg.OAuth2Opts = oauth2Opts

	if len(authCfg.Variants) > 0 {
		variantCfg.Select = resolve(authCfg.Select)
		variantCfg.Variants = make(map[string]auth.SingleAuthConfig)

		// Prepare only the explicitly selected variant. Invalid unselected
		// variants must not disable a valid explicit selection.
		if variantCfg.Select != "" && variantCfg.Select != "auto" {
			if v, ok := authCfg.Variants[variantCfg.Select]; ok {
				prepared, err := prepareAuthConfig(v)
				if err != nil {
					log.Printf("[%s] auth variant %q rejected: %v", manifest.Name, variantCfg.Select, err)
					return nil
				}
				variantCfg.Variants[variantCfg.Select] = prepared
				variantCfg.VariantOrder = []string{variantCfg.Select}
			}
		} else {
			// Filter out variants whose provider is disabled or whose
			// credential configuration is invalid.
			for _, name := range authCfg.VariantOrder {
				v := authCfg.Variants[name]
				if m.isProviderDisabled(auth.NormalizeProviderType(v.Type)) {
					log.Printf("[%s] skipping variant %q: provider %q is disabled",
						manifest.Name, name, auth.NormalizeProviderType(v.Type))
					continue
				}
				prepared, err := prepareAuthConfig(v)
				if err != nil {
					log.Printf("[%s] skipping auth variant %q: %v", manifest.Name, name, err)
					continue
				}
				variantCfg.VariantOrder = append(variantCfg.VariantOrder, name)
				variantCfg.Variants[name] = prepared
			}
		}
	} else {
		// Single auth type — resolve vars and wrap as a single
		// variant so ResolveVariant gets the full config.
		prepared, err := prepareAuthConfig(authCfg)
		if err != nil {
			log.Printf("[%s] auth configuration rejected: %v", manifest.Name, err)
			return nil
		}
		variantCfg.Select = "default"
		variantCfg.VariantOrder = []string{"default"}
		variantCfg.Variants = map[string]auth.SingleAuthConfig{"default": prepared}
	}

	provider, err := auth.ResolveVariant(variantCfg)
	if err != nil {
		if authCfg.Optional {
			log.Printf("[%s] optional auth unavailable; using anonymous access", manifest.Name)
			return nil
		}
		log.Printf("[%s] auth disabled: variant resolution failed (plugin will return 401 on all requests): %v", manifest.Name, err)
		return nil
	}
	if authCfg.Optional && !provider.Available() {
		log.Printf("[%s] optional auth unavailable; using anonymous access", manifest.Name)
		return nil
	}
	return provider
}

func (m *Manager) topologicalSort() ([]string, map[string]string, error) {
	// Pre-filter: skip plugins with unresolvable or skipped
	// dependencies. Propagate transitively until stable.
	// Track root-cause reasons so disabled stubs are actionable.
	skipped := make(map[string]bool)
	reasons := make(map[string]string) // name → root-cause reason
	changed := true
	for changed {
		changed = false
		for name, manifest := range m.manifests {
			if skipped[name] {
				continue
			}
			for _, dep := range manifest.DependsOn {
				if _, exists := m.manifests[dep]; !exists {
					reasons[name] = fmt.Sprintf("requires unavailable plugin %q", dep)
					skipped[name] = true
					changed = true
					break
				}
				if skipped[dep] {
					// Use root cause from the dependency, not "depends on skipped"
					reasons[name] = DisabledByDependencyPrefix + fmt.Sprintf("%q", dep) + DisabledByDependencyMiddle + reasons[dep]
					skipped[name] = true
					changed = true
					break
				}
			}
		}
	}

	// Build adjacency from depends_on (excluding skipped)
	deps := make(map[string][]string)
	for name, manifest := range m.manifests {
		if skipped[name] {
			continue
		}
		deps[name] = manifest.DependsOn
	}

	var sorted []string
	visited := make(map[string]bool)
	visiting := make(map[string]bool)

	var visit func(string) error
	visit = func(name string) error {
		if visited[name] {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("circular dependency involving %s", name)
		}
		visiting[name] = true

		for _, dep := range deps[name] {
			if err := visit(dep); err != nil {
				return err
			}
		}

		visiting[name] = false
		visited[name] = true
		sorted = append(sorted, name)
		return nil
	}

	// Visit all plugins, sorted by priority for deterministic order
	names := m.sortedByPriority()
	for _, name := range names {
		if skipped[name] {
			continue
		}
		if err := visit(name); err != nil {
			return nil, nil, err
		}
	}

	return sorted, reasons, nil
}

// dependencyLevels groups plugin names by their topological depth so
// that all plugins in the same level can be started in parallel. Level 0
// contains plugins with no dependencies; level N contains plugins whose
// deepest dependency is at level N-1.
//
// The sorted input must be a valid topological ordering (from
// topologicalSort), guaranteeing that each plugin's dependencies appear
// before it. Within each level, the original sorted order is preserved.
func (m *Manager) dependencyLevels(sorted []string) [][]string {
	depth := make(map[string]int, len(sorted))
	for _, name := range sorted {
		d := 0
		for _, dep := range m.manifests[name].DependsOn {
			if ld, ok := depth[dep]; ok && ld+1 > d {
				d = ld + 1
			}
		}
		depth[name] = d
	}

	// Group by depth, preserving sorted order within each level.
	var levels [][]string
	for _, name := range sorted {
		d := depth[name]
		for len(levels) <= d {
			levels = append(levels, nil)
		}
		levels[d] = append(levels[d], name)
	}
	return levels
}

func (m *Manager) sortedByPriority() []string {
	type entry struct {
		name     string
		priority int
	}
	var entries []entry
	for name, manifest := range m.manifests {
		entries = append(entries, entry{name: name, priority: manifest.Priority})
	}
	// Simple insertion sort — plugin count is small
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].priority < entries[j-1].priority; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.name
	}
	return names
}

// pluginDirs holds the EvalSymlinks-resolved directories for a plugin.
type pluginDirs struct {
	outputDir string
	tmpDir    string
}

// serviceHandlerImpl implements ServiceHandler by delegating to proxy, cache, and fileio.
type serviceHandlerImpl struct {
	proxy *proxy.Proxy
	cache cache.Store
	dirs  sync.Map // pluginName -> pluginDirs
}

func (s *serviceHandlerImpl) HandleHTTP(ctx context.Context, pluginName string, req protocol.Message) protocol.Message {
	return s.proxy.Execute(ctx, pluginName, req)
}

func (s *serviceHandlerImpl) HandleCache(ctx context.Context, pluginName string, req protocol.Message) protocol.Message {
	namespace := pluginName // default namespace

	switch req.Type {
	case protocol.TypeCacheGet:
		if err := cache.ValidateKey(req.Key); err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		value, hit, err := s.cache.Get(ctx, namespace, req.Key)
		if err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		h := hit
		resp := protocol.Message{ID: req.ID, Type: protocol.TypeCacheGet, Hit: &h}
		if hit {
			resp.Value = value
		}
		return resp

	case protocol.TypeCacheSet:
		if err := cache.ValidateKey(req.Key); err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		ttl := time.Duration(0)
		if req.TTL != nil {
			ttl = time.Duration(*req.TTL) * time.Second
		}
		err := s.cache.Set(ctx, namespace, req.Key, req.Value, ttl)
		ok := err == nil
		resp := protocol.Message{ID: req.ID, Type: protocol.TypeCacheSet, OK: &ok}
		if err != nil {
			resp.Error = &protocol.Error{Code: "cache_error", Message: err.Error()}
		}
		return resp

	case protocol.TypeCacheDel:
		if err := cache.ValidateKey(req.Key); err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		deleted, err := s.cache.Del(ctx, namespace, req.Key)
		if err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		ok := true
		return protocol.Message{ID: req.ID, Type: protocol.TypeCacheDel, OK: &ok, Deleted: &deleted}

	case protocol.TypeCacheList:
		keys, err := s.cache.List(ctx, namespace, req.Pattern)
		if err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		return protocol.Message{ID: req.ID, Type: protocol.TypeCacheList, Keys: keys}

	case protocol.TypeCacheFlush:
		// Namespace is intentionally hardcoded to pluginName (not
		// CacheNamespace()) for security isolation between plugins.
		count, err := s.cache.Flush(ctx, namespace)
		if err != nil {
			return cacheError(req.ID, req.Type, err)
		}
		ok := true
		return protocol.Message{ID: req.ID, Type: protocol.TypeCacheFlush, OK: &ok, Count: &count}

	default:
		return protocol.Message{
			ID:    req.ID,
			Type:  req.Type,
			Error: &protocol.Error{Code: "unknown_cache_op", Message: "unknown cache operation: " + req.Type},
		}
	}
}

func (s *serviceHandlerImpl) HandleFileIO(ctx context.Context, pluginName string, req protocol.Message) protocol.Message {
	v, ok := s.dirs.Load(pluginName)
	if !ok {
		return fileIOError(req.ID, req.Type, "plugin not configured for file I/O")
	}
	dirs := v.(pluginDirs)

	switch req.Type {
	case protocol.TypeFileWrite:
		if access := proxy.ToolAccessFromContext(ctx); access == "read" && !proxy.LocalWriteFromContext(ctx) {
			return fileIOError(req.ID, req.Type, "read-only tool cannot write files")
		}
		writeReq := fileio.WriteRequest{
			Path:        req.Path,
			Content:     req.Content,
			HasContent:  req.HasContent,
			SourcePath:  req.SourcePath,
			Encoding:    req.BodyEncoding,
			Permissions: req.Permissions,
			Mkdir:       req.Mkdir,
		}
		cfg := fileio.Config{
			OutputDir: dirs.outputDir,
			TmpDir:    dirs.tmpDir,
		}
		result, err := fileio.WriteFile(cfg, writeReq)
		if err != nil {
			return fileIOError(req.ID, req.Type, err.Error())
		}
		size := result.Size
		return protocol.Message{
			ID:   req.ID,
			Type: protocol.TypeFileWriteResponse,
			Path: result.Path,
			Size: &size,
		}

	case protocol.TypeFileRead:
		readReq := fileio.ReadRequest{
			Path:     req.Path,
			Encoding: req.BodyEncoding,
		}
		cfg := fileio.Config{
			OutputDir: dirs.outputDir,
			TmpDir:    dirs.tmpDir,
		}
		result, err := fileio.ReadFile(cfg, readReq)
		if err != nil {
			return fileIOError(req.ID, req.Type, err.Error())
		}
		return protocol.Message{
			ID:      req.ID,
			Type:    protocol.TypeFileReadResponse,
			Content: result.Content,
			Path:    result.Path,
		}

	default:
		return fileIOError(req.ID, req.Type, "unknown file I/O operation: "+req.Type)
	}
}

// registerPluginDirs stores EvalSymlinks-resolved directories for a plugin.
func (s *serviceHandlerImpl) registerPluginDirs(name, outputDir, tmpDir string) {
	s.dirs.Store(name, pluginDirs{outputDir: outputDir, tmpDir: tmpDir})
}

// unregisterPluginDirs removes a plugin's directory registration.
func (s *serviceHandlerImpl) unregisterPluginDirs(name string) {
	s.dirs.Delete(name)
}

func cacheError(id, msgType string, err error) protocol.Message {
	return protocol.Message{
		ID:    id,
		Type:  msgType,
		Error: &protocol.Error{Code: "cache_error", Message: err.Error()},
	}
}

// CredentialService returns the credential resolution service, or nil
// if it was not initialised (e.g., keyring unavailable at startup).
func (m *Manager) CredentialService() *credentials.Service {
	return m.credentialService
}

// TokenEncryption returns the token encryption handler, or nil if
// the keyring is unavailable.
func (m *Manager) TokenEncryption() *credentials.TokenEncryption {
	return m.tokenEncryption
}

// vaultPasswordEnvFiles snapshots the value of the env var that
// carries a vault password file path: WTMCP_VAULT_PASSWORD_FILE.
// Captured at manager construction, before the first resolve
// consumes and unsets it, so sanitizeReason can redact the path
// from LLM-visible reasons. Per-ID vars
// (WTMCP_VAULT_PASSWORD_<ID>) hold the password itself, not a
// path, and must never be collected: using a password as a
// redaction needle would disclose it through the marker's
// position and could destroy the vault-failure mask substring.
func vaultPasswordEnvFiles() []string {
	var paths []string
	if val := os.Getenv("WTMCP_VAULT_PASSWORD_FILE"); val != "" {
		paths = append(paths, val)
	}
	return paths
}

// vaultPasswordEnvFilesFrom adds paths the resolver consumed before
// this manager existed (non-lazy startup), so the reason sanitizer
// can redact them.
func vaultPasswordEnvFilesFrom(opts config.EnvLoadOptions) []string {
	paths := vaultPasswordEnvFiles()
	if opts.VaultPasswordEnvFiles != nil {
		paths = append(paths, opts.VaultPasswordEnvFiles()...)
	}
	return paths
}
