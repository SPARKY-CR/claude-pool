//go:build windows

package agent

import (
	"os/exec"
	"strconv"
)

// prepareCommand kills the whole process tree on context
// cancellation (timeout) via taskkill /T, so grandchildren cannot
// outlive the timeout or hold the output pipe open.
func prepareCommand(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		kill := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		if err := kill.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
