package config

import (
	"context"
	"errors"
	"fmt"
	"github.com/LeGambiArt/wtmcp/internal/secrets/vault"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests re-execute the test binary to act as the broker command
// under test. Mode and payload travel via argv and env
// (VAULT_TEST_*); the guard env vars keep the helpers from running
// as tests themselves.
const (
	vaultHelperEnv       = "GO_WANT_VAULT_HELPER_PROCESS"
	vaultGrandchildEnv   = "VAULT_TEST_GRANDCHILD"
	vaultHelperTestName  = "TestVaultCommandHelperProcess"
	vaultGrandchildName  = "TestVaultCommandHelperGrandchild"
	vaultTestPassword    = "test-password-42"
	vaultTestSecretProbe = "SECRET-PASSWORD-XYZ"
)

func vaultHelperCommand(t *testing.T, args ...string) []string {
	t.Helper()
	t.Setenv(vaultHelperEnv, "1")
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{bin, "-test.run=" + vaultHelperTestName, "--"}, args...)
}

// TestVaultCommandHelperProcess is not a real test: it is the broker
// stub. Modes:
//
//	stdout           print VAULT_TEST_PAYLOAD + newline, exit 0
//	stdout-raw       print VAULT_TEST_PAYLOAD byte-exact, exit 0
//	id               print the WTMCP_VAULT_ID the child received
//	envdump          print every WTMCP_VAULT* env entry, NUL-separated
//	count            append the vault ID to VAULT_TEST_COUNTFILE, print payload
//	count-slow       like count, after a 300ms delay (single-flight window)
//	count-fail       like count, then exit 3 (negative caching)
//	count-flaky      like count, but sleep while VAULT_TEST_FLAKY_FILE
//	                 exists (timeout), else print payload
//	fail             print to stderr, exit 3
//	stdout-then-fail print payload, then exit 3
//	sleep            sleep VAULT_TEST_SLEEP_SECS seconds, then print payload
//	stdin-eof        read stdin; print EOF status as the payload
//	fork-sleep       spawn a grandchild, write its pid to
//	                 VAULT_TEST_GRANDCHILD_PIDFILE, sleep 60s
func TestVaultCommandHelperProcess(_ *testing.T) {
	if os.Getenv(vaultHelperEnv) != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	payload := os.Getenv("VAULT_TEST_PAYLOAD")
	switch args[0] {
	case "stdout":
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", payload)
	case "stdout-raw":
		_, _ = fmt.Fprint(os.Stdout, payload)
	case "id":
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", os.Getenv("WTMCP_VAULT_ID"))
	case "envdump":
		var b strings.Builder
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "WTMCP_VAULT") {
				b.WriteString(kv)
				b.WriteByte(0)
			}
		}
		_, _ = fmt.Fprint(os.Stdout, b.String())
	case "envdump-denied":
		// Print env entries matching the prefixes listed in
		// VAULT_TEST_DUMP_PREFIXES (comma-separated). The list comes
		// from the test, never from the production denylist — a
		// staged hijack variable the production filter misses shows
		// up here, making the oracle independent of the filter's
		// own contents.
		var prefixes []string
		if s := os.Getenv("VAULT_TEST_DUMP_PREFIXES"); s != "" {
			prefixes = strings.Split(s, ",")
		}
		var b strings.Builder
		for _, kv := range os.Environ() {
			for _, d := range prefixes {
				if strings.HasPrefix(kv, d) {
					b.WriteString(kv)
					b.WriteByte(0)
					break
				}
			}
		}
		_, _ = fmt.Fprint(os.Stdout, b.String())
	case "empty-with-stderr":
		_, _ = fmt.Fprintln(os.Stderr, "broker: YubiKey not inserted")
	case "stderr-flood":
		helperStderrFlood()
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", payload)
	case "stderr-flood-fail":
		helperStderrFlood()
		_, _ = fmt.Fprintln(os.Stderr, "broker exploded")
		os.Exit(3)
	case "count":
		helperCount()
		_, _ = fmt.Fprintf(os.Stdout, "%s-%s\n", payload, helperMarker())
	case "count-slow":
		time.Sleep(300 * time.Millisecond)
		helperCount()
		_, _ = fmt.Fprintf(os.Stdout, "%s-%s\n", payload, helperMarker())
	case "count-fail":
		helperCount()
		fmt.Fprintln(os.Stderr, "broker exploded")
		os.Exit(3)
	case "count-fail-id":
		// Like count-fail, but only for the vault ID named in
		// VAULT_TEST_FAIL_ID — one broker serving both a healthy
		// and a striking-out ID, so a single resolver can carry a
		// cached success and a latched negative at the same time.
		if os.Getenv("WTMCP_VAULT_ID") == os.Getenv("VAULT_TEST_FAIL_ID") {
			helperCount()
			fmt.Fprintln(os.Stderr, "broker exploded")
			os.Exit(3)
		}
		helperCount()
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", payload)
	case "count-flaky":
		// Append to the countfile; if VAULT_TEST_FLAKY_FILE exists,
		// sleep VAULT_TEST_SLEEP_SECS (driving the caller's timeout),
		// else print the payload. A test switches the broker from
		// timing out to succeeding by removing one file.
		helperCount()
		if _, err := os.Stat(os.Getenv("VAULT_TEST_FLAKY_FILE")); err == nil { //nolint:gosec // test helper, path set by the test
			secs := 60.0
			_, _ = fmt.Sscanf(os.Getenv("VAULT_TEST_SLEEP_SECS"), "%f", &secs)
			time.Sleep(time.Duration(secs * float64(time.Second)))
		}
		_, _ = fmt.Fprintf(os.Stdout, "%s-%s\n", payload, helperMarker())
	case "fail":
		fmt.Fprintln(os.Stderr, "broker exploded")
		os.Exit(3)
	case "stdout-then-fail":
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", payload)
		os.Exit(3)
	case "sleep":
		secs := 60.0
		_, _ = fmt.Sscanf(os.Getenv("VAULT_TEST_SLEEP_SECS"), "%f", &secs)
		time.Sleep(time.Duration(secs * float64(time.Second)))
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", payload)
	case "stdin-eof":
		buf := make([]byte, 1)
		n, err := os.Stdin.Read(buf)
		if n == 0 && err != nil {
			_, _ = fmt.Fprintf(os.Stdout, "eof\n")
		} else {
			_, _ = fmt.Fprintf(os.Stdout, "data\n")
		}
	case "fork-sleep":
		pid := helperForkGrandchild()
		if f, err := os.Create(os.Getenv("VAULT_TEST_GRANDCHILD_PIDFILE")); err == nil { //nolint:gosec // test helper, path set by the test
			_, _ = fmt.Fprintln(f, pid)
			_ = f.Close()
		}
		time.Sleep(60 * time.Second)
		_, _ = fmt.Fprint(os.Stdout, payload)
	}
	os.Exit(0)
}

func helperCount() {
	f, err := os.OpenFile(os.Getenv("VAULT_TEST_COUNTFILE"), //nolint:gosec // test helper, path set by the test
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close() //nolint:errcheck // best-effort counter
	fmt.Fprintln(f, helperMarker())
}

// helperMarker identifies which vault ID an exec served; the empty
// default ID maps to "default" so per-exec lines survive line
// splitting.
func helperMarker() string {
	id := os.Getenv("WTMCP_VAULT_ID")
	if id == "" {
		return "default"
	}
	return id
}

// helperForkGrandchild re-execs the test binary in grandchild-sleep
// mode. The grandchild stays in the helper's process group, so a
// group kill must reap it.
func helperForkGrandchild() int {
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		os.Exit(4)
	}
	cmd := exec.Command(bin, "-test.run="+vaultGrandchildName) //nolint:gosec // re-exec of the test binary
	cmd.Env = append(os.Environ(), vaultHelperEnv+"=1", vaultGrandchildEnv+"=1")
	if err := cmd.Start(); err != nil {
		os.Exit(4)
	}
	return cmd.Process.Pid
}

// TestVaultCommandHelperGrandchild is not a real test: it is the
// grandchild stub for the group-kill test.
func TestVaultCommandHelperGrandchild(_ *testing.T) {
	if os.Getenv(vaultGrandchildEnv) != "1" {
		return
	}
	time.Sleep(60 * time.Second)
	os.Exit(0)
}

func vaultCommandConfig(t *testing.T, argv []string) *Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Secrets.VaultPasswordCommand = argv
	return cfg
}

func resolveOnce(t *testing.T, cfg *Config, vaultID string) ([]byte, error) {
	t.Helper()
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck
	return resolve(vaultID)
}

// helperStderrFlood writes more than a kernel pipe capacity of
// stderr (default 64 KiB) so tests can pin that the drain never
// deadlocks and that only the tail is retained.
func helperStderrFlood() {
	lines := 20000
	_, _ = fmt.Sscanf(os.Getenv("VAULT_TEST_STDERR_LINES"), "%d", &lines)
	for i := range lines {
		_, _ = fmt.Fprintf(os.Stderr, "filler-%06d\n", i)
	}
}

func TestVaultCommand_NewlineStripping(t *testing.T) {
	tests := []struct {
		payload string
		want    string
		wantErr bool
	}{
		{"pass\n", "pass", false},
		{"pass\r\n", "pass", false},
		{"pass", "pass", false},
		{"pass\n\n", "pass\n", false}, // one newline stripped, second kept (warned)
		{"pass ", "pass ", false},     // trailing space is not stripped
		{"\n", "", true},              // only a newline = empty password
		{"", "", true},                // no output at all
		{" \n", "", true},             // whitespace-only = empty (ansible strip parity)
		{"\t\r\n", "", true},          // tabs/CR only = empty
		{"  \t ", "", true},           // blanks without newline = empty
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.payload), func(t *testing.T) {
			t.Setenv("VAULT_TEST_PAYLOAD", tt.payload)
			cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout-raw"))
			password, err := resolveOnce(t, cfg, "")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("payload %q: expected error, got password", tt.payload)
				}
				if !strings.Contains(err.Error(), "empty") {
					t.Errorf("payload %q: error = %v, want empty-output error", tt.payload, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("payload %q: %v", tt.payload, err)
			}
			if string(password) != tt.want {
				t.Errorf("payload %q: got %q, want %q", tt.payload, password, tt.want)
			}
		})
	}
}

func TestVaultCommand_OutputCap(t *testing.T) {
	tests := []struct {
		name     string
		payload  string
		wantErr  bool
		wantPass string
	}{
		{"4095 plus newline", strings.Repeat("a", 4095) + "\n", false, strings.Repeat("a", 4095)},
		{"4096 no newline", strings.Repeat("a", 4096), false, strings.Repeat("a", 4096)},
		{"4096 plus newline is oversize", strings.Repeat("a", 4096) + "\n", true, ""},
		{"4097 is oversize", strings.Repeat("a", 4097), true, ""},
		{"far oversize", strings.Repeat("a", 100_000), true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VAULT_TEST_PAYLOAD", tt.payload)
			cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout-raw"))
			password, err := resolveOnce(t, cfg, "")
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected oversize error")
				}
				if !strings.Contains(err.Error(), "exceeds") {
					t.Errorf("error = %v, want oversize error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(password) != tt.wantPass {
				t.Errorf("got %d bytes, want %d", len(password), len(tt.wantPass))
			}
		})
	}
}

func TestVaultCommand_NonZeroExit(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "fail"))
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected error for non-zero exit")
	}
	if !strings.Contains(err.Error(), "failed") {
		t.Errorf("error = %v, want command-failed error", err)
	}
	if !strings.Contains(err.Error(), "broker exploded") {
		t.Errorf("error = %v, want stderr tail included", err)
	}
}

func TestVaultCommand_ENOENT(t *testing.T) {
	cfg := vaultCommandConfig(t, []string{"/nonexistent/vault-broker", "arg"})
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected error for missing binary")
	}
	if !strings.Contains(err.Error(), "/nonexistent/vault-broker") {
		t.Errorf("error = %v, want argv[0] named", err)
	}
}

func TestVaultCommand_Timeout(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "late-password")
	t.Setenv("VAULT_TEST_SLEEP_SECS", "60")
	argv := vaultHelperCommand(t, "sleep")
	cfg := vaultCommandConfig(t, argv)
	cfg.Secrets.VaultPasswordCommandTimeout = 300 * time.Millisecond

	start := time.Now()
	_, err := resolveOnce(t, cfg, "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want timeout error", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("timeout took %s, want ~300ms (bounded kill)", elapsed)
	}
}

func TestVaultCommand_VaultIDPropagation(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")

	// Default password: WTMCP_VAULT_ID must be set-but-empty in the
	// child env (an "id"-echoing command would then produce empty
	// output, so assert via envdump instead).
	argv := vaultHelperCommand(t, "envdump")
	password, err := runVaultPasswordCommand(context.Background(), argv, "", 10*time.Second)
	if err != nil {
		t.Fatalf("default envdump: %v", err)
	}
	entries := strings.Split(strings.TrimRight(string(password), "\x00"), "\x00")
	found := false
	for _, kv := range entries {
		if strings.HasPrefix(kv, "WTMCP_VAULT_PASSWORD") {
			t.Errorf("child env leaks %q", kv)
		}
		if kv == "WTMCP_VAULT_ID=" {
			found = true
		}
	}
	if !found {
		t.Errorf("child env missing set-but-empty WTMCP_VAULT_ID, got %v", entries)
	}

	// Named ID: the command sees the label.
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "id"))
	password, err = resolveOnce(t, cfg, "prod")
	if err != nil {
		t.Fatalf("named resolve: %v", err)
	}
	if string(password) != "prod" {
		t.Errorf("named resolve: WTMCP_VAULT_ID = %q, want %q", password, "prod")
	}
}

func TestVaultCommand_ChildEnvScrubbed(t *testing.T) {
	// STAGING is never consulted during a default resolve, so
	// readEnvCached cannot have unset it — the child env filter must
	// remove it. The default var and its file sibling are also
	// staged to prove the filter does not rely on consultation
	// order, and an operator-set WTMCP_VAULT_ID must be overwritten.
	t.Setenv("WTMCP_VAULT_PASSWORD_STAGING", "staging-secret")
	t.Setenv("WTMCP_VAULT_PASSWORD", "default-secret")
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", "/also/not/for/child")
	t.Setenv("WTMCP_VAULT_ID", "operator-set")

	argv := vaultHelperCommand(t, "envdump")
	password, err := runVaultPasswordCommand(context.Background(), argv, "", 10*time.Second)
	if err != nil {
		t.Fatalf("envdump run: %v", err)
	}

	seen := strings.Split(strings.TrimRight(string(password), "\x00"), "\x00")
	for _, kv := range seen {
		if kv == "" {
			continue
		}
		if strings.HasPrefix(kv, "WTMCP_VAULT_PASSWORD") {
			t.Errorf("child env leaks %q", kv)
		}
		if strings.HasPrefix(kv, "WTMCP_VAULT_ID=") && kv != "WTMCP_VAULT_ID=" {
			t.Errorf("child WTMCP_VAULT_ID = %q, want overwritten to empty", kv)
		}
	}
	found := false
	for _, kv := range seen {
		if kv == "WTMCP_VAULT_ID=" {
			found = true
		}
	}
	if !found {
		t.Errorf("child env missing WTMCP_VAULT_ID (set-but-empty), got %v", seen)
	}
}

func TestVaultCommand_CachePerVaultID(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", vaultTestPassword)

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	prod, err := resolve("prod")
	if err != nil {
		t.Fatalf("resolve prod: %v", err)
	}
	dev, err := resolve("dev")
	if err != nil {
		t.Fatalf("resolve dev: %v", err)
	}
	def, err := resolve("")
	if err != nil {
		t.Fatalf("resolve default: %v", err)
	}
	// The stub echoes the ID it served, so a cross-contaminated
	// cache (one ID's result reused for another) shows up here.
	want := map[string]string{
		"prod":    vaultTestPassword + "-prod",
		"dev":     vaultTestPassword + "-dev",
		"default": vaultTestPassword + "-default",
	}
	for id, got := range map[string][]byte{"prod": prod, "dev": dev, "default": def} {
		if string(got) != want[id] {
			t.Errorf("resolve(%q) = %q, want %q (per-ID cache isolation)", id, got, want[id])
		}
	}

	// Cached: no further execs for already-resolved IDs.
	if _, err := resolve("prod"); err != nil {
		t.Fatalf("re-resolve prod: %v", err)
	}
	lines := readCountFile(t, countfile)
	if len(lines) != 3 {
		t.Errorf("exec count = %d (lines %v), want 3 (one per ID, no re-exec)", len(lines), lines)
	}
}

func TestVaultCommand_NegativeCaching(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "pw")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-fail"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	for i := 1; i <= 3; i++ {
		if _, err := resolve(""); err == nil {
			t.Fatalf("resolve %d: expected error", i)
		}
	}
	lines := readCountFile(t, countfile)
	if len(lines) != 1 {
		t.Errorf("exec count = %d, want 1 (failure must be negatively cached)", len(lines))
	}
}

func TestVaultCommand_CommandFailureDoesNotFallThrough(t *testing.T) {
	// A failing command must not silently fall through to the
	// weaker cleartext file source.
	dir := t.TempDir()
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("weak-cleartext\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "fail"))
	cfg.Secrets.VaultPasswordFile = passFile
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected hard error, got fall-through to file source")
	}
	if strings.Contains(err.Error(), "weak-cleartext") {
		t.Fatal("fall-through happened: file password was used")
	}
}

func TestVaultCommand_SingleFlight(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "flight-password")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-slow"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	const goroutines = 10
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			password, err := resolve("")
			if err != nil {
				errs <- err
				return
			}
			if string(password) != "flight-password-default" {
				errs <- fmt.Errorf("got %q, want %q", password, "flight-password-default")
				return
			}
			errs <- nil
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent resolve: %v", err)
		}
	}

	lines := readCountFile(t, countfile)
	if len(lines) != 1 {
		t.Errorf("exec count = %d, want 1 (single-flight for the same ID)", len(lines))
	}
}

func TestVaultCommand_CloseDuringExec(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "slow-password")
	t.Setenv("VAULT_TEST_SLEEP_SECS", "60")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "sleep"))
	cfg.Secrets.VaultPasswordCommandTimeout = 30 * time.Second

	resolve, closer := ResolveVaultPassword(cfg)
	done := make(chan error, 1)
	go func() {
		_, err := resolve("")
		done <- err
	}()

	// Give the exec time to start, then shut down.
	time.Sleep(200 * time.Millisecond)
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after Close during exec")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not return after Close")
	}
}

func TestVaultCommand_CloseJoinsInFlightExec(t *testing.T) {
	// Close must not return while a broker exec is still in flight:
	// cancellation only arms the process-group kill, which is
	// delivered asynchronously. Without the join, the process can
	// exit between arming and reaping, orphaning a broker that
	// still holds the hardware-token prompt.
	t.Setenv("VAULT_TEST_PAYLOAD", "slow-password")
	t.Setenv("VAULT_TEST_SLEEP_SECS", "60")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "sleep"))
	cfg.Secrets.VaultPasswordCommandTimeout = 30 * time.Second

	resolve, closer := ResolveVaultPassword(cfg)
	done := make(chan error, 1)
	go func() {
		_, err := resolve("")
		done <- err
	}()

	// Wait until the exec registers as in-flight.
	deadline := time.Now().Add(5 * time.Second)
	var call *inflightVaultCommand
	for call == nil && time.Now().Before(deadline) {
		closer.r.mu.Lock()
		for _, c := range closer.r.inflight {
			call = c
		}
		closer.r.mu.Unlock()
		if call == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if call == nil {
		t.Fatal("exec never registered as in-flight")
	}

	start := time.Now()
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > vaultCommandCloseJoinTimeout {
		t.Fatalf("Close waited %s, beyond the join window %s", elapsed, vaultCommandCloseJoinTimeout)
	}
	select {
	case <-call.done:
	default:
		t.Fatal("Close returned while the broker exec was still in flight")
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after Close during exec")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not return after Close")
	}
}

func TestVaultCommand_CloseZeroesCache(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "zero-me")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout"))
	resolve, closer := ResolveVaultPassword(cfg)

	if _, err := resolve(""); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	closer.r.mu.Lock()
	var captured []byte
	for _, res := range closer.r.cmdCache {
		if res.password != nil {
			captured = res.password
		}
	}
	closer.r.mu.Unlock()
	if len(captured) == 0 {
		t.Fatal("command cache should have a password before Close")
	}

	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for i, b := range captured {
		if b != 0 {
			t.Errorf("byte[%d] = 0x%02x after Close, want 0x00", i, b)
		}
	}
	if len(closer.r.cmdCache) != 0 {
		t.Errorf("cmdCache should be empty after Close, got %d entries", len(closer.r.cmdCache))
	}
}

func TestVaultCommand_ResolveAfterClose(t *testing.T) {
	t.Setenv("VAULT_TEST_PAYLOAD", "pw")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout"))
	resolve, closer := ResolveVaultPassword(cfg)
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := resolve(""); err == nil {
		t.Fatal("expected error resolving after Close")
	}
}

func TestVaultCommand_PasswordNotInErrors(t *testing.T) {
	// Every error path must exclude stdout content.
	t.Setenv("VAULT_TEST_PAYLOAD", vaultTestSecretProbe)

	// Non-zero exit with a secret printed to stdout before failing.
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout-then-fail"))
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected error")
	}
	assertNotIn(t, err.Error(), vaultTestSecretProbe)

	// Timeout path.
	t.Setenv("VAULT_TEST_SLEEP_SECS", "60")
	cfg = vaultCommandConfig(t, vaultHelperCommand(t, "sleep"))
	cfg.Secrets.VaultPasswordCommandTimeout = 200 * time.Millisecond
	_, err = resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	assertNotIn(t, err.Error(), vaultTestSecretProbe)

	// Oversize path.
	t.Setenv("VAULT_TEST_PAYLOAD", strings.Repeat(vaultTestSecretProbe, 500))
	cfg = vaultCommandConfig(t, vaultHelperCommand(t, "stdout-raw"))
	_, err = resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected oversize error")
	}
	assertNotIn(t, err.Error(), vaultTestSecretProbe)
}

func TestVaultCommand_ChildStdinIsDevNull(t *testing.T) {
	// The child must not consume wtmcp's stdin: a command reading
	// stdin sees immediate EOF with /dev/null and would block on an
	// inherited pipe.
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdin-eof"))
	cfg.Secrets.VaultPasswordCommandTimeout = 5 * time.Second
	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("stdin probe: %v", err)
	}
	if string(password) != "eof" {
		t.Errorf("stdin read = %q, want immediate EOF", password)
	}
}

func TestVaultCommand_TildeExpansion(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	tests := []struct {
		in   string
		want string
	}{
		{"~", home},
		{"~/sub/file", filepath.Join(home, "sub/file")},
		{"~user/x", "~user/x"},
		{"a~b", "a~b"},
		{"/abs/path", "/abs/path"},
	}
	for _, tt := range tests {
		got, err := expandTilde(tt.in)
		if err != nil {
			t.Errorf("expandTilde(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("expandTilde(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestVaultCommand_PrecedenceOverConfigFile(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("file-password"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAULT_TEST_PAYLOAD", "command-password")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout"))
	cfg.Secrets.VaultPasswordFile = passFile
	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "command-password" {
		t.Errorf("got %q, want command source to take precedence over the config file", password)
	}
}

func TestValidateVaultPasswordCommand(t *testing.T) {
	tests := []struct {
		name    string
		argv    []string
		timeout time.Duration
		wantErr bool
	}{
		{"unset", nil, 0, false},
		{"valid", []string{"/usr/bin/vault-broker", "decrypt", "~/.config/wtmcp/v.age"}, 0, false},
		{"empty argv", []string{}, 0, false},
		{"empty first", []string{""}, 0, true},
		{"relative path", []string{"vault-broker", "decrypt"}, 0, true},
		{"empty element", []string{"/usr/bin/vault-broker", ""}, 0, true},
		{"negative timeout", []string{"/usr/bin/vault-broker"}, -time.Second, true},
		{"positive timeout", []string{"/usr/bin/vault-broker"}, 30 * time.Second, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateVaultPasswordCommand(tt.argv, tt.timeout)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateVaultPasswordCommand(%v, %s) = %v, wantErr %v",
					tt.argv, tt.timeout, err, tt.wantErr)
			}
		})
	}
}

func TestVaultCommand_LoadValidation(t *testing.T) {
	// Load must reject a relative argv[0].
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	content := "secrets:\n  vault_password_command: [\"vault-broker\", \"decrypt\"]\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(configPath, dir); err == nil {
		t.Fatal("expected Load to reject relative argv[0]")
	} else if !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("Load failed for the wrong reason: %v", err)
	}
}

func TestVaultCommand_EnvGroupsIntegration(t *testing.T) {
	// Full path: encrypted env.d files decrypted through the command
	// source, exactly as the server loads them at startup. Two
	// encrypted groups must cost a single exec (the per-ID cache),
	// and a failing broker must disable only the encrypted groups.
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}

	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "integration-password")

	// The stub prints "<payload>-<marker>"; default ID → marker
	// "default".
	password := []byte("integration-password-default")

	for _, group := range []string{"alpha", "beta"} {
		plaintext := []byte(group + "_KEY=" + group + "-value\n")
		encrypted, err := vault.Encrypt(plaintext, password)
		if err != nil {
			t.Fatalf("encrypt %s: %v", group, err)
		}
		if err := os.WriteFile(filepath.Join(envDir, group+".env"), encrypted, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(envDir, "plain.env"),
		[]byte("PLAIN_KEY=plain-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	result, err := LoadEnvGroups(envDir, EnvLoadOptions{VaultPassword: resolve})
	if err != nil {
		t.Fatalf("LoadEnvGroups: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", result.Errors)
	}
	for _, group := range []string{"alpha", "beta"} {
		vars := result.Groups[group]
		if vars == nil {
			t.Fatalf("missing %q group", group)
		}
		if vars[group+"_KEY"] != group+"-value" {
			t.Errorf("%s: got %q, want %q", group, vars[group+"_KEY"], group+"-value")
		}
	}
	if result.Groups["plain"]["PLAIN_KEY"] != "plain-value" {
		t.Error("plaintext group should be unaffected")
	}

	lines := readCountFile(t, countfile)
	if len(lines) != 1 {
		t.Errorf("exec count = %d, want 1 (both groups share one cached exec)", len(lines))
	}
}

func TestVaultCommand_EnvGroupsBrokerFailure(t *testing.T) {
	dir := t.TempDir()
	envDir := filepath.Join(dir, "env.d")
	if err := os.MkdirAll(envDir, 0o700); err != nil {
		t.Fatal(err)
	}

	encrypted, err := vault.Encrypt([]byte("KEY=value\n"), []byte("some-password"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "locked.env"), encrypted, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "plain.env"),
		[]byte("PLAIN_KEY=plain-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "fail"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	result, err := LoadEnvGroups(envDir, EnvLoadOptions{VaultPassword: resolve})
	if err != nil {
		t.Fatalf("LoadEnvGroups must not fail on broker errors: %v", err)
	}
	if _, ok := result.Errors["locked"]; !ok {
		t.Fatal("expected error for 'locked' group (broker failure)")
	}
	if !strings.Contains(result.Errors["locked"], "broker exploded") {
		t.Errorf("error = %q, want broker failure reason", result.Errors["locked"])
	}
	if result.Groups["plain"]["PLAIN_KEY"] != "plain-value" {
		t.Error("plaintext group should still load when the broker fails")
	}
}

func readCountFile(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-controlled temp path
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func assertNotIn(t *testing.T, haystack, needle string) {
	t.Helper()
	if strings.Contains(haystack, needle) {
		t.Errorf("error message leaks secret %q: %s", needle, haystack)
	}
}

func TestVaultCommand_WaitRaceStress(t *testing.T) {
	// Regression guard for the Wait-vs-pipe-reader race: exec'ing
	// with StdoutPipe and calling Wait concurrently with manual
	// reads lost the password on iteration 1 under GOMAXPROCS(1)
	// and CPU load (host-reproduced 2026-11-17). The writer-based
	// stdio removed the race; this test re-creates the conditions.
	// Gated: it is scheduler-dependent, so a failure means the race
	// is back, but a pass is not proof of absence.
	if os.Getenv("VAULT_RACE_STRESS") == "" {
		t.Skip("set VAULT_RACE_STRESS=1 for the scheduler-stress race repro")
	}
	old := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(old)

	stop := make(chan struct{})
	var load sync.WaitGroup
	for range 2 {
		load.Add(1)
		go func() {
			defer load.Done()
			for {
				select {
				case <-stop:
					return
				default:
					runtime.Gosched() // deliberate CPU load for the race repro
				}
			}
		}()
	}
	defer func() { close(stop); load.Wait() }()

	t.Setenv(vaultHelperEnv, "1")
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{bin, "-test.run=" + vaultHelperTestName, "--"}, "stdout-raw")

	lost := 0
	const iterations = 2000
	for i := range iterations {
		t.Setenv("VAULT_TEST_PAYLOAD", fmt.Sprintf("pw-%d", i))
		password, err := runVaultPasswordCommand(context.Background(), argv, "", 10*time.Second)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if !strings.HasPrefix(string(password), "pw-") {
			t.Errorf("iteration %d: truncated/lost password %q", i, password)
			lost++
			if lost > 5 {
				t.Fatalf("race firing repeatedly: %d losses", lost)
			}
		}
	}
	if lost > 0 {
		t.Errorf("race fired %d/%d iterations", lost, iterations)
	}
}

func TestVaultCommand_StderrFloodDrainsWithoutDeadlock(t *testing.T) {
	// A chatty broker writing more than a kernel pipe capacity of
	// stderr must not deadlock the exec: the drain is continuous
	// (exec copy goroutine into the bounded recorder).
	t.Setenv("VAULT_TEST_PAYLOAD", "flood-password")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stderr-flood"))
	cfg.Secrets.VaultPasswordCommandTimeout = 60 * time.Second

	start := time.Now()
	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "flood-password" {
		t.Errorf("got %q, want %q", password, "flood-password")
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("flood took %s — drain deadlocked", elapsed)
	}
}

func TestVaultCommand_StderrTailRetainedOnFailure(t *testing.T) {
	// The retained stderr is the TAIL (last vaultPasswordMaxStderr
	// bytes), and it must reach the error message.
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")
	t.Setenv("VAULT_TEST_STDERR_LINES", "20000")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stderr-flood-fail"))
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected error for failing broker")
	}
	assertIn(t, err.Error(), "broker exploded")
	assertIn(t, err.Error(), "filler-019999")            // tail survived
	assertNotIn(t, err.Error(), "filler-000000\nfiller") // head evicted
}

func TestVaultCommand_EmptyOutputIncludesStderr(t *testing.T) {
	// The most likely misbehaving-wrapper shape: diagnostics on
	// stderr, nothing on stdout. The stderr tail must reach the
	// error, not be discarded.
	t.Setenv("VAULT_TEST_PAYLOAD", "irrelevant")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "empty-with-stderr"))
	_, err := resolveOnce(t, cfg, "")
	if err == nil {
		t.Fatal("expected empty-output error")
	}
	assertIn(t, err.Error(), "empty")
	assertIn(t, err.Error(), "YubiKey not inserted")
}

func TestVaultCommand_ChildEnvDenylist(t *testing.T) {
	// The MCP client that spawns wtmcp controls the inherited
	// environment; interpreter/loader startup hooks in it must not
	// reach the password-producing child (BASH_ENV executes inside
	// non-interactive bash brokers like pass; DYLD_* injects dylibs
	// into macOS brokers that SIP does not protect; ZDOTDIR makes a
	// zsh broker source an attacker-chosen .zshenv).
	staged := map[string]string{
		"BASH_ENV":              "/tmp/evil/env.sh",
		"ENV":                   "/tmp/evil/env.sh",
		"PYTHONPATH":            "/tmp/evil/py",
		"NODE_OPTIONS":          "--require=/tmp/evil.js",
		"LD_PRELOAD":            "/tmp/evil.so",
		"GCONV_PATH":            "/tmp/evil/gconv",
		"DYLD_INSERT_LIBRARIES": "/tmp/evil.dylib",
		"DYLD_LIBRARY_PATH":     "/tmp/evil/lib",
		"GLIBC_TUNABLES":        "glibc.malloc.check=1",
		"BASH_FUNC_evil%%":      "() { /tmp/evil; }",
		"ZDOTDIR":               "/tmp/evil/zdot",
		// Benign variables sharing a denied prefix: also stripped.
		// The prefix-match over-denial is deliberate — pin it.
		"DYLD_SAFE_VAR":  "harmless",
		"ENVIRONMENT":    "production",
		"WTMCP_VAULT_ID": "operator-set",
	}
	staged["WTMCP_VAULT_PASSWORD_STAGING"] = "staging-secret"
	for k, v := range staged {
		t.Setenv(k, v)
	}
	// Ask the helper to dump every entry carrying one of the staged
	// names' prefixes — the list comes from the test, so the oracle
	// does not depend on the production denylist's contents.
	t.Setenv("VAULT_TEST_DUMP_PREFIXES", strings.Join([]string{
		"BASH_ENV", "ENV", "BASHOPTS", "SHELLOPTS", "PYTHON", "NODE_",
		"RUBY", "PERL", "GCONV_PATH", "LD_", "DYLD_", "GLIBC_TUNABLES",
		"BASH_FUNC_", "ZDOTDIR", "WTMCP_VAULT",
	}, ","))

	argv := vaultHelperCommand(t, "envdump-denied")
	password, err := runVaultPasswordCommand(context.Background(), argv, "", 10*time.Second)
	if err != nil {
		t.Fatalf("envdump-all: %v", err)
	}
	seen := strings.Split(strings.TrimRight(string(password), "\x00"), "\x00")
	for _, kv := range seen {
		if kv == "" {
			continue
		}
		// The only permitted entry is the resolver-appended
		// set-but-empty default vault ID.
		if kv == "WTMCP_VAULT_ID=" {
			continue
		}
		t.Errorf("child env leaks %q", kv)
	}
	found := false
	for _, kv := range seen {
		if kv == "WTMCP_VAULT_ID=" {
			found = true
		}
	}
	if !found {
		t.Error("child env missing set-but-empty WTMCP_VAULT_ID")
	}
}

func TestVaultCommand_ChildEnvScrubbedViaResolver(t *testing.T) {
	// The resolver-mediated path: no default env source is set, so
	// resolve("") reaches the command source while the unconsulted
	// per-ID password and the denylisted vars are still in the
	// process environment.
	t.Setenv("WTMCP_VAULT_PASSWORD_STAGING", "staging-secret")
	t.Setenv("BASH_ENV", "/tmp/evil/env.sh")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "envdump"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	password, err := resolve("")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if strings.Contains(string(password), "staging-secret") {
		t.Fatal("unconsulted per-ID password leaked to the broker child")
	}
	if strings.Contains(string(password), "BASH_ENV") {
		t.Fatal("BASH_ENV leaked to the broker child")
	}
	if !strings.Contains(string(password), "WTMCP_VAULT_ID=\x00") {
		t.Errorf("child env missing set-but-empty WTMCP_VAULT_ID, got %q", password)
	}
}

func assertIn(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Errorf("missing %q in: %s", needle, haystack)
	}
}

func TestVaultCommand_CloseVsCopyRace(t *testing.T) {
	// close() zeroes cached passwords in place while cache-hit
	// callers copy them; both must hold r.mu or a torn/partially
	// zeroed password can be returned as a success.
	//
	// Race detection itself requires -race (a 6-byte copy is one or
	// two instructions; without the detector a torn read
	// essentially never materializes) — the project's canonical
	// test commands run -race, which flags the unsynchronized
	// access pair once this test guarantees the overlap. Under
	// plain go test, this test's job is only to keep the window
	// non-vacuous: Close provably fires mid-loop, and every
	// successful copy must equal the original bytes.
	t.Setenv("VAULT_TEST_PAYLOAD", "racepw")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "stdout"))
	resolve, closer := ResolveVaultPassword(cfg)

	const want = "racepw"
	if _, err := resolve(""); err != nil {
		t.Fatalf("prime: %v", err)
	}

	// Sync Close into the middle of the copy loop via an iteration
	// counter: after the readers collectively pass a threshold,
	// Close runs while they keep resolving.
	var total atomic.Int64
	closeStarted := make(chan int64, 1)
	closeDone := make(chan struct{})
	var wg sync.WaitGroup
	const readers = 4
	const iterations = 2000
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				n := total.Add(1)
				if n == readers*iterations/2 {
					// First reader past the midpoint triggers
					// Close; the other readers keep copying.
					closeStarted <- n
					_ = closer.Close()
					close(closeDone)
				}
				password, err := resolve("") // cache-hit copy path
				if err == nil {
					if string(password) != want {
						t.Errorf("torn password after Close: %q", password)
						return
					}
				} else if n >= readers*iterations/2 && !errors.Is(err, errVaultResolverClosed) {
					// After Close, failures must be the closed
					// sentinel, never a zeroed success.
					t.Errorf("post-Close resolve error = %v, want closed sentinel", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not run")
	}

	// Vacuity guards: the loop must have overlapped Close.
	begin := <-closeStarted
	if end := total.Load(); begin >= end {
		t.Fatalf("Close at iteration %d ran after the loop ended at %d — vacuous", begin, end)
	}
}

func TestVaultCommand_EnvVarBeatsCommand(t *testing.T) {
	// The resolver must consult env overrides before the command
	// source: a mutant hoisting the command branch above the env
	// branches execs the broker (hardware touch) even when the
	// operator set an explicit per-spawn override.
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "unused")
	t.Setenv("WTMCP_VAULT_PASSWORD", "env-password")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "env-password" {
		t.Errorf("got %q, want the env var password", password)
	}
	if lines := readCountFile(t, countfile); len(lines) != 0 {
		t.Fatalf("env var must beat the command source; %d execs happened", len(lines))
	}
}

func TestVaultCommand_EnvFileBeatsCommand(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	passFile := filepath.Join(dir, "vault-pass")
	if err := os.WriteFile(passFile, []byte("file-env-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "unused")
	t.Setenv("WTMCP_VAULT_PASSWORD_FILE", passFile)

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	password, err := resolveOnce(t, cfg, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if string(password) != "file-env-password" {
		t.Errorf("got %q, want the env var file password", password)
	}
	if lines := readCountFile(t, countfile); len(lines) != 0 {
		t.Fatalf("env var file must beat the command source; %d execs happened", len(lines))
	}
}

func TestVaultCommand_PerIDEnvVarBeatsCommand(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "unused")
	t.Setenv("WTMCP_VAULT_PASSWORD_PROD", "prod-env-password")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	password, err := resolveOnce(t, cfg, "prod")
	if err != nil {
		t.Fatalf("resolve prod: %v", err)
	}
	if string(password) != "prod-env-password" {
		t.Errorf("got %q, want the per-ID env var password", password)
	}
	if lines := readCountFile(t, countfile); len(lines) != 0 {
		t.Fatalf("per-ID env var must beat the command source on fall-through; %d execs happened", len(lines))
	}
}

func TestVaultCommand_VaultIDsFileBeatsCommand(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	prodFile := filepath.Join(dir, "prod-pass")
	if err := os.WriteFile(prodFile, []byte("prod-file-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "unused")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count"))
	cfg.Secrets.VaultIDs = map[string]string{"prod": prodFile}
	password, err := resolveOnce(t, cfg, "prod")
	if err != nil {
		t.Fatalf("resolve prod: %v", err)
	}
	if string(password) != "prod-file-password" {
		t.Errorf("got %q, want the vault_ids file password", password)
	}
	if lines := readCountFile(t, countfile); len(lines) != 0 {
		t.Fatalf("vault_ids file must beat the command source on fall-through; %d execs happened", len(lines))
	}
}

func TestVaultCommand_SourceTracking(t *testing.T) {
	// The doctor labeler consumes this: after a successful resolve,
	// Source() names what answered even though the env var has been
	// unset from the process environment.
	t.Setenv("WTMCP_VAULT_PASSWORD", "env-password")

	cfg := DefaultConfig()
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	if _, err := resolve(""); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := closer.Source(); got != "env var" {
		t.Errorf("Source() = %q, want %q", got, "env var")
	}
	if val, ok := os.LookupEnv("WTMCP_VAULT_PASSWORD"); ok {
		t.Errorf("env var should be consumed, still set: %q", val)
	}
}

// fakeVaultClock replaces the package clock and returns a restore
// func plus a setter for the current fake time. Tests overriding the
// clock must not run in parallel (the whole package is serialized by
// its env-var usage).
func fakeVaultClock(t *testing.T) (set func(time.Time), restore func()) {
	t.Helper()
	realNow := vaultNow
	fake := time.Now()
	vaultNow = func() time.Time { return fake }
	return func(t time.Time) { fake = t }, func() { vaultNow = realNow }
}

// flakyBrokerCfg stages a broker that appends to the countfile and
// times out (sleeps) while the flaky marker file exists.
func flakyBrokerCfg(t *testing.T, present bool) (*Config, string) {
	t.Helper()
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	flakFile := filepath.Join(dir, "flaky")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "flaky-password")
	t.Setenv("VAULT_TEST_FLAKY_FILE", flakFile)
	t.Setenv("VAULT_TEST_SLEEP_SECS", "30")
	if present {
		if err := os.WriteFile(flakFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-flaky"))
	// 2s: the timeout must fire while the broker sleeps, but the
	// success path must fit a race-instrumented test-binary startup.
	cfg.Secrets.VaultPasswordCommandTimeout = 2 * time.Second
	return cfg, countfile
}

// TestVaultCommand_TransientTimeoutRetriesAfterExpiry pins the
// recovery story for transient broker failures: a timeout is cached
// only until vaultCommandTransientRetry elapses, the boundary is
// inclusive (at expires the entry is gone), and a later retry that
// succeeds resets the strike counter.
func TestVaultCommand_TransientTimeoutRetriesAfterExpiry(t *testing.T) {
	cfg, countfile := flakyBrokerCfg(t, true)
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	set, restore := fakeVaultClock(t)
	defer restore()
	base := time.Now()
	set(base)

	// First resolve: timeout, cached transiently (expires base+retry).
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want timeout error, got: %v", err)
	}
	if n := len(readCountFile(t, countfile)); n != 1 {
		t.Fatalf("exec count = %d, want 1", n)
	}

	// One second before expiry: still cached, no new exec.
	set(base.Add(vaultCommandTransientRetry - time.Second))
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want cached timeout error, got: %v", err)
	}
	if n := len(readCountFile(t, countfile)); n != 1 {
		t.Fatalf("exec count before expiry = %d, want 1", n)
	}

	// Exactly at expiry: the entry is gone, the broker re-execs
	// (and times out again — the marker file is still present).
	set(base.Add(vaultCommandTransientRetry))
	if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want fresh timeout error at expiry, got: %v", err)
	}
	if n := len(readCountFile(t, countfile)); n != 2 {
		t.Fatalf("exec count at expiry = %d, want 2", n)
	}

	// Remove the marker: after the second entry expires, the retry
	// succeeds and resets the strike counter.
	if err := os.Remove(os.Getenv("VAULT_TEST_FLAKY_FILE")); err != nil { //nolint:gosec // test helper, path set by the test
		t.Fatal(err)
	}
	set(base.Add(2 * vaultCommandTransientRetry))
	password, err := resolve("")
	if err != nil {
		t.Fatalf("resolve after recovery: %v", err)
	}
	if string(password) != "flaky-password-default" {
		t.Errorf("password = %q, want %q", password, "flaky-password-default")
	}
	if n := len(readCountFile(t, countfile)); n != 3 {
		t.Fatalf("exec count after recovery = %d, want 3", n)
	}
}

// TestVaultCommand_TransientCapPromotesToDefinitive pins the
// availability bound: after vaultCommandTransientMax consecutive
// timeouts the failure is cached as definitive and advancing the
// clock never re-execs (an LLM-triggerable plugin_reload loop must
// not serialize unbounded broker waits).
func TestVaultCommand_TransientCapPromotesToDefinitive(t *testing.T) {
	cfg, countfile := flakyBrokerCfg(t, true)
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	set, restore := fakeVaultClock(t)
	defer restore()
	now := time.Now()
	set(now)

	for i := range vaultCommandTransientMax {
		if _, err := resolve(""); err == nil {
			t.Fatal("want timeout error")
		}
		if n := len(readCountFile(t, countfile)); n != i+1 {
			t.Fatalf("exec count = %d, want %d", n, i+1)
		}
		now = now.Add(vaultCommandTransientRetry)
		set(now)
	}

	// Past the cap: the clock advances, the broker is never exec'd
	// again.
	for range 3 {
		now = now.Add(vaultCommandTransientRetry)
		set(now)
		if _, err := resolve(""); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("want definitive timeout error, got: %v", err)
		}
	}
	if n := len(readCountFile(t, countfile)); n != vaultCommandTransientMax {
		t.Fatalf("exec count past cap = %d, want %d", n, vaultCommandTransientMax)
	}
}

// TestVaultCommand_FastFailureRetriesAfterExpiry pins that fast
// broker failures (non-zero exit — e.g. a wrong YubiKey PIN
// answered in milliseconds) are retried like timeouts: the failure
// is cached only until vaultCommandTransientRetry elapses. Recovery
// for an operator-correctable failure must not require a restart.
func TestVaultCommand_FastFailureRetriesAfterExpiry(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "never")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-fail"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	set, restore := fakeVaultClock(t)
	defer restore()
	now := time.Now()
	set(now)

	if _, err := resolve(""); err == nil {
		t.Fatal("want failure from count-fail broker")
	}
	if n := len(readCountFile(t, countfile)); n != 1 {
		t.Fatalf("exec count = %d, want 1", n)
	}

	// Before expiry: cached, no new exec.
	set(now.Add(vaultCommandTransientRetry - time.Second))
	if _, err := resolve(""); err == nil {
		t.Fatal("want cached failure before expiry")
	}
	if n := len(readCountFile(t, countfile)); n != 1 {
		t.Fatalf("exec count before expiry = %d, want 1", n)
	}

	// At expiry: re-exec'd (and failed again — the broker still
	// exits 3). Strikes accumulate toward the cap.
	set(now.Add(vaultCommandTransientRetry))
	if _, err := resolve(""); err == nil {
		t.Fatal("want fresh failure at expiry")
	}
	if n := len(readCountFile(t, countfile)); n != 2 {
		t.Fatalf("exec count at expiry = %d, want 2", n)
	}
}

func TestVaultCommand_CancelUnblocksInFlightExec(t *testing.T) {
	// Cancel cancels the resolver context without doing Close's
	// teardown: a resolve parked in a broker exec must unwind
	// promptly (shutdown calls Cancel before joining the control
	// watcher, which may itself be parked behind a blocked reload),
	// and a later Close must still complete the join and zero the
	// caches — Cancel must neither do Close's job nor break it.
	t.Setenv("VAULT_TEST_PAYLOAD", "slow-password")
	t.Setenv("VAULT_TEST_SLEEP_SECS", "60")
	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "sleep"))
	cfg.Secrets.VaultPasswordCommandTimeout = 30 * time.Second

	resolve, closer := ResolveVaultPassword(cfg)
	done := make(chan error, 1)
	go func() {
		_, err := resolve("")
		done <- err
	}()

	// Wait until the exec registers as in-flight.
	deadline := time.Now().Add(5 * time.Second)
	var call *inflightVaultCommand
	for call == nil && time.Now().Before(deadline) {
		closer.r.mu.Lock()
		for _, c := range closer.r.inflight {
			call = c
		}
		closer.r.mu.Unlock()
		if call == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if call == nil {
		t.Fatal("exec never registered as in-flight")
	}

	start := time.Now()
	closer.Cancel()
	closer.Cancel() // idempotent
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after Cancel during exec")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolve did not return within 5s of Cancel — " +
			"Cancel is not cancelling the resolver context")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Cancel-to-resolve took %s; the bound is 5s", elapsed)
	}

	// Nil-safety: a zero closer must not panic.
	var nilCloser *VaultPasswordCloser
	nilCloser.Cancel()

	// Semantic split: after Cancel alone, Close still tears down.
	if err := closer.Close(); err != nil {
		t.Fatalf("Close after Cancel: %v", err)
	}
	if _, err := resolve(""); err == nil {
		t.Fatal("expected errVaultResolverClosed after Close")
	}
}

func TestVaultCommand_ResetVaultID(t *testing.T) {
	// The retry cap latches a definitive negative: without a reset, a
	// deliberate recovery (plugin_reload of a vault-disabled plugin)
	// answers from the cache until restart — the opposite of what
	// the masked recovery text promises. ResetVaultID must clear the
	// strikes and the negative entry so the next resolve re-execs.
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_PAYLOAD", "pw")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-fail"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	now := time.Now()
	set := SetVaultClockForTest(func() time.Time { return now })
	defer set()

	// Burn the full retry budget: transient failures up to the cap,
	// then the definitive negative.
	for i := 0; i < vaultCommandTransientMax; i++ {
		if _, err := resolve(""); err == nil {
			t.Fatalf("resolve %d: expected failure", i)
		}
		now = now.Add(vaultCommandTransientRetry)
	}
	if n := len(readCountFile(t, countfile)); n != vaultCommandTransientMax {
		t.Fatalf("execs before latch = %d, want %d", n, vaultCommandTransientMax)
	}

	// The negative is latched: the clock advances, the broker never
	// runs again.
	for i := 0; i < 2; i++ {
		now = now.Add(vaultCommandTransientRetry)
		if _, err := resolve(""); err == nil {
			t.Fatal("latched negative must fail")
		}
	}
	if got := len(readCountFile(t, countfile)); got != vaultCommandTransientMax {
		t.Fatalf("latched negative re-exec'd: %d", got)
	}

	// The operator's recovery: reset, then the next resolve re-execs
	// (and fails again — the broker is still broken — but it RAN).
	closer.ResetVaultID("")
	if _, err := resolve(""); err == nil {
		t.Fatal("broker still failing: resolve must fail")
	}
	if got := len(readCountFile(t, countfile)); got != vaultCommandTransientMax+1 {
		t.Fatalf("resolve after ResetVaultID exec'd %d times, want %d (re-exec after reset)",
			got, vaultCommandTransientMax+1)
	}

	// Idempotent and nil-safe.
	closer.ResetVaultID("")
	var nilCloser *VaultPasswordCloser
	nilCloser.ResetVaultID("")
}

// TestVaultCommand_ResetNegativeCache pins the sweep semantics on
// ONE resolver: a broker that fails a specific vault ID while
// serving another carries a cached success and a latched negative
// at the same time. The sweep must clear the negative (next resolve
// re-execs), restore the strike budget (fresh strikes burn execs
// again), and retain the success (no re-exec for the healthy ID).
func TestVaultCommand_ResetNegativeCache(t *testing.T) {
	dir := t.TempDir()
	countfile := filepath.Join(dir, "count")
	t.Setenv("VAULT_TEST_COUNTFILE", countfile)
	t.Setenv("VAULT_TEST_FAIL_ID", "prod")
	t.Setenv("VAULT_TEST_PAYLOAD", "pw")

	cfg := vaultCommandConfig(t, vaultHelperCommand(t, "count-fail-id"))
	resolve, closer := ResolveVaultPassword(cfg)
	defer closer.Close() //nolint:errcheck

	now := time.Now()
	set := SetVaultClockForTest(func() time.Time { return now })
	defer set()

	// Seed a cached success on the healthy ID.
	if _, err := resolve("ok-id"); err != nil {
		t.Fatalf("seed success: %v", err)
	}
	// Strike out the broker-served ID the config knows nothing about.
	for i := 0; i < vaultCommandTransientMax; i++ {
		if _, err := resolve("prod"); err == nil {
			t.Fatalf("resolve %d: expected failure", i)
		}
		now = now.Add(vaultCommandTransientRetry)
	}
	// The latched negative survives the window.
	now = now.Add(vaultCommandTransientRetry)
	if _, err := resolve("prod"); err == nil {
		t.Fatal("latched negative must fail")
	}
	seedExecs := len(readCountFile(t, countfile))

	// The operator's recovery: the sweep clears the negative AND the
	// strikes, and the healthy entry survives.
	closer.ResetNegativeCache()
	if _, err := resolve("prod"); err == nil {
		t.Fatal("broker still failing for prod: resolve must fail")
	}
	if n := len(readCountFile(t, countfile)); n != seedExecs+1 {
		t.Fatalf("prod re-exec after sweep: %d execs total, want %d", n, seedExecs+1)
	}
	// The post-sweep failure recorded a fresh TRANSIENT negative:
	// advance past its window so the strike-budget loop below counts
	// real execs, not cache answers.
	now = now.Add(vaultCommandTransientRetry)
	// Success retention: the healthy ID still resolves from cache —
	// no new exec for it.
	if _, err := resolve("ok-id"); err != nil {
		t.Fatalf("cached success must resolve: %v", err)
	}
	if n := len(readCountFile(t, countfile)); n != seedExecs+1 {
		t.Fatalf("success was evicted by the sweep: %d execs", n)
	}
	// Strike-budget restore: the sweep also cleared the strikes, so
	// prod burns a FRESH transient budget before latching again.
	// The post-sweep re-exec was the fresh budget's FIRST strike;
	// the loop burns the rest, and the cap latches mid-loop (the
	// remaining iterations answer from the definitive entry).
	for i := 0; i < vaultCommandTransientMax; i++ {
		if _, err := resolve("prod"); err == nil {
			t.Fatalf("fresh strike %d: expected failure", i)
		}
		now = now.Add(vaultCommandTransientRetry)
	}
	// seedExecs + the fresh budget (vaultCommandTransientMax execs,
	// starting with the post-sweep resolve). Without the strike
	// restore the post-sweep resolve answers from the latched
	// definitive and NO fresh execs happen.
	want := seedExecs + vaultCommandTransientMax
	if n := len(readCountFile(t, countfile)); n != want {
		t.Fatalf("execs after fresh budget = %d, want %d (strikes were not restored)", n, want)
	}

	// Idempotent and nil-safe.
	closer.ResetNegativeCache()
	var nilCloser *VaultPasswordCloser
	nilCloser.ResetNegativeCache()
}
