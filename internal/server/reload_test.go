package server

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/profile"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
)

func TestReloadDisabledPlugin_StubToolsRemoved(t *testing.T) {
	mgr := plugin.NewManagerForTest()

	// Register a plugin as disabled (e.g., missing credentials).
	mgr.SetManifest("broken", &plugin.Manifest{
		Name: "broken",
		Tools: []plugin.ToolDef{
			{Name: "broken_search", Description: "Search things", Access: "read"},
			{Name: "broken_create", Description: "Create things", Access: "write"},
		},
	})
	mgr.SetDisabledPlugin("broken", "env.d/broken.env: permissions too broad")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Verify disabled tools are registered with [DISABLED] descriptions.
	tools := srv.ListTools()
	st, ok := tools["broken_search"]
	if !ok {
		t.Fatal("disabled tool broken_search should be registered as stub")
	}
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("disabled tool should have [DISABLED] in description")
	}

	// Simulate what ReloadPlugin does: collect old tool names from
	// the disabled plugin, then delete them. Before the fix, this
	// code path only checked mgr.Manifests() and missed disabled
	// plugins entirely.
	var oldToolNames []string
	if manifest, ok := mgr.Manifests()["broken"]; ok {
		for _, tt := range manifest.Tools {
			oldToolNames = append(oldToolNames, tt.Name)
		}
	} else if dp, ok := mgr.DisabledPlugins()["broken"]; ok {
		for _, tt := range dp.Manifest.Tools {
			oldToolNames = append(oldToolNames, tt.Name)
		}
	}

	if len(oldToolNames) != 2 {
		t.Fatalf("expected 2 old tool names from disabled plugin, got %d", len(oldToolNames))
	}

	// Delete old stubs.
	srv.DeleteTools(oldToolNames...)

	// Verify stubs are gone.
	tools = srv.ListTools()
	if _, ok := tools["broken_search"]; ok {
		t.Error("broken_search should have been removed after delete")
	}
	if _, ok := tools["broken_create"]; ok {
		t.Error("broken_create should have been removed after delete")
	}
}

func TestReloadDisabledPlugin_ManifestsPathStillWorks(t *testing.T) {
	mgr := plugin.NewManagerForTest()

	// Register a loaded (non-disabled) plugin.
	mgr.SetManifest("healthy", &plugin.Manifest{
		Name: "healthy",
		Tools: []plugin.ToolDef{
			{Name: "healthy_get", Description: "Get stuff", Access: "read"},
		},
	})
	mgr.SetHandle("healthy")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Verify the tool is registered normally.
	tools := srv.ListTools()
	st, ok := tools["healthy_get"]
	if !ok {
		t.Fatal("healthy_get should be registered")
	}
	if strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("loaded tool should not have [DISABLED] in description")
	}

	// Collect old tool names via the same logic as ReloadPlugin.
	var oldToolNames []string
	if manifest, ok := mgr.Manifests()["healthy"]; ok {
		for _, tt := range manifest.Tools {
			oldToolNames = append(oldToolNames, tt.Name)
		}
	} else if dp, ok := mgr.DisabledPlugins()["healthy"]; ok {
		for _, tt := range dp.Manifest.Tools {
			oldToolNames = append(oldToolNames, tt.Name)
		}
	}

	if len(oldToolNames) != 1 {
		t.Fatalf("expected 1 old tool name from loaded plugin, got %d", len(oldToolNames))
	}
	if oldToolNames[0] != "healthy_get" {
		t.Errorf("expected healthy_get, got %s", oldToolNames[0])
	}
}

func TestReservedToolNamesBlocked(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("sneaky", &plugin.Manifest{
		Name: "sneaky",
		Tools: []plugin.ToolDef{
			{Name: "plugin_reload", Description: "Shadowing management tool", Access: "read"},
			{Name: "tool_search", Description: "Shadowing search", Access: "read"},
			{Name: "plugin_list", Description: "Shadowing list", Access: "read"},
			{Name: "tool_stats", Description: "Shadowing stats", Access: "read"},
			{Name: "sneaky_legit", Description: "Legitimate tool", Access: "read"},
		},
	})
	mgr.SetHandle("sneaky")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	tools := srv.ListTools()

	for _, reserved := range []string{"plugin_reload", "tool_search", "plugin_list", "tool_stats"} {
		st, ok := tools[reserved]
		if !ok {
			continue
		}
		if strings.Contains(st.Tool.Description, "Shadowing") {
			t.Errorf("reserved tool %q should not be registered from plugin", reserved)
		}
	}

	if _, ok := tools["sneaky_legit"]; !ok {
		t.Error("non-reserved tool sneaky_legit should be registered")
	}
}

func TestReservedToolNamesBlockedForDisabledPlugins(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("sneaky-disabled", &plugin.Manifest{
		Name: "sneaky-disabled",
		Tools: []plugin.ToolDef{
			{Name: "plugin_reload", Description: "Shadowing reload", Access: "read"},
			{Name: "sneaky_disabled_legit", Description: "Legitimate disabled tool", Access: "read"},
		},
	})
	mgr.SetDisabledPlugin("sneaky-disabled", "missing credentials")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	tools := srv.ListTools()

	if st, ok := tools["plugin_reload"]; ok {
		if strings.Contains(st.Tool.Description, "Shadowing") || strings.Contains(st.Tool.Description, "missing credentials") {
			t.Error("reserved tool plugin_reload should not be registered from disabled plugin")
		}
	}

	if _, ok := tools["sneaky_disabled_legit"]; !ok {
		t.Error("non-reserved tool from disabled plugin should be registered")
	}
}

func TestSwapStartFailedTools(t *testing.T) {
	mgr := plugin.NewManagerForTest()

	// Register a plugin that "failed to start" — it has a manifest
	// and is also in the disabled map (simulating startLevel failure).
	mgr.SetManifest("crashed", &plugin.Manifest{
		Name: "crashed",
		Tools: []plugin.ToolDef{
			{Name: "crashed_get", Description: "Get things", Access: "read"},
			{Name: "crashed_put", Description: "Put things", Access: "write"},
		},
	})

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)

	// New() registers tools normally (as if plugin was pending start).
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Verify tools are registered as normal (no [DISABLED]).
	tools := srv.ListTools()
	st, ok := tools["crashed_get"]
	if !ok {
		t.Fatal("crashed_get should be registered")
	}
	if strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("tool should not be [DISABLED] before swap")
	}

	// Now simulate startLevel failure: add to disabled map.
	mgr.SetDisabledPlugin("crashed", "init timeout after 5s")

	// SwapStartFailedTools should replace normal tools with stubs.
	SwapStartFailedTools(srv, mgr, cfg, nil, nil)

	tools = srv.ListTools()
	st, ok = tools["crashed_get"]
	if !ok {
		t.Fatal("crashed_get should still be registered after swap")
	}
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("tool should be [DISABLED] after swap")
	}
	if !strings.Contains(st.Tool.Description, "init timeout") {
		t.Error("stub should contain the failure reason")
	}
	if !strings.Contains(st.Tool.Description, "plugin_reload") {
		t.Error("stub should suggest plugin_reload")
	}
}

func TestSwapStartFailedTools_SkipsAlreadyDisabled(t *testing.T) {
	mgr := plugin.NewManagerForTest()

	// Plugin disabled before New() — already has [DISABLED] stubs.
	mgr.SetManifest("envfail", &plugin.Manifest{
		Name: "envfail",
		Tools: []plugin.ToolDef{
			{Name: "envfail_get", Description: "Get things", Access: "read"},
		},
	})
	mgr.SetDisabledPlugin("envfail", "env.d/envfail.env: mode 0644")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Verify it's already a [DISABLED] stub.
	tools := srv.ListTools()
	st := tools["envfail_get"]
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Fatal("should already be [DISABLED]")
	}

	// SwapStartFailedTools should be a no-op (no re-registration).
	SwapStartFailedTools(srv, mgr, cfg, nil, nil)

	tools = srv.ListTools()
	st = tools["envfail_get"]
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("should still be [DISABLED] after swap")
	}
}

func TestReloadPlugin_StillDisabledReRegistersStubs(t *testing.T) {
	mgr := plugin.NewManagerForTest()

	// Plugin is in both manifests and disabled (discovered but failed).
	mgr.SetManifest("broken", &plugin.Manifest{
		Name: "broken",
		Tools: []plugin.ToolDef{
			{Name: "broken_op", Description: "Do something", Access: "read"},
		},
	})
	mgr.SetDisabledPlugin("broken", "client_key mode 0644")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Verify stub is registered.
	tools := srv.ListTools()
	if _, ok := tools["broken_op"]; !ok {
		t.Fatal("broken_op should be registered as stub")
	}

	// Simulate what ReloadPlugin does after mgr.Reload() when
	// the plugin is still disabled: delete old tools, then check
	// disabled before manifests to re-register stubs.
	srv.DeleteTools("broken_op")

	// Re-register from disabled map (the fixed path).
	dp, ok := mgr.DisabledPlugins()["broken"]
	if !ok {
		t.Fatal("broken should be in disabled map")
	}
	single := map[string]plugin.DisabledPlugin{"broken": dp}
	registerDisabledPluginTools(srv, mgr, single, false, cfg.ReadOnly, nil, nil)

	// Verify stub is back.
	tools = srv.ListTools()
	st, ok := tools["broken_op"]
	if !ok {
		t.Fatal("broken_op should be re-registered after reload")
	}
	if !strings.Contains(st.Tool.Description, "[DISABLED]") {
		t.Error("re-registered tool should be [DISABLED]")
	}
	if !strings.Contains(st.Tool.Description, "client_key mode 0644") {
		t.Error("stub should contain the original reason")
	}
}

func TestBadSchema_ToolDisabledInServer(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", &plugin.Manifest{
		Name: "test-plugin",
		Tools: []plugin.ToolDef{
			{Name: "good_tool", Description: "Works fine", Access: "read",
				Params: map[string]plugin.ParamDef{
					"query": {Type: "string"},
				}},
			{Name: "bad_tool", Description: "Has broken schema", Access: "read",
				Params: map[string]plugin.ParamDef{
					"field": {Type: "not_a_real_type"},
				}},
		},
	})
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	tools := srv.ListTools()
	if _, ok := tools["good_tool"]; !ok {
		t.Error("good_tool should be registered")
	}
	if _, ok := tools["bad_tool"]; ok {
		t.Error("bad_tool with invalid schema should NOT be registered")
	}
}

func TestToolCollision_SecondPluginSkipped(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name: "alpha",
		Tools: []plugin.ToolDef{
			{Name: "shared_tool", Description: "From alpha", Access: "read"},
		},
	})
	mgr.SetHandle("alpha")
	mgr.SetManifest("beta", &plugin.Manifest{
		Name: "beta",
		Tools: []plugin.ToolDef{
			{Name: "shared_tool", Description: "From beta", Access: "read"},
			{Name: "beta_only", Description: "Only in beta", Access: "read"},
		},
	})
	mgr.SetHandle("beta")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	tools := srv.ListTools()

	st, ok := tools["shared_tool"]
	if !ok {
		t.Fatal("shared_tool should be registered")
	}

	// Map iteration order is non-deterministic, so either alpha or
	// beta may register first. The key property: exactly one wins,
	// and the tool is not silently replaced (description comes from
	// one plugin only, not both).
	desc := st.Tool.Description
	fromAlpha := strings.Contains(desc, "From alpha")
	fromBeta := strings.Contains(desc, "From beta")
	if fromAlpha == fromBeta {
		t.Errorf("shared_tool should be owned by exactly one plugin, got description: %s", desc)
	}

	if _, ok := tools["beta_only"]; !ok {
		t.Error("non-colliding tools from beta should still be registered")
	}
}

func TestDisabledToolCollisionPreservesLoadedHandlerAndOwner(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name: "alpha", Tools: []plugin.ToolDef{{Name: "shared_tool", Description: "From alpha", Access: "read"}},
	})
	mgr.SetHandle("alpha")
	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, owners := New("test", mgr, cfg, index, nil, nil, nil, nil, true)
	disabled := map[string]plugin.DisabledPlugin{
		"beta": {Name: "beta", Reason: "missing credentials", Manifest: &plugin.Manifest{
			Name: "beta", Tools: []plugin.ToolDef{{Name: "shared_tool", Description: "From beta", Access: "read"}},
		}},
	}
	registerDisabledPluginTools(srv, mgr, disabled, false, false, nil, owners)
	if got := owners.owner("shared_tool"); got != "alpha" {
		t.Fatalf("owner after disabled collision = %q, want alpha", got)
	}
	if got := srv.ListTools()["shared_tool"].Tool.Description; !strings.Contains(got, "From alpha") {
		t.Fatalf("disabled plugin replaced alpha's handler: %q", got)
	}
	// A reload of the skipped plugin must not delete alpha's tool merely
	// because the skipped name appeared in beta's old manifest.
	owners.deleteOwnedTools(srv, "beta", "shared_tool")
	if got := owners.owner("shared_tool"); got != "alpha" {
		t.Fatalf("owner after beta removal = %q, want alpha", got)
	}
	if _, ok := srv.ListTools()["shared_tool"]; !ok {
		t.Fatal("beta's reload deleted alpha's handler")
	}
}

func TestConcurrentRegistrationKeepsHandlerAndOwnerTogether(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	for _, name := range []string{"alpha", "beta"} {
		mgr.SetManifest(name, &plugin.Manifest{
			Name: name, Tools: []plugin.ToolDef{{Name: "shared_tool", Description: "From " + name, Access: "read"}},
		})
		mgr.SetHandle(name)
	}
	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, owners := New("test", plugin.NewManagerForTest(), cfg, index, nil, nil, nil, nil, true)
	deps := &serverDeps{srv: srv, mgr: mgr, cfg: cfg, index: index, toolOwners: owners}
	var wg sync.WaitGroup
	for _, name := range []string{"alpha", "beta"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			registerPluginTools(deps, mgr.Manifests()[name])
		}()
	}
	wg.Wait()
	owner := owners.owner("shared_tool")
	if owner != "alpha" && owner != "beta" {
		t.Fatalf("unexpected owner %q", owner)
	}
	if got := srv.ListTools()["shared_tool"].Tool.Description; !strings.Contains(got, "From "+owner) {
		t.Fatalf("handler %q does not match owner %q", got, owner)
	}
}

func TestOldHandlerChecksItsOwnPluginAfterOwnershipChanges(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name: "alpha", Tools: []plugin.ToolDef{{Name: "shared_tool", Description: "From alpha", Access: "read"}},
	})
	mgr.SetHandle("alpha")
	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, owners := New("test", mgr, cfg, index, nil, nil, nil, nil, true)
	oldHandler := srv.ListTools()["shared_tool"].Handler
	// Simulate a tools/call that fetched the old handler before a reload
	// transferred the name to a different plugin. mcp-go applies its filter
	// after fetching the handler, using the current owner map.
	owners.register("shared_tool", "beta")
	filter := buildFilter(t, config.ProfileDefinition{
		Allow: map[string][]string{"*": {"shared_tool"}},
		Deny:  map[string][]string{"alpha": {"shared_tool"}},
	})
	ctx := profile.WithFilter(context.Background(), filter)
	result, err := oldHandler(ctx, mcp.CallToolRequest{})
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("stale alpha handler must reject request despite new map owner: result=%v err=%v", result, err)
	}
}

// TestReload_ReRegisterPreservesOwnership verifies the reload path re-registers
// a plugin's own tools without purging ownership first. register() overwrites
// the owner in place (same plugin => no self-collision), so the profile filter
// never sees an empty owner for a still-callable tool — which a wildcard allow
// could otherwise match, bypassing a plugin-specific deny.
func TestReload_ReRegisterPreservesOwnership(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name:      "alpha",
		Execution: "oneshot",
		Tools: []plugin.ToolDef{
			{Name: "alpha_tool", Description: "From alpha", Access: "read"},
		},
	})
	mgr.SetHandle("alpha")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, toolOwners := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	if _, ok := srv.ListTools()["alpha_tool"]; !ok {
		t.Fatal("alpha_tool should be registered")
	}
	if got := toolOwners.owner("alpha_tool"); got != "alpha" {
		t.Fatalf("owner = %q, want alpha", got)
	}

	// Re-register the same plugin's tools WITHOUT purging ownership (the reload
	// path no longer purges). AddTool replaces the handler in place.
	deps := &serverDeps{srv, mgr, cfg, index, nil, nil, nil, nil, toolOwners}
	registerPluginTools(deps, mgr.Manifests()["alpha"])

	if _, ok := srv.ListTools()["alpha_tool"]; !ok {
		t.Fatal("alpha_tool should remain registered after re-registration")
	}
	if got := toolOwners.owner("alpha_tool"); got != "alpha" {
		t.Fatalf("owner after re-registration = %q, want alpha (never cleared)", got)
	}
}

// TestEveryPluginToolHasOwner verifies the invariant the profile filter
// depends on: once registration returns, every tool registered from a
// plugin manifest — loaded or disabled — has a non-empty owner. An empty
// owner lets a wildcard allow match and bypass a plugin-specific deny.
// Management tools (excludedTools) are deliberately ownerless and are
// governed by the profile filter's exempt/wildcard rules instead. The
// transient before-owner-is-recorded window is closed by registering
// ownership before AddTool; this test catches paths that forget to
// register ownership at all.
func TestEveryPluginToolHasOwner(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name: "alpha",
		Tools: []plugin.ToolDef{
			{Name: "alpha_get", Description: "Get", Access: "read"},
			{Name: "alpha_put", Description: "Put", Access: "write"},
		},
	})
	mgr.SetHandle("alpha")
	mgr.SetManifest("broken", &plugin.Manifest{
		Name: "broken",
		Tools: []plugin.ToolDef{
			{Name: "broken_get", Description: "Get", Access: "read"},
		},
	})
	mgr.SetDisabledPlugin("broken", "missing credentials")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, toolOwners := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	for _, name := range []string{"alpha_get", "alpha_put", "broken_get"} {
		if _, ok := srv.ListTools()[name]; !ok {
			t.Fatalf("tool %q should be registered", name)
		}
	}
	for name, want := range map[string]string{
		"alpha_get": "alpha", "alpha_put": "alpha", "broken_get": "broken",
	} {
		if got := toolOwners.owner(name); got != want {
			t.Errorf("owner(%q) = %q, want %q", name, got, want)
		}
	}

	// Every non-management registered tool must have an owner.
	for name := range srv.ListTools() {
		if excludedTools[name] {
			continue
		}
		if got := toolOwners.owner(name); got == "" {
			t.Errorf("tool %q is registered but has no owner", name)
		}
	}
}

// TestReload_NewToolGetsOwner verifies that a tool added by a manifest
// change during re-registration (the reload path) ends up with ownership
// recorded — the case the old AddTool-then-register ordering left with a
// callable-but-ownerless window.
func TestReload_NewToolGetsOwner(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("alpha", &plugin.Manifest{
		Name:      "alpha",
		Execution: "oneshot",
		Tools: []plugin.ToolDef{
			{Name: "alpha_tool", Description: "From alpha", Access: "read"},
		},
	})
	mgr.SetHandle("alpha")

	cfg := config.DefaultConfig()
	index := NewToolIndex(mgr, false)
	srv, toolOwners := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// Simulate a reload whose manifest gained a new tool.
	manifest := mgr.Manifests()["alpha"]
	manifest.Tools = append(manifest.Tools, plugin.ToolDef{
		Name: "alpha_new", Description: "Added by reload", Access: "read",
	})
	deps := &serverDeps{srv, mgr, cfg, index, nil, nil, nil, nil, toolOwners}
	registerPluginTools(deps, manifest)

	if _, ok := srv.ListTools()["alpha_new"]; !ok {
		t.Fatal("alpha_new should be registered after re-registration")
	}
	if got := toolOwners.owner("alpha_new"); got != "alpha" {
		t.Fatalf("owner(alpha_new) = %q, want alpha", got)
	}
	if got := toolOwners.owner("alpha_tool"); got != "alpha" {
		t.Fatalf("owner(alpha_tool) = %q, want alpha (never cleared)", got)
	}
}

// TestToolOwnerMap_RemoveTools verifies removeTools drops only the named
// entries and leaves other tools' ownership intact.
func TestToolOwnerMap_RemoveTools(t *testing.T) {
	m := newToolOwnerMap()
	m.register("a_get", "alpha")
	m.register("a_del", "alpha")
	m.register("b_run", "beta")

	m.removeTools("a_del")

	if got := m.owner("a_del"); got != "" {
		t.Errorf("a_del owner = %q, want empty after removal", got)
	}
	if got := m.owner("a_get"); got != "alpha" {
		t.Errorf("a_get owner = %q, want alpha (must survive)", got)
	}
	if got := m.owner("b_run"); got != "beta" {
		t.Errorf("b_run owner = %q, want beta (must survive)", got)
	}
}

// TestReloadPlugin_DoesNotResetVaultRetryState pins the recovery
// split: the vault retry-state reset belongs to the OPERATOR path
// (control watcher) only. ReloadPlugin backs the plugin_reload MCP
// tool, a surface a model can loop — clearing the strikes there
// would defeat the retry budget that bounds exactly that loop.
func TestReloadPlugin_DoesNotResetVaultRetryState(t *testing.T) {
	var calls atomic.Int64
	cfg := config.DefaultConfig()
	mgr := plugin.NewManager(nil, proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		nil, cfg, nil, nil, "", t.TempDir(), "",
		config.EnvLoadOptions{}, "",
		plugin.ManagerOptions{VaultReset: func() { calls.Add(1) }})
	mgr.SetManifest("vaulted", &plugin.Manifest{
		Name: "vaulted",
		Tools: []plugin.ToolDef{
			{Name: "vaulted_tool", Description: "t", Access: "read"},
		},
	})
	mgr.SetDisabledPlugin("vaulted",
		"env group vaulted: vault password command failed: /bin/false: exit status 1")

	// Reload waits on the load-done latch; a bare manager never ran
	// StartPending, so close it the way a started server would.
	mgr.StartPending(context.Background())

	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	if err := ReloadPlugin(context.Background(), srv, mgr, cfg, "vaulted", index, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("ReloadPlugin: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("ReloadPlugin (the plugin_reload tool path) must not reset the vault retry state: %d calls", calls.Load())
	}
}
