// Command agent is the go-agent CLI entrypoint.
package main

import (
	"fmt"
	"os"

	"github.com/Miku0139oao/go-agent/internal/cli"
)

func main() {
	// The Windows self-upgrade re-execs this binary as a watchdog that
	// restores the previous executable if the swap is interrupted. It must
	// run before Cobra (and before any startup cleanup).
	if len(os.Args) >= 2 && os.Args[1] == cli.UpgradeWatchdogArg {
		os.Exit(cli.RunUpgradeWatchdog(os.Args[2:]))
	}
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "go-agent:", err)
		os.Exit(1)
	}
}
