//go:build windows

package procguard

import "os/exec"

// configure is a no-op on Windows: killing a full process tree needs a Job
// Object, which this package does not set up. The default TerminateProcess
// plus cmd.WaitDelay still bound the run.
func configure(cmd *exec.Cmd) {}
