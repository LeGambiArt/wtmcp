package config

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveEnvVars(t *testing.T) {
	// Set up test env vars
	t.Setenv("TEST_VAR", "hello")
	t.Setenv("EMPTY_VAR", "")

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "simple var",
			input:    "${TEST_VAR}",
			expected: "hello",
		},
		{
			name:     "unset var",
			input:    "${UNSET_VAR}",
			expected: "",
		},
		{
			name:     "var with default",
			input:    "${UNSET_VAR:-fallback}",
			expected: "fallback",
		},
		{
			name:     "set var ignores default",
			input:    "${TEST_VAR:-fallback}",
			expected: "hello",
		},
		{
			name:     "empty var uses default",
			input:    "${EMPTY_VAR:-fallback}",
			expected: "fallback",
		},
		{
			name:     "literal dollar",
			input:    "$$price",
			expected: "$price",
		},
		{
			name:     "mixed text and vars",
			input:    "https://${TEST_VAR}.example.com/api",
			expected: "https://hello.example.com/api",
		},
		{
			name:     "no vars",
			input:    "plain string",
			expected: "plain string",
		},
		{
			name:     "empty default",
			input:    "${UNSET_VAR:-}",
			expected: "",
		},
		{
			name:     "multiple vars",
			input:    "${TEST_VAR}:${TEST_VAR}",
			expected: "hello:hello",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ResolveEnvVars(tt.input)
			if result != tt.expected {
				t.Errorf("ResolveEnvVars(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestResolveVars(t *testing.T) {
	vars := map[string]string{
		"TOKEN": "secret123",
	}

	if got := ResolveVars("${TOKEN}", vars); got != "secret123" {
		t.Errorf("ResolveVars(${TOKEN}) = %q, want secret123", got)
	}
	if got := ResolveVars("${MISSING:-fallback}", vars); got != "fallback" {
		t.Errorf("ResolveVars(${MISSING:-fallback}) = %q, want fallback", got)
	}
	// Must NOT resolve from process env
	t.Setenv("SHELL_VAR", "from_shell")
	if got := ResolveVars("${SHELL_VAR}", vars); got != "" {
		t.Errorf("ResolveVars(${SHELL_VAR}) = %q, want empty (should not read process env)", got)
	}
}

func TestResolveVarsMap(t *testing.T) {
	vars := map[string]string{
		"TOKEN": "secret123",
	}

	m := map[string]string{
		"url":   "https://api.example.com",
		"token": "${TOKEN}",
		"file":  "${MISSING:-default.json}",
	}

	resolved := ResolveVarsMap(m, vars)

	if resolved["url"] != "https://api.example.com" {
		t.Errorf("url = %q, want %q", resolved["url"], "https://api.example.com")
	}
	if resolved["token"] != "secret123" {
		t.Errorf("token = %q, want %q", resolved["token"], "secret123")
	}
	if resolved["file"] != "default.json" {
		t.Errorf("file = %q, want %q", resolved["file"], "default.json")
	}
}

func TestResolveVarsHostnameModifier(t *testing.T) {
	vars := map[string]string{
		"JENKINS_URL":   "https://jenkins.example.com",
		"URL_WITH_PORT": "https://jenkins.example.com:8080",
		"URL_WITH_PATH": "https://jenkins.example.com/jenkins",
		"INVALID_URL":   "not-a-url",
	}

	// Test |hostname modifier with valid URL
	if got := ResolveVars("${JENKINS_URL|hostname}", vars); got != "jenkins.example.com" {
		t.Errorf("ResolveVars(${JENKINS_URL|hostname}) = %q, want jenkins.example.com", got)
	}

	// Test |hostname with port
	if got := ResolveVars("${URL_WITH_PORT|hostname}", vars); got != "jenkins.example.com" {
		t.Errorf("ResolveVars(${URL_WITH_PORT|hostname}) = %q, want jenkins.example.com", got)
	}

	// Test |hostname with path
	if got := ResolveVars("${URL_WITH_PATH|hostname}", vars); got != "jenkins.example.com" {
		t.Errorf("ResolveVars(${URL_WITH_PATH|hostname}) = %q, want jenkins.example.com", got)
	}

	// Test |hostname with invalid URL returns empty
	if got := ResolveVars("${INVALID_URL|hostname}", vars); got != "" {
		t.Errorf("ResolveVars(${INVALID_URL|hostname}) = %q, want empty string", got)
	}

	// Test |hostname with missing variable returns empty
	if got := ResolveVars("${MISSING|hostname}", vars); got != "" {
		t.Errorf("ResolveVars(${MISSING|hostname}) = %q, want empty string", got)
	}

	// Test |hostname exact match — |hostname2 should NOT trigger hostname extraction
	vars["SOME_VAR"] = "https://example.com"
	if got := ResolveVars("${SOME_VAR|hostname2}", vars); got == "example.com" {
		t.Error("${SOME_VAR|hostname2} should not extract hostname (unknown modifier)")
	}

	// Test |hostnamestrip suffix overlap — should NOT trigger hostname extraction
	if got := ResolveVars("${SOME_VAR|hostnamestrip}", vars); got == "example.com" {
		t.Error("${SOME_VAR|hostnamestrip} should not extract hostname (unknown modifier)")
	}

	// Test |hostname with scheme-less URL returns empty
	vars["BARE_HOST"] = "example.com"
	if got := ResolveVars("${BARE_HOST|hostname}", vars); got != "" {
		t.Errorf("${BARE_HOST|hostname} = %q, want empty (no scheme)", got)
	}

	// Test |hostname with protocol-relative URL
	vars["PROTO_REL"] = "//example.com:8080/path"
	if got := ResolveVars("${PROTO_REL|hostname}", vars); got != "example.com" {
		t.Errorf("${PROTO_REL|hostname} = %q, want example.com", got)
	}
}

func TestResolveVarsNestedDefaults(t *testing.T) {
	// Test nested defaults: ${VAR:-${OTHER|hostname}}
	vars := map[string]string{
		"JENKINS_URL": "https://jenkins.example.com",
		"REALM":       "IPA.REDHAT.COM",
	}

	// HOST not set, should fall back to URL|hostname
	if got := ResolveVars("${HOST:-${JENKINS_URL|hostname}}", vars); got != "jenkins.example.com" {
		t.Errorf("ResolveVars with nested default = %q, want jenkins.example.com", got)
	}

	// HOST is set, should use it
	vars["HOST"] = "override.example.com"
	if got := ResolveVars("${HOST:-${JENKINS_URL|hostname}}", vars); got != "override.example.com" {
		t.Errorf("ResolveVars with HOST set = %q, want override.example.com", got)
	}

	// Test complex SPN construction
	delete(vars, "HOST")
	spn := "HTTP/${HOST:-${JENKINS_URL|hostname}}${REALM:+@}${REALM}"
	if got := ResolveVars(spn, vars); got != "HTTP/jenkins.example.com@IPA.REDHAT.COM" {
		t.Errorf("ResolveVars SPN = %q, want HTTP/jenkins.example.com@IPA.REDHAT.COM", got)
	}
}

func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")

	yaml := `
plugin_dirs:
  - /opt/plugins
  - /home/user/plugins
output:
  format: toon
  toon_fallback: true
cache:
  backend: filesystem
  dir: /tmp/cache
`
	if err := os.WriteFile(cfgFile, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(cfg.PluginDirs) != 2 {
		t.Errorf("PluginDirs = %v, want 2 entries", cfg.PluginDirs)
	}
	if cfg.Output.Format != "toon" {
		t.Errorf("Output.Format = %q, want toon", cfg.Output.Format)
	}
	if cfg.Cache.Backend != "filesystem" {
		t.Errorf("Cache.Backend = %q, want filesystem", cfg.Cache.Backend)
	}
	// Defaults should still apply for unset fields
	if cfg.Plugins.ToolCallTimeout == 0 {
		t.Error("ToolCallTimeout should have default value")
	}
}

func TestLoadConfigMissing(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml", "/nonexistent")
	if err != nil {
		t.Fatalf("should not error on missing file: %v", err)
	}
	if cfg.Output.Format != "toon" {
		t.Errorf("should return defaults, got format=%q", cfg.Output.Format)
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.Plugins.MaxMessageSize != 10*1024*1024 {
		t.Errorf("MaxMessageSize = %d, want %d", cfg.Plugins.MaxMessageSize, 10*1024*1024)
	}
	if cfg.Output.Format != "toon" {
		t.Errorf("Output.Format = %q, want %q", cfg.Output.Format, "toon")
	}
	if cfg.Cache.Backend != "memory" {
		t.Errorf("Cache.Backend = %q, want %q", cfg.Cache.Backend, "memory")
	}
	if cfg.Tools.Discovery != "progressive" {
		t.Errorf("Tools.Discovery = %q, want progressive", cfg.Tools.Discovery)
	}

	for _, domain := range []string{
		"docs.googleapis.com", "www.googleapis.com",
		"gmail.googleapis.com",
	} {
		if v := cfg.HTTP.RateLimit.PerDomain[domain]; v != "300/m" {
			t.Errorf("PerDomain[%q] = %q, want %q", domain, v, "300/m")
		}
	}
}

// TestLoadConfigProfilesSectionStrict verifies that unknown fields in the
// profiles section are rejected: a misspelled "dir" would otherwise leave
// profiles.dir empty and silently disable profile filtering.
func TestLoadConfigProfilesSectionStrict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"valid section", "profiles:\n  dir: /etc/wtmcp/profiles.d\n  default: reader\n", false},
		{"empty section", "profiles:\n", false},
		{"misspelled dir", "profiles:\n  dri: /etc/wtmcp/profiles.d\n", true},
		{"unknown field", "profiles:\n  fallback: reader\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfgFile, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(cfgFile, dir)
			if tc.wantErr && err == nil {
				t.Fatal("expected error for unknown profiles field")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// TestLoadConfigWarnsUnknownTopLevelKey verifies that a misspelled section
// name such as "profile:" is reported rather than silently ignored.
func TestLoadConfigWarnsUnknownTopLevelKey(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("profile:\n  dir: /x\nread_only: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	if _, err := Load(cfgFile, dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `unknown top-level key "profile"`) {
		t.Errorf("expected warning for unknown key, got log:\n%s", out)
	}
	if strings.Contains(out, `"read_only"`) {
		t.Errorf("known key must not be reported, got log:\n%s", out)
	}
}

func TestLoadConfigPerDomainMerge(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
http:
  rate_limit:
    per_domain:
      custom.api.com: "50/m"
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if v := cfg.HTTP.RateLimit.PerDomain["custom.api.com"]; v != "50/m" {
		t.Errorf("user domain = %q, want %q", v, "50/m")
	}
	if v := cfg.HTTP.RateLimit.PerDomain["docs.googleapis.com"]; v != "300/m" {
		t.Errorf("google default lost: docs.googleapis.com = %q, want %q", v, "300/m")
	}
}

func TestLoadConfigPerDomainEmptyMap(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := "http:\n  rate_limit:\n    per_domain: {}"
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Verify that per_domain: {} still gets Google API defaults.
	// This is intentional: the elevated limits protect against
	// Google API rate rejection.
	for _, domain := range []string{
		"docs.googleapis.com",
		"www.googleapis.com",
		"gmail.googleapis.com",
	} {
		if v := cfg.HTTP.RateLimit.PerDomain[domain]; v != "300/m" {
			t.Errorf("%s = %q, want %q", domain, v, "300/m")
		}
	}
}

func TestLoadConfigPerDomainUserOverride(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
http:
  rate_limit:
    per_domain:
      docs.googleapis.com: "50/m"
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if v := cfg.HTTP.RateLimit.PerDomain["docs.googleapis.com"]; v != "50/m" {
		t.Errorf("user override lost: docs.googleapis.com = %q, want %q", v, "50/m")
	}
	if v := cfg.HTTP.RateLimit.PerDomain["www.googleapis.com"]; v != "300/m" {
		t.Errorf("other google default lost: www.googleapis.com = %q, want %q", v, "300/m")
	}
}

func TestLoadConfigToolDiscovery(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
tools:
  discovery: progressive
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Tools.Discovery != "progressive" {
		t.Errorf("Discovery = %q, want progressive", cfg.Tools.Discovery)
	}
}

func TestLoadConfigInvalidDiscovery(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
tools:
  discovery: lazy
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(cfgFile, dir)
	if err == nil {
		t.Fatal("expected error for invalid discovery value")
	}
}

func TestLoadConfigDisabledPlugins(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
plugins:
  disabled:
    - testing-farm
    - gitlab
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Plugins.Disabled) != 2 {
		t.Fatalf("Disabled = %v, want 2 entries", cfg.Plugins.Disabled)
	}
	if cfg.Plugins.Disabled[0] != "testing-farm" {
		t.Errorf("Disabled[0] = %q, want testing-farm", cfg.Plugins.Disabled[0])
	}
	if cfg.Plugins.Disabled[1] != "gitlab" {
		t.Errorf("Disabled[1] = %q, want gitlab", cfg.Plugins.Disabled[1])
	}
}

func TestLoadConfigDisabledPluginsDefault(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Plugins.Disabled != nil {
		t.Errorf("Disabled should default to nil, got %v", cfg.Plugins.Disabled)
	}
}

func TestLoadConfigTimeoutOrderingWarning(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")

	// http.timeout (90s) >= plugins.tool_call_timeout (60s) — should warn
	cfgYAML := `
http:
  timeout: 90s
plugins:
  tool_call_timeout: 60s
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Capture log output
	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Config should still load successfully
	if cfg.HTTP.Timeout != 90*time.Second {
		t.Errorf("HTTP.Timeout = %v, want 90s", cfg.HTTP.Timeout)
	}

	// Warning should have been logged
	if !strings.Contains(logBuf.String(), "http.timeout") {
		t.Error("expected warning about http.timeout >= tool_call_timeout")
	}
}

func TestLoadConfigElicitationStrictWarning(t *testing.T) {
	tests := []struct {
		name       string
		cfgYAML    string
		wantWarn   bool
		wantStrict bool
	}{
		{
			name: "elicitation disabled, strict unset: no warning",
			cfgYAML: `
security:
  elicitation: false
`,
			wantWarn:   false,
			wantStrict: true, // ElicitationStrictEnabled() still defaults to true
		},
		{
			name: "elicitation disabled, strict explicitly true: warn",
			cfgYAML: `
security:
  elicitation: false
  elicitation_strict: true
`,
			wantWarn:   true,
			wantStrict: true,
		},
		{
			name: "elicitation disabled, strict explicitly false: no warning",
			cfgYAML: `
security:
  elicitation: false
  elicitation_strict: false
`,
			wantWarn:   false,
			wantStrict: false,
		},
		{
			name: "elicitation enabled, strict true: no warning",
			cfgYAML: `
security:
  elicitation: true
  elicitation_strict: true
`,
			wantWarn:   false,
			wantStrict: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfgFile, []byte(tt.cfgYAML), 0o600); err != nil {
				t.Fatal(err)
			}

			var logBuf bytes.Buffer
			log.SetOutput(&logBuf)
			defer log.SetOutput(os.Stderr)

			cfg, err := Load(cfgFile, dir)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if got := cfg.Security.ElicitationStrictEnabled(); got != tt.wantStrict {
				t.Errorf("ElicitationStrictEnabled() = %v, want %v", got, tt.wantStrict)
			}
			if got := strings.Contains(
				logBuf.String(), "elicitation_strict"); got != tt.wantWarn {
				t.Errorf("warning logged = %v, want %v (log: %q)", got, tt.wantWarn, logBuf.String())
			}
		})
	}
}

func TestDefaultPluginDirs(t *testing.T) {
	userDir := "/tmp/test-user-plugins"

	t.Run("user plugins enabled", func(t *testing.T) {
		dirs := defaultPluginDirs(userDir, true)

		// User dir must be last
		if dirs[len(dirs)-1] != userDir {
			t.Errorf("last dir = %q, want user dir %q", dirs[len(dirs)-1], userDir)
		}

		// Must have at least 2 entries (some system path + user)
		if len(dirs) < 2 {
			t.Errorf("got %d dirs, want at least 2", len(dirs))
		}

		// No duplicates
		seen := make(map[string]bool)
		for _, d := range dirs {
			cleaned := filepath.Clean(d)
			if seen[cleaned] {
				t.Errorf("duplicate dir: %s", cleaned)
			}
			seen[cleaned] = true
		}
	})

	t.Run("user plugins disabled", func(t *testing.T) {
		dirs := defaultPluginDirs(userDir, false)

		// User dir must NOT be included
		for _, d := range dirs {
			if filepath.Clean(d) == filepath.Clean(userDir) {
				t.Errorf("user dir %q should not be included when disabled", userDir)
			}
		}

		// Must still have system paths
		if len(dirs) < 1 {
			t.Error("should have at least one system path")
		}
	})
}

func TestContainsPath(t *testing.T) {
	dirs := []string{"/usr/share/" + AppName + "/plugins", "/home/user/plugins"}

	if !containsPath(dirs, "/usr/share/"+AppName+"/plugins") {
		t.Error("should contain exact path")
	}
	if !containsPath(dirs, "/usr/share/"+AppName+"/plugins/") {
		t.Error("should match with trailing slash")
	}
	if containsPath(dirs, "/opt/plugins") {
		t.Error("should not contain unknown path")
	}
}

func TestDefaultConfigServerDefaults(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.Server.Transport != "stdio" {
		t.Errorf("Server.Transport = %q, want stdio", cfg.Server.Transport)
	}
	if cfg.Server.Host != "localhost" {
		t.Errorf("Server.Host = %q, want localhost", cfg.Server.Host)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("Server.Port = %d, want 8080", cfg.Server.Port)
	}
}

func TestLoadConfigServerSection(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
server:
  transport: streamable-http
  host: 0.0.0.0
  port: 9090
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.Transport != "streamable-http" {
		t.Errorf("Transport = %q, want streamable-http", cfg.Server.Transport)
	}
	if cfg.Server.Host != "0.0.0.0" {
		t.Errorf("Host = %q, want 0.0.0.0", cfg.Server.Host)
	}
	if cfg.Server.Port != 9090 {
		t.Errorf("Port = %d, want 9090", cfg.Server.Port)
	}
}

func TestLoadConfigServerPartialOverride(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
server:
  transport: streamable-http
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.Transport != "streamable-http" {
		t.Errorf("Transport = %q, want streamable-http", cfg.Server.Transport)
	}
	if cfg.Server.Host != "localhost" {
		t.Errorf("Host = %q, want localhost (default)", cfg.Server.Host)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("Port = %d, want 8080 (default)", cfg.Server.Port)
	}
}

func TestServerConfigValidate(t *testing.T) {
	valid := &ServerConfig{Transport: TransportStreamableHTTP, Host: "localhost", Port: 8080}
	if err := valid.Validate(); err != nil {
		t.Errorf("valid config should pass: %v", err)
	}

	invalid := &ServerConfig{Transport: "websocket", Host: "localhost", Port: 8080}
	if err := invalid.Validate(); err == nil {
		t.Error("invalid transport should fail")
	}

	badPort := &ServerConfig{Transport: TransportStdio, Host: "localhost", Port: 0}
	if err := badPort.Validate(); err == nil {
		t.Error("port 0 should fail")
	}

	emptyHost := &ServerConfig{Transport: TransportStreamableHTTP, Host: "", Port: 8080}
	if err := emptyHost.Validate(); err == nil {
		t.Error("empty host with streamable-http should fail")
	}

	stdioEmptyHost := &ServerConfig{Transport: TransportStdio, Host: "", Port: 8080}
	if err := stdioEmptyHost.Validate(); err != nil {
		t.Errorf("empty host with stdio should pass: %v", err)
	}
}

func TestLoadConfigServerInvalidTransport(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
server:
  transport: websocket
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgFile, dir)
	if err == nil {
		t.Fatal("expected error for invalid transport")
	}
	if !strings.Contains(err.Error(), "server.transport") {
		t.Errorf("error should mention server.transport, got: %v", err)
	}
}

func TestLoadConfigServerInvalidPort(t *testing.T) {
	tests := []struct {
		name string
		port string
	}{
		{"zero", "0"},
		{"negative", "-1"},
		{"too high", "99999"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := filepath.Join(dir, "config.yaml")
			cfgYAML := fmt.Sprintf("server:\n  port: %s\n", tt.port)
			if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := Load(cfgFile, dir)
			if err == nil {
				t.Fatalf("expected error for port %s", tt.port)
			}
			if !strings.Contains(err.Error(), "server.port") {
				t.Errorf("error should mention server.port, got: %v", err)
			}
		})
	}
}

func TestLoadConfigServerEmptyHost(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	cfgYAML := `
server:
  transport: streamable-http
  host: ""
`
	if err := os.WriteFile(cfgFile, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Load(cfgFile, dir)
	if err == nil {
		t.Fatal("expected error for empty host with streamable-http")
	}
	if !strings.Contains(err.Error(), "server.host") {
		t.Errorf("error should mention server.host, got: %v", err)
	}
}

func TestExtractVarRefs(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"no refs here", nil},
		{"$$escaped", nil},
		{"${MY_VAR}", []string{"MY_VAR"}},
		{"${A}${B}", []string{"A", "B"}},
		{"prefix ${A:-default} suffix", []string{"A"}},
		{"${A:+value}", []string{"A"}},
		{"${A|hostname}", []string{"A"}},
		{"${A:-${B}}", []string{"A", "B"}},
		{"${A:-${B:-${C}}}", []string{"A", "B", "C"}},
		// Trailing |hostname is checked before positional operators by
		// BOTH parsers — the extractor must report the var the resolver
		// actually reads ("A:-b"), not the pre-operator name.
		{"${A:-b|hostname}", []string{"A:-b"}},
		{"${A:+b|hostname}", []string{"A:+b"}},
		{"${A|hostname:-b}", []string{"A|hostname"}},
	}
	for _, tt := range tests {
		got := ExtractVarRefs(tt.in)
		if len(got) != len(tt.want) {
			t.Errorf("ExtractVarRefs(%q) = %v, want %v", tt.in, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("ExtractVarRefs(%q)[%d] = %q, want %q", tt.in, i, got[i], tt.want[i])
			}
		}
	}
}

// TestLoadConfigRejectsMultiDocument verifies that config.yaml content
// after a "---" separator is an error rather than silently dropped.
func TestLoadConfigRejectsMultiDocument(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"single document", "read_only: true\n", false},
		{"leading separator", "---\nread_only: true\n", false},
		{"empty file", "", false},
		{"comments only", "# nothing\n", false},
		{"profiles in second document", "read_only: true\n---\nprofiles:\n  default: ro\n", true},
		{"trailing separator", "read_only: true\n---\n", true},
		{"invalid second document", "read_only: true\n---\n: [\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgFile := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(cfgFile, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(cfgFile, dir)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "multi-document") {
					t.Fatalf("expected multi-document error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// TestLoadConfigCollectsWarnings verifies that Load returns its warnings
// in Config.Warnings so callers that discard the log can report them.
func TestLoadConfigCollectsWarnings(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("profile:\n  dir: /x\nread_only: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	cfg, err := Load(cfgFile, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], `unknown top-level key "profile"`) {
		t.Errorf("Warnings = %q, want one unknown-key warning", cfg.Warnings)
	}
}

func TestLoadPluginsLazyStart(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	content := "plugins:\n  lazy_start: true\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath, dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Plugins.LazyStart {
		t.Error("Plugins.LazyStart = false, want true")
	}

	// Default is off.
	cfg, err = Load(filepath.Join(dir, "missing.yaml"), dir)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.Plugins.LazyStart {
		t.Error("Plugins.LazyStart default = true, want false")
	}
}
