package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/sandboxflags"
)

// ExecBackend names.
const (
	// BackendLocal runs commands directly on the host.
	BackendLocal = "local"
	// BackendDocker runs commands inside a hardened Docker container.
	BackendDocker = "docker"
	// BackendSSH runs commands on a remote host over SSH.
	BackendSSH = "ssh"
)

// HostWorkspaceBackend is implemented by execution backends that see the same
// workspace the local file tools read (Docker mounts the workdir). The local
// mode has no backend at all and is always host-workspace.
type HostWorkspaceBackend interface {
	HostsWorkspace() bool
}

// BackendSeesHostWorkspace reports whether the backend executes against the
// host workspace. A nil backend (local mode) and backends that do not
// implement HostWorkspaceBackend (test fakes, third-party backends) are
// treated as host-workspace backends, preserving their existing tool set.
func BackendSeesHostWorkspace(b ExecBackend) bool {
	if b == nil {
		return true
	}
	if hw, ok := b.(HostWorkspaceBackend); ok {
		return hw.HostsWorkspace()
	}
	return true
}

const (
	defaultSandboxTimeout  = 60 * time.Second
	maxSandboxTimeout      = 300 * time.Second
	sandboxKillGrace       = 5 * time.Second
	sandboxCleanupTimeout  = 5 * time.Second
	maxSandboxOutput       = maxSpillableToolOutput
	defaultSandboxImage    = "alpine:3.20"
	defaultSandboxNetwork  = "none"
	defaultSandboxMemory   = "512m"
	defaultSandboxCPUs     = "1.0"
	defaultSandboxPIDs     = 128
	defaultSandboxShell    = "sh"
	defaultDockerBinary    = "docker"
	sandboxContainerPrefix = "go-agent-sbx-"
	sandboxReadOnlyTmpfs   = "/tmp:rw,noexec,nosuid,size=128m"
)

// ExecRequest describes a single command execution.
type ExecRequest struct {
	Command    string
	WorkingDir string
	Timeout    time.Duration
}

// ExecResult is the outcome of an ExecBackend execution.
type ExecResult struct {
	Output   string
	ExitCode int
	Duration time.Duration
	TimedOut bool
}

// ExecBackend abstracts where shell commands run (host or sandbox).
type ExecBackend interface {
	Name() string
	Execute(ctx context.Context, req ExecRequest) (ExecResult, error)
}

// DockerSandboxConfig controls how DockerBackend hardens and runs containers.
// Nil boolean pointers mean "use the default" (true for both MountWorkDir and
// ReadOnlyRoot). Zero values are replaced by safe defaults by WithDefaults.
type DockerSandboxConfig struct {
	// Image is the container image. Defaults to "alpine:3.20".
	Image string
	// Network is passed as --network. Defaults to "none" (no network access).
	Network string
	// MountWorkDir mounts ExecRequest.WorkingDir at /workspace and runs there.
	// Defaults to true.
	MountWorkDir *bool
	// ReadOnlyRoot makes the container root filesystem read-only with a small
	// writable, noexec /tmp tmpfs. Defaults to true.
	ReadOnlyRoot *bool
	// MemoryLimit is passed as --memory. Defaults to "512m".
	MemoryLimit string
	// CPULimit is passed as --cpus. Defaults to "1.0".
	CPULimit string
	// PIDsLimit is passed as --pids-limit. Defaults to 128.
	PIDsLimit int
	// Shell is the in-container shell binary. Defaults to "sh".
	Shell string
	// ExtraArgs are appended after the hardening flags (before the image).
	ExtraArgs []string
	// DockerBinary is the docker CLI to invoke. Defaults to "docker".
	DockerBinary string
}

// WithDefaults returns a copy of c with zero values replaced by safe defaults.
func (c DockerSandboxConfig) WithDefaults() DockerSandboxConfig {
	if c.Image == "" {
		c.Image = defaultSandboxImage
	}
	if c.Network == "" {
		c.Network = defaultSandboxNetwork
	}
	if c.MountWorkDir == nil {
		c.MountWorkDir = boolPtr(true)
	}
	if c.ReadOnlyRoot == nil {
		c.ReadOnlyRoot = boolPtr(true)
	}
	if c.MemoryLimit == "" {
		c.MemoryLimit = defaultSandboxMemory
	}
	if c.CPULimit == "" {
		c.CPULimit = defaultSandboxCPUs
	}
	if c.PIDsLimit == 0 {
		c.PIDsLimit = defaultSandboxPIDs
	}
	if c.Shell == "" {
		c.Shell = defaultSandboxShell
	}
	if c.DockerBinary == "" {
		c.DockerBinary = defaultDockerBinary
	}
	if c.ExtraArgs != nil {
		c.ExtraArgs = append([]string(nil), c.ExtraArgs...)
	}
	return c
}

var (
	memoryLimitRE = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[bkmgBKMG](?:[iI]?[bB])?)?$`)
)

// Validate checks the configuration for obvious mistakes. It intentionally
// does not apply defaults: an empty image is an error so callers cannot
// silently run an unexpected image.
func (c DockerSandboxConfig) Validate() error {
	img := strings.TrimSpace(c.Image)
	if img == "" {
		return errors.New("image must not be empty")
	}
	if strings.HasPrefix(img, "-") {
		return fmt.Errorf("image %q must not start with '-'", c.Image)
	}
	if strings.ContainsAny(c.Image, " \t\r\n") {
		return fmt.Errorf("image %q must not contain whitespace", c.Image)
	}
	if strings.EqualFold(strings.TrimSpace(c.Network), "host") {
		return errors.New("network \"host\" is not allowed in the sandbox")
	}
	if c.PIDsLimit < 0 {
		return fmt.Errorf("pids limit must not be negative (got %d)", c.PIDsLimit)
	}
	if c.MemoryLimit != "" && !memoryLimitRE.MatchString(c.MemoryLimit) {
		return fmt.Errorf("memory limit %q is not a valid docker size (for example 512m or 1g)", c.MemoryLimit)
	}
	if c.CPULimit != "" {
		cpus, err := strconv.ParseFloat(c.CPULimit, 64)
		if err != nil || math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus <= 0 {
			return fmt.Errorf("cpu limit %q must be a positive number (for example 1.0)", c.CPULimit)
		}
	}
	for _, raw := range c.ExtraArgs {
		arg := strings.TrimSpace(raw)
		if flag, blocked := sandboxflags.Blocked(arg); blocked {
			return fmt.Errorf("extra args must not include %q: --%s weakens sandbox isolation", arg, flag)
		}
	}
	return nil
}

// evalSymlinksExisting resolves symlinks on p, or on the deepest existing
// ancestor of p when p itself does not exist yet.
func evalSymlinksExisting(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// ensureDirWithinWorkspace resolves symlinks on both base and target (or the
// deepest existing ancestor of target) and rejects any target outside base
// (preventing Docker sandbox bind-mount escape).
func ensureDirWithinWorkspace(base, target string) error {
	absBase, err := filepath.Abs(base)
	if err != nil {
		return fmt.Errorf("resolve workspace %q: %w", base, err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("resolve working_dir %q: %w", target, err)
	}
	if realBase, err := evalSymlinksExisting(absBase); err == nil {
		absBase = realBase
	}
	realTarget, err := evalSymlinksExisting(absTarget)
	if err != nil {
		return fmt.Errorf("working_dir %q: %w", target, err)
	}
	absTarget = realTarget
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return fmt.Errorf("working_dir %q outside workspace: %w", target, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("working_dir %q escapes sandbox workspace %q", target, base)
	}
	return nil
}

// DockerBackend runs commands inside a hardened, throwaway Docker container.
type DockerBackend struct {
	config DockerSandboxConfig
	// env supplies the docker CLI's environment (DOCKER_HOST, DOCKER_CONFIG,
	// the home's .env). Nil means the bare process environment.
	env EnvResolver
}

// NewDockerBackend creates a Docker backend, applying safe defaults to cfg.
func NewDockerBackend(cfg DockerSandboxConfig) *DockerBackend {
	return &DockerBackend{config: cfg.WithDefaults()}
}

// SetEnv supplies the environment for the docker CLI subprocess.
func (b *DockerBackend) SetEnv(env EnvResolver) { b.env = env }

// Name implements ExecBackend.
func (b *DockerBackend) Name() string { return BackendDocker }

// HostsWorkspace implements HostWorkspaceBackend. The container sees the host
// workdir through its bind mount (unless mount_work_dir is disabled, where the
// file tools remain confined to the local workdir anyway).
func (b *DockerBackend) HostsWorkspace() bool { return true }

// Config returns the effective (defaulted) configuration.
func (b *DockerBackend) Config() DockerSandboxConfig { return b.config }

// BuildRunArgs builds the docker run arguments for req. The returned slice is
// intended to be passed to the docker CLI directly (no shell involved).
func (b *DockerBackend) BuildRunArgs(containerName string, req ExecRequest) ([]string, error) {
	cfg := b.config
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("docker sandbox: %w", err)
	}
	if strings.TrimSpace(containerName) == "" {
		return nil, errors.New("docker sandbox: container name is required")
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("docker sandbox: command is required")
	}

	args := []string{
		"run",
		"--rm",
		"--init",
		"--name", containerName,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network=" + cfg.Network,
		"--memory=" + cfg.MemoryLimit,
		"--cpus=" + cfg.CPULimit,
		fmt.Sprintf("--pids-limit=%d", cfg.PIDsLimit),
	}
	if cfg.readOnlyRoot() {
		args = append(args, "--read-only", "--tmpfs", sandboxReadOnlyTmpfs)
	}
	if cfg.mountWorkDir() && strings.TrimSpace(req.WorkingDir) != "" {
		abs, err := filepath.Abs(req.WorkingDir)
		if err != nil {
			return nil, fmt.Errorf("docker sandbox: resolve working dir %q: %w", req.WorkingDir, err)
		}
		abs = filepath.Clean(abs)
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("docker sandbox: working dir %q: %w", req.WorkingDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("docker sandbox: working dir %q is not a directory", abs)
		}
		if strings.ContainsRune(abs, ',') {
			return nil, fmt.Errorf("docker sandbox: working dir %q must not contain ','", abs)
		}
		args = append(args, "--mount", "type=bind,source="+abs+",target=/workspace", "-w", "/workspace")
	}
	args = append(args, cfg.ExtraArgs...)
	args = append(args, cfg.Image, cfg.Shell, "-c", req.Command)
	return args, nil
}

// Execute implements ExecBackend. A non-zero container exit code is reported
// in ExecResult.ExitCode with a nil error; the error return is reserved for
// setup failures (bad config, missing docker binary), timeouts and
// cancellation.
func (b *DockerBackend) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := b.config
	containerName := newSandboxContainerName()

	args, err := b.BuildRunArgs(containerName, req)
	if err != nil {
		return ExecResult{}, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultSandboxTimeout
	}
	if timeout > maxSandboxTimeout {
		timeout = maxSandboxTimeout
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, cfg.DockerBinary, args...)
	cmd.Stdin = nil
	cmd.Env = envChild(b.env)
	out := newBoundedBuffer(maxSandboxOutput)
	cmd.Stdout = out
	cmd.Stderr = out
	setProcAttr(cmd)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return ExecResult{}, fmt.Errorf("docker sandbox: failed to start %s: %w", cfg.DockerBinary, err)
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
		case <-time.After(sandboxKillGrace):
			runErr = errors.New("docker client did not exit after kill")
		}
		// The CLI dying does not stop the container; remove it so no orphan
		// is ever left behind. Best effort with its own short timeout.
		b.removeContainer(cfg.DockerBinary, containerName)
	}
	duration := time.Since(start)

	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else if runErr != nil {
		exitCode = -1
	}

	result := ExecResult{
		Output:   out.String(),
		ExitCode: exitCode,
		Duration: duration,
		TimedOut: timedOut,
	}

	if timedOut {
		return result, fmt.Errorf("docker sandbox: command timed out after %s", timeout)
	}
	if canceled {
		if ctx.Err() != nil {
			return result, fmt.Errorf("docker sandbox: command canceled: %w", ctx.Err())
		}
		return result, fmt.Errorf("docker sandbox: command aborted: %w", runCtx.Err())
	}
	if exitCode == -1 && runErr != nil {
		return result, fmt.Errorf("docker sandbox: %w", runErr)
	}
	return result, nil
}

// removeContainer force-removes a container, ignoring any failure.
func (b *DockerBackend) removeContainer(dockerBin, containerName string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), sandboxCleanupTimeout)
	defer cancel()
	cmd := exec.CommandContext(cleanupCtx, dockerBin, "rm", "-f", containerName)
	cmd.Stdin = nil
	setProcAttr(cmd)
	_ = cmd.Run()
}

func (c DockerSandboxConfig) mountWorkDir() bool {
	return c.MountWorkDir == nil || *c.MountWorkDir
}

func (c DockerSandboxConfig) readOnlyRoot() bool {
	return c.ReadOnlyRoot == nil || *c.ReadOnlyRoot
}

func boolPtr(v bool) *bool { return &v }

// newSandboxContainerName returns a unique container name.
func newSandboxContainerName() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return sandboxContainerPrefix + hex.EncodeToString(raw[:])
	}
	return sandboxContainerPrefix + strconv.FormatInt(time.Now().UnixNano(), 16)
}

// boundedBuffer is a concurrency-safe writer that retains at most max bytes,
// keeping the first max/2 and the most recent remainder. It is used as a
// last-resort guard so a container cannot exhaust memory; the agent loop
// spills full output to disk long before this cap is reached. The tail grows
// lazily so a small command does not preallocate the whole budget.
type boundedBuffer struct {
	mu      sync.Mutex
	headCap int
	head    bytes.Buffer
	tailCap int
	tail    []byte
	total   int
}

func newBoundedBuffer(max int) *boundedBuffer {
	if max <= 0 {
		max = 1
	}
	headCap := max / 2
	return &boundedBuffer{headCap: headCap, tailCap: max - headCap}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(p)
	b.total += n

	if room := b.headCap - b.head.Len(); room > 0 && len(p) > 0 {
		take := room
		if take > len(p) {
			take = len(p)
		}
		b.head.Write(p[:take])
		p = p[take:]
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > 2*b.tailCap {
		copy(b.tail, b.tail[len(b.tail)-b.tailCap:])
		b.tail = b.tail[:b.tailCap]
	}
	return n, nil
}

// String returns the retained output: the head followed by the newest tailCap
// bytes. When bytes were dropped a marker separates the two.
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	var sb strings.Builder
	sb.Write(b.head.Bytes())
	tail := b.tail
	if len(tail) > b.tailCap {
		tail = tail[len(tail)-b.tailCap:]
	}
	if dropped := b.total - b.head.Len() - len(tail); dropped > 0 {
		fmt.Fprintf(&sb, "\n... [truncated %d bytes] ...\n", dropped)
	}
	sb.Write(tail)
	return sb.String()
}

// Len returns the number of bytes written in total, including dropped bytes.
func (b *boundedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}
