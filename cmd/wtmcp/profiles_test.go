package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/profile"
)

func TestSetupProfilesDirectorySelection(t *testing.T) {
	workdir := t.TempDir()

	t.Run("missing default directory remains optional", func(t *testing.T) {
		resolver, err := setupProfiles(&config.Config{}, workdir, nil)
		if err != nil || resolver == nil || resolver.Configured() {
			t.Fatalf("default directory: resolver=%v, err=%v", resolver, err)
		}
	})

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"missing explicit directory", filepath.Join(workdir, "missing")},
		{"empty explicit directory", workdir},
		{"unset environment variable", "${WTMCP_TEST_MISSING_PROFILE_DIR}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unset environment variable" {
				t.Setenv("WTMCP_TEST_MISSING_PROFILE_DIR", "")
			}
			cfg := &config.Config{}
			cfg.Profiles.Dir = tc.dir
			if resolver, err := setupProfiles(cfg, workdir, nil); err == nil {
				t.Fatalf("expected startup error, got resolver=%v", resolver)
			}
		})
	}

	t.Run("explicit directory with profile loads", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "profile.yaml"), []byte("definitions:\n  limited:\n    allow:\n      '*': ['.*']\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{}
		cfg.Profiles.Dir = dir
		resolver, err := setupProfiles(cfg, workdir, nil)
		if err != nil || resolver == nil || !resolver.Configured() {
			t.Fatalf("explicit directory: resolver=%v, err=%v", resolver, err)
		}
	})
}

// fakePlugins satisfies profile.PluginLister for setupProfiles tests.
type fakePlugins []string

func (f fakePlugins) Manifests() map[string]*plugin.Manifest {
	m := make(map[string]*plugin.Manifest, len(f))
	for _, name := range f {
		m[name] = &plugin.Manifest{Name: name}
	}
	return m
}

// TestSetupProfilesWarnsOnUnknownPluginRef verifies that startup checks
// plugin keys against discovered plugins. A misspelled deny key never
// matches, so without the warning the deny would silently do nothing.
func TestSetupProfilesWarnsOnUnknownPluginRef(t *testing.T) {
	dir := t.TempDir()
	body := "definitions:\n" +
		"  agent:\n" +
		"    allow:\n      '*': ['.*']\n" +
		"    deny:\n      gitlba: ['.*_delete_.*']\n"
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Profiles.Dir = dir

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	if _, err := setupProfiles(cfg, t.TempDir(), fakePlugins{"gitlab", "jira"}); err != nil {
		t.Fatalf("unknown plugin refs must not abort startup: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `deny references unknown plugin "gitlba"`) ||
		!strings.Contains(out, `did you mean "gitlab"?`) {
		t.Fatalf("expected unknown-plugin warning with suggestion, got log:\n%s", out)
	}
}

// newTestResolver builds a resolver with two profiles ("read-only" and
// "full") and the given default profile name.
func newTestResolver(t *testing.T, defaultProfile string) *profile.Resolver {
	t.Helper()
	loaded := &config.ProfileLoadResult{
		Definitions: map[string]config.ProfileDefinition{
			"read-only": {Allow: map[string][]string{"*": {"_get_.*"}}},
			"full":      {Allow: map[string][]string{"*": {".*"}}},
		},
	}
	r, err := profile.NewResolver(defaultProfile, loaded)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	return r
}

func TestResolveStdioFilter(t *testing.T) {
	tests := []struct {
		name           string
		defaultProfile string
		profileFlag    string
		wantProfile    string // filter.Name(); "" means nil filter (fail-open)
		wantErr        bool
	}{
		{
			name:           "no flag, no default => fail-open (nil filter)",
			defaultProfile: "",
			profileFlag:    "",
			wantProfile:    "",
		},
		{
			name:           "no flag, default set => default profile applied",
			defaultProfile: "read-only",
			profileFlag:    "",
			wantProfile:    "read-only",
		},
		{
			name:           "flag set => flag profile applied",
			defaultProfile: "",
			profileFlag:    "full",
			wantProfile:    "full",
		},
		{
			name:           "flag overrides default",
			defaultProfile: "read-only",
			profileFlag:    "full",
			wantProfile:    "full",
		},
		{
			name:           "flag names undefined profile => error",
			defaultProfile: "read-only",
			profileFlag:    "nope",
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestResolver(t, tt.defaultProfile)
			filter, err := resolveStdioFilter(r, tt.profileFlag)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got filter=%v", profile.FilterName(filter))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantProfile == "" {
				if filter != nil {
					t.Fatalf("expected nil filter (fail-open), got %q", filter.Name())
				}
				return
			}
			if filter == nil {
				t.Fatalf("expected filter %q, got nil (fail-open)", tt.wantProfile)
			}
			if got := filter.Name(); got != tt.wantProfile {
				t.Fatalf("filter = %q, want %q", got, tt.wantProfile)
			}
		})
	}
}

// TestProfileTransportOptionsStdioDefault verifies the end-to-end wiring:
// with a default profile configured and no --profile flag, stdio gets a
// transport option (the filter is injected), and with neither, it does
// not (fail-open).
func TestProfileTransportOptionsStdioDefault(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.Transport = config.TransportStdio

	t.Run("default profile yields a transport option", func(t *testing.T) {
		r := newTestResolver(t, "read-only")
		opts, err := profileTransportOptions(cfg, r, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(opts) != 1 {
			t.Fatalf("expected 1 transport option, got %d", len(opts))
		}
	})

	t.Run("no default, no flag stays fail-open", func(t *testing.T) {
		r := newTestResolver(t, "")
		opts, err := profileTransportOptions(cfg, r, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts != nil {
			t.Fatalf("expected no transport options (fail-open), got %d", len(opts))
		}
	})
}

// TestProfileTransportOptionsWarnsUnprofiledHTTP verifies that a network
// transport started without profiles logs a warning: that state is also
// what a misconfigured profiles section produces.
func TestProfileTransportOptionsWarnsUnprofiledHTTP(t *testing.T) {
	r, err := profile.NewResolver("", &config.ProfileLoadResult{})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	for _, tc := range []struct {
		transport string
		wantWarn  bool
	}{
		{config.TransportStreamableHTTP, true},
		{config.TransportStdio, false},
	} {
		t.Run(tc.transport, func(t *testing.T) {
			var buf bytes.Buffer
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			cfg := &config.Config{}
			cfg.Server.Transport = tc.transport
			opts, err := profileTransportOptions(cfg, r, "")
			if err != nil || opts != nil {
				t.Fatalf("unconfigured resolver: opts=%v err=%v", opts, err)
			}
			if got := strings.Contains(buf.String(), "no profiles configured"); got != tc.wantWarn {
				t.Fatalf("warning logged = %v, want %v; log:\n%s", got, tc.wantWarn, buf.String())
			}
		})
	}
}

// TestProfileTransportOptionsHTTPClientAuth verifies that profiles on the
// streamable-http transport require client_auth: require. Anything weaker
// lets a client connect without a certificate and fall through to the
// default profile. client_auth: none with a server cert is a valid TLS
// config, so only this transport-level check catches the combination.
func TestProfileTransportOptionsHTTPClientAuth(t *testing.T) {
	r := newTestResolver(t, "read-only")
	for _, tc := range []struct {
		name    string
		tls     *config.ServerTLSConfig
		wantErr bool
	}{
		{"no TLS", nil, true},
		{"client_auth none", &config.ServerTLSConfig{ClientAuth: config.ClientAuthNone}, true},
		{"client_auth request", &config.ServerTLSConfig{ClientAuth: config.ClientAuthRequest}, true},
		{"client_auth require", &config.ServerTLSConfig{ClientAuth: config.ClientAuthRequire}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Server.Transport = config.TransportStreamableHTTP
			cfg.Server.TLS = tc.tls
			opts, err := profileTransportOptions(cfg, r, "")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected client_auth error, got %d options", len(opts))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(opts) != 1 {
				t.Fatalf("expected the HTTP context option, got %d options", len(opts))
			}
		})
	}
}

// TestServeRejectsMisspelledProfilesOnHTTP is a regression test for a
// config.yaml whose "profiles:" heading is misspelled: the section is
// ignored with only a warning, no profiles load, and streamable-http
// started on plain HTTP with every tool exposed and no client_auth check.
func TestServeRejectsMisspelledProfilesOnHTTP(t *testing.T) {
	workdir := t.TempDir()
	profilesDir := filepath.Join(workdir, "policy")
	if err := os.MkdirAll(profilesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(workdir, "config.yaml")
	content := "profiels:\n  dir: " + profilesDir + "\nserver:\n  transport: streamable-http\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	cfg, err := config.Load(configPath, workdir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	resolver, err := setupProfiles(cfg, workdir, nil)
	if err != nil {
		t.Fatalf("setupProfiles: %v", err)
	}
	if resolver.Configured() {
		t.Fatal("precondition: the misspelled section must leave profiles unconfigured")
	}
	_, err = profileTransportOptions(cfg, resolver, "")
	if err == nil || !strings.Contains(err.Error(), `"profiels"`) {
		t.Fatalf("expected an error naming the misspelled key, got %v", err)
	}

	// The same config on stdio only warns (via the unknown-key warning).
	cfg.Server.Transport = config.TransportStdio
	if _, err := profileTransportOptions(cfg, resolver, ""); err != nil {
		t.Fatalf("stdio should not be rejected: %v", err)
	}
}

// TestWarnForcedStdio is a regression test for the bare 'wtmcp' command
// overriding a streamable-http + profiles config with stdio, exposing
// every tool, with the only notice in the log file. The warning must reach
// stderr in exactly that case and stay quiet otherwise.
func TestWarnForcedStdio(t *testing.T) {
	unconfigured, err := profile.NewResolver("", &config.ProfileLoadResult{})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	for _, tc := range []struct {
		name        string
		transport   string
		resolver    *profile.Resolver
		profileFlag string
		wantWarn    bool
	}{
		{"http config with profiles, no profile selected", config.TransportStreamableHTTP, newTestResolver(t, ""), "", true},
		{"profiles.default set", config.TransportStreamableHTTP, newTestResolver(t, "read-only"), "", false},
		{"--profile set", config.TransportStreamableHTTP, newTestResolver(t, ""), "read-only", false},
		{"stdio config", config.TransportStdio, newTestResolver(t, ""), "", false},
		{"no profiles configured", config.TransportStreamableHTTP, unconfigured, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log.SetOutput(&bytes.Buffer{})
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			var stderr bytes.Buffer
			warnForcedStdio(&stderr, tc.transport, tc.resolver, tc.profileFlag)
			got := strings.Contains(stderr.String(), "every tool is visible")
			if got != tc.wantWarn {
				t.Fatalf("warned = %v, want %v; stderr: %q", got, tc.wantWarn, stderr.String())
			}
		})
	}
}
