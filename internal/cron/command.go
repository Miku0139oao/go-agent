package cron

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/procguard"
)

const (
	// DefaultCommandTimeout bounds one script or no_agent command.
	DefaultCommandTimeout = 2 * time.Minute
	// DefaultPreCheckTimeout bounds one pre_check command.
	DefaultPreCheckTimeout = 30 * time.Second
	// maxCommandOutput caps captured command output so a runaway script cannot
	// exhaust memory before the timeout fires.
	maxCommandOutput = 64 * 1024
)

// runShellCommand executes command through the platform shell with a timeout
// and returns its combined output and exit code. A non-zero exit is reported
// through exitCode with a nil error; only a failure to start or a timeout is an
// error.
func runShellCommand(ctx context.Context, command string, timeout time.Duration) (string, int, error) {
	if strings.TrimSpace(command) == "" {
		return "", 0, errors.New("cron: empty command")
	}
	if timeout <= 0 {
		timeout = DefaultCommandTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell, args := cronShell(command)
	cmd := procguard.CommandContext(runCtx, shell, args...)
	buf := &cappedBuffer{max: maxCommandOutput}
	cmd.Stdout = buf
	cmd.Stderr = buf

	err := cmd.Run()
	output := strings.TrimSpace(buf.String())
	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return output, -1, fmt.Errorf("timed out after %s", timeout)
		}
		return output, -1, runCtx.Err()
	}
	// The command itself finished; only an orphaned grandchild kept the stdio
	// pipes open until WaitDelay closed them. Report its real exit code.
	if code, ok := procguard.StartedExit(cmd, err); ok {
		if code == 0 {
			return output, 0, nil
		}
		return output, code, nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return output, exitErr.ExitCode(), nil
		}
		return output, -1, fmt.Errorf("start %q: %w", shell, err)
	}
	return output, 0, nil
}

// cronShell selects the shell used for pre_check and script commands.
func cronShell(command string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command", command}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p, []string{"-c", command}
	}
	return "sh", []string{"-c", command}
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	buf       []byte
	max       int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := b.max - len(b.buf); remaining > 0 {
		if len(p) > remaining {
			b.buf = append(b.buf, p[:remaining]...)
			b.truncated = true
		} else {
			b.buf = append(b.buf, p...)
		}
	} else {
		b.truncated = true
	}
	return n, nil
}

func (b *cappedBuffer) String() string {
	s := string(b.buf)
	if b.truncated {
		s += "\n…[output truncated]"
	}
	return s
}
