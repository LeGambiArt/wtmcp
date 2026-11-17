package diagnostic

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
)

func TestVaultPasswordSource_File(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordFile = "/tmp/vault-pass"

	got := VaultPasswordSource(cfg)
	want := "file (/tmp/vault-pass)"
	if got != want {
		t.Errorf("VaultPasswordSource = %q, want %q", got, want)
	}
}

func TestVaultPasswordSource_VaultIDs(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultIDs = map[string]string{"prod": "/tmp/prod-pass"}

	got := VaultPasswordSource(cfg)
	if got != "vault IDs" {
		t.Errorf("VaultPasswordSource = %q, want %q", got, "vault IDs")
	}
}

func TestVaultPasswordSource_EnvVar(t *testing.T) {
	t.Setenv("WTMCP_VAULT_PASSWORD", "secret")

	cfg := &config.Config{}
	got := VaultPasswordSource(cfg)
	if got != "env var (WTMCP_VAULT_PASSWORD)" {
		t.Errorf("VaultPasswordSource = %q, want %q", got, "env var (WTMCP_VAULT_PASSWORD)")
	}
}

func TestVaultPasswordSource_EnvVarFile(t *testing.T) {
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", "/tmp/vault-pass")

	cfg := &config.Config{}
	got := VaultPasswordSource(cfg)
	if got != "env var file (/tmp/vault-pass)" {
		t.Errorf("VaultPasswordSource = %q, want %q", got, "env var file (/tmp/vault-pass)")
	}
}

func TestVaultPasswordSource_Command(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordCommand = []string{"/usr/bin/vault-broker", "decrypt", "~/.config/wtmcp/vault.age"}

	got := VaultPasswordSource(cfg)
	want := "command (/usr/bin/vault-broker decrypt ~/.config/wtmcp/vault.age)"
	if got != want {
		t.Errorf("VaultPasswordSource = %q, want %q", got, want)
	}
}

func TestVaultPasswordSource_Keyring(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordKeyring = "default"

	got := VaultPasswordSource(cfg)
	want := "keyring (wtmcp.__vault__/default)"
	if got != want {
		t.Errorf("VaultPasswordSource = %q, want %q", got, want)
	}
}

func TestVaultPasswordSource_NotConfigured(t *testing.T) {
	cfg := &config.Config{}

	got := VaultPasswordSource(cfg)
	if got != "not configured" {
		t.Errorf("VaultPasswordSource = %q, want %q", got, "not configured")
	}
}

func TestVaultPasswordSource_EnvVarTakesPrecedence(t *testing.T) {
	// Resolution order: env var > env var file > command > keyring >
	// config file. The labeler must report the first configured
	// source, not the strongest-looking config field.
	t.Setenv("WTMCP_VAULT_PASSWORD", "secret")

	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordCommand = []string{"/usr/bin/vault-broker"}
	cfg.Secrets.VaultPasswordKeyring = "default"
	cfg.Secrets.VaultPasswordFile = "/tmp/vault-pass"
	cfg.Secrets.VaultIDs = map[string]string{"prod": "/tmp/prod-pass"}

	if got := VaultPasswordSource(cfg); got != "env var (WTMCP_VAULT_PASSWORD)" {
		t.Errorf("env var should take precedence, got %q", got)
	}
}

func TestVaultPasswordSource_CommandBeatsKeyringAndFile(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordCommand = []string{"/usr/bin/vault-broker"}
	cfg.Secrets.VaultPasswordKeyring = "default"
	cfg.Secrets.VaultPasswordFile = "/tmp/vault-pass"

	if got := VaultPasswordSource(cfg); got != "command (/usr/bin/vault-broker)" {
		t.Errorf("command should take precedence over keyring and file, got %q", got)
	}
}

func TestVaultPasswordSource_KeyringBeatsFile(t *testing.T) {
	cfg := &config.Config{}
	cfg.Secrets.VaultPasswordKeyring = "default"
	cfg.Secrets.VaultPasswordFile = "/tmp/vault-pass"

	if got := VaultPasswordSource(cfg); got != "keyring (wtmcp.__vault__/default)" {
		t.Errorf("keyring should take precedence over file, got %q", got)
	}
}

func TestPrintEnvGroups_Sorted(t *testing.T) {
	result := &plugin.DiscoveryResult{
		EnvGroups: map[string]map[string]string{
			"zeta":  {"K": "V"},
			"alpha": {"K": "V"},
			"mid":   {"K": "V"},
		},
	}

	var buf bytes.Buffer
	PrintEnvGroups(&buf, result)

	got := buf.String()
	want := "env groups: 3\n  - alpha\n  - mid\n  - zeta\n"
	if got != want {
		t.Errorf("PrintEnvGroups output:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrintEnvGroups_WithErrors(t *testing.T) {
	result := &plugin.DiscoveryResult{
		EnvGroups: map[string]map[string]string{},
		EnvErrors: map[string]string{
			"beta":  "permission denied",
			"alpha": "file not found",
		},
	}

	var buf bytes.Buffer
	PrintEnvGroups(&buf, result)

	got := buf.String()
	if !bytes.Contains([]byte(got), []byte("alpha: file not found")) {
		t.Error("expected alpha error in output")
	}
	if !bytes.Contains([]byte(got), []byte("beta: permission denied")) {
		t.Error("expected beta error in output")
	}
}

func TestPrintVaultStatus_NoVault(t *testing.T) {
	result := &plugin.DiscoveryResult{
		Config: &config.Config{},
	}

	var buf bytes.Buffer
	PrintVaultStatus(&buf, result)

	got := buf.String()
	if got != "vault password: not configured\n" {
		t.Errorf("PrintVaultStatus = %q, want %q", got, "vault password: not configured\n")
	}
}

func TestPrintCredentialFileStatus_ReadError(t *testing.T) {
	dir := t.TempDir()
	groupDir := filepath.Join(dir, "testgroup")
	if err := os.Mkdir(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(groupDir, "creds.json")
	if err := os.WriteFile(credFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(credFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(credFile, 0o600) })

	cfg := &config.Config{CredentialsDir: dir}
	resolver := func(_ string) ([]byte, error) {
		return []byte("pw"), nil
	}

	var buf bytes.Buffer
	PrintCredentialFileStatus(&buf, cfg, resolver, nil)

	got := buf.String()
	if got != "" && !bytes.Contains([]byte(got), []byte("read error")) {
		t.Errorf("expected empty output or read error, got: %q", got)
	}
}

func TestVaultPasswordSource_ConsumedSource(t *testing.T) {
	// After discovery resolved with WTMCP_VAULT_PASSWORD, the env
	// var is unset — the labeler must still report what actually
	// answered instead of "not configured".
	t.Setenv("WTMCP_VAULT_PASSWORD", "consumed-secret")

	cfg := &config.Config{}
	resolve, closer := config.ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	if _, err := resolve(""); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if val, ok := os.LookupEnv("WTMCP_VAULT_PASSWORD"); ok {
		t.Fatalf("env var should be consumed, still set: %q", val)
	}

	got := effectiveVaultPasswordSource(cfg, closer)
	if got != "env var (consumed)" {
		t.Errorf("effectiveVaultPasswordSource = %q, want %q", got, "env var (consumed)")
	}

	// No resolver activity: falls back to the static labeler.
	if got := effectiveVaultPasswordSource(cfg, nil); got != "not configured" {
		t.Errorf("nil closer: got %q, want %q", got, "not configured")
	}
}

func TestVaultIDFromData(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"vault 1.1 has no ID", []byte("$ANSIBLE_VAULT;1.1;AES256\nabc"), ""},
		{"vault 1.2 with ID", []byte("$ANSIBLE_VAULT;1.2;AES256;prod\nabc"), "prod"},
		{"plaintext", []byte("KEY=value\n"), ""},
		{"wtmcp vault format", []byte("$WTMCP_VAULT;1;AES256GCM\nabc"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vaultIDFromData(tt.data); got != tt.want {
				t.Errorf("vaultIDFromData = %q, want %q", got, tt.want)
			}
		})
	}
}
