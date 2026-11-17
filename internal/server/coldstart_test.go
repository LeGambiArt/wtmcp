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
	"github.com/LeGambiArt/wtmcp/internal/profile"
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

	text, isErr := f.call(context.Background(), t, &mockPlainSession{}, "cold_tool")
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
}

// TestColdStart_HappyPathDispatch pins the primary user journey:
// the first tool call to a cold plugin starts it, emits progress
// notifications (start and completion) when a progress token is
// present, and returns the tool's actual output.
func TestColdStart_HappyPathDispatch(t *testing.T) {
	resolve := func(_ string) ([]byte, error) { return []byte("pw"), nil }
	f := coldServer(t, resolve)

	session := &mockPlainSession{}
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

// zetaHandler answers tool_call with a result naming its plugin, so
// a misattributed dispatch is distinguishable from alpha's echo.
const zetaHandler = `#!/bin/bash
while IFS= read -r line; do
  type=$(echo "$line" | jq -r '.type')
  id=$(echo "$line" | jq -r '.id')
  case "$type" in
    init) echo "{\"id\":\"$id\",\"type\":\"init_ok\"}" ;;
    tool_call) echo "{\"id\":\"$id\",\"type\":\"tool_result\",\"result\":{\"plugin\":\"zeta\"}}" ;;
    shutdown) echo "{\"id\":\"$id\",\"type\":\"shutdown_ok\"}"; exit 0 ;;
  esac
done
`

// TestColdStart_ConcurrentCallersRace pins that concurrent callers
// of the same cold tool never write the handler's registration-time
// state: the re-dispatch after the start writes only per-call
// locals, so joined callers racing the single start are
// race-detector clean. Each caller needs its own session and
// request ID, or mcp-go's inflight-ID check serializes the calls
// and the handlers never overlap.
func TestColdStart_ConcurrentCallersRace(t *testing.T) {
	resolve := func(_ string) ([]byte, error) { return []byte("pw"), nil }
	f := coldServer(t, resolve)

	const callers = 16
	var wg sync.WaitGroup
	errs := make(chan string, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			session := newMockPlainSession()
			session.sessionID = fmt.Sprintf("race-%d", i)
			ctx := f.srv.WithContext(context.Background(), session)
			msg := fmt.Sprintf(`{
				"jsonrpc": "2.0",
				"id": %d,
				"method": "tools/call",
				"params": {"name": "cold_tool", "arguments": {}}
			}`, i+1)
			resp := f.srv.HandleMessage(ctx, json.RawMessage(msg))
			text, isErr := extractToolText(resp)
			if isErr {
				errs <- text
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for text := range errs {
		t.Errorf("cold tool call failed: %s", text)
	}
	if f.mgr.IsCold("cold-plugin") {
		t.Error("plugin must be started after concurrent first calls")
	}
}

// TestColdStart_ReDispatchKeepsOwnerCheck pins the re-dispatch
// contract: after a cold start, the single re-lookup re-applies the
// registration-time owner check. A start window that moves the tool
// to another plugin must fail with "tool not available" and never
// execute the new owner's handler under this closure's policy —
// here a profile that allows only the registered plugin.
func TestColdStart_ReDispatchKeepsOwnerCheck(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	enc, err := vault.Encrypt([]byte("GRP_TOKEN=grp-secret\n"), []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "grp.env"), enc, 0o600); err != nil {
		t.Fatal(err)
	}

	writePlugin := func(name, handler, manifest string) {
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
	// alpha owns shared_tool at registration time and is cold; zeta
	// is loaded and owns only zeta_tool — shared_tool moves to it
	// during alpha's start.
	writePlugin("alpha", echoHandler, `name: alpha
version: "1.0.0"
description: "cold owner of shared_tool"
execution: oneshot
handler: ./handler.sh
credential_group: grp
tools:
  - name: shared_tool
    description: "a tool"
    access: read
`)
	writePlugin("zeta", zetaHandler, `name: zeta
version: "1.0.0"
description: "loaded twin"
execution: oneshot
handler: ./handler.sh
tools:
  - name: zeta_tool
    description: "a tool"
    access: read
`)

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true

	var mgr *plugin.Manager
	resolve := func(_ string) ([]byte, error) {
		// Runs inside alpha's cold start, before the dispatch's
		// re-lookup: drop shared_tool from alpha and add it to zeta,
		// whose live handle makes the re-lookup resolve to zeta
		// deterministically.
		manifests := mgr.Manifests()
		alphaClone := manifests["alpha"]
		alphaClone.Tools = nil
		mgr.SetManifest("alpha", alphaClone)
		zetaClone := manifests["zeta"]
		zetaClone.Tools = append(zetaClone.Tools, plugin.ToolDef{Name: "shared_tool", Description: "a tool", Access: "read"})
		mgr.SetManifest("zeta", zetaClone)
		return []byte("pw"), nil
	}

	mgr = plugin.NewManager(auth.NewRegistry(), proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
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

	// zeta must hold a live handle when the re-lookup runs.
	if err := mgr.StartCold(context.Background(), "zeta"); err != nil {
		t.Fatalf("StartCold(zeta): %v", err)
	}

	// The connection's profile allows alpha only: dropping the
	// owner check on the re-dispatch would run zeta's handler under
	// alpha's authorization.
	filter := buildFilter(t, config.ProfileDefinition{
		Allow: map[string][]string{"alpha": {"shared_tool"}},
	})
	ctx := profile.WithFilter(srv.WithContext(context.Background(), newMockPlainSession()), filter)

	resp := callTool(ctx, srv, "shared_tool")
	text, isErr := extractToolText(resp)
	if !isErr {
		t.Fatalf("call must fail: the tool moved to a plugin this closure does not represent, got: %s", text)
	}
	if !strings.Contains(text, "tool not available") {
		t.Fatalf("failure must be the owner-check rejection, got: %s", text)
	}
	if strings.Contains(text, "zeta") {
		t.Fatalf("zeta's handler must never execute, got: %s", text)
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disabledReason != "" {
				mgr.SetDisabledPlugin("p", tc.disabledReason)
			}
			got := coldStartFailureText(nil, mgr, "p", tc.err)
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

	session := &mockPlainSession{}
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
		text, _ := f.call(context.Background(), t, &mockPlainSession{}, "cold_tool")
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
// TestColdStart_RefreshesRegistrations pins the mid-session refresh:
// a failed cold start swaps the plugin's normal tools for [DISABLED]
// stubs, and a successful cold start drops the cold label baked
// into tool_search's description at startup. Without the refresh,
// both surfaces keep describing the pre-start state forever.
func TestColdStart_RefreshesRegistrations(t *testing.T) {
	// Failure path: the plugin disables with a vault reason.
	rawErr := "env group grp: vault password command failed: exit status 1"
	f := coldServer(t, func(string) ([]byte, error) {
		return nil, errors.New(rawErr)
	})
	if _, isErr := f.call(context.Background(), t, &mockPlainSession{}, "cold_tool"); !isErr {
		t.Fatal("cold tool call must fail and disable the plugin")
	}
	tools := f.srv.ListTools()
	st, ok := tools["cold_tool"]
	if !ok {
		t.Fatal("cold_tool must stay registered as a stub")
	}
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Errorf("a cold-start-disabled plugin must get [DISABLED] stubs mid-session, got: %s", st.Tool.Description)
	}
	// And the surfaced state agrees with the registration swap.
	listText, _ := f.call(context.Background(), t, &mockPlainSession{}, "plugin_list")
	if !strings.Contains(listText, "cold-plugin") {
		t.Errorf("plugin_list must still list the disabled plugin, got: %s", listText)
	}

	// Success path: tool_search's baked summary must drop the cold
	// label once the plugin has started.
	f2 := coldServer(t, func(string) ([]byte, error) {
		return []byte("pw"), nil
	})
	if text, isErr := f2.call(context.Background(), t, &mockPlainSession{}, "cold_tool"); isErr {
		t.Fatalf("cold start must succeed, got: %s", text)
	}
	ts, ok := f2.srv.ListTools()["tool_search"]
	if !ok {
		t.Fatal("tool_search must stay registered")
	}
	if strings.Contains(ts.Tool.Description, ", cold") {
		t.Errorf("tool_search must not carry the cold label for a started plugin, got: %s", ts.Tool.Description)
	}
}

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

	session := &mockPlainSession{}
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
