package config

import (
	"errors"
	"fmt"

	"github.com/zalando/go-keyring"
)

// VaultKeyringService namespaces the vault password entry in the
// OS keyring. The `__`-wrapped name is deliberate: credentials
// groups own the `wtmcp.<group>` service namespace dynamically
// (internal/credentials keyring_store.go), and group names must
// start with an alphanumeric (manifest validation), so `__vault__`
// is not expressible as a group — a credentials group named "vault"
// or "vault-password" can never alias the vault password entry.
// Follows the `wtmcp.__probe__` precedent.
const VaultKeyringService = "wtmcp.__vault__"

// readVaultPasswordKeyring reads the vault password from the OS
// keyring (Linux Secret Service, macOS Keychain). The entry is
// created out of band — the attribute name is `username`, which is
// what go-keyring's Linux provider searches for:
//
//	secret-tool store --label='wtmcp vault password' \
//	    service wtmcp.__vault__ username default
//
// No caching: keyring reads are cheap and login-session scoped, and
// re-reading picks up rotation. A missing entry is a hard error,
// not a fall-through — an explicitly configured keyring source must
// not silently downgrade to the weaker file sources (a typo or a
// reset keyring would otherwise answer from a cleartext file while
// the operator believes the password is login-protected).
func readVaultPasswordKeyring(key string) ([]byte, error) {
	value, err := keyring.Get(VaultKeyringService, key)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, fmt.Errorf(
				"vault password keyring entry %s/%s not found — store it "+
					"(secret-tool store --label='wtmcp vault password' service %s username %s) "+
					"or remove secrets.vault_password_keyring from config.yaml",
				VaultKeyringService, key, VaultKeyringService, key)
		}
		return nil, fmt.Errorf("vault password keyring %s/%s: %w", VaultKeyringService, key, err)
	}
	if value == "" {
		return nil, fmt.Errorf("vault password keyring entry %s/%s is empty",
			VaultKeyringService, key)
	}
	return []byte(value), nil
}
