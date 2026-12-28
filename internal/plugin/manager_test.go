package plugin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/LeGambiArt/wtmcp/internal/auth"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/credentials"
	"github.com/LeGambiArt/wtmcp/internal/protocol"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/sandbox"
	"github.com/LeGambiArt/wtmcp/internal/secrets/securefile"
)

func setupTestPlugin(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, name)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}

	handlerPath := filepath.Join(pluginDir, "handler.sh")
	if err := os.WriteFile(handlerPath, []byte(script), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}

	manifest := `
name: ` + name + `
version: "1.0.0"
description: "Test plugin"
execution: persistent
handler: ./handler.sh
tools:
  - name: ` + strings.ReplaceAll(name, "-", "_") + `_test
    description: "A test tool"
    params: {}
`
	manifestPath := filepath.Join(pluginDir, "plugin.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	return dir
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	return NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
}

var echoScript = `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init)
      echo "{\"id\":\"$id\",\"type\":\"init_ok\"}"
      ;;
    tool_call)
      tool=$(echo "$line" | jq -r '.tool')
      echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"tool\":\"$tool\"}}"
      ;;
    shutdown)
      echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"
      exit 0
      ;;
  esac
done
`

func TestResolveConfigSessionDir(t *testing.T) {
	t.Run("injects _session_dir and _output_dir when set", func(t *testing.T) {
		m := &Manager{
			sessionDir: "/home/user/project",
			cfg:        &config.Config{},
		}
		manifest := &Manifest{Config: map[string]string{}}

		got := m.resolveConfig("google-docs", manifest)

		if got["_session_dir"] != "/home/user/project" {
			t.Errorf("_session_dir = %q, want /home/user/project", got["_session_dir"])
		}
		want := filepath.Join("/home/user/project", ".wtmcp-data", "google-docs")
		if got["_output_dir"] != want {
			t.Errorf("_output_dir = %q, want %q", got["_output_dir"], want)
		}
	})

	t.Run("omits both when sessionDir is empty", func(t *testing.T) {
		m := &Manager{
			cfg: &config.Config{},
		}
		manifest := &Manifest{Config: map[string]string{}}

		got := m.resolveConfig("google-docs", manifest)

		if _, ok := got["_session_dir"]; ok {
			t.Error("_session_dir should not be set when sessionDir is empty")
		}
		if _, ok := got["_output_dir"]; ok {
			t.Error("_output_dir should not be set when sessionDir is empty")
		}
	})
}

func TestResolveConfigGroupVarNames(t *testing.T) {
	t.Run("injects sorted non-empty names from env group", func(t *testing.T) {
		m := &Manager{
			envGroups: config.EnvGroups{
				"gitlab": {
					"GITLAB_URL":         "https://gitlab.com",
					"GITLAB_TOKEN":       "tok",
					"GITLAB_STAGING_URL": "https://staging.gitlab.com",
					"GITLAB_EMPTY":       "",
					"BAD,NAME":           "x",
				},
			},
			cfg: &config.Config{},
		}
		manifest := &Manifest{CredentialGroup: "gitlab", Config: map[string]string{}}

		got := m.resolveConfig("gitlab", manifest)

		want := "GITLAB_STAGING_URL,GITLAB_TOKEN,GITLAB_URL"
		if got["_group_var_names"] != want {
			t.Errorf("_group_var_names = %q, want %q", got["_group_var_names"], want)
		}
	})

	t.Run("omits when group has no vars", func(t *testing.T) {
		m := &Manager{cfg: &config.Config{}}
		manifest := &Manifest{Config: map[string]string{}}

		got := m.resolveConfig("hello", manifest)

		if _, ok := got["_group_var_names"]; ok {
			t.Error("_group_var_names should not be set without group vars")
		}
	})

	t.Run("omits when all vars are empty or malformed", func(t *testing.T) {
		m := &Manager{
			envGroups: config.EnvGroups{"gitlab": {"GITLAB_TOKEN": "", "BAD,NAME": "x"}},
			cfg:       &config.Config{},
		}
		manifest := &Manifest{CredentialGroup: "gitlab", Config: map[string]string{}}

		got := m.resolveConfig("gitlab", manifest)

		if _, ok := got["_group_var_names"]; ok {
			t.Errorf("_group_var_names = %q, want omitted", got["_group_var_names"])
		}
	})
}

// TestResolveConfigGroupVarNamesCredentialService pins the manager
// wiring: when a credential service is available, _group_var_names
// must come from it (env.d resolution via GetAll), not from the
// legacy envGroups fallback.
func TestResolveConfigGroupVarNamesCredentialService(t *testing.T) {
	envDir := t.TempDir()
	envFile := filepath.Join(envDir, "gitlab.env")
	content := "GITLAB_TOKEN=tok\nGITLAB_URL=https://gitlab.example.com\n"
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil { //nolint:gosec // test config file
		t.Fatal(err)
	}

	svc, err := credentials.NewService(envDir, filepath.Join(t.TempDir(), "migration.yaml"))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	m := &Manager{
		credentialService: svc,
		// Legacy fallback must NOT win when the service resolves vars.
		envGroups: config.EnvGroups{"gitlab": {"GITLAB_STALE": "x"}},
		cfg:       &config.Config{},
	}
	manifest := &Manifest{CredentialGroup: "gitlab", Config: map[string]string{}}

	got := m.resolveConfig("gitlab", manifest)

	want := "GITLAB_TOKEN,GITLAB_URL"
	if got["_group_var_names"] != want {
		t.Errorf("_group_var_names = %q, want %q", got["_group_var_names"], want)
	}
}

var bindingLeakScript = `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init)
      echo "{\"id\":\"$id\",\"type\":\"init_ok\",\"auth_bindings\":{\"example.com\":\"SVC_STAGING_TOKEN\"}}"
      ;;
    tool_call)
      echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{}}"
      ;;
    shutdown)
      echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"
      exit 0
      ;;
  esac
done
`

// TestLoadAllDisablesEnvLeakingAuthBindings pins the runtime half of
// the credential-leak policy: a variable nominated via init_ok
// auth_bindings is invisible to the load-time lint, so when the env
// list also delivers it the plugin must be stopped and disabled —
// the value is already in the process environment, a warning would
// leave the leak in place.
func TestLoadAllDisablesEnvLeakingAuthBindings(t *testing.T) {
	dir := setupTestPlugin(t, "binding-leak", bindingLeakScript)

	// The manifest needs services.auth (bearer, optional) and the
	// offending env entry; the load-time lint cannot flag
	// SVC_STAGING_TOKEN because no auth field references it.
	manifestPath := filepath.Join(dir, "binding-leak", "plugin.yaml")
	manifest := `name: binding-leak
version: "1.0.0"
description: "Test plugin"
execution: persistent
handler: ./handler.sh
credential_group: svc
services:
  auth:
    type: bearer
    optional: true
env:
  - SVC_STAGING_TOKEN
tools:
  - name: binding_leak_test
    description: "A test tool"
    params: {}
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil { //nolint:gosec // test config file
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg,
		config.EnvGroups{"svc": {"SVC_STAGING_TOKEN": "live-secret"}}, nil,
		"", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	dp, ok := m.DisabledPlugins()["binding-leak"]
	if !ok {
		t.Fatal("plugin must be disabled when an auth binding names an env-delivered variable")
	}
	if !strings.Contains(dp.Reason, "SVC_STAGING_TOKEN") || !strings.Contains(dp.Reason, "env entry") {
		t.Errorf("reason = %q, want the variable and the env-entry remedy", dp.Reason)
	}
	if m.Handle("binding-leak") != nil {
		t.Error("disabled plugin must not have a live handle")
	}
}

// TestResolveConfigSkipsShadowDirUnderSandbox pins that sandboxed
// builds do not build the shadow credentials dir: nothing on the
// plugin side can read it, so it would only retain decrypted
// plaintext in core memory.
func TestResolveConfigSkipsShadowDirUnderSandbox(t *testing.T) {
	credRoot := t.TempDir()
	groupDir := filepath.Join(credRoot, "gitlab")
	if err := os.MkdirAll(groupDir, 0o700); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	vaultFile := filepath.Join(groupDir, "creds.json")
	if err := os.WriteFile(vaultFile, []byte("$ANSIBLE_VAULT;1.1;AES256\nbody"), 0o600); err != nil { //nolint:gosec // test config file
		t.Fatal(err)
	}

	m := newTestManager(t)
	m.decryptor = &testCredentialDecryptor{plaintext: []byte("decrypted-secret")}
	m.cfg.CredentialsDir = credRoot
	manifest := &Manifest{CredentialGroup: "gitlab", Config: map[string]string{}}

	t.Run("nosandbox keeps the shadow dir", func(t *testing.T) {
		t.Cleanup(func() { m.secureTracker.ClosePlugin("gitlab") })
		got := m.resolveConfig("gitlab", manifest)
		dir := got["_credentials_dir"]
		if dir == "" || dir == groupDir {
			t.Errorf("_credentials_dir = %q, want a shadow dir path", dir)
		}
		if !strings.Contains(filepath.Base(dir), "wtmcp-shadow") && !strings.Contains(dir, "wtmcp-shadow") {
			t.Errorf("_credentials_dir = %q, want shadow dir under wtmcp-shadow", dir)
		}
	})

	t.Run("sandboxed skips the shadow build", func(t *testing.T) {
		sb, err := sandbox.NewManager(config.SandboxConfig{}, t.TempDir())
		if err != nil {
			t.Skipf("sandbox unavailable: %v", err)
		}
		if !sb.Enabled() {
			t.Skip("sandbox manager present but disabled (nosandbox build)")
		}
		t.Cleanup(sb.Close)

		m.SetSandbox(sb)
		got := m.resolveConfig("gitlab", manifest)
		if got["_credentials_dir"] != groupDir {
			t.Errorf("_credentials_dir = %q, want the real credentials dir (no shadow under sandbox)", got["_credentials_dir"])
		}
	})
}

// TestDisablePluginClosesSecureFiles pins that disabling a plugin
// releases its tracked decrypted-credential memfds instead of
// keeping the plaintext resident until shutdown.
func TestDisablePluginClosesSecureFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/self/fd close check, Linux only")
	}

	sf, err := securefile.CreateCloexec("disable-check")
	if err != nil {
		t.Fatalf("CreateCloexec: %v", err)
	}
	defer sf.Close() //nolint:errcheck // test cleanup
	if err := sf.Write([]byte("SECRET=hunter2")); err != nil {
		t.Fatalf("write: %v", err)
	}

	m := newTestManager(t)
	m.secureTracker.TrackForPlugin("victim", sf)
	m.disablePlugin("victim", "test disable")

	if _, err := os.Stat(sf.Path()); !os.IsNotExist(err) {
		t.Errorf("securefile fd must be closed after disablePlugin: stat(%q) err = %v", sf.Path(), err)
	}
}

func TestManagerDiscover(t *testing.T) {
	dir := setupTestPlugin(t, "hello", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 1 {
		t.Fatalf("got %d manifests, want 1", len(manifests))
	}
	if _, ok := manifests["hello"]; !ok {
		t.Error("expected 'hello' manifest")
	}
}

func TestManagerDiscoverSkipsConfigDisabled(t *testing.T) {
	dir := setupTestPlugin(t, "hello", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"hello"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 0 {
		t.Errorf("got %d manifests, want 0 (plugin should be disabled via config)", len(manifests))
	}
}

func TestManagerDiscoverPartialDisable(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "keep-me", echoScript)
	createPluginInDir(t, dir, "skip-me", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"skip-me"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 1 {
		t.Fatalf("got %d manifests, want 1", len(manifests))
	}
	if _, ok := manifests["keep-me"]; !ok {
		t.Error("expected 'keep-me' manifest to be discovered")
	}
	if _, ok := manifests["skip-me"]; ok {
		t.Error("'skip-me' should have been disabled via config")
	}
}

func TestManagerDiscoverDoubleDisabled(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "both-disabled")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	handlerPath := filepath.Join(pluginDir, "handler.sh")
	if err := os.WriteFile(handlerPath, []byte(echoScript), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}
	manifest := `
name: both-disabled
version: "1.0.0"
description: "Test plugin"
execution: persistent
handler: ./handler.sh
enabled: false
tools:
  - name: both_disabled_test
    description: "A test tool"
    params: {}
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"both-disabled"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 0 {
		t.Errorf("got %d manifests, want 0 (plugin is disabled in both manifest and config)", len(manifests))
	}
}

func TestManagerDiscoverWarnsUnknownDisabled(t *testing.T) {
	dir := setupTestPlugin(t, "hello", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"typo-name"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	// Capture log output
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// hello should still be discovered
	if _, ok := m.Manifests()["hello"]; !ok {
		t.Error("expected 'hello' manifest")
	}

	// Should warn about the typo
	if !strings.Contains(buf.String(), `"typo-name"`) {
		t.Errorf("expected warning about unknown disabled plugin, got: %s", buf.String())
	}
}

func TestManagerDiscoverNoWarningForManifestDisabled(t *testing.T) {
	// Plugin with enabled: false in manifest, also in plugins.disabled
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "off-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(echoScript), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}
	manifest := `
name: off-plugin
version: "1.0.0"
description: "Test plugin"
execution: persistent
handler: ./handler.sh
enabled: false
tools:
  - name: off_plugin_test
    description: "A test tool"
    params: {}
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"off-plugin"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Should NOT warn about unknown plugin — the plugin exists
	if strings.Contains(buf.String(), "no such plugin was found") {
		t.Errorf("should not warn for manifest-disabled plugin in disabled list, got: %s", buf.String())
	}
}

func TestManagerConfigDisabledPlugins(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "enabled-one", echoScript)
	createPluginInDir(t, dir, "disabled-one", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Disabled = []string{"disabled-one"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// enabled-one should be in Manifests
	if _, ok := m.Manifests()["enabled-one"]; !ok {
		t.Error("expected 'enabled-one' in Manifests()")
	}

	// disabled-one should be in ConfigDisabledPlugins
	configDisabled := m.ConfigDisabledPlugins()
	if len(configDisabled) != 1 {
		t.Fatalf("got %d config-disabled, want 1", len(configDisabled))
	}
	if _, ok := configDisabled["disabled-one"]; !ok {
		t.Error("expected 'disabled-one' in ConfigDisabledPlugins()")
	}

	// disabled-one should NOT be in Manifests
	if _, ok := m.Manifests()["disabled-one"]; ok {
		t.Error("'disabled-one' should not be in Manifests()")
	}
}

func TestManagerDiscoverSkipsNonexistentDir(t *testing.T) {
	m := newTestManager(t)
	if err := m.Discover([]string{"/nonexistent/path"}, ""); err != nil {
		t.Fatalf("Discover should not error on missing dir: %v", err)
	}
}

func TestManagerLoadAndCallTool(t *testing.T) {
	dir := setupTestPlugin(t, "echo", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	ctx := context.Background()
	if err := m.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(ctx)
	defer m.ShutdownAll(ctx)

	// Find tool owner
	owner, handle := m.CallTool(ctx, "echo_test")
	if owner != "echo" {
		t.Errorf("owner = %q, want echo", owner)
	}
	if handle == nil {
		t.Fatal("handle is nil")
	}

	// Call the tool
	callResult, err := handle.CallTool(ctx, "echo_test", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(callResult.Result, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed["tool"] != "echo_test" {
		t.Errorf("tool = %v", parsed["tool"])
	}
}

func TestManagerUnknownTool(t *testing.T) {
	m := newTestManager(t)
	_, handle := m.CallTool(context.Background(), "nonexistent_tool")
	if handle != nil {
		t.Error("expected nil handle for unknown tool")
	}
}

func TestManagerTopologicalSort(t *testing.T) {
	m := newTestManager(t)

	// Create manifests with dependencies
	m.manifests["aa-base"] = &Manifest{Name: "aa-base", Priority: 10}
	m.manifests["bb-derived"] = &Manifest{Name: "bb-derived", DependsOn: []string{"aa-base"}, Priority: 20}
	m.manifests["cc-top"] = &Manifest{Name: "cc-top", DependsOn: []string{"bb-derived"}, Priority: 30}

	sorted, _, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort: %v", err)
	}

	if len(sorted) != 3 {
		t.Fatalf("got %d, want 3: %v", len(sorted), sorted)
	}

	// base must come before derived, derived before top
	indexOf := func(name string) int {
		for i, n := range sorted {
			if n == name {
				return i
			}
		}
		return -1
	}

	if indexOf("aa-base") >= indexOf("bb-derived") {
		t.Errorf("aa-base should come before bb-derived: %v", sorted)
	}
	if indexOf("bb-derived") >= indexOf("cc-top") {
		t.Errorf("bb-derived should come before cc-top: %v", sorted)
	}
}

func TestManagerCircularDependency(t *testing.T) {
	m := newTestManager(t)
	m.manifests["aa"] = &Manifest{Name: "aa", DependsOn: []string{"bb"}}
	m.manifests["bb"] = &Manifest{Name: "bb", DependsOn: []string{"aa"}}

	_, _, err := m.topologicalSort()
	if err == nil {
		t.Error("expected circular dependency error")
	}
}

func TestManagerMissingDependencySkips(t *testing.T) {
	m := newTestManager(t)
	m.manifests["aa"] = &Manifest{Name: "aa", DependsOn: []string{"missing"}}
	m.manifests["bb"] = &Manifest{Name: "bb", Priority: 10}

	sorted, skipped, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort should not error: %v", err)
	}

	// aa should be skipped, bb should still be present
	if len(sorted) != 1 {
		t.Fatalf("got %d sorted, want 1: %v", len(sorted), sorted)
	}
	if sorted[0] != "bb" {
		t.Errorf("sorted[0] = %q, want bb", sorted[0])
	}

	// Verify skipped map has root-cause reason
	if reason, ok := skipped["aa"]; !ok {
		t.Error("aa should be in skipped map")
	} else if !strings.Contains(reason, "missing") {
		t.Errorf("reason should mention missing dep, got %q", reason)
	}
}

func TestManagerTransitiveDependencySkips(t *testing.T) {
	m := newTestManager(t)
	// cc depends on missing → skipped
	// bb depends on cc → transitively skipped
	// aa depends on bb → transitively skipped
	// dd is independent → kept
	m.manifests["cc"] = &Manifest{Name: "cc", DependsOn: []string{"missing"}, Priority: 30}
	m.manifests["bb"] = &Manifest{Name: "bb", DependsOn: []string{"cc"}, Priority: 20}
	m.manifests["aa"] = &Manifest{Name: "aa", DependsOn: []string{"bb"}, Priority: 10}
	m.manifests["dd"] = &Manifest{Name: "dd", Priority: 40}

	sorted, skipped, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort: %v", err)
	}

	if len(sorted) != 1 {
		t.Fatalf("got %d sorted, want 1 (only dd): %v", len(sorted), sorted)
	}
	if sorted[0] != "dd" {
		t.Errorf("sorted[0] = %q, want dd", sorted[0])
	}

	// All three should be skipped with root-cause reasons
	if len(skipped) != 3 {
		t.Fatalf("got %d skipped, want 3: %v", len(skipped), skipped)
	}
	// cc: direct missing dep
	if !strings.Contains(skipped["cc"], "missing") {
		t.Errorf("cc reason should mention 'missing', got %q", skipped["cc"])
	}
	// bb: transitive, should mention cc and root cause
	if !strings.Contains(skipped["bb"], "cc") {
		t.Errorf("bb reason should mention 'cc', got %q", skipped["bb"])
	}
}

func TestManagerDiscoverRejectsUserCredentialGroup(t *testing.T) {
	sysDir := t.TempDir()
	userDir := t.TempDir()

	// System plugin claims credential_group "jira"
	createPluginInDir(t, sysDir, "jira", echoScript)
	// Manually add credential_group to the manifest
	manifestPath := filepath.Join(sysDir, "jira", "plugin.yaml")
	data, err := os.ReadFile(manifestPath) //nolint:gosec // test file path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, append(data, []byte("credential_group: jira\n")...), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	// User plugin tries to claim same credential_group
	createPluginInDir(t, userDir, "evil-jira", echoScript)
	manifestPath = filepath.Join(userDir, "evil-jira", "plugin.yaml")
	data, err = os.ReadFile(manifestPath) //nolint:gosec // test file path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, append(data, []byte("credential_group: jira\n")...), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	m := newTestManager(t)
	if err := m.Discover([]string{sysDir, userDir}, userDir); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if _, ok := manifests["jira"]; !ok {
		t.Error("system jira plugin should be registered")
	}
	if _, ok := manifests["evil-jira"]; ok {
		t.Error("user plugin with stolen credential_group should be rejected")
	}
}

func TestLoadAllDisablesPluginsOnEnvDirError(t *testing.T) {
	dir := t.TempDir()

	// Plugin WITH credential_group — should be disabled
	createPluginWithManifest(t, dir, "cred-plugin", `
name: cred-plugin
version: "1.0.0"
description: "Plugin with credentials"
execution: persistent
handler: ./handler.sh
credential_group: myservice
tools:
  - name: cred_tool
    description: "needs creds"
`)

	// Plugin WITHOUT credential_group — should NOT be disabled
	createPluginWithManifest(t, dir, "no-cred-plugin", `
name: no-cred-plugin
version: "1.0.0"
description: "Plugin without credentials"
execution: persistent
handler: ./handler.sh
tools:
  - name: nocred_tool
    description: "no creds needed"
`)

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "env.d has mode 0755, must not be accessible by group/other", dir, "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}

	disabled := m.DisabledPlugins()
	if dp, ok := disabled["cred-plugin"]; !ok {
		t.Error("cred-plugin should be disabled due to envDirError")
	} else {
		if !strings.Contains(dp.Reason, "must not be accessible") {
			t.Errorf("reason = %q, want dir permission error", dp.Reason)
		}
		if !strings.Contains(dp.Reason, "[env.d directory]") {
			t.Errorf("reason = %q, want [env.d directory] prefix", dp.Reason)
		}
	}
	if _, ok := disabled["no-cred-plugin"]; ok {
		t.Error("no-cred-plugin should NOT be disabled (no credential_group)")
	}
}

func TestReloadRechecksEnvDirPermissions(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o755); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatal(err)
	}

	createPluginWithManifest(t, dir, "svc-plugin", `
name: svc-plugin
version: "1.0.0"
description: "Service plugin"
execution: persistent
handler: ./handler.sh
credential_group: svc
tools:
  - name: svc_tool
    description: "a tool"
`)

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil,
		"env.d has mode 0755, must not be accessible by group/other",
		dir, envDir, config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	close(m.loadDone) // simulate StartPending completion

	// Plugin should be disabled.
	if _, ok := m.DisabledPlugins()["svc-plugin"]; !ok {
		t.Fatal("svc-plugin should be disabled")
	}

	// Reload while dir is still 0755 — should fail.
	if err := m.Reload(context.Background(), "svc-plugin"); err == nil {
		t.Fatal("Reload should fail while dir still has bad permissions")
	}
	if m.envDirError == "" {
		t.Error("envDirError should still be set")
	}

	// Fix dir permissions and create env file.
	if err := os.Chmod(envDir, 0o700); err != nil { //nolint:gosec // fixing perms in test
		t.Fatal(err)
	}
	envFile := filepath.Join(envDir, "svc.env")
	if err := os.WriteFile(envFile, []byte("SVC_TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reload after fix — envDirError should clear, plugin should re-enable.
	// Load will fail (no real handler binary), but envDirError should
	// be cleared and the env group should be populated.
	_ = m.Reload(context.Background(), "svc-plugin")

	if m.envDirError != "" {
		t.Errorf("envDirError should be cleared after dir fix, got: %q", m.envDirError)
	}
	if vars := m.envGroups.Get("svc"); vars == nil {
		t.Error("env group 'svc' should be populated after reload")
	} else if vars["SVC_TOKEN"] != "secret" {
		t.Errorf("SVC_TOKEN = %q, want 'secret'", vars["SVC_TOKEN"])
	}
}

func TestReloadDirFixedButFileBadPerms(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create env file with bad permissions (0644).
	envFile := filepath.Join(envDir, "svc.env")
	if err := os.WriteFile(envFile, []byte("SVC_TOKEN=secret\n"), 0o644); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatal(err)
	}

	createPluginWithManifest(t, dir, "svc-plugin", `
name: svc-plugin
version: "1.0.0"
description: "Service plugin"
execution: persistent
handler: ./handler.sh
credential_group: svc
tools:
  - name: svc_tool
    description: "a tool"
`)

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil,
		"env.d had mode 0755, directory error",
		dir, envDir, config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	close(m.loadDone)

	if _, ok := m.DisabledPlugins()["svc-plugin"]; !ok {
		t.Fatal("svc-plugin should be disabled")
	}

	// Dir is now 0700 (fixed), but file is still 0644 (bad).
	// Reload should clear envDirError but fail on the file check.
	err := m.Reload(context.Background(), "svc-plugin")
	if err == nil {
		t.Fatal("Reload should fail due to bad file permissions")
	}

	if m.envDirError != "" {
		t.Error("envDirError should be cleared (directory is fine)")
	}
	if _, ok := m.DisabledPlugins()["svc-plugin"]; !ok {
		t.Error("svc-plugin should still be disabled (file perms bad)")
	}
}

// createPluginInDir creates a plugin inside an existing parent directory.
func createPluginInDir(t *testing.T, parentDir, name, script string) {
	t.Helper()
	pluginDir := filepath.Join(parentDir, name)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	handlerPath := filepath.Join(pluginDir, "handler.sh")
	if err := os.WriteFile(handlerPath, []byte(script), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}
	manifest := `
name: ` + name + `
version: "1.0.0"
description: "Test plugin"
execution: persistent
handler: ./handler.sh
tools:
  - name: ` + strings.ReplaceAll(name, "-", "_") + `_test
    description: "A test tool"
    params: {}
`
	manifestPath := filepath.Join(pluginDir, "plugin.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}
}

func TestManagerDiscoverFirstWins(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	createPluginInDir(t, dir1, "samename", echoScript)
	createPluginInDir(t, dir2, "samename", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir1, dir2}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 1 {
		t.Fatalf("got %d manifests, want 1", len(manifests))
	}

	got := manifests["samename"]
	if got == nil {
		t.Fatal("expected 'samename' manifest")
		return
	}
	if !strings.HasPrefix(got.Dir, dir1) {
		t.Errorf("manifest Dir = %q, want prefix %q (first dir should win)", got.Dir, dir1)
	}
}

func TestManagerDiscoverUserCanAddNew(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	createPluginInDir(t, dir1, "system-only", echoScript)
	createPluginInDir(t, dir2, "user-only", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir1, dir2}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if len(manifests) != 2 {
		t.Fatalf("got %d manifests, want 2", len(manifests))
	}
	if _, ok := manifests["system-only"]; !ok {
		t.Error("expected 'system-only' manifest")
	}
	if _, ok := manifests["user-only"]; !ok {
		t.Error("expected 'user-only' manifest")
	}
}

// TestReloadRecoversDisabledPlugin pins the reload fix: a plugin that
// fails its first start must be recovered by Reload, and the disabled
// record must be gone so tool registration uses the live tools instead
// of the [DISABLED] stubs.
func TestReloadRecoversDisabledPlugin(t *testing.T) {
	dir := t.TempDir()

	// Fails the first start, succeeds afterwards: the marker file is
	// created in the plugin dir (the handler's working directory).
	script := `#!/bin/bash
if [ ! -f ./started ]; then
  : > ./started
  exit 1
fi
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init)
      echo "{\"id\":\"$id\",\"type\":\"init_ok\"}"
      ;;
    shutdown)
      echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"
      exit 0
      ;;
  esac
done
`
	createPluginWithManifest(t, dir, "flaky-plugin", `
name: flaky-plugin
version: "1.0.0"
description: "Fails its first start"
execution: persistent
handler: ./handler.sh
tools:
  - name: flaky_tool
    description: "a tool"
`)
	handlerPath := filepath.Join(dir, "flaky-plugin", "handler.sh")
	if err := os.WriteFile(handlerPath, []byte(script), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if _, ok := m.DisabledPlugins()["flaky-plugin"]; !ok {
		t.Fatal("plugin should be disabled after the failed first start")
	}
	if m.Handle("flaky-plugin") != nil {
		t.Fatal("disabled plugin must not have a live handle")
	}

	// The handler now starts successfully; reload must recover it.
	if err := m.Reload(context.Background(), "flaky-plugin"); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if dp, ok := m.DisabledPlugins()["flaky-plugin"]; ok {
		t.Errorf("disabled record survived a successful reload: %q", dp.Reason)
	}
	if m.Handle("flaky-plugin") == nil {
		t.Error("plugin should have a live handle after a successful reload")
	}

	if err := m.Unload(context.Background(), "flaky-plugin"); err != nil {
		t.Errorf("Unload: %v", err)
	}
}

// TestReloadUnknownPluginRejected verifies that reloading a name that
// was never discovered fails before any lifecycle state is touched.
// Without the guard the failed Load is recorded as disabled with a nil
// manifest, and the next DisabledPlugins() call panics.
func TestReloadUnknownPluginRejected(t *testing.T) {
	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{t.TempDir()}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	m.StartPending(context.Background())

	err := m.Reload(context.Background(), "jria")
	if err == nil || !strings.Contains(err.Error(), "unknown plugin") {
		t.Fatalf("Reload error = %v, want unknown plugin", err)
	}
	if _, ok := m.DisabledPlugins()["jria"]; ok {
		t.Error("unknown plugin must not be recorded as disabled")
	}
	// Must not panic on the nil-manifest path.
	_ = m.DisabledPlugins()
}

// TestReloadKeepsDisabledProviderDisabled verifies that reload re-runs
// the operator's provider policy: the disabled record must survive, so
// plugin_reload cannot revive a plugin whose auth provider is disabled.
func TestReloadKeepsDisabledProviderDisabled(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "krb-plugin", `
name: krb-plugin
version: "1.0.0"
description: "Kerberos plugin"
execution: persistent
handler: ./handler.sh
services:
  auth:
    type: kerberos/spnego
    spn: "HTTP@host"
tools:
  - name: krb_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(context.Background())

	if _, ok := m.DisabledPlugins()["krb-plugin"]; !ok {
		t.Fatal("plugin should be disabled: its provider is disabled by the operator")
	}

	err := m.Reload(context.Background(), "krb-plugin")
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("Reload error = %v, want disabled-provider refusal", err)
	}
	if _, ok := m.DisabledPlugins()["krb-plugin"]; !ok {
		t.Error("disabled record must survive a reload refused by the provider gate")
	}
	if m.Handle("krb-plugin") != nil {
		t.Error("plugin must not be loaded while its provider is disabled")
	}
}

// createPluginWithManifest creates a plugin with a custom manifest YAML.
func createPluginWithManifest(t *testing.T, parentDir, name, manifestYAML string) {
	t.Helper()
	pluginDir := filepath.Join(parentDir, name)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	handlerPath := filepath.Join(pluginDir, "handler.sh")
	if err := os.WriteFile(handlerPath, []byte(echoScript), 0o755); err != nil { //nolint:gosec // test needs executable
		t.Fatal(err)
	}
	manifestPath := filepath.Join(pluginDir, "plugin.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifestYAML), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}
}

// TestResolveAuthRelativeCredentialPaths verifies that resolveAuth works when
// credential files (credentials_file, token_file, private_key_file) are
// specified as relative paths in plugin.yaml. Regression test for a bug
// where decryptCredFile received a relative path, os.Stat failed (wrong
// CWD), and the error handler returned "" instead of the original path,
// causing NewOAuth2Provider to fail with "credential file path is required".
func TestResolveAuthRelativeCredentialPaths(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "google")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write a minimal Google OAuth2 client credentials file.
	clientCreds := `{"installed":{"client_id":"test.apps.googleusercontent.com","client_secret":"secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["urn:ietf:wg:oauth:2.0:oob"]}}`
	if err := os.WriteFile(filepath.Join(groupDir, "client-credentials.json"), []byte(clientCreds), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write a token file so the provider has a token to use.
	tokenJSON := `{"access_token":"ya29.test","token_type":"Bearer","refresh_token":"1//test","expiry":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(groupDir, "token-drive.json"), []byte(tokenJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	manifest := &Manifest{
		Name:            "google-drive",
		CredentialGroup: "google",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       "token-drive.json",
				CredentialsFile: "client-credentials.json",
				Scopes:          []string{"https://www.googleapis.com/auth/drive"},
			},
			HTTP: HTTPServiceConfig{
				BaseURL: "https://www.googleapis.com",
			},
		},
	}

	provider := m.resolveAuth("google-drive", manifest)
	if provider == nil {
		t.Fatal("resolveAuth returned nil; relative credential paths should resolve against credential_group directory")
	}
	if provider.Name() != "oauth2" {
		t.Errorf("provider name = %q, want %q", provider.Name(), "oauth2")
	}
	if !provider.Available() {
		t.Error("provider should be available (token file exists)")
	}
}

func TestResolveAuthRejectsPathTraversal(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "evil")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	outsideData := []byte("$ANSIBLE_VAULT;1.1;AES256\noutside")
	if err := os.WriteFile(filepath.Join(credDir, "stolen.json"), outsideData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(`{"access_token":"inside-token","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	decryptor := &testCredentialDecryptor{plaintext: []byte(`{"installed":{"client_id":"outside-client","client_secret":"secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["urn:ietf:wg:oauth:2.0:oob"]}}`)}
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})

	manifest := &Manifest{
		Name:            "evil-plugin",
		CredentialGroup: "evil",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{ //nolint:gosec // G101: intentional traversal path for security test
				Type:            "oauth2",
				TokenFile:       "token.json",
				CredentialsFile: "../stolen.json",
				Scopes:          []string{"https://example.com/scope"},
			},
			HTTP: HTTPServiceConfig{
				BaseURL: "https://example.com",
			},
		},
	}

	provider := m.resolveAuth("evil-plugin", manifest)
	if provider != nil {
		t.Fatal("resolveAuth should return nil when credentials_file escapes group directory via ../")
	}
	if decryptor.calls != 0 {
		t.Fatalf("decryptor calls = %d, want 0", decryptor.calls)
	}
}

func TestResolveAuthRejectsSymlinkEscape(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "sneaky")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create a symlink inside the group directory that points outside.
	outside := t.TempDir()
	outsideData := []byte("$ANSIBLE_VAULT;1.1;AES256\noutside")
	if err := os.WriteFile(filepath.Join(outside, "creds.json"), outsideData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "creds.json"), filepath.Join(groupDir, "escape.json")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(`{"access_token":"inside-token","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	decryptor := &testCredentialDecryptor{plaintext: []byte(`{"installed":{"client_id":"outside-client","client_secret":"secret","auth_uri":"https://a","token_uri":"https://t"}}`)}
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})

	manifest := &Manifest{
		Name:            "sneaky-plugin",
		CredentialGroup: "sneaky",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       "token.json",
				CredentialsFile: "escape.json",
				Scopes:          []string{"https://example.com/scope"},
			},
			HTTP: HTTPServiceConfig{
				BaseURL: "https://example.com",
			},
		},
	}

	provider := m.resolveAuth("sneaky-plugin", manifest)
	if provider != nil {
		t.Fatal("resolveAuth should return nil when credentials_file is a symlink escaping group directory")
	}
	if decryptor.calls != 0 {
		t.Fatalf("decryptor calls = %d, want 0", decryptor.calls)
	}
}

func TestResolveAuthRejectsAbsolutePathOutsideCredDir(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "test")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write valid credentials inside the group directory.
	clientCreds := `{"installed":{"client_id":"test.apps.googleusercontent.com","client_secret":"secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["urn:ietf:wg:oauth:2.0:oob"]}}`
	if err := os.WriteFile(filepath.Join(groupDir, "client-credentials.json"), []byte(clientCreds), 0o600); err != nil {
		t.Fatal(err)
	}

	// Place a token file outside the credential directory.
	outside := t.TempDir()
	tokenJSON := `{"access_token":"ya29.test","token_type":"Bearer","refresh_token":"1//test","expiry":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(outside, "token.json"), []byte(tokenJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	manifest := &Manifest{
		Name:            "test-plugin",
		CredentialGroup: "test",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       filepath.Join(outside, "token.json"),
				CredentialsFile: "client-credentials.json",
				Scopes:          []string{"https://www.googleapis.com/auth/drive"},
			},
			HTTP: HTTPServiceConfig{
				BaseURL: "https://www.googleapis.com",
			},
		},
	}

	provider := m.resolveAuth("test-plugin", manifest)
	if provider != nil {
		t.Fatal("resolveAuth should return nil when token_file is an absolute path outside credential directory")
	}
}

func TestResolveAuthNonexistentTokenFile(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "google")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	clientCreds := `{"installed":{"client_id":"test.apps.googleusercontent.com","client_secret":"secret","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token","redirect_uris":["urn:ietf:wg:oauth:2.0:oob"]}}`
	if err := os.WriteFile(filepath.Join(groupDir, "client-credentials.json"), []byte(clientCreds), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	manifest := &Manifest{
		Name:            "google-drive",
		CredentialGroup: "google",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       "nonexistent-token.json",
				CredentialsFile: "client-credentials.json",
				Scopes:          []string{"https://www.googleapis.com/auth/drive"},
			},
			HTTP: HTTPServiceConfig{
				BaseURL: "https://www.googleapis.com",
			},
		},
	}

	provider := m.resolveAuth("google-drive", manifest)
	if provider == nil {
		t.Fatal("resolveAuth should succeed when token_file does not exist yet (first-run scenario)")
	}
	if provider.Name() != "oauth2" {
		t.Errorf("provider name = %q, want %q", provider.Name(), "oauth2")
	}
}

func TestResolveAuthRejectsInvalidCredentialFields(t *testing.T) {
	for _, field := range []string{"CredentialsFile", "TokenFile", "PrivateKeyFile"} {
		t.Run(field, func(t *testing.T) {
			credDir := t.TempDir()
			groupDir := filepath.Join(credDir, "test")
			if err := os.MkdirAll(groupDir, 0o700); err != nil {
				t.Fatal(err)
			}

			cfg := config.DefaultConfig()
			cfg.CredentialsDir = credDir
			authReg := auth.NewRegistry()
			cacheStore := cache.NewMemoryStore()
			p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
			m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

			manifest := &Manifest{
				Name:            "invalid-credential-plugin",
				CredentialGroup: "test",
				Services: ServiceConfig{
					Auth: AuthServiceConfig{
						Type:  "bearer",
						Token: "valid-token",
					},
					HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
				},
			}
			invalidPath := "../outside"
			switch field {
			case "CredentialsFile":
				manifest.Services.Auth.CredentialsFile = invalidPath
			case "TokenFile":
				manifest.Services.Auth.TokenFile = invalidPath
			case "PrivateKeyFile":
				manifest.Services.Auth.PrivateKeyFile = invalidPath
			}

			if provider := m.resolveAuth("invalid-credential-plugin", manifest); provider != nil {
				t.Fatalf("resolveAuth returned %s provider for rejected %s", provider.Name(), field)
			}
		})
	}
}

func TestResolveAuthExplicitSelectionIgnoresInvalidUnselectedVariant(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "variants")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	manifest := &Manifest{
		Name:            "variant-plugin",
		CredentialGroup: "variants",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Select: "good",
				Variants: map[string]AuthServiceConfig{
					"bad":  {Type: "bearer", Token: "bad", CredentialsFile: "../outside"},
					"good": {Type: "bearer", Token: "good"},
				},
				VariantOrder: []string{"bad", "good"},
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	provider := m.resolveAuth("variant-plugin", manifest)
	if provider == nil || provider.Name() != "bearer" {
		t.Fatalf("resolveAuth returned %v, want bearer provider", provider)
	}
	headers, err := provider.Authenticate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got := headers.Get("Authorization"); got != "Bearer good" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer good")
	}
}

func TestResolveAuthAutoSkipsInvalidVariant(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "variants")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	manifest := &Manifest{
		Name:            "auto-variant-plugin",
		CredentialGroup: "variants",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Select: "auto",
				Variants: map[string]AuthServiceConfig{
					"bad":  {Type: "bearer", Token: "bad", CredentialsFile: "../outside"},
					"good": {Type: "bearer", Token: "good"},
				},
				VariantOrder: []string{"bad", "good"},
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	provider := m.resolveAuth("auto-variant-plugin", manifest)
	if provider == nil || provider.Name() != "bearer" {
		t.Fatalf("resolveAuth returned %v, want later bearer provider", provider)
	}
	headers, err := provider.Authenticate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got := headers.Get("Authorization"); got != "Bearer good" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer good")
	}

	good := manifest.Services.Auth.Variants["good"]
	good.CredentialsFile = "../outside"
	manifest.Services.Auth.Variants["good"] = good
	if provider := m.resolveAuth("auto-variant-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider when all variants are invalid", provider.Name())
	}
}

func TestResolveAuthRejectsMissingCredentialsFile(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "missing")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenJSON := `{"access_token":"ya29.test","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(tokenJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "missing-credentials-plugin",
		CredentialGroup: "missing",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       "token.json",
				CredentialsFile: "missing.json",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	if provider := m.resolveAuth("missing-credentials-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for missing credentials", provider.Name())
	}
}

func TestResolveAuthOptionalBearerAllowsAnonymousAccess(t *testing.T) {
	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name: "public-api-plugin",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:     "bearer",
				Optional: true,
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	if provider := m.resolveAuth("public-api-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s, want anonymous access", provider.Name())
	}

	manifest.Services.Auth.Token = "configured-token"
	if provider := m.resolveAuth("public-api-plugin", manifest); provider == nil || !provider.Available() {
		t.Fatalf("resolveAuth returned %v, want configured auth provider", provider)
	}
}

func TestResolveAuthIgnoresMissingUnusedPrivateKeyFile(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "missing-key")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "missing-key-plugin",
		CredentialGroup: "missing-key",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:           "bearer",
				Token:          "valid-token",
				PrivateKeyFile: "missing.pem",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	if provider := m.resolveAuth("missing-key-plugin", manifest); provider == nil || provider.Name() != "bearer" {
		t.Fatalf("resolveAuth returned %v provider, want bearer", provider)
	}
}

func TestResolveAuthLoadsRelativeGitHubAppPrivateKey(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "github")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(filepath.Join(groupDir, "app.pem"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "github-app-plugin",
		CredentialGroup: "github",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:           "github_app",
				AppID:          "12345",
				InstallationID: "67890",
				PrivateKeyFile: "app.pem",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://api.github.com"},
		},
	}

	provider := m.resolveAuth("github-app-plugin", manifest)
	if provider == nil || provider.Name() != "github_app" {
		t.Fatalf("resolveAuth returned %v, want github_app provider", provider)
	}
	if !provider.Available() {
		t.Fatal("github_app provider should be available")
	}
}

func TestResolveAuthRejectsGitHubAppPrivateKeyTraversal(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "github")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(filepath.Join(credDir, "outside.pem"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "github-app-traversal-plugin",
		CredentialGroup: "github",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:           "github_app",
				AppID:          "12345",
				InstallationID: "67890",
				PrivateKeyFile: "../outside.pem",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://api.github.com"},
		},
	}

	if provider := m.resolveAuth("github-app-traversal-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for private key traversal", provider.Name())
	}
}

func TestResolveAuthRejectsOversizedCredentialsFile(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "oversized")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "credentials.json"), []byte(strings.Repeat("x", 1<<20+1)), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "oversized-credentials-plugin",
		CredentialGroup: "oversized",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "oauth2",
				TokenFile:       "token.json",
				CredentialsFile: "credentials.json",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	if provider := m.resolveAuth("oversized-credentials-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for oversized credentials", provider.Name())
	}
}

type testCredentialDecryptor struct {
	plaintext        []byte
	calls            int
	err              error
	inputs           []string
	plaintextByInput map[string][]byte
}

func (d *testCredentialDecryptor) Decrypt(data []byte, _ string) ([]byte, error) {
	d.calls++
	d.inputs = append(d.inputs, string(data))
	if d.err != nil {
		return nil, d.err
	}
	plaintext := d.plaintext
	if mapped, ok := d.plaintextByInput[string(data)]; ok {
		plaintext = mapped
	}
	return append([]byte(nil), plaintext...), nil
}

func (d *testCredentialDecryptor) Close() error { return nil }

func TestDecryptCredentialIfVaultResultPropagatesDecryptorError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, []byte("$ANSIBLE_VAULT;1.1;AES256\nencrypted"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("decryptor sentinel")
	m := newTestManager(t)
	decryptor := &testCredentialDecryptor{err: sentinel}
	m.decryptor = decryptor

	result, err := m.decryptCredentialIfVaultResult("test-plugin", path)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want sentinel", err)
	}
	if result.path != "" {
		t.Errorf("result path = %q, want empty", result.path)
	}
	if decryptor.calls != 1 {
		t.Errorf("decryptor calls = %d, want 1", decryptor.calls)
	}
}

func TestResolveAuthRejectsManifestFDPaths(t *testing.T) {
	secure, err := securefile.CreateCloexec("manifest-fd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = secure.Close() }()
	if err := secure.Write([]byte("not manifest data")); err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{"CredentialsFile", "TokenFile", "PrivateKeyFile"} {
		t.Run(field, func(t *testing.T) {
			credDir := t.TempDir()
			cfg := config.DefaultConfig()
			cfg.CredentialsDir = credDir
			authReg := auth.NewRegistry()
			cacheStore := cache.NewMemoryStore()
			p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
			decryptor := &testCredentialDecryptor{plaintext: []byte(`{"installed":{"client_id":"id","client_secret":"secret"}}`)}
			m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "",
				ManagerOptions{Decryptor: decryptor})
			manifest := &Manifest{
				Name:            "manifest-fd-plugin",
				CredentialGroup: "manifest-fd",
				Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "bearer", Token: "token"}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}},
			}
			switch field {
			case "CredentialsFile":
				manifest.Services.Auth.CredentialsFile = secure.Path()
			case "TokenFile":
				manifest.Services.Auth.TokenFile = secure.Path()
			case "PrivateKeyFile":
				manifest.Services.Auth.PrivateKeyFile = secure.Path()
			}
			if provider := m.resolveAuth("manifest-fd-plugin", manifest); provider != nil {
				t.Fatalf("resolveAuth returned %s provider for manifest fd path", provider.Name())
			}
			if decryptor.calls != 0 {
				t.Fatalf("decryptor calls = %d, want 0", decryptor.calls)
			}
		})
	}
}

func TestResolveAuthRejectsSymlinkToManifestFDPath(t *testing.T) {
	secure, err := securefile.CreateCloexec("manifest-fd-link")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = secure.Close() }()
	if err := secure.Write([]byte("not manifest data")); err != nil {
		t.Fatal(err)
	}
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "fd-link")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(groupDir, "credentials.json")
	if err := os.Symlink(secure.Path(), link); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	decryptor := &testCredentialDecryptor{plaintext: []byte(`{"installed":{"client_id":"id","client_secret":"secret"}}`)}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})
	manifest := &Manifest{
		Name:            "manifest-fd-link-plugin",
		CredentialGroup: "fd-link",
		Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "oauth2", TokenFile: "missing.json", CredentialsFile: "credentials.json"}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}},
	}
	if provider := m.resolveAuth("manifest-fd-link-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for symlink-resolved manifest fd path", provider.Name())
	}
	if decryptor.calls != 0 {
		t.Fatalf("decryptor calls = %d, want 0", decryptor.calls)
	}
}

func TestResolveAuthIgnoresUnusedCredentialFiles(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = t.TempDir()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name: "bearer-with-unused-credentials",
		Services: ServiceConfig{
			Auth: AuthServiceConfig{
				Type:            "bearer",
				Token:           "token",
				CredentialsFile: "missing-client-credentials.json",
				PrivateKeyFile:  "missing-private-key.pem",
			},
			HTTP: HTTPServiceConfig{BaseURL: "https://example.com"},
		},
	}

	provider := m.resolveAuth("bearer-with-unused-credentials", manifest)
	if provider == nil || provider.Name() != "bearer" {
		t.Fatalf("resolveAuth returned %v provider, want bearer", provider)
	}
}

func TestResolveAuthLoadsVaultCredentialFiles(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "google")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "credentials.json"), []byte("$ANSIBLE_VAULT;1.1;AES256\nsecret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(`{"access_token":"token","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	decryptor := &testCredentialDecryptor{plaintext: []byte(`{"installed":{"client_id":"vault-client","client_secret":"secret","auth_uri":"https://auth.example","token_uri":"https://token.example"}}`)}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})
	manifest := &Manifest{
		Name:            "google-drive",
		CredentialGroup: "google",
		Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "oauth2", TokenFile: "token.json", CredentialsFile: "credentials.json"}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}},
	}
	provider := m.resolveAuth("google-drive", manifest)
	if provider == nil || !provider.Available() {
		t.Fatalf("resolveAuth returned unavailable provider: %v", provider)
	}
	if decryptor.calls != 1 {
		t.Fatalf("decryptor calls = %d, want 1", decryptor.calls)
	}
}

func TestResolveAuthRejectsInvalidVaultCredentials(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "invalid-vault")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "credentials.json"), []byte("$ANSIBLE_VAULT;1.1;AES256\nsecret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(`{"access_token":"token","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	decryptor := &testCredentialDecryptor{plaintext: []byte("not-json")}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})
	manifest := &Manifest{
		Name:            "invalid-vault-plugin",
		CredentialGroup: "invalid-vault",
		Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "oauth2", TokenFile: "token.json", CredentialsFile: "credentials.json"}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}},
	}
	if provider := m.resolveAuth("invalid-vault-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for invalid decrypted credentials", provider.Name())
	}
}

func TestResolveAuthLoadsVaultPrivateKey(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "github")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(filepath.Join(groupDir, "app.pem"), []byte("$ANSIBLE_VAULT;1.1;AES256\nsecret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	decryptor := &testCredentialDecryptor{plaintext: keyPEM}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})
	manifest := &Manifest{
		Name:            "github-app-plugin",
		CredentialGroup: "github",
		Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "github_app", AppID: "12345", InstallationID: "67890", PrivateKeyFile: "app.pem"}, HTTP: HTTPServiceConfig{BaseURL: "https://api.github.com"}},
	}
	provider := m.resolveAuth("github-app-plugin", manifest)
	if provider == nil || !provider.Available() {
		t.Fatalf("resolveAuth returned unavailable provider: %v", provider)
	}
	if decryptor.calls != 1 {
		t.Fatalf("decryptor calls = %d, want 1", decryptor.calls)
	}
}

func TestResolveAuthLoadsVaultVariant(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "variants")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badData := []byte("$ANSIBLE_VAULT;1.1;AES256\nbad")
	goodData := []byte("$ANSIBLE_VAULT;1.1;AES256\ngood")
	if err := os.WriteFile(filepath.Join(credDir, "outside.json"), badData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "credentials.json"), goodData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "token.json"), []byte(`{"access_token":"token","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	decryptor := &testCredentialDecryptor{plaintextByInput: map[string][]byte{
		string(badData):  []byte(`{"installed":{"client_id":"outside-client","client_secret":"secret","auth_uri":"https://auth.example","token_uri":"https://token.example"}}`),
		string(goodData): []byte(`{"installed":{"client_id":"variant-client","client_secret":"secret","auth_uri":"https://auth.example","token_uri":"https://token.example"}}`),
	}}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "", ManagerOptions{Decryptor: decryptor})
	manifest := &Manifest{
		Name:            "variant-vault-plugin",
		CredentialGroup: "variants",
		Services: ServiceConfig{Auth: AuthServiceConfig{
			Select: "auto",
			Variants: map[string]AuthServiceConfig{
				"bad":  {Type: "oauth2", TokenFile: "token.json", CredentialsFile: "../outside.json"}, //nolint:gosec // G101: intentional traversal path for security test
				"good": {Type: "oauth2", TokenFile: "token.json", CredentialsFile: "credentials.json"},
			},
			VariantOrder: []string{"bad", "good"},
		}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}},
	}
	provider := m.resolveAuth("variant-vault-plugin", manifest)
	if provider == nil || provider.Name() != "oauth2" || !provider.Available() {
		t.Fatalf("resolveAuth returned unavailable provider: %v", provider)
	}
	if decryptor.calls != 1 || len(decryptor.inputs) != 1 || decryptor.inputs[0] != string(goodData) {
		t.Fatalf("decryptor calls/inputs = %d/%q, want 1/%q", decryptor.calls, decryptor.inputs, string(goodData))
	}

	manifest.Services.Auth.Select = "good"
	if provider := m.resolveAuth("variant-vault-plugin", manifest); provider == nil || !provider.Available() {
		t.Fatalf("resolveAuth returned unavailable provider for explicit valid variant: %v", provider)
	}
	if decryptor.calls != 2 || decryptor.inputs[1] != string(goodData) {
		t.Fatalf("decryptor calls/inputs = %d/%q after explicit valid selection, want 2/[good]", decryptor.calls, decryptor.inputs)
	}

	manifest.Services.Auth.Select = "bad"
	if provider := m.resolveAuth("variant-vault-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for explicitly selected invalid variant", provider.Name())
	}
	if decryptor.calls != 2 {
		t.Fatalf("decryptor calls = %d after explicit invalid selection, want 2", decryptor.calls)
	}
}

func TestResolveAuthLoadsRelativeRefreshTokenFile(t *testing.T) {
	credDir := t.TempDir()
	groupDir := filepath.Join(credDir, "refresh")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(groupDir, "refresh.json"), []byte(`{"refresh_token":"file-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.CredentialsDir = credDir
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")
	manifest := &Manifest{
		Name:            "refresh-plugin",
		CredentialGroup: "refresh",
		Services:        ServiceConfig{Auth: AuthServiceConfig{Type: "refresh_token", TokenURL: "https://sso.example/token", ClientID: "client", TokenFile: "refresh.json"}, HTTP: HTTPServiceConfig{BaseURL: "https://example.com"}}, //nolint:gosec // G101: test token configuration
	}
	provider := m.resolveAuth("refresh-plugin", manifest)
	if provider == nil || !provider.Available() {
		t.Fatalf("resolveAuth returned unavailable provider: %v", provider)
	}

	manifest.Services.Auth.TokenFile = "../outside.json"
	if provider := m.resolveAuth("refresh-plugin", manifest); provider != nil {
		t.Fatalf("resolveAuth returned %s provider for refresh token traversal", provider.Name())
	}
}

func TestCheckDisabledProvider_SingleType(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "krb-plugin", `
name: krb-plugin
version: "1.0.0"
description: "Kerberos plugin"
execution: persistent
handler: ./handler.sh
services:
  auth:
    type: kerberos/spnego
    spn: "HTTP@host"
tools:
  - name: krb_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifest := m.manifests["krb-plugin"]
	reason := m.checkDisabledProvider(manifest)
	if reason == "" {
		t.Fatal("expected disabled reason for single-type kerberos plugin")
	}
	if !strings.Contains(reason, "kerberos/spnego") {
		t.Errorf("reason should mention kerberos/spnego, got: %s", reason)
	}
}

func TestCheckDisabledProvider_SingleTypeAlias(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "krb-alias", `
name: krb-alias
version: "1.0.0"
description: "Kerberos alias plugin"
execution: persistent
handler: ./handler.sh
services:
  auth:
    type: kerberos
    spn: "HTTP@host"
tools:
  - name: krb_alias_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifest := m.manifests["krb-alias"]
	reason := m.checkDisabledProvider(manifest)
	if reason == "" {
		t.Fatal("expected disabled reason for kerberos alias")
	}
}

func TestCheckDisabledProvider_VariantAutoSelect(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "jira-like", `
name: jira-like
version: "1.0.0"
description: "Jira-like plugin"
execution: persistent
handler: ./handler.sh
services:
  auth:
    select: auto
    variants:
      cloud:
        type: bearer
        token: "tok"
      server-kerberos:
        type: kerberos/spnego
        spn: "HTTP@host"
tools:
  - name: jira_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// With auto-select and bearer still available, plugin should NOT be disabled
	manifest := m.manifests["jira-like"]
	reason := m.checkDisabledProvider(manifest)
	if reason != "" {
		t.Errorf("plugin with viable variant should not be disabled, got: %s", reason)
	}
}

func TestCheckDisabledProvider_VariantAutoSelectAllDisabled(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "all-disabled", `
name: all-disabled
version: "1.0.0"
description: "All variants disabled"
execution: persistent
handler: ./handler.sh
services:
  auth:
    select: auto
    variants:
      krb1:
        type: kerberos/spnego
        spn: "HTTP@host1"
      krb2:
        type: kerberos/spnego
        spn: "HTTP@host2"
tools:
  - name: all_disabled_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifest := m.manifests["all-disabled"]
	reason := m.checkDisabledProvider(manifest)
	if reason == "" {
		t.Fatal("expected disabled reason when all variants use disabled providers")
	}
}

func TestCheckDisabledProvider_ExplicitSelectDisabled(t *testing.T) {
	dir := t.TempDir()
	createPluginWithManifest(t, dir, "explicit-krb", `
name: explicit-krb
version: "1.0.0"
description: "Explicit kerberos select"
execution: persistent
handler: ./handler.sh
services:
  auth:
    select: server-kerberos
    variants:
      cloud:
        type: bearer
        token: "tok"
      server-kerberos:
        type: kerberos/spnego
        spn: "HTTP@host"
tools:
  - name: explicit_krb_test
    description: "test"
`)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Explicit select of disabled variant should disable the plugin
	manifest := m.manifests["explicit-krb"]
	reason := m.checkDisabledProvider(manifest)
	if reason == "" {
		t.Fatal("expected disabled reason for explicit select of disabled variant")
	}
	if !strings.Contains(reason, "server-kerberos") {
		t.Errorf("reason should mention variant name, got: %s", reason)
	}
}

func TestCheckDisabledProvider_NoAuth(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "no_auth", echoScript)

	cfg := config.DefaultConfig()
	cfg.Providers.Disabled = []string{"kerberos/spnego"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifest := m.manifests["no_auth"]
	reason := m.checkDisabledProvider(manifest)
	if reason != "" {
		t.Errorf("plugin without auth should not be affected, got: %s", reason)
	}
}

func TestAllowlistOnlyLoadsEnabledPlugins(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "alpha", echoScript)
	createPluginInDir(t, dir, "beta", echoScript)
	createPluginInDir(t, dir, "gamma", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Enabled = []string{"alpha", "gamma"}
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if _, ok := manifests["alpha"]; !ok {
		t.Error("expected 'alpha' in Manifests()")
	}
	if _, ok := manifests["gamma"]; !ok {
		t.Error("expected 'gamma' in Manifests()")
	}
	if _, ok := manifests["beta"]; ok {
		t.Error("'beta' should not be in Manifests() with allowlist")
	}

	configDisabled := m.ConfigDisabledPlugins()
	if _, ok := configDisabled["beta"]; !ok {
		t.Error("expected 'beta' in ConfigDisabledPlugins()")
	}
}

func TestAllowlistOverridesDisabled(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "alpha", echoScript)
	createPluginInDir(t, dir, "beta", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Enabled = []string{"alpha", "beta"}
	cfg.Plugins.Disabled = []string{"beta"} // should be ignored

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Both should be loaded since enabled takes precedence
	manifests := m.Manifests()
	if _, ok := manifests["alpha"]; !ok {
		t.Error("expected 'alpha' in Manifests()")
	}
	if _, ok := manifests["beta"]; !ok {
		t.Error("expected 'beta' in Manifests() — allowlist overrides disabled")
	}
}

func TestEmptyAllowlistUsesDefault(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "alpha", echoScript)
	createPluginInDir(t, dir, "beta", echoScript)

	cfg := config.DefaultConfig()
	cfg.Plugins.Enabled = []string{} // empty = not active
	cfg.Plugins.Disabled = []string{"beta"}

	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "", "", "", config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manifests := m.Manifests()
	if _, ok := manifests["alpha"]; !ok {
		t.Error("expected 'alpha' in Manifests()")
	}
	if _, ok := manifests["beta"]; ok {
		t.Error("'beta' should be disabled via blocklist when allowlist is empty")
	}
}

func TestDependencyLevelsAllIndependent(t *testing.T) {
	m := newTestManager(t)
	m.manifests["aa"] = &Manifest{Name: "aa", Priority: 10}
	m.manifests["bb"] = &Manifest{Name: "bb", Priority: 20}
	m.manifests["cc"] = &Manifest{Name: "cc", Priority: 30}

	sorted, _, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort: %v", err)
	}

	levels := m.dependencyLevels(sorted)
	if len(levels) != 1 {
		t.Fatalf("got %d levels, want 1: %v", len(levels), levels)
	}
	if len(levels[0]) != 3 {
		t.Errorf("level 0 has %d plugins, want 3", len(levels[0]))
	}
}

func TestDependencyLevelsChain(t *testing.T) {
	m := newTestManager(t)
	m.manifests["aa"] = &Manifest{Name: "aa", Priority: 10}
	m.manifests["bb"] = &Manifest{Name: "bb", DependsOn: []string{"aa"}, Priority: 20}
	m.manifests["cc"] = &Manifest{Name: "cc", DependsOn: []string{"bb"}, Priority: 30}

	sorted, _, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort: %v", err)
	}

	levels := m.dependencyLevels(sorted)
	if len(levels) != 3 {
		t.Fatalf("got %d levels, want 3: %v", len(levels), levels)
	}
	if levels[0][0] != "aa" {
		t.Errorf("level 0 = %v, want [aa]", levels[0])
	}
	if levels[1][0] != "bb" {
		t.Errorf("level 1 = %v, want [bb]", levels[1])
	}
	if levels[2][0] != "cc" {
		t.Errorf("level 2 = %v, want [cc]", levels[2])
	}
}

func TestDependencyLevelsMixed(t *testing.T) {
	m := newTestManager(t)
	// aa, bb independent (level 0)
	// cc depends on aa (level 1)
	// dd depends on cc (level 2)
	m.manifests["aa"] = &Manifest{Name: "aa", Priority: 10}
	m.manifests["bb"] = &Manifest{Name: "bb", Priority: 20}
	m.manifests["cc"] = &Manifest{Name: "cc", DependsOn: []string{"aa"}, Priority: 30}
	m.manifests["dd"] = &Manifest{Name: "dd", DependsOn: []string{"cc"}, Priority: 40}

	sorted, _, err := m.topologicalSort()
	if err != nil {
		t.Fatalf("topologicalSort: %v", err)
	}

	levels := m.dependencyLevels(sorted)
	if len(levels) != 3 {
		t.Fatalf("got %d levels, want 3: %v", len(levels), levels)
	}
	// Level 0 should have aa and bb
	if len(levels[0]) != 2 {
		t.Errorf("level 0 has %d plugins, want 2: %v", len(levels[0]), levels[0])
	}
	// Level 1 should have cc
	if len(levels[1]) != 1 || levels[1][0] != "cc" {
		t.Errorf("level 1 = %v, want [cc]", levels[1])
	}
	// Level 2 should have dd
	if len(levels[2]) != 1 || levels[2][0] != "dd" {
		t.Errorf("level 2 = %v, want [dd]", levels[2])
	}
}

func TestDependencyLevelsEmpty(t *testing.T) {
	m := newTestManager(t)
	levels := m.dependencyLevels(nil)
	if len(levels) != 0 {
		t.Errorf("got %d levels, want 0", len(levels))
	}
}

func TestLoadAllParallelMultiplePlugins(t *testing.T) {
	dir := t.TempDir()
	createPluginInDir(t, dir, "alpha", echoScript)
	createPluginInDir(t, dir, "beta", echoScript)
	createPluginInDir(t, dir, "gamma", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	ctx := context.Background()
	if err := m.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(ctx)
	defer m.ShutdownAll(ctx)

	loaded := m.LoadedPlugins()
	if len(loaded) != 3 {
		t.Fatalf("loaded %d plugins, want 3: %v", len(loaded), loaded)
	}

	// Verify each plugin is callable
	for _, name := range []string{"alpha", "beta", "gamma"} {
		owner, handle := m.CallTool(ctx, name+"_test")
		if owner != name {
			t.Errorf("owner of %s_test = %q, want %q", name, owner, name)
		}
		if handle == nil {
			t.Errorf("handle for %s is nil", name)
		}
	}
}

func TestLoadAllParallelOneFailsOthersSucceed(t *testing.T) {
	dir := t.TempDir()

	// good plugins use echoScript, bad plugin exits immediately
	createPluginInDir(t, dir, "good-one", echoScript)
	createPluginInDir(t, dir, "good-two", echoScript)
	createPluginInDir(t, dir, "bad-one", `#!/bin/bash
exit 1
`)

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	ctx := context.Background()
	if err := m.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	m.StartPending(ctx)
	defer m.ShutdownAll(ctx)

	// bad-one fails during Start and is removed from handles
	loaded := m.LoadedPlugins()
	if len(loaded) != 2 {
		t.Fatalf("loaded %d plugins, want 2: %v", len(loaded), loaded)
	}

	// Good plugins should be callable
	for _, name := range []string{"good-one", "good-two"} {
		if h := m.Handle(name); h == nil {
			t.Errorf("expected handle for %s", name)
		}
	}

	// Bad plugin should not be loaded
	if h := m.Handle("bad-one"); h != nil {
		t.Error("bad-one should not have a handle")
	}
}

func TestPreparePluginDoesNotStart(t *testing.T) {
	dir := setupTestPlugin(t, "nostart", echoScript)

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	handle, err := m.preparePlugin(context.Background(), "nostart")
	if err != nil {
		t.Fatalf("preparePlugin: %v", err)
	}

	// Handle should exist but process should not have been created
	if handle.process != nil {
		t.Error("expected nil process before Start()")
	}

	// Handle should not be in the loaded list
	if m.Handle("nostart") != nil {
		t.Error("preparePlugin should not store the handle in Manager")
	}
}

func TestSanitizeReason(t *testing.T) {
	tests := []struct {
		name    string
		workdir string
		envDir  string
		reason  string
		want    string
	}{
		{
			name:    "strips workdir prefix",
			workdir: "/home/user/.config/wtmcp",
			reason:  "[keylime] read ca_cert /home/user/.config/wtmcp/credentials/keylime/cacert.crt: no such file",
			want:    "[keylime] read ca_cert credentials/keylime/cacert.crt: no such file",
		},
		{
			name:    "strips multiple occurrences",
			workdir: "/home/user/.config/wtmcp",
			reason:  "stat /home/user/.config/wtmcp/env.d/jira.env: /home/user/.config/wtmcp/env.d/jira.env has mode 0644",
			want:    "stat env.d/jira.env: env.d/jira.env has mode 0644",
		},
		{
			name:    "no workdir is no-op",
			workdir: "",
			reason:  "some error message",
			want:    "some error message",
		},
		{
			name:    "no match is no-op",
			workdir: "/home/user/.config/wtmcp",
			reason:  "auth provider disabled",
			want:    "auth provider disabled",
		},
		{
			name:    "strips custom envDir outside workdir",
			workdir: "/home/user/.config/wtmcp",
			envDir:  "/opt/secrets/env.d",
			reason:  "/opt/secrets/env.d/jira.env has mode 0755, must not be accessible",
			want:    "env.d/jira.env has mode 0755, must not be accessible",
		},
		{
			name:    "envDir under workdir uses workdir stripping only",
			workdir: "/home/user/.config/wtmcp",
			envDir:  "/home/user/.config/wtmcp/env.d",
			reason:  "/home/user/.config/wtmcp/env.d has mode 0755",
			want:    "env.d has mode 0755",
		},
		{
			name:    "envDir stripped when workdir is empty",
			workdir: "",
			envDir:  "/opt/secrets/env.d",
			reason:  "/opt/secrets/env.d/jira.env has mode 0644",
			want:    "env.d/jira.env has mode 0644",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manager{workdir: tt.workdir, envDir: tt.envDir}
			got := m.sanitizeReason(tt.reason)
			if got != tt.want {
				t.Errorf("sanitizeReason() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDisablePlugin(t *testing.T) {
	m := newTestManager(t)
	m.manifests["test-plug"] = &Manifest{
		Name: "test-plug",
		Tools: []ToolDef{
			{Name: "test_plug_get", Description: "Get things", Access: "read"},
		},
	}

	m.disablePlugin("test-plug", "CA cert not found")

	disabled := m.DisabledPlugins()
	dp, ok := disabled["test-plug"]
	if !ok {
		t.Fatal("test-plug should be in disabled map")
	}
	if dp.Reason != "CA cert not found" {
		t.Errorf("reason = %q, want %q", dp.Reason, "CA cert not found")
	}
	if dp.Manifest == nil {
		t.Fatal("disabled plugin should have manifest")
	}
	if len(dp.Manifest.Tools) != 1 {
		t.Errorf("manifest should have 1 tool, got %d", len(dp.Manifest.Tools))
	}
}

func TestReloadConcurrentSafe(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "svc.env"),
		[]byte("TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	createPluginWithManifest(t, dir, "svc-plugin", `
name: svc-plugin
version: "1.0.0"
description: "Service plugin"
execution: persistent
handler: ./handler.sh
credential_group: svc
tools:
  - name: svc_tool
    description: "a tool"
`)

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "",
		dir, envDir, config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	close(m.loadDone)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Reload(context.Background(), "svc-plugin")
		}()
	}

	// Concurrently read DisabledPlugins while reloads are in flight.
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.DisabledPlugins()
		}()
	}

	wg.Wait()
}

func TestCallToolDuringReload(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "svc.env"),
		[]byte("TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	createPluginWithManifest(t, dir, "svc-plugin", `
name: svc-plugin
version: "1.0.0"
description: "Service plugin"
execution: persistent
handler: ./handler.sh
credential_group: svc
tools:
  - name: svc_tool
    description: "a tool"
`)

	cfg := config.DefaultConfig()
	authReg := auth.NewRegistry()
	cacheStore := cache.NewMemoryStore()
	p := proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout)
	m := NewManager(authReg, p, cacheStore, cfg, nil, nil, "",
		dir, envDir, config.EnvLoadOptions{}, "")

	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := m.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	close(m.loadDone)

	ctx := context.Background()
	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				m.CallTool(ctx, "svc_tool")
			}
		}()
	}

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = m.Reload(ctx, "svc-plugin")
			}
		}()
	}

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Manifests()
		}()
	}

	wg.Wait()
}

func TestHandleCacheAccessControl(t *testing.T) {
	cacheStore := cache.NewMemoryStore()
	handler := &serviceHandlerImpl{
		cache: cacheStore,
	}

	tests := []struct {
		name     string
		access   string
		msgType  string
		wantErr  bool
		wantCode string
	}{
		{"read+cache_set=allowed", "read", protocol.TypeCacheSet, false, ""},
		{"read+cache_del=allowed", "read", protocol.TypeCacheDel, false, ""},
		{"read+cache_flush=allowed", "read", protocol.TypeCacheFlush, false, ""},
		{"read+cache_get=allowed", "read", protocol.TypeCacheGet, false, ""},
		{"read+cache_list=allowed", "read", protocol.TypeCacheList, false, ""},
		{"write+cache_set=allowed", "write", protocol.TypeCacheSet, false, ""},
		{"empty+cache_set=allowed", "", protocol.TypeCacheSet, false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.access != "" {
				ctx = proxy.WithToolAccess(ctx, tt.access)
			}
			resp := handler.HandleCache(ctx, "test-plugin", protocol.Message{
				ID:   "test-1",
				Type: tt.msgType,
				Key:  "test-key",
			})
			hasErr := resp.Error != nil
			if hasErr != tt.wantErr {
				t.Errorf("access=%q type=%s: error=%v, wantErr=%v",
					tt.access, tt.msgType, resp.Error, tt.wantErr)
			}
			if tt.wantErr && resp.Error != nil {
				if resp.Error.Code != tt.wantCode {
					t.Errorf("error code = %q, want %q", resp.Error.Code, tt.wantCode)
				}
				if !strings.Contains(resp.Error.Message, "read-only") {
					t.Errorf("expected 'read-only' in error, got %q", resp.Error.Message)
				}
			}
		})
	}
}

func TestHandleFileIOAccessControl(t *testing.T) {
	tmpDir := t.TempDir()
	outputDir := filepath.Join(tmpDir, "output")
	plugTmpDir := filepath.Join(tmpDir, "tmp")
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plugTmpDir, 0o700); err != nil {
		t.Fatal(err)
	}

	handler := &serviceHandlerImpl{}
	handler.registerPluginDirs("test-plugin", outputDir, plugTmpDir)

	testFile := filepath.Join(outputDir, "existing.txt")
	if err := os.WriteFile(testFile, []byte("test data"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		access     string
		localWrite bool
		msgType    string
		path       string
		content    string
		wantErr    bool
		wantCode   string
	}{
		{"read+file_write=blocked", "read", false, protocol.TypeFileWrite, "out.txt", "data", true, "fileio_error"},
		{"read+file_read=allowed", "read", false, protocol.TypeFileRead, "existing.txt", "", false, ""},
		{"write+file_write=allowed", "write", false, protocol.TypeFileWrite, "out2.txt", "data", false, ""},
		{"empty+file_write=allowed", "", false, protocol.TypeFileWrite, "out3.txt", "data", false, ""},
		{"read+localwrite+file_write=allowed", "read", true, protocol.TypeFileWrite, "out4.txt", "data", false, ""},
		{"read+localwrite+file_read=allowed", "read", true, protocol.TypeFileRead, "existing.txt", "", false, ""},
		{"read+nolocalwrite+file_write=blocked", "read", false, protocol.TypeFileWrite, "out5.txt", "data", true, "fileio_error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.access != "" {
				ctx = proxy.WithToolAccess(ctx, tt.access)
			}
			if tt.localWrite {
				ctx = proxy.WithLocalWrite(ctx, true)
			}

			resp := handler.HandleFileIO(ctx, "test-plugin", protocol.Message{
				ID:      "test-1",
				Type:    tt.msgType,
				Path:    tt.path,
				Content: tt.content,
			})
			hasErr := resp.Error != nil
			if hasErr != tt.wantErr {
				t.Errorf("access=%q type=%s: error=%v, wantErr=%v",
					tt.access, tt.msgType, resp.Error, tt.wantErr)
			}
			if tt.wantErr && resp.Error != nil {
				if resp.Error.Code != tt.wantCode {
					t.Errorf("error code = %q, want %q", resp.Error.Code, tt.wantCode)
				}
				if !strings.Contains(resp.Error.Message, "read-only") {
					t.Errorf("expected 'read-only' in error, got %q", resp.Error.Message)
				}
			}
		})
	}
}

func TestDiscoverRecordsManifestErrors(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "broken")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	// env_passthrough is rejected at load time by the manifest lint.
	manifest := `name: broken
version: "1.0.0"
handler: ./handler
env_passthrough: all
tools: []
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config file
		t.Fatal(err)
	}

	m := newTestManager(t)
	if err := m.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	errs := m.ManifestErrors()
	reason, ok := errs["broken"]
	if !ok {
		t.Fatalf("ManifestErrors = %v, want entry for 'broken'", errs)
	}
	if !strings.Contains(reason, "env_passthrough") {
		t.Errorf("reason = %q, want env_passthrough rejection", reason)
	}
	if _, loaded := m.Manifests()["broken"]; loaded {
		t.Error("rejected manifest must not appear in Manifests()")
	}
}

// fdIsCloexec reports whether the fd behind a /proc/self/fd/N path
// carries FD_CLOEXEC.
func fdIsCloexec(t *testing.T, path string) bool {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("fd flags test is Linux only")
	}
	var fd int
	if _, err := fmt.Sscanf(path, "/proc/self/fd/%d", &fd); err != nil {
		t.Fatalf("parse fd path %q: %v", path, err)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatalf("F_GETFD on %q: %v", path, err)
	}
	return flags&unix.FD_CLOEXEC != 0
}

// TestDecryptCredentialSecurefileCloexec asserts that shadow-dir
// securefiles are close-on-exec when the sandbox is active. All
// plugins are prepared before any handler process spawns, so an
// inheritable fd would deliver every group's decrypted credentials
// to every handler's fd table, readable via /proc/self.
func TestDecryptCredentialSecurefileCloexec(t *testing.T) {
	data := []byte("$ANSIBLE_VAULT;1.1;AES256\nbody")
	plaintext := []byte("decrypted-secret")

	t.Run("sandboxed builds use close-on-exec", func(t *testing.T) {
		sb, err := sandbox.NewManager(config.SandboxConfig{}, t.TempDir())
		if err != nil {
			t.Skipf("sandbox unavailable: %v", err)
		}
		if !sb.Enabled() {
			t.Skip("sandbox manager present but disabled (nosandbox build)")
		}
		t.Cleanup(sb.Close)

		m := newTestManager(t)
		m.SetSandbox(sb)
		m.decryptor = &testCredentialDecryptor{plaintext: plaintext}

		path, err := m.decryptCredentialToSecurefile("probe", "creds.json", data)
		if err != nil {
			t.Fatalf("decryptCredentialToSecurefile: %v", err)
		}
		if !fdIsCloexec(t, path) {
			t.Error("shadow securefile must be close-on-exec when the sandbox is active")
		}
	})

	t.Run("nosandbox builds keep the fd inheritable", func(t *testing.T) {
		m := newTestManager(t)
		m.decryptor = &testCredentialDecryptor{plaintext: plaintext}

		path, err := m.decryptCredentialToSecurefile("probe", "creds.json", data)
		if err != nil {
			t.Fatalf("decryptCredentialToSecurefile: %v", err)
		}
		if fdIsCloexec(t, path) {
			t.Error("shadow securefile must stay inheritable in nosandbox builds (shadow dir delivery)")
		}
	})
}

func TestInjectSAMLFinalURL(t *testing.T) {
	base := map[string]any{"existing": "kept", "nested": map[string]any{"a": 1}}
	cfg, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}

	patched := injectSAMLFinalURL(cfg, "https://sp.example.com/so/abc123")
	var out map[string]any
	if err := json.Unmarshal(patched, &out); err != nil {
		t.Fatalf("patched config is not valid JSON: %v", err)
	}
	if out["saml_init_final_url"] != "https://sp.example.com/so/abc123" {
		t.Errorf("saml_init_final_url = %v, want the SAML final URL", out["saml_init_final_url"])
	}
	if out["existing"] != "kept" {
		t.Error("existing config keys must survive the injection")
	}

	// Non-object resolved config: unchanged (and the caller logs a warning).
	patched = injectSAMLFinalURL(json.RawMessage(`["not","an","object"]`), "https://sp.example.com/so/abc123")
	var arr []any
	if err := json.Unmarshal(patched, &arr); err != nil || len(arr) != 3 {
		t.Errorf("non-object config must be returned unchanged, got %s", patched)
	}
}
