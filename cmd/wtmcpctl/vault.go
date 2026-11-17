package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/secrets"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"github.com/LeGambiArt/wtmcp/internal/secrets/wtmcpvault"
)

var (
	vaultPasswordFile string
	vaultID           string
	vaultAskPass      bool
	vaultCheckOnly    bool
	vaultFormat       string // "ansible" or "wtmcp"
)

var vaultCmd = &cobra.Command{
	Use:   "vault",
	Short: "Encrypt and decrypt Ansible Vault files",
}

var vaultEncryptCmd = &cobra.Command{
	Use:   "encrypt <file> [file...]",
	Short: "Encrypt files with Ansible Vault",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runVaultEncrypt,
}

var vaultDecryptCmd = &cobra.Command{
	Use:   "decrypt <file> [file...]",
	Short: "Decrypt Ansible Vault files",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runVaultDecrypt,
}

var vaultViewCmd = &cobra.Command{
	Use:   "view <file>",
	Short: "View decrypted content without modifying the file",
	Args:  cobra.ExactArgs(1),
	RunE:  runVaultView,
}

func init() {
	vaultCmd.PersistentFlags().StringVar(&vaultPasswordFile, "vault-password-file", "",
		"Read vault password from file")
	vaultCmd.PersistentFlags().BoolVar(&vaultAskPass, "ask-vault-pass", false,
		"Prompt for vault password")

	vaultEncryptCmd.Flags().StringVar(&vaultID, "vault-id", "",
		"Vault ID label for Ansible Vault 1.2 format")
	vaultEncryptCmd.Flags().StringVar(&vaultFormat, "format", "ansible",
		"Vault format: 'ansible' (default) or 'wtmcp' (AES-256-GCM + Argon2id)")

	vaultDecryptCmd.Flags().BoolVar(&vaultCheckOnly, "check", false,
		"Verify decryption without writing")

	vaultCmd.AddCommand(vaultEncryptCmd, vaultDecryptCmd, vaultViewCmd)
}

func runVaultEncrypt(_ *cobra.Command, args []string) error {
	if vaultFormat != "ansible" && vaultFormat != "wtmcp" {
		return fmt.Errorf("invalid --format: %q (must be 'ansible' or 'wtmcp')", vaultFormat)
	}

	pws, err := newCLIVaultPasswords(true)
	if err != nil {
		return err
	}
	defer pws.cleanup()

	// The ansible format is vault-ID-bound: resolve with the
	// --vault-id label so an ID-aware broker returns the password
	// the server will use for this file's header. The wtmcp format
	// is group-bound, not ID-bound: the label is not part of the
	// file's keying, and the CLI resolves through the default
	// chain. (The server prefers pinentry for $WTMCP_VAULT files
	// when installed; the CLI has no pinentry path — a pre-existing
	// divergence.)
	if vaultFormat == "wtmcp" && vaultID != "" {
		fmt.Fprintln(os.Stderr, "note: --vault-id labels ansible-format files only; ignored for --format wtmcp")
	}
	resolveID := vaultID
	if vaultFormat == "wtmcp" {
		resolveID = ""
	}
	password, err := pws.resolve(resolveID)
	if err != nil {
		return err
	}

	for _, path := range args {
		data, err := os.ReadFile(path) //nolint:gosec // user-specified path
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if secrets.IsEncrypted(data) {
			return fmt.Errorf("%s is already encrypted", path)
		}

		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}

		var encrypted []byte
		switch vaultFormat {
		case "wtmcp":
			group := groupFromPath(path)
			encrypted, err = wtmcpvault.EncryptPasswordWithContext(data, password, group)
		default:
			if vaultID != "" {
				encrypted, err = vault.EncryptWithID(data, password, vaultID)
			} else {
				encrypted, err = vault.Encrypt(data, password)
			}
		}
		if err != nil {
			return fmt.Errorf("encrypt %s: %w", path, err)
		}

		if err := atomicWriteFile(path, encrypted, info.Mode().Perm()); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		formatLabel := "Ansible Vault"
		if vaultFormat == "wtmcp" {
			formatLabel = "wtmcp vault (AES-256-GCM + Argon2id)"
		}
		fmt.Printf("Encryption successful (%s): %s\n", formatLabel, path)
	}
	return nil
}

func runVaultDecrypt(_ *cobra.Command, args []string) error {
	pws, err := newCLIVaultPasswords(false)
	if err != nil {
		return err
	}
	defer pws.cleanup()

	for _, path := range args {
		data, err := os.ReadFile(path) //nolint:gosec // user-specified path
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}

		// Resolve with the ID the server would use for this file:
		// the header's vault label for the ansible format (empty for
		// the 1.1 default), the empty ID for the wtmcp format.
		password, err := pws.resolve(cliVaultIDFromData(data))
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", path, err)
		}

		plaintext, err := decryptVaultFile(data, password, path)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", path, err)
		}

		if vaultCheckOnly {
			vault.ZeroBytes(plaintext)
			fmt.Printf("Decryption successful: %s\n", path)
			continue
		}

		info, err := os.Stat(path)
		if err != nil {
			vault.ZeroBytes(plaintext)
			return fmt.Errorf("stat %s: %w", path, err)
		}

		if err := atomicWriteFile(path, plaintext, info.Mode().Perm()); err != nil {
			vault.ZeroBytes(plaintext)
			return fmt.Errorf("write %s: %w", path, err)
		}
		vault.ZeroBytes(plaintext)
		fmt.Printf("Decryption successful: %s\n", path)
	}
	return nil
}

func runVaultView(_ *cobra.Command, args []string) error {
	pws, err := newCLIVaultPasswords(false)
	if err != nil {
		return err
	}
	defer pws.cleanup()

	data, err := os.ReadFile(args[0]) //nolint:gosec // user-specified path
	if err != nil {
		return fmt.Errorf("read %s: %w", args[0], err)
	}

	password, err := pws.resolve(cliVaultIDFromData(data))
	if err != nil {
		return fmt.Errorf("decrypt %s: %w", args[0], err)
	}

	plaintext, err := decryptVaultFile(data, password, args[0])
	if err != nil {
		return fmt.Errorf("decrypt %s: %w", args[0], err)
	}
	defer vault.ZeroBytes(plaintext)

	_, err = os.Stdout.Write(plaintext)
	return err
}

// decryptVaultFile decrypts a file based on its detected format.
func decryptVaultFile(data, password []byte, path string) ([]byte, error) {
	format := secrets.DetectFormat(data)
	switch format {
	case secrets.FormatAnsibleVault:
		return vault.Decrypt(data, password)
	case secrets.FormatWtmcpVault:
		group := groupFromPath(path)
		return wtmcpvault.DecryptPasswordWithContext(data, password, group)
	default:
		return nil, fmt.Errorf("file is not encrypted")
	}
}

// groupFromPath extracts the credential group name from a file path.
// It mirrors the runtime derivation in config/env.go:
//
//	"env.d/github.env"            → "github"   (stem of .env file)
//	"credentials/jira/token.json" → "jira"     (parent directory)
//	"github.env"                  → "github"   (flat file, stem)
//
// For .env files the stem (base minus .env and optional .enc) is always
// used as the group, regardless of parent directory name, so that the AAD
// matches the runtime path in config/env.go.
func groupFromPath(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, ".enc")
	if strings.HasSuffix(base, ".env") {
		return strings.TrimSuffix(base, ".env")
	}
	dir := filepath.Base(filepath.Dir(path))
	if dir != "." && dir != "/" && dir != ".." {
		return dir
	}
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// cliVaultIDFromData returns the vault ID the server would
// resolve for this file: the header's vault label for the ansible
// format (empty for the 1.1 default format), and the empty ID for
// the wtmcp format, whose password the runtime resolves through
// the default chain.
func cliVaultIDFromData(data []byte) string {
	if secrets.DetectFormat(data) != secrets.FormatAnsibleVault {
		return ""
	}
	header, err := vault.ParseHeader(strings.SplitN(string(data), "\n", 2)[0])
	if err != nil {
		return ""
	}
	return header.VaultID
}

// cliVaultPasswords resolves the vault password for CLI commands,
// per vault ID. The ID-agnostic sources (--vault-password-file,
// --ask-vault-pass, WTMCP_VAULT_PASSWORD, prompt) resolve once and
// return the same bytes for every ID; config sources go through
// the shared resolver so ID-aware brokers (vault_password_command,
// vault_password_keyring) return the password the server would use
// for the given ID. cleanup zeroes the cached bytes; callers must
// not zero resolved passwords themselves.
type cliVaultPasswords struct {
	resolve func(vaultID string) ([]byte, error)
	cleanup func()
}

func newCLIVaultPasswords(confirmOnPrompt bool) (*cliVaultPasswords, error) {
	if vaultPasswordFile != "" {
		password, err := config.ReadPasswordFile(vaultPasswordFile)
		if err != nil {
			return nil, err
		}
		return fixedCLIVaultPasswords(password), nil
	}

	// An explicit --ask-vault-pass outranks configured sources: the
	// operator asked for the prompt, and a broken broker must not
	// make the flag a dead end.
	if vaultAskPass {
		password, err := promptPassword(confirmOnPrompt)
		if err != nil {
			return nil, err
		}
		return fixedCLIVaultPasswords(password), nil
	}

	if envPassword := os.Getenv("WTMCP_VAULT_PASSWORD"); envPassword != "" {
		os.Unsetenv("WTMCP_VAULT_PASSWORD") //nolint:errcheck // best-effort cleanup
		return fixedCLIVaultPasswords([]byte(envPassword)), nil
	}

	workdir := config.WorkDir()
	if globalWorkdir != "" {
		workdir = globalWorkdir
	}
	cfg, err := config.Load("", workdir)
	if err != nil {
		// An invalid config is loud, not a silent prompt: the
		// load-time validation errors (relative argv[0] — the
		// security requirement —, bad timeout) are exactly what
		// the operator needs to see.
		return nil, fmt.Errorf("load config: %w", err)
	}
	hasConfigSource := cfg.Secrets.VaultPasswordFile != "" ||
		len(cfg.Secrets.VaultPasswordCommand) > 0 ||
		cfg.Secrets.VaultPasswordKeyring != "" ||
		os.Getenv("WTMCP_VAULT_PASSWORD_FILE") != ""
	if hasConfigSource {
		resolve, vaultCloser := config.ResolveVaultPassword(cfg)
		// The resolver hands out per-call copies; collect them so
		// cleanup can zero what this command resolved (the closer
		// only zeroes the resolver's internal caches).
		var copies [][]byte
		return &cliVaultPasswords{
			resolve: func(vaultID string) ([]byte, error) {
				password, err := resolve(vaultID)
				if err != nil {
					// A configured source that fails is loud, not a
					// silent fallthrough to the prompt: with a broker
					// source the failure reason (denied by operator,
					// wrong PIN, timeout) is what the operator needs
					// to see.
					return nil, fmt.Errorf("vault password source failed: %w "+
						"(use --ask-vault-pass to enter one manually)", err)
				}
				copies = append(copies, password)
				return password, nil
			},
			cleanup: func() {
				for _, c := range copies {
					vault.ZeroBytes(c)
				}
				_ = vaultCloser.Close()
			},
		}, nil
	}

	if term.IsTerminal(syscall.Stdin) {
		password, err := promptPassword(confirmOnPrompt)
		if err != nil {
			return nil, err
		}
		return fixedCLIVaultPasswords(password), nil
	}

	return nil, fmt.Errorf("no vault password source — use --vault-password-file, " +
		"--ask-vault-pass, or set WTMCP_VAULT_PASSWORD or WTMCP_VAULT_PASSWORD_FILE")
}

// fixedCLIVaultPasswords wraps an already-resolved, ID-agnostic
// password; cleanup owns zeroing it.
func fixedCLIVaultPasswords(password []byte) *cliVaultPasswords {
	return &cliVaultPasswords{
		resolve: func(string) ([]byte, error) { return password, nil },
		cleanup: func() { vault.ZeroBytes(password) },
	}
}

func promptPassword(confirm bool) ([]byte, error) {
	fmt.Fprint(os.Stderr, "Vault password: ")
	password, err := term.ReadPassword(syscall.Stdin)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("read password: %w", err)
	}
	if len(password) == 0 {
		return nil, fmt.Errorf("vault password must not be empty")
	}

	if confirm {
		fmt.Fprint(os.Stderr, "Confirm vault password: ")
		confirm, err := term.ReadPassword(syscall.Stdin)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			vault.ZeroBytes(password)
			return nil, fmt.Errorf("read confirmation: %w", err)
		}
		if !bytes.Equal(password, confirm) {
			vault.ZeroBytes(password)
			vault.ZeroBytes(confirm)
			return nil, fmt.Errorf("passwords do not match")
		}
		vault.ZeroBytes(confirm)
	}

	return password, nil
}
