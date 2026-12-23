package plugin

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/LeGambiArt/wtmcp/internal/config"
)

// DiscoveryOptions configures plugin discovery behavior.
type DiscoveryOptions struct {
	ConfigPath          string // Optional config file path
	WorkdirOverride     string // Optional workdir override
	SkipConfigFiltering bool   // If true, ignore plugins.enabled and plugins.disabled during discovery
	EagerEnv            bool   // If true, decrypt env groups even with plugins.lazy_start (check --decrypt)
}

// DiscoveryResult contains the results of plugin discovery.
type DiscoveryResult struct {
	Workdir       string
	ConfigPath    string // Resolved config file path (for write-back)
	Config        *config.Config
	EnvDir        string // Resolved env.d directory path
	EnvGroups     map[string]map[string]string
	EnvErrors     map[string]string
	EnvDirError   string // env.d directory-level error, if any
	Manager       *Manager
	VaultResolver func(vaultID string) ([]byte, error)
	VaultCloser   *config.VaultPasswordCloser
	// LazyStart reports that env groups were intentionally not
	// loaded (plugins.lazy_start and no eager-env override): an
	// empty EnvGroups here means "cold", not "no credentials".
	LazyStart bool
}

// Close releases resources held by the discovery result,
// including zeroing cached vault passwords.
func (r *DiscoveryResult) Close() {
	if r.VaultCloser != nil {
		_ = r.VaultCloser.Close()
	}
}

// Discover performs plugin discovery without loading plugins.
// This is the common discovery logic used by CLI tools and the check command.
// For the main server runtime, use the full initialization in run().
func Discover(opts DiscoveryOptions) (*DiscoveryResult, error) {
	// Resolve workdir
	workdir := config.WorkDir()
	if opts.WorkdirOverride != "" {
		workdir = opts.WorkdirOverride
	}

	// Resolve config path (same defaulting logic as config.Load)
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(workdir, "config.yaml")
	}

	// Load config first so we can use cfg.EnvDir.
	cfg, err := config.Load(opts.ConfigPath, workdir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	// Load scoped env.d groups (not into process env). With lazy
	// start, no bulk decryption: groups load per-plugin on first
	// use (Manager.StartCold) so check/discovery never costs the
	// vault unlock ceremony.
	envDir := config.ResolveEnvDir(cfg, workdir)
	resolve, vaultCloser := config.ResolveVaultPassword(cfg)
	envOpts := config.EnvLoadOptions{
		VaultPassword: resolve,
	}
	var envGroups config.EnvGroups
	var envErrors map[string]string
	var envDirError string
	if cfg.Plugins.LazyStart && !opts.EagerEnv {
		envGroups = make(config.EnvGroups)
		envErrors = make(map[string]string)
		// No-ceremony checks still run: the env.d directory
		// permission gate needs no vault password, and hiding it
		// made plain `check` report a clean bill of health for a
		// world-readable env.d — the exact misconfiguration the
		// gate exists to catch.
		if info, statErr := os.Stat(envDir); statErr == nil {
			if permErr := config.CheckPermissions(envDir, info); permErr != nil {
				envDirError = permErr.Error()
			}
		} else if !os.IsNotExist(statErr) {
			envDirError = statErr.Error()
		}
		if envDirError != "" {
			log.Printf("WARNING: env.d directory error: %s", envDirError)
		}
	} else {
		envResult, err := config.LoadEnvGroups(envDir, envOpts)
		if err != nil {
			_ = vaultCloser.Close() // best-effort cleanup on error path
			return nil, fmt.Errorf("load env: %w", err)
		}
		envGroups = envResult.Groups
		envErrors = envResult.Errors
		envDirError = envResult.DirError
		if envResult.DirError != "" {
			log.Printf("WARNING: env.d directory error: %s", envResult.DirError)
		}
	}

	// When SkipConfigFiltering is set, temporarily clear the enabled
	// and disabled lists so all plugins end up in Manifests(). Restore
	// after discovery so the config is available to the caller.
	var savedDisabled, savedEnabled []string
	if opts.SkipConfigFiltering {
		savedDisabled = cfg.Plugins.Disabled
		savedEnabled = cfg.Plugins.Enabled
		cfg.Plugins.Disabled = nil
		cfg.Plugins.Enabled = nil
	}

	// Create manager with nil dependencies (discovery only)
	mgr := NewManager(nil, nil, nil, cfg, envGroups, envErrors, envDirError, workdir, envDir, envOpts, "")

	// Discover plugins (without loading/starting them)
	if err := mgr.Discover(cfg.PluginDirs, cfg.UserPluginDir); err != nil {
		_ = vaultCloser.Close() // best-effort cleanup on error path
		return nil, fmt.Errorf("plugin discovery: %w", err)
	}

	if opts.SkipConfigFiltering {
		cfg.Plugins.Disabled = savedDisabled
		cfg.Plugins.Enabled = savedEnabled
	}

	return &DiscoveryResult{
		Workdir:     workdir,
		ConfigPath:  cfgPath,
		Config:      cfg,
		EnvDir:      envDir,
		EnvGroups:   envGroups,
		EnvErrors:   envErrors,
		EnvDirError: envDirError,
		// Report "cold" only when env groups were actually left
		// unloaded: check --decrypt (EagerEnv) loads them despite
		// plugins.lazy_start, so the diagnostics must not claim they
		// decrypt on first use.
		LazyStart:     cfg.Plugins.LazyStart && !opts.EagerEnv,
		Manager:       mgr,
		VaultResolver: resolve,
		VaultCloser:   vaultCloser,
	}, nil
}
