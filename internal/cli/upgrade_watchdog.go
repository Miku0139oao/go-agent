package cli

import (
	"io"
	"os"
)

// upgradeWatchdog is the handle for the helper that restores the previous
// executable if the upgrading process dies in the two-rename window on
// Windows.
type upgradeWatchdog struct {
	stop func()
}

// stopUpgradeWatchdog releases the watchdog by closing its stdin, after which
// it verifies the target and exits. It is shared by every platform so the
// swap path is one code path; startUpgradeWatchdog returns nil on Unix, where
// the rename is atomic and no helper is needed.
func stopUpgradeWatchdog(w *upgradeWatchdog) {
	if w != nil && w.stop != nil {
		w.stop()
	}
}

// RunUpgradeWatchdog is the hidden entry point invoked as
// `go-agent __upgrade_watchdog <target> <old>`. It blocks until the parent
// closes stdin (success, error or death) and restores <old> when <target>
// is missing.
func RunUpgradeWatchdog(args []string) int {
	if len(args) != 2 {
		return 2
	}
	runUpgradeWatchdog(args[0], args[1], os.Stdin)
	return 0
}

func runUpgradeWatchdog(target, old string, stdin io.Reader) {
	_, _ = io.Copy(io.Discard, stdin)
	// restoreOldBinary refuses to replace an existing target, so a binary
	// installed by a concurrent upgrade is never clobbered; a missing target
	// that cannot be restored (for example because <old> is gone) leaves the
	// installation untouched and there is nobody left to report to.
	_ = restoreOldBinary(target, old)
}
