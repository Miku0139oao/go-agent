//go:build !windows

package cli

import "os"

// startWatchdog is the spawn seam shared with the Windows implementation.
var startWatchdog = startUpgradeWatchdog

// The swap watchdog exists only for the Windows two-rename protocol; the
// Unix rename is atomic, so no helper is needed.
func startUpgradeWatchdog(string, string) *upgradeWatchdog { return nil }

// restoreOldBinary recreates target from old only while target is still
// missing. os.Link fails when target already exists, so a concurrently
// installed binary is never clobbered; os.Rename would replace it.
func restoreOldBinary(target, old string) error {
	if err := os.Link(old, target); err != nil {
		return err
	}
	return os.Remove(old)
}
