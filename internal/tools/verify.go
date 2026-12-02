package tools

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// shellOutputLimit bounds how much command output RunShellCommand keeps for
// the caller. Verification commands can print a lot; only the tail is useful.
const shellOutputLimit = 1 << 20 // 1 MiB

// RunShellCommand executes command through the platform shell (PowerShell on
// Windows, bash/sh elsewhere) in dir and returns its exit code and combined
// stdout/stderr. A non-zero exit code is not an error: err is reserved for a
// command that could not be started or for context cancellation. The child
// inherits the process environment; use RunShellCommandEnv to pass the
// runtime's own environment (the home's .env plus the process environment).
func RunShellCommand(ctx context.Context, dir, command string) (int, string, error) {
	return RunShellCommandEnv(ctx, dir, command, nil)
}

// RunShellCommandEnv is RunShellCommand with an explicit child environment. A
// nil env inherits the process environment.
func RunShellCommandEnv(ctx context.Context, dir, command string, env []string) (int, string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return -1, "", errors.New("empty command")
	}
	shell, args := shellCommand("", command)
	cmd := exec.CommandContext(ctx, shell, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	setProcAttr(cmd)
	cmd.Cancel = func() error {
		killProcessTree(cmd)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	out := &tailWriter{limit: shellOutputLimit}
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	text := string(out.buf)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return -1, text, ctxErr
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), text, nil
		}
		return -1, text, fmt.Errorf("run command: %w", err)
	}
	return 0, text, nil
}

// tailWriter keeps the last limit bytes written to it.
type tailWriter struct {
	buf   []byte
	limit int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	if len(p) >= w.limit {
		w.buf = append(w.buf[:0], p[len(p)-w.limit:]...)
		return len(p), nil
	}
	if overflow := len(w.buf) + len(p) - w.limit; overflow > 0 {
		w.buf = append(w.buf[:0], w.buf[overflow:]...)
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}
