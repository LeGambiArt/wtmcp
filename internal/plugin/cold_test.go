package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/LeGambiArt/wtmcp/internal/auth"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/secrets"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"github.com/LeGambiArt/wtmcp/internal/secrets/wtmcpvault"
)

// countingResolver wraps a vault password resolver and counts
// calls: the lazy-start oracle. Any decryption attempt calls it,
// so "cold startup" is pinned as exactly zero calls.
func countingResolver(password string) (resolve func(string) ([]byte, error), count *atomic.Int64) { //nolint:unparam // shared test helper
	count = &atomic.Int64{}
	resolve = func(_ string) ([]byte, error) {
		count.Add(1)
		return []byte(password), nil
	}
	return
}

func encryptEnvFile(t *testing.T, envDir, group, password string) { //nolint:unparam // shared test helper
	t.Helper()
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(group + "_TOKEN=" + group + "-secret\n")
	encrypted, err := vault.Encrypt(plaintext, []byte(password))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(envDir, group+".env"), encrypted, 0o600); err != nil {
		t.Fatal(err)
	}
}

func lazyTestManager(t *testing.T, resolver func(string) ([]byte, error)) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolver}, "")
	return m, dir
}

const coldManifest = `
name: cold-plugin
version: "1.0.0"
description: "Cold plugin"
execution: persistent
handler: ./handler.sh
credential_group: cold
tools:
  - name: cold_tool
    description: "a tool"
`

const coldDepManifest = `
name: cold-dep
version: "1.0.0"
description: "Cold dependency"
execution: persistent
handler: ./handler.sh
credential_group: cold
depends_on: [cold-plugin]
tools:
  - name: cold_dep_tool
    description: "a tool"
`

func TestLazyStart_ColdStartupDecryptsNothing(t *testing.T) {
	// A/B oracle: with lazy start, an encrypted env.d group and a
	// plugin declaring it, LoadAll+StartPending leave the plugin
	// cold with zero vault password resolutions. Eager mode (the
	// twin below) resolves once.
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if got := count.Load(); got != 0 {
		t.Fatalf("lazy startup resolved the vault password %d times; want 0", got)
	}
	if !m.IsCold("cold-plugin") {
		t.Fatal("plugin should be cold after lazy LoadAll")
	}
	if len(m.LoadedPlugins()) != 0 {
		t.Fatalf("loaded plugins = %v; want none", m.LoadedPlugins())
	}
}

func TestLazyStart_EagerTwinResolvesOnce(t *testing.T) {
	// The lazy=false twin of the test above: same fixture, bulk
	// decryption at startup, plugin started.
	resolve, count := countingResolver("pw")
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	encryptEnvFile(t, envDir, "cold", "pw")
	cfg := config.DefaultConfig()
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	// Eager mode mirrors main.go: the bulk env load happens before
	// the manager is constructed.
	envResult, err := config.LoadEnvGroups(envDir, config.EnvLoadOptions{VaultPassword: resolve})
	if err != nil {
		t.Fatalf("LoadEnvGroups: %v", err)
	}
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, envResult.Groups, envResult.Errors, envResult.DirError, dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if got := count.Load(); got != 1 {
		t.Fatalf("eager startup resolved the vault password %d times; want 1", got)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("eager mode must not mark plugins cold")
	}
	if len(m.LoadedPlugins()) != 1 {
		t.Fatalf("loaded plugins = %v; want [cold-plugin]", m.LoadedPlugins())
	}
}

func TestLazyStart_StartColdOnFirstUse(t *testing.T) {
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("StartCold: %v", err)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("plugin should be started after StartCold")
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("vault resolutions = %d; want 1", got)
	}

	// The decrypted group must reach the plugin's vars.
	m.handlesMu.RLock()
	vars := m.envGroups["cold"]
	m.handlesMu.RUnlock()
	if vars == nil || vars["cold_TOKEN"] != "cold-secret" {
		t.Fatalf("env group not loaded into the manager: %v", vars)
	}
}

func TestLazyStart_ConcurrentCallersSingleFlight(t *testing.T) {
	// N concurrent first callers: one start, one decryption, all
	// succeed.
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- m.StartCold(context.Background(), "cold-plugin")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent StartCold: %v", err)
		}
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("vault resolutions = %d; want 1 (single flight)", got)
	}
}

func TestLazyStart_DecryptFailureDisablesWithReason(t *testing.T) {
	calls := &atomic.Int64{}
	resolve := func(_ string) ([]byte, error) {
		calls.Add(1)
		return nil, fmt.Errorf("vault password source failed: broker denied")
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("expected StartCold failure")
	}
	dp, ok := m.DisabledPlugins()["cold-plugin"]
	if !ok {
		t.Fatal("plugin should be disabled after decrypt failure")
	}
	if !strings.Contains(dp.Reason, "broker denied") {
		t.Errorf("disable reason = %q; want the resolver reason", dp.Reason)
	}

	// A disabled plugin is not cold: StartCold no-ops and the
	// dispatch layer surfaces the disable reason.
	if err := m.StartCold(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("StartCold on a disabled plugin should no-op, got: %v", err)
	}

	// The sticky envErrors entry makes a SIBLING plugin of the same
	// group fail fast without re-executing the broker (mirroring
	// the eager fail-fast).
	siblingManifest := strings.ReplaceAll(coldManifest, "cold-plugin", "cold-sibling")
	siblingManifest = strings.ReplaceAll(siblingManifest, "cold_tool", "cold_sibling_tool")
	createPluginWithManifest(t, dir, "cold-sibling", siblingManifest)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("re-Discover: %v", err)
	}
	before := calls.Load()
	if err := m.StartCold(context.Background(), "cold-sibling"); err == nil {
		t.Fatal("expected sibling cold start to fail fast")
	} else if !strings.Contains(err.Error(), "broker denied") {
		t.Errorf("sibling error = %v; want the cached resolver reason", err)
	}
	if calls.Load() != before {
		t.Errorf("broker re-executed for the sibling; want fail-fast via envErrors")
	}
}

func TestLazyStart_CallerCancellationIsRetryable(t *testing.T) {
	// A caller that gives up mid-start must not disable the plugin
	// or poison the flight: the next caller retries and succeeds.
	release := make(chan struct{})
	resolve := func(_ string) ([]byte, error) {
		<-release
		return []byte("pw"), nil
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := m.StartCold(ctx, "cold-plugin")
	if err == nil {
		t.Fatal("expected caller timeout error")
	}
	if !errors.Is(err, ErrColdStartAbandoned) {
		t.Fatalf("abandoned start must carry the abandonment sentinel, got: %v", err)
	}
	if _, disabled := m.DisabledPlugins()["cold-plugin"]; disabled {
		t.Fatal("caller cancellation must not disable the plugin")
	}
	close(release)

	// The in-flight start itself completes under the detached
	// context; poll briefly for it, then a fresh caller is a no-op
	// success (plugin started).
	deadline := time.Now().Add(5 * time.Second)
	for m.IsCold("cold-plugin") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("detached start did not complete after caller gave up")
	}
	if err := m.StartCold(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("retry after cancellation: %v", err)
	}
}

func TestLazyStart_ReloadKeepsPluginCold(t *testing.T) {
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.Reload(context.Background(), "cold-plugin"); !errors.Is(err, ErrPluginCold) {
		t.Fatalf("cold Reload must return the cold sentinel (a deliberate no-op, not nil), got: %v", err)
	}
	if !m.IsCold("cold-plugin") {
		t.Fatal("Reload must leave a cold plugin cold")
	}
	if got := count.Load(); got != 0 {
		t.Fatalf("cold Reload resolved the vault password %d times; want 0", got)
	}
}

// still waiting to start must say so: "nothing to reload" would be
// a lie while the unlock ceremony the caller triggered is still
// running. The flight is REAL (admitted through StartCold and held
// at the admission gate before it takes reloadMu), so the test also
// pins the ordering the peek depends on: admission happens before
// reloadMu, and a reload holding reloadMu can always see an
// admitted-but-not-started flight.
func TestLazyStart_ReloadDuringStartReturnsStarting(t *testing.T) {
	gate := make(chan struct{})
	prevGate := coldStartAdmissionGate
	coldStartAdmissionGate = func() { <-gate }
	defer func() { coldStartAdmissionGate = prevGate }()

	m, dir := lazyTestManager(t, func(string) ([]byte, error) {
		return []byte("pw"), nil
	})
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	done := startColdAsync(m, "cold-plugin")
	waitForColdFlight(t, m, "cold-plugin")

	if err := m.Reload(context.Background(), "cold-plugin"); !errors.Is(err, ErrPluginStarting) {
		t.Fatalf("reload during an admitted flight must return the starting sentinel, got: %v", err)
	}

	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("cold start failed after release: %v", err)
	}
}

// waitForColdFlight blocks until a cold-start flight for name is
// admitted, so a test can assert against the in-flight state.
func waitForColdFlight(t *testing.T, m *Manager, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		m.coldMu.Lock()
		_, ok := m.coldInflight[name]
		m.coldMu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("cold-start flight was never admitted")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestLazyStart_FlightPastJoinBailsAtRecheck pins the shutdown
// contract when a flight's vault unlock outlives the join window:
// the join times out, shutdown completes, and when the unlock then
// lands the flight must bail at the post-unlock re-check — the
// ErrShuttingDown sentinel, no handle, no disable entry, no proxy
// residue — instead of resuming into teardown (preparePlugin
// creating securefiles, an exec the insert check would only catch
// after the fact).
func TestLazyStart_FlightPastJoinBailsAtRecheck(t *testing.T) {
	release := make(chan struct{})
	resolve := func(_ string) ([]byte, error) {
		<-release
		return []byte("pw"), nil
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	// A handler that leaves a trace when it execs. Contract pin,
	// not a single-layer discriminator: coldCtx cancellation aborts
	// the exec independently of the re-checks, so the marker stays
	// absent through either guard; what this test pins is the
	// OUTCOME (sentinel returned, no residue) across the layered
	// defenses.
	marker := filepath.Join(dir, "executed")
	pluginDir := filepath.Join(dir, "cold-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	handler := "#!/bin/sh\ntouch " + marker + "\necho hi\n"
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(handler), 0o755); err != nil { //nolint:gosec // test handler must be executable
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(coldManifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	m.cfg.Plugins.ShutdownTimeout = 50 * time.Millisecond

	done := startColdAsync(m, "cold-plugin")
	waitForColdFlight(t, m, "cold-plugin")

	shutdownDone := make(chan struct{})
	go func() {
		m.ShutdownAll(context.Background())
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown must return after the join timeout, not wait for the parked flight")
	}

	// The unlock lands after teardown: the flight bails at the
	// re-check, never reaching preparePlugin.
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("flight past the join window must bail with the shutdown sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight did not return after the unlock landed")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the flight must not exec the handler after shutdown: the re-check must fire before preparePlugin")
	}
}

// TestLazyStart_FlightPastJoinClosedResolverNoDisable pins the
// error-path guard: production wiring closes the vault resolver
// before ShutdownAll, so a flight parked at the unlock resumes to a
// closed-resolver error. That must return the shutdown sentinel —
// NOT a disable entry (shutdown is not a plugin defect, and a
// disable here would cascade to dependents as dependency entries).
func TestLazyStart_FlightPastJoinClosedResolverNoDisable(t *testing.T) {
	release := make(chan struct{})
	resolve := func(_ string) ([]byte, error) {
		<-release
		return nil, errors.New("vault password resolver is closed")
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	m.cfg.Plugins.ShutdownTimeout = 50 * time.Millisecond

	done := startColdAsync(m, "cold-plugin")
	waitForColdFlight(t, m, "cold-plugin")

	shutdownDone := make(chan struct{})
	go func() {
		m.ShutdownAll(context.Background())
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown must return after the join timeout")
	}

	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("a flight resumed into a closed resolver during shutdown must return the sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight did not return after the unlock failed")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
}

// TestLazyStart_DepAlreadyDisabledComposedReason covers the
// dep-already-disabled branch of the cold-start walk: a dependency
// disabled before the dependent's first use must disable the
// dependent with the composed dependency reason — the same
// attribution the walk-time branch produces, and the only reason a
// caller ever sees for this state.
func TestLazyStart_DepAlreadyDisabledComposedReason(t *testing.T) {
	m, dir := lazyTestManager(t, func(string) ([]byte, error) {
		return []byte("pw"), nil
	})
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)
	createPluginWithManifest(t, dir, "cold-dep", coldDepManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	// The dependency disabled out-of-band (a failed start, an
	// operator action) before the dependent's first use.
	depReason := "env group cold: vault password command failed: exit 1"
	m.SetDisabledPlugin("cold-plugin", depReason)

	err := m.StartCold(context.Background(), "cold-dep")
	if err == nil {
		t.Fatal("starting a dependent of a disabled plugin must fail")
	}
	want := `requires plugin "cold-plugin" which is disabled: ` + depReason
	dp, ok := m.DisabledPlugins()["cold-dep"]
	if !ok {
		t.Fatal("the dependent must be disabled with the composed reason")
	}
	if dp.Reason != want {
		t.Fatalf("composed reason = %q, want %q", dp.Reason, want)
	}
	if m.IsCold("cold-dep") {
		t.Fatal("the dependent must be disabled, not cold")
	}
}

// TestLazyStart_RetryWindowRevivesAfterExpiry crosses the retry
// window seam end to end: a real broker fails (plugin disabled with
// the vault reason), the operator fixes the broker, the transient
// window passes, and plugin_reload must re-exec and revive the
// plugin — the exact recovery the masked text prescribes.
func TestLazyStart_RetryWindowRevivesAfterExpiry(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	marker := filepath.Join(dir, "unlocked")
	broker := filepath.Join(dir, "broker.sh")
	script := "#!/bin/sh\nif [ -e \"" + marker + "\" ]; then echo pw; else echo broker-boom >&2; exit 1; fi\n"
	if err := os.WriteFile(broker, []byte(script), 0o700); err != nil { //nolint:gosec // test broker must be executable
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	cfg.Secrets.VaultPasswordCommand = []string{broker}
	resolve, closer := config.ResolveVaultPassword(cfg)
	defer func() { _ = closer.Close() }()

	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")
	encryptEnvFile(t, envDir, "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	// First start: the broker fails, the plugin disables with the
	// vault reason.
	if err := m.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("first cold start must fail while the broker is broken")
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("plugin must be disabled, not cold, after the failed start")
	}

	// The operator fixes the broker; the transient window passes.
	if err := os.WriteFile(marker, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	restore := config.SetVaultClockForTest(func() time.Time {
		return now.Add(10 * time.Minute)
	})
	defer restore()

	if err := m.Reload(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("reload after the retry window must revive the plugin, got: %v", err)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("plugin must be loaded after the successful reload")
	}
	if _, disabled := m.DisabledPlugins()["cold-plugin"]; disabled {
		t.Fatal("the disable entry must be gone after the successful reload")
	}
}

func TestLazyStart_DependencyChainStartsDepsFirst(t *testing.T) {
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)
	createPluginWithManifest(t, dir, "cold-dep", coldDepManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-dep"); err != nil {
		t.Fatalf("StartCold dependent: %v", err)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("dependency must have been started before the dependent")
	}
	if m.IsCold("cold-dep") {
		t.Fatal("dependent should be started")
	}
}

func TestLazyStart_ShutdownDuringColdStart(t *testing.T) {
	release := make(chan struct{})
	parked := make(chan struct{})
	var parkOnce sync.Once
	park := func() { parkOnce.Do(func() { close(parked) }) }
	resolve := func(_ string) ([]byte, error) {
		// Signal that the flight is admitted, holds reloadMu, and is
		// parked in the vault resolution — the deterministic
		// replacement for a timing sleep (a sleep races admission
		// under CI load: ShutdownAll could snapshot before the flight
		// registers and the join assertion goes vacuous).
		park()
		<-release
		return []byte("pw"), nil
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	done := make(chan error, 1)
	go func() { done <- m.StartCold(context.Background(), "cold-plugin") }()

	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("flight never reached the vault resolution")
	}
	shutdownDone := make(chan struct{})
	go func() {
		m.ShutdownAll(context.Background())
		close(shutdownDone)
	}()

	// Shutdown must join the admitted flight: it cannot return while
	// the start it is tearing down is still in flight.
	select {
	case <-shutdownDone:
		t.Fatal("shutdown must wait for the in-flight cold start")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)

	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not return after the flight finished")
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cold start during shutdown must fail")
		}
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("cold start during shutdown must fail with the shutdown sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cold start did not return after shutdown")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")

	// A second StartCold after shutdown must fail promptly on the
	// sentinel — no hang on a stale flight.
	select {
	case err := <-startColdAsync(m, "cold-plugin"):
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("second StartCold after shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second StartCold after shutdown did not return")
	}
}

// assertNotLoadedAfterShutdown pins the shutdown-abort invariants:
// no handle, no disable entry (shutdown is not a plugin defect),
// and no proxy registration left behind.
func assertNotLoadedAfterShutdown(t *testing.T, m *Manager, name string) {
	t.Helper()
	m.handlesMu.RLock()
	_, hasHandle := m.handles[name]
	_, disabled := m.disabled[name]
	m.handlesMu.RUnlock()
	if hasHandle {
		t.Fatal("no handle may be registered after shutdown")
	}
	if disabled {
		t.Fatal("shutdown must not disable the plugin — it is not a plugin defect")
	}
	if m.proxy.HasPlugin(name) {
		t.Fatal("shutdown-aborted load must unregister its proxy entry")
	}
}

func startColdAsync(m *Manager, name string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.StartCold(context.Background(), name) }()
	return done
}

// disabledProviderManager builds a lazy manager with the given
// providers.disabled list, mirroring lazyTestManager.
func disabledProviderManager(t *testing.T, disabled []string) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	cfg.Providers.Disabled = disabled
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: func(_ string) ([]byte, error) {
			return []byte("pw"), nil
		}}, "")
	return m, dir
}

const coldKrbManifest = `
name: cold-krb
version: "1.0.0"
description: "Cold kerberos plugin"
execution: persistent
handler: ./handler.sh
services:
  auth:
    type: kerberos/spnego
    spn: "HTTP@host"
tools:
  - name: krb_tool
    description: "a tool"
`

const coldVariantManifest = `
name: cold-variant
version: "1.0.0"
description: "Cold variant-auth plugin"
execution: persistent
handler: ./handler.sh
credential_group: cold
services:
  auth:
    select: "${AUTH_SELECT}"
    variants:
      cloud:
        type: bearer
        token: "tok"
      server-kerberos:
        type: kerberos/spnego
        spn: "HTTP@host"
tools:
  - name: variant_tool
    description: "a tool"
`

// TestLazyStart_DisabledProviderParity pins that providers.disabled
// disables a plugin on cold start with the same reason eager mode
// produces. The variant case pins the check placement: it must run
// after the env group loads, or the env-resolved select cannot be
// seen and a disabled-provider variant slips through.
func TestLazyStart_DisabledProviderParity(t *testing.T) {
	t.Run("single-type", func(t *testing.T) {
		m, dir := disabledProviderManager(t, []string{"kerberos/spnego"})
		createPluginWithManifest(t, dir, "cold-krb", coldKrbManifest)

		if err := m.Discover([]string{dir}, ""); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if err := m.LoadAll(context.Background()); err != nil {
			t.Fatalf("LoadAll: %v", err)
		}
		if !m.IsCold("cold-krb") {
			t.Fatal("plugin should be cold after lazy LoadAll")
		}

		err := m.StartCold(context.Background(), "cold-krb")
		if err == nil {
			t.Fatal("StartCold must fail for a disabled provider")
		}
		if !strings.Contains(err.Error(), `provider "kerberos/spnego" is disabled`) {
			t.Fatalf("StartCold error should carry the provider reason, got: %v", err)
		}
		dp, ok := m.DisabledPlugins()["cold-krb"]
		if !ok {
			t.Fatal("plugin must be disabled after the failed cold start")
		}
		if !strings.Contains(dp.Reason, `provider "kerberos/spnego" is disabled`) {
			t.Fatalf("disable reason should mention the provider, got: %s", dp.Reason)
		}
		if m.Handle("cold-krb") != nil {
			t.Fatal("plugin must not have a handle")
		}
	})

	t.Run("env-resolved variant select", func(t *testing.T) {
		m, dir := disabledProviderManager(t, []string{"kerberos/spnego"})
		envDir := filepath.Join(dir, "env.d")
		if err := os.MkdirAll(envDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(envDir, "cold.env"),
			[]byte("AUTH_SELECT=server-kerberos\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		createPluginWithManifest(t, dir, "cold-variant", coldVariantManifest)

		if err := m.Discover([]string{dir}, ""); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if err := m.LoadAll(context.Background()); err != nil {
			t.Fatalf("LoadAll: %v", err)
		}

		err := m.StartCold(context.Background(), "cold-variant")
		if err == nil {
			t.Fatal("StartCold must fail when the selected variant uses a disabled provider")
		}
		if !strings.Contains(err.Error(), `variant "server-kerberos" uses disabled provider`) {
			t.Fatalf("error should name the selected variant, got: %v", err)
		}
		dp, ok := m.DisabledPlugins()["cold-variant"]
		if !ok {
			t.Fatal("plugin must be disabled after the failed cold start")
		}
		if !strings.Contains(dp.Reason, `variant "server-kerberos" uses disabled provider`) {
			t.Fatalf("disable reason should name the selected variant, got: %s", dp.Reason)
		}
	})

	t.Run("no disabled provider starts", func(t *testing.T) {
		m, dir := disabledProviderManager(t, nil)
		createPluginWithManifest(t, dir, "cold-krb", coldKrbManifest)

		if err := m.Discover([]string{dir}, ""); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if err := m.LoadAll(context.Background()); err != nil {
			t.Fatalf("LoadAll: %v", err)
		}
		if err := m.StartCold(context.Background(), "cold-krb"); err != nil {
			t.Fatalf("StartCold: %v", err)
		}
		if m.Handle("cold-krb") == nil {
			t.Fatal("plugin should have started")
		}
	})
}

// TestLazyStart_DependencyDisabledProvider pins that a dependent is
// disabled (not retried forever) when its dependency's cold start
// fails on a disabled provider.
func TestLazyStart_DependencyDisabledProvider(t *testing.T) {
	m, dir := disabledProviderManager(t, []string{"kerberos/spnego"})
	createPluginWithManifest(t, dir, "cold-krb", coldKrbManifest)
	createPluginWithManifest(t, dir, "cold-dependent", `
name: cold-dependent
version: "1.0.0"
description: "Dependent of the kerberos plugin"
execution: persistent
handler: ./handler.sh
depends_on: [cold-krb]
tools:
  - name: dependent_tool
    description: "a tool"
`)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}

	err := m.StartCold(context.Background(), "cold-dependent")
	if err == nil {
		t.Fatal("StartCold must fail when the dependency is disabled")
	}
	if !strings.Contains(err.Error(), "cold-krb") {
		t.Fatalf("error should name the dependency, got: %v", err)
	}
	dp, ok := m.DisabledPlugins()["cold-dependent"]
	if !ok {
		t.Fatal("dependent must be disabled, not left cold for retry")
	}
	if !strings.Contains(dp.Reason, `requires plugin "cold-krb" which is disabled`) {
		t.Fatalf("dependent reason should use the root-cause form, got: %s", dp.Reason)
	}
	if !strings.Contains(dp.Reason, `provider "kerberos/spnego" is disabled`) {
		t.Fatalf("dependent reason should carry the dependency's root cause, got: %s", dp.Reason)
	}
	if _, ok := m.DisabledPlugins()["cold-krb"]; !ok {
		t.Fatal("dependency must be disabled with its own reason")
	}
}

// TestLazyStart_AuthProviderEagerLoaded pins the documented lazy-start
// trade-off: auth-providing plugins (and their credential groups) load
// eagerly so domain routing and auth bindings exist at startup.
func TestLazyStart_AuthProviderEagerLoaded(t *testing.T) {
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "auth-provider", `
name: auth-provider
version: "1.0.0"
description: "Auth provider"
execution: persistent
handler: ./handler.sh
credential_group: cold
provides:
  auth:
    type: custom-token
    description: "custom token auth"
tools:
  - name: auth_tool
    description: "a tool"
`)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if m.IsCold("auth-provider") {
		t.Fatal("auth provider must load eagerly under lazy start")
	}
	if m.Handle("auth-provider") == nil {
		t.Fatal("auth provider should have a handle after LoadAll")
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("vault resolutions = %d; want exactly 1 (eager credential group)", got)
	}
}

// TestLazyStart_AuthProviderEagerFailureDisables pins that an auth
// provider whose credential group fails to decrypt is disabled at
// startup with the broker's reason, fail-closed.
func TestLazyStart_AuthProviderEagerFailureDisables(t *testing.T) {
	resolve := func(_ string) ([]byte, error) {
		return nil, fmt.Errorf("vault password source failed: broker denied")
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "auth-provider", `
name: auth-provider
version: "1.0.0"
description: "Auth provider"
execution: persistent
handler: ./handler.sh
credential_group: cold
provides:
  auth:
    type: custom-token
    description: "custom token auth"
tools:
  - name: auth_tool
    description: "a tool"
`)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	dp, ok := m.DisabledPlugins()["auth-provider"]
	if !ok {
		t.Fatal("auth provider must be disabled when its credential group fails to decrypt")
	}
	if !strings.Contains(dp.Reason, "broker denied") {
		t.Fatalf("disable reason should carry the decrypt failure, got: %s", dp.Reason)
	}
}

func TestEagerLoadAll_AuthProviderCredentialFailureDisables(t *testing.T) {
	// Eager parity with the lazy branch: an auth provider whose
	// credential group fails to decrypt at startup is disabled
	// with the reason instead of starting credential-less — its
	// auth bindings would silently fail at use time, and the same
	// config must produce the same outcome in both modes.
	resolve, _ := countingResolver("pw")
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	// The group is encrypted under a password the resolver does not
	// have, so eager LoadEnvGroups records a group error.
	encryptEnvFile(t, envDir, "cold", "other")
	envResult, err := config.LoadEnvGroups(envDir, config.EnvLoadOptions{VaultPassword: resolve})
	if err != nil {
		t.Fatalf("LoadEnvGroups: %v", err)
	}
	if _, failed := envResult.Errors["cold"]; !failed {
		t.Fatalf("expected a group error for the wrong password, got: %v", envResult.Errors)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = false
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, envResult.Groups, envResult.Errors, envResult.DirError, dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")
	createPluginWithManifest(t, dir, "auth-provider", `
name: auth-provider
version: "1.0.0"
description: "Auth provider"
execution: persistent
handler: ./handler.sh
credential_group: cold
provides:
  auth:
    type: custom-token
    description: "custom token auth"
tools:
  - name: auth_tool
    description: "a tool"
`)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	dp, ok := m.DisabledPlugins()["auth-provider"]
	if !ok {
		t.Fatal("auth provider must be disabled when its credential group fails to decrypt (eager parity)")
	}
	if !strings.Contains(dp.Reason, "HMAC") {
		t.Fatalf("disable reason should carry the decrypt failure, got: %s", dp.Reason)
	}
	if m.Handle("auth-provider") != nil {
		t.Fatal("disabled auth provider must not have a handle")
	}
}

// TestLazyStart_ShutdownAbortsAtInsertPoint pins the insert-point
// check for oneshot plugins: oneshot loads skip process Start
// entirely, so a cold start released after ShutdownAll sails past
// the cancelled-context guard and must be stopped by the
// check-and-insert critical section in Load — otherwise a live
// handle lands after the shutdown snapshot and nothing ever stops
// the plugin.
func TestLazyStart_ShutdownAbortsAtInsertPoint(t *testing.T) {
	release := make(chan struct{})
	resolve := func(_ string) ([]byte, error) {
		<-release
		return []byte("pw"), nil
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-oneshot", `
name: cold-oneshot
version: "1.0.0"
description: "Cold oneshot plugin"
execution: oneshot
handler: ./handler.sh
credential_group: cold
tools:
  - name: oneshot_tool
    description: "a tool"
`)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	done := startColdAsync(m, "cold-oneshot")
	time.Sleep(50 * time.Millisecond) // let the leader park in the broker wait
	shutdownDone := make(chan struct{})
	go func() {
		m.ShutdownAll(context.Background())
		close(shutdownDone)
	}()
	time.Sleep(50 * time.Millisecond) // let shutdown reach the flight join
	close(release)

	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not return after the flight finished")
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("oneshot cold start after shutdown must fail with the shutdown sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("oneshot cold start did not return after shutdown")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-oneshot")
}

// TestLazyStart_PanicInColdStartIsContained pins panic containment:
// a resolver (or any cold-start path) that panics must not crash the
// server, must not disable the plugin (a host bug is not a plugin
// defect — it stays cold and retryable), and must not strand
// waiters: the flight still closes and a subsequent StartCold
// enters a fresh flight.
func TestLazyStart_PanicInColdStartIsContained(t *testing.T) {
	resolve := func(_ string) ([]byte, error) {
		panic("resolver exploded")
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	const callers = 4
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- m.StartCold(context.Background(), "cold-plugin")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil || !strings.Contains(err.Error(), "cold start panicked") {
			t.Errorf("all callers must see the contained panic error, got: %v", err)
		}
	}

	// The plugin must not be disabled by the panic.
	if _, ok := m.DisabledPlugins()["cold-plugin"]; ok {
		t.Fatal("a panicked cold start must not disable the plugin")
	}
	if !m.IsCold("cold-plugin") {
		t.Fatal("plugin must stay cold (retryable) after a contained panic")
	}

	// The flight must have been cleaned up: a second StartCold
	// enters a fresh flight instead of hanging on a stale one.
	// (It panics again — the resolver still explodes — but it must
	// return, proving no stuck waiter or leaked inflight entry.)
	select {
	case err := <-startColdAsync(m, "cold-plugin"):
		if err == nil || !strings.Contains(err.Error(), "cold start panicked") {
			t.Fatalf("second StartCold after panic: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second StartCold after panic did not return — stale flight")
	}
	m.coldMu.Lock()
	_, stale := m.coldInflight["cold-plugin"]
	m.coldMu.Unlock()
	if stale {
		t.Fatal("inflight entry leaked after contained panic")
	}
}

func TestLazyStart_SanitizeReasonRedactsCommandSource(t *testing.T) {
	// Cold-start failures embed the tilde-expanded broker argv and
	// a stderr tail in the disable reason; both cross to the MCP
	// client via plugin_list and [DISABLED] stub descriptions.
	// Client-visible reasons must carry basenames only, no stderr.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	resolve, _ := countingResolver("pw")
	m, _ := lazyTestManager(t, resolve)
	m.cfg.Secrets.VaultPasswordCommand = []string{
		"/usr/local/bin/vault-broker", "decrypt", "~/.config/wtmcp/vault-pass.age",
	}

	reason := fmt.Sprintf("env group cold: vault password command failed: "+
		"/usr/local/bin/vault-broker decrypt %s/vault-pass.age: exit status 1; stderr: \"boom\"",
		filepath.Join(home, ".config/wtmcp"))

	got := m.sanitizeReason(reason)
	if strings.Contains(got, home) {
		t.Errorf("reason leaks home paths: %s", got)
	}
	if !strings.Contains(got, "vault-broker") {
		t.Errorf("reason should keep argv[0] basename: %s", got)
	}
	if strings.Contains(got, "stderr") || strings.Contains(got, "boom") {
		t.Errorf("reason must drop the broker stderr tail: %s", got)
	}
}

// TestLazyStart_RealBrokerFailureReasonSanitized pins the coupling
// between runVaultPasswordCommand's error format and sanitizeReason's
// redaction with a real failing broker: the disable reason must keep
// the argv[0] basename (actionable) but drop the filesystem path and
// the broker stderr tail. The server's cold-start failure surface
// relies on this.
func TestLazyStart_RealBrokerFailureReasonSanitized(t *testing.T) {
	dir := t.TempDir()
	broker := filepath.Join(dir, "vault-broker")
	if err := os.WriteFile(broker, []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o755); err != nil { //nolint:gosec // test broker must be executable
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	cfg.Secrets.VaultPasswordCommand = []string{broker}
	resolve, closer := config.ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	envDir := filepath.Join(dir, "env.d")
	encryptEnvFile(t, envDir, "cold", "pw")
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("cold start must fail with a failing broker")
	}
	dp, ok := m.DisabledPlugins()["cold-plugin"]
	if !ok {
		t.Fatal("plugin must be disabled after the broker failure")
	}
	if !strings.Contains(dp.Reason, "vault-broker") {
		t.Errorf("reason should keep the argv[0] basename, got: %s", dp.Reason)
	}
	if strings.Contains(dp.Reason, dir) {
		t.Errorf("reason leaks the broker path: %s", dp.Reason)
	}
	if strings.Contains(dp.Reason, "stderr") || strings.Contains(dp.Reason, "boom") {
		t.Errorf("reason leaks the broker stderr tail: %s", dp.Reason)
	}
}

func TestLazyStart_MissingEnvDirColdStartSucceeds(t *testing.T) {
	// A missing env.d directory means no groups — eager
	// LoadEnvGroups treats it the same way, and a user whose
	// credentials live in the keyring or credentials directory may
	// never create env.d at all.
	resolve, count := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	// No encryptEnvFile: env.d does not exist.
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("StartCold with missing env.d: %v", err)
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("plugin should be started after StartCold")
	}
	if got := count.Load(); got != 0 {
		t.Fatalf("vault resolutions = %d; want 0 (nothing to decrypt)", got)
	}
	m.handlesMu.RLock()
	vars := m.envGroups["cold"]
	m.handlesMu.RUnlock()
	if len(vars) != 0 {
		t.Fatalf("env group = %v; want empty", vars)
	}

	// Reload parity: the reload path must treat the missing
	// directory the same way (LoadSingleEnvGroup returns an empty
	// group for a missing file).
	if err := m.Reload(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("reload after no-env.d start: %v", err)
	}
}

func TestLazyStart_LooseEnvDirModeStillDisables(t *testing.T) {
	// The IsNotExist carve-out must not swallow permission
	// failures: a group-accessible env.d still disables the plugin,
	// matching eager LoadEnvGroups.
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o755); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatalf("mkdir: %v", err)
	}
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("expected StartCold failure for loose env.d mode")
	}
	dp, ok := m.DisabledPlugins()["cold-plugin"]
	if !ok {
		t.Fatal("plugin should be disabled after env.d mode failure")
	}
	if !strings.Contains(dp.Reason, "0755") {
		t.Errorf("disable reason = %q; want the mode error", dp.Reason)
	}

	// Reload must refuse while the directory is still insecure:
	// re-enabling the plugin without the fix would load the group
	// from a directory another local user can write to.
	if err := m.Reload(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("reload must refuse while env.d mode is still loose")
	} else if !strings.Contains(err.Error(), "env.d directory still has issues") {
		t.Fatalf("reload error = %v; want the directory re-check refusal", err)
	}
	if _, still := m.DisabledPlugins()["cold-plugin"]; !still {
		t.Fatal("plugin must stay disabled after the refused reload")
	}

	// Fixing the directory makes the reload succeed and re-enable
	// the plugin — the recovery path the disable reason points at.
	if err := os.Chmod(envDir, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatalf("chmod: %v", err)
	}
	if err := m.Reload(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("reload after chmod: %v", err)
	}
	if _, still := m.DisabledPlugins()["cold-plugin"]; still {
		t.Fatal("plugin must be re-enabled after the directory is fixed")
	}
}

func TestLazyStart_DirErrorDoesNotPoisonOtherGroups(t *testing.T) {
	// A directory failure recorded by one group's cold start must
	// not disable a different group's plugin with a stale reason
	// after the operator fixes the directory: the check is always
	// re-verified fresh, and the recorded envDirError is a hint for
	// Reload's re-check, not authority over later cold starts.
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o755); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatalf("mkdir: %v", err)
	}
	encryptEnvFile(t, envDir, "cold", "pw")
	encryptEnvFile(t, envDir, "other", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)
	otherManifest := strings.ReplaceAll(coldManifest, "cold-plugin", "other-plugin")
	otherManifest = strings.ReplaceAll(otherManifest, "cold_tool", "other_tool")
	otherManifest = strings.ReplaceAll(otherManifest, "credential_group: cold", "credential_group: other")
	createPluginWithManifest(t, dir, "other-plugin", otherManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if err := m.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("expected StartCold failure for loose env.d mode")
	}

	// The operator fixes the directory.
	if err := os.Chmod(envDir, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatalf("chmod: %v", err)
	}

	// A different group's cold start must not inherit the stale
	// directory error.
	if err := m.StartCold(context.Background(), "other-plugin"); err != nil {
		t.Fatalf("cold start after the directory was fixed: %v", err)
	}
	if m.IsCold("other-plugin") {
		t.Fatal("other-plugin should have started after the fix")
	}
}

func TestLazyStart_SanitizeReasonRedactsPasswordFileEnvVars(t *testing.T) {
	// The env-var password file path (WTMCP_VAULT_PASSWORD_FILE)
	// never appears in cfg: the resolver consumes and unsets it on
	// first read. The manager snapshots it at construction, so
	// sanitizeReason must redact it even though os.Getenv at
	// sanitize time would return nothing.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	defaultPath := home + "/.config/wtmcp/vault-pass"
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", defaultPath)
	resolve, _ := countingResolver("pw")
	m, _ := lazyTestManager(t, resolve)

	reason := fmt.Sprintf("vault password file %s: open: permission denied", defaultPath)
	got := m.sanitizeReason(reason)
	if strings.Contains(got, defaultPath) || strings.Contains(got, home) {
		t.Errorf("reason leaks the env-var password file path: %s", got)
	}
	if !strings.Contains(got, "<vault-password-file>") {
		t.Errorf("reason must redact to <vault-password-file>, got: %s", got)
	}
}

func TestLazyStart_SanitizeReasonIgnoresPerIDPasswordEnvVars(t *testing.T) {
	// Per-ID vars (WTMCP_VAULT_PASSWORD_<ID>) carry the password
	// itself, never a path. The manager must NOT collect them: a
	// password used as a redaction needle is disclosed by where
	// the marker lands in known template text, and a password that
	// is a substring of "vault password" would destroy the vault
	// failure mask at every strings.Contains site.
	t.Setenv("WTMCP_VAULT_PASSWORD_PROD", "env")
	resolve, _ := countingResolver("pw")
	m, _ := lazyTestManager(t, resolve)

	for _, name := range m.vaultEnvFiles {
		if name == "env" {
			t.Fatal("per-ID password value collected as a redaction needle")
		}
	}

	reason := "[env.d directory] env.d/jira.env has mode 0644"
	got := m.sanitizeReason(reason)
	if got != reason {
		t.Errorf("sanitizeReason must not treat a per-ID password as a needle: %s", got)
	}

	masked := m.sanitizeReason("vault password command failed: exit status 1")
	if !strings.Contains(masked, "vault password") {
		t.Errorf("mask sentinel destroyed by redaction: %s", masked)
	}
}

func TestLazyStart_DependencyHookFiresWhenTargetFails(t *testing.T) {
	// A dependency that started before the target's cold start
	// failed must still get its completion hook: the hook is the
	// only registration path for a cold-started plugin's resources,
	// and nothing re-fires it later in the session. Gating it on
	// the overall walk error leaves the dependency running with
	// callable tools but no resources until a manual reload.
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "bad", "other")
	badDep := strings.ReplaceAll(coldDepManifest, "cold-dep", "bad-dep")
	badDep = strings.ReplaceAll(badDep, "cold_dep_tool", "bad_dep_tool")
	badDep = strings.ReplaceAll(badDep, "credential_group: cold", "credential_group: bad")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)
	createPluginWithManifest(t, dir, "bad-dep", badDep)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	hooked := make(chan string, 4)
	m.OnPluginStarted(func(name string, _ *Handle) {
		hooked <- name
	})

	if err := m.StartCold(context.Background(), "bad-dep"); err == nil {
		t.Fatal("expected the dependent's start to fail (wrong password)")
	}
	if m.IsCold("cold-plugin") {
		t.Fatal("dependency must have been started before the dependent failed")
	}

	// The hook fires from the detached flight goroutine, shortly
	// after StartCold returns.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case name := <-hooked:
			if name == "cold-plugin" {
				return // pass
			}
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Fatal("completion hook never fired for the started dependency")
}

func TestLazyStart_SlowStartedHookDoesNotWedgeOtherStarts(t *testing.T) {
	// The completion hook must fire outside reloadMu and after the
	// flight's done channel closes: a slow (or stuck) server
	// callback must not block other cold starts, reloads, or joined
	// callers.
	park := make(chan struct{})
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	manifestA := strings.ReplaceAll(strings.ReplaceAll(coldManifest, "cold-plugin", "plug-a"), "cold_tool", "plug_a_tool")
	manifestB := strings.ReplaceAll(strings.ReplaceAll(coldManifest, "cold-plugin", "plug-b"), "cold_tool", "plug_b_tool")
	createPluginWithManifest(t, dir, "plug-a", manifestA)
	createPluginWithManifest(t, dir, "plug-b", manifestB)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	m.OnPluginStarted(func(name string, _ *Handle) {
		if name == "plug-a" {
			<-park
		}
	})

	errA := startColdAsync(m, "plug-a")
	// Wait for A's start to complete (handle inserted); its hook is
	// now parked.
	deadline := time.Now().Add(5 * time.Second)
	for m.IsCold("plug-a") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if m.IsCold("plug-a") {
		t.Fatal("plug-a did not start")
	}

	// An unrelated cold start must complete while A's hook is
	// parked — this is the lock-discipline oracle.
	start := time.Now()
	if err := m.StartCold(context.Background(), "plug-b"); err != nil {
		t.Fatalf("StartCold(plug-b) behind a parked hook: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("unrelated cold start blocked %s behind the parked started-hook", elapsed)
	}

	close(park)
	if err := <-errA; err != nil {
		t.Fatalf("plug-a start: %v", err)
	}
}

// coldTLSManifest declares mTLS credentials resolved from the env
// group: CLIENT_CERT (plaintext file) and CLIENT_KEY (a
// vault-encrypted file). The key's decrypt is the TLS-prep parking
// spot decko's residual names: it sits inside preparePlugin, under
// reloadMu, in Load.
const coldTLSManifest = `
name: cold-tls
version: "1.0.0"
description: "Cold plugin with mTLS credentials"
execution: persistent
handler: ./handler.sh
credential_group: cold
services:
  http:
    tls:
      client_cert: ${CLIENT_CERT}
      client_key: ${CLIENT_KEY}
tools:
  - name: tls_tool
    description: "a tool"
`

// coldTLSManager is lazyTestManager plus a Decryptor: the TLS-prep
// parking spot is only reachable when the manager decrypts
// vault-encrypted credential files. The manifest deliberately has
// no env: list — the TLS client key is a credential var ref and
// validateNoCredentialLeaks rejects it there; pluginVars resolves
// the ${...} paths from the whole credential group regardless.
func coldTLSManager(t *testing.T, d secrets.VaultDecryptor) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	m := NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: d})
	return m, dir
}

// parkingPinentryMock is the plugin-package copy of the decryptor
// test's parking pinentry mock (cross-package helpers cannot be
// shared): answers the handshake, records its pid and a marker, then
// parks on GETPIN. The sleep is short so a regression leaves at most
// a 45s stray process, not a 5-minute one.
func parkingPinentryMock(t *testing.T, marker, pidfile string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-pinentry")
	content := `#!/bin/sh
echo $$ >> ` + pidfile + `
echo "OK Pleased to meet you"
while IFS= read -r line; do
    case "$line" in
        GETPIN)
            touch ` + marker + `
            sleep 45 >/dev/null 2>&1
            ;;
        BYE)
            echo "OK closing connection"
            exit 0
            ;;
        *)
            echo "OK"
            ;;
    esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // test mock must be executable
		t.Fatal(err)
	}
	return script
}

// waitForFile polls bounded for path to exist — the parking marker
// that proves the prompt is up before the test proceeds.
func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestLazyStart_ShutdownKillsParkedPinentryFlight pins decko's
// residual end to end: a cold-start flight parked in TLS credential
// prep on a live pinentry prompt, holding reloadMu inside Load, must
// unwind promptly when shutdown cancels the decryptor context —
// ShutdownAll must not wedge on the join, the flight must come back
// with the shutdown sentinel and no disable entry, and the prompt
// process must die. Production ordering is mirrored: the flag flips
// (BeginShutdown) before the decrypt dependencies are cancelled.
func TestLazyStart_ShutdownKillsParkedPinentryFlight(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "prompt-up")
	pidfile := filepath.Join(t.TempDir(), "pinentry.pid")
	t.Setenv("WTMCP_PINENTRY", parkingPinentryMock(t, marker, pidfile))

	decryptorCtx, cancelDecryptor := context.WithCancel(context.Background())
	defer cancelDecryptor()
	d, err := secrets.NewMultiDecryptor(secrets.MultiDecryptorConfig{
		UsePinentry: true,
		ShutdownCtx: decryptorCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	m, dir := coldTLSManager(t, d)

	// Plaintext env group: ensureEnvGroup must not park — the park
	// belongs to the client_key decrypt inside preparePlugin. The
	// key must be mode 0600: preparePlugin rejects group/other-
	// readable keys BEFORE the decrypt, and a wrong mode silently
	// un-parks the test.
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "cert.pem")
	if err := os.WriteFile(cert, []byte("CERT"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyEnc := filepath.Join(dir, "key.enc")
	encryptedKey, err := wtmcpvault.EncryptPasswordWithContext([]byte("KEY"), []byte("pw"), "cold-tls")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyEnc, encryptedKey, 0o600); err != nil {
		t.Fatal(err)
	}
	envFile := "CLIENT_CERT=" + cert + "\nCLIENT_KEY=" + keyEnc + "\n"
	if err := os.WriteFile(filepath.Join(envDir, "cold.env"), []byte(envFile), 0o600); err != nil {
		t.Fatal(err)
	}
	createPluginWithManifest(t, dir, "cold-tls", coldTLSManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	m.cfg.Plugins.ShutdownTimeout = 50 * time.Millisecond

	done := startColdAsync(m, "cold-tls")
	waitForColdFlight(t, m, "cold-tls")    // admitted before it can park
	waitForFile(t, marker, 10*time.Second) // parked in the pinentry prompt

	// The cleanup goroutine's ordering: flag first, then the cancels.
	m.BeginShutdown()
	cancelDecryptor()

	shutdownDone := make(chan struct{})
	go func() {
		m.ShutdownAll(context.Background())
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(10 * time.Second):
		t.Fatal("ShutdownAll wedged on the parked flight — " +
			"the decryptor context cancel did not unwind the prompt")
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("flight unwound by a killed prompt must report the shutdown sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight did not unwind after the prompt was killed")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-tls")

	// The prompt process is dead and reaped: Close waits the
	// pinentry client, which reaps the killed process. The wait
	// reports "signal: killed" — that IS the state this test
	// wanted, so only its completion matters.
	_ = d.Close()
	raw, err := os.ReadFile(pidfile) //nolint:gosec // test fixture path from t.TempDir
	if err != nil {
		t.Fatalf("read pinentry pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse pinentry pid: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break // ESRCH: reaped
		}
		if time.Now().After(deadline) {
			t.Fatal("pinentry process was not reaped after the kill")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLazyStart_BeginShutdownRefusesStartCold pins the admission
// gate: once the flag flips at signal time — before ShutdownAll
// runs — a new cold start is refused with the sentinel and leaves no
// disable record.
// createPluginWithHandler is createPluginWithManifest with a custom
// handler body — the parking-init test needs a handler that never
// completes the init handshake.
func createPluginWithHandler(t *testing.T, parentDir, name, manifestYAML, handler string) {
	t.Helper()
	pluginDir := filepath.Join(parentDir, name)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(handler), 0o755); err != nil { //nolint:gosec // test handler must be executable
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifestYAML), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}
}

func TestLazyStart_BeginShutdownRefusesStartCold(t *testing.T) {
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	m.BeginShutdown()
	if err := m.StartCold(context.Background(), "cold-plugin"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("StartCold after BeginShutdown must refuse with the sentinel, got: %v", err)
	}
	// BeginShutdown cancels coldCtx too: a flight already parked in
	// an init handshake must unwind in this window, not at
	// ShutdownAll's coldCancel (which runs only after the watcher
	// join). Without the cancel here, a parked flight stalls
	// controlWatcher.Stop() for the full init timeout.
	if m.coldCtx.Err() == nil {
		t.Fatal("BeginShutdown must cancel coldCtx")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
}

// TestLazyStart_BeginShutdownUnwindsParkedStart pins the parked-init
// half of the BeginShutdown contract: a cold-start flight already
// inside handle.Start when shutdown begins unwinds promptly via the
// coldCtx cancellation — not at the InitTimeout. Without coldCancel
// in BeginShutdown, only ShutdownAll's coldCancel (after the watcher
// join) would unblock this flight.
func TestLazyStart_BeginShutdownUnwindsParkedStart(t *testing.T) {
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	// A handler that parks the init handshake: it execs, touches a
	// marker, then answers nothing until well past the test's bound.
	// The park must be broken by the coldCtx cancel, not by the
	// InitTimeout below.
	parkMarker := filepath.Join(dir, "init-parked")
	parkedHandler := "#!/bin/sh\ntouch " + parkMarker + "\nsleep 45 >/dev/null 2>&1\n"
	createPluginWithHandler(t, dir, "cold-plugin", coldManifest, parkedHandler)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	// Park past the test's 10s bound: only the coldCtx cancel can
	// unbox this flight in time.
	m.cfg.Plugins.InitTimeout = 60 * time.Second
	m.cfg.Plugins.ShutdownTimeout = 50 * time.Millisecond

	done := startColdAsync(m, "cold-plugin")
	waitForFile(t, parkMarker, 10*time.Second) // the handler exec'd; init parked

	m.BeginShutdown()

	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("parked start unwound by BeginShutdown must report the sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight still parked 10s after BeginShutdown — " +
			"coldCtx was not cancelled (BeginShutdown must call coldCancel)")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
}

// TestLazyStart_BeginShutdownGuardsEnvGroupFailure pins the
// attribution guard at the env-group failure site: a flight parked
// at the vault unlock when the flag flips resumes to a
// cancelled-resolver error and must bail with the sentinel — no
// "context canceled" disable record while the server is still
// serving between BeginShutdown and ShutdownAll.
func TestLazyStart_BeginShutdownGuardsEnvGroupFailure(t *testing.T) {
	release := make(chan struct{})
	resolve := func(_ string) ([]byte, error) {
		<-release
		return nil, context.Canceled // the cancelled vault source
	}
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	done := startColdAsync(m, "cold-plugin")
	waitForColdFlight(t, m, "cold-plugin")

	m.BeginShutdown()
	close(release) // the unlock fails with the cancellation

	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("env-group failure under shutdown must report the sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight did not return after the unlock failed")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
}

// TestLazyStart_ReloadAfterBeginShutdown pins the Reload
// attribution guard: a reload whose Load fails under the flipped
// flag returns the sentinel and writes no disable record — the
// plugin was loaded, so a post-shutdown reload path is exercised,
// not just the cold path.
func TestLazyStart_ReloadAfterBeginShutdown(t *testing.T) {
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	if err := m.StartCold(context.Background(), "cold-plugin"); err != nil {
		t.Fatalf("StartCold: %v", err)
	}

	m.BeginShutdown()
	if err := m.Reload(context.Background(), "cold-plugin"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("Reload after BeginShutdown must return the sentinel, got: %v", err)
	}
	m.handlesMu.RLock()
	_, disabled := m.disabled["cold-plugin"]
	m.handlesMu.RUnlock()
	if disabled {
		t.Fatal("reload under shutdown must not write a disable record")
	}
}

// TestLazyStart_InsertGuardStopsLateHandle pins Load's insert-time
// guard itself: a flight parked between the earlier re-checks and
// the handlesMu check-and-insert (via the loadInsertGate seam)
// crosses ShutdownAll's snapshot, and the guard is what stops the
// late handle — no insert, no disable record, abortLoad cleanup.
func TestLazyStart_InsertGuardStopsLateHandle(t *testing.T) {
	resolve, _ := countingResolver("pw")
	m, dir := lazyTestManager(t, resolve)
	encryptEnvFile(t, filepath.Join(dir, "env.d"), "cold", "pw")
	createPluginWithManifest(t, dir, "cold-plugin", coldManifest)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())
	m.cfg.Plugins.ShutdownTimeout = 50 * time.Millisecond

	pastSnapshot := make(chan struct{})
	release := make(chan struct{})
	prev := loadInsertGate
	loadInsertGate = func() {
		// Park INSIDE Load, past every earlier re-check, in the
		// window only the insert-time guard covers. The first
		// flight through signals once ShutdownAll has snapshotted
		// (its join would otherwise race the park), then holds.
		select {
		case pastSnapshot <- struct{}{}:
		default:
		}
		<-release
	}
	defer func() { loadInsertGate = prev }()

	done := startColdAsync(m, "cold-plugin")

	// Let the flight reach the gate, then run a full ShutdownAll to
	// completion while it is parked: the flight is IN the snapshot,
	// the join times out, and the teardown proceeds.
	<-pastSnapshot
	m.ShutdownAll(context.Background())

	// Release past shutdown: only the insert-time guard stands
	// between the flight and a live handle. It must abort.
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("late load must abort with the sentinel, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("flight did not return after the gate released")
	}
	assertNotLoadedAfterShutdown(t, m, "cold-plugin")
}

// TestLazyStart_SanitizeReasonDegenerateArgv pins the degenerate-argv
// contract: the command source's argv is operator-controlled, and
// the redaction must neither leak the username, nor corrupt
// unrelated reason text, nor lose the exit code when an argv element
// carries the stderr marker, nor eat flag prefixes.
func TestLazyStart_SanitizeReasonDegenerateArgv(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	username := filepath.Base(home)

	cases := []struct {
		name    string
		argv    []string
		reason  string
		want    string
		notWant []string
	}{
		{
			name:    "bare tilde redacts to tilde, not the username",
			argv:    []string{"~"},
			reason:  "vault password command failed: " + home + ": exit status 1",
			want:    "vault password command failed: ~: exit status 1",
			notWant: []string{home, username},
		},
		{
			name:    "flag value redacts, keeping the flag prefix",
			argv:    []string{"--config=/etc/wtmcp/vault.conf"},
			reason:  "vault password command failed: --config=/etc/wtmcp/vault.conf: exit status 1",
			want:    "vault password command failed: --config=vault.conf: exit status 1",
			notWant: []string{"/etc/wtmcp/vault.conf"},
		},
		{
			name: "argv element carrying the stderr marker must not drop the exit code",
			argv: []string{"/usr/local/bin/broker", "; stderr: "},
			reason: "vault password command failed: /usr/local/bin/broker \"; stderr: \": " +
				"exit status 1; stderr: \"boom\"",
			want:    `vault password command failed: broker "; stderr: ": exit status 1`,
			notWant: []string{"boom", "/usr/local/bin/broker"},
		},
		{
			name:    "relative debris is not a redaction needle",
			argv:    []string{"a/b"},
			reason:  "env group cold: unrelated prose about a table/beta ratio: exit status 1",
			want:    "env group cold: unrelated prose about a table/beta ratio: exit status 1",
			notWant: []string{"tablebeta"},
		},
		{
			name:    "trailing-slash path redacts without corrupting longer paths",
			argv:    []string{"/etc/vault/"},
			reason:  "vault password command failed: /etc/vault/: /etc/vault/token unreadable: exit status 1",
			want:    "vault password command failed: vault/: vault/token unreadable: exit status 1",
			notWant: []string{"/etc/vault"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := sanitizeTestManager(t, tc.argv)
			got := m.sanitizeReason(tc.reason)
			if got != tc.want {
				t.Errorf("sanitizeReason =\n  %q\nwant\n  %q", got, tc.want)
			}
			for _, bad := range tc.notWant {
				if strings.Contains(got, bad) {
					t.Errorf("sanitized reason leaks %q: %s", bad, got)
				}
			}
		})
	}
}

// sanitizeTestManager builds a manager whose config carries the given
// broker argv, the only input sanitizeReason needs.
func sanitizeTestManager(t *testing.T, argv []string) *Manager {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Secrets.VaultPasswordCommand = argv
	return NewManager(nil, nil, nil, cfg, nil, nil, "", t.TempDir(), "", config.EnvLoadOptions{}, "")
}

// TestManager_ResetVaultRetryState pins the recovery wiring: the
// manager calls the ID-less reset hook once, and a nil hook is a
// no-op.
func TestManager_ResetVaultRetryState(t *testing.T) {
	var calls int
	cfg := config.DefaultConfig()
	m := NewManager(nil, nil, nil, cfg, nil, nil, "", t.TempDir(), "", config.EnvLoadOptions{}, "",
		ManagerOptions{VaultReset: func() { calls++ }})

	m.ResetVaultRetryState()
	if calls != 1 {
		t.Fatalf("reset calls = %d, want 1 (the sweep is ID-less: broker-served labels never appear in any config map)", calls)
	}

	// Nil hook: no-op, no panic.
	m2 := NewManager(nil, nil, nil, config.DefaultConfig(), nil, nil, "", t.TempDir(), "", config.EnvLoadOptions{}, "")
	m2.ResetVaultRetryState()
}
