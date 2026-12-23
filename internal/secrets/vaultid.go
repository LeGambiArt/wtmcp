package secrets

import (
	"strings"

	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
)

// VaultIDFromData returns the vault ID the server would resolve for
// an encrypted file: the header's vault label for the ansible format
// (empty for the 1.1 default format), and the empty ID for the wtmcp
// format, whose password the runtime resolves through the default
// chain. Per-group consumers must resolve with this ID so ID-aware
// command sources (vault_password_command, vault_password_keyring)
// return the same password the server uses at load time — resolving
// the empty ID here would both waste a hardware-token exec and
// report false decryption failures.
func VaultIDFromData(data []byte) string {
	if DetectFormat(data) != FormatAnsibleVault {
		return ""
	}
	header, err := vault.ParseHeader(strings.SplitN(string(data), "\n", 2)[0])
	if err != nil {
		return ""
	}
	return header.VaultID
}
