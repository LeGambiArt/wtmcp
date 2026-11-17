// Package diagnostic provides shared diagnostic output for wtmcp CLI tools.
package diagnostic

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/secrets"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"github.com/LeGambiArt/wtmcp/internal/secrets/wtmcpvault"
)

// VaultPasswordSource returns a human-readable label for how the
// vault password is configured. It inspects the environment and
// config only, in resolution order, and never invokes the resolver:
// a command or keyring source may require a hardware token touch or
// a keyring prompt, and diagnostics must not trigger either. The
// per-group decrypt checks in PrintVaultStatus are the ground truth
// for what actually works.
func VaultPasswordSource(cfg *config.Config) string {
	switch {
	case os.Getenv("WTMCP_VAULT_PASSWORD") != "":
		return "env var (WTMCP_VAULT_PASSWORD)"
	case os.Getenv("WTMCP_VAULT_PASSWORD_FILE") != "":
		return fmt.Sprintf("env var file (%s)", os.Getenv("WTMCP_VAULT_PASSWORD_FILE"))
	case len(cfg.Secrets.VaultPasswordCommand) > 0:
		return fmt.Sprintf("command (%s)", strings.Join(cfg.Secrets.VaultPasswordCommand, " "))
	case cfg.Secrets.VaultPasswordKeyring != "":
		return fmt.Sprintf("keyring (%s/%s)", config.VaultKeyringService, cfg.Secrets.VaultPasswordKeyring)
	case cfg.Secrets.VaultPasswordFile != "":
		return fmt.Sprintf("file (%s)", cfg.Secrets.VaultPasswordFile)
	case len(cfg.Secrets.VaultIDs) > 0:
		return "vault IDs"
	default:
		return "not configured"
	}
}

// effectiveVaultPasswordSource labels the source that actually
// answered, when the resolver already consumed one in this process.
// The resolver records it on first successful resolve because env
// sources unset their variables on read — a labeler that only
// re-reads the environment would report "not configured" (or the
// next source down) right above "decryption ok" lines. Still
// read-only: never resolves.
func effectiveVaultPasswordSource(cfg *config.Config, closer *config.VaultPasswordCloser) string {
	if closer != nil {
		if src := closer.Source(); src != "" {
			return src + " (consumed)"
		}
	}
	return VaultPasswordSource(cfg)
}

// vaultIDFromData parses the vault ID from an encrypted file's
// header so per-group checks resolve with the same ID the server
// uses at load time (ID-aware command sources return a different
// password per WTMCP_VAULT_ID; resolving "" here would both waste
// a hardware-token exec and report false decryption failures).
func vaultIDFromData(data []byte) string {
	format := secrets.DetectFormat(data)
	if format != secrets.FormatAnsibleVault {
		return ""
	}
	header, err := vault.ParseHeader(strings.SplitN(string(data), "\n", 2)[0])
	if err != nil {
		return ""
	}
	return header.VaultID
}

// PrintVaultStatus reports vault password configuration and per-group
// encryption status to w.
func PrintVaultStatus(w io.Writer, result *plugin.DiscoveryResult) {
	cfg := result.Config

	_, _ = fmt.Fprintf(w, "vault password: %s\n",
		effectiveVaultPasswordSource(cfg, result.VaultCloser))

	if len(cfg.Secrets.VaultIDs) > 0 {
		_, _ = fmt.Fprintf(w, "vault IDs: %d configured\n", len(cfg.Secrets.VaultIDs))
	}

	if result.EnvDir == "" || result.EnvDirError != "" {
		return
	}

	entries, err := os.ReadDir(result.EnvDir)
	if err != nil {
		return
	}

	resolve := result.VaultResolver
	if resolve == nil {
		return
	}
	if result.LazyStart {
		// Cold groups: decryption is deferred to first use. The
		// decrypt checks below would resolve the vault password —
		// costing the unlock ceremony in a diagnostic. `check
		// --decrypt` opts into the eager validation.
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".env") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(result.EnvDir, entry.Name())) //nolint:gosec // diagnostic path from config
			if err != nil || secrets.DetectFormat(data) == secrets.FormatPlaintext {
				continue
			}
			group := strings.TrimSuffix(entry.Name(), ".env")
			_, _ = fmt.Fprintf(w, "  - %s (encrypted, %s, cold — lazy start; decrypts on first use)\n",
				group, describeVaultFile(data, secrets.DetectFormat(data)))
		}
		// Credential files get the same cold listing env.d groups
		// do: dropping the section entirely made a corrupt file or
		// a missing keyring entry invisible until first use.
		printCredentialFileStatusCold(w, cfg)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".env") {
			continue
		}
		group := strings.TrimSuffix(entry.Name(), ".env")
		path := filepath.Join(result.EnvDir, entry.Name())

		data, err := os.ReadFile(path) //nolint:gosec // diagnostic path from config
		if err != nil {
			continue
		}

		format := secrets.DetectFormat(data)
		if format == secrets.FormatPlaintext {
			continue
		}

		vaultInfo := describeVaultFile(data, format)

		password, err := resolve(vaultIDFromData(data))
		if err != nil {
			_, _ = fmt.Fprintf(w, "  - %s (encrypted, %s, password source failed: %s)\n",
				group, vaultInfo, firstLine(err.Error()))
			continue
		}

		var plaintext []byte
		var decryptErr error
		switch format {
		case secrets.FormatAnsibleVault:
			plaintext, decryptErr = vault.Decrypt(data, password)
		case secrets.FormatWtmcpVault:
			plaintext, decryptErr = wtmcpvault.DecryptPasswordWithContext(data, password, group)
		}
		vault.ZeroBytes(password)
		vault.ZeroBytes(plaintext)
		if decryptErr != nil {
			// The source hint turns "encrypted with one password,
			// served another" into a two-line diagnosis.
			_, _ = fmt.Fprintf(w, "  - %s (encrypted, %s, decryption failed; password source: %s)\n",
				group, vaultInfo, effectiveVaultPasswordSource(cfg, result.VaultCloser))
		} else {
			_, _ = fmt.Fprintf(w, "  - %s (encrypted, %s, decryption ok)\n", group, vaultInfo)
		}
	}

	PrintCredentialFileStatus(w, cfg, resolve, result.VaultCloser)
}

// firstLine truncates a multi-line message to its first line so
// per-group diagnostic lines stay scannable.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// PrintCredentialFileStatus reports vault-encrypted credential files
// in credentials/<group>/ directories.
func PrintCredentialFileStatus(w io.Writer, cfg *config.Config, resolve func(string) ([]byte, error), closer *config.VaultPasswordCloser) {
	if cfg.CredentialsDir == "" {
		return
	}
	groups, err := os.ReadDir(cfg.CredentialsDir)
	if err != nil {
		return
	}

	var found bool
	for _, group := range groups {
		if !group.IsDir() {
			continue
		}
		groupDir := filepath.Join(cfg.CredentialsDir, group.Name())
		files, err := os.ReadDir(groupDir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir() {
				continue
			}
			path := filepath.Join(groupDir, file.Name())
			f, err := os.Open(path) //nolint:gosec // credentials dir from config
			if err != nil {
				continue
			}
			header := make([]byte, 15)
			n, readErr := f.Read(header)
			_ = f.Close()
			if readErr != nil && n == 0 {
				_, _ = fmt.Fprintf(w, "  - %s/%s (read error: %v)\n", group.Name(), file.Name(), readErr)
				continue
			}
			if !secrets.IsEncrypted(header[:n]) {
				continue
			}

			if !found {
				_, _ = fmt.Fprintf(w, "credential files:\n")
				found = true
			}

			data, err := os.ReadFile(path) //nolint:gosec // credentials dir from config
			if err != nil {
				_, _ = fmt.Fprintf(w, "  - %s/%s (encrypted, read error)\n", group.Name(), file.Name())
				continue
			}

			format := secrets.DetectFormat(data)
			vaultInfo := describeVaultFile(data, format)

			password, err := resolve(vaultIDFromData(data))
			if err != nil {
				_, _ = fmt.Fprintf(w, "  - %s/%s (encrypted, %s, password source failed: %s)\n",
					group.Name(), file.Name(), vaultInfo, firstLine(err.Error()))
				continue
			}

			var plaintext []byte
			var decryptErr error
			switch format {
			case secrets.FormatAnsibleVault:
				plaintext, decryptErr = vault.Decrypt(data, password)
			case secrets.FormatWtmcpVault:
				plaintext, decryptErr = wtmcpvault.DecryptPasswordWithContext(data, password, group.Name())
			}
			vault.ZeroBytes(password)
			vault.ZeroBytes(plaintext)
			if decryptErr != nil {
				_, _ = fmt.Fprintf(w, "  - %s/%s (encrypted, %s, decryption failed; password source: %s)\n",
					group.Name(), file.Name(), vaultInfo, effectiveVaultPasswordSource(cfg, closer))
			} else {
				_, _ = fmt.Fprintf(w, "  - %s/%s (encrypted, %s, decryption ok)\n", group.Name(), file.Name(), vaultInfo)
			}
		}
	}
}

// printCredentialFileStatusCold lists encrypted credential files as
// cold, without resolving any password: under lazy start the
// decrypt checks would cost the unlock ceremony in a diagnostic,
// but the inventory itself must not vanish — a corrupt file or a
// missing entry would otherwise be invisible until first use.
func printCredentialFileStatusCold(w io.Writer, cfg *config.Config) {
	if cfg.CredentialsDir == "" {
		return
	}
	groups, err := os.ReadDir(cfg.CredentialsDir)
	if err != nil {
		return
	}
	var found bool
	for _, group := range groups {
		if !group.IsDir() {
			continue
		}
		groupDir := filepath.Join(cfg.CredentialsDir, group.Name())
		files, err := os.ReadDir(groupDir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir() {
				continue
			}
			path := filepath.Join(groupDir, file.Name())
			f, err := os.Open(path) //nolint:gosec // credentials dir from config
			if err != nil {
				continue
			}
			header := make([]byte, 15)
			n, readErr := f.Read(header)
			_ = f.Close()
			if readErr != nil && n == 0 {
				_, _ = fmt.Fprintf(w, "  - %s/%s (read error: %v)\n", group.Name(), file.Name(), readErr)
				continue
			}
			if !secrets.IsEncrypted(header[:n]) {
				continue
			}
			if !found {
				_, _ = fmt.Fprintf(w, "credential files:\n")
				found = true
			}
			_, _ = fmt.Fprintf(w, "  - %s/%s (encrypted, cold — lazy start; decrypts on first use)\n",
				group.Name(), file.Name())
		}
	}
}

// describeVaultFile returns a human-readable label for an encrypted file.
func describeVaultFile(data []byte, format secrets.Format) string {
	switch format {
	case secrets.FormatAnsibleVault:
		header, err := vault.ParseHeader(strings.SplitN(string(data), "\n", 2)[0])
		if err != nil {
			return "vault (invalid header)"
		}
		info := "vault " + header.Version
		if header.VaultID != "" {
			info += " id=" + header.VaultID
		}
		return info
	case secrets.FormatWtmcpVault:
		return wtmcpvault.FormatInfo(data)
	default:
		return "unknown"
	}
}

// PrintEnvGroups prints sorted env group names and any errors.
// Under lazy start the groups are not loaded (no unlock ceremony
// in a diagnostic), so the inventory is read from the env.d
// directory instead: an empty list here means cold, not "no
// credentials configured".
func PrintEnvGroups(w io.Writer, result *plugin.DiscoveryResult) {
	if result.LazyStart {
		printEnvGroupsCold(w, result)
		return
	}
	_, _ = fmt.Fprintf(w, "env groups: %d\n", len(result.EnvGroups))
	groups := make([]string, 0, len(result.EnvGroups))
	for g := range result.EnvGroups {
		groups = append(groups, g)
	}
	slices.Sort(groups)
	for _, g := range groups {
		_, _ = fmt.Fprintf(w, "  - %s\n", g)
	}
	if result.EnvDirError != "" {
		_, _ = fmt.Fprintf(w, "env.d directory error: %s\n", result.EnvDirError)
	}
	if len(result.EnvErrors) > 0 {
		_, _ = fmt.Fprintf(w, "env group errors: %d\n", len(result.EnvErrors))
		errGroups := make([]string, 0, len(result.EnvErrors))
		for g := range result.EnvErrors {
			errGroups = append(errGroups, g)
		}
		slices.Sort(errGroups)
		for _, g := range errGroups {
			_, _ = fmt.Fprintf(w, "  - %s: %s\n", g, result.EnvErrors[g])
		}
	}
}

// printEnvGroupsCold lists env.d groups from the directory without
// loading them: reading file names costs no vault password. An
// unreadable directory is reported, not swallowed — eager check
// surfaces the same error, and a silent zero count would read as
// "no credentials configured".
func printEnvGroupsCold(w io.Writer, result *plugin.DiscoveryResult) {
	var groups []string
	entries, readErr := os.ReadDir(result.EnvDir)
	if readErr != nil && !os.IsNotExist(readErr) {
		_, _ = fmt.Fprintf(w, "env groups: error reading env.d: %v\n", readErr)
	} else if readErr == nil {
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".env") {
				continue
			}
			groups = append(groups, strings.TrimSuffix(entry.Name(), ".env"))
		}
	}
	slices.Sort(groups)
	_, _ = fmt.Fprintf(w, "env groups: %d (cold — lazy start; decrypts on first use)\n", len(groups))
	for _, g := range groups {
		_, _ = fmt.Fprintf(w, "  - %s\n", g)
	}
	if result.EnvDirError != "" {
		_, _ = fmt.Fprintf(w, "env.d directory error: %s\n", result.EnvDirError)
	}
}
