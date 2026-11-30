package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultTerminalTimeout = 60 * time.Second
	maxTerminalTimeout     = 300 * time.Second
	maxTerminalOutput      = 32 * 1024
	terminalKillGrace      = 5 * time.Second
)

// TerminalTool executes shell commands with approval guarding and
// process-tree cancellation.
type TerminalTool struct {
	workDir        string
	guard          *CommandGuard
	shell          string
	defaultTimeout time.Duration
}

// NewTerminalTool creates a terminal tool rooted at workDir. If guard is nil
// an ApprovalYOLO guard is used.
func NewTerminalTool(workDir string, guard *CommandGuard) *TerminalTool {
	if guard == nil {
		guard = NewCommandGuard(ApprovalYOLO, nil)
	}
	return &TerminalTool{
		workDir:        workDir,
		guard:          guard,
		defaultTimeout: defaultTerminalTimeout,
	}
}

// Name implements Tool.
func (t *TerminalTool) Name() string { return "terminal" }

// Description implements Tool.
func (t *TerminalTool) Description() string {
	return "Run a shell command on the local machine and return its combined stdout/stderr, exit code and duration. " +
		"On Windows commands run through PowerShell; on other platforms through bash. " +
		"Commands judged dangerous by the approval guard may be refused. Use working_dir to choose the directory."
}

// ParametersSchema implements Tool.
func (t *TerminalTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "Shell command to execute.",
			},
			"working_dir": map[string]any{
				"type":        "string",
				"description": "Directory to run the command in. Defaults to the agent workspace directory.",
			},
			"timeout_seconds": map[string]any{
				"type":        "integer",
				"description": "Timeout in seconds (default 60, maximum 300).",
			},
		},
		"required":             []string{"command"},
		"additionalProperties": false,
	}
}

// SetShell overrides the shell binary (e.g. "pwsh" on Windows).
func (t *TerminalTool) SetShell(path string) { t.shell = path }

// SetDefaultTimeout overrides the default timeout.
func (t *TerminalTool) SetDefaultTimeout(d time.Duration) { t.defaultTimeout = d }

type terminalArgs struct {
	Command        string `json:"command"`
	WorkingDir     string `json:"working_dir"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Execute implements Tool.
func (t *TerminalTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args terminalArgs
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("terminal: invalid arguments: %w", err)
		}
	}
	if strings.TrimSpace(args.Command) == "" {
		return "", errors.New("terminal: command is required")
	}

	dir := args.WorkingDir
	if dir == "" {
		dir = t.workDir
	} else if !filepath.IsAbs(dir) && t.workDir != "" {
		dir = filepath.Join(t.workDir, dir)
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}

	if err := t.guard.Check(ctx, args.Command, dir); err != nil {
		return "", err
	}

	timeout := t.defaultTimeout
	if timeout <= 0 {
		timeout = defaultTerminalTimeout
	}
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
	}
	if timeout > maxTerminalTimeout {
		timeout = maxTerminalTimeout
	}

	command, shellArgs := t.shellCommand(args.Command)
	cmd := exec.Command(command, shellArgs...)
	cmd.Dir = dir
	cmd.Stdin = nil
	var out lockedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	setProcAttr(cmd)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("terminal: failed to start %s: %w", command, err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var runErr error
	var timedOut, canceled bool
	select {
	case runErr = <-done:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		canceled = errors.Is(runCtx.Err(), context.Canceled)
		killProcessTree(cmd)
		select {
		case runErr = <-done:
		case <-time.After(terminalKillGrace):
			runErr = errors.New("process did not exit after kill")
		}
	}
	duration := time.Since(start)

	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else if runErr != nil {
		exitCode = -1
	}

	output := out.String()
	truncatedNote := ""
	output, truncatedNote = truncateMiddle(output, maxTerminalOutput)

	var b strings.Builder
	switch {
	case timedOut:
		fmt.Fprintf(&b, "status: timed out after %s (process tree killed)\n", timeout)
	case canceled:
		b.WriteString("status: canceled (process tree killed)\n")
	case runErr != nil && exitCode == -1:
		fmt.Fprintf(&b, "status: failed: %v\n", runErr)
	default:
		fmt.Fprintf(&b, "status: exited with code %d\n", exitCode)
	}
	fmt.Fprintf(&b, "duration: %s\n", duration.Round(time.Millisecond))
	if truncatedNote != "" {
		fmt.Fprintf(&b, "output: %s\n", truncatedNote)
	}
	b.WriteString("output:\n")
	b.WriteString(output)
	if !strings.HasSuffix(output, "\n") {
		b.WriteString("\n")
	}
	result := b.String()

	if timedOut {
		return result, fmt.Errorf("terminal: command timed out after %s", timeout)
	}
	if canceled && ctx.Err() != nil {
		return result, fmt.Errorf("terminal: command canceled: %w", ctx.Err())
	}
	if exitCode == -1 && runErr != nil {
		return result, fmt.Errorf("terminal: %w", runErr)
	}
	return result, nil
}

func (t *TerminalTool) shellCommand(command string) (string, []string) {
	return shellCommand(t.shell, command)
}

// truncateMiddle shortens s to at most max bytes by keeping the head and tail.
// It returns the shortened string and an empty note when no truncation occurred.
func truncateMiddle(s string, max int) (string, string) {
	if len(s) <= max {
		return s, ""
	}
	head := max / 2
	tail := max - head
	cut := len(s) - head - tail
	return s[:head] + fmt.Sprintf("\n... [truncated %d bytes] ...\n", cut) + s[len(s)-tail:],
		fmt.Sprintf("truncated %d bytes from the middle (limit %d bytes)", cut, max)
}

// workDirOrCurrent returns the tool's work directory or the process CWD.
func workDirOrCurrent(workDir string) string {
	if workDir != "" {
		return workDir
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}
