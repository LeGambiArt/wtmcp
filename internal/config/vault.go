package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// SecretsConfig holds vault-related configuration. The
// VaultPasswordFile field points to a file containing the default
// vault password. VaultPasswordCommand is an argv array whose stdout
// is the default vault password, letting the password come from a
// broker (an age/YubiKey secret broker, systemd-creds, pass, ...)
// instead of a cleartext file. VaultPasswordKeyring names a keyring
// entry holding the default vault password. VaultIDs maps vault ID
// labels to password files for multi-password support (Ansible
// Vault 1.2).
type SecretsConfig struct {
	VaultPasswordFile           string            `yaml:"vault_password_file"`
	VaultPasswordCommand        []string          `yaml:"vault_password_command"`
	VaultPasswordCommandTimeout time.Duration     `yaml:"vault_password_command_timeout"`
	VaultPasswordKeyring        string            `yaml:"vault_password_keyring"`
	VaultPasswordKeyringTimeout time.Duration     `yaml:"vault_password_keyring_timeout"`
	VaultIDs                    map[string]string `yaml:"vault_ids"`
}

// defaultVaultCommandTimeout bounds a single vault password command
// exec. Hardware-token brokers (YubiKey touch) can be slow, but the
// resolution sits on the startup path, so the wait is not unbounded.
const defaultVaultCommandTimeout = 60 * time.Second

// defaultVaultKeyringTimeout bounds a single keyring read. A locked
// Secret Service collection shows an unlock prompt that nobody may
// answer (SSH sessions, post-screen-lock), and go-keyring's prompt
// handling blocks indefinitely — the read must not hang a cold
// start (which holds the reload mutex) forever.
const defaultVaultKeyringTimeout = 60 * time.Second

// vaultCommandTransientRetry bounds how long a command failure is
// cached before a retry is permitted. A missed hardware-token touch
// (timeout) or a wrong PIN (fast broker error) during an unattended
// cold start must not brick the vault ID for the process lifetime,
// but the window is deliberately independent of the configured
// command timeout — a short configured timeout must not permit an
// exec storm via repeated plugin_reload calls.
const vaultCommandTransientRetry = 60 * time.Second

// vaultCommandTransientMax is the number of consecutive failures
// after which the failure is cached as definitive: an
// LLM-triggerable plugin_reload loop must not serialize unbounded
// broker waits behind the reload mutex, and a broken broker must
// still fail fast for good.
const vaultCommandTransientMax = 3

// vaultCommandCloseJoinTimeout bounds how long Close waits for
// in-flight broker execs after cancelling them. A cancelled exec
// dies within WaitDelay of the kill being armed (grandchildren
// holding the pipes are the slow case), so the window is generous;
// it exists so a wedged broker can never hang shutdown.
const vaultCommandCloseJoinTimeout = 10 * time.Second

// vaultKeyringDefinitiveRetry bounds how long an at-cap keyring
// failure is cached before the lock state is re-probed. Unlike a
// broken broker, a locked Secret Service collection is external
// state that changes without any wtmcp action — the operator
// unlocks the desktop and expects the next reload to work.
// Caching the failure for the process lifetime would lock every
// encrypted group out until restart after a transient
// screen-lock. The window keeps the storm bound: at most one
// keyring read per window while the collection stays locked.
const vaultKeyringDefinitiveRetry = 5 * time.Minute

// keyringCacheKey is the strike/negative cache key for the
// keyring source. Unlike the command source, the keyring read is
// vault-ID-blind (one Secret Service entry serves every ID), so
// the retry budget is shared: G encrypted groups with a locked
// collection cost one budget, not G.
const keyringCacheKey = "keyring:"

// SetVaultClockForTest replaces the resolver's clock and returns a
// restore func. Tests use it to cross the retry-window seam end to
// end: a plugin disabled by a transient vault failure must revive
// on reload once the window passes, which the config package's own
// fake-clock tests cannot pin. Not synchronized — test suites that
// use it are serialized.
func SetVaultClockForTest(f func() time.Time) (restore func()) {
	prev := vaultNow
	vaultNow = f
	return func() { vaultNow = prev }
}

// vaultNow is the clock for transient-expiry decisions; a var so
// tests advance time without sleeping. Not synchronized — the
// config package's tests are already serialized by their global
// env-var usage.
var vaultNow = time.Now

// maxVaultIDLen bounds vault ID labels in config map keys.
const maxVaultIDLen = 64

// vaultIDConfigPattern validates vault ID labels in config map keys.
var vaultIDConfigPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// errVaultResolverClosed is returned when the command source runs
// after Close (shutdown).
var errVaultResolverClosed = errors.New("vault password resolver is closed")

// vaultCommandResult caches the outcome of one vault password command
// exec. Successes are cached for the process lifetime: each exec may
// require a hardware token touch, so a healthy broker runs at most
// once per vault ID per process. Failures are retried: they expire
// after vaultCommandTransientRetry and are retried at most
// vaultCommandTransientMax consecutive times, after which they are
// cached as definitive — a broken broker must not turn N encrypted
// credential groups into N unbounded waits.
type vaultCommandResult struct {
	password []byte
	err      error
	// transient marks a retryable failure; expires is when the
	// cached entry stops being served (transient entries only).
	transient bool
	expires   time.Time
}

// copy returns a copy of the cached password so callers cannot zero
// the cached bytes.
func (r *vaultCommandResult) copy() ([]byte, error) {
	if r.err != nil {
		return nil, r.err
	}
	cp := make([]byte, len(r.password))
	copy(cp, r.password)
	return cp, nil
}

// inflightVaultCommand deduplicates concurrent command execs for the
// same vault ID (single-flight).
type inflightVaultCommand struct {
	done chan struct{}
	res  *vaultCommandResult
}

// vaultResolver resolves vault passwords by vault ID. Env-var
// passwords are cached on first read and unset from the process
// environment. Password files are re-read on each call to pick up
// rotations. The command source is cached per vault ID for the
// process lifetime (each exec may cost a hardware token touch) and
// runs outside the mutex: a touch wait of up to the timeout must not
// block concurrent resolutions.
type vaultResolver struct {
	cfg *Config

	mu       sync.Mutex
	envCache map[string][]byte
	consumed map[string]bool

	// cmdCache is keyed by vault ID ("" for the default password);
	// one command can return different passwords per ID, so results
	// are never shared across IDs.
	cmdCache map[string]*vaultCommandResult
	inflight map[string]*inflightVaultCommand
	// transientStrikes counts consecutive transient failures per
	// cache key: vault ID for the command source (one command can
	// return different passwords per ID), the shared
	// keyringCacheKey for the keyring source (ID-blind read).
	transientStrikes map[string]int

	closed bool
	// source labels the first source that successfully answered a
	// resolve, for diagnostics: the doctor labeler cannot re-derive
	// it from the environment afterwards because env sources unset
	// their vars on first read.
	source string
	// envFiles records WTMCP_VAULT_PASSWORD_FILE values consumed by
	// this resolver. The env var is unset on first read — before the
	// manager may exist — so the path is otherwise unavailable to
	// the sanitizer that must keep it out of LLM-visible reasons.
	envFiles []string
	ctx      context.Context
	cancel   context.CancelFunc
}

// VaultPasswordCloser cancels in-flight command execs and zeros
// cached vault passwords. Call during shutdown for best-effort
// memory hygiene. Note: Go's GC may retain copies from prior
// readEnvCached calls -- this is best-effort only.
type VaultPasswordCloser struct {
	r *vaultResolver
}

// Close cancels in-flight command execs, zeros and deletes all
// cached vault password entries.
func (c *VaultPasswordCloser) Close() error {
	if c.r == nil {
		return nil
	}
	return c.r.close()
}

// Cancel cancels the resolver context without joining in-flight
// execs or zeroing caches. Shutdown calls it before joining the
// control watcher: a control reload parked behind a broker-blocked
// cold start holds the manager locks Stop() waits on, and this
// cancel is what unwinds the blocked resolve (broker exec kill,
// keyring read select) so the reload can finish and Stop() can
// return. Close() later does the full teardown (joining execs,
// zeroing caches). Idempotent and safe before or after Close().
func (c *VaultPasswordCloser) Cancel() {
	if c == nil || c.r == nil {
		return
	}
	c.r.cancel()
}

// ResetNegativeCache clears every cached negative result and all
// strike counters, keeping successes cached. A deliberate recovery
// (plugin_reload of a vault-disabled plugin) re-attempts every
// source instead of answering from a latched negative until
// restart. The reset cannot be keyed by vault ID: broker-served
// 1.2 labels (for example "$ANSIBLE_VAULT;1.2;AES256;prod") never
// appear in any config map, so only a full sweep reaches them.
func (c *VaultPasswordCloser) ResetNegativeCache() {
	if c == nil || c.r == nil {
		return
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	for id, res := range c.r.cmdCache {
		if res.err != nil {
			delete(c.r.cmdCache, id)
		}
	}
	c.r.transientStrikes = make(map[string]int)
}

// ConsumedEnvFiles returns the WTMCP_VAULT_PASSWORD_FILE values this
// resolver consumed. The env var is unset on first read (which can
// happen before the manager exists — non-lazy startup resolves
// env.d before NewManager), so the path is otherwise lost to the
// manager's reason sanitizer. Returns a copy; safe to call
// concurrently with resolves.
func (c *VaultPasswordCloser) ConsumedEnvFiles() []string {
	if c == nil || c.r == nil {
		return nil
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	return append([]string(nil), c.r.envFiles...)
}

// Source returns a label for the first source that successfully
// answered a resolve in this process ("" if none did). It lets
// diagnostics report the effective source even after env vars were
// consumed by an earlier resolve. Read-only; never resolves.
func (c *VaultPasswordCloser) Source() string {
	if c.r == nil {
		return ""
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	return c.r.source
}

func (r *vaultResolver) close() error {
	r.cancel()

	// Join in-flight broker execs before returning (bounded by
	// vaultCommandCloseJoinTimeout). Cancelling the context only
	// ARMS the kill — killProcessGroup is delivered asynchronously
	// by the exec machinery — and the broker runs in its own
	// process group, outside the reach of a group kill of wtmcp.
	// Exiting before the kill lands orphans a broker that may
	// still hold the hardware-token prompt: the operator's next
	// touch is consumed by the orphan and the respawned instance
	// burns a strike on the timeout.
	r.mu.Lock()
	calls := make([]*inflightVaultCommand, 0, len(r.inflight))
	for _, call := range r.inflight {
		calls = append(calls, call)
	}
	r.mu.Unlock()
	// Real wall time, not the test clock: shutdown pacing must not
	// depend on the transient-expiry fake.
	deadline := time.Now().Add(vaultCommandCloseJoinTimeout)
	for _, call := range calls {
		wait := time.Until(deadline)
		if wait <= 0 {
			break
		}
		select {
		case <-call.done:
		case <-time.After(wait):
			// Outlived the join window: left to the OS rather
			// than hanging shutdown on a wedged broker.
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true
	for k, v := range r.envCache {
		for i := range v {
			v[i] = 0
		}
		delete(r.envCache, k)
	}
	for k, res := range r.cmdCache {
		if res.password != nil {
			for i := range res.password {
				res.password[i] = 0
			}
			res.password = nil
		}
		// A cached success must never read back as a zero-length
		// password with a nil error after Close: give every
		// zeroed entry the closed error (negative-cache entries
		// keep their real error).
		if res.err == nil {
			res.err = errVaultResolverClosed
		}
		delete(r.cmdCache, k)
	}
	return nil
}

// ResolveVaultPassword returns a closure that resolves vault
// passwords by vault ID, and a closer that cancels in-flight command
// execs and zeros the caches. The returned closure is safe for
// concurrent use.
func ResolveVaultPassword(cfg *Config) (func(vaultID string) ([]byte, error), *VaultPasswordCloser) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &vaultResolver{
		cfg:              cfg,
		envCache:         make(map[string][]byte),
		consumed:         make(map[string]bool),
		cmdCache:         make(map[string]*vaultCommandResult),
		inflight:         make(map[string]*inflightVaultCommand),
		transientStrikes: make(map[string]int),
		ctx:              ctx,
		cancel:           cancel,
	}
	return r.resolve, &VaultPasswordCloser{r: r}
}

func (r *vaultResolver) resolve(vaultID string) ([]byte, error) {
	r.mu.Lock()

	if vaultID != "" {
		password, err := r.resolveNamedVaultIDLocked(vaultID)
		if password != nil || err != nil {
			if err == nil && r.source == "" {
				r.source = "vault ID " + vaultID
			}
			r.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return password, nil
		}
		// No per-ID source matched: fall through to the default
		// chain preserving the original vault ID, so an ID-aware
		// command source can distinguish it. Results are cached
		// per ID and never reused for other IDs.
	}

	// Default chain, in priority order. Env and file sources are
	// fast and run under the lock; the command source execs outside
	// it (it may block on a hardware token for up to the timeout).
	if password := readEnvCached("WTMCP_VAULT_PASSWORD", r.envCache, r.consumed); password != nil {
		if r.source == "" {
			r.source = "env var"
		}
		r.mu.Unlock()
		return password, nil
	}

	if fileEnv := readEnvCached("WTMCP_VAULT_PASSWORD_FILE", r.envCache, r.consumed); fileEnv != nil {
		r.envFiles = append(r.envFiles, string(fileEnv))
		password, err := ReadPasswordFile(string(fileEnv))
		if err == nil && r.source == "" {
			r.source = "env var file"
		}
		r.mu.Unlock()
		return password, err
	}

	if len(r.cfg.Secrets.VaultPasswordCommand) > 0 {
		r.mu.Unlock()
		password, err := r.resolveCommand(vaultID)
		if err == nil {
			// Label under the mutex: an unlocked fast-path read of
			// r.source here races the locked write from a concurrent
			// resolver (formal data race even for a diagnostic label).
			r.mu.Lock()
			if r.source == "" {
				r.source = "command"
			}
			r.mu.Unlock()
		}
		return password, err
	}

	if r.cfg.Secrets.VaultPasswordKeyring != "" {
		key := r.cfg.Secrets.VaultPasswordKeyring
		// Outside the mutex: a hung Secret Service daemon must not
		// block concurrent resolutions, and the read is bounded by
		// vault_password_keyring_timeout with the command source's
		// failure-strike policy.
		r.mu.Unlock()
		password, err := r.resolveKeyring(key)
		if err == nil {
			// Label under the mutex: this branch has no single-flight,
			// so a concurrent resolver's locked write lands inside the
			// unlocked-read window above (data race without the lock).
			r.mu.Lock()
			if r.source == "" {
				r.source = "keyring"
			}
			r.mu.Unlock()
		}
		return password, err
	}

	if r.cfg.Secrets.VaultPasswordFile != "" {
		password, err := ReadPasswordFile(r.cfg.Secrets.VaultPasswordFile)
		if err == nil && r.source == "" {
			r.source = "config file"
		}
		r.mu.Unlock()
		return password, err
	}

	r.mu.Unlock()
	return nil, fmt.Errorf("no vault password configured — set WTMCP_VAULT_PASSWORD, " +
		"WTMCP_VAULT_PASSWORD_FILE, secrets.vault_password_command, " +
		"secrets.vault_password_keyring, or secrets.vault_password_file in config.yaml")
}

// resolveNamedVaultIDLocked tries per-ID sources before falling back
// to the default chain. A nil password with nil error means no
// per-ID source matched. Must be called with r.mu held.
func (r *vaultResolver) resolveNamedVaultIDLocked(vaultID string) ([]byte, error) {
	envKey := "WTMCP_VAULT_PASSWORD_" + strings.ToUpper(vaultID)
	if password := readEnvCached(envKey, r.envCache, r.consumed); password != nil {
		return password, nil
	}

	if r.cfg.Secrets.VaultIDs != nil {
		if path, ok := r.cfg.Secrets.VaultIDs[vaultID]; ok && path != "" {
			return ReadPasswordFile(path)
		}
	}

	return nil, nil
}

// Every copy of a cached result is taken while holding r.mu:
// close() zeroes cache entries in place under the same mutex, so an
// unlocked copy could observe a torn or all-zero password and
// present it as a success.
// cachedCommandResultLocked returns the cached result for vaultID
// after applying the transient-expiry rule: an expired transient
// entry is deleted and reported absent so the caller re-execs. Must
// be called with r.mu held.
func (r *vaultResolver) cachedCommandResultLocked(vaultID string) (*vaultCommandResult, bool) {
	res, ok := r.cmdCache[vaultID]
	if !ok {
		return nil, false
	}
	if res.transient && !vaultNow().Before(res.expires) {
		delete(r.cmdCache, vaultID)
		return nil, false
	}
	return res, true
}

// recordCommandResultLocked caches a command result under the
// transient retry policy. Must be called with r.mu held.
func (r *vaultResolver) recordCommandResultLocked(vaultID string, res *vaultCommandResult) {
	if res.err != nil {
		// Every failure is transient up to the cap: timeouts (a
		// missed hardware-token touch) and fast errors alike (a
		// wrong YubiKey PIN answered by the broker in milliseconds —
		// operator-correctable without a restart). The cap bounds the
		// worst case at vaultCommandTransientMax execs per vault ID
		// per process, so a broken broker still fails fast for good.
		r.transientStrikes[vaultID]++
		if r.transientStrikes[vaultID] < vaultCommandTransientMax {
			res.transient = true
			res.expires = vaultNow().Add(vaultCommandTransientRetry)
		}
		// At or above the cap the failure is cached as definitive.
	} else {
		delete(r.transientStrikes, vaultID)
	}
	r.cmdCache[vaultID] = res
}

// resolveKeyring resolves the vault password via the keyring source,
// reading outside the resolver mutex. Successes are never cached —
// re-reading picks up rotation. Failures follow the command source's
// policy: transient for vaultCommandTransientRetry, definitive after
// vaultCommandTransientMax consecutive strikes, so a locked keyring
// under an LLM-driven plugin_reload loop cannot serialize unbounded
// timeout waits behind the reload mutex.
func (r *vaultResolver) resolveKeyring(key string) ([]byte, error) {
	// The read is ID-blind: one Secret Service entry serves every
	// vault ID, so the strike and negative caches are shared across
	// IDs (keyringCacheKey). A per-ID key would multiply the
	// serialized timeout waits by the number of encrypted groups.
	cacheKey := keyringCacheKey

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errVaultResolverClosed
	}
	if res, ok := r.cachedCommandResultLocked(cacheKey); ok {
		// Only failures are ever stored; a hit is a negative cache
		// entry (transient or definitive).
		password, err := res.copy()
		r.mu.Unlock()
		return password, err
	}
	r.mu.Unlock()

	timeout := r.cfg.Secrets.VaultPasswordKeyringTimeout
	if timeout <= 0 {
		timeout = defaultVaultKeyringTimeout
	}
	password, err := readVaultPasswordKeyring(r.ctx, key, timeout)

	r.mu.Lock()
	switch {
	case r.closed:
		// Close ran while the read was in flight; zero the result
		// instead of recording it after Close.
		if password != nil {
			for i := range password {
				password[i] = 0
			}
			password = nil
		}
		err = errVaultResolverClosed
	case err != nil:
		r.transientStrikes[cacheKey]++
		res := &vaultCommandResult{err: err}
		if r.transientStrikes[cacheKey] < vaultCommandTransientMax {
			res.transient = true
			res.expires = vaultNow().Add(vaultCommandTransientRetry)
		} else {
			// At or above the cap the failure outlives the transient
			// window, but not the process: the keyring's failure mode
			// (a locked collection) is external state that can change
			// without a restart, so the entry expires and the lock
			// state is re-probed after vaultKeyringDefinitiveRetry.
			res.transient = true
			res.expires = vaultNow().Add(vaultKeyringDefinitiveRetry)
		}
		r.cmdCache[cacheKey] = res
	default:
		delete(r.transientStrikes, cacheKey)
		delete(r.cmdCache, cacheKey)
	}
	r.mu.Unlock()
	return password, err
}

// resolveCommand resolves the vault password via the configured
// command, exec'ing outside the resolver mutex with single-flight
// dedup per vault ID. Successes are cached for the process
// lifetime; failures are transient for the retry window and
// definitive only after the strike cap (see
// recordCommandResultLocked), so an operator-correctable denial —
// a missed hardware-token touch, a wrong PIN — retries without a
// restart while a broken broker still fails fast for good.
// Command failure is a hard error — it never falls through to the
// weaker file sources.
func (r *vaultResolver) resolveCommand(vaultID string) ([]byte, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errVaultResolverClosed
	}
	if res, ok := r.cachedCommandResultLocked(vaultID); ok {
		password, err := res.copy()
		r.mu.Unlock()
		return password, err
	}
	if call := r.inflight[vaultID]; call != nil {
		r.mu.Unlock()
		<-call.done
		r.mu.Lock()
		var password []byte
		var err error
		if res, ok := r.cachedCommandResultLocked(vaultID); ok {
			password, err = res.copy()
		} else if call.res != nil {
			password, err = call.res.copy()
		} else {
			err = errVaultResolverClosed
		}
		r.mu.Unlock()
		return password, err
	}
	call := &inflightVaultCommand{done: make(chan struct{})}
	r.inflight[vaultID] = call
	r.mu.Unlock()

	res := r.execVaultPasswordCommand(vaultID)

	r.mu.Lock()
	delete(r.inflight, vaultID)
	if r.closed {
		// Close ran while the command was in flight; zero the
		// result instead of repopulating the cache after Close.
		if res.password != nil {
			for i := range res.password {
				res.password[i] = 0
			}
			res.password = nil
		}
		res.err = errVaultResolverClosed
	} else {
		r.recordCommandResultLocked(vaultID, res)
	}
	password, err := res.copy()
	r.mu.Unlock()

	call.res = res
	close(call.done)
	return password, err
}

func (r *vaultResolver) execVaultPasswordCommand(vaultID string) *vaultCommandResult {
	timeout := r.cfg.Secrets.VaultPasswordCommandTimeout
	if timeout <= 0 {
		timeout = defaultVaultCommandTimeout
	}
	password, err := runVaultPasswordCommand(r.ctx, r.cfg.Secrets.VaultPasswordCommand, vaultID, timeout)
	return &vaultCommandResult{password: password, err: err}
}

// readEnvCached reads an environment variable, caching the value on
// first access and unsetting the env var to prevent child process
// inheritance. Returns nil if not set or empty.
func readEnvCached(key string, cache map[string][]byte, consumed map[string]bool) []byte {
	if cached, ok := cache[key]; ok {
		cp := make([]byte, len(cached))
		copy(cp, cached)
		return cp
	}
	if consumed[key] {
		return nil
	}

	val, ok := os.LookupEnv(key)
	if !ok || val == "" {
		consumed[key] = true
		return nil
	}

	password := []byte(val)
	cache[key] = password
	os.Unsetenv(key) //nolint:errcheck // best-effort cleanup
	consumed[key] = true
	cp := make([]byte, len(password))
	copy(cp, password)
	return cp
}

// ReadPasswordFile reads a vault password from a file with full
// validation: symlink rejection, permission checks, and owner
// verification. Exactly one trailing newline is stripped to match
// ansible-vault behavior.
func ReadPasswordFile(path string) ([]byte, error) {
	if err := RejectSymlink(path); err != nil {
		return nil, fmt.Errorf("vault password file: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("vault password file: %w", err)
	}

	if err := CheckPermissions(path, info); err != nil {
		return nil, fmt.Errorf("vault password file: %w", err)
	}

	if err := checkOwner(path, info); err != nil {
		return nil, fmt.Errorf("vault password file: %w", err)
	}

	data, err := os.ReadFile(path) //nolint:gosec // path validated above
	if err != nil {
		return nil, fmt.Errorf("vault password file: %w", err)
	}

	data = stripTrailingNewline(data)
	// Whitespace-only passwords are rejected the way ansible's
	// str.strip() treats them — empty. A file of blanks is a
	// misconfiguration, not a password.
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("vault password file is empty (whitespace-only): %s", path)
	}

	return data, nil
}

// checkOwner verifies that the file is owned by the current user or
// root. Prevents reading password files owned by other users.
func checkOwner(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	currentUID := os.Getuid()
	if currentUID < 0 {
		return nil
	}
	fileUID := stat.Uid
	if fileUID != uint32(currentUID) && fileUID != 0 { //nolint:gosec // uid is non-negative (checked above)
		return fmt.Errorf(
			"vault password file %s is owned by uid %d, "+
				"must be owned by current user (uid %d) or root",
			path, fileUID, currentUID,
		)
	}
	return nil
}

// stripTrailingNewline removes a trailing \r\n or \n to match
// ansible-vault password file behavior. Ansible's Python
// implementation uses str.strip(), which handles both.
func stripTrailingNewline(data []byte) []byte {
	if len(data) >= 2 && data[len(data)-2] == '\r' && data[len(data)-1] == '\n' {
		return data[:len(data)-2]
	}
	if len(data) > 0 && data[len(data)-1] == '\n' {
		return data[:len(data)-1]
	}
	return data
}

// ValidateVaultIDConfigs validates vault ID labels in the config map.
func ValidateVaultIDConfigs(ids map[string]string) error {
	for id := range ids {
		if len(id) > maxVaultIDLen {
			return fmt.Errorf("vault ID %q in config too long: %d chars (max %d)", id, len(id), maxVaultIDLen)
		}
		if !vaultIDConfigPattern.MatchString(id) {
			return fmt.Errorf("invalid vault ID %q in config: must match [a-zA-Z0-9_-]+", id)
		}
	}
	return nil
}

// ValidateVaultPasswordCommand validates the command source config.
// argv[0] must be an absolute path: wtmcp is spawned by MCP clients
// that control the inherited PATH, and a bare command name would let
// a client-planted shim proxy the broker and capture the vault
// password. An empty slice means the source is unset. A zero timeout
// means the default; a negative one is a config error.
func ValidateVaultPasswordCommand(argv []string, timeout time.Duration) error {
	if len(argv) == 0 {
		return nil
	}
	if argv[0] == "" {
		return fmt.Errorf("secrets.vault_password_command: first element must not be empty")
	}
	if !filepath.IsAbs(argv[0]) {
		return fmt.Errorf(
			"secrets.vault_password_command: %q must be an absolute path (PATH lookup is not allowed)",
			argv[0],
		)
	}
	for i, arg := range argv {
		if arg == "" {
			return fmt.Errorf("secrets.vault_password_command: element %d must not be empty", i)
		}
	}
	if timeout < 0 {
		return fmt.Errorf("secrets.vault_password_command_timeout must be positive, got %s", timeout)
	}
	return nil
}

// ValidateVaultPasswordKeyring validates the keyring source config.
// An empty key means the source is unset. A zero timeout means the
// default; a negative one is a config error.
func ValidateVaultPasswordKeyring(key string, timeout time.Duration) error {
	if key == "" {
		return nil
	}
	if timeout < 0 {
		return fmt.Errorf("secrets.vault_password_keyring_timeout must be positive, got %s", timeout)
	}
	return nil
}
