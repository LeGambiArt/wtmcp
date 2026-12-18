//go:build windows

package config

import (
	"os"
	"os/exec"
)

// setProcessGroup is a no-op on Windows: process groups map poorly
// onto Job Objects and the project treats Windows as a weakest-tier
// platform (see internal/fileio/source_windows.go). Timeout kills
// the direct child only.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup kills only the direct child on Windows.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Kill()
}
