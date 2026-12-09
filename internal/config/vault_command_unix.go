//go:build !windows

package config

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup puts the broker child in its own process group so
// the whole group (the broker and anything it forked without
// changing groups) can be killed together. A single-PID kill leaves
// grandchildren holding the stdout pipe open, which blocks Wait past
// the timeout.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills the command's process group. Used as
// exec.Cmd.Cancel on context cancellation and directly when the
// output exceeds the cap.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	// Negative PID signals the whole group. ESRCH means the group is
	// already gone.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return cmd.Process.Kill()
}
