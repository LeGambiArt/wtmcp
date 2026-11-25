// Package config handles core configuration loading and environment
// variable resolution for wtmcp.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// AppName is used for FHS paths (/usr/share/<AppName>/plugins,
// /usr/libexec/<AppName>/plugins, etc.).
const AppName = "wtmcp"

// Config holds the core server configuration.
type Config struct {
	PluginDirs     []string        `yaml:"plugin_dirs"`
	CredentialsDir string          `yaml:"credentials_dir"`
	LogFile        string          `yaml:"log_file"`
	EnvDir         string          `yaml:"env_dir"`
	UserPluginDir  string          `yaml:"-"` // set internally, not from config file
	ReadOnly       bool            `yaml:"read_only"`
	HTTP           HTTPConfig      `yaml:"http"`
	Cache          CacheConfig     `yaml:"cache"`
	Plugins        PluginsConfig   `yaml:"plugins"`
	Output         OutputConfig    `yaml:"output"`
	Tools          ToolsConfig     `yaml:"tools"`
	Stats          StatsConfig     `yaml:"stats"`
	Security       SecurityConfig  `yaml:"security"`
	Audit          AuditConfig     `yaml:"audit"`
	Sandbox        SandboxConfig   `yaml:"sandbox"`
	Providers      ProvidersConfig `yaml:"providers"`
	Secrets        SecretsConfig   `yaml:"secrets"`
	Server         ServerConfig    `yaml:"server"`
	Profiles       ProfilesConfig  `yaml:"profiles"`

	// Warnings collects the non-fatal problems Load found in the config
	// file. Load also logs each one; callers that discard log output
	// (wtmcpctl without --verbose) can report them from here instead.
	Warnings []string `yaml:"-"`

	// UnknownKeys lists the top-level keys of the config file that wtmcp
	// does not recognize (sorted). Load warns about each one; callers use
	// the list to spot e.g. a misspelled "profiles:" heading.
	UnknownKeys []string `yaml:"-"`
}

// ProfilesConfig holds global profile settings from config.yaml.
// Profile definitions and rules are loaded from profiles.d/*.yaml.
type ProfilesConfig struct {
	Dir     string `yaml:"dir"`     // override profiles.d directory
	Default string `yaml:"default"` // fallback profile name
}

// HTTPConfig controls the HTTP proxy behavior.
type HTTPConfig struct {
	Timeout   time.Duration   `yaml:"timeout"`
	Retries   RetryConfig     `yaml:"retries"`
	RateLimit RateLimitConfig `yaml:"rate_limit"`
}

// RetryConfig controls retry behavior for HTTP requests.
type RetryConfig struct {
	Max     int    `yaml:"max"`
	Backoff string `yaml:"backoff"`
	RetryOn []int  `yaml:"retry_on"`
}

// RateLimitConfig controls request rate limiting.
// Rates use the format "<number>/<unit>" where unit is s, m, or h.
// Example: "60/m" = 60 requests per minute.
type RateLimitConfig struct {
	Global    string            `yaml:"global"`
	Default   string            `yaml:"default"`
	PerPlugin map[string]string `yaml:"per_plugin"`
	PerDomain map[string]string `yaml:"per_domain"`
}

const (
	defaultRateLimit = "120/m"
	globalRateLimit  = "600/m"

	// Google Workspace APIs support higher per-user rate limits than
	// our conservative default.  Docs allows 300 reads/min and
	// 60 writes/min; Drive and Gmail use quota-unit accounting that
	// maps to well over 300 raw requests/min.  Setting 300/m keeps
	// us within the lowest Google per-user limit (Docs reads) while
	// avoiding unnecessary self-throttling.
	googleAPIRateLimit = "300/m"
)

// googleAPIDomains lists the API domains served by Google Workspace
// plugins.  Each gets googleAPIRateLimit as its default per-domain
// rate limit.
var googleAPIDomains = []string{
	"docs.googleapis.com",
	"www.googleapis.com",
	"gmail.googleapis.com",
}

func defaultPerDomainRateLimits() map[string]string {
	m := make(map[string]string, len(googleAPIDomains))
	for _, d := range googleAPIDomains {
		m[d] = googleAPIRateLimit
	}
	return m
}

// CacheConfig controls the cache backend.
type CacheConfig struct {
	Backend             string        `yaml:"backend"`
	Dir                 string        `yaml:"dir"`
	MaxEntriesPerPlugin int           `yaml:"max_entries_per_plugin"`
	MaxEntrySize        int64         `yaml:"max_entry_size"`
	Eviction            string        `yaml:"eviction"`
	CleanupInterval     time.Duration `yaml:"cleanup_interval"`
}

// PluginsConfig controls plugin process management.
type PluginsConfig struct {
	MaxMessageSize    int64         `yaml:"max_message_size"`
	ToolCallTimeout   time.Duration `yaml:"tool_call_timeout"`
	InitTimeout       time.Duration `yaml:"init_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
	ShutdownKillAfter time.Duration `yaml:"shutdown_kill_after"`
	UserPlugins       bool          `yaml:"user_plugins"`
	Disabled          []string      `yaml:"disabled"`
	Enabled           []string      `yaml:"enabled"`
	// LazyStart defers both env.d decryption and plugin process
	// start to the first tool call that needs the plugin. Plugins
	// stay "cold" (manifest only — tools still list from
	// plugin.yaml) until first use. Designed for hardware-token
	// vault password brokers where eager decryption costs an
	// unlock ceremony per startup for credentials the session may
	// never use. Auth-providing plugins still load eagerly.
	LazyStart bool `yaml:"lazy_start"`
}

// OutputConfig controls tool result encoding.
type OutputConfig struct {
	Format       string `yaml:"format"`
	ToonFallback bool   `yaml:"toon_fallback"`
}

// ToolsConfig controls progressive tool discovery.
type ToolsConfig struct {
	// Discovery mode: "full" registers all tools normally;
	// "progressive" marks non-primary tools with defer_loading.
	Discovery string `yaml:"discovery"`
	// MaxOutputSize truncates tool output text before framing.
	// Protects LLM context windows from oversized responses.
	// Default: 524288 (512KB). Set to 0 to disable.
	MaxOutputSize int `yaml:"max_output_size"`
}

// StatsConfig controls tool usage stats collection.
type StatsConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Tokenizer     string `yaml:"tokenizer"`
	LogCalls      bool   `yaml:"log_calls"`
	Persist       bool   `yaml:"persist"`
	RetentionDays int    `yaml:"retention_days"`
}

// SecurityConfig controls prompt injection defense features.
type SecurityConfig struct {
	TagToolOutput          *bool `yaml:"tag_tool_output"`
	Elicitation            *bool `yaml:"elicitation"`
	ElicitationStrict      *bool `yaml:"elicitation_strict"`
	SanitizeContent        *bool `yaml:"sanitize_content"`
	ToolSearchExcludeWrite *bool `yaml:"tool_search_exclude_write"`
}

// ToolSearchExcludeWriteEnabled returns whether tool_search should
// exclude write tools from results (default: false).
func (s SecurityConfig) ToolSearchExcludeWriteEnabled() bool {
	if s.ToolSearchExcludeWrite == nil {
		return false
	}
	return *s.ToolSearchExcludeWrite
}

// TagToolOutputEnabled returns whether tool output tagging is enabled
// (default: true when not explicitly set).
func (s SecurityConfig) TagToolOutputEnabled() bool {
	if s.TagToolOutput == nil {
		return true
	}
	return *s.TagToolOutput
}

// SanitizeContentEnabled returns whether tool output content
// sanitization is enabled (default: true when not explicitly set).
func (s SecurityConfig) SanitizeContentEnabled() bool {
	if s.SanitizeContent == nil {
		return true
	}
	return *s.SanitizeContent
}

// ElicitationEnabled returns whether write tool confirmation prompts
// are enabled (default: true when not explicitly set).
func (s SecurityConfig) ElicitationEnabled() bool {
	if s.Elicitation == nil {
		return true
	}
	return *s.Elicitation
}

// ElicitationStrictEnabled returns whether write tools should be
// blocked when the MCP client does not support elicitation
// (default: true -- block execution).
func (s SecurityConfig) ElicitationStrictEnabled() bool {
	if s.ElicitationStrict == nil {
		return true
	}
	return *s.ElicitationStrict
}

// AuditConfig controls security audit logging.
type AuditConfig struct {
	LogFile     string   `yaml:"log_file"`
	Stdout      bool     `yaml:"stdout"`
	ScrubFields []string `yaml:"scrub_fields"`
	FullParams  bool     `yaml:"full_params"`
	MaxSizeMB   int      `yaml:"max_size_mb"`
	MaxBackups  int      `yaml:"max_backups"`
	MaxAgeDays  int      `yaml:"max_age_days"`
}

// SandboxConfig controls plugin process sandboxing via arapuca.
// Sandbox is always active when the binary is built with libarapuca
// (the default). Resource limits can be tuned globally or per-plugin.
type SandboxConfig struct {
	Defaults SandboxResourceLimits            `yaml:"defaults"`
	Plugins  map[string]SandboxResourceLimits `yaml:"plugins"`
}

// SandboxResourceLimits defines resource caps for sandboxed plugins.
type SandboxResourceLimits struct {
	MaxMemoryMB   uint64 `yaml:"max_memory_mb"`
	MaxCPUPct     uint32 `yaml:"max_cpu_pct"`
	MaxPIDs       uint32 `yaml:"max_pids"`
	MaxFileSizeMB uint64 `yaml:"max_file_size_mb"`
}

// Transport values for ServerConfig.Transport.
const (
	TransportStdio          = "stdio"
	TransportStreamableHTTP = "streamable-http"
)

// ServerConfig controls the MCP transport layer.
type ServerConfig struct {
	Transport string           `yaml:"transport"`
	Host      string           `yaml:"host"`
	Port      int              `yaml:"port"`
	TLS       *ServerTLSConfig `yaml:"tls"`
}

// Client authentication modes for ServerTLSConfig.ClientAuth.
const (
	ClientAuthRequire = "require"
	ClientAuthRequest = "request"
	ClientAuthNone    = "none"
)

// ServerTLSConfig configures TLS (and optional mTLS client auth) for
// the streamable-http transport.
type ServerTLSConfig struct {
	CertFile   string `yaml:"cert_file"`
	KeyFile    string `yaml:"key_file"`
	CAFile     string `yaml:"ca_file"`
	ClientAuth string `yaml:"client_auth"` // require, request, none
}

// Validate checks that ServerConfig fields are within valid ranges.
func (s *ServerConfig) Validate() error {
	if s.Transport != TransportStdio && s.Transport != TransportStreamableHTTP {
		return fmt.Errorf("server.transport must be '%s' or '%s', got %q", TransportStdio, TransportStreamableHTTP, s.Transport)
	}
	if s.Port < 1 || s.Port > 65535 {
		return fmt.Errorf("server.port must be 1-65535, got %d", s.Port)
	}
	if s.Transport == TransportStreamableHTTP && s.Host == "" {
		return fmt.Errorf("server.host must not be empty when transport is %s", TransportStreamableHTTP)
	}
	if s.TLS != nil {
		if err := s.TLS.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks that ServerTLSConfig fields are internally consistent.
func (t *ServerTLSConfig) Validate() error {
	if (t.CertFile == "") != (t.KeyFile == "") {
		return fmt.Errorf("server.tls: cert_file and key_file must both be set")
	}
	switch t.ClientAuth {
	case "", ClientAuthNone, ClientAuthRequest, ClientAuthRequire:
	default:
		return fmt.Errorf("server.tls.client_auth must be one of %q, %q, %q, got %q",
			ClientAuthRequire, ClientAuthRequest, ClientAuthNone, t.ClientAuth)
	}
	if t.ClientAuth == ClientAuthRequire || t.ClientAuth == ClientAuthRequest {
		if t.CAFile == "" {
			return fmt.Errorf("server.tls.ca_file is required when client_auth is %q", t.ClientAuth)
		}
		// Client authentication is only exercised over TLS. Without a
		// server cert the transport silently serves plaintext HTTP
		// (see transport.listenHTTP), so client certs are never
		// requested or verified — a fail-open trap. Require the cert so
		// the misconfiguration fails at startup instead.
		if t.CertFile == "" {
			return fmt.Errorf("server.tls.cert_file and key_file are required when client_auth is %q", t.ClientAuth)
		}
	}
	return nil
}

// ProvidersConfig controls which auth providers are active.
type ProvidersConfig struct {
	Disabled []string `yaml:"disabled"`
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		PluginDirs: []string{},
		HTTP: HTTPConfig{
			Timeout: 45 * time.Second,
			Retries: RetryConfig{
				Max:     3,
				Backoff: "exponential",
				RetryOn: []int{500, 502, 503, 504},
			},
			RateLimit: RateLimitConfig{
				Default:   defaultRateLimit,
				Global:    globalRateLimit,
				PerDomain: defaultPerDomainRateLimits(),
			},
		},
		Cache: CacheConfig{
			Backend:             "memory",
			MaxEntriesPerPlugin: 10000,
			MaxEntrySize:        1024 * 1024, // 1MB
			Eviction:            "lru",
			CleanupInterval:     60 * time.Second,
		},
		Plugins: PluginsConfig{
			MaxMessageSize:    10 * 1024 * 1024, // 10MB
			ToolCallTimeout:   60 * time.Second,
			InitTimeout:       30 * time.Second,
			ShutdownTimeout:   10 * time.Second,
			ShutdownKillAfter: 5 * time.Second,
		},
		Output: OutputConfig{
			Format:       "toon",
			ToonFallback: true,
		},
		Tools: ToolsConfig{
			Discovery:     "progressive",
			MaxOutputSize: 512 * 1024, // 512KB
		},
		Stats: StatsConfig{
			Enabled:       true,
			Tokenizer:     "chars",
			Persist:       true,
			RetentionDays: 90,
		},
		Sandbox: SandboxConfig{
			Defaults: SandboxResourceLimits{
				MaxMemoryMB:   512,
				MaxCPUPct:     100,
				MaxPIDs:       64,
				MaxFileSizeMB: 100,
			},
		},
		Server: ServerConfig{
			Transport: TransportStdio,
			Host:      "localhost",
			Port:      8080,
		},
	}
}

// Load reads a config file and merges with defaults. If configPath is empty,
// uses workdir/config.yaml. After loading, applies workdir-based defaults
// for any paths not explicitly set in the config file.
func Load(configPath, workdir string) (*Config, error) {
	cfg := DefaultConfig()

	if configPath == "" {
		configPath = filepath.Join(workdir, "config.yaml")
	}

	data, err := os.ReadFile(configPath) //nolint:gosec // config file path from user
	if err != nil {
		if os.IsNotExist(err) {
			applyWorkdirDefaults(cfg, workdir)
			return cfg, nil
		}
		return nil, fmt.Errorf("read config: %w", err)
	}

	// config.yaml must hold exactly one YAML document. yaml.Unmarshal
	// reads only the first one, so a section placed after a "---"
	// separator (e.g. profiles:) would vanish without any error, and a
	// wtmcpctl config rewrite would then delete it from the file.
	if err := CheckSingleDocument(data); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", configPath, err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", configPath, err)
	}

	warnf := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		cfg.Warnings = append(cfg.Warnings, msg)
		log.Printf("WARNING: %s", msg)
	}

	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err == nil {
		// The profiles section is security policy: a misspelled key
		// (e.g. "dri:") would leave profiles.dir empty and silently fall
		// back to the optional default directory, turning filtering and
		// the client_auth requirement off. Reject unknown fields there.
		if err := checkProfilesSection(raw); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", configPath, err)
		}
		cfg.UnknownKeys = unknownTopLevelKeys(raw)
		for _, k := range cfg.UnknownKeys {
			warnf("unknown top-level key %q in %s is ignored", k, configPath)
		}

		if sb, ok := raw["sandbox"].(map[string]any); ok {
			if _, hasEnabled := sb["enabled"]; hasEnabled {
				warnf("sandbox.enabled was removed — sandbox is now always active "+
					"when built with libarapuca; to build without sandbox use `make nosandbox`. "+
					"Remove the field from %s to silence this warning.", configPath)
			}
		}
	}

	// Backfill Google API rate-limit defaults for domains the user
	// did not explicitly override.  yaml.Unmarshal replaces maps
	// wholesale, so user-supplied per_domain entries wipe the defaults.
	// Users can override individual domains to lower values but cannot
	// disable the backfill entirely via per_domain: {}.
	if cfg.HTTP.RateLimit.PerDomain == nil {
		cfg.HTTP.RateLimit.PerDomain = make(map[string]string)
	}
	for _, d := range googleAPIDomains {
		if _, ok := cfg.HTTP.RateLimit.PerDomain[d]; !ok {
			cfg.HTTP.RateLimit.PerDomain[d] = googleAPIRateLimit
		}
	}

	if cfg.Tools.Discovery != "full" && cfg.Tools.Discovery != "progressive" {
		return nil, fmt.Errorf("tools.discovery must be 'full' or 'progressive', got %q", cfg.Tools.Discovery)
	}

	if cfg.HTTP.Retries.Max < 0 || cfg.HTTP.Retries.Max > 10 {
		return nil, fmt.Errorf("http.retries.max must be 0-10, got %d", cfg.HTTP.Retries.Max)
	}

	if cfg.Stats.Tokenizer != "chars" {
		return nil, fmt.Errorf("stats.tokenizer must be 'chars', got %q", cfg.Stats.Tokenizer)
	}
	if cfg.Stats.RetentionDays < 0 {
		return nil, fmt.Errorf("stats.retention_days must be >= 0, got %d", cfg.Stats.RetentionDays)
	}

	if err := cfg.Server.Validate(); err != nil {
		return nil, err
	}

	if err := ValidateVaultIDConfigs(cfg.Secrets.VaultIDs); err != nil {
		return nil, err
	}

	if err := ValidateVaultPasswordCommand(cfg.Secrets.VaultPasswordCommand, cfg.Secrets.VaultPasswordCommandTimeout); err != nil {
		return nil, err
	}

	if err := ValidateVaultPasswordKeyring(cfg.Secrets.VaultPasswordKeyring, cfg.Secrets.VaultPasswordKeyringTimeout); err != nil {
		return nil, err
	}

	if cfg.HTTP.Timeout > 0 && cfg.Plugins.ToolCallTimeout > 0 &&
		cfg.HTTP.Timeout >= cfg.Plugins.ToolCallTimeout {
		warnf("http.timeout (%s) >= plugins.tool_call_timeout (%s); "+
			"HTTP requests may outlive tool calls, reducing cancellation effectiveness",
			cfg.HTTP.Timeout, cfg.Plugins.ToolCallTimeout)
	}

	// Only warn when the user explicitly set elicitation_strict; the default
	// (nil → enabled) should not trigger a warning for an unset key.
	if cfg.Security.ElicitationStrict != nil && *cfg.Security.ElicitationStrict &&
		!cfg.Security.ElicitationEnabled() {
		warnf("security.elicitation_strict has no effect when security.elicitation is disabled")
	}

	applyWorkdirDefaults(cfg, workdir)
	return cfg, nil
}

// checkProfilesSection strictly re-decodes the profiles section of a
// parsed config.yaml, rejecting unknown fields. The rest of config.yaml
// stays lenient so stale keys from older releases do not break startup.
func checkProfilesSection(raw map[string]any) error {
	section, ok := raw["profiles"]
	if !ok || section == nil {
		return nil
	}
	b, err := yaml.Marshal(section)
	if err != nil {
		return fmt.Errorf("profiles: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var p ProfilesConfig
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("profiles: %w", err)
	}
	return nil
}

// configTopLevelKeys returns the YAML keys of the top-level Config fields.
func configTopLevelKeys() map[string]bool {
	keys := make(map[string]bool)
	t := reflect.TypeFor[Config]()
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// unknownTopLevelKeys returns, sorted, every top-level config.yaml key
// that no Config field consumes. Load warns about each so a misspelled
// section (e.g. "profile:") does not disappear silently. Unknown keys
// stay non-fatal for compatibility with keys from older releases.
func unknownTopLevelKeys(raw map[string]any) []string {
	known := configTopLevelKeys()
	var unknown []string
	for k := range raw {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// CheckSingleDocument returns an error unless data holds at most one
// YAML document. yaml.Unmarshal and a single Decode read only the first
// document and silently drop the rest. A trailing "---" also counts as a
// second (empty) document. A leading "---" before the only document is
// fine.
func CheckSingleDocument(data []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var first yaml.Node
	if err := dec.Decode(&first); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return requireNoMoreDocuments(dec)
}

// requireNoMoreDocuments returns an error if dec has another document
// after the one already decoded. Decoding into a yaml.Node detects the
// document without validating its content, so the error names the real
// problem rather than a field inside the dropped document.
func requireNoMoreDocuments(dec *yaml.Decoder) error {
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("multi-document YAML: second document: %w", err)
		}
		return errors.New("multi-document YAML: only one document per file")
	}
	return nil
}

// applyWorkdirDefaults fills in paths that weren't set in the config
// using the standard workdir layout.
func applyWorkdirDefaults(cfg *Config, workdir string) {
	paths := Paths(workdir)

	if cfg.CredentialsDir == "" {
		cfg.CredentialsDir = paths.CredentialsDir
	} else {
		cfg.CredentialsDir = ResolveEnvVars(cfg.CredentialsDir)
	}

	if cfg.Cache.Dir == "" {
		cfg.Cache.Dir = paths.CacheDir
	} else {
		cfg.Cache.Dir = ResolveEnvVars(cfg.Cache.Dir)
	}

	if cfg.Secrets.VaultPasswordFile != "" {
		cfg.Secrets.VaultPasswordFile = ResolveEnvVars(cfg.Secrets.VaultPasswordFile)
	}
	for id, path := range cfg.Secrets.VaultIDs {
		if path != "" {
			cfg.Secrets.VaultIDs[id] = ResolveEnvVars(path)
		}
	}

	// Build plugin dirs: system dirs, then user dir (if enabled).
	if len(cfg.PluginDirs) == 0 {
		cfg.PluginDirs = defaultPluginDirs(paths.PluginsDir, cfg.Plugins.UserPlugins)
	}
	if cfg.Plugins.UserPlugins {
		cfg.UserPluginDir = paths.PluginsDir
	}
}

// defaultPluginDirs returns the plugin search path. System dirs are
// checked first; user dir is last and only included when
// enableUserPlugins is true. Non-existent directories are included
// but silently skipped by Manager.Discover().
//
// Search order:
//  1. {binary}/plugins (dev: plugins next to binary)
//  2. {binary}/../share/<AppName>/plugins (installed: share layout)
//  3. {binary}/../libexec/<AppName>/plugins (installed: libexec layout)
//  4. /usr/share/<AppName>/plugins (system share)
//  5. /usr/libexec/<AppName>/plugins (system libexec — RPM)
//  6. /usr/local/share/<AppName>/plugins (local installs, Homebrew)
//  7. {workdir}/plugins (user plugins, only if enabled)
func defaultPluginDirs(userDir string, enableUserPlugins bool) []string {
	var dirs []string

	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			binDir := filepath.Dir(resolved)

			// Dev: plugins/ next to the binary (build directory)
			devPlugins := filepath.Join(binDir, "plugins")
			dirs = append(dirs, filepath.Clean(devPlugins))

			// Installed: {prefix}/share/<AppName>/plugins
			installed := filepath.Join(binDir, "..", "share", AppName, "plugins")
			cleaned := filepath.Clean(installed)
			if !containsPath(dirs, cleaned) {
				dirs = append(dirs, cleaned)
			}

			// Installed: {prefix}/libexec/<AppName>/plugins
			libexec := filepath.Join(binDir, "..", "libexec", AppName, "plugins")
			cleaned = filepath.Clean(libexec)
			if !containsPath(dirs, cleaned) {
				dirs = append(dirs, cleaned)
			}
		}
	}

	// Standard system paths
	for _, sysDir := range []string{
		filepath.Join("/usr/share", AppName, "plugins"),
		filepath.Join("/usr/libexec", AppName, "plugins"),
		filepath.Join("/usr/local/share", AppName, "plugins"),
	} {
		if !containsPath(dirs, sysDir) {
			dirs = append(dirs, sysDir)
		}
	}

	// User plugins last (only if explicitly enabled)
	if enableUserPlugins {
		dirs = append(dirs, userDir)
	}
	return dirs
}

func containsPath(dirs []string, path string) bool {
	cleaned := filepath.Clean(path)
	for _, d := range dirs {
		if filepath.Clean(d) == cleaned {
			return true
		}
	}
	return false
}

// ResolveEnvVars expands environment variable references in a string
// using the process environment. Use this only for server-level config
// (credentials_dir, cache.dir) — never for plugin-scoped values.
//
// Supported syntax:
//   - ${VAR}           — value of VAR, empty string if unset
//   - ${VAR:-default}  — value of VAR, or "default" if unset/empty
//   - $$               — literal dollar sign
func ResolveEnvVars(s string) string {
	return resolveVarsFunc(s, os.LookupEnv)
}

// ResolveVars expands ${VAR} references using only the provided vars
// map. Shell-exported environment variables are not consulted. This
// is the scoped resolver for plugin configuration — each plugin only
// sees variables from its own credential_group env.d file.
func ResolveVars(s string, vars map[string]string) string {
	return resolveVarsFunc(s, func(key string) (string, bool) {
		val, ok := vars[key]
		return val, ok
	})
}

// ResolveVarsMap resolves all ${VAR} references in a string map using
// only the provided vars map.
func ResolveVarsMap(m map[string]string, vars map[string]string) map[string]string {
	resolved := make(map[string]string, len(m))
	for k, v := range m {
		resolved[k] = ResolveVars(v, vars)
	}
	return resolved
}

func resolveVarsFunc(s string, lookup func(string) (string, bool)) string {
	var result strings.Builder
	i := 0
	for i < len(s) {
		// Check for $$
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '$' {
			result.WriteByte('$')
			i += 2
			continue
		}

		// Check for ${
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			// Find matching }
			depth := 1
			j := i + 2
			for j < len(s) && depth > 0 {
				switch {
				case j+1 < len(s) && s[j] == '$' && s[j+1] == '{':
					depth++
					j += 2
				case s[j] == '}':
					depth--
					j++
				default:
					j++
				}
			}

			if depth == 0 {
				// Extract inner content
				inner := s[i+2 : j-1]
				resolved := resolveVarExpression(inner, lookup)
				result.WriteString(resolved)
				i = j
				continue
			}
		}

		// Regular character
		result.WriteByte(s[i])
		i++
	}
	return result.String()
}

// findTopLevelPattern finds the first occurrence of pattern in s that is not inside ${...}
func findTopLevelPattern(s, pattern string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			depth++
			i++ // skip the {
			continue
		}
		if s[i] == '}' && depth > 0 {
			depth--
			continue
		}
		if depth == 0 && strings.HasPrefix(s[i:], pattern) {
			return i
		}
	}
	return -1
}

func resolveVarExpression(inner string, lookup func(string) (string, bool)) string {
	// Check for |hostname modifier: ${VAR|hostname}
	// Only match if not inside nested ${...}
	if idx := findTopLevelPattern(inner, "|hostname"); idx >= 0 && idx+len("|hostname") == len(inner) {
		varName := inner[:idx]
		if val, ok := lookup(varName); ok && val != "" {
			if u, err := url.Parse(val); err == nil && u.Hostname() != "" {
				return u.Hostname()
			}
			log.Printf("config: ${%s|hostname}: could not extract hostname (missing scheme?)", varName)
		}
		return ""
	}

	// Use positional disambiguation: whichever operator appears first wins.
	idxDefault := findTopLevelPattern(inner, ":-")
	idxConditional := findTopLevelPattern(inner, ":+")

	if idxDefault >= 0 && (idxConditional < 0 || idxDefault < idxConditional) {
		varName := inner[:idxDefault]
		defaultVal := inner[idxDefault+2:]
		if val, ok := lookup(varName); ok && val != "" {
			return val
		}
		return resolveVarsFunc(defaultVal, lookup)
	} else if idxConditional >= 0 {
		varName := inner[:idxConditional]
		valueIfSet := inner[idxConditional+2:]
		if val, ok := lookup(varName); ok && val != "" {
			return resolveVarsFunc(valueIfSet, lookup)
		}
		return ""
	}

	// Simple ${VAR}
	val, _ := lookup(inner)
	return val
}

// ExtractVarRefs returns the names of all ${...} variable
// references in s, mirroring the expression syntax understood by
// the resolver (${VAR}, ${VAR:-default}, ${VAR:+value},
// ${VAR|hostname}, $$ escapes, nesting). Names referenced from
// nested defaults ("${A:-${B}}") are included.
func ExtractVarRefs(s string) []string {
	var names []string
	extractVarRefs(s, &names)
	return names
}

func extractVarRefs(s string, names *[]string) {
	i := 0
	for i < len(s) {
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '$' {
			i += 2
			continue
		}
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			// Find matching }
			depth := 1
			j := i + 2
			for j < len(s) && depth > 0 {
				switch {
				case j+1 < len(s) && s[j] == '$' && s[j+1] == '{':
					depth++
					j += 2
				case s[j] == '}':
					depth--
					j++
				default:
					j++
				}
			}
			if depth == 0 {
				inner := s[i+2 : j-1]
				name, rest := splitVarExpression(inner)
				if name != "" {
					*names = append(*names, name)
				}
				if rest != "" {
					extractVarRefs(rest, names)
				}
				i = j
				continue
			}
		}
		i++
	}
}

// splitVarExpression splits a ${...} inner expression into the
// variable name and the remainder after the first top-level
// operator, mirroring the operator precedence in
// resolveVarExpression.
func splitVarExpression(inner string) (name, rest string) {
	// Mirror resolveVarExpression's precedence exactly: a trailing
	// |hostname operator is checked before the :-/:+ positional
	// operators, so for "A:-b|hostname" the resolver reads var
	// "A:-b" and the extractor must report the same name.
	if i := findTopLevelPattern(inner, "|hostname"); i >= 0 && i+len("|hostname") == len(inner) {
		return inner[:i], ""
	}
	idxDefault := findTopLevelPattern(inner, ":-")
	idxConditional := findTopLevelPattern(inner, ":+")
	best := -1
	for _, i := range []int{idxDefault, idxConditional} {
		if i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best < 0 {
		return inner, ""
	}
	return inner[:best], inner[best:]
}
