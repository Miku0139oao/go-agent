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

	"github.com/Miku0139oao/go-agent/internal/redact"
)

const (
	defaultTerminalTimeout = 60 * time.Second
	maxTerminalTimeout     = 300 * time.Second
	maxTerminalOutput      = maxSpillableToolOutput
	terminalKillGrace      = 5 * time.Second
)

// TerminalTool executes shell commands with approval guarding and
// process-tree cancellation.
type TerminalTool struct {
	workDir        string
	guard          *CommandGuard
	shell          string
	defaultTimeout time.Duration
	backend        ExecBackend
	env            EnvResolver
}

// SetEnv supplies the runtime environment for locally spawned commands (the
// home's .env plus the process environment). Without it, children inherit the
// bare process environment.
func (t *TerminalTool) SetEnv(env EnvResolver) { t.env = env }

// NewTerminalTool creates a terminal tool rooted at workDir. If guard is nil
// it fails closed to ApprovalDenyDangerous.
func NewTerminalTool(workDir string, guard *CommandGuard) *TerminalTool {
	if guard == nil {
		guard = NewCommandGuard(ApprovalDenyDangerous, nil)
	}
	return &TerminalTool{
		workDir:        workDir,
		guard:          guard,
		defaultTimeout: defaultTerminalTimeout,
	}
}

// Name implements Tool.
func (t *TerminalTool) Name() string { return "terminal" }

// Description implements Tool. It is backend-aware: the model must not be
// told commands run locally when a sandbox or SSH backend is configured.
func (t *TerminalTool) Description() string {
	if t.backend == nil {
		return "Run a shell command on the local machine and return its combined stdout/stderr, exit code and duration. " +
			"On Windows commands run through PowerShell; on other platforms through bash. " +
			"Commands judged dangerous by the approval guard may be refused. Use working_dir to choose the directory."
	}
	if !BackendSeesHostWorkspace(t.backend) {
		return "Run a shell command on the remote sandbox host over SSH and return its combined stdout/stderr, exit code and duration. " +
			"Commands judged dangerous by the approval guard may be refused. Commands start in the configured remote working directory; " +
			"working_dir is a local path and is refused on this backend."
	}
	return "Run a shell command in the configured sandbox backend and return its combined stdout/stderr, exit code and duration. " +
		"Commands judged dangerous by the approval guard may be refused. Use working_dir to choose the directory inside the mounted workspace."
}

// ParametersSchema implements Tool.
func (t *TerminalTool) ParametersSchema() map[string]any {
	workingDirDescription := "Directory to run the command in. Defaults to the agent workspace directory."
	if t.backend != nil && !BackendSeesHostWorkspace(t.backend) {
		workingDirDescription = "Refused on a remote sandbox backend: working_dir is a local path. Set sandbox.ssh.workdir instead."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "Shell command to execute.",
			},
			"working_dir": map[string]any{
				"type":        "string",
				"description": workingDirDescription,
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

// SetBackend routes command execution through b (for example a Docker sandbox)
// after the approval guard has allowed the command. A nil backend restores
// direct host execution.
func (t *TerminalTool) SetBackend(b ExecBackend) { t.backend = b }

// SetDefaultTimeout overrides the default timeout.
func (t *TerminalTool) SetDefaultTimeout(d time.Duration) { t.defaultTimeout = d }

// WithWorkDir implements WorkDirAware for delegated children in a worktree.
func (t *TerminalTool) WithWorkDir(dir string) Tool {
	copy := *t
	copy.workDir = dir
	return &copy
}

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
	// A backend that does not see the host workspace (SSH) runs the command
	// on another machine: a local working_dir would be silently meaningless
	// there, so it is rejected in favor of the backend's own remote cwd.
	if t.backend != nil && !BackendSeesHostWorkspace(t.backend) && strings.TrimSpace(args.WorkingDir) != "" {
		return "", errors.New("terminal: working_dir is a local path and has no meaning on this execution backend; set the backend's remote working directory (sandbox.ssh.workdir) instead")
	}
	if dir == "" {
		dir = t.workDir
	} else if !filepath.IsAbs(dir) && t.workDir != "" {
		dir = filepath.Join(t.workDir, dir)
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	if t.backend != nil && BackendSeesHostWorkspace(t.backend) && t.workDir != "" && dir != "" {
		if err := ensureDirWithinWorkspace(t.workDir, dir); err != nil {
			return "", fmt.Errorf("terminal: %w", err)
		}
	}

	if err := t.guard.Check(ctx, args.Command, dir); err != nil {
		return "", err
	}

	timeout := t.defaultTimeout
	if timeout <= 0 {
		timeout = defaultTerminalTimeout
	}
	if args.TimeoutSeconds > 0 {
		maxSecs := int(maxTerminalTimeout / time.Second)
		if args.TimeoutSeconds >= maxSecs {
			timeout = maxTerminalTimeout
		} else {
			timeout = time.Duration(args.TimeoutSeconds) * time.Second
		}
	}
	if timeout > maxTerminalTimeout {
		timeout = maxTerminalTimeout
	}

	if t.backend != nil {
		return t.executeBackend(ctx, args.Command, dir, timeout)
	}

	command, shellArgs := t.shellCommand(args.Command)
	cmd := exec.Command(command, shellArgs...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = envChild(t.env)
	out := newBoundedBuffer(maxTerminalOutput)
	cmd.Stdout = out
	cmd.Stderr = out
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
	output = redact.Redact(output)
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

// executeBackend runs command through the configured ExecBackend and renders
// the result in the same shape as a local run. Secrets are redacted before the
// output can reach the transcript.
func (t *TerminalTool) executeBackend(ctx context.Context, command, dir string, timeout time.Duration) (string, error) {
	res, err := t.backend.Execute(ctx, ExecRequest{
		Command:    command,
		WorkingDir: dir,
		Timeout:    timeout,
	})
	canceled := err != nil && !res.TimedOut && ctx.Err() != nil

	output := redact.Redact(res.Output)
	truncatedNote := ""
	output, truncatedNote = truncateMiddle(output, maxTerminalOutput)

	var b strings.Builder
	switch {
	case res.TimedOut:
		fmt.Fprintf(&b, "status: timed out after %s (sandbox killed)\n", timeout)
	case canceled:
		b.WriteString("status: canceled (sandbox killed)\n")
	case err != nil && res.ExitCode == -1:
		fmt.Fprintf(&b, "status: failed: %v\n", err)
	default:
		fmt.Fprintf(&b, "status: exited with code %d\n", res.ExitCode)
	}
	fmt.Fprintf(&b, "duration: %s\n", res.Duration.Round(time.Millisecond))
	if truncatedNote != "" {
		fmt.Fprintf(&b, "output: %s\n", truncatedNote)
	}
	b.WriteString("output:\n")
	b.WriteString(output)
	if !strings.HasSuffix(output, "\n") {
		b.WriteString("\n")
	}
	result := b.String()

	switch {
	case res.TimedOut:
		return result, fmt.Errorf("terminal: command timed out after %s", timeout)
	case canceled:
		return result, fmt.Errorf("terminal: command canceled: %w", ctx.Err())
	case err != nil:
		return result, fmt.Errorf("terminal: %w", err)
	}
	return result, nil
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
