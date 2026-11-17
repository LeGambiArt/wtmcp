//go:build !windows

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVaultCommand_TimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "grandchild.pid")
	t.Setenv("VAULT_TEST_PAYLOAD", "never")
	t.Setenv("VAULT_TEST_GRANDCHILD_PIDFILE", pidfile)
	argv := vaultHelperCommand(t, "fork-sleep")
	cfg := vaultCommandConfig(t, argv)
	cfg.Secrets.VaultPasswordCommandTimeout = 300 * time.Millisecond

	_, err := resolveOnce(t, cfg, "")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	pidBytes, err := os.ReadFile(pidfile) //nolint:gosec // test-controlled temp path
	if err != nil {
		t.Fatalf("grandchild pidfile: %v", err)
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &pid); err != nil {
		t.Fatalf("bad pid %q: %v", pidBytes, err)
	}

	// The grandchild must be reaped by the group kill within a
	// bounded wait.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			return // gone — expected
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still alive after group kill", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
