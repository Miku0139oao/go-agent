//go:build unix

package procguard

import (
	"os/exec"
	"syscall"
)

// configure puts the command in its own process group and makes cancellation
// kill the whole group, so shell grandchildren die with the shell.
func configure(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
