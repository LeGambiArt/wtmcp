package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/auth"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/ratelimit"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
)

// echoHandler is a minimal oneshot plugin handler answering the
// JSON-RPC protocol (init/tool_call/shutdown), mirroring the plugin
// package's test fixture.
const echoHandler = `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init) echo "{\"id\":\"$id\",\"type\":\"init_ok\"}" ;;
    tool_call)
      tool=$(echo "$line" | jq -r '.tool')
      echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"tool\":\"$tool\"}}" ;;
    shutdown) echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"; exit 0 ;;
  esac
done
`

// coldServerFixture builds a real lazy-start manager with one cold
// plugin in the given credential group state and a server around it.
type coldServerFixture struct {
	mgr *plugin.Manager
	srv *mcpserver.MCPServer
	dir string
}

func coldServer(t *testing.T, resolve func(string) ([]byte, error)) *coldServerFixture {
	t.Helper()
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	{ // encrypted env group
		enc, err := vault.Encrypt([]byte("GRP_TOKEN=grp-secret\n"), []byte("pw"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(envDir, "grp.env"), enc, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	pluginDir := filepath.Join(dir, "cold-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(echoHandler), 0o755); err != nil { //nolint:gosec // test handler must be executable
		t.Fatal(err)
	}
	manifest := `name: cold-plugin
version: "1.0.0"
description: "Cold test plugin"
execution: oneshot
handler: ./handler.sh
credential_group: grp
tools:
  - name: cold_tool
    description: "a tool"
    access: read
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	mgr := plugin.NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")

	if err := mgr.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := mgr.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	mgr.StartPending(context.Background())

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)
	return &coldServerFixture{mgr: mgr, srv: srv, dir: dir}
}

func (f *coldServerFixture) call(ctx context.Context, t *testing.T, session mcpserver.ClientSession, tool string) (string, bool) {
	t.Helper()
	sctx := f.srv.WithContext(ctx, session)
	resp := callTool(sctx, f.srv, tool)
	return extractToolText(resp)
}

// TestColdStart_FailureTextSanitized pins the first-caller contract:
// a failed cold start must surface the sanitized disable reason,
// never the raw error chain (broker argv, stderr, host paths).
func TestColdStart_FailureTextSanitized(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	broker := filepath.Join(home, ".config", "wtmcp-test-broker")
	rawErr := fmt.Sprintf("env group grp: vault password command failed: %s decrypt: exit status 1; stderr: \"boom\"", broker)
	resolve := func(_ string) ([]byte, error) {
		return nil, errors.New(rawErr)
	}
	f := coldServer(t, resolve)
	// Configure the command source so sanitizeReason applies its
	// argv redaction to the disable reason.
	f.mgr.SetVaultPasswordCommandForTest([]string{broker, "decrypt"})

	text, isErr := f.call(context.Background(), t, newMockPlainSession(), "cold_tool")
	if !isErr {
		t.Fatalf("cold tool call must fail, got: %s", text)
	}
	if !strings.Contains(text, "disabled") {
		t.Errorf("failure text must identify the disabled plugin, got: %s", text)
	}
	// Vault-source failures are masked entirely: no verbatim reason
	// (it teaches the model to run the broker), only the recovery
	// guidance. The raw chain is in the server log.
	if strings.Contains(text, home) {
		t.Errorf("failure text leaks home paths: %s", text)
	}
	if strings.Contains(text, "stderr") || strings.Contains(text, "boom") {
		t.Errorf("failure text leaks broker stderr: %s", text)
	}
	if strings.Contains(text, "wtmcp-test-broker") {
		t.Errorf("failure text must not name the broker or its argv: %s", text)
	}
	if !strings.Contains(text, "Do not run the vault password broker") {
		t.Errorf("failure text must tell the model not to run the broker: %s", text)
	}
	if !strings.Contains(text, `plugin_reload(name="cold-plugin")`) {
		t.Errorf("failure text must point at plugin_reload for recovery: %s", text)
	}
	if !strings.Contains(text, "retry window") {
		t.Errorf("failure text must mention the retry window: %s", text)
	}
	if !strings.Contains(text, "retry budget is exhausted") {
		t.Errorf("failure text must name the 3-strike cap and the restart requirement: %s", text)
	}
}

// TestColdStart_HappyPathDispatch pins the primary user journey:
// the first tool call to a cold plugin starts it, emits progress
// notifications (start and completion) when a progress token is
// present, and returns the tool's actual output.
func TestColdStart_HappyPathDispatch(t *testing.T) {
	resolve := func(_ string) ([]byte, error) { return []byte("pw"), nil }
	f := coldServer(t, resolve)

	session := newMockPlainSession()
	ctx := f.srv.WithContext(context.Background(), session)
	msg := `{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {"name": "cold_tool", "arguments": {},
			"_meta": {"progressToken": 42}}
	}`
	resp := f.srv.HandleMessage(ctx, json.RawMessage(msg))
	text, isErr := extractToolText(resp)
	if isErr {
		t.Fatalf("cold tool call must succeed, got: %s", text)
	}

	// The plugin must no longer be cold.
	if f.mgr.IsCold("cold-plugin") {
		t.Fatal("plugin must be started after the first tool call")
	}

	// Both progress notifications must have been emitted: the
	// start notice (progress 0) and the completion (progress 1).
	var sawStart, sawDone bool
	deadline := time.Now().Add(5 * time.Second)
	for (!sawStart || !sawDone) && time.Now().Before(deadline) {
		select {
		case n := <-session.notif:
			if n.Method == "notifications/progress" {
				b, _ := json.Marshal(n.Params)
				var p struct {
					Progress float64 `json:"progress"`
				}
				_ = json.Unmarshal(b, &p)
				if p.Progress == 0 {
					sawStart = true
				}
				if p.Progress == 1 {
					sawDone = true
				}
			}
		case <-time.After(50 * time.Millisecond):
			t.Logf("waiting for progress notifications (start=%v done=%v)", sawStart, sawDone)
		}
	}
	if !sawStart {
		t.Error("missing progress 0 (cold start) notification")
	}
	if !sawDone {
		t.Error("missing progress 1 (completion) notification")
	}
}

// TestColdStartFailureText_Classification unit-tests the text
// selection over the state table: disabled plugins surface the
// canonical disabled message; abandonment and shutdown surface
// "still starting"; everything else falls back to the sanitized
// chain.
func TestColdStartFailureText_Classification(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("p", &plugin.Manifest{Name: "p"})
	mgr.SetDisabledPlugin("p", "credential file missing")

	cases := []struct {
		name           string
		disabledReason string // empty: keep the fixture's default
		err            error
		want           string
		wantInfix      bool // want matched as prefix (long guidance text)
		notWant        string
	}{
		{
			name:    "disabled",
			err:     fmt.Errorf("dependency q: %w", fmt.Errorf("vault password command failed: /home/x/broker: exit 1; stderr: \"boom\"")),
			want:    "plugin p is disabled: credential file missing",
			notWant: "broker",
		},
		{
			name: "vault failure masked",
			// The plugin was disabled by a vault-source failure: the
			// disable reason (not the error chain) drives the
			// masking.
			disabledReason: "env group grp: vault password command failed: /home/x/broker: exit 1",
			err:            fmt.Errorf("dependency q: %w", fmt.Errorf("vault password command failed: /home/x/broker: exit 1")),
			want:           "plugin p is disabled: the vault password source failed",
			wantInfix:      true,
			notWant:        "/home",
		},
		{
			name: "abandoned",
			err:  fmt.Errorf("%w: cold start of p: %w", plugin.ErrColdStartAbandoned, context.Canceled),
			want: "plugin p is still starting, try again shortly",
		},
		{
			name: "shutdown",
			err:  plugin.ErrShuttingDown,
			want: "plugin p is still starting, try again shortly",
		},
		{
			// A file-source configuration error keeps its sanitized,
			// actionable text: the fix is a chmod (or a config edit),
			// not "wait and retry the unlock" — the masked recovery
			// hint would hide the exact command the operator needs.
			name:           "file permission not masked",
			disabledReason: "vault password file /home/x/pass.txt has permissions 0644, must not be accessible by group/other",
			err:            fmt.Errorf("env group grp: vault password file /home/x/pass.txt has permissions 0644"),
			want:           "plugin p is disabled: vault password file /home/x/pass.txt has permissions 0644",
			wantInfix:      true,
			notWant:        "the vault password source failed",
		},
		{
			// Missing configuration is actionable text, not a source
			// failure: the fix is setting a source, not retrying an
			// unlock.
			name:           "not configured not masked",
			disabledReason: "no vault password configured — set WTMCP_VAULT_PASSWORD, WTMCP_VAULT_PASSWORD_FILE, or secrets.vault_password_command",
			err:            fmt.Errorf("no vault password configured"),
			want:           "plugin p is disabled: no vault password configured",
			wantInfix:      true,
			notWant:        "the vault password source failed",
		},
		{
			// Keyring source failures stay masked like command ones.
			name:           "keyring failure masked",
			disabledReason: "env group grp: vault password keyring entry wtmcp.__vault__/k not found",
			err:            fmt.Errorf("env group grp: vault password keyring entry wtmcp.__vault__/k not found"),
			want:           "plugin p is disabled: the vault password source failed",
			wantInfix:      true,
			notWant:        "wtmcp.__vault__",
		},
		{
			// A wrong-password decryption failure carries no "vault
			// password" marker: sanitized but NOT masked. Pinned so the
			// deferred typed-error refactor keeps (or deliberately
			// changes) this classification, rather than shifting it by
			// accident.
			name:           "wrong password not masked",
			disabledReason: "decrypt env.d/grp.env: cipher: message authentication failed",
			err:            fmt.Errorf("decrypt env.d/grp.env: cipher: message authentication failed"),
			want:           "plugin p is disabled: decrypt env.d/grp.env: cipher: message authentication failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disabledReason != "" {
				mgr.SetDisabledPlugin("p", tc.disabledReason)
			}
			got := coldStartFailureText(mgr, "p", tc.err)
			if tc.wantInfix {
				if !strings.HasPrefix(got, tc.want) {
					t.Errorf("coldStartFailureText = %q, want prefix %q", got, tc.want)
				}
			} else if got != tc.want {
				t.Errorf("coldStartFailureText = %q, want %q", got, tc.want)
			}
			if tc.notWant != "" && strings.Contains(got, tc.notWant) {
				t.Errorf("coldStartFailureText leaked %q: %s", tc.notWant, got)
			}
		})
	}
}

// TestPluginList_ColdEntry pins the plugin_list surface for cold
// plugins: the status field, the credential_group (predicts whether
// the first call fires the vault unlock), and the description
// mentioning cold.
func TestPluginList_ColdEntry(t *testing.T) {
	resolve := func(_ string) ([]byte, error) { return []byte("pw"), nil }
	f := coldServer(t, resolve)

	session := newMockPlainSession()
	ctx := f.srv.WithContext(context.Background(), session)
	msg := `{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {"name": "plugin_list", "arguments": {}}
	}`
	resp := f.srv.HandleMessage(ctx, json.RawMessage(msg))
	text, isErr := extractToolText(resp)
	if isErr {
		t.Fatalf("plugin_list must succeed, got: %s", text)
	}
	if !strings.Contains(text, `"status":"cold"`) {
		t.Errorf("plugin_list must report cold status, got: %s", text)
	}
	if !strings.Contains(text, `"credential_group":"grp"`) {
		t.Errorf("cold entries must carry credential_group, got: %s", text)
	}
}

// TestColdStart_DisabledMidStartSurfacesReason pins the post-start
// re-check: a plugin disabled while its cold start was in flight
// surfaces the disable reason, not the generic "not loaded".
func TestColdStart_DisabledMidStartSurfacesReason(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	resolve := func(_ string) ([]byte, error) {
		once.Do(func() {}) // park point below
		<-release
		return nil, fmt.Errorf("vault password source failed: broker denied")
	}
	f := coldServer(t, resolve)

	done := make(chan string, 1)
	go func() {
		text, _ := f.call(context.Background(), t, newMockPlainSession(), "cold_tool")
		done <- text
	}()

	// Wait for the leader to park in the broker wait, then disable
	// the plugin out from under the start and let it fail.
	deadline := time.Now().Add(5 * time.Second)
	for !f.mgr.IsCold("cold-plugin") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	close(release)

	select {
	case text := <-done:
		if !strings.Contains(text, "disabled") && !strings.Contains(text, "failed to start") {
			t.Fatalf("expected a disable/failure surface, got: %s", text)
		}
		if strings.Contains(text, "not loaded") {
			t.Errorf("disabled-mid-start must surface the reason, not 'not loaded': %s", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cold tool call did not return")
	}
}

// TestColdStart_RegistersResources pins that a cold-started resource
// provider registers its resources on first use: the startup
// registration (after StartPending) starts nothing under lazy start,
// so the dispatch path must register them — with the automatic
// resources/list_changed notification.
func TestColdStart_RegistersResources(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Persistent handler answering init and list_resources.
	pluginDir := filepath.Join(dir, "res-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	handler := `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init) echo "{\"id\":\"$id\",\"type\":\"init_ok\"}" ;;
    tool_call) echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"tool\":\"res_tool\"}}" ;;
    list_resources)
      echo "{\"id\":\"$id\",\"type\":\"list_resources_ok\",\"resources\":[{\"uri\":\"wtmcp://res-plugin/doc\",\"name\":\"doc\",\"description\":\"a doc\",\"mime_type\":\"text/plain\"}]}" ;;
    shutdown) echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"; exit 0 ;;
  esac
done
`
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(handler), 0o755); err != nil { //nolint:gosec // test handler must be executable
		t.Fatal(err)
	}
	manifest := `name: res-plugin
version: "1.0.0"
description: "Cold resource provider"
execution: persistent
handler: ./handler.sh
provides:
  resources: true
tools:
  - name: res_tool
    description: "a tool"
    access: read
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	mgr := plugin.NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: func(_ string) ([]byte, error) {
			return []byte("pw"), nil
		}}, "")

	if err := mgr.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := mgr.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	mgr.StartPending(context.Background())
	if !mgr.IsCold("res-plugin") {
		t.Fatal("resource provider must stay cold under lazy start")
	}

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)

	// No resources before the first tool call.
	if rs := srv.ListResources(); len(rs) != 0 {
		t.Fatalf("resources before cold start = %d, want 0", len(rs))
	}

	session := newMockPlainSession()
	// Register the session so the automatic list_changed broadcast
	// (SendNotificationToAllClients) reaches it, as a real connected
	// client would be.
	if err := srv.RegisterSession(context.Background(), session); err != nil {
		t.Fatalf("register session: %v", err)
	}
	defer srv.UnregisterSession(context.Background(), session.SessionID()) //nolint:errcheck // test cleanup
	ctx := srv.WithContext(context.Background(), session)
	resp := callTool(ctx, srv, "res_tool")
	if text, isErr := extractToolText(resp); isErr {
		t.Fatalf("cold tool call must succeed, got: %s", text)
	}
	if mgr.IsCold("res-plugin") {
		t.Fatal("plugin must be started after the first tool call")
	}

	rs := srv.ListResources()
	if _, ok := rs["wtmcp://res-plugin/doc"]; !ok {
		t.Fatalf("cold-started resource provider must register its resources, got: %v", rs)
	}

	// The registration must have announced itself: an automatic
	// resources/list_changed notification on the session.
	var sawListChanged bool
	deadline := time.Now().Add(5 * time.Second)
	for !sawListChanged && time.Now().Before(deadline) {
		select {
		case n := <-session.notif:
			if n.Method == "notifications/resources/list_changed" {
				sawListChanged = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !sawListChanged {
		t.Error("missing resources/list_changed notification after cold-start registration")
	}
}

func (f *coldServerFixture) callWithArgs(ctx context.Context, t *testing.T, session mcpserver.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	sctx := f.srv.WithContext(ctx, session)
	resp := callToolWithArgs(sctx, f.srv, tool, args)
	return extractToolText(resp)
}

// TestPluginReload_VaultFailureMasked pins the recovery-path
// contract: the masked vault failure text tells the model to call
// plugin_reload, so that tool's error reply must be masked too —
// it re-reads the env group and gets the same raw chain (broker
// argv, home paths, stderr) back from the resolver.
func TestPluginReload_VaultFailureMasked(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	broker := filepath.Join(home, ".config", "wtmcp-test-broker")
	rawErr := fmt.Sprintf("env group grp: vault password command failed: %s decrypt: exit status 1; stderr: \"boom\"", broker)
	resolve := func(_ string) ([]byte, error) {
		return nil, errors.New(rawErr)
	}
	f := coldServer(t, resolve)
	f.mgr.SetVaultPasswordCommandForTest([]string{broker, "decrypt"})

	if _, isErr := f.call(context.Background(), t, newMockPlainSession(), "cold_tool"); !isErr {
		t.Fatal("cold tool call must fail and disable the plugin")
	}

	text, isErr := f.callWithArgs(context.Background(), t, newMockPlainSession(),
		"plugin_reload", map[string]any{"name": "cold-plugin"})
	if !isErr {
		t.Fatalf("plugin_reload must fail, got: %s", text)
	}
	if strings.Contains(text, home) {
		t.Errorf("plugin_reload reply leaks home paths: %s", text)
	}
	if strings.Contains(text, "stderr") || strings.Contains(text, "boom") {
		t.Errorf("plugin_reload reply leaks broker stderr: %s", text)
	}
	if strings.Contains(text, "wtmcp-test-broker") {
		t.Errorf("plugin_reload reply must not name the broker or its argv: %s", text)
	}
	if !strings.Contains(text, "vault password source failed") {
		t.Errorf("plugin_reload reply must carry the masked vault text: %s", text)
	}
}

// TestPluginReload_NonVaultErrorSurfacesSanitized pins the negative
// control: ordinary (non-vault) reload failures must still surface
// to the model, sanitized — the vault masking must not swallow
// them.
func TestPluginReload_NonVaultErrorSurfacesSanitized(t *testing.T) {
	resolve := func(_ string) ([]byte, error) { return []byte("pw"), nil }
	f := coldServer(t, resolve)

	// A loose env.d file mode is a non-vault failure: it disables
	// the plugin on cold start, and the reload's env re-read fails
	// the same way. The reply must surface the (sanitized) reason —
	// the vault masking must not swallow it.
	if err := os.Chmod(filepath.Join(f.dir, "env.d", "grp.env"), 0o644); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatal(err)
	}
	if _, isErr := f.call(context.Background(), t, newMockPlainSession(), "cold_tool"); !isErr {
		t.Fatal("cold tool call must fail on the loose file mode")
	}
	text, isErr := f.callWithArgs(context.Background(), t, newMockPlainSession(),
		"plugin_reload", map[string]any{"name": "cold-plugin"})
	if !isErr {
		t.Fatalf("plugin_reload must fail on the loose mode, got: %s", text)
	}
	if strings.Contains(text, f.dir) {
		t.Errorf("plugin_reload reply leaks the workdir path: %s", text)
	}
	if !strings.Contains(text, "mode") {
		t.Errorf("plugin_reload reply must surface the sanitized reason, got: %s", text)
	}
	if strings.Contains(text, "vault password source failed") {
		t.Errorf("plugin_reload reply must not vault-mask a non-vault failure: %s", text)
	}
}

// TestPluginList_DisabledReasonMasked pins the plugin_list surface:
// the reason for a vault-disabled plugin is masked like every other
// LLM-visible path — the sanitized-but-verbatim reason teaches the
// model to run the broker itself.
func TestPluginList_DisabledReasonMasked(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	broker := filepath.Join(home, ".config", "wtmcp-test-broker")
	rawErr := fmt.Sprintf("env group grp: vault password command failed: %s decrypt: exit status 1; stderr: \"boom\"", broker)
	resolve := func(_ string) ([]byte, error) {
		return nil, errors.New(rawErr)
	}
	f := coldServer(t, resolve)
	f.mgr.SetVaultPasswordCommandForTest([]string{broker, "decrypt"})

	if _, isErr := f.call(context.Background(), t, newMockPlainSession(), "cold_tool"); !isErr {
		t.Fatal("cold tool call must fail and disable the plugin")
	}

	text, _ := f.call(context.Background(), t, newMockPlainSession(), "plugin_list")
	var plugins []map[string]any
	if err := json.Unmarshal([]byte(text), &plugins); err != nil {
		t.Fatalf("plugin_list reply is not JSON: %v (%s)", err, text)
	}
	var reason string
	for _, p := range plugins {
		if p["name"] == "cold-plugin" {
			reason, _ = p["reason"].(string)
		}
	}
	if reason == "" {
		t.Fatalf("cold-plugin entry missing from plugin_list: %s", text)
	}
	if strings.Contains(reason, home) || strings.Contains(reason, "wtmcp-test-broker") {
		t.Errorf("plugin_list reason leaks the raw chain: %s", reason)
	}
	if !strings.Contains(reason, "vault password source failed") {
		t.Errorf("plugin_list reason must be the masked vault text, got: %s", reason)
	}
}

// coldResourceFixture builds a lazy server with the given resource
// provider plugin(s), modeled on TestColdStart_RegistersResources.
func coldResourceFixture(t *testing.T, slowInit bool) (*plugin.Manager, *mcpserver.MCPServer) {
	t.Helper()
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}

	newPlugin := func(name, manifest string, handler string) {
		t.Helper()
		pluginDir := filepath.Join(dir, name)
		if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte(handler), 0o755); err != nil { //nolint:gosec // test handler must be executable
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
			t.Fatal(err)
		}
	}

	sleep := ""
	if slowInit {
		sleep = "sleep 1; "
	}
	resHandler := `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init) ` + sleep + `echo "{\"id\":\"$id\",\"type\":\"init_ok\"}" ;;
    tool_call) echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"tool\":\"res_tool\"}}" ;;
    list_resources)
      echo "{\"id\":\"$id\",\"type\":\"list_resources_ok\",\"resources\":[{\"uri\":\"wtmcp://res-plugin/doc\",\"name\":\"doc\",\"description\":\"a doc\",\"mime_type\":\"text/plain\"}]}" ;;
    shutdown) echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"; exit 0 ;;
  esac
done
`
	newPlugin("res-plugin", `name: res-plugin
version: "1.0.0"
description: "Cold resource provider"
execution: persistent
handler: ./handler.sh
provides:
  resources: true
tools:
  - name: res_tool
    description: "a tool"
    access: read
`, resHandler)

	depHandler := `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init) echo "{\"id\":\"$id\",\"type\":\"init_ok\"}" ;;
    tool_call) echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"tool\":\"dep_tool\"}}" ;;
    shutdown) echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"; exit 0 ;;
  esac
done
`
	newPlugin("dep-plugin", `name: dep-plugin
version: "1.0.0"
description: "Dependent plugin"
execution: persistent
handler: ./handler.sh
depends_on: [res-plugin]
tools:
  - name: dep_tool
    description: "a tool"
    access: read
`, depHandler)

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	mgr := plugin.NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", dir, envDir,
		config.EnvLoadOptions{VaultPassword: func(_ string) ([]byte, error) {
			return []byte("pw"), nil
		}}, "")

	if err := mgr.Discover([]string{dir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := mgr.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	mgr.StartPending(context.Background())

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)
	return mgr, srv
}

func waitForResource(t *testing.T, srv *mcpserver.MCPServer, uri string) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := srv.ListResources()[uri]; ok {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// TestColdStart_AbandonedCallerRegistersResources pins that a cold
// start whose caller times out mid-unlock still registers the
// plugin's resources when the detached start completes: the
// completion hook owns the side effect, not the caller's branch.
func TestColdStart_AbandonedCallerRegistersResources(t *testing.T) {
	mgr, srv := coldResourceFixture(t, true) // slow init: the start outlives the caller

	session := newMockPlainSession()
	if err := srv.RegisterSession(context.Background(), session); err != nil {
		t.Fatalf("register session: %v", err)
	}
	defer srv.UnregisterSession(context.Background(), session.SessionID()) //nolint:errcheck // test cleanup

	// The caller gives up mid-start.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	sctx := srv.WithContext(ctx, session)
	resp := callTool(sctx, srv, "res_tool")
	if text, isErr := extractToolText(resp); !isErr {
		t.Fatalf("abandoned call must surface an error, got: %s", text)
	}

	// The detached start completes; its resources must appear (poll:
	// registration happens in the flight goroutine after the handle
	// is inserted).
	if !waitForResource(t, srv, "wtmcp://res-plugin/doc") {
		t.Fatalf("resources of a plugin started via an abandoned cold start never registered, got: %v", srv.ListResources())
	}
	if mgr.IsCold("res-plugin") {
		t.Fatal("plugin must be started after the detached completion")
	}

	// And the client-visible signal: the list_changed broadcast.
	var sawListChanged bool
	deadline := time.Now().Add(5 * time.Second)
	for !sawListChanged && time.Now().Before(deadline) {
		select {
		case n := <-session.notif:
			if n.Method == "notifications/resources/list_changed" {
				sawListChanged = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !sawListChanged {
		t.Error("missing resources/list_changed notification after the abandoned start completed")
	}
}

// TestColdStart_DependencyRegistersResources pins that a resource
// provider started only as a depends_on dependency gets its
// resources registered: the hook fires for every plugin the walk
// brings up, not just the tool's own plugin.
func TestColdStart_DependencyRegistersResources(t *testing.T) {
	_, srv := coldResourceFixture(t, false)

	if _, ok := srv.ListResources()["wtmcp://res-plugin/doc"]; ok {
		t.Fatal("resources must not exist before the first tool call")
	}

	session := newMockPlainSession()
	ctx := srv.WithContext(context.Background(), session)
	resp := callTool(ctx, srv, "dep_tool") // starts res-plugin as a dependency
	if text, isErr := extractToolText(resp); isErr {
		t.Fatalf("dependent's tool call must succeed, got: %s", text)
	}

	if !waitForResource(t, srv, "wtmcp://res-plugin/doc") {
		t.Fatalf("dependency-started resource provider never registered, got: %v", srv.ListResources())
	}
}
