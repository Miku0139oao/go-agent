//go:build windows

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

// createNewProcessGroup keeps the detached watchdog out of the parent's
// console group so a Ctrl+C aimed at the upgrade does not kill it too.
const createNewProcessGroup = 0x00000200

// startWatchdog is the spawn seam: production uses startUpgradeWatchdog,
// while tests replace it so the test binary is never re-executed.
var startWatchdog = startUpgradeWatchdog

// startUpgradeWatchdog spawns this binary in watchdog mode, holding the
// child's stdin open until stopUpgradeWatchdog is called. The watchdog
// restores the old executable if the parent dies before the swap completes.
func startUpgradeWatchdog(target, old string) *upgradeWatchdog {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	cmd := exec.Command(exe, UpgradeWatchdogArg, target, old)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNewProcessGroup}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil
	}
	return &upgradeWatchdog{stop: func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}}
}

func stopUpgradeWatchdog(w *upgradeWatchdog) {
	if w != nil && w.stop != nil {
		w.stop()
	}
}
