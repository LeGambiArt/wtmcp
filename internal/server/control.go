package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/audit"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/ratelimit"
	"github.com/LeGambiArt/wtmcp/internal/stats"
)

// ControlWatcher monitors a control directory for external reload commands.
// External tools write command files to {workdir}/control/commands/ and
// results appear in {workdir}/control/results/.
type ControlWatcher struct {
	commandsDir string
	resultsDir  string
	pidFile     string
	infoFile    string
	srv         *mcpserver.MCPServer
	mgr         *plugin.Manager
	cfg         *config.Config
	index       *ToolIndex
	collector   *stats.Collector
	auditor     *audit.Logger
	rateLimiter *ratelimit.Registry
	framer      *OutputFramer
	toolOwners  *ToolOwnerMap
	listenURL   string
	stop        chan struct{}
	done        chan struct{}
	started     atomic.Bool
}

// NewControlWatcher creates a control watcher for the given workdir.
func NewControlWatcher(workdir string, srv *mcpserver.MCPServer, mgr *plugin.Manager, cfg *config.Config, index *ToolIndex, collector *stats.Collector, auditor *audit.Logger, rateLimiter *ratelimit.Registry, framer *OutputFramer, toolOwners *ToolOwnerMap, listenURL string) *ControlWatcher {
	controlDir := filepath.Join(workdir, "control")
	return &ControlWatcher{
		commandsDir: filepath.Join(controlDir, "commands"),
		resultsDir:  filepath.Join(controlDir, "results"),
		pidFile:     filepath.Join(controlDir, "mcp.pid"),
		infoFile:    filepath.Join(controlDir, "mcp.info"),
		srv:         srv,
		mgr:         mgr,
		cfg:         cfg,
		index:       index,
		collector:   collector,
		auditor:     auditor,
		rateLimiter: rateLimiter,
		framer:      framer,
		toolOwners:  toolOwners,
		listenURL:   listenURL,
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
}

// Start creates the control directories, writes the PID file,
// and begins polling for command files.
func (w *ControlWatcher) Start() error {
	for _, dir := range []string{w.commandsDir, w.resultsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create control dir: %w", err)
		}
	}

	if err := w.writePIDFile(); err != nil {
		return fmt.Errorf("write pid file: %w", err)
	}

	go w.pollLoop()
	w.started.Store(true)
	log.Printf("control watcher started: %s", w.commandsDir)
	return nil
}

// Stop stops the polling loop and cleans up the PID file.
func (w *ControlWatcher) Stop() {
	if !w.started.Load() {
		return
	}
	close(w.stop)
	<-w.done
	_ = os.Remove(w.pidFile)
	_ = os.Remove(w.infoFile)
	log.Println("control watcher stopped")
}

func (w *ControlWatcher) pollLoop() {
	defer close(w.done)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			w.processCommands()
		}
	}
}

func (w *ControlWatcher) processCommands() {
	entries, err := os.ReadDir(w.commandsDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		w.processCommand(entry.Name())
	}
}

var validCommandName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (w *ControlWatcher) processCommand(filename string) {
	commandPath := filepath.Join(w.commandsDir, filename)
	commandName := strings.TrimSuffix(filename, filepath.Ext(filename))

	if !validCommandName.MatchString(commandName) {
		log.Printf("control: ignoring invalid command filename %q", filename)
		_ = os.Remove(commandPath)
		return
	}

	result := map[string]any{
		"command":   commandName,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	// Parse command: "action-plugin" or just "action"
	action, pluginName := parseCommand(commandName)

	ctx := context.Background()

	switch action {
	case "reload":
		if w.cfg.ReadOnly {
			result["status"] = "error"
			result["error"] = "reload is not available in read-only mode"
			break
		}
		switch pluginName {
		case "all", "":
			result["status"] = "success"
			var reloaded []string
			var skipped []string
			for name := range w.mgr.Manifests() {
				if err := ReloadPlugin(ctx, w.srv, w.mgr, w.cfg, name, w.index, w.collector, w.auditor, w.rateLimiter, w.framer, w.toolOwners); err != nil {
					// Cold plugins are a deliberate no-op under lazy
					// start, not reload failures: counting them as
					// errors would degrade every `reload all` to
					// partial while any plugin is still cold. A
					// start in flight is reported as its own state,
					// the same way the plugin_reload tool reply
					// distinguishes it.
					if errors.Is(err, plugin.ErrPluginCold) {
						skipped = append(skipped, name)
						w.auditor.ControlAction(ctx, "reload", name, "skipped", "cold")
						continue
					}
					if errors.Is(err, plugin.ErrPluginStarting) {
						skipped = append(skipped, name)
						w.auditor.ControlAction(ctx, "reload", name, "skipped", "starting")
						continue
					}
					// Control result files are read by operator
					// tooling, not only the server log: vault source
					// failures get the same masked text as the
					// plugin_reload tool reply, so the broker argv,
					// stderr tails, and host paths stay out of the
					// result file. The audit entry keeps the
					// verbatim reason — it IS the server log.
					msg := w.mgr.SanitizeError(err.Error())
					if vaultSourceFailure(msg) {
						msg = vaultFailureText(name, msg)
					} else {
						msg = w.auditor.ScrubErrorText(msg)
					}
					result["status"] = "partial"
					result["error"] = fmt.Sprintf("failed to reload %s: %s", name, msg)
					w.auditor.ControlAction(ctx, "reload", name, "error", err.Error())
				} else {
					reloaded = append(reloaded, name)
					w.auditor.ControlAction(ctx, "reload", name, "success", "")
				}
			}
			result["reloaded"] = reloaded
			if len(skipped) > 0 {
				result["skipped"] = skipped
			}
		default:
			if err := plugin.ValidatePluginName(pluginName); err != nil {
				result["status"] = "error"
				result["error"] = fmt.Sprintf("invalid plugin name: %v", err)
				break
			}
			if err := ReloadPlugin(ctx, w.srv, w.mgr, w.cfg, pluginName, w.index, w.collector, w.auditor, w.rateLimiter, w.framer, w.toolOwners); err != nil {
				if errors.Is(err, plugin.ErrPluginCold) {
					result["status"] = "success"
					result["plugin"] = pluginName
					result["note"] = "plugin is cold (lazy start); nothing to reload"
					w.auditor.ControlAction(ctx, "reload", pluginName, "skipped", "cold")
					break
				}
				if errors.Is(err, plugin.ErrPluginStarting) {
					result["status"] = "success"
					result["plugin"] = pluginName
					result["note"] = "plugin is still starting, try again shortly"
					w.auditor.ControlAction(ctx, "reload", pluginName, "skipped", "starting")
					break
				}
				// Same masking as the reload-all branch: the result
				// file never carries the raw vault failure chain.
				msg := w.mgr.SanitizeError(err.Error())
				if vaultSourceFailure(msg) {
					msg = vaultFailureText(pluginName, msg)
				} else {
					msg = w.auditor.ScrubErrorText(msg)
				}
				result["status"] = "error"
				result["error"] = msg
				w.auditor.ControlAction(ctx, "reload", pluginName, "error", err.Error())
			} else {
				result["status"] = "success"
				result["plugin"] = pluginName
				w.auditor.ControlAction(ctx, "reload", pluginName, "success", "")
			}
		}

	case "list":
		var plugins []string
		for name := range w.mgr.Manifests() {
			plugins = append(plugins, name)
		}
		result["status"] = "success"
		result["plugins"] = plugins

	default:
		result["status"] = "error"
		result["error"] = fmt.Sprintf("unknown command: %s", action)
	}

	// Write result
	resultData, _ := json.MarshalIndent(result, "", "  ")
	resultPath := filepath.Join(w.resultsDir, filepath.Base(commandName)+".json")
	_ = os.WriteFile(resultPath, resultData, 0o600)

	// Remove command file
	_ = os.Remove(commandPath)

	log.Printf("control: processed %s (status: %s)", commandName, result["status"])
}

func parseCommand(name string) (action, pluginName string) {
	idx := strings.IndexByte(name, '-')
	if idx < 0 {
		return name, ""
	}
	return name[:idx], name[idx+1:]
}

func (w *ControlWatcher) writePIDFile() error {
	if err := os.WriteFile(w.pidFile, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		return err
	}

	info := map[string]any{
		"pid":        os.Getpid(),
		"started_at": time.Now().UTC().Format(time.RFC3339),
		"plugins":    len(w.mgr.Manifests()),
		"listen_url": w.listenURL,
	}
	data, _ := json.MarshalIndent(info, "", "  ")
	return os.WriteFile(w.infoFile, data, 0o600)
}
