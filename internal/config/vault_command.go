package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// vaultPasswordMaxOutput bounds the raw bytes captured from the
// command's stdout (including the trailing newline). A vault
// password is short; a runaway broker must not stream unbounded
// data into memory.
const vaultPasswordMaxOutput = 4096

// vaultPasswordMaxStderr bounds the stderr retained for error
// messages and mirrored to wtmcp's stderr.
const vaultPasswordMaxStderr = 4096

// vaultCommandWaitDelay bounds how long Wait tolerates open pipes
// after the process exits or the context is done. Grandchildren
// that inherited the pipes and survived the group kill are
// abandoned (Wait returns exec.ErrWaitDelay) rather than allowed
// to hang resolution.
const vaultCommandWaitDelay = 5 * time.Second

// brokerEnvDenylist are environment variables that let the
// spawner of wtmcp (an MCP client, a distinct trust principal)
// execute code inside the broker process: interpreter startup
// hooks and loader overrides. pass (bash), Python and Node
// wrappers are all README-blessed brokers, so BASH_ENV or
// PYTHONPATH in the inherited environment would capture the
// password from inside the password-producing process.
//
// The filter is best-effort defense in depth, not a boundary: the
// spawner also controls WTMCP_WORKDIR/HOME and therefore which
// config.yaml (and thus which broker command) wtmcp loads, and
// multi-binary brokers (e.g. pass invoking gpg) resolve their
// children through the inherited PATH, which is kept because real
// brokers need it. Treat config.yaml as code and the spawn
// environment as trusted input.
var brokerEnvDenylist = []string{
	"BASH_ENV", "ENV", "BASHOPTS", "SHELLOPTS",
	"PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "PYTHONINSPECT",
	"NODE_OPTIONS", "NODE_PATH", "NODE_PRELOAD",
	"RUBYOPT", "RUBYLIB",
	"PERL5OPT", "PERLLIB",
	"GCONV_PATH",
	"LD_",
	// macOS dylib injection: SIP strips DYLD_* only for system
	// binaries; Homebrew python/node/pass brokers are exposed.
	// GLIBC_TUNABLES, exported bash functions (BASH_FUNC_*), and
	// zsh's ZDOTDIR (.zshenv sourcing) are the same class of
	// startup hooks. Prefix matching over-denies benign variables
	// (e.g. DYLD_SAFE_VAR) — deliberate, tested.
	"DYLD_", "GLIBC_TUNABLES", "BASH_FUNC_", "ZDOTDIR",
}

// expandTilde expands a leading "~" or "~/" to the user's home
// directory. "~user" prefixes are left untouched. Unlike
// config.ResolveEnvVars, no environment variable expansion is
// performed on command argv: argv is visible in ps output and error
// messages, and load-time expansion could copy a still-set
// WTMCP_VAULT_PASSWORD into it.
func expandTilde(s string) (string, error) {
	if s != "~" && !strings.HasPrefix(s, "~/") {
		return s, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expanding tilde in %q: %w", s, err)
	}
	if s == "~" {
		return home, nil
	}
	return filepath.Join(home, s[2:]), nil
}

// vaultCommandEnv builds the child environment: the current process
// environment minus every WTMCP_VAULT_PASSWORD* key (readEnvCached
// only unsets the keys it consults, so per-ID passwords that were
// never resolved would otherwise leak to the broker), minus the
// code-injection vectors in brokerEnvDenylist, minus any
// operator-set WTMCP_VAULT_ID (with or without a value), plus
// WTMCP_VAULT_ID for the vault ID being resolved (set but empty
// for the default password).
func vaultCommandEnv(vaultID string) []string {
	env := make([]string, 0, len(os.Environ())+1)
outer:
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "WTMCP_VAULT_PASSWORD") {
			continue
		}
		// Covers both "WTMCP_VAULT_ID=..." and a hostile
		// value-less "WTMCP_VAULT_ID" entry: glibc getenv
		// resolves the first match, so either form left in
		// place would shadow the appended value.
		if kv == "WTMCP_VAULT_ID" || strings.HasPrefix(kv, "WTMCP_VAULT_ID=") {
			continue
		}
		for _, denied := range brokerEnvDenylist {
			if strings.HasPrefix(kv, denied) {
				continue outer
			}
		}
		env = append(env, kv)
	}
	return append(env, "WTMCP_VAULT_ID="+vaultID)
}

// boundedRecorder retains the last max bytes written to it while
// never blocking or erroring: exec's copy goroutine must keep
// draining or a chatty broker deadlocks on a full pipe.
type boundedRecorder struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *boundedRecorder) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = b.buf[len(b.buf)-b.max:]
	}
	b.mu.Unlock()
	return len(p), nil
}

func (b *boundedRecorder) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]byte, len(b.buf))
	copy(cp, b.buf)
	return cp
}

// zero wipes the captured buffer and releases it. bytes() returns
// a copy, so callers' data is unaffected; without this the
// recorder retained the raw broker output for the process lifetime
// while every other password copy is zeroed at close.
func (b *boundedRecorder) zero() {
	b.mu.Lock()
	for i := range b.buf {
		b.buf[i] = 0
	}
	b.buf = nil
	b.mu.Unlock()
}

// cappedRecorder captures up to max bytes of stdout verbatim and
// flags oversize on the (max+1)-th byte. Beyond the cap it
// discards but keeps accepting, so the pipe always drains.
type cappedRecorder struct {
	mu       sync.Mutex
	buf      []byte
	max      int
	oversize bool
}

func (w *cappedRecorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.oversize {
		room := w.max + 1 - len(w.buf)
		if room > len(p) {
			room = len(p)
		}
		w.buf = append(w.buf, p[:room]...)
		if len(w.buf) > w.max {
			w.oversize = true
		}
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *cappedRecorder) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	cp := make([]byte, len(w.buf))
	copy(cp, w.buf)
	return cp
}

// zero wipes the captured buffer and releases it. bytes() returns a
// copy, so callers' data is unaffected; without this the recorder
// retained the raw broker output for the process lifetime while
// every other password copy is zeroed at close.
func (w *cappedRecorder) zero() {
	w.mu.Lock()
	for i := range w.buf {
		w.buf[i] = 0
	}
	w.buf = nil
	w.mu.Unlock()
}

func (w *cappedRecorder) isOversize() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.oversize
}

// runVaultPasswordCommand execs the vault password command and
// returns the password from its stdout. Contract:
//
//   - argv is exec'd directly (no shell); argv[0] must be absolute
//     (validated at config load).
//   - The child's stdin is /dev/null and its stdio is never
//     inherited: wtmcp's stdin/stdout carry JSON-RPC under the
//     stdio transport.
//   - stdout is captured through exec-managed writers, never
//     user-held pipes: os/exec documents calling Wait concurrently
//     with StdoutPipe reads as incorrect (Wait closes the pipes
//     immediately after reaping the child), which races the
//     password out of the pipe buffer. With writers, exec's copy
//     goroutines synchronize Wait with the reads, WaitDelay bounds
//     pipe-holding grandchildren, and exec.ErrWaitDelay signals a
//     truncated stream instead of silently accepting it.
//   - stdout is the password; one trailing newline is stripped.
//     Raw output above vaultPasswordMaxOutput bytes is rejected.
//   - stderr is drained into a bounded buffer, included in every
//     error message, and mirrored to wtmcp's stderr on success.
//   - The whole process group is killed on timeout.
//   - Error messages never include stdout.
func runVaultPasswordCommand(parent context.Context, argv []string, vaultID string, timeout time.Duration) ([]byte, error) {
	if vaultID != "" && !vaultIDConfigPattern.MatchString(vaultID) {
		return nil, fmt.Errorf("vault password command: invalid vault ID %q", vaultID)
	}

	args := make([]string, len(argv))
	for i, a := range argv {
		expanded, err := expandTilde(a)
		if err != nil {
			// Carry the source prefix like every other error from
			// this source: the server's vault-failure masking keys on
			// it, and the reason contains a config-sourced path.
			return nil, fmt.Errorf("vault password command: %w", err)
		}
		args[i] = expanded
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // argv from validated config
	cmd.Env = vaultCommandEnv(vaultID)
	cmd.WaitDelay = vaultCommandWaitDelay
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }

	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("vault password command %s: %w", args[0], err)
	}
	defer devnull.Close() //nolint:errcheck // best-effort cleanup
	cmd.Stdin = devnull

	var stdoutRec cappedRecorder
	stdoutRec.max = vaultPasswordMaxOutput
	var stderrRec boundedRecorder
	stderrRec.max = vaultPasswordMaxStderr
	cmd.Stdout = &stdoutRec
	cmd.Stderr = &stderrRec

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("vault password command %s: %w", args[0], err)
	}

	// Wait reaps the child and waits for exec's copy goroutines
	// (bounded by WaitDelay), so the recorders are complete when
	// it returns — no reader races, no unjoined drains.
	waitErr := cmd.Wait()
	// All downstream uses go through bytes(), which copies: wipe the
	// captured buffers on the way out so the raw broker output does
	// not outlive the call.
	defer stdoutRec.zero()
	defer stderrRec.zero()

	argvStr := strings.Join(args, " ")
	stderrTail := stderrRec.bytes()

	if stdoutRec.isOversize() {
		return nil, fmt.Errorf("vault password command output exceeds %d bytes: %s; stderr: %q",
			vaultPasswordMaxOutput, argvStr, stderrTail)
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("vault password command timed out after %s: %s; stderr: %q",
				timeout, argvStr, stderrTail)
		}
		return nil, fmt.Errorf("vault password command cancelled: %s; stderr: %q", argvStr, stderrTail)
	}
	if waitErr != nil {
		if errors.Is(waitErr, exec.ErrWaitDelay) {
			// A survivor of the group kill held the pipes past
			// WaitDelay; the captured stdout may be truncated,
			// so it must not be accepted as the password.
			return nil, fmt.Errorf("vault password command stdout did not complete within %s "+
				"(a surviving child holds the pipe): %s; stderr: %q",
				vaultCommandWaitDelay, argvStr, stderrTail)
		}
		return nil, fmt.Errorf("vault password command failed: %s: %w; stderr: %q",
			argvStr, waitErr, stderrTail)
	}

	stdoutData := stdoutRec.bytes()
	password := stripTrailingNewline(stdoutData)
	// Whitespace-only output is rejected the way ansible's
	// str.strip() treats it — empty. A broker printing blanks is
	// misbehaving, not producing a password.
	if len(bytes.TrimSpace(password)) == 0 {
		return nil, fmt.Errorf("vault password command produced empty (whitespace-only) output: %s; stderr: %q",
			argvStr, stderrTail)
	}

	// Mirror the broker's stderr so diagnostics ("touch required",
	// "key not inserted") reach the operator through the server log.
	// The log is the designated channel for verbatim broker output:
	// on stdio deployments os.Stderr is the client's pipe, and the
	// masked LLM-visible texts point at the log, not at the client's
	// stream. Wait has joined the drain goroutine, so the tail is
	// complete.
	if len(stderrTail) > 0 {
		log.Printf("vault password command stderr: %s", stderrTail)
	}

	if bytes.IndexByte(password, '\n') >= 0 ||
		(len(stdoutData) >= 2 && stdoutData[len(stdoutData)-1] == '\n' && stdoutData[len(stdoutData)-2] == '\n') {
		// Content is deliberately not included.
		log.Printf("WARNING: vault password command %s output contains embedded or multiple "+
			"trailing newlines — this is usually a misbehaving wrapper; verify the broker "+
			"prints exactly the password plus one trailing newline", args[0])
	}

	return password, nil
}
