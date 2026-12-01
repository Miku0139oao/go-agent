//go:build !windows

package cli

// startWatchdog is the spawn seam shared with the Windows implementation.
var startWatchdog = startUpgradeWatchdog

// The swap watchdog exists only for the Windows two-rename protocol; the
// Unix rename is atomic, so no helper is needed.
func startUpgradeWatchdog(string, string) *upgradeWatchdog { return nil }

func stopUpgradeWatchdog(*upgradeWatchdog) {}
