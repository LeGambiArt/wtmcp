package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeGambiArt/wtmcp/internal/secrets/pinentry"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"github.com/LeGambiArt/wtmcp/internal/secrets/wtmcpvault"
)

func TestMultiDecryptorAnsibleVault(t *testing.T) {
	password := []byte("test-password")
	plaintext := []byte("TOKEN=secret123")

	encrypted, err := vault.Encrypt(plaintext, password)
	if err != nil {
		t.Fatal(err)
	}

	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			pw := make([]byte, len(password))
			copy(pw, password)
			return pw, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	decrypted, err := d.Decrypt(encrypted, "test-group")
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("got %q, want %q", decrypted, plaintext)
	}
}

func TestMultiDecryptorWtmcpVault(t *testing.T) {
	password := []byte("test-password")
	plaintext := []byte("GITHUB_TOKEN=ghp_abc123")
	group := "github"

	encrypted, err := wtmcpvault.EncryptPasswordWithContext(plaintext, password, group)
	if err != nil {
		t.Fatal(err)
	}

	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			pw := make([]byte, len(password))
			copy(pw, password)
			return pw, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	decrypted, err := d.Decrypt(encrypted, group)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("got %q, want %q", decrypted, plaintext)
	}
}

func TestMultiDecryptorPasswordCaching(t *testing.T) {
	password := []byte("cached-pw")
	callCount := 0

	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			callCount++
			pw := make([]byte, len(password))
			copy(pw, password)
			return pw, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	for i := range 3 {
		group := "test"
		encrypted, err := wtmcpvault.EncryptPasswordWithContext(
			[]byte("SECRET=value"), password, group)
		if err != nil {
			t.Fatalf("encrypt %d: %v", i, err)
		}

		_, err = d.Decrypt(encrypted, group)
		if err != nil {
			t.Fatalf("decrypt %d: %v", i, err)
		}
	}

	if callCount != 1 {
		t.Errorf("resolver called %d times, want 1 (password should be cached)", callCount)
	}
}

func TestMultiDecryptorPlaintext(t *testing.T) {
	d, err := NewMultiDecryptor(MultiDecryptorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	_, err = d.Decrypt([]byte("TOKEN=plaintext"), "test")
	if err == nil {
		t.Fatal("expected error for plaintext data")
	}
}

func TestMultiDecryptorNoResolver(t *testing.T) {
	d, err := NewMultiDecryptor(MultiDecryptorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	encrypted, _ := vault.Encrypt([]byte("data"), []byte("pw"))
	_, err = d.Decrypt(encrypted, "test")
	if err == nil {
		t.Fatal("expected error with no resolver")
	}
}

func TestMultiDecryptorWtmcpPasswordFailureCarriesResolverReason(t *testing.T) {
	// A failing resolver's reason (broker denial, timeout, missing
	// keyring entry) is what the operator needs: the $WTMCP_VAULT
	// fallback must wrap it, not replace it with generic advice
	// that lists sources the operator has not configured.
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(string) ([]byte, error) {
			return nil, fmt.Errorf("vault password command failed: broker: exit status 1")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	_, err = d.resolveWtmcpPassword()
	if err == nil {
		t.Fatal("expected failure")
	}
	if !strings.Contains(err.Error(), "no vault password available") {
		t.Errorf("error must name the missing password, got: %v", err)
	}
	if !strings.Contains(err.Error(), "vault password command failed: broker: exit status 1") {
		t.Errorf("error must carry the resolver's reason, got: %v", err)
	}
	if strings.Contains(err.Error(), "install pinentry") {
		t.Errorf("error must not replace the reason with generic advice, got: %v", err)
	}
}

func TestMultiDecryptorClose(t *testing.T) {
	password := []byte("pw")
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			pw := make([]byte, len(password))
			copy(pw, password)
			return pw, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	group := "test"
	encrypted, _ := wtmcpvault.EncryptPasswordWithContext([]byte("data"), password, group)
	_, err = d.Decrypt(encrypted, group)
	if err != nil {
		t.Fatal(err)
	}

	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// Cached password should be zeroed.
	if d.cachedPassword != nil {
		t.Error("cached password should be nil after Close")
	}
}

func TestMultiDecryptorFIDO2NotImplemented(t *testing.T) {
	d, err := NewMultiDecryptor(MultiDecryptorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	data := []byte("$WTMCP_VAULT;1;FIDO2;AES256GCM\n" + string(make([]byte, 50)))
	_, err = d.Decrypt(data, "test")
	if err == nil {
		t.Fatal("expected error for FIDO2")
	}
	if !strings.Contains(err.Error(), "not yet implemented") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestMultiDecryptorPKCS11NotImplemented(t *testing.T) {
	d, err := NewMultiDecryptor(MultiDecryptorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	data := []byte("$WTMCP_VAULT;1;PKCS11;AES256GCM\n" + string(make([]byte, 50)))
	_, err = d.Decrypt(data, "test")
	if err == nil {
		t.Fatal("expected error for PKCS11")
	}
	if !strings.Contains(err.Error(), "not yet implemented") {
		t.Errorf("unexpected error: %v", err)
	}
}

// parkingPinentryScript writes a mock pinentry that answers the
// greeting and SET* commands, records its pid, then parks on GETPIN.
// The sleep is short so a use-site regression (prompt not bound to
// the shutdown context) leaves at most a 45s stray, not a 5-minute
// one. The pinentry package's own mock cannot be reused across
// packages.
func parkingPinentryScript(t *testing.T, marker, pidfile string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-pinentry")
	content := `#!/bin/sh
echo $$ >> ` + pidfile + `
echo "OK Pleased to meet you"
while IFS= read -r line; do
    case "$line" in
        GETPIN)
            touch ` + marker + `
            sleep 45 >/dev/null 2>&1
            ;;
        BYE)
            echo "OK closing connection"
            exit 0
            ;;
        *)
            echo "OK"
            ;;
    esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // test mock needs exec permission
		t.Fatal(err)
	}
	return script
}

// waitForFile polls bounded for path to exist — the parking marker
// that proves the prompt is up before the test cancels.
func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestMultiDecryptor_ShutdownCtxKillsParkedPrompt pins the shutdown
// contract end to end at the decryptor: a prompt parked on GETPIN is
// killed when the shutdown context is cancelled, the error surfaces
// context.Canceled, and the cancelled prompt neither falls back to
// the resolver nor populates the password cache. Park-then-cancel is
// the production choreography; a pre-cancelled context would only
// pin GetPasswordContext's select, not the binding.
func TestMultiDecryptor_ShutdownCtxKillsParkedPrompt(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "prompt-up")
	pidfile := filepath.Join(t.TempDir(), "pinentry.pid")
	t.Setenv("WTMCP_PINENTRY", parkingPinentryScript(t, marker, pidfile))

	var resolverCalls atomic.Int64
	decryptorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			resolverCalls.Add(1)
			return []byte("pw"), nil
		},
		UsePinentry: true,
		ShutdownCtx: decryptorCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	plaintext := []byte("TOKEN=secret")
	encrypted, err := wtmcpvault.EncryptPasswordWithContext(plaintext, []byte("pw"), "grp")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := d.Decrypt(encrypted, "grp")
		done <- err
	}()

	waitForFile(t, marker, 10*time.Second) // the prompt is parked

	cancel() // what the shutdown goroutine performs

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("shutdown-cancelled prompt must surface context.Canceled, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Decrypt still parked 10s after the shutdown context was cancelled — " +
			"resolveWtmcpPassword is not bound to ShutdownCtx")
	}
	if got := resolverCalls.Load(); got != 0 {
		t.Fatalf("shutdown-killed prompt fell back to the resolver (%d calls); "+
			"a masked cancellation must not retry other password sources", got)
	}
	if d.passwordCached {
		t.Fatal("a shutdown-cancelled prompt must not populate the password cache")
	}
}

// TestMultiDecryptor_PinentryErrorStillFallsBack pins that the
// shutdown guard keys on the shutdown context's state, not on the
// prompt error: with the shutdown context alive, a failing prompt
// still falls through to the resolver (the pre-existing recovery
// path for pinentry timeouts and errors).
func TestMultiDecryptor_PinentryErrorStillFallsBack(t *testing.T) {
	t.Setenv("WTMCP_PINENTRY", failingPinentryScript(t))

	password := []byte("resolver-pw")
	plaintext := []byte("TOKEN=via-resolver")
	encrypted, err := wtmcpvault.EncryptPasswordWithContext(plaintext, password, "grp")
	if err != nil {
		t.Fatal(err)
	}

	decryptorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var resolverCalls atomic.Int64
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			resolverCalls.Add(1)
			pw := make([]byte, len(password))
			copy(pw, password)
			return pw, nil
		},
		UsePinentry: true,
		ShutdownCtx: decryptorCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	decrypted, err := d.Decrypt(encrypted, "grp")
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("got %q, want %q", decrypted, plaintext)
	}
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("resolver calls = %d, want exactly 1 (the pinentry failure must fall through)", got)
	}
	if !d.passwordCached {
		t.Fatal("the resolver-resolved password must be cached after the fallback")
	}
}

// failingPinentryScript answers the handshake but fails GETPIN with
// a non-cancellation error, forcing the resolver fallback.
func failingPinentryScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-pinentry")
	content := `#!/bin/sh
echo "OK Pleased to meet you"
while IFS= read -r line; do
    case "$line" in
        GETPIN)
            echo "ERR 524281 Not implemented"
            ;;
        BYE)
            echo "OK closing connection"
            exit 0
            ;;
        *)
            echo "OK"
            ;;
    esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // test mock needs exec permission
		t.Fatal(err)
	}
	return script
}

// dyingPinentryScript answers the handshake then dies on GETPIN —
// the prompt fails with a non-cancellation error, triggering the
// restart path.
func dyingPinentryScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-pinentry")
	content := `#!/bin/sh
echo "OK Pleased to meet you"
while IFS= read -r line; do
    case "$line" in
        GETPIN)
            exit 1
            ;;
        *)
            echo "OK"
            ;;
    esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // test mock needs exec permission
		t.Fatal(err)
	}
	return script
}

// TestMultiDecryptor_DeadPinentryRestarts pins the restart contract:
// a dead pinentry (killed prompt, broken pipe) must not permanently
// and silently re-route $WTMCP_VAULT acquisition to the resolver —
// the fallback is logged, the client restarts, and the next resolve
// prompts again. Without the restart, the second Decrypt hits the
// dead process's broken pipe and the resolver answers instead
// (resolverCalls != 0 discriminates).
func TestMultiDecryptor_DeadPinentryRestarts(t *testing.T) {
	t.Setenv("WTMCP_PINENTRY", dyingPinentryScript(t))

	password := []byte("pinentry-pw")
	plaintext := []byte("TOKEN=via-pinentry")
	encrypted, err := wtmcpvault.EncryptPasswordWithContext(plaintext, password, "grp")
	if err != nil {
		t.Fatal(err)
	}

	var resolverCalls atomic.Int64
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			resolverCalls.Add(1)
			return nil, fmt.Errorf("resolver deliberately failing: pinentry must answer")
		},
		UsePinentry: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	// First prompt: the mock dies on GETPIN — a non-cancellation
	// failure that must trigger the restart path and (once) the
	// resolver fallback.
	if _, err := d.Decrypt(encrypted, "grp"); err == nil {
		t.Fatal("first Decrypt must fail: the dying mock cannot answer GETPIN")
	}
	callsAfterFirst := resolverCalls.Load()

	// Swap the mock for a working pinentry (findPinentry re-reads the
	// env at construction, and the restart path re-constructs).
	t.Setenv("WTMCP_PINENTRY", workingPinentryScript(t, string(password)))

	decrypted, err := d.Decrypt(encrypted, "grp")
	if err != nil {
		t.Fatalf("second Decrypt must re-prompt via the restarted client: %v", err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Errorf("got %q, want %q", decrypted, plaintext)
	}
	if got := resolverCalls.Load() - callsAfterFirst; got != 0 {
		t.Fatalf("resolver calls during second Decrypt = %d; the restarted pinentry must answer, not the resolver", got)
	}
	if !d.passwordCached {
		t.Fatal("the pinentry-resolved password must be cached")
	}
}

// workingPinentryScript is mockPinentryScript's shape for this
// package: answers the handshake and GETPIN with the password.
func workingPinentryScript(t *testing.T, password string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-pinentry")
	content := `#!/bin/sh
echo "OK Pleased to meet you"
while IFS= read -r line; do
    case "$line" in
        GETPIN)
            echo "D ` + password + `"
            echo "OK"
            ;;
        BYE)
            echo "OK closing connection"
            exit 0
            ;;
        *)
            echo "OK"
            ;;
    esac
done
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // test mock needs exec permission
		t.Fatal(err)
	}
	return script
}

// TestMultiDecryptor_PinentryTimeoutIsTerminal pins the shared
// deadline: a plain prompt timeout is terminal — no restart on a
// fresh budget (the old behavior parked a second full window,
// doubling the stall under the reload mutex) — and the killed
// client is reaped so no zombie survives.
func TestMultiDecryptor_PinentryTimeoutIsTerminal(t *testing.T) {
	restoreTimeout := pinentry.SetDefaultTimeoutForTest(100 * time.Millisecond)
	defer restoreTimeout()
	budget := pinentry.PromptTimeout()

	marker := filepath.Join(t.TempDir(), "prompt-up")
	pidfile := filepath.Join(t.TempDir(), "pinentry.pid")
	t.Setenv("WTMCP_PINENTRY", parkingPinentryScript(t, marker, pidfile))

	var resolverCalls atomic.Int64
	decryptorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := NewMultiDecryptor(MultiDecryptorConfig{
		AnsibleResolver: func(_ string) ([]byte, error) {
			resolverCalls.Add(1)
			return nil, fmt.Errorf("resolver deliberately failing: pinentry must be the only source")
		},
		UsePinentry: true,
		ShutdownCtx: decryptorCtx,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	plaintext := []byte("TOKEN=x")
	encrypted, err := wtmcpvault.EncryptPasswordWithContext(plaintext, []byte("pw"), "grp")
	if err != nil {
		t.Fatal(err)
	}

	// Capture the decryptor's log: the terminal-timeout path is
	// what stops a retry, and its log line is the deterministic
	// oracle (a retryable-timeout implementation logs the restart
	// note instead and prompts a second client on the spent
	// budget).
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	start := time.Now()
	if _, err := d.Decrypt(encrypted, "grp"); err == nil {
		t.Fatal("expected failure: the prompt times out and the resolver deliberately fails")
	}
	log.SetOutput(os.Stderr)
	elapsed := time.Since(start)
	// ONE budget: the retry (if any) runs on the spent deadline, so
	// the stall stays at a single window.
	if elapsed >= 2*budget {
		t.Fatalf("stall = %v, beyond one prompt budget: the timeout was treated as retryable", elapsed)
	}
	if got := resolverCalls.Load(); got != 1 {
		t.Fatalf("resolver calls = %d, want 1 (the fallback fired once)", got)
	}
	if n := strings.Count(logs.String(), "pinentry prompt timed out"); n != 1 {
		t.Fatalf("terminal-timeout log lines = %d, want 1 (got: %s)", n, logs.String())
	}
	if strings.Contains(logs.String(), "restarting pinentry and retrying once") {
		t.Fatalf("a timed-out prompt was retried: %s", logs.String())
	}
}
