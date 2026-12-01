// Package procguard builds exec.Cmds whose context deadline is a hard upper
// bound: cancellation kills the whole process group (POSIX) and WaitDelay
// stops Wait from blocking on stdio pipes held open by orphaned grandchildren.
package procguard

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// WaitDelay bounds how long Wait keeps reading inherited stdio after the
// command's own process has exited or its context is done. Without it, a
// background child that inherited stdout/stderr can block Wait far past the
// context deadline.
const WaitDelay = 2 * time.Second

// CommandContext is exec.CommandContext plus process-group cleanup and a
// bounded wait for inherited stdio pipes.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	configure(cmd)
	cmd.WaitDelay = WaitDelay
	return cmd
}

// StartedExit reports the exit code of the command's own process when Wait
// failed only because inherited pipes stayed open past WaitDelay
// (exec.ErrWaitDelay). ok is false for any other error, including start
// failures and genuine exit errors.
func StartedExit(cmd *exec.Cmd, err error) (code int, ok bool) {
	if cmd == nil || cmd.ProcessState == nil || !errors.Is(err, exec.ErrWaitDelay) {
		return 0, false
	}
	return cmd.ProcessState.ExitCode(), true
}
