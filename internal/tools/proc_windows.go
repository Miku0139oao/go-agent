//go:build windows

package tools

import (
	"os/exec"
	"strconv"
	"syscall"
)

// CREATE_NO_WINDOW keeps command shells from flashing a console window.
const createNoWindow = 0x08000000

func shellCommand(shell, command string) (string, []string) {
	if shell == "" {
		shell = "powershell.exe"
	}
	return shell, []string{"-NoProfile", "-NonInteractive", "-Command", command}
}

func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}

// killProcessTree terminates the whole process tree rooted at cmd.
func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	kill := exec.Command("taskkill", "/T", "/F", "/PID", pid)
	kill.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	_ = kill.Run()
	_ = cmd.Process.Kill()
}
