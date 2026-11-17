package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zalando/go-keyring"
)

// The go-keyring mock is package-global state: these tests must not
// run in parallel, and each test re-initializes the mock to reset
// entries left by earlier tests. Unique keys per test avoid
// cross-test pollution if a reset is ever missed.

func TestVaultKeyring_Hit(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "hit-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "hit-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	password, err := resolve("")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "keyring-password" {
		t.Errorf("got %q, want %q", password, "keyring-password")
	}
}

func TestVaultKeyring_MissIsHardError(t *testing.T) {
	keyring.MockInit()

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "never-stored-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	_, err := resolve("")
	if err == nil {
		t.Fatal("expected hard error for missing keyring entry")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error = %v, want not-found error", err)
	}
	if !strings.Contains(err.Error(), "secret-tool") {
		t.Errorf("error = %v, want setup hint", err)
	}
}

func TestVaultKeyring_MissDoesNotFallThroughToFile(t *testing.T) {
	keyring.MockInit()

	dir := t.TempDir()
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("weak-cleartext"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "missing-key"
	cfg.Secrets.VaultPasswordFile = passFile
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	password, err := resolve("")
	if err == nil {
		t.Fatalf("expected hard error, got fall-through password %q", password)
	}
	if string(password) == "weak-cleartext" {
		t.Fatal("fall-through happened: file password was used")
	}
}

func TestVaultKeyring_KeyringErrorIsHardError(t *testing.T) {
	keyring.MockInitWithError(errors.New("secret service unavailable"))

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "any-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	_, err := resolve("")
	if err == nil {
		t.Fatal("expected hard error for keyring failure")
	}
	if !strings.Contains(err.Error(), "secret service unavailable") {
		t.Errorf("error = %v, want underlying cause", err)
	}
}

func TestVaultKeyring_EmptyEntryIsError(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "empty-key", ""); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "empty-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	_, err := resolve("")
	if err == nil {
		t.Fatal("expected error for empty keyring entry")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("error = %v, want empty-entry error", err)
	}
}

func TestVaultKeyring_RereadPerCall(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "rotate-key", "old-password"); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "rotate-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	password, err := resolve("")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if string(password) != "old-password" {
		t.Errorf("first resolve: got %q, want %q", password, "old-password")
	}

	// Rotation must be visible without a restart (no caching).
	if err := keyring.Set(VaultKeyringService, "rotate-key", "new-password"); err != nil {
		t.Fatal(err)
	}
	password, err = resolve("")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if string(password) != "new-password" {
		t.Errorf("second resolve: got %q, want %q (keyring is re-read per call)",
			password, "new-password")
	}
}

func TestVaultKeyring_PrecedenceBelowCommand(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "prec-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("VAULT_TEST_PAYLOAD", "command-password")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout"))
	cfg.Secrets.VaultPasswordKeyring = "prec-key"

	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "command-password" {
		t.Errorf("got %q, want command source to take precedence over keyring", password)
	}
}

func TestVaultKeyring_PrecedenceAboveConfigFile(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "prec2-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("file-password"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "prec2-key"
	cfg.Secrets.VaultPasswordFile = passFile

	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "keyring-password" {
		t.Errorf("got %q, want keyring source to take precedence over the config file", password)
	}
}

func TestVaultKeyring_CommandFailureDoesNotFallThroughToKeyring(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "prec3-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "fail"))
	cfg.Secrets.VaultPasswordKeyring = "prec3-key"

	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected hard error, got fall-through to keyring source")
	}
}

func TestVaultKeyring_HintUsesUsernameAttribute(t *testing.T) {
	// go-keyring's Linux provider searches Secret Service items by
	// the `username` attribute; a hint that stores with `user`
	// creates an entry the code can never find (the documented
	// command must round-trip).
	keyring.MockInit()

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "hint-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	_, err := resolve("")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	assertIn(t, err.Error(), "username hint-key")
	assertNotIn(t, err.Error(), "user hint-key")
}

func TestVaultKeyring_SourceTracking(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "src-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "src-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	if _, err := resolve(""); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := closer.Source(); got != "keyring" {
		t.Errorf("Source() = %q, want %q", got, "keyring")
	}
}

// TestVaultKeyring_SourceLabelRace pins that the source-label read
// in resolve()'s keyring branch is synchronized. The branch runs the
// keyring read outside the mutex with no single-flight, so the first
// successful resolve's locked write lands inside the other callers'
// unlocked-read window — a formal data race on the diagnostic label
// (same defect as the command branch). Detection requires -race.
func TestVaultKeyring_SourceLabelRace(t *testing.T) {
	keyring.MockInit()
	if err := keyring.Set(VaultKeyringService, "race-key", "keyring-password"); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "race-key"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	const callers = 8
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = resolve("") //nolint:errcheck // race construction
		}()
	}
	wg.Wait()

	if src := closer.Source(); src != "keyring" {
		t.Errorf("source label = %q, want %q", src, "keyring")
	}
}
