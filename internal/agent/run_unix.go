//go:build !windows

package agent

import (
	"os/exec"
	"syscall"
)

// prepareCommand puts the shell in its own process group and, on
// context cancellation (timeout), kills the whole group so
// grandchildren cannot outlive the timeout or hold the output
// pipe open.
func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Negative pid: signal the entire process group.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
