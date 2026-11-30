//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

func shellCommand(shell, command string) (string, []string) {
	if shell == "" {
		if p, err := exec.LookPath("bash"); err == nil {
			shell = p
		} else {
			shell = "sh"
		}
	}
	return shell, []string{"-c", command}
}

func setProcAttr(cmd *exec.Cmd) {
	// Put the command in its own process group so the whole tree can be
	// killed on timeout or cancellation.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree terminates the process group rooted at cmd.
func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
