// Package server wires the MCP server to the plugin manager,
// registering tools from plugin manifests and serving via stdio.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/audit"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/encoding"

	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/pluginctx"
	"github.com/LeGambiArt/wtmcp/internal/profile"
	"github.com/LeGambiArt/wtmcp/internal/protocol"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/ratelimit"
	"github.com/LeGambiArt/wtmcp/internal/stats"
)

// NewOutputFramer creates an output framer for prompt injection defense.
func NewOutputFramer(tagText, sanitize bool) (*OutputFramer, error) {
	return newOutputFramer(tagText, sanitize)
}

// serverDeps bundles the shared dependencies used by tool registration,
// management tools, and plugin reload. Avoids threading 8+ parameters
// through every internal function.
type serverDeps struct {
	srv         *mcpserver.MCPServer
	mgr         *plugin.Manager
	cfg         *config.Config
	index       *ToolIndex
	collector   *stats.Collector
	auditor     *audit.Logger
	rateLimiter *ratelimit.Registry
	framer      *OutputFramer
	toolOwners  *ToolOwnerMap
}

// ToolOwnerMap tracks which plugin registered each tool name.
// All methods are safe for concurrent use.
type ToolOwnerMap struct {
	mu             sync.RWMutex
	registrationMu sync.Mutex        // serialize owner/handler changes across plugins
	reloadMu       sync.Mutex        // serialize whole reload/swap reconciliations
	owners         map[string]string // tool name -> plugin name
}

func newToolOwnerMap() *ToolOwnerMap {
	return &ToolOwnerMap{owners: make(map[string]string)}
}

func (m *ToolOwnerMap) owner(toolName string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.owners[toolName]
}

// register records which plugin owns a tool name. Plugin tools must be
// registered BEFORE AddTool makes them visible: AddTool exposes the tool
// to concurrent tools/list and tools/call immediately, and the profile
// filter consults this map — a visible tool with no owner entry can be
// matched by a wildcard allow, bypassing a plugin-specific deny. An owner
// entry for a tool that is not yet (or no longer) registered is harmless.
func (m *ToolOwnerMap) register(toolName, pluginName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.owners[toolName] = pluginName
}

// addTool claims a name and publishes its handler in that order. The
// registration lock also makes the collision check atomic with publication;
// a different plugin must never replace a handler while retaining (or
// changing) another plugin's ownership entry.
func (m *ToolOwnerMap) addTool(srv *mcpserver.MCPServer, tool mcp.Tool, pluginName string, handler mcpserver.ToolHandlerFunc) string {
	m.registrationMu.Lock()
	defer m.registrationMu.Unlock()
	if owner := m.owner(tool.Name); owner != "" && owner != pluginName {
		return owner
	}
	m.register(tool.Name, pluginName)
	srv.AddTool(tool, handler)
	return ""
}

// deleteOwnedTools removes only tools still owned by pluginName. A concurrent
// registration cannot claim a removed name until its handler is gone.
func (m *ToolOwnerMap) deleteOwnedTools(srv *mcpserver.MCPServer, pluginName string, names ...string) {
	m.registrationMu.Lock()
	defer m.registrationMu.Unlock()
	var owned []string
	for _, name := range names {
		if m.owner(name) == pluginName {
			owned = append(owned, name)
		}
	}
	if len(owned) > 0 {
		srv.DeleteTools(owned...)
		m.removeTools(owned...)
	}
}

// removeTools drops ownership entries for the named tools. It is called in
// step with deleting the tools' handlers during a reload, so ownership for a
// still-callable tool is never cleared out from under the profile filter (an
// empty owner could let a wildcard allow bypass a plugin-specific deny).
func (m *ToolOwnerMap) removeTools(toolNames ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tool := range toolNames {
		delete(m.owners, tool)
	}
}

// newToolFilter builds the mcp-go tool filter that enforces the
// per-connection profile. The returned func reads the *profile.Filter
// stored in the request context (set by the identity context func) and
// keeps only the tools that filter allows. When no filter is present
// (no profiles configured), it returns the tools unchanged.
func newToolFilter(toolOwners *ToolOwnerMap, index *ToolIndex) mcpserver.ToolFilterFunc {
	return func(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
		filter := profile.FilterFromContext(ctx)
		if filter == nil {
			return tools // no profiles configured — unfiltered
		}
		allowed := make([]mcp.Tool, 0, len(tools))
		for _, tool := range tools {
			if !filter.IsAllowed(toolOwners.owner(tool.Name), tool.Name) {
				continue
			}
			// The registered tool_search description lists every
			// indexed tool. Rewrite this connection's copy so the
			// catalog only names tools its profile allows; the
			// stored registration is not modified.
			if tool.Name == "tool_search" && index != nil {
				tool.Description = toolSearchDescription(index, func(e ToolEntry) bool {
					return filter.IsAllowed(e.Plugin, e.Name)
				})
			}
			allowed = append(allowed, tool)
		}
		return allowed
	}
}

// profileAllowsPluginTool reports whether the connection's profile permits
// at least one tool from the plugin. A nil filter permits everything.
func profileAllowsPluginTool(filter *profile.Filter, manifest *plugin.Manifest) bool {
	if filter == nil {
		return true
	}
	for _, t := range manifest.Tools {
		if filter.IsAllowed(manifest.Name, t.Name) {
			return true
		}
	}
	return false
}

// pluginHasRegisteredResource reports whether the plugin currently exposes
// a context file or provider resource through MCP. Profiles do not filter
// resources, so such a plugin remains useful even with no allowed tools.
func pluginHasRegisteredResource(manifest *plugin.Manifest, mgr *plugin.Manager, registered map[string]*mcpserver.ServerResource) bool {
	for _, file := range manifest.ContextFiles {
		if _, ok := registered[pluginctx.ResourceURI(manifest.Name, file)]; ok {
			return true
		}
	}
	if manifest.ProvidesResources() {
		if handle := mgr.Handle(manifest.Name); handle != nil {
			for _, res := range handle.InitialResources() {
				if _, ok := registered[res.URI]; ok {
					return true
				}
			}
		}
	}
	return false
}

// filterCopy returns a slice containing only the elements of s for which
// keep returns true. The input's backing array is left unchanged, and order
// is preserved.
func filterCopy[T any](s []T, keep func(T) bool) []T {
	kept := s[:0:0]
	for _, v := range s {
		if keep(v) {
			kept = append(kept, v)
		}
	}
	return kept
}

// New creates an MCP server with tools from all loaded plugins.
// When sandboxBuilt is false, the server's MCP instructions warn
// the LLM that plugins run without OS-level isolation.
func New(version string, manager *plugin.Manager, cfg *config.Config, index *ToolIndex, collector *stats.Collector, auditor *audit.Logger, rateLimiter *ratelimit.Registry, framer *OutputFramer, sandboxBuilt bool) (*mcpserver.MCPServer, *ToolOwnerMap) {
	toolOwners := newToolOwnerMap()

	opts := []mcpserver.ServerOption{
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithResourceCapabilities(true, true),
		// Profile-based tool filtering. mcp-go consults this filter on
		// both tools/list (hides tools) and tools/call (rejects the call
		// before the handler runs), so it is a complete access boundary.
		// It is inert unless a *profile.Filter is present in the request
		// context (set by the identity context func) — so with no
		// profiles configured, behavior is unchanged.
		mcpserver.WithToolFilter(newToolFilter(toolOwners, index)),
	}
	if cfg.Security.ElicitationEnabled() {
		opts = append(opts, mcpserver.WithElicitation())
	}
	var instructions []string
	if !sandboxBuilt {
		instructions = append(instructions,
			"WARNING: This server is running WITHOUT sandbox isolation. "+
				"Plugin processes have unrestricted access to the filesystem and network. "+
				"This configuration is unsafe for production use. "+
				"Exercise caution with tools that write files or make network requests.")
	}
	if sd := manager.SessionDir(); sd != "" {
		instructions = append(instructions,
			fmt.Sprintf("Session directory: %s — "+
				"file_path parameters in tools that accept local files "+
				"resolve relative paths against this directory. "+
				"Output files are written to %s/.wtmcp-data/<plugin>/.",
				sd, sd))
	}
	if len(instructions) > 0 {
		opts = append(opts, mcpserver.WithInstructions(strings.Join(instructions, "\n\n")))
	}
	srv := mcpserver.NewMCPServer("wtmcp", version, opts...)

	deps := &serverDeps{
		srv:         srv,
		mgr:         manager,
		cfg:         cfg,
		index:       index,
		collector:   collector,
		auditor:     auditor,
		rateLimiter: rateLimiter,
		framer:      framer,
		toolOwners:  toolOwners,
	}

	if cfg.ReadOnly {
		log.Println("read-only mode: write tools will not be registered")
	}

	disabled := manager.DisabledPlugins()
	progressive := cfg.Tools.Discovery == "progressive"

	// Register tools from all plugin manifests. In progressive
	// mode, non-primary tools get the defer_loading flag.
	// Skip disabled plugins — they get separate registration below.
	for name, manifest := range manager.Manifests() {
		if _, isDisabled := disabled[name]; isDisabled {
			continue
		}
		registerPluginTools(deps, manifest)
	}

	// Register disabled plugin tools with [DISABLED] descriptions
	registerDisabledPluginTools(srv, manager, disabled, progressive, cfg.ReadOnly, auditor, toolOwners)

	// Register context files as MCP resources
	registerContextResources(srv, manager, collector)

	// Register session directory info as a server-level resource
	registerSessionResource(srv, manager, collector)

	// Register resources from resource provider plugins
	RegisterPluginResources(srv, manager, collector)
	// Cold-start completion hook: the startup registration above is
	// a no-op for cold plugins (no handle yet), so the manager fires
	// this for every plugin it brings up — including dependencies
	// and starts whose caller abandoned mid-unlock. registerHandleResources
	// is idempotent (map-keyed by URI) and mcp-go emits
	// resources/list_changed per AddResource. The hook runs outside
	// the manager's locks; a slow registration delays no other start.
	manager.OnPluginStarted(func(name string, _ *plugin.Handle) {
		// The handle may have been replaced between the manager's
		// callback lookup and this callback; re-fetch under the
		// reload lock so resource registration cannot resurrect the
		// old handle's resources after a concurrent reload.
		if toolOwners != nil {
			toolOwners.reloadMu.Lock()
			defer toolOwners.reloadMu.Unlock()
		}
		handle := manager.Handle(name)
		if handle == nil {
			return
		}
		registerHandleResources(srv, name, handle, collector)
	})
	manager.OnColdFlightDone(func() {
		// A flight whose caller abandoned it still changed the
		// manager state the registrations render; reconcile under the
		// reload lock so the sweep cannot interleave with a reload.
		if toolOwners != nil {
			toolOwners.reloadMu.Lock()
			defer toolOwners.reloadMu.Unlock()
		}
		reconcilePluginRegistrations(deps)
	})

	// Built-in management tools
	registerManagementTools(deps)

	// tool_search — useful in both modes
	registerToolSearch(srv, index, deps.cfg.Security.ToolSearchExcludeWriteEnabled())

	return srv, toolOwners
}

// declaredSchemaFromParams builds the gate's declared-key view of a
// tool schema: top-level parameter names and, for array parameters
// with object items, the declared item properties. Required-only
// names are included even when absent from Properties, matching the
// schema emitter's independent required list.
func declaredSchemaFromParams(params map[string]plugin.ParamDef) (map[string]bool, map[string]map[string]bool) {
	top := make(map[string]bool, len(params))
	items := map[string]map[string]bool{}
	for name, p := range params {
		top[name] = true
		if p.Type != "array" || p.Items == nil {
			continue
		}
		set := map[string]bool{}
		for k := range p.Items.Properties {
			set[k] = true
		}
		for _, k := range p.Items.Required {
			set[k] = true
		}
		if len(set) > 0 {
			items[name] = set
		}
	}
	return top, items
}

// declaredSchemaHash fingerprints the FULL declared schema of a
// tool — parameter names, types, required flags, defaults, enums,
// and item schemas alike. It binds multi round-trip confirmation
// state to the registration that issued it, so a reload that changes
// the schema in any way cannot redeem a state minted under the old
// one. encoding/json sorts map keys, so the hash is stable across
// construction order. The marshal cannot fail: ParamsSchema builds
// the map from JSON-decoded manifest values, which are always
// marshalable — a silent-error drop here would degrade the hash to
// a constant and silently disable the reload binding, which is why
// the infallibility is stated rather than checked.
func declaredSchemaHash(def plugin.ToolDef) string {
	payload, _ := json.Marshal(def.ParamsSchema())
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

// disabledPlugin returns the disable entry for a plugin, if any.
// An empty plugin name never matches.
func disabledPlugin(mgr *plugin.Manager, name string) (plugin.DisabledPlugin, bool) {
	if name == "" {
		return plugin.DisabledPlugin{}, false
	}
	dp, ok := mgr.DisabledPlugins()[name]
	return dp, ok
}

// sendColdStartProgress emits a notifications/progress update for a
// cold start when the request carries a progress token. Best-effort:
// a client that cannot receive it must not fail the tool call.
func sendColdStartProgress(ctx context.Context, srv *mcpserver.MCPServer, req mcp.CallToolRequest, progress float64, message string) {
	if req.Params.Meta == nil || req.Params.Meta.ProgressToken == nil {
		return
	}
	_ = srv.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
		"progressToken": req.Params.Meta.ProgressToken,
		"progress":      progress,
		"message":       message,
	})
}

// vaultFailureText is the LLM-visible text for vault password source
// failures. The verbatim reason (broker argv, exit codes, agent
// messages) stays in the server log — disablePlugin and the
// dispatch cold-start handler both log it — because it teaches the
// model to run the broker itself. What the model needs is the
// recovery path: the resolver owns the exec, and a plugin_reload
// after the transient retry window retries the unlock.
func vaultFailureText(plugName, reason string, mayNameDependency func(string) bool) string {
	dep, isDep := dependencyFromDisabledReason(reason)
	if isDep && mayNameDependency != nil && !mayNameDependency(dep) {
		// The dependency's name is not visible to this caller (a
		// profile-filtered surface). Keep the recovery honest without
		// naming the plugin: revealing it here would leak a plugin the
		// profile deliberately hides.
		return fmt.Sprintf("plugin %s is disabled: it requires a disabled dependency whose vault password source failed. "+
			"Do not run the vault password broker or try to decrypt anything yourself — the full failure reason is in the server log. "+
			"Once the dependency is enabled, call plugin_reload(name=%q) to enable %s.",
			plugName, plugName, plugName)
	}
	target := plugName
	lead := fmt.Sprintf("plugin %s is disabled: the vault password source failed", plugName)
	if isDep {
		// A dependency chain: the dependent's own source did not
		// fail, and reloading the dependent can never clear the
		// dependency's failure — name the dependency and point the
		// recovery at it.
		target = dep
		lead = fmt.Sprintf("plugin %s is disabled: it requires plugin %s, whose vault password source failed", plugName, dep)
	}
	body := lead + " (typically a denied unlock, a mistyped PIN, or a missing source). " +
		"Do not run the vault password broker or try to decrypt anything yourself — the full failure reason is in the server log. "
	var recovery string
	if strings.Contains(reason, "vault password keyring") {
		// The keyring source re-probes locked-collection state on its
		// own: an at-cap entry expires after five minutes and the
		// next resolve re-reads, so no restart is ever needed.
		recovery = fmt.Sprintf("If the unlock was denied or the keyring was locked, wait about five minutes for the re-probe window and then call plugin_reload(name=%q); the source recovers on its own.", target)
	} else {
		recovery = fmt.Sprintf("If the unlock was denied or the PIN was mistyped, wait about a minute for "+
			"the retry window and then call plugin_reload(name=%q) to retry the "+
			"unlock; otherwise fix the source and reload. If reload keeps "+
			"failing with the same error, the retry budget is exhausted and "+
			"the server must be restarted after fixing the source.", target)
	}
	if isDep {
		// The return step: reloading the dependency revives IT, but
		// the dependent stays disabled with this stale reason and no
		// surface prescribes the action that revives IT — name it or
		// the recovery never terminates.
		recovery += fmt.Sprintf(" Once plugin %s is enabled, call plugin_reload(name=%q) to enable %s.", dep, plugName, plugName)
	}
	return body + recovery
}

// dependencyFromDisabledReason extracts the dependency name from a
// composed disable reason (plugin.DisabledByDependencyPrefix +
// %q + plugin.DisabledByDependencyMiddle + the dependency's own
// reason), reporting whether the reason is a dependency-chain
// reason.
func dependencyFromDisabledReason(reason string) (string, bool) {
	rest, ok := strings.CutPrefix(reason, plugin.DisabledByDependencyPrefix)
	if !ok {
		return "", false
	}
	quoted, _, ok := strings.Cut(rest, plugin.DisabledByDependencyMiddle)
	if !ok {
		return "", false
	}
	dep, err := strconv.Unquote(quoted)
	if err != nil {
		return "", false
	}
	return dep, true
}

// vaultSourceFailure reports whether a disable reason originates
// from a vault password SOURCE — a broker exec or a keyring read.
// Only those failures warrant the masked vaultFailureText: their
// verbatim reasons can carry argv, stderr tails, and host paths,
// and their recovery is the retry window or a restart.
// Configuration errors ("vault password file: ... mode 0644 ...",
// "no vault password configured — set ...") keep their sanitized,
// actionable text instead: their fix is not "wait and retry the
// unlock", and replacing the reason hides the exact chmod or
// config edit the operator needs.
func vaultSourceFailure(reason string) bool {
	// Classify by the producer prefix, never by an occurrence of
	// the keyring-entry phrase inside the payload: command argv and
	// keyring keys are operator-controlled, and a broker named
	// "vault password keyring entry" must not exempt itself from
	// masking.
	const cmdMarker = "vault password command"
	const keyringMarker = "vault password keyring"
	cmdAt := strings.Index(reason, cmdMarker)
	krAt := strings.Index(reason, keyringMarker)
	switch {
	case cmdAt >= 0 && (krAt < 0 || cmdAt < krAt):
		return true
	case krAt < 0:
		return false
	}
	// Missing/empty entry are the only keyring CONFIGURATION forms:
	// keep their sanitized actionable text (the fix is storing the
	// entry or removing the config key, and a missing entry never
	// heals on its own). Every runtime failure — locked collection,
	// Secret Service timeout, context cancellation — must stay
	// masked even if its error body mentions "entry".
	rest := reason[krAt+len(keyringMarker):]
	return !strings.HasPrefix(rest, " entry ")
}

// disabledPluginText renders the canonical disabled-plugin message.
// Vault password source failures are masked entirely (see
// vaultFailureText); every other reason is already sanitized by
// disablePlugin.
func disabledPluginText(plugName, reason string, mayNameDependency func(string) bool) string {
	if vaultSourceFailure(reason) {
		return vaultFailureText(plugName, reason, mayNameDependency)
	}
	return fmt.Sprintf("plugin %s is disabled: %s", plugName, reason)
}

// coldStartFailureText renders the client-visible text for a failed
// cold start. It never returns the raw error chain (it can carry
// broker argv, stderr, and host paths): a plugin disabled by the
// failure surfaces the identical sanitized reason as every other
// path, and abandonment or shutdown mean the start is still in
// flight or the server is going away — neither is a plugin defect.
func coldStartFailureText(ctx context.Context, srv *mcpserver.MCPServer, auditor *audit.Logger, mgr *plugin.Manager, plugName string, err error) string {
	mayName := func(dep string) bool { return profileSeesPlugin(ctx, srv, mgr, dep) }
	if errors.Is(err, plugin.ErrColdStartAbandoned) || errors.Is(err, plugin.ErrShuttingDown) {
		return fmt.Sprintf("plugin %s is still starting, try again shortly", plugName)
	}
	if dp, ok := disabledPlugin(mgr, plugName); ok {
		return disabledPluginText(plugName, auditor.ScrubErrorText(dp.Reason), mayName)
	}
	// Failures that did not disable this plugin (e.g. a dependency
	// chain): sanitize the chain the same way disable reasons are
	// sanitized, and mask vault password failures the same way.
	msg := mgr.SanitizeError(err.Error())
	if vaultSourceFailure(msg) {
		return vaultFailureText(plugName, msg, mayName)
	}
	return fmt.Sprintf("plugin %s failed to start: %s", plugName, msg)
}

// eligibleTool carries the artifacts both registration and the
// discovery index need for a tool that passed the manifest-local
// eligibility checks.
type eligibleTool struct {
	tool       mcp.Tool
	schemaJSON []byte
	validator  *plugin.CompiledSchema
}

// checkToolEligible applies the manifest-local eligibility policy
// shared by tool registration and the discovery index: the read-only
// filter, reserved-name exclusion, schema construction, and
// parameter-schema compilation. Both surfaces must apply it, or
// tool_search advertises tools that tools/call cannot serve (the
// index and the registered surface must agree). ok=false is a policy
// skip; err is a tool that cannot be registered at all.
func checkToolEligible(toolDef plugin.ToolDef, progressive, readOnly bool) (eligibleTool, bool, error) {
	if readOnly && !toolDef.IsReadOnly() {
		return eligibleTool{}, false, nil
	}
	if excludedTools[toolDef.Name] {
		return eligibleTool{}, false, nil
	}
	tool, schemaJSON, err := buildMCPTool(toolDef, progressive)
	if err != nil {
		return eligibleTool{}, false, err
	}
	validator, err := plugin.CompileParamsSchema(toolDef.Name, toolDef)
	if err != nil {
		return eligibleTool{}, false, err
	}
	return eligibleTool{tool: tool, schemaJSON: schemaJSON, validator: validator}, true, nil
}

func registerPluginTools(deps *serverDeps, manifest *plugin.Manifest) {
	progressive := deps.cfg.Tools.Discovery == "progressive"
	readOnly := deps.cfg.ReadOnly
	elicitation := deps.cfg.Security.ElicitationEnabled()
	elicitationStrict := deps.cfg.Security.ElicitationStrictEnabled()

	outputFormat := deps.cfg.Output.Format
	if manifest.Output.Format != "" {
		outputFormat = manifest.Output.Format
	}

	var skipped, unvalidated int
	for _, toolDef := range manifest.Tools {
		toolName := toolDef.Name
		plugName := manifest.Name
		declaredTop, declaredItems := declaredSchemaFromParams(toolDef.Params)
		declaredHash := declaredSchemaHash(toolDef)

		elig, ok, eligErr := checkToolEligible(toolDef, progressive, readOnly)
		if !ok {
			if eligErr != nil {
				log.Printf("[%s] %v — tool disabled", plugName, eligErr)
			} else if excludedTools[toolName] {
				log.Printf("WARNING: tool %q from plugin %q skipped: reserved management tool name", toolName, plugName)
			}
			skipped++
			continue
		}
		tool, schemaJSON, validator := elig.tool, elig.schemaJSON, elig.validator
		if manifest.IsUserPlugin {
			tool.Description = "[user plugin] " + sanitizeContent(tool.Description)
		}
		format := outputFormat
		fallback := deps.cfg.Output.ToonFallback
		isRead := toolDef.IsReadOnly()
		toolAccess := toolDef.Access
		localWrite := toolDef.LocalWrite
		hasSchemaDryRun := toolDef.Params["dry_run"].Type == "boolean"

		srv := deps.srv
		mgr := deps.mgr
		collector := deps.collector
		auditor := deps.auditor
		rateLimiter := deps.rateLimiter
		framer := deps.framer

		if validator == nil {
			unvalidated++
		}

		handler := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// mcp-go reads the handler before applying its tool filter. A
			// reload may replace/remove the name between those steps, so
			// enforce the identity captured by this handler as well.
			if filter := profile.FilterFromContext(ctx); filter != nil && !filter.IsAllowed(plugName, toolName) {
				return frameErrorResult("tool not available"), nil
			}
			if readOnly && !isRead {
				return frameErrorResult("tool not available"), nil
			}

			ctx = audit.WithCorrelationID(ctx)
			if toolAccess != "" {
				ctx = proxy.WithToolAccess(ctx, toolAccess)
			}
			if localWrite {
				ctx = proxy.WithLocalWrite(ctx, true)
			}
			start := time.Now()
			var inputRaw []byte
			var outputText string
			var isErr bool
			var errMsg string
			var inputRequired bool

			defer func() {
				// A round that only asked the client for input did not
				// execute the tool: keep it out of the metrics and mark it
				// in the audit log so it is not mistaken for a write.
				if inputRequired {
					auditor.ToolCallInputRequired(ctx, plugName, toolName,
						inputRaw, time.Since(start))
					return
				}
				if collector != nil {
					collector.Record(toolName, plugName, start,
						inputRaw, outputText, isErr)
				}
				auditor.ToolCall(ctx, plugName, toolName,
					inputRaw, time.Since(start), errMsg)
			}()

			if d := rateLimiter.Allow(plugName); d > 0 {
				outputText = fmt.Sprintf("rate limited — retry after %s", d.Truncate(time.Millisecond))
				isErr = true
				errMsg = outputText
				return frameErrorResult(outputText), nil
			}

			actualPlugin, handle := mgr.CallTool(ctx, toolName)
			if actualPlugin != "" && actualPlugin != plugName {
				return frameErrorResult("tool not available"), nil
			}
			if handle == nil {
				// A disabled plugin surfaces its reason — including
				// mid-session disables — and is never cold-retried.
				if dp, ok := disabledPlugin(mgr, plugName); ok {
					outputText = disabledPluginText(plugName, auditor.ScrubErrorText(dp.Reason),
						func(dep string) bool { return profileSeesPlugin(ctx, srv, mgr, dep) })
					isErr = true
					errMsg = outputText
					return frameErrorResult(outputText), nil
				}
				// Cold plugin under lazy start: bring it up now.
				// Concurrent callers join the same start; the start
				// is bounded by the plugin and vault password
				// timeouts. Retry without a restart is pointless
				// after a failure (the disable reason applies).
				if plugName != "" && mgr.IsCold(plugName) {
					sendColdStartProgress(ctx, srv, req, 0,
						"starting plugin "+plugName+" (cold start — may require the vault password unlock)")
					err := mgr.StartCold(ctx, plugName)
					if err == nil {
						sendColdStartProgress(ctx, srv, req, 1, "plugin "+plugName+" started")
						// Registration refresh is scoped to this
						// caller's plugin; dependencies the walk
						// brought up refresh on their own first
						// dispatch. Resource registration is owned
						// by the manager's completion hook (see
						// New): it fires for every brought-up
						// plugin, not just this caller's
						// synchronous success.
						refreshPluginRegistration(deps)
						// Single re-dispatch after the start. The re-dispatch
						// re-applies the owner check above: a concurrent reload
						// may have moved the tool to another plugin while it
						// started, and this closure's policy (validator, access
						// rules, profile filter) only authorizes plugName.
						// plugName itself is never reassigned: it is captured at
						// registration and shared by every call through this
						// handler.
						actualPlugin, handle = mgr.CallTool(ctx, toolName)
						if actualPlugin != "" && actualPlugin != plugName {
							return frameErrorResult("tool not available"), nil
						}
					} else {
						sendColdStartProgress(ctx, srv, req, 1, "plugin "+plugName+" failed to start")
						log.Printf("[%s] cold start failed: %v", plugName, err)
						// The start disabled the plugin (or left it
						// cold): its registrations must reflect the
						// new state before the failure text replies.
						refreshPluginRegistration(deps)
						// Never the raw error chain — it can carry broker
						// argv, stderr, and host paths.
						outputText = coldStartFailureText(ctx, srv, auditor, mgr, plugName, err)
						isErr = true
						errMsg = outputText
						return frameErrorResult(outputText), nil
					}
				}
				if handle == nil {
					// A concurrent start may have disabled the plugin
					// between the pre-check and the re-dispatch.
					if dp, ok := disabledPlugin(mgr, plugName); ok {
						outputText = disabledPluginText(plugName, auditor.ScrubErrorText(dp.Reason),
							func(dep string) bool { return profileSeesPlugin(ctx, srv, mgr, dep) })
						isErr = true
						errMsg = outputText
						return frameErrorResult(outputText), nil
					}
					if mgr.IsLoading() {
						outputText = fmt.Sprintf("plugin for tool %s is still loading, try again shortly", toolName)
					} else {
						outputText = fmt.Sprintf("plugin for tool %s not loaded", toolName)
					}
					isErr = true
					errMsg = outputText
					return frameErrorResult(outputText), nil
				}
			}

			params, err := json.Marshal(req.GetArguments())
			if err != nil {
				outputText = "invalid parameters: " + err.Error()
				isErr = true
				errMsg = outputText
				return frameErrorResult(outputText), nil //nolint:nilerr // MCP convention: tool errors returned as result, not Go error
			}
			inputRaw = params

			if err := validator.Validate(params); err != nil {
				outputText = err.Error()
				isErr = true
				errMsg = outputText
				return frameErrorResult(outputText), nil
			}

			isDryRun := hasSchemaDryRun && req.GetArguments()["dry_run"] == true
			if isDryRun {
				ctx = proxy.WithToolAccess(ctx, "read")
				ctx = proxy.WithLocalWrite(ctx, false)
				ctx = proxy.WithDryRun(ctx, true)
			}

			if !isRead && elicitation && !isDryRun {
				var elicitResult *mcp.CallToolResult
				var proceed bool
				ctx, elicitResult, proceed = handleWriteElicitation(
					ctx, srv, req, toolName, plugName, params,
					declaredTop, declaredItems, declaredHash, elicitationStrict, auditor)
				if !proceed {
					if elicitResult.NeedsInput() {
						inputRequired = true
						return elicitResult, nil
					}
					text := ""
					if len(elicitResult.Content) > 0 {
						if tc, ok := elicitResult.Content[0].(mcp.TextContent); ok {
							text = tc.Text
						}
					}
					outputText = text
					isErr = true
					errMsg = outputText
					return elicitResult, nil
				}
			}

			callResult, err := handle.CallTool(ctx, toolName, params)
			if err != nil {
				var pluginErr *protocol.Error
				if isPluginError(err, &pluginErr) {
					msg := pluginErr.Message
					msg = auditor.ScrubErrorText(msg)
					outputText = fmt.Sprintf("[%s] %s", pluginErr.Code, msg)
				} else {
					outputText = auditor.ScrubErrorText(err.Error())
				}
				isErr = true
				errMsg = outputText
				return frameErrorResult(outputText), nil
			}

			// Process post-tool actions in background with a bounded
			// context to prevent goroutine leaks from hanging plugins.
			// Uses context.Background() intentionally: the goroutine
			// outlives the request and needs its own lifecycle.
			if len(callResult.Actions) > 0 {
				go func() { //nolint:gosec // G118: intentional — goroutine outlives request
					actCtx, actCancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer actCancel()
					processToolActions(actCtx, srv, mgr, plugName, callResult.Actions, collector)
				}()
			}

			// Apply output encoding (JSON passthrough or TOON)
			outputText = encoding.FormatResult(callResult.Result, format, fallback)
			if maxOutput := deps.cfg.Tools.MaxOutputSize; maxOutput > 0 && len(outputText) > maxOutput {
				omitted := len(outputText) - maxOutput
				outputText = truncateUTF8(outputText, maxOutput) + fmt.Sprintf("\n\n[truncated: %d bytes omitted]", omitted)
			}
			return framer.frameToolResult(toolName, outputText), nil
		}
		if deps.toolOwners != nil {
			if owner := deps.toolOwners.addTool(srv, tool, plugName, handler); owner != "" {
				log.Printf("WARNING: tool %q from plugin %q skipped: already registered by plugin %q", toolName, plugName, owner)
				skipped++
				continue
			}
		} else {
			srv.AddTool(tool, handler)
		}
		if collector != nil {
			collector.RecordSchema(toolName, plugName, toolDef.Description, schemaJSON)
		}
	}
	if skipped > 0 && readOnly {
		log.Printf("read-only: skipped %d write tools from %s", skipped, manifest.Name)
	}
	if unvalidated > 0 {
		log.Printf("WARNING: [%s] %d tools registered without parameter validation", manifest.Name, unvalidated)
	}
}

func buildMCPTool(def plugin.ToolDef, progressive bool) (mcp.Tool, []byte, error) {
	schema := def.ParamsSchema()
	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return mcp.Tool{}, nil, fmt.Errorf("marshal schema for %s: %w", def.Name, err)
	}
	tool := mcp.NewToolWithRawSchema(def.Name, def.Description, schemaJSON)

	if progressive && !def.IsPrimary() {
		tool.DeferLoading = true
	}

	// ReadOnlyHint means "read-only w.r.t. the remote API." Tools with
	// local_write: true can write to the sandboxed output directory but
	// do not modify external state. We keep ReadOnlyHint=true for these
	// tools because the hint influences LLM tool selection and
	// elicitation -- marking them as destructive would degrade UX for
	// what users perceive as safe read operations.
	if def.IsReadOnly() {
		t := true
		tool.Annotations.ReadOnlyHint = &t
	} else {
		t := true
		tool.Annotations.DestructiveHint = &t
	}

	return tool, schemaJSON, nil
}

// profileSeesPlugin reports whether the caller's profile may see the
// plugin at all — any allowed tool, or a registered resource. A nil
// profile (stdio without profiles) sees everything.
func profileSeesPlugin(ctx context.Context, srv *mcpserver.MCPServer, mgr *plugin.Manager, name string) bool {
	filter := profile.FilterFromContext(ctx)
	if filter == nil {
		return true
	}
	manifest, ok := mgr.Manifests()[name]
	if !ok {
		return false
	}
	if profileAllowsPluginTool(filter, manifest) {
		return true
	}
	return pluginHasRegisteredResource(manifest, mgr, srv.ListResources())
}

func registerDisabledPluginTools(srv *mcpserver.MCPServer, mgr *plugin.Manager, disabled map[string]plugin.DisabledPlugin, progressive bool, readOnly bool, auditor *audit.Logger, toolOwners *ToolOwnerMap) {
	for _, dp := range disabled {
		pluginName := dp.Name
		for _, toolDef := range dp.Manifest.Tools {
			if readOnly && !toolDef.IsReadOnly() {
				continue
			}
			if excludedTools[toolDef.Name] {
				log.Printf("WARNING: tool %q from disabled plugin %q skipped: reserved management tool name", toolDef.Name, pluginName)
				continue
			}

			tool, _, err := buildMCPTool(toolDef, progressive)
			if err != nil {
				log.Printf("WARNING: disabled tool %q from plugin %q skipped: %v", toolDef.Name, pluginName, err)
				continue
			}
			prefix := "[DISABLED]"
			if dp.Manifest.IsUserPlugin {
				prefix = "[DISABLED] [user plugin]"
			}
			// Vault password source failures are masked (see
			// vaultFailureText): the verbatim reason teaches the model
			// to run the broker itself, and it stays in the server log.
			// For every other reason the text is often written by the
			// plugin handler (init, list_resources), so scrub secrets
			// before it reaches the description or the stub's call
			// result.
			reason := auditor.ScrubErrorText(dp.Reason)
			vaultFailure := vaultSourceFailure(dp.Reason)
			// Static registration cannot know the caller's profile:
			// keep the dependency nameless in the description (a
			// profile that cannot see it must not learn its name).
			// The call result re-renders per caller below.
			if vaultFailure {
				// Vault failures carry their own reload guidance (see
				// vaultFailureText); the generic suffix would duplicate
				// it.
				reason = strings.TrimPrefix(
					vaultFailureText(pluginName, dp.Reason, func(string) bool { return false }),
					fmt.Sprintf("plugin %s is disabled: ", pluginName))
				tool.Description = fmt.Sprintf(
					"%s %s\n\n---\n\n%s",
					prefix, sanitizeContent(reason), sanitizeContent(toolDef.Description),
				)
			} else {
				tool.Description = fmt.Sprintf(
					"%s %s — after fixing, run plugin_reload(name=\"%s\") to enable.\n\n---\n\n%s",
					prefix, sanitizeContent(reason), pluginName, sanitizeContent(toolDef.Description),
				)
			}
			name := pluginName

			// Recording ownership also makes profile allow/deny rules that
			// name the plugin apply to its [DISABLED] stubs: without it, a
			// stub has an empty owner and is matched only by "*" rules,
			// making filtering inconsistent between a plugin's loaded and
			// disabled states.
			handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if filter := profile.FilterFromContext(ctx); filter != nil && !filter.IsAllowed(pluginName, toolDef.Name) {
					return frameErrorResult("tool not available"), nil
				}
				// The vault text carries its own reload guidance
				// (see vaultFailureText); the generic suffix would
				// duplicate it — and contradict it in the
				// budget-exhausted state, where the embedded text
				// says restart and the suffix would say reload.
				if vaultFailure {
					// Per-caller rendering: name the dependency only
					// when this profile can see it.
					if dep, ok := dependencyFromDisabledReason(dp.Reason); ok {
						if !profileSeesPlugin(ctx, srv, mgr, dep) {
							return frameErrorResult("[DISABLED] " + reason), nil
						}
						return frameErrorResult("[DISABLED] " + strings.TrimPrefix(
							vaultFailureText(pluginName, dp.Reason, func(string) bool { return true }),
							fmt.Sprintf("plugin %s is disabled: ", pluginName))), nil
					}
					return frameErrorResult("[DISABLED] " + reason), nil
				}
				return frameErrorResult(fmt.Sprintf(
					"[DISABLED] %s\n\nAfter fixing, run: plugin_reload(name=\"%s\")",
					reason, name,
				)), nil
			}
			if toolOwners != nil {
				if owner := toolOwners.addTool(srv, tool, pluginName, handler); owner != "" {
					log.Printf("WARNING: disabled tool %q from plugin %q skipped: already registered by plugin %q", toolDef.Name, pluginName, owner)
				}
			} else {
				srv.AddTool(tool, handler)
			}
		}
	}
}

func registerManagementTools(deps *serverDeps) {
	srv, mgr, cfg := deps.srv, deps.mgr, deps.cfg
	index, collector := deps.index, deps.collector
	auditor, rateLimiter, framer := deps.auditor, deps.rateLimiter, deps.framer
	toolOwners := deps.toolOwners

	// plugin_list: list all plugins and their status
	srv.AddTool(
		mcp.NewTool("plugin_list",
			mcp.WithDescription("List all plugins and their status (loaded, cold, disabled)"),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var plugins []map[string]any

			// Include plugins with permitted tools or exposed resources.
			// Resources remain available to every profile.
			filter := profile.FilterFromContext(ctx)
			registeredResources := srv.ListResources()

			disabled := mgr.DisabledPlugins()
			for name, manifest := range mgr.Manifests() {
				if filter != nil && !profileAllowsPluginTool(filter, manifest) &&
					!pluginHasRegisteredResource(manifest, mgr, registeredResources) {
					continue
				}

				// Count only the tools this profile permits, so the
				// advertised totals never reveal that gated tools exist
				// (a nil filter permits everything). Consistent with the
				// feature's guarantee that an agent does not discover a
				// tool it cannot call.
				var total, primaryCount, deferredCount int
				for _, t := range manifest.Tools {
					if filter != nil && !filter.IsAllowed(name, t.Name) {
						continue
					}
					total++
					if t.IsPrimary() {
						primaryCount++
					} else {
						deferredCount++
					}
				}

				if dp, ok := disabled[name]; ok {
					plugins = append(plugins, map[string]any{
						"name":   name,
						"status": "disabled",
						"reason": disabledPluginText(name, auditor.ScrubErrorText(dp.Reason), func(dep string) bool {
							if filter == nil {
								return true
							}
							depManifest, ok := mgr.Manifests()[dep]
							if !ok {
								return false
							}
							return profileAllowsPluginTool(filter, depManifest) ||
								pluginHasRegisteredResource(depManifest, mgr, registeredResources)
						}),
						"credential_group": manifest.CredentialGroup,
						"tools":            total,
					})
					continue
				}

				if mgr.IsCold(name) {
					plugins = append(plugins, map[string]any{
						"name":             name,
						"status":           "cold",
						"credential_group": manifest.CredentialGroup,
						"version":          manifest.Version,
						"description":      manifest.Description,
						"execution":        manifest.Execution,
						"tools":            total,
						"primary":          primaryCount,
						"deferred":         deferredCount,
					})
					continue
				}

				plugins = append(plugins, map[string]any{
					"name":        name,
					"version":     manifest.Version,
					"description": manifest.Description,
					"execution":   manifest.Execution,
					"tools":       total,
					"primary":     primaryCount,
					"deferred":    deferredCount,
				})
			}
			// Plugins whose manifest failed to load have no tools,
			// but the operator needs to see why they are missing.
			// A profiled connection cannot call or read anything from
			// them, and the row carries the workdir path and the raw
			// parse error, so omit them whenever a filter is set (the
			// same rule as a loaded plugin with no exposed capability).
			// Operators still see them in the startup log and in
			// 'wtmcpctl plugins list'.
			if filter == nil {
				for name, reason := range mgr.ManifestErrors() {
					plugins = append(plugins, map[string]any{
						"name":   name,
						"status": "invalid",
						"reason": reason,
						"tools":  0,
					})
				}
			}
			data, _ := json.Marshal(plugins)
			return sanitizedTextResult(string(data)), nil
		},
	)

	// plugin_reload: reload a plugin by name (not available in read-only mode)
	if !cfg.ReadOnly {
		srv.AddTool(
			mcp.NewTool("plugin_reload",
				mcp.WithDescription("Reload a plugin by name, re-registering tools and context resources"),
				mcp.WithString("name", mcp.Required(), mcp.Description("Plugin name to reload")),
			),
			func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				name, ok := req.GetArguments()["name"].(string)
				if !ok || name == "" {
					return frameErrorResult("name is required"), nil
				}
				if err := plugin.ValidatePluginName(name); err != nil {
					return frameErrorResult(fmt.Sprintf("invalid plugin name: %v", err)), nil
				}
				if err := ReloadPlugin(ctx, srv, mgr, cfg, name, index, collector, auditor, rateLimiter, framer, toolOwners); err != nil {
					// Cold-plugin reloads are a deliberate no-op, not
					// failures: reply with what actually happened —
					// an affirmative "reloaded" here would steer the
					// model away from the first tool call that
					// actually starts the plugin.
					if errors.Is(err, plugin.ErrPluginCold) {
						return sanitizedTextResult(fmt.Sprintf("plugin %s is cold (lazy start); nothing to reload", name)), nil
					}
					if errors.Is(err, plugin.ErrPluginStarting) {
						return sanitizedTextResult(fmt.Sprintf("plugin %s is still starting, try again shortly", name)), nil
					}
					log.Printf("[server] plugin_reload %s failed: %v", name, err)
					// Never the raw error chain back to the model: vault
					// failure text points the model at this tool, so an
					// unmasked reply would hand it the broker argv, stderr,
					// and host paths right back. Sanitize first, then mask
					// vault failures the same way the dispatch path does.
					msg := mgr.SanitizeError(err.Error())
					if vaultSourceFailure(msg) {
						return frameErrorResult(vaultFailureText(name, msg,
							func(dep string) bool { return profileSeesPlugin(ctx, srv, mgr, dep) })), nil
					}
					return frameErrorResult(auditor.ScrubErrorText(msg)), nil
				}
				return sanitizedTextResult(fmt.Sprintf("plugin %s reloaded", name)), nil
			},
		)
	}

	// tool_stats: show tool usage stats
	if collector != nil {
		registerToolStats(srv, collector)
	}
}

// elicitScrubFields is a tighter set of field patterns for
// elicitation display. Omits broad patterns like "key" and "auth"
// that would redact issue_key, project_key, author, etc.
var elicitScrubFields = []string{
	"password", "passwd", "token", "secret", "credential",
	"api_key", "apikey", "private_key", "bearer",
	"refresh_token", "access_token", "client_secret",
	"session_id", "passcode", "passphrase", "certificate", "jwt",
}

// elicitScrubber redacts sensitive field values from tool parameters
// before showing them in elicitation confirmation messages. Uses
// field-name-only matching (no value heuristics) so users can see
// UUIDs, issue keys, and other non-secret values.
var elicitScrubber = audit.NewFieldScrubber(elicitScrubFields)

// excludedTools is the set of management tools excluded from stats recording.
var excludedTools = map[string]bool{
	"tool_stats":    true,
	"plugin_list":   true,
	"plugin_reload": true,
	"tool_search":   true,
}

// ExcludedTools returns the set of tool names excluded from stats.
func ExcludedTools() map[string]bool { return maps.Clone(excludedTools) }

func registerToolStats(srv *mcpserver.MCPServer, collector *stats.Collector) {
	srv.AddTool(
		mcp.NewTool("tool_stats",
			mcp.WithDescription("Show tool usage stats: call counts, token estimates, durations, schema costs, resource reads"),
			mcp.WithString("group_by",
				mcp.Description("Group results by 'tool' (default) or 'plugin'"),
			),
			mcp.WithBoolean("include_schemas",
				mcp.Description("Include tool schema token costs (default: false)"),
			),
			mcp.WithBoolean("include_resources",
				mcp.Description("Include resource read stats (default: false)"),
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.GetArguments()
			groupBy, _ := args["group_by"].(string)
			includeSchemas, _ := args["include_schemas"].(bool)
			includeResources, _ := args["include_resources"].(bool)

			// Tool stats are scoped to allowed tools. Resource stats follow
			// the registered resources, which profiles do not filter.
			filter := profile.FilterFromContext(ctx)
			// toolVisible drives per-plugin aggregations so their totals never
			// leak usage from tools the caller's profile denies. Nil (no
			// profile) includes every tool.
			var toolVisible func(pluginName, toolName string) bool
			if filter != nil {
				toolVisible = filter.IsAllowed
			}

			result := map[string]any{
				"tokenizer":      collector.TokenizerName(),
				"excluded_tools": excludedToolNames(),
			}

			if groupBy == "plugin" {
				result["calls"] = collector.PluginSummaries(toolVisible)
			} else {
				calls := collector.Summary()
				if filter != nil {
					calls = filterCopy(calls, func(c stats.ToolSummary) bool {
						return filter.IsAllowed(c.PluginName, c.ToolName)
					})
				}
				result["calls"] = calls
			}

			if includeSchemas {
				result["schema_cost"] = collector.SchemaCost(toolVisible)
			}

			var resources []stats.ResourceEntry
			if includeResources {
				resources = collector.ResourceSummary()
				if filter != nil {
					registered := srv.ListResources()
					resources = filterCopy(resources, func(r stats.ResourceEntry) bool {
						_, ok := registered[r.URI]
						return ok
					})
				}
				result["resources"] = resources
			}

			// Tool totals use the caller's allowed tools; resource totals use
			// the visible resource rows assembled above.
			inputTk, outputTk := collector.TotalTokens(toolVisible)
			totals := map[string]any{
				"total_input_tokens":  inputTk,
				"total_output_tokens": outputTk,
				"total_tokens":        inputTk + outputTk,
			}
			if includeSchemas {
				totals["schema_overhead_tokens"] = collector.SchemaCost(toolVisible).TotalSchemaTokens
			}
			if includeResources {
				var resTk, resReads int
				for _, r := range resources {
					resTk += r.ContentTokens
					resReads += r.ReadCount
				}
				totals["resource_tokens"] = resTk
				totals["resource_reads"] = resReads
			}
			result["totals"] = totals

			data, _ := json.Marshal(result)
			return sanitizedTextResult(string(data)), nil
		},
	)
}

func excludedToolNames() []string {
	names := make([]string, 0, len(excludedTools))
	for name := range excludedTools {
		names = append(names, name)
	}
	return names
}

// ReloadPlugin reloads a plugin and re-registers its tools and context
// resources with the MCP server. The mcp-go library automatically sends
// notifications/tools/list_changed and notifications/resources/list_changed
// when tools and resources are added or deleted.
//
// The index is rebuilt to reflect manifest changes, and tool_search is
// re-registered so its CategorySummary stays current.
func ReloadPlugin(ctx context.Context, srv *mcpserver.MCPServer, mgr *plugin.Manager, cfg *config.Config, name string, index *ToolIndex, collector *stats.Collector, auditor *audit.Logger, rateLimiter *ratelimit.Registry, framer *OutputFramer, toolOwners *ToolOwnerMap) error {
	if toolOwners != nil {
		toolOwners.reloadMu.Lock()
		defer toolOwners.reloadMu.Unlock()
	}
	deps := &serverDeps{srv, mgr, cfg, index, collector, auditor, rateLimiter, framer, toolOwners}
	progressive := cfg.Tools.Discovery == "progressive"

	// A rejected manifest is not an unknown plugin: name the load
	// error so the operator knows what to fix.
	if reason, ok := mgr.ManifestErrors()[name]; ok {
		return fmt.Errorf("plugin %s failed to load: %s", name, reason)
	}

	// Collect old tool names, context URIs, and provided resource URIs.
	// Check both loaded plugins (Manifests) and disabled plugins
	// (DisabledPlugins) so that [DISABLED] stub tools are properly
	// removed when a previously disabled plugin is re-enabled.
	var oldToolNames []string
	var oldContextURIs []string
	var oldResourceURIs []string
	if manifest, ok := mgr.Manifests()[name]; ok {
		for _, t := range manifest.Tools {
			oldToolNames = append(oldToolNames, t.Name)
		}
		for _, f := range manifest.ContextFiles {
			oldContextURIs = append(oldContextURIs, pluginctx.ResourceURI(name, f))
		}
		if manifest.ProvidesResources() {
			if handle := mgr.Handle(name); handle != nil {
				for _, r := range handle.InitialResources() {
					oldResourceURIs = append(oldResourceURIs, r.URI)
				}
			}
		}
	} else if dp, ok := mgr.DisabledPlugins()[name]; ok {
		for _, t := range dp.Manifest.Tools {
			oldToolNames = append(oldToolNames, t.Name)
		}
	}

	// Clear stats for this plugin before reload.
	if collector != nil {
		collector.RemovePluginSchemas(name)
		collector.RemovePluginResources(name)
	}

	// Handle-level reload lock is acquired inside mgr.Reload(),
	// after the manager's reloadMu, where it always sees the current handle.

	// Reload the plugin (stops handler, re-reads manifest, restarts)
	if err := mgr.Reload(ctx, name); err != nil {
		return err
	}

	// Remove old context and provided resources.
	if len(oldContextURIs) > 0 {
		srv.DeleteResources(oldContextURIs...)
	}
	if len(oldResourceURIs) > 0 {
		srv.DeleteResources(oldResourceURIs...)
	}

	// Register new tools FIRST — AddTool atomically replaces the handler for
	// existing names, eliminating the "tool not found" window that existed
	// when we deleted before re-registering. Ownership is deliberately NOT
	// purged here: register() overwrites the owner for each surviving tool in
	// place (the collision check permits a tool already owned by the same
	// plugin), and both registration paths record ownership BEFORE AddTool —
	// including for tools that are new in this manifest — so the profile
	// filter never observes an empty plugin name for a callable handler. An
	// empty owner could let a wildcard allow match and bypass a
	// plugin-specific deny during the reload window. Ownership for tools
	// that no longer exist is removed below, in step with deleting their
	// handlers.

	// Re-register tools. Check disabled first — a plugin can be in
	// both m.manifests (discovered) and m.disabled (failed to load),
	// so checking manifests first would skip the disabled branch.
	if dp, ok := mgr.DisabledPlugins()[name]; ok {
		single := map[string]plugin.DisabledPlugin{name: dp}
		registerDisabledPluginTools(srv, mgr, single, progressive, cfg.ReadOnly, auditor, toolOwners)
	} else if manifest, ok := mgr.Manifests()[name]; ok {
		registerPluginTools(deps, manifest)
		registerPluginContextResources(srv, manifest, collector)
		if manifest.ProvidesResources() {
			if handle := mgr.Handle(name); handle != nil {
				registerHandleResources(srv, name, handle, collector)
			}
		}
	}

	// Delete tool names that existed in the old manifest but not the
	// new one. Tools that still exist were already replaced in-place
	// by AddTool above. Collect new tool names from the current state.
	newToolNames := make(map[string]bool)
	if manifest, ok := mgr.Manifests()[name]; ok {
		for _, t := range manifest.Tools {
			newToolNames[t.Name] = true
		}
	} else if dp, ok := mgr.DisabledPlugins()[name]; ok {
		for _, t := range dp.Manifest.Tools {
			newToolNames[t.Name] = true
		}
	}
	var removedTools []string
	for _, oldName := range oldToolNames {
		if !newToolNames[oldName] {
			removedTools = append(removedTools, oldName)
		}
	}
	if len(removedTools) > 0 {
		if toolOwners != nil {
			toolOwners.deleteOwnedTools(srv, name, removedTools...)
		} else {
			srv.DeleteTools(removedTools...)
		}
	}

	// Rebuild tool index and re-register tool_search so the
	// CategorySummary reflects the reloaded manifest.
	rebuildToolSearch(srv, index, mgr, deps.cfg.Security.ToolSearchExcludeWriteEnabled())

	return nil
}

// rebuildToolSearch rebuilds the tool index and re-registers
// tool_search — its CategorySummary is baked into the tool
// description at registration, so any state change that affects
// which tools exist (stubs replacing normal registrations, plugins
// loading or disabling) must refresh both. Shared by the
// cold-start completion path and the startup reconciliation so the
// rebuild logic exists in one place.
func rebuildToolSearch(srv *mcpserver.MCPServer, index *ToolIndex, mgr *plugin.Manager, excludeWrite bool) {
	if index == nil {
		return
	}
	index.Rebuild(mgr)
	srv.DeleteTools("tool_search")
	registerToolSearch(srv, index, excludeWrite)
}

// stubStaleDisabledTools swaps the normal registrations of
// every disabled plugin whose tools are still registered normally.
// A walk that disabled a chain — target and dependents — leaves
// stale normal registrations for every chain member, so the sweep
// covers all disabled entries rather than trusting a single name or
// a per-walk diff (a later walk's failures can strand an earlier
// walk's dependents). Replacing one manifest tool is enough to
// detect a stale plugin: stubs and normal registrations share the
// tool name, and registerDisabledPluginTools rewrites the whole
// plugin's tool set in place.
//
// Caller must hold toolOwners.reloadMu (when toolOwners != nil).
func stubStaleDisabledTools(srv *mcpserver.MCPServer, mgr *plugin.Manager, cfg *config.Config, auditor *audit.Logger, toolOwners *ToolOwnerMap) {
	progressive := cfg.Tools.Discovery == "progressive"
	stale := map[string]plugin.DisabledPlugin{}
	registered := srv.ListTools()
	for name, dp := range mgr.DisabledPlugins() {
		for _, toolDef := range dp.Manifest.Tools {
			st, ok := registered[toolDef.Name]
			if !ok || strings.Contains(st.Tool.Description, "[DISABLED]") {
				continue
			}
			stale[name] = dp
			break
		}
	}
	if len(stale) > 0 {
		registerDisabledPluginTools(srv, mgr, stale, progressive, cfg.ReadOnly, auditor, toolOwners)
		for name := range stale {
			log.Printf("swapped tools for failed plugin %s to [DISABLED] stubs", name)
		}
	}
}

// reconcilePluginRegistrations brings every plugin's registration
// surfaces in sync with manager state after a cold-start flight (or
// any out-of-band change): stubs for disabled plugins, then the
// index and tool_search, rebuilt as one locked reconciliation so a
// concurrent reload cannot interleave and leave a stale stub over
// a freshly loaded plugin.
//
// Caller must hold toolOwners.reloadMu (when toolOwners != nil).
func reconcilePluginRegistrations(deps *serverDeps) {
	stubStaleDisabledTools(deps.srv, deps.mgr, deps.cfg, deps.auditor, deps.toolOwners)
	rebuildToolSearch(deps.srv, deps.index, deps.mgr, deps.cfg.Security.ToolSearchExcludeWriteEnabled())
}

// refreshPluginRegistration is the dispatch-path entry point: it
// reconciles under the same lock the reload paths use, so a cold
// completion cannot interleave with a reload.
func refreshPluginRegistration(deps *serverDeps) {
	if deps.toolOwners != nil {
		deps.toolOwners.reloadMu.Lock()
		defer deps.toolOwners.reloadMu.Unlock()
	}
	reconcilePluginRegistrations(deps)
}

// SwapStartFailedTools replaces normally-registered tools with
// [DISABLED] stubs for plugins that failed during StartPending.
// Tools are registered as normal in New() before StartPending runs;
// this function reconciles the tool list after startup completes.
//
// Call this after mgr.StartPending() returns (or after WaitLoaded).
func SwapStartFailedTools(srv *mcpserver.MCPServer, mgr *plugin.Manager, cfg *config.Config, auditor *audit.Logger, toolOwners *ToolOwnerMap) {
	if toolOwners != nil {
		toolOwners.reloadMu.Lock()
		defer toolOwners.reloadMu.Unlock()
	}
	stubStaleDisabledTools(srv, mgr, cfg, auditor, toolOwners)
}

// ReconcileStartupRegistrations performs the post-StartPending
// reconciliation as one locked operation: [DISABLED] stub swaps,
// plugin resource registration, and the tool index/tool_search
// rebuild. A cold-start completion cannot interleave with it and
// republish stale state.
func ReconcileStartupRegistrations(srv *mcpserver.MCPServer, mgr *plugin.Manager, cfg *config.Config, index *ToolIndex, collector *stats.Collector, auditor *audit.Logger, toolOwners *ToolOwnerMap) {
	if toolOwners != nil {
		toolOwners.reloadMu.Lock()
		defer toolOwners.reloadMu.Unlock()
	}
	stubStaleDisabledTools(srv, mgr, cfg, auditor, toolOwners)
	RegisterPluginResources(srv, mgr, collector)
	rebuildToolSearch(srv, index, mgr, cfg.Security.ToolSearchExcludeWriteEnabled())
}

func registerContextResources(srv *mcpserver.MCPServer, mgr *plugin.Manager, collector *stats.Collector) {
	for _, manifest := range mgr.Manifests() {
		registerPluginContextResources(srv, manifest, collector)
	}
}

func registerPluginContextResources(srv *mcpserver.MCPServer, manifest *plugin.Manifest, collector *stats.Collector) {
	plugName := manifest.Name
	for _, ctxFile := range manifest.ContextFiles {
		uri := pluginctx.ResourceURI(plugName, ctxFile)
		dir := manifest.Dir
		file := ctxFile
		srv.AddResource(
			mcp.NewResource(uri, plugName+" context: "+file,
				mcp.WithResourceDescription(fmt.Sprintf("Context instructions for %s plugin", plugName)),
				mcp.WithMIMEType("text/markdown"),
			),
			func(_ context.Context, _ mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				content, err := pluginctx.LoadFile(dir, file)
				if err != nil {
					return nil, err
				}
				if collector != nil {
					collector.RecordResourceRead(uri, plugName, "context", content)
				}
				return []mcp.ResourceContents{
					mcp.TextResourceContents{
						URI:      uri,
						MIMEType: "text/markdown",
						Text:     content,
					},
				}, nil
			},
		)
	}
}

func registerSessionResource(srv *mcpserver.MCPServer, mgr *plugin.Manager, collector *stats.Collector) {
	sd := mgr.SessionDir()
	if sd == "" {
		return
	}
	const uri = "wtmcp://server/session"
	srv.AddResource(
		mcp.NewResource(uri, "Session directory info",
			mcp.WithResourceDescription("Session directory, output paths, and file_path resolution"),
			mcp.WithMIMEType("text/plain"),
		),
		func(_ context.Context, _ mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			var b strings.Builder
			fmt.Fprintf(&b, "Session directory: %s\n\n", sd)
			fmt.Fprintf(&b, "Tools that accept a file_path parameter resolve relative paths against this directory.\n")
			fmt.Fprintf(&b, "Output files are written under: %s/.wtmcp-data/<plugin-name>/\n\n", sd)
			fmt.Fprintf(&b, "Per-plugin output directories:\n")
			names := mgr.LoadedPlugins()
			sort.Strings(names)
			for _, name := range names {
				fmt.Fprintf(&b, "  %s: %s/.wtmcp-data/%s/\n", name, sd, name)
			}
			content := b.String()
			if collector != nil {
				collector.RecordResourceRead(uri, "server", "session", content)
			}
			return []mcp.ResourceContents{
				mcp.TextResourceContents{
					URI:      uri,
					MIMEType: "text/plain",
					Text:     content,
				},
			}, nil
		},
	)
}

// processToolActions handles side effects declared in tool results.
func processToolActions(ctx context.Context, srv *mcpserver.MCPServer, mgr *plugin.Manager, pluginName string, actions []protocol.Action, collector *stats.Collector) {
	for _, action := range actions {
		switch action.Type {
		case "invalidate_resources":
			invalidatePluginResources(ctx, srv, mgr, pluginName, collector)
		default:
			log.Printf("[%s] unknown tool action: %s", pluginName, action.Type)
		}
	}
}

// invalidatePluginResources re-queries a resource provider and updates
// MCP registrations by diffing old vs new resource URIs.
func invalidatePluginResources(ctx context.Context, srv *mcpserver.MCPServer, mgr *plugin.Manager, pluginName string, collector *stats.Collector) {
	manifest, ok := mgr.Manifests()[pluginName]
	if !ok || !manifest.ProvidesResources() {
		return
	}
	handle := mgr.Handle(pluginName)
	if handle == nil {
		return
	}

	oldResources := handle.InitialResources()
	oldURIs := make(map[string]bool, len(oldResources))
	for _, r := range oldResources {
		oldURIs[r.URI] = true
	}

	newResources, err := handle.ListResources(ctx)
	if err != nil {
		log.Printf("[%s] invalidate_resources failed: %v", pluginName, err)
		return
	}
	handle.SetResources(newResources)

	newURIs := make(map[string]bool, len(newResources))
	for _, r := range newResources {
		newURIs[r.URI] = true
	}
	var toRemove []string
	for uri := range oldURIs {
		if !newURIs[uri] {
			toRemove = append(toRemove, uri)
		}
	}
	if len(toRemove) > 0 {
		srv.DeleteResources(toRemove...)
	}

	registerHandleResources(srv, pluginName, handle, collector)

	log.Printf("[%s] invalidate_resources: %d resources (%d removed)",
		pluginName, len(newResources), len(toRemove))
}

// RegisterPluginResources registers resources from plugins that
// declare provides.resources: true. Called both during initial server
// setup and after background plugin loading completes.
func RegisterPluginResources(srv *mcpserver.MCPServer, mgr *plugin.Manager, collector *stats.Collector) {
	for name, manifest := range mgr.Manifests() {
		if !manifest.ProvidesResources() {
			continue
		}
		handle := mgr.Handle(name)
		if handle == nil {
			continue
		}
		registerHandleResources(srv, name, handle, collector)
	}
}

func registerHandleResources(srv *mcpserver.MCPServer, pluginName string, handle *plugin.Handle, collector *stats.Collector) {
	for _, res := range handle.InitialResources() {
		uri := res.URI
		if !isValidResourceURI(uri, pluginName) {
			log.Printf("WARNING: [%s] resource URI %q does not use wtmcp://%s/ prefix", pluginName, uri, pluginName)
		}
		mimeType := res.MIMEType
		if mimeType == "" {
			mimeType = "text/plain"
		}
		srv.AddResource(
			mcp.NewResource(uri, res.Name,
				mcp.WithResourceDescription(res.Description),
				mcp.WithMIMEType(mimeType),
			),
			func(ctx context.Context, _ mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				content, actualMIME, err := handle.ReadResource(ctx, uri)
				if err != nil {
					return nil, fmt.Errorf("read resource %s: %w", uri, err)
				}
				if collector != nil {
					collector.RecordResourceRead(uri, pluginName, "provided", content)
				}
				return []mcp.ResourceContents{
					mcp.TextResourceContents{
						URI:      uri,
						MIMEType: actualMIME,
						Text:     content,
					},
				}, nil
			},
		)
	}
}

// isValidResourceURI checks whether a plugin-provided resource URI
// uses the expected namespace prefix. Currently warning-only; will
// be enforced in a future release.
func isValidResourceURI(uri, pluginName string) bool {
	return strings.HasPrefix(uri, "wtmcp://plugin/"+pluginName+"/") ||
		strings.HasPrefix(uri, "wtmcp://"+pluginName+"/")
}

// truncateUTF8 truncates s to at most maxLen bytes on a valid
// UTF-8 boundary. May return "" if maxLen is smaller than the
// first rune's byte length (cannot split a multi-byte rune).
func truncateUTF8(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if maxLen >= len(s) {
		return s
	}
	for maxLen > 0 && !utf8.RuneStart(s[maxLen]) {
		maxLen--
	}
	return s[:maxLen]
}

// isPluginError checks if the error wraps a protocol.Error.
func isPluginError(err error, target **protocol.Error) bool {
	return errors.As(err, target)
}
