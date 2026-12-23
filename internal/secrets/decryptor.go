package secrets

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"

	"github.com/LeGambiArt/wtmcp/internal/secrets/pinentry"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"github.com/LeGambiArt/wtmcp/internal/secrets/wtmcpvault"
)

// VaultDecryptor decrypts vault-encrypted data regardless of format.
// It dispatches to the correct backend based on the file header and
// caches derived keys per backend type to minimize prompts.
type VaultDecryptor interface {
	// Decrypt decrypts vault-encrypted data. The context string
	// (typically the credential group name) is used as part of AAD
	// for $WTMCP_VAULT files and as vault ID for Ansible Vault files.
	Decrypt(data []byte, context string) ([]byte, error)

	// Close zeros cached keys and releases resources.
	Close() error
}

// PasswordResolver resolves a password for a given vault ID or context.
// For Ansible Vault: vaultID is the label (or "" for 1.1).
// For $WTMCP_VAULT: vaultID is "" (pinentry handles prompting).
type PasswordResolver func(vaultID string) ([]byte, error)

// MultiDecryptor implements VaultDecryptor by dispatching to the
// correct backend based on file headers. It caches derived passwords
// per backend type so that only one prompt is needed per backend.
type MultiDecryptor struct {
	// ansibleResolver handles $ANSIBLE_VAULT password resolution
	// (env vars, files, config). May be nil.
	ansibleResolver PasswordResolver

	// pinentryClient is used for $WTMCP_VAULT PASSWORD backend.
	// May be nil if pinentry is unavailable.
	pinentryClient *pinentry.Client

	// shutdownCtx, when non-nil, bounds pinentry prompts (see
	// MultiDecryptorConfig.ShutdownCtx).
	shutdownCtx context.Context

	// cachedPassword is the cached password for the PASSWORD backend.
	// Populated on first use, either from pinentry or fallback resolver.
	cachedPassword []byte
	passwordCached bool

	mu sync.Mutex
}

// MultiDecryptorConfig configures a MultiDecryptor.
type MultiDecryptorConfig struct {
	// AnsibleResolver resolves passwords for Ansible Vault files.
	// Also used as fallback for $WTMCP_VAULT PASSWORD files when
	// pinentry is unavailable.
	AnsibleResolver PasswordResolver

	// UsePinentry enables pinentry-based password prompting for
	// $WTMCP_VAULT PASSWORD backend. When true and pinentry is
	// available, it takes priority over AnsibleResolver for new
	// vault format files.
	UsePinentry bool

	// ShutdownCtx bounds pinentry password prompts. TLS credential
	// prep in a cold-start flight can park on a pinentry dialog no
	// one answers during shutdown; cancelling this context kills
	// the prompt so the flight unwinds instead of outliving the
	// shutdown join. Nil preserves the legacy behavior (the prompt
	// is bounded only by the pinentry prompt timeout).
	ShutdownCtx context.Context
}

// NewMultiDecryptor creates a VaultDecryptor that handles both
// $ANSIBLE_VAULT and $WTMCP_VAULT formats.
func NewMultiDecryptor(cfg MultiDecryptorConfig) (*MultiDecryptor, error) {
	d := &MultiDecryptor{
		ansibleResolver: cfg.AnsibleResolver,
		shutdownCtx:     cfg.ShutdownCtx,
	}

	if cfg.UsePinentry {
		if client, err := pinentry.New(); err == nil {
			d.pinentryClient = client
		}
		// Pinentry unavailability is not fatal — we fall back to
		// AnsibleResolver.
	}

	return d, nil
}

// Decrypt dispatches to the correct backend based on the file header.
func (d *MultiDecryptor) Decrypt(data []byte, context string) ([]byte, error) {
	format := DetectFormat(data)

	switch format {
	case FormatAnsibleVault:
		return d.decryptAnsibleVault(data, context)
	case FormatWtmcpVault:
		return d.decryptWtmcpVault(data, context)
	default:
		return nil, fmt.Errorf("data is not encrypted")
	}
}

// Close zeros cached keys and closes the pinentry client.
func (d *MultiDecryptor) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.cachedPassword != nil {
		zeroBytes(d.cachedPassword)
		d.cachedPassword = nil
		d.passwordCached = false
	}

	if d.pinentryClient != nil {
		err := d.pinentryClient.Close()
		d.pinentryClient = nil
		return err
	}

	return nil
}

func (d *MultiDecryptor) decryptAnsibleVault(data []byte, _ string) ([]byte, error) {
	if d.ansibleResolver == nil {
		return nil, fmt.Errorf("encrypted file but no vault password configured — " +
			"set WTMCP_VAULT_PASSWORD, WTMCP_VAULT_PASSWORD_FILE, secrets.vault_password_command, " +
			"secrets.vault_password_keyring, or secrets.vault_password_file in config.yaml")
	}

	// Parse header to get vault ID for password resolution.
	content := string(data)
	lines := strings.SplitN(content, "\n", 2)
	header, err := vault.ParseHeader(lines[0])
	if err != nil {
		return nil, fmt.Errorf("invalid vault header: %w", err)
	}

	password, err := d.ansibleResolver(header.VaultID)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(password)

	return vault.Decrypt(data, password)
}

func (d *MultiDecryptor) decryptWtmcpVault(data []byte, context string) ([]byte, error) {
	headerLine, err := wtmcpvault.ExtractHeader(data)
	if err != nil {
		return nil, err
	}

	header, err := wtmcpvault.ParseHeader(headerLine)
	if err != nil {
		return nil, err
	}

	switch header.Backend {
	case wtmcpvault.BackendPassword:
		return d.decryptWtmcpPassword(data, headerLine, context)
	case wtmcpvault.BackendFIDO2:
		return nil, fmt.Errorf("FIDO2 backend not yet implemented")
	case wtmcpvault.BackendPKCS11:
		return nil, fmt.Errorf("PKCS#11 backend not yet implemented")
	default:
		return nil, fmt.Errorf("unknown backend: %s", header.Backend)
	}
}

func (d *MultiDecryptor) decryptWtmcpPassword(data []byte, headerLine, context string) ([]byte, error) {
	password, err := d.resolveWtmcpPassword()
	if err != nil {
		return nil, err
	}
	defer zeroBytes(password)

	aad := wtmcpvault.BuildAAD(headerLine, context)
	return wtmcpvault.DecryptPassword(data, password, aad)
}

// resolveWtmcpPassword gets the password for $WTMCP_VAULT PASSWORD
// backend. Uses cached password if available. Otherwise tries pinentry
// first, then falls back to the Ansible resolver.
func (d *MultiDecryptor) resolveWtmcpPassword() ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.passwordCached {
		pw := make([]byte, len(d.cachedPassword))
		copy(pw, d.cachedPassword)
		return pw, nil
	}

	// Try pinentry first (preferred for new vault format).
	if d.pinentryClient != nil {
		promptBase := d.shutdownCtx
		if promptBase == nil {
			promptBase = context.Background()
		}
		// ONE deadline spans every attempt: a restart must not
		// re-grant the prompt budget — the retry runs on whatever
		// remains, so the worst-case stall under the reload mutex
		// stays at DefaultTimeout, not a multiple of it. A plain
		// timeout is terminal (no restart-retry): a fresh client
		// would park for a fresh five minutes on a prompt nobody is
		// answering.
		promptCtx, cancelPrompt := context.WithTimeout(promptBase, pinentry.PromptTimeout())
		defer cancelPrompt()
		for attempt := 0; ; attempt++ {
			pw, err := d.pinentryClient.GetPasswordContext(promptCtx,
				"Password:",
				"Enter wtmcp vault password",
			)
			if errors.Is(err, pinentry.ErrCancelled) {
				return nil, err
			}
			if err != nil && d.shutdownCtx != nil && d.shutdownCtx.Err() != nil {
				// Shutdown killed the prompt — do not fall through to
				// other password sources: they sit on the same shutdown
				// path, and a masked cancellation would retry the
				// prompt on the next resolve.
				return nil, err
			}
			if err == nil && len(pw) > 0 {
				d.cachedPassword = make([]byte, len(pw))
				copy(d.cachedPassword, pw)
				d.passwordCached = true
				return pw, nil
			}
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					// Terminal timeout: no restart, no budget
					// re-grant. Reap the killed client so no zombie
					// survives until a later Close; the fresh one
					// serves the NEXT resolve with a fresh deadline.
					log.Printf("vault password: pinentry prompt timed out after %v; falling back to the configured resolver", pinentry.PromptTimeout())
					d.restartPinentry()
					break
				}
				// A dead or failing prompt must not silently degrade
				// acquisition for the process lifetime: say the
				// fallback out loud, restart the client, and retry
				// the prompt once with the fresh client on the
				// REMAINING budget (one dead prompt used to
				// permanently re-route $WTMCP_VAULT to the resolver
				// with no signal to the operator).
				log.Printf("vault password: pinentry prompt failed (%v)%s", err,
					nestedRestartNote(attempt))
				if attempt == 0 && (d.shutdownCtx == nil || d.shutdownCtx.Err() == nil) {
					d.restartPinentry()
					if d.pinentryClient != nil {
						continue
					}
				}
			}
			// Non-cancellation error with no restart left, or an
			// empty password — fall through.
			break
		}
	}

	// Fall back to Ansible-style resolution (env vars, command,
	// keyring, files). The resolver's failure reason is what the
	// operator needs (broker denial, timeout, missing keyring
	// entry) — wrap it instead of replacing it with generic advice
	// that lists sources the operator has not configured.
	if d.ansibleResolver != nil {
		pw, err := d.ansibleResolver("")
		if err == nil {
			d.cachedPassword = make([]byte, len(pw))
			copy(d.cachedPassword, pw)
			d.passwordCached = true
			return pw, nil
		}
		return nil, fmt.Errorf("no vault password available: %w", err)
	}

	return nil, fmt.Errorf("no vault password available — " +
		"install pinentry or set one of WTMCP_VAULT_PASSWORD, secrets.vault_password_command, " +
		"secrets.vault_password_keyring, or secrets.vault_password_file")
}

// nestedRestartNote tailors the failure log line to the retry state.
func nestedRestartNote(attempt int) string {
	if attempt == 0 {
		return "; restarting pinentry and retrying once"
	}
	return "; falling back to the configured resolver"
}

// restartPinentry replaces a failed pinentry client so one dead
// prompt does not permanently kill prompting. Best effort: when a
// new client cannot be created, the client is closed and dropped —
// HasPinentry then reports the truth and the resolver fallback is
// permanent (and logged).
func (d *MultiDecryptor) restartPinentry() {
	old := d.pinentryClient
	client, err := pinentry.New()
	if err != nil {
		log.Printf("vault password: pinentry restart failed (%v); resolver fallback is permanent", err)
		d.pinentryClient = nil
	} else {
		d.pinentryClient = client
	}
	if old != nil {
		_ = old.Close()
	}
}

// HasPinentry reports whether this decryptor has a working pinentry client.
func (d *MultiDecryptor) HasPinentry() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pinentryClient != nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
	runtime.KeepAlive(b)
}
