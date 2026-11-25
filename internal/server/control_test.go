package server

import (
	"context"
	"encoding/json"
	"github.com/LeGambiArt/wtmcp/internal/cache"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/proxy"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidCommandName(t *testing.T) {
	valid := []string{
		"reload-jira",
		"list",
		"reload-google-calendar",
		"reload-all",
		"reload",
		"a",
		"test-123",
	}
	for _, name := range valid {
		if !validCommandName.MatchString(name) {
			t.Errorf("expected %q to be valid", name)
		}
	}

	invalid := []string{
		"../../etc/passwd",
		"UPPER",
		"has space",
		"has.dot",
		"unicode-日本語",
		"-leading-dash",
		"",
		"reload\x00-jira",
	}
	for _, name := range invalid {
		if validCommandName.MatchString(name) {
			t.Errorf("expected %q to be invalid", name)
		}
	}
}

func TestParseCommand(t *testing.T) {
	tests := []struct {
		input      string
		wantAction string
		wantPlugin string
	}{
		{"reload-jira", "reload", "jira"},
		{"reload-all", "reload", "all"},
		{"reload-google-calendar", "reload", "google-calendar"},
		{"list", "list", ""},
		{"reload", "reload", ""},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			action, plugin := parseCommand(tt.input)
			if action != tt.wantAction {
				t.Errorf("action = %q, want %q", action, tt.wantAction)
			}
			if plugin != tt.wantPlugin {
				t.Errorf("plugin = %q, want %q", plugin, tt.wantPlugin)
			}
		})
	}
}

// TestControlWatcher_ReloadResultFiles pins the result-file
// surfaces (Premise 7): the reload paths write operator-facing JSON
// under {workdir}/control/results/, and the vault-source masking is
// the only thing keeping broker argv, stderr tails, and host paths
// out of them. Both branches (single-plugin and reload-all) are
// covered: a real failing broker for the vault masking, and a
// manifest error for the non-vault path.
func TestControlWatcher_ReloadResultFiles(t *testing.T) {
	workdir := t.TempDir()
	envDir := filepath.Join(workdir, "env.d")
	pluginDir := filepath.Join(workdir, "cold-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}
	// Encrypted env group: the reload's re-attempt reaches the
	// broker and fails for real.
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	enc, err := vault.Encrypt([]byte("COLD_TOKEN=secret\n"), []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "cold.env"), enc, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := `name: cold-plugin
version: "1.0.0"
description: "cold"
execution: persistent
handler: ./handler.sh
credential_group: cold
tools:
  - name: cold_tool
    description: "a tool"
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(manifest), 0o644); err != nil { //nolint:gosec // test config
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "handler.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil { //nolint:gosec // test handler
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Plugins.LazyStart = true
	// A broker that fails fast: the reload's re-attempt surfaces a
	// REAL vault-source failure chain (argv + exit status) that the
	// masking must keep out of the result file.
	cfg.Secrets.VaultPasswordCommand = []string{"/bin/false"}
	resolve, closer := config.ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	mgr := plugin.NewManager(nil, proxy.New(nil, cfg.Plugins.MaxMessageSize, cfg.HTTP.Timeout),
		cache.NewMemoryStore(), cfg, nil, nil, "", workdir, envDir,
		config.EnvLoadOptions{VaultPassword: resolve}, "")
	if err := mgr.Discover([]string{workdir}, ""); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := mgr.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	mgr.StartPending(context.Background())
	// A second plugin whose reload fails WITHOUT a vault reason:
	// the manifest-error path carries the text (scrubbing is the
	// auditor's job; the nil auditor here means verbatim).
	mgr.SetManifest("other", &plugin.Manifest{
		Name: "other",
		Tools: []plugin.ToolDef{
			{Name: "other_tool", Description: "t", Access: "read"},
		},
	})
	mgr.SetManifestError("other", "boom: /tmp/secret-path leaked")

	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, nil, nil, true)

	// First use disables the plugin with the real vault failure
	// (the broker fails), so the reload re-attempt below surfaces
	// the failure chain the masking must keep out of the result
	// file.
	if err := mgr.StartCold(context.Background(), "cold-plugin"); err == nil {
		t.Fatal("cold start must fail: the broker fails")
	}
	w := NewControlWatcher(workdir, srv, mgr, cfg, index, nil, nil, nil, nil, nil, "stdio")
	if err := os.MkdirAll(w.commandsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(w.resultsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	run := func(name string) map[string]any {
		t.Helper()
		cmdPath := filepath.Join(w.commandsDir, name)
		if err := os.WriteFile(cmdPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w.processCommand(name)
		raw, err := os.ReadFile(filepath.Join(w.resultsDir, name+".json")) //nolint:gosec // test fixture path under t.TempDir
		if err != nil {
			t.Fatalf("result file for %s: %v", name, err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		return result
	}

	// Single-plugin branch: the vault failure is masked in the
	// result file — no broker argv, no exit status chain.
	single := run("reload-cold-plugin")
	singleErr, _ := single["error"].(string)
	if singleErr == "" {
		t.Fatalf("single reload must fail: %v", single)
	}
	if !strings.Contains(singleErr, "vault password source failed") {
		t.Errorf("masked text missing: %s", singleErr)
	}
	if strings.Contains(singleErr, "/bin/false") || strings.Contains(singleErr, "exit status") {
		t.Errorf("result file leaks the broker chain: %s", singleErr)
	}

	// reload-all branch: the same masking under the per-plugin
	// failed map, plus a non-vault error carried verbatim (scrubbed
	// only by the auditor, nil here).
	mgr.SetManifestError("other", "boom: /tmp/secret-path leaked")
	all := run("reload-all")
	failed, _ := all["failed"].(map[string]any)
	if len(failed) == 0 {
		t.Fatalf("reload-all must record failures: %v", all)
	}
	vaultMsg, _ := failed["cold-plugin"].(string)
	if vaultMsg == "" || !strings.Contains(vaultMsg, "vault password source failed") {
		t.Errorf("reload-all vault failure must be masked, got: %q", vaultMsg)
	}
	if strings.Contains(vaultMsg, "/bin/false") {
		t.Errorf("reload-all result leaks the broker argv: %s", vaultMsg)
	}
	otherMsg, _ := failed["other"].(string)
	if otherMsg == "" || !strings.Contains(otherMsg, "/tmp/secret-path") {
		t.Errorf("non-vault error must be carried (scrubbing is the auditor's job), got: %q", otherMsg)
	}
	if status, _ := all["status"].(string); status != "partial" {
		t.Errorf("status = %q, want partial", status)
	}
}
