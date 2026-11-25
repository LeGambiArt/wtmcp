package config

import (
	"context"
	"errors"
	"fmt"
	"time"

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

// keyringGet is a var so tests substitute a blocking provider —
// go-keyring's own mocks (MockInit/MockInitWithError) return
// immediately and cannot express a wedged Secret Service daemon.
var keyringGet = keyring.Get

// readVaultPasswordKeyring reads the vault password from the OS
// keyring (Linux Secret Service, macOS Keychain). The entry is
// created out of band — the attribute name is `username`, which is
// what go-keyring's Linux provider searches for:
//
//	secret-tool store --label='wtmcp vault password' \
//	    service wtmcp.__vault__ username default
//
// No success caching: keyring reads are cheap and login-session
// scoped, and re-reading picks up rotation. The read is bounded by
// the timeout: go-keyring's prompt handling blocks indefinitely on
// a locked collection (secret_service.go waits on a prompt signal
// with no timeout), and the resolution sits on the cold-start path
// under the reload mutex. On timeout the goroutine is leaked by
// design — a D-Bus call cannot be cancelled — and its late result
// is discarded; the channel is buffered so the leak never blocks.
// A missing entry is a hard error, not a fall-through — an
// explicitly configured keyring source must not silently downgrade
// to the weaker file sources (a typo or a reset keyring would
// otherwise answer from a cleartext file while the operator
// believes the password is login-protected).
func readVaultPasswordKeyring(ctx context.Context, key string, timeout time.Duration) ([]byte, error) {
	type keyringResult struct {
		value string
		err   error
	}
	ch := make(chan keyringResult, 1)
	go func() {
		value, err := keyringGet(VaultKeyringService, key)
		ch <- keyringResult{value: value, err: err}
	}()

	select {
	case res := <-ch:
		return keyringValue(key, res.value, res.err)
	case <-ctx.Done():
		// Shutdown cancellation: the read sits under the reload
		// mutex on the cold-start path, and the shutdown join's
		// bound is real only if this wait can end. The error keeps
		// the "vault password keyring" prefix so the server-side
		// failure masking classifies it as a vault source failure
		// (see vaultFailureText). The D-Bus call itself cannot be
		// cancelled — the goroutine is leaked by design, its late
		// result discarded (the channel is buffered).
		return nil, fmt.Errorf(
			"vault password keyring %s/%s: %w",
			VaultKeyringService, key, ctx.Err())
	case <-time.After(timeout):
		// The error keeps the "vault password keyring" prefix so the
		// server-side failure masking classifies it as a vault source
		// failure (see vaultFailureText).
		return nil, fmt.Errorf(
			"vault password keyring %s/%s: read timed out after %s "+
				"(Secret Service unresponsive or collection locked)",
			VaultKeyringService, key, timeout)
	}
}

// keyringValue validates a keyring read result.
func keyringValue(key, value string, err error) ([]byte, error) {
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
