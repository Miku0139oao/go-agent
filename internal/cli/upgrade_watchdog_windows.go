//go:build windows

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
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

// restoreOldBinary recreates target from old only while target is still
// missing. MoveFileW is the no-replace form of the rename: it fails when
// target already exists, whereas os.Rename maps to MoveFileEx with
// MOVEFILE_REPLACE_EXISTING and would clobber a binary that a concurrent
// upgrade installed in the meantime.
func restoreOldBinary(target, old string) error {
	return moveFileNoReplace(longPathName(old), longPathName(target))
}

// moveFileNoReplace is the actual no-replace move. It is a variable so tests
// can pin that restoreOldBinary maps both paths through longPathName without
// depending on the host's MAX_PATH policy.
var moveFileNoReplace = func(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFile(fromPtr, toPtr)
}

// maxPath is the un-prefixed Win32 path limit; the \\?\ form lifts it.
const maxPath = 260

// longPathName prefixes a long absolute path with the \\?\ form so a raw
// MoveFileW accepts it beyond MAX_PATH. os.Rename gets this from Go's
// fixLongPath, but the runtime only opts into long paths on Windows 10 1703+,
// while Go still supports Server 2016 (build 14393), where an un-prefixed
// long path would make the crash-recovery restore fail.
func longPathName(p string) string {
	if len(p) < maxPath || !filepath.IsAbs(p) || strings.HasPrefix(p, `\\?\`) {
		return p
	}
	if strings.HasPrefix(p, `\\`) {
		return `\\?\UNC\` + p[2:]
	}
	return `\\?\` + p
}
