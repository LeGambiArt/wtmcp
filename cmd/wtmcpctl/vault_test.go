package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
)

// resetVaultCLIGlobals restores the package-level flags the vault
// commands read; tests mutate them directly.
func resetVaultCLIGlobals(t *testing.T) (restore func()) {
	t.Helper()
	savedFile, savedAsk, savedWorkdir := vaultPasswordFile, vaultAskPass, globalWorkdir
	savedID, savedFormat, savedCheck := vaultID, vaultFormat, vaultCheckOnly
	vaultPasswordFile, vaultAskPass, globalWorkdir = "", false, ""
	vaultID, vaultFormat, vaultCheckOnly = "", "ansible", false
	return func() {
		vaultPasswordFile, vaultAskPass, globalWorkdir = savedFile, savedAsk, savedWorkdir
		vaultID, vaultFormat, vaultCheckOnly = savedID, savedFormat, savedCheck
	}
}

func TestResolveVaultCLIPassword_AskPassOutranksConfigSource(t *testing.T) {
	// A broken configured source must not make --ask-vault-pass a
	// dead end: the explicit flag outranks config sources, so the
	// operator always has the manual escape hatch.
	restore := resetVaultCLIGlobals(t)
	defer restore()

	t.Setenv("WTMCP_VAULT_PASSWORD", "") // empty: skipped

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	// A command source that will fail if consulted (missing
	// binary), proving the prompt path is taken instead.
	content := "secrets:\n  vault_password_command: [\"/nonexistent/vault-broker\"]\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	globalWorkdir = dir
	vaultAskPass = true

	pws, err := newCLIVaultPasswords(false)
	if err == nil {
		pws.cleanup()
		t.Fatal("expected the prompt to fail (stdin is not a terminal in tests)")
	}
	// The prompt was reached: the error comes from reading the
	// password, not from the (failing) config source.
	if strings.Contains(err.Error(), "vault password source failed") ||
		strings.Contains(err.Error(), "/nonexistent/vault-broker") {
		t.Fatalf("ask-pass did not outrank the config source: %v", err)
	}
}

func TestResolveVaultCLIPassword_ConfigLoadErrorIsLoud(t *testing.T) {
	// An invalid config (here: relative argv[0], the security
	// requirement) must surface its validation error, not silently
	// fall through to a prompt or a no-source error.
	restore := resetVaultCLIGlobals(t)
	defer restore()

	t.Setenv("WTMCP_VAULT_PASSWORD", "")

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	content := "secrets:\n  vault_password_command: [\"chaveiro\", \"decrypt\"]\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	globalWorkdir = dir

	_, err := newCLIVaultPasswords(false)
	if err == nil {
		t.Fatal("expected load error")
	}
	if !strings.Contains(err.Error(), "load config") {
		t.Fatalf("error = %v, want load-config error", err)
	}
	if !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("error = %v, want the argv[0] validation reason", err)
	}
}

func TestResolveVaultCLIPassword_EnvFileVarIsAConfigSource(t *testing.T) {
	// WTMCP_VAULT_PASSWORD_FILE is a documented server source served
	// by the shared resolver; the CLI must consult it too instead of
	// erroring "no vault password source".
	restore := resetVaultCLIGlobals(t)
	defer restore()

	t.Setenv("WTMCP_VAULT_PASSWORD", "")
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", "")

	dir := t.TempDir()
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("file-password"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", passFile)
	globalWorkdir = dir // no config.yaml: no other source

	pws, err := newCLIVaultPasswords(false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	defer pws.cleanup()
	password, err := pws.resolve("")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "file-password" {
		t.Errorf("password = %q, want the env-file password", password)
	}
}

func TestCLIVaultPasswords_IDAwareBrokerRoundTrip(t *testing.T) {
	// An ID-aware broker returns a different password per
	// WTMCP_VAULT_ID. The CLI must resolve with the same ID the
	// server uses: the --vault-id label on encrypt, the file
	// header's label on decrypt/view. Resolving with the empty ID
	// (the old behavior) encrypts under the default password while
	// labeling the file with the ID — ciphertext the server cannot
	// decrypt but a default-password holder can.
	restore := resetVaultCLIGlobals(t)
	defer restore()

	t.Setenv("WTMCP_VAULT_PASSWORD", "")
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", "")

	dir := t.TempDir()
	broker := filepath.Join(dir, "broker.sh")
	script := "#!/bin/sh\necho \"pw-${WTMCP_VAULT_ID:-default}\"\n"
	if err := os.WriteFile(broker, []byte(script), 0o755); err != nil { //nolint:gosec // test broker must be executable
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	content := fmt.Sprintf("secrets:\n  vault_password_command: [%q]\n", broker)
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	globalWorkdir = dir

	plain := filepath.Join(dir, "prod.env")
	if err := os.WriteFile(plain, []byte("TOKEN=secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	vaultID = "prod"
	if err := runVaultEncrypt(nil, []string{plain}); err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	data, err := os.ReadFile(plain) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}

	// The ciphertext must be keyed with the prod password, not the
	// default one.
	if _, err := vault.Decrypt(data, []byte("pw-default")); err == nil {
		t.Fatal("file decrypts with the default password — encrypt resolved with the wrong ID")
	}
	plaintext, err := vault.Decrypt(data, []byte("pw-prod"))
	if err != nil {
		t.Fatalf("decrypt with the prod password: %v", err)
	}
	if string(plaintext) != "TOKEN=secret" {
		t.Fatalf("plaintext = %q", plaintext)
	}

	// The CLI's own decrypt resolves with the header's ID.
	vaultID = ""
	vaultCheckOnly = true
	if err := runVaultDecrypt(nil, []string{plain}); err != nil {
		t.Fatalf("cli decrypt: %v", err)
	}
}
