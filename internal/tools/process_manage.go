package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

const (
	// DefaultMaxLogBytes bounds the combined stdout/stderr retained per
	// background process.
	DefaultMaxLogBytes = 256 * 1024
	// DefaultMaxProcesses bounds how many background processes may run at once.
	DefaultMaxProcesses = 16

	defaultProcessTailLines   = 100
	defaultProcessWaitTimeout = 30 * time.Second
	maxProcessWaitTimeout     = 300 * time.Second
	processKillGrace          = 5 * time.Second
	// processRetentionFactor keeps a bounded history of finished processes:
	// at most MaxProcesses*factor entries are retained before the oldest
	// finished ones are pruned.
	processRetentionFactor = 4
)

var (
	// ErrProcessNotFound is returned when a process ID is unknown.
	ErrProcessNotFound = errors.New("process not found")
	// ErrProcessTimeout is returned by Wait when the process is still running
	// when the timeout elapses.
	ErrProcessTimeout = errors.New("process still running")
)

// ProcessInfo describes one background process managed by a ProcessManager.
type ProcessInfo struct {
	ID         string    `json:"id"`
	PID        int       `json:"pid"`
	Command    string    `json:"command"`
	WorkingDir string    `json:"working_dir"`
	StartedAt  time.Time `json:"started_at"`
	// FinishedAt is the zero time while the process is running.
	FinishedAt time.Time `json:"finished_at,omitempty"`
	Running    bool      `json:"running"`
	// ExitCode is meaningful once Running is false. It is -1 when the process
	// could not be started or exited without a numeric code (e.g. killed).
	ExitCode int `json:"exit_code"`
}

// ProcessManager starts, inspects and stops background shell processes. It is
// safe for concurrent use.
type ProcessManager struct {
	mu             sync.Mutex
	defaultWorkDir string
	guard          *CommandGuard
	procs          map[string]*managedProcess
	nextID         uint64

	// MaxLogBytes bounds the combined output retained per process. Values <= 0
	// fall back to DefaultMaxLogBytes. Set it before starting processes.
	MaxLogBytes int
	// MaxProcesses bounds concurrently running processes; further starts are
	// refused. Values <= 0 fall back to DefaultMaxProcesses. Set it before
	// starting processes.
	MaxProcesses int

	// env supplies the runtime environment for spawned processes. Nil means the
	// bare process environment.
	env EnvResolver
}

// SetEnv supplies the runtime environment for spawned processes (the home's
// .env plus the process environment).
func (pm *ProcessManager) SetEnv(env EnvResolver) { pm.env = env }

// managedProcess is the mutable state of one background process. Its info
// field is guarded by ProcessManager.mu.
type managedProcess struct {
	cmd     *exec.Cmd
	buf     *ringBuffer
	started chan struct{}
	done    chan struct{}
	info    ProcessInfo
}

// NewProcessManager creates a manager. workingDir is the default directory for
// commands; a guard gates every command before it is started. A nil guard
// defaults to ApprovalDenyDangerous so dangerous commands are refused.
func NewProcessManager(workingDir string, guard *CommandGuard) *ProcessManager {
	if guard == nil {
		guard = NewCommandGuard(ApprovalDenyDangerous, nil)
	}
	return &ProcessManager{
		defaultWorkDir: workingDir,
		guard:          guard,
		procs:          make(map[string]*managedProcess),
		MaxLogBytes:    DefaultMaxLogBytes,
		MaxProcesses:   DefaultMaxProcesses,
	}
}

// Start launches command in the background after the approval guard allows it.
// Output (stdout+stderr) is captured in a bounded buffer; use Logs to read it.
func (pm *ProcessManager) Start(ctx context.Context, command, workingDir string) (*ProcessInfo, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("process_manage: command is required")
	}
	dir := pm.resolveWorkDir(workingDir)
	if err := pm.guard.Check(ctx, command, dir); err != nil {
		return nil, err
	}

	pm.mu.Lock()
	logBytes := pm.MaxLogBytes
	if logBytes <= 0 {
		logBytes = DefaultMaxLogBytes
	}
	maxProcs := pm.MaxProcesses
	if maxProcs <= 0 {
		maxProcs = DefaultMaxProcesses
	}
	running := 0
	for _, p := range pm.procs {
		if p.info.Running {
			running++
		}
	}
	if running >= maxProcs {
		pm.mu.Unlock()
		return nil, fmt.Errorf("process_manage: %d background process(es) already running (limit %d); stop one before starting another", running, maxProcs)
	}
	pm.nextID++
	id := fmt.Sprintf("proc-%d", pm.nextID)

	// Construct and reserve the process while holding the lock so concurrent
	// starts cannot overshoot MaxProcesses.
	shell, shellArgs := shellCommand("", command)
	cmd := exec.Command(shell, shellArgs...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = envChild(pm.env)
	buf := newRingBuffer(logBytes)
	cmd.Stdout = buf
	cmd.Stderr = buf
	setProcAttr(cmd)

	mp := &managedProcess{
		cmd:     cmd,
		buf:     buf,
		started: make(chan struct{}),
		done:    make(chan struct{}),
		info: ProcessInfo{
			ID:         id,
			Command:    command,
			WorkingDir: dir,
			StartedAt:  time.Now(),
			Running:    true,
		},
	}
	pm.procs[id] = mp
	pm.pruneLocked()
	pm.mu.Unlock()

	if err := cmd.Start(); err != nil {
		pm.mu.Lock()
		mp.info.Running = false
		mp.info.FinishedAt = time.Now()
		mp.info.ExitCode = -1
		delete(pm.procs, id)
		close(mp.started)
		close(mp.done)
		pm.mu.Unlock()
		return nil, fmt.Errorf("process_manage: failed to start %s: %w", shell, err)
	}

	pm.mu.Lock()
	mp.info.PID = cmd.Process.Pid
	info := mp.info
	close(mp.started)
	pm.mu.Unlock()

	go pm.reap(mp)
	return &info, nil
}

// reap waits for the process to exit and records the result. It owns the
// closing of mp.done.
func (pm *ProcessManager) reap(mp *managedProcess) {
	err := mp.cmd.Wait()
	code := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
	case err != nil:
		code = -1
	}
	pm.mu.Lock()
	mp.info.Running = false
	mp.info.FinishedAt = time.Now()
	mp.info.ExitCode = code
	close(mp.done)
	pm.mu.Unlock()
}

// List returns a snapshot of all tracked processes, ordered by ID.
func (pm *ProcessManager) List() []ProcessInfo {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	out := make([]ProcessInfo, 0, len(pm.procs))
	for _, p := range pm.procs {
		out = append(out, p.info)
	}
	sort.Slice(out, func(i, j int) bool {
		return processNumber(out[i].ID) < processNumber(out[j].ID)
	})
	return out
}

// Logs returns up to tailLines trailing lines of combined output together with
// the process state. A tailLines value <= 0 uses the default of 100.
func (pm *ProcessManager) Logs(id string, tailLines int) (string, ProcessInfo, error) {
	if tailLines <= 0 {
		tailLines = defaultProcessTailLines
	}
	mp, info, err := pm.get(id)
	if err != nil {
		return "", ProcessInfo{}, err
	}
	return redact.Redact(mp.buf.TailLines(tailLines)), info, nil
}

// Stop kills the process tree of id and waits briefly for it to exit. Stopping
// an already finished process returns its info with a nil error.
func (pm *ProcessManager) Stop(id string) (ProcessInfo, error) {
	mp, info, err := pm.get(id)
	if err != nil {
		return ProcessInfo{}, err
	}
	if !info.Running {
		return info, nil
	}

	// Give a concurrent Start a moment to finish launching the OS process so
	// the kill targets a real PID.
	select {
	case <-mp.started:
	case <-time.After(processKillGrace):
		return info, fmt.Errorf("process_manage: process %q did not finish starting within %s", id, processKillGrace)
	}

	pm.mu.Lock()
	info = mp.info
	process := mp.cmd.Process
	pm.mu.Unlock()
	if !info.Running {
		return info, nil
	}
	if process == nil {
		return info, fmt.Errorf("process_manage: process %q has no running OS process", id)
	}

	killProcessTree(mp.cmd)
	select {
	case <-mp.done:
	case <-time.After(processKillGrace):
		return pm.snapshot(mp), fmt.Errorf("process_manage: process %q did not exit within %s after kill", id, processKillGrace)
	}
	return pm.snapshot(mp), nil
}

// Wait blocks until the process exits, ctx is done or timeout elapses. The
// returned string is the last lines of output. A timeout returns
// ErrProcessTimeout together with the current state.
func (pm *ProcessManager) Wait(ctx context.Context, id string, timeout time.Duration) (string, ProcessInfo, error) {
	mp, _, err := pm.get(id)
	if err != nil {
		return "", ProcessInfo{}, err
	}

	var expired <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}

	select {
	case <-mp.done:
		return redact.Redact(mp.buf.TailLines(defaultProcessTailLines)), pm.snapshot(mp), nil
	case <-expired:
		return redact.Redact(mp.buf.TailLines(defaultProcessTailLines)), pm.snapshot(mp),
			fmt.Errorf("process_manage: process %q still running after %s: %w", id, timeout, ErrProcessTimeout)
	case <-ctx.Done():
		return redact.Redact(mp.buf.TailLines(defaultProcessTailLines)), pm.snapshot(mp),
			fmt.Errorf("process_manage: wait for %q canceled: %w", id, ctx.Err())
	}
}

// CloseAll stops every running process. It is intended for graceful shutdown
// and does not report individual failures.
func (pm *ProcessManager) CloseAll() {
	pm.mu.Lock()
	ids := make([]string, 0, len(pm.procs))
	for id, p := range pm.procs {
		if p.info.Running {
			ids = append(ids, id)
		}
	}
	pm.mu.Unlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, _ = pm.Stop(id)
		}(id)
	}
	wg.Wait()
}

// get looks up a process and returns a copy of its info.
func (pm *ProcessManager) get(id string) (*managedProcess, ProcessInfo, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	mp, ok := pm.procs[id]
	if !ok {
		return nil, ProcessInfo{}, fmt.Errorf("process_manage: %w: %q", ErrProcessNotFound, id)
	}
	return mp, mp.info, nil
}

// snapshot returns a copy of mp's current info.
func (pm *ProcessManager) snapshot(mp *managedProcess) ProcessInfo {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return mp.info
}

// resolveWorkDir resolves a requested directory against the default.
func (pm *ProcessManager) resolveWorkDir(workingDir string) string {
	dir := strings.TrimSpace(workingDir)
	if dir == "" {
		dir = pm.defaultWorkDir
	} else if !filepath.IsAbs(dir) && pm.defaultWorkDir != "" {
		dir = filepath.Join(pm.defaultWorkDir, dir)
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	return dir
}

// pruneLocked drops the oldest finished processes once the retained set grows
// beyond MaxProcesses*processRetentionFactor, bounding memory in long sessions.
// The caller must hold pm.mu.
func (pm *ProcessManager) pruneLocked() {
	maxRetained := pm.MaxProcesses * processRetentionFactor
	if maxRetained <= 0 {
		maxRetained = DefaultMaxProcesses * processRetentionFactor
	}
	if len(pm.procs) <= maxRetained {
		return
	}
	finished := make([]*managedProcess, 0, len(pm.procs))
	for _, p := range pm.procs {
		if !p.info.Running {
			finished = append(finished, p)
		}
	}
	sort.Slice(finished, func(i, j int) bool {
		return processNumber(finished[i].info.ID) < processNumber(finished[j].info.ID)
	})
	for _, p := range finished {
		if len(pm.procs) <= maxRetained {
			break
		}
		delete(pm.procs, p.info.ID)
	}
}

// processNumber extracts the numeric suffix of a "proc-N" ID for sorting.
func processNumber(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "proc-"))
	if err != nil {
		return 0
	}
	return n
}

// ringBuffer is a thread-safe byte buffer that keeps only the most recent max
// bytes, so background output cannot grow without bound.
type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newRingBuffer(max int) *ringBuffer {
	if max <= 0 {
		max = DefaultMaxLogBytes
	}
	return &ringBuffer{max: max}
}

// Write implements io.Writer. It always reports len(p) written.
func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	r.buf = append(r.buf, p...)
	if over := len(r.buf) - r.max; over > 0 {
		r.buf = r.buf[over:]
		// Drop the leading partial line so the tail starts cleanly.
		if i := bytes.IndexByte(r.buf, '\n'); i >= 0 && i+1 < len(r.buf) {
			r.buf = r.buf[i+1:]
		}
	}
	return n, nil
}

// String returns the retained bytes.
func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

// TailLines returns at most the last n lines, without a trailing newline. A
// non-positive n returns everything retained.
func (r *ringBuffer) TailLines(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		return ""
	}
	s := strings.TrimRight(string(r.buf), "\r\n")
	if n <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ProcessManageTool exposes a ProcessManager to the model.
type ProcessManageTool struct {
	pm *ProcessManager
}

// NewProcessManageTool creates a process management tool backed by pm.
func NewProcessManageTool(pm *ProcessManager) *ProcessManageTool {
	return &ProcessManageTool{pm: pm}
}

// Name implements Tool.
func (t *ProcessManageTool) Name() string { return "process_manage" }

// Description implements Tool.
func (t *ProcessManageTool) Description() string {
	return "Manage long-running background shell processes. Actions: " +
		"\"start\" launches a command in the background and returns its process ID; " +
		"\"list\" shows all processes; \"logs\" returns the tail of a process's combined output; " +
		"\"stop\" kills a process and its children; \"wait\" blocks until a process exits or the timeout elapses. " +
		"Commands are checked by the approval guard before starting."
}

// ParametersSchema implements Tool.
func (t *ProcessManageTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"start", "list", "logs", "stop", "wait"},
				"description": "Operation to perform.",
			},
			"command": map[string]any{
				"type":        "string",
				"description": "Shell command to run in the background (start only).",
			},
			"working_dir": map[string]any{
				"type":        "string",
				"description": "Directory to run the command in (start only). Defaults to the agent workspace directory.",
			},
			"process_id": map[string]any{
				"type":        "string",
				"description": "Process ID returned by start (logs, stop and wait).",
			},
			"tail_lines": map[string]any{
				"type":        "integer",
				"description": "Number of trailing output lines to return (logs and wait; default 100).",
			},
			"timeout_seconds": map[string]any{
				"type":        "integer",
				"description": "Maximum seconds to wait for exit (wait only; default 30, maximum 300).",
			},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

type processManageArgs struct {
	Action         string `json:"action"`
	Command        string `json:"command"`
	WorkingDir     string `json:"working_dir"`
	ProcessID      string `json:"process_id"`
	TailLines      int    `json:"tail_lines"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// Execute implements Tool.
func (t *ProcessManageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args processManageArgs
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("process_manage: invalid arguments: %w", err)
		}
	}
	if t.pm == nil {
		return "", errors.New("process_manage: process manager is not configured")
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "start":
		return t.start(ctx, args)
	case "list":
		return t.list()
	case "logs":
		return t.logs(args)
	case "stop":
		return t.stop(args)
	case "wait":
		return t.wait(ctx, args)
	case "":
		return "", errors.New(`process_manage: action is required ("start", "list", "logs", "stop" or "wait")`)
	default:
		return "", fmt.Errorf(`process_manage: unknown action %q (want "start", "list", "logs", "stop" or "wait")`, args.Action)
	}
}

func (t *ProcessManageTool) start(ctx context.Context, args processManageArgs) (string, error) {
	if strings.TrimSpace(args.Command) == "" {
		return "", errors.New("process_manage: start requires command")
	}
	info, err := t.pm.Start(ctx, args.Command, args.WorkingDir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "started %s (pid %d)\n", info.ID, info.PID)
	fmt.Fprintf(&b, "command: %s\n", info.Command)
	fmt.Fprintf(&b, "working_dir: %s\n", displayWorkDir(info.WorkingDir))
	fmt.Fprintf(&b, "Use action \"logs\", \"wait\" or \"stop\" with process_id %q.", info.ID)
	return b.String(), nil
}

func (t *ProcessManageTool) list() (string, error) {
	infos := t.pm.List()
	if len(infos) == 0 {
		return "no background processes", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d background process(es):\n", len(infos))
	for _, info := range infos {
		b.WriteString(formatProcessLine(info))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (t *ProcessManageTool) logs(args processManageArgs) (string, error) {
	id, err := requireProcessID(args, "logs")
	if err != nil {
		return "", err
	}
	logs, info, err := t.pm.Logs(id, args.TailLines)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", info.ID, processState(info))
	if strings.TrimSpace(logs) == "" {
		b.WriteString("(no output)")
	} else {
		b.WriteString("output:\n")
		b.WriteString(logs)
	}
	return b.String(), nil
}

func (t *ProcessManageTool) stop(args processManageArgs) (string, error) {
	id, err := requireProcessID(args, "stop")
	if err != nil {
		return "", err
	}
	info, err := t.pm.Stop(id)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is stopped (%s)", info.ID, processState(info)), nil
}

func (t *ProcessManageTool) wait(ctx context.Context, args processManageArgs) (string, error) {
	id, err := requireProcessID(args, "wait")
	if err != nil {
		return "", err
	}
	timeout := time.Duration(args.TimeoutSeconds) * time.Second
	if args.TimeoutSeconds <= 0 {
		timeout = defaultProcessWaitTimeout
	}
	if timeout > maxProcessWaitTimeout {
		timeout = maxProcessWaitTimeout
	}

	_, info, waitErr := t.pm.Wait(ctx, id, timeout)
	logs, _, logErr := t.pm.Logs(id, args.TailLines)
	if logErr != nil {
		return "", logErr
	}

	var b strings.Builder
	switch {
	case waitErr == nil:
		fmt.Fprintf(&b, "%s exited with code %d\n", info.ID, info.ExitCode)
	case errors.Is(waitErr, ErrProcessTimeout):
		fmt.Fprintf(&b, "%s still running after %s\n", info.ID, timeout.Round(time.Second))
	default:
		return "", waitErr
	}
	fmt.Fprintf(&b, "command: %s\n", info.Command)
	if strings.TrimSpace(logs) == "" {
		b.WriteString("output: (none)")
	} else {
		b.WriteString("output:\n")
		b.WriteString(logs)
	}
	return b.String(), nil
}

// requireProcessID validates the process_id argument.
func requireProcessID(args processManageArgs, action string) (string, error) {
	id := strings.TrimSpace(args.ProcessID)
	if id == "" {
		return "", fmt.Errorf("process_manage: %s requires process_id", action)
	}
	return id, nil
}

// formatProcessLine renders one List entry compactly.
func formatProcessLine(info ProcessInfo) string {
	return fmt.Sprintf("%-9s %-14s %-10s %s",
		info.ID, processState(info), processPID(info), info.Command)
}

// processState describes the lifecycle state of info.
func processState(info ProcessInfo) string {
	if info.Running {
		return "running"
	}
	return fmt.Sprintf("exited(%d)", info.ExitCode)
}

func processPID(info ProcessInfo) string {
	if info.PID == 0 {
		return "pid unknown"
	}
	return fmt.Sprintf("pid %d", info.PID)
}

func displayWorkDir(dir string) string {
	if dir == "" {
		return "(inherited)"
	}
	return dir
}
