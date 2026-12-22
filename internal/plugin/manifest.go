// Package plugin implements plugin process management, discovery,
// lifecycle, and the bidirectional JSON-lines transport.
package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/domaincheck"
	"gopkg.in/yaml.v3"
)

const (
	maxToolDescriptionLen  = 4096
	maxParamDescriptionLen = 1024
)

// envGlobNamePattern matches an env list glob entry with every '*'
// replaced by '_'. Restricting the charset (no '?', '[', '\\') keeps
// path.Match semantics down to plain star matching and prevents
// malformed patterns.
var envGlobNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isGlobEntry reports whether an env list entry is a glob pattern.
// Any path.Match metacharacter makes it one; variable names cannot
// contain these characters, so the only valid use is pattern matching.
func isGlobEntry(entry string) bool {
	return strings.ContainsAny(entry, "*?[\\")
}

// validateEnvEntry checks a single env list entry. Entries without
// glob metacharacters are passed through unchecked (historically
// unvalidated); glob entries must be well-formed and must not be a
// bare wildcard.
func validateEnvEntry(entry string) error {
	if !isGlobEntry(entry) {
		return nil
	}
	if strings.Trim(entry, "*") == "" {
		return fmt.Errorf("env entry %q: bare wildcard is not allowed", entry)
	}
	if !envGlobNamePattern.MatchString(strings.ReplaceAll(entry, "*", "_")) {
		return fmt.Errorf("env entry %q: glob may contain only letters, digits, underscores and '*', and must not start with a digit", entry)
	}
	return nil
}

// credentialVarRefs collects the ${VAR} names referenced from
// credential-bearing auth fields (base config and all variants) and
// the HTTP TLS client key. These variables must never reach the
// handler: the proxy resolves and injects them itself.
func (m *Manifest) credentialVarRefs() []string {
	authCfgs := make([]AuthServiceConfig, 0, len(m.Services.Auth.Variants)+1)
	authCfgs = append(authCfgs, m.Services.Auth)
	for _, v := range m.Services.Auth.Variants {
		authCfgs = append(authCfgs, v)
	}

	var refs []string
	for _, a := range authCfgs {
		for _, field := range []string{a.Token, a.Username, a.Password, a.ClientID, a.PrivateKey} {
			refs = append(refs, config.ExtractVarRefs(field)...)
		}
	}
	refs = append(refs, config.ExtractVarRefs(m.Services.HTTP.TLS.ClientKey)...)

	// Vars the manifest itself declares secret through setup.credentials
	// are credentials too, even when no auth field references them.
	for name, meta := range m.Setup.Credentials {
		if meta.Secret {
			refs = append(refs, name)
		}
	}

	slices.Sort(refs)
	return slices.Compact(refs)
}

// validateNoCredentialLeaks rejects manifests that would deliver a
// credential variable to the handler process, through the env list
// (exact name or glob match) or through a config value reference.
// The proxy handles auth; a handler that can read its token from
// its own environment or init config is one bug away from leaking
// it through tool output.
func (m *Manifest) validateNoCredentialLeaks() error {
	refs := m.credentialVarRefs()
	if len(refs) == 0 {
		return nil
	}

	for _, name := range refs {
		if entry, ok := m.envDelivers(name); ok {
			return fmt.Errorf("env entry %q passes credential variable %q to the handler; the HTTP proxy injects auth, handlers never need the raw value", entry, name)
		}
		for key, val := range m.Config {
			for _, ref := range config.ExtractVarRefs(val) {
				if ref == name {
					return fmt.Errorf("config %q references credential variable %q; the HTTP proxy injects auth, handlers never need the raw value", key, name)
				}
			}
		}
	}
	return nil
}

// envDelivers reports whether the env list would pass varName to the
// handler — an exact entry or a glob entry that matches it — and which
// entry does. Used by the load-time lint and by the runtime
// auth-binding check.
func (m *Manifest) envDelivers(varName string) (entry string, ok bool) {
	for _, e := range m.Env {
		if e == varName {
			return e, true
		}
		if isGlobEntry(e) {
			if matched, err := path.Match(e, varName); err == nil && matched {
				return e, true
			}
		}
	}
	return "", false
}

// pluginNamePattern defines valid plugin names:
// lowercase alphanumeric, hyphens, underscores, 2-64 chars.
var pluginNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}[a-z0-9]$`)
var toolNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,126}$`)

// ValidatePluginName checks whether name matches the plugin name
// pattern. Returns an error if the name is invalid.
func ValidatePluginName(name string) error {
	if !pluginNamePattern.MatchString(name) {
		return fmt.Errorf("must be 2-64 lowercase alphanumeric chars, hyphens, or underscores")
	}
	return nil
}

// Manifest holds plugin metadata loaded from plugin.yaml.
type Manifest struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`

	Execution   string `yaml:"execution"`   // "oneshot" or "persistent"
	Concurrency int    `yaml:"concurrency"` // default: 1
	Handler     string `yaml:"handler"`

	DependsOn       []string `yaml:"depends_on"`
	CredentialGroup string   `yaml:"credential_group"` // scopes env.d access
	EnvPassthrough  string   `yaml:"env_passthrough"`  // rejected by Validate; kept so legacy manifests get a clear error
	Env             []string `yaml:"env"`              // env vars to pass from credential group

	Services ServiceConfig     `yaml:"services"`
	Provides ProvidesConfig    `yaml:"provides"`
	Config   map[string]string `yaml:"config"`

	Tools        []ToolDef `yaml:"tools"`
	ContextFiles []string  `yaml:"context_files"`
	Priority     int       `yaml:"priority"`
	Enabled      *bool     `yaml:"enabled"`

	Output OutputConfig `yaml:"output"`
	Setup  SetupConfig  `yaml:"setup"`

	// Dir is the directory containing this manifest (set at load time).
	Dir string `yaml:"-"`

	// IsUserPlugin is true when the plugin was loaded from the user
	// plugin directory. User plugins have additional restrictions
	// (no symlink/hardlink handlers, no provides.auth).
	IsUserPlugin bool `yaml:"-"`

	// resolvedConfig holds the resolved config values (env vars expanded).
	// Set by the plugin manager after loading.
	resolvedConfig json.RawMessage `yaml:"-"`
}

// ServiceConfig declares what services a plugin requires.
type ServiceConfig struct {
	Auth  AuthServiceConfig  `yaml:"auth"`
	HTTP  HTTPServiceConfig  `yaml:"http"`
	Cache CacheServiceConfig `yaml:"cache"`
}

// AuthServiceConfig declares auth requirements.
type AuthServiceConfig struct {
	Type string `yaml:"type"`
	// Optional permits requests to proceed anonymously when credentials are unavailable.
	Optional bool `yaml:"optional"`
	// Token holds a bearer token (type=bearer) or refresh/offline
	// token (type=refresh_token). Typically set via env var: "${MY_TOKEN}".
	Token               string                       `yaml:"token"`
	Header              string                       `yaml:"header"`
	Prefix              string                       `yaml:"prefix"`
	Username            string                       `yaml:"username"`
	Password            string                       `yaml:"password"`
	SPN                 string                       `yaml:"spn"`
	SPNEGOProactive     *bool                        `yaml:"spnego_proactive"`
	KeepTokenOnRedirect *bool                        `yaml:"keep_token_on_redirect"`
	SAMLInit            string                       `yaml:"saml_init"`
	Scopes              []string                     `yaml:"scopes"`
	CredentialsFile     string                       `yaml:"credentials_file"`
	TokenFile           string                       `yaml:"token_file"`
	TokenURL            string                       `yaml:"token_url"`
	ClientID            string                       `yaml:"client_id"`
	AppID               string                       `yaml:"app_id"`
	InstallationID      string                       `yaml:"installation_id"`
	PrivateKey          string                       `yaml:"private_key"`
	PrivateKeyFile      string                       `yaml:"private_key_file"`
	Select              string                       `yaml:"select"`
	Variants            map[string]AuthServiceConfig `yaml:"variants"`
	VariantOrder        []string                     `yaml:"-"` // populated from YAML key order
}

// HTTPServiceConfig declares HTTP proxy settings.
type HTTPServiceConfig struct {
	BaseURL         string    `yaml:"base_url"`
	AllowedDomains  []string  `yaml:"allowed_domains"`
	AllowPrivateIPs bool      `yaml:"allow_private_ips"`
	TLS             TLSConfig `yaml:"tls"`
}

// TLSConfig declares per-plugin TLS settings for custom CAs and mTLS.
type TLSConfig struct {
	CACert             string `yaml:"ca_cert"`
	ClientCert         string `yaml:"client_cert"`
	ClientKey          string `yaml:"client_key"`
	SkipHostnameVerify bool   `yaml:"skip_hostname_verify"`

	// CACertPEM holds the pre-loaded CA cert bytes (set at load time,
	// not from YAML). Prevents TOCTOU between validation and use.
	CACertPEM []byte `yaml:"-"`
}

// CacheServiceConfig declares cache settings.
type CacheServiceConfig struct {
	Enabled    *bool  `yaml:"enabled"`
	Namespace  string `yaml:"namespace"`
	DefaultTTL int    `yaml:"default_ttl"`
}

// ProvidesConfig declares what services a plugin provides.
type ProvidesConfig struct {
	Auth      *ProvidesAuthConfig `yaml:"auth"`
	Resources bool                `yaml:"resources"`
}

// ProvidesAuthConfig describes a plugin-provided auth type.
type ProvidesAuthConfig struct {
	Type        string `yaml:"type"`
	Description string `yaml:"description"`
}

// OutputConfig allows per-plugin output format override.
type OutputConfig struct {
	Format string `yaml:"format"`
}

// SetupConfig holds human-facing metadata for configuration wizards.
// The core parses it and enforces the secret flag in the credential
// leak lint; the descriptions and examples are consumed by CLI tools.
type SetupConfig struct {
	Credentials      map[string]CredentialMeta `yaml:"credentials"`
	Variants         map[string]SetupVariant   `yaml:"variants"`
	ValidationTool   string                    `yaml:"validation_tool"`
	PostSetupMessage string                    `yaml:"post_setup_message"`
}

// CredentialMeta describes how to obtain a credential value.
type CredentialMeta struct {
	Description  string `yaml:"description"`
	Example      string `yaml:"example"`
	HelpURL      string `yaml:"help_url"`
	Instructions string `yaml:"instructions"`
	Secret       bool   `yaml:"secret"`
}

// SetupVariant adds human-facing labels to auth variants.
type SetupVariant struct {
	Label       string   `yaml:"label"`
	Description string   `yaml:"description"`
	Required    []string `yaml:"required"`
}

// ToolDef declares an MCP tool with its parameter schema.
// ToolDef describes a single tool exposed by a plugin.
type ToolDef struct {
	Name        string              `yaml:"name"`
	Description string              `yaml:"description"`
	Access      string              `yaml:"access"`      // "read" or "write" (default: "write")
	LocalWrite  bool                `yaml:"local_write"` // allow file_write for access: read tools
	Visibility  string              `yaml:"visibility"`  // "primary" or "deferred" (default: "deferred")
	Params      map[string]ParamDef `yaml:"params"`
}

// IsReadOnly returns true if the tool is declared as read-only
// (no side effects).
func (t ToolDef) IsReadOnly() bool {
	return t.Access == "read"
}

// IsPrimary returns true if the tool should be registered without
// the defer_loading flag. Tools default to deferred.
func (t ToolDef) IsPrimary() bool {
	return t.Visibility == "primary"
}

// ParamDef describes a tool parameter.
type ParamDef struct {
	Type        string    `yaml:"type"`
	Description string    `yaml:"description"`
	Required    bool      `yaml:"required"`
	Default     any       `yaml:"default"`
	Enum        []any     `yaml:"enum,omitempty"`
	Items       *ItemsDef `yaml:"items"`
}

// ItemsDef describes array item types.
type ItemsDef struct {
	Type       string              `yaml:"type"`
	Properties map[string]ParamDef `yaml:"properties,omitempty"`
	Required   []string            `yaml:"required,omitempty"`
}

// IsEnabled returns whether the plugin is enabled (defaults to true).
func (m *Manifest) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// CacheEnabled returns whether cache is enabled (defaults to true).
func (m *Manifest) CacheEnabled() bool {
	if m.Services.Cache.Enabled == nil {
		return true
	}
	return *m.Services.Cache.Enabled
}

// CacheNamespace returns the cache namespace (defaults to plugin name).
func (m *Manifest) CacheNamespace() string {
	if m.Services.Cache.Namespace != "" {
		return m.Services.Cache.Namespace
	}
	return m.Name
}

// SetResolvedConfig sets the resolved config JSON for the plugin.
func (m *Manifest) SetResolvedConfig(cfg json.RawMessage) {
	m.resolvedConfig = cfg
}

// ProvidesAuth returns true if this plugin provides an auth type.
func (m *Manifest) ProvidesAuth() bool {
	return m.Provides.Auth != nil && m.Provides.Auth.Type != ""
}

// ProvidesResources returns true if the plugin provides dynamic resources.
func (m *Manifest) ProvidesResources() bool {
	return m.Provides.Resources
}

// Clone returns a deep copy of the manifest. All slice and map fields
// are independently copied so callers cannot race with mutations.
// Update this method when adding slice/map fields to Manifest or its
// nested types.
func (m *Manifest) Clone() *Manifest {
	c := *m

	// Pointer fields
	c.Enabled = cloneBoolPtr(m.Enabled)
	if m.Provides.Auth != nil {
		auth := *m.Provides.Auth
		c.Provides.Auth = &auth
	}

	c.DependsOn = slices.Clone(m.DependsOn)
	c.Env = slices.Clone(m.Env)
	c.ContextFiles = slices.Clone(m.ContextFiles)
	c.Config = maps.Clone(m.Config)
	c.Tools = cloneTools(m.Tools)
	c.resolvedConfig = slices.Clone(m.resolvedConfig)

	c.Services.Auth = cloneAuthServiceConfig(m.Services.Auth)
	c.Services.Cache.Enabled = cloneBoolPtr(m.Services.Cache.Enabled)
	c.Services.HTTP.AllowedDomains = slices.Clone(m.Services.HTTP.AllowedDomains)
	c.Services.HTTP.TLS.CACertPEM = bytes.Clone(m.Services.HTTP.TLS.CACertPEM)

	if m.Setup.Credentials != nil {
		c.Setup.Credentials = maps.Clone(m.Setup.Credentials)
	}
	if m.Setup.Variants != nil {
		c.Setup.Variants = make(map[string]SetupVariant, len(m.Setup.Variants))
		for k, v := range m.Setup.Variants {
			v.Required = slices.Clone(v.Required)
			c.Setup.Variants[k] = v
		}
	}

	return &c
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func effectiveAccess(a string) string {
	if a == "" {
		return "write"
	}
	return a
}

func deepCopyDefault(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return v
	}
	return out
}

func cloneTools(tools []ToolDef) []ToolDef {
	if tools == nil {
		return nil
	}
	cloned := make([]ToolDef, len(tools))
	for i, t := range tools {
		cloned[i] = t
		if t.Params != nil {
			cloned[i].Params = make(map[string]ParamDef, len(t.Params))
			for k, p := range t.Params {
				if p.Items != nil {
					items := *p.Items
					if items.Properties != nil {
						props := make(map[string]ParamDef, len(items.Properties))
						for pk, pv := range items.Properties {
							props[pk] = pv
						}
						items.Properties = props
					}
					items.Required = slices.Clone(items.Required)
					p.Items = &items
				}
				if p.Default != nil {
					p.Default = deepCopyDefault(p.Default)
				}
				cloned[i].Params[k] = p
			}
		}
	}
	return cloned
}

func cloneAuthServiceConfig(a AuthServiceConfig) AuthServiceConfig {
	a.SPNEGOProactive = cloneBoolPtr(a.SPNEGOProactive)
	a.KeepTokenOnRedirect = cloneBoolPtr(a.KeepTokenOnRedirect)
	a.Scopes = slices.Clone(a.Scopes)
	a.VariantOrder = slices.Clone(a.VariantOrder)
	if a.Variants != nil {
		orig := a.Variants
		a.Variants = make(map[string]AuthServiceConfig, len(orig))
		for k, v := range orig {
			a.Variants[k] = cloneAuthServiceConfig(v)
		}
	}
	return a
}

// HandlerPath returns the absolute path to the handler executable.
func (m *Manifest) HandlerPath() string {
	return filepath.Join(m.Dir, m.Handler)
}

const maxManifestSize = 256 * 1024 // 256KB

// LoadManifest reads and validates a plugin.yaml file.
func LoadManifest(path string) (*Manifest, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat manifest: %w", err)
	}
	if info.Size() > maxManifestSize {
		return nil, fmt.Errorf("manifest %s exceeds %d byte limit (%d bytes)", path, maxManifestSize, info.Size())
	}

	data, err := os.ReadFile(path) //nolint:gosec // plugin loading requires reading from variable paths
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}

	if len(data) > maxManifestSize {
		return nil, fmt.Errorf("manifest %s exceeds %d byte limit (%d bytes)", path, maxManifestSize, len(data))
	}

	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}

	m.Dir = filepath.Dir(path)

	// Set defaults
	if m.Concurrency == 0 {
		m.Concurrency = 1
	}
	if m.Execution == "" {
		m.Execution = "persistent"
	}

	// Extract variant order from the raw YAML to preserve declaration order
	if m.Services.Auth.Variants != nil {
		m.Services.Auth.VariantOrder, err = extractVariantOrder(data)
		if err != nil {
			return nil, fmt.Errorf("parse auth variants order: %w", err)
		}
	}

	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest %s: %w", path, err)
	}

	return &m, nil
}

// Validate checks the manifest for correctness and auto-fixes certain
// schema issues (e.g., array params missing an items definition get a
// default of {type: string} with a warning). Callers should expect
// mutation of the manifest.
func (m *Manifest) Validate() error {
	if !pluginNamePattern.MatchString(m.Name) {
		return fmt.Errorf("invalid plugin name %q: must match [a-z0-9][a-z0-9_-]{0,62}[a-z0-9]", m.Name)
	}

	if m.Execution != "oneshot" && m.Execution != "persistent" {
		return fmt.Errorf("execution must be 'oneshot' or 'persistent', got %q", m.Execution)
	}

	if m.CredentialGroup != "" && !pluginNamePattern.MatchString(m.CredentialGroup) {
		return fmt.Errorf("invalid credential_group %q: must match [a-z0-9][a-z0-9_-]{0,62}[a-z0-9]", m.CredentialGroup)
	}

	if m.EnvPassthrough != "" {
		return fmt.Errorf("env_passthrough is no longer supported: it copies every group variable, including credentials, into the handler environment; use env list globs and the _group_var_names init config signal instead")
	}

	for _, entry := range m.Env {
		if err := validateEnvEntry(entry); err != nil {
			return err
		}
	}

	if err := m.validateNoCredentialLeaks(); err != nil {
		return err
	}

	if m.ProvidesResources() && m.Execution == "oneshot" {
		return fmt.Errorf("provides.resources requires execution: persistent")
	}

	if m.Handler == "" {
		return fmt.Errorf("handler is required")
	}

	// Verify handler path stays within plugin directory.
	// Resolve symlinks to prevent escaping via symlink chains.
	handlerPath := filepath.Join(m.Dir, m.Handler)
	absHandler, err := filepath.Abs(handlerPath)
	if err != nil {
		return fmt.Errorf("cannot resolve handler path: %w", err)
	}
	absDir, err := filepath.Abs(m.Dir)
	if err != nil {
		return fmt.Errorf("cannot resolve plugin dir: %w", err)
	}
	// EvalSymlinks also calls Abs, but requires the path to exist.
	// Only resolve if the handler file exists (it may not during
	// manifest-only validation). Resolve both handler and Dir at the
	// same level to avoid false positives when Dir contains symlinks.
	if resolved, err := filepath.EvalSymlinks(handlerPath); err == nil {
		absHandler = resolved
		if resolvedDir, err := filepath.EvalSymlinks(m.Dir); err == nil {
			absDir = resolvedDir
		}
	}
	if !strings.HasPrefix(absHandler, absDir+string(filepath.Separator)) {
		return fmt.Errorf("handler path escapes plugin directory: %s", m.Handler)
	}

	// Validate base_url if set and not a template (${VAR} resolved later)
	if m.Services.HTTP.BaseURL != "" && !strings.Contains(m.Services.HTTP.BaseURL, "${") {
		u, err := url.Parse(m.Services.HTTP.BaseURL)
		if err != nil {
			return fmt.Errorf("invalid base_url: %w", err)
		}
		if u.Scheme != "https" && u.Scheme != "http" {
			return fmt.Errorf("base_url must use http or https: %s", m.Services.HTTP.BaseURL)
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("base_url must not contain query or fragment: %s", m.Services.HTTP.BaseURL)
		}
	}

	// Validate token_url for refresh_token auth (must be HTTPS).
	// Skips template strings (${VAR}) — those are validated by the
	// provider constructor after env var resolution.
	authCfg := m.Services.Auth
	if authCfg.Type == "refresh_token" && authCfg.TokenURL != "" &&
		!strings.Contains(authCfg.TokenURL, "${") {
		u, err := url.Parse(authCfg.TokenURL)
		if err != nil {
			return fmt.Errorf("invalid token_url: %w", err)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("token_url must use https: %s", authCfg.TokenURL)
		}
	}

	// Validate TLS config
	tlsCfg := m.Services.HTTP.TLS
	if (tlsCfg.ClientCert != "") != (tlsCfg.ClientKey != "") {
		return fmt.Errorf("client_cert and client_key must both be set or both be empty")
	}
	hasAuth := m.Services.Auth.Type != "" || len(m.Services.Auth.Variants) > 0
	if tlsCfg.ClientCert != "" && hasAuth {
		return fmt.Errorf("client_cert (mTLS) and services.auth cannot both be set")
	}

	// Validate token_file — must be a plain filename (no path separators
	// or traversal). Empty is allowed (most plugins don't use it).
	if tf := m.Services.Auth.TokenFile; tf != "" {
		if filepath.Base(tf) != tf {
			return fmt.Errorf("token_file must be a plain filename, got %q", tf)
		}
	}

	// allow_private_ips requires domain restrictions as defense in depth.
	// Domains come from either explicit allowed_domains or the base_url
	// hostname (auto-added at load time by manager.go).
	if m.Services.HTTP.AllowPrivateIPs && len(m.Services.HTTP.AllowedDomains) == 0 && m.Services.HTTP.BaseURL == "" {
		return fmt.Errorf("allow_private_ips requires allowed_domains or base_url to be set")
	}

	// Validate allowed_domains — skip template entries (${VAR})
	// which are resolved later at load time in manager.go.
	for _, domain := range m.Services.HTTP.AllowedDomains {
		if strings.Contains(domain, "${") {
			continue
		}
		if err := validateDomain(domain); err != nil {
			return fmt.Errorf("allowed_domains: %w", err)
		}
	}

	// Validate tools
	for _, tool := range m.Tools {
		if tool.Name == "" {
			return fmt.Errorf("tool name is required")
		}
		if !toolNamePattern.MatchString(tool.Name) {
			return fmt.Errorf("tool %s: name must match %s (ASCII lowercase, digits, underscores)",
				tool.Name, toolNamePattern.String())
		}
		if len(tool.Description) > maxToolDescriptionLen {
			return fmt.Errorf("tool %s: description exceeds %d bytes", tool.Name, maxToolDescriptionLen)
		}
		if tool.Access != "" && tool.Access != "read" && tool.Access != "write" {
			return fmt.Errorf("tool %s: access must be 'read' or 'write', got %q", tool.Name, tool.Access)
		}
		if tool.LocalWrite && tool.Access != "read" {
			return fmt.Errorf("tool %s: local_write requires access: read", tool.Name)
		}
		if tool.Visibility != "" && tool.Visibility != "primary" && tool.Visibility != "deferred" {
			return fmt.Errorf("tool %s: visibility must be 'primary' or 'deferred', got %q", tool.Name, tool.Visibility)
		}
		for pname, param := range tool.Params {
			if len(param.Description) > maxParamDescriptionLen {
				return fmt.Errorf("tool %s param %s: description exceeds %d bytes", tool.Name, pname, maxParamDescriptionLen)
			}
			if param.Type == "array" && param.Items == nil {
				fmt.Fprintf(os.Stderr, "WARN: tool %s param %s: array type missing "+
					"items definition, defaulting to {type: string}\n", tool.Name, pname)
				param.Items = &ItemsDef{Type: "string"}
				tool.Params[pname] = param
			}
		}
	}

	// Concurrent plugins share a single tool-call context pointer per
	// transport, so the access level from one tool call can leak into
	// another. Reject mixed access levels when concurrency > 1.
	if m.Concurrency > 1 && len(m.Tools) > 1 {
		first := m.Tools[0]
		for _, tool := range m.Tools[1:] {
			if effectiveAccess(tool.Access) != effectiveAccess(first.Access) {
				return fmt.Errorf("concurrency > 1 requires all tools to have the same access level")
			}
			if tool.LocalWrite != first.LocalWrite {
				return fmt.Errorf("concurrency > 1 requires all tools to have the same local_write setting")
			}
		}
	}

	return nil
}

// ParamsSchema converts the tool's parameter definitions to JSON Schema
// as required by the MCP spec.
func (t *ToolDef) ParamsSchema() map[string]any {
	properties := make(map[string]any)
	var required []string

	for name, p := range t.Params {
		properties[name] = paramToSchema(p)
		if p.Required {
			required = append(required, name)
		}
	}
	// required is a set semantically. Sort it so the marshaled schema
	// is byte-stable across constructions — map iteration order is
	// randomized, and json.Marshal preserves slice order, so an
	// unsorted required made identical schemas hash differently
	// (the confirm-state schema hash depends on this stability).
	sort.Strings(required)

	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func paramToSchema(p ParamDef) map[string]any {
	prop := make(map[string]any)
	if p.Type != "" {
		prop["type"] = p.Type
	}
	if p.Description != "" {
		prop["description"] = p.Description
	}
	if p.Default != nil {
		prop["default"] = p.Default
	}
	if len(p.Enum) > 0 {
		prop["enum"] = p.Enum
	}
	if p.Type == "array" && p.Items != nil {
		prop["items"] = itemsToSchema(p.Items)
	}
	return prop
}

func itemsToSchema(items *ItemsDef) map[string]any {
	schema := make(map[string]any)
	if items.Type != "" {
		schema["type"] = items.Type
	}
	if len(items.Properties) > 0 {
		props := make(map[string]any, len(items.Properties))
		for name, pp := range items.Properties {
			props[name] = paramToSchema(pp)
		}
		schema["properties"] = props
	}
	if len(items.Required) > 0 {
		schema["required"] = items.Required
	}
	return schema
}

// validateDomain validates a domain using the shared domaincheck package.
// This ensures consistent validation across init-time and per-request paths.
func validateDomain(domain string) error {
	return domaincheck.Validate(domain)
}

// extractVariantOrder parses the YAML to get auth variant keys in
// declaration order, since Go maps don't preserve insertion order.
func extractVariantOrder(data []byte) ([]string, error) {
	var raw struct {
		Services struct {
			Auth struct {
				Variants yaml.Node `yaml:"variants"`
			} `yaml:"auth"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	node := &raw.Services.Auth.Variants
	if node.Kind != yaml.MappingNode {
		return nil, nil
	}

	var order []string
	for i := 0; i < len(node.Content)-1; i += 2 {
		order = append(order, node.Content[i].Value)
	}
	return order, nil
}

// validateHandlerAtLaunch performs a runtime re-check of the handler
// path for user plugins immediately before exec. This narrows the
// TOCTOU window between discovery-time validation and execution.
func validateHandlerAtLaunch(m *Manifest) error {
	if !m.IsUserPlugin {
		return nil
	}
	handlerPath := filepath.Join(m.Dir, m.Handler)
	info, err := os.Lstat(handlerPath)
	if err != nil {
		return fmt.Errorf("lstat handler at launch: %w", err)
	}
	if info.Mode().Type()&os.ModeSymlink != 0 {
		return fmt.Errorf("handler became a symlink since discovery (not allowed in user plugins)")
	}
	if err := rejectHandlerHardlink(info); err != nil {
		return fmt.Errorf("handler at launch: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(handlerPath)
	if err != nil {
		return fmt.Errorf("handler path cannot be resolved at launch: %w", err)
	}
	absDir, err := filepath.Abs(m.Dir)
	if err != nil {
		return fmt.Errorf("cannot resolve plugin dir at launch: %w", err)
	}
	if resolvedDir, err := filepath.EvalSymlinks(m.Dir); err == nil {
		absDir = resolvedDir
	}
	if !strings.HasPrefix(resolved, absDir+string(filepath.Separator)) {
		return fmt.Errorf("handler path escapes plugin directory at launch: %s", m.Handler)
	}
	return nil
}

// ValidateUserHandler checks that a user plugin's handler is not a
// symlink or hardlink. This prevents user-controlled plugins from
// executing binaries outside their directory via symlink chains or
// hardlinks to system plugin binaries.
//
// Called by Discover() after LoadManifest(), not from Validate(),
// because IsUserPlugin is set after manifest loading.
func ValidateUserHandler(m *Manifest) error {
	if !m.IsUserPlugin {
		return nil
	}
	handlerPath := filepath.Join(m.Dir, m.Handler)
	info, err := os.Lstat(handlerPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("handler %q does not exist", m.Handler)
		}
		return fmt.Errorf("lstat handler: %w", err)
	}
	if info.Mode().Type()&os.ModeSymlink != 0 {
		return fmt.Errorf("handler %q is a symlink (not allowed in user plugins)", m.Handler)
	}
	if err := rejectHandlerHardlink(info); err != nil {
		return fmt.Errorf("handler %q: %w", m.Handler, err)
	}
	// For user plugins, make EvalSymlinks a hard requirement when the
	// handler exists. This catches intermediate directory symlinks.
	resolved, err := filepath.EvalSymlinks(handlerPath)
	if err != nil {
		return fmt.Errorf("handler path cannot be fully resolved: %w", err)
	}
	absDir, err := filepath.Abs(m.Dir)
	if err != nil {
		return fmt.Errorf("cannot resolve plugin dir: %w", err)
	}
	if resolvedDir, err := filepath.EvalSymlinks(m.Dir); err == nil {
		absDir = resolvedDir
	}
	if !strings.HasPrefix(resolved, absDir+string(filepath.Separator)) {
		return fmt.Errorf("handler path escapes plugin directory: %s", m.Handler)
	}
	return nil
}
