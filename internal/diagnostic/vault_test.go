package diagnostic

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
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

// decryptStatusFixture builds a workdir with plugins.lazy_start, an
// encrypted env.d group, and an encrypted credential file, returning
// the workdir path.
func decryptStatusFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	pwFile := filepath.Join(dir, "pw")
	if err := os.WriteFile(pwFile, []byte("sekret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}
	enc, err := vault.Encrypt([]byte("GRP_TOKEN=grp-secret\n"), []byte("sekret"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "grp.env"), enc, 0o600); err != nil {
		t.Fatal(err)
	}

	credDir := filepath.Join(dir, "credentials", "grp")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "creds.json"), enc, 0o600); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "plugins:\n  lazy_start: true\nsecrets:\n  vault_password_file: " + pwFile +
		"\ncredentials_dir: " + filepath.Join(dir, "credentials") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestPrintVaultStatus_EagerEnvDecrypts pins the check --decrypt
// contract: with EagerEnv the per-group decryption checks and the
// credential-file section run despite plugins.lazy_start. Before the
// DiscoveryResult.LazyStart fix, the output still claimed "cold" and
// skipped both sections.
func TestPrintVaultStatus_EagerEnvDecrypts(t *testing.T) {
	dir := decryptStatusFixture(t)

	result, err := plugin.Discover(plugin.DiscoveryOptions{
		WorkdirOverride: dir,
		EagerEnv:        true, // == wtmcpctl check --decrypt
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	defer result.Close()

	var buf bytes.Buffer
	PrintVaultStatus(&buf, result)
	got := buf.String()

	if !strings.Contains(got, "decryption ok") {
		t.Errorf("eager env must report decryption status; output:\n%s", got)
	}
	if strings.Contains(got, "cold") {
		t.Errorf("eager env must not claim groups are cold; output:\n%s", got)
	}
	if !strings.Contains(got, "credential files:") {
		t.Errorf("eager env must include the credential-file section; output:\n%s", got)
	}
	if !strings.Contains(got, "grp/creds.json (encrypted") {
		t.Errorf("credential file entry missing; output:\n%s", got)
	}
}

// TestPrintVaultStatus_LazyColdNoDecrypt is the lazy twin: without
// EagerEnv the groups report cold, no decryption runs, and the
// credential-file section lists its files cold instead of
// vanishing — a corrupt file must stay visible in plain check.
func TestPrintVaultStatus_LazyColdNoDecrypt(t *testing.T) {
	dir := decryptStatusFixture(t)

	result, err := plugin.Discover(plugin.DiscoveryOptions{
		WorkdirOverride: dir,
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	defer result.Close()

	var buf bytes.Buffer
	PrintVaultStatus(&buf, result)
	got := buf.String()

	if !strings.Contains(got, "cold — lazy start; decrypts on first use") {
		t.Errorf("lazy discovery must mark groups cold; output:\n%s", got)
	}
	if strings.Contains(got, "decryption ok") {
		t.Errorf("lazy discovery must not run decrypt checks; output:\n%s", got)
	}
	if !strings.Contains(got, "credential files:") {
		t.Errorf("lazy discovery must list the credential-file section (cold); output:\n%s", got)
	}
	if !strings.Contains(got, "creds.json (encrypted, cold — lazy start; decrypts on first use)") {
		t.Errorf("credential files must be listed cold; output:\n%s", got)
	}
}

func TestPrintEnvGroups_LazyColdInventory(t *testing.T) {
	// Under lazy start the env groups are not loaded (no unlock
	// ceremony in a diagnostic), but the inventory must not read as
	// "no credentials configured": the groups list cold from the
	// directory, which costs no vault password.
	dir := decryptStatusFixture(t)

	result, err := plugin.Discover(plugin.DiscoveryOptions{
		WorkdirOverride: dir,
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	defer result.Close()

	var buf bytes.Buffer
	PrintEnvGroups(&buf, result)
	got := buf.String()

	if !strings.Contains(got, "env groups: 1 (cold — lazy start; decrypts on first use)") {
		t.Errorf("lazy check must count the cold group, output:\n%s", got)
	}
	if !strings.Contains(got, "  - grp\n") {
		t.Errorf("lazy check must list the group name, output:\n%s", got)
	}
}

func TestDiscover_LazyStillChecksEnvDirPermissions(t *testing.T) {
	// The env.d directory permission gate costs no vault
	// password: under lazy start it must still run, or plain
	// `check` reports a clean bill of health for a world-readable
	// env.d — the exact misconfiguration the gate exists to catch.
	dir := decryptStatusFixture(t)
	if err := os.Chmod(filepath.Join(dir, "env.d"), 0o755); err != nil { //nolint:gosec // intentionally insecure for test
		t.Fatalf("chmod: %v", err)
	}

	result, err := plugin.Discover(plugin.DiscoveryOptions{
		WorkdirOverride: dir,
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	defer result.Close()

	if result.EnvDirError == "" {
		t.Fatal("lazy discovery must still surface the env.d directory permission error")
	}
	if !strings.Contains(result.EnvDirError, "0755") {
		t.Fatalf("env dir error = %q; want the mode error", result.EnvDirError)
	}

	var buf bytes.Buffer
	PrintEnvGroups(&buf, result)
	if !strings.Contains(buf.String(), "env.d directory error:") {
		t.Errorf("lazy check output must carry the directory error, output:\n%s", buf.String())
	}
}
