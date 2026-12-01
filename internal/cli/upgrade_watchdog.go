package cli

import (
	"errors"
	"io"
	"os"
)

// upgradeWatchdog is the handle for the helper that restores the previous
// executable if the upgrading process dies in the two-rename window on
// Windows.
type upgradeWatchdog struct {
	stop func()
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
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		if _, oldErr := os.Stat(old); oldErr == nil {
			_ = os.Rename(old, target)
		}
	}
}
