package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestVaultKeyring_TimeoutBounded(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int64
	callsByCall := map[int64]string{1: "stale-late-result", 2: "fresh-password"}
	origGet := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		n := calls.Add(1)
		if n == 1 {
			<-release // a locked collection: the prompt is never answered
		}
		return callsByCall[n], nil
	}
	t.Cleanup(func() { keyringGet = origGet; close(release) })

	set, restore := fakeVaultClock(t)
	defer restore()
	base := time.Now()
	set(base)

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "blocked-key"
	cfg.Secrets.VaultPasswordKeyringTimeout = 100 * time.Millisecond
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	// Watchdog: an unbounded read hangs the whole test binary; fail
	// the test cleanly instead.
	type outcome struct {
		password []byte
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		password, err := resolve("")
		done <- outcome{password: password, err: err}
	}()
	select {
	case out := <-done:
		if out.err == nil || !strings.Contains(out.err.Error(), "timed out") {
			t.Fatalf("want timeout error, got %v", out.err)
		}
		assertIn(t, out.err.Error(), VaultKeyringService)
		assertIn(t, out.err.Error(), "blocked-key")
		// The egress masking classifies on the source prefix; a
		// timeout error without it would bypass vaultFailureText.
		assertIn(t, out.err.Error(), "vault password keyring")
		assertNotIn(t, out.err.Error(), "stale-late-result")
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not return within the watchdog: keyring read is unbounded")
	}

	// An immediate retry serves the transient negative cache without
	// another read (strike 1 of 3).
	before := calls.Load()
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want cached timeout error, got %v", err)
	}
	if calls.Load() != before {
		t.Fatal("transient negative cache did not prevent an immediate re-read")
	}

	// After the transient window and with the collection unlocked,
	// the retry succeeds — with the fresh value, never the abandoned
	// goroutine's late result.
	set(base.Add(vaultCommandTransientRetry + time.Second))
	password, err := resolve("")
	if err != nil {
		t.Fatalf("retry after unlock: %v", err)
	}
	if string(password) != "fresh-password" {
		t.Fatalf("retry got %q; want the fresh read, not the abandoned goroutine's late result", password)
	}
}

func TestVaultKeyring_TimeoutStrikeCap(t *testing.T) {
	// After vaultCommandTransientMax consecutive failures the
	// failure outlives the transient window: no further keyring
	// reads until vaultKeyringDefinitiveRetry elapses, mirroring
	// the command source's availability bound inside the window.
	var calls atomic.Int64
	origGet := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		calls.Add(1)
		return "", keyring.ErrNotFound
	}
	t.Cleanup(func() { keyringGet = origGet })

	set, restore := fakeVaultClock(t)
	defer restore()
	now := time.Now()
	set(now)

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "capped-key"
	cfg.Secrets.VaultPasswordKeyringTimeout = 50 * time.Millisecond
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	for range vaultCommandTransientMax {
		if _, err := resolve(""); err == nil {
			t.Fatal("expected failure")
		}
		now = now.Add(vaultCommandTransientRetry + time.Second)
		set(now)
	}
	if got := calls.Load(); got != vaultCommandTransientMax {
		t.Fatalf("reads before cap = %d, want %d", got, vaultCommandTransientMax)
	}
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want definitive cached failure, got %v", err)
	}
	if got := calls.Load(); got != vaultCommandTransientMax {
		t.Fatalf("reads past cap = %d, want %d (definitive negative cache)", got, vaultCommandTransientMax)
	}

	// Past the definitive-retry window the lock state is re-probed:
	// a locked Secret Service collection is external state that can
	// change without a restart, so the failure must not lock the
	// source out for the process lifetime.
	now = now.Add(vaultKeyringDefinitiveRetry + time.Second)
	set(now)
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want the re-probe to fail while still locked, got %v", err)
	}
	if got := calls.Load(); got != vaultCommandTransientMax+1 {
		t.Fatalf("reads past definitive window = %d, want %d (one re-probe)", got, vaultCommandTransientMax+1)
	}
}

func TestVaultKeyring_StrikeBudgetSharedAcrossVaultIDs(t *testing.T) {
	// The keyring read is ID-blind: one Secret Service entry serves
	// every vault ID, so the strike budget must be shared. A per-ID
	// budget would multiply the serialized timeout waits by the
	// number of encrypted groups (each ID burning its own strikes
	// against the same locked collection).
	var calls atomic.Int64
	origGet := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		calls.Add(1)
		return "", keyring.ErrNotFound
	}
	t.Cleanup(func() { keyringGet = origGet })

	set, restore := fakeVaultClock(t)
	defer restore()
	now := time.Now()
	set(now)

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "shared-key"
	cfg.Secrets.VaultPasswordKeyringTimeout = 50 * time.Millisecond
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	// Alternate IDs, advancing past the transient window between
	// attempts: nothing but the shared budget can bound the reads.
	for i := range 2 * vaultCommandTransientMax {
		id := "prod"
		if i%2 == 1 {
			id = "dev"
		}
		if _, err := resolve(id); err == nil {
			t.Fatal("expected failure")
		}
		now = now.Add(vaultCommandTransientRetry + time.Second)
		set(now)
	}
	if got := calls.Load(); got != vaultCommandTransientMax {
		t.Fatalf("reads across IDs = %d, want %d (one shared budget)", got, vaultCommandTransientMax)
	}
}

func TestVaultKeyring_SuccessResetsStrikeBudget(t *testing.T) {
	// A successful read clears the strike and negative caches: an
	// operator unlocking the desktop mid-session must not stay one
	// strike away from locking the source out after the unlock.
	var calls atomic.Int64
	var locked atomic.Bool
	origGet := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		calls.Add(1)
		if locked.Load() {
			return "", keyring.ErrNotFound
		}
		return "unlocked-password", nil
	}
	t.Cleanup(func() { keyringGet = origGet })

	set, restore := fakeVaultClock(t)
	defer restore()
	now := time.Now()
	set(now)

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "reset-key"
	cfg.Secrets.VaultPasswordKeyringTimeout = 50 * time.Millisecond
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	locked.Store(true)

	// Burn two of the three strikes while locked.
	for range vaultCommandTransientMax - 1 {
		if _, err := resolve(""); err == nil {
			t.Fatal("expected failure while locked")
		}
		now = now.Add(vaultCommandTransientRetry + time.Second)
		set(now)
	}

	// Unlock: the next resolve succeeds and resets the budget.
	locked.Store(false)
	password, err := resolve("")
	if err != nil {
		t.Fatalf("resolve after unlock: %v", err)
	}
	if string(password) != "unlocked-password" {
		t.Fatalf("password = %q", password)
	}

	// Lock again: the fresh budget allows the full strike count,
	// not the one remaining strike.
	locked.Store(true)
	for range vaultCommandTransientMax {
		if _, err := resolve(""); err == nil {
			t.Fatal("expected failure after re-lock")
		}
		now = now.Add(vaultCommandTransientRetry + time.Second)
		set(now)
	}
	want := int64((vaultCommandTransientMax - 1) + 1 + vaultCommandTransientMax)
	if got := calls.Load(); got != want {
		t.Fatalf("reads = %d, want %d (reset budget after success)", got, want)
	}
}

func TestValidateVaultPasswordKeyring(t *testing.T) {
	if err := ValidateVaultPasswordKeyring("", -time.Second); err != nil {
		t.Errorf("unset source must skip validation, got %v", err)
	}
	if err := ValidateVaultPasswordKeyring("key", 0); err != nil {
		t.Errorf("zero timeout means the default, got %v", err)
	}
	if err := ValidateVaultPasswordKeyring("key", -time.Second); err == nil {
		t.Error("negative timeout must be rejected")
	}
}

// TestVaultKeyring_ShutdownCancelBoundsRead pins the shutdown bound
// (Premise 9): a wedged Secret Service read sits under the reload
// mutex on the cold-start path, and closer.Cancel() must end the
// wait promptly with the vault-password-keyring prefix that the
// server-side failure masking classifies on.
func TestVaultKeyring_ShutdownCancelBoundsRead(t *testing.T) {
	release := make(chan struct{})
	mockDone := make(chan struct{})
	prev := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		defer close(mockDone)
		<-release // a locked collection: the D-Bus call never returns
		return "", keyring.ErrNotFound
	}
	defer func() {
		close(release)
		<-mockDone // let the leaked mock goroutine exit before the restore
		keyringGet = prev
	}()

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "default"
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	done := make(chan error, 1)
	go func() {
		_, err := resolve("")
		done <- err
	}()

	// Give the read time to park, then cancel: the wait must end
	// with the classification prefix, well before the 60s timeout.
	time.Sleep(100 * time.Millisecond)
	closer.Cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled keyring read must fail")
		}
		if !strings.Contains(err.Error(), "vault password keyring") {
			t.Fatalf("error must carry the masking prefix, got: %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error must wrap the cancellation, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolve still parked 5s after Cancel — the shutdown bound does not hold")
	}
}

// TestVaultKeyring_CloseZeroesLateResult pins the post-Close zeroing
// (Premise 11): a read that lands after Close must not record its
// password — the result is zeroed and the resolver reports closed.
func TestVaultKeyring_CloseZeroesLateResult(t *testing.T) {
	late := make(chan struct{})
	mockDone := make(chan struct{})
	prev := keyringGet
	keyringGet = func(_, _ string) (string, error) {
		defer close(mockDone)
		<-late // the read completes only after Close
		return "late-password", nil
	}
	defer func() {
		close(late)
		<-mockDone // let the parked mock goroutine exit before the restore
		keyringGet = prev
	}()

	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordKeyring = "default"
	resolve, closer := ResolveVaultPassword(cfg)

	type result struct {
		pw  []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		pw, err := resolve("")
		done <- result{pw, err}
	}()

	time.Sleep(100 * time.Millisecond)
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// NOTE: no inline close(late) — the deferred close releases the
	// parked read; closing twice would panic.

	var res result
	select {
	case res = <-done:
		if !errors.Is(res.err, errVaultResolverClosed) {
			t.Fatalf("late read must report the closed sentinel, got: %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late read never returned")
	}
	if res.pw != nil {
		t.Fatalf("late password must be dropped (nil), got %q", string(res.pw))
	}
	// The zeroed bytes are not directly observable (the slice is
	// local to resolveKeyring), but the drop is: nothing was
	// recorded and later resolves report closed.
	if _, err := resolve(""); !errors.Is(err, errVaultResolverClosed) {
		t.Fatalf("post-Close resolve must report closed, got: %v", err)
	}
}
