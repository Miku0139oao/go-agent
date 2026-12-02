package tools

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// maxSSHKeyBytes bounds the private key file read at startup.
const maxSSHKeyBytes = 1 << 20

// SSHSandboxConfig configures the SSH execution backend.
type SSHSandboxConfig struct {
	Host       string
	Port       int
	User       string
	KeyPath    string
	KnownHosts []string
	WorkDir    string
	Shell      string
}

// WithDefaults fills unset fields: port 22 and the standard sandbox shell.
func (c SSHSandboxConfig) WithDefaults() SSHSandboxConfig {
	if c.Port == 0 {
		c.Port = 22
	}
	if strings.TrimSpace(c.Shell) == "" {
		c.Shell = defaultSandboxShell
	}
	return c
}

// Validate rejects an unusable configuration. Host, user, key path and
// known_hosts are mandatory: host-key verification is the only trust anchor
// and there is no insecure fallback.
func (c SSHSandboxConfig) Validate() error {
	c = c.WithDefaults()
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("ssh sandbox: host is required")
	}
	if strings.ContainsAny(c.Host, " \t\r\n") || strings.HasPrefix(c.Host, "-") || strings.Contains(c.Host, "@") {
		return fmt.Errorf("ssh sandbox: invalid host %q", c.Host)
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("ssh sandbox: invalid port %d", c.Port)
	}
	if strings.TrimSpace(c.User) == "" {
		return errors.New("ssh sandbox: user is required")
	}
	if strings.ContainsAny(c.User, " \t\r\n") || strings.Contains(c.User, "@") {
		return fmt.Errorf("ssh sandbox: invalid user %q", c.User)
	}
	if strings.TrimSpace(c.KeyPath) == "" {
		return errors.New("ssh sandbox: key_path is required")
	}
	if len(c.KnownHosts) == 0 {
		return errors.New("ssh sandbox: known_hosts is required")
	}
	for _, file := range c.KnownHosts {
		if strings.TrimSpace(file) == "" {
			return errors.New("ssh sandbox: known_hosts entries must not be empty")
		}
	}
	if strings.ContainsAny(c.WorkDir, "\x00\r\n") {
		return errors.New("ssh sandbox: workdir must not contain NUL, CR or LF")
	}
	return nil
}

// SSHBackend executes commands on a remote host over SSH. Each command opens a
// fresh connection (no pooling, no password auth, no agent, no ControlMaster):
// simple and concurrency-safe at the cost of per-command connection latency.
//
// It does not see the host workspace: the local file tools are not routed
// through it (audit #9), process_manage is omitted whenever a backend is set,
// and run_go is unavailable because its script staging and loopback bridge are
// local-only.
type SSHBackend struct {
	config  SSHSandboxConfig
	signer  ssh.Signer
	hostKey ssh.HostKeyCallback
	addr    string
}

// NewSSHBackend validates cfg and loads the private key and known_hosts files.
// Every failure is a startup error (fail closed).
func NewSSHBackend(cfg SSHSandboxConfig) (*SSHBackend, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	keyPath := strings.TrimSpace(cfg.KeyPath)
	info, err := os.Stat(keyPath)
	if err != nil {
		return nil, fmt.Errorf("ssh sandbox: private key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("ssh sandbox: private key %s is not a regular file", keyPath)
	}
	// Windows mode bits are synthetic, so only POSIX systems enforce the
	// owner-only permission; elsewhere the file ACLs govern.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("ssh sandbox: private key %s must not be accessible by group or others (chmod 600)", keyPath)
	}
	if info.Size() > maxSSHKeyBytes {
		return nil, fmt.Errorf("ssh sandbox: private key %s exceeds %d bytes", keyPath, maxSSHKeyBytes)
	}
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("ssh sandbox: private key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, fmt.Errorf("ssh sandbox: private key %s is encrypted; use an unencrypted key (passphrase and agent support are not available)", keyPath)
		}
		return nil, fmt.Errorf("ssh sandbox: parse private key %s: %w", keyPath, err)
	}
	hostKey, err := knownhosts.New(cfg.KnownHosts...)
	if err != nil {
		return nil, fmt.Errorf("ssh sandbox: known_hosts: %w", err)
	}
	return &SSHBackend{
		config:  cfg,
		signer:  signer,
		hostKey: hostKey,
		addr:    net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
	}, nil
}

// Name implements ExecBackend.
func (b *SSHBackend) Name() string { return BackendSSH }

// HostsWorkspace implements HostWorkspaceBackend: commands run on the remote
// host, not over the local workspace the file tools read.
func (b *SSHBackend) HostsWorkspace() bool { return false }

// remoteCommand renders the command sent over the session:
//
//	cd <workdir> && exec <shell> -c <command>
//
// The workdir prefix is omitted when sandbox.ssh.workdir is empty (login
// home). ExecRequest.WorkingDir is deliberately ignored: a local path has no
// meaning on the remote host.
func (b *SSHBackend) remoteCommand(command string) string {
	cmd := "exec " + b.config.Shell + " -c " + quoteShellArg(command)
	if wd := strings.TrimSpace(b.config.WorkDir); wd != "" {
		return "cd " + quoteShellArg(wd) + " && " + cmd
	}
	return cmd
}

// Execute implements ExecBackend. A non-zero remote exit code is reported in
// ExecResult.ExitCode with a nil error; the error return is reserved for setup
// failures, timeouts and cancellation, matching DockerBackend.Execute.
func (b *SSHBackend) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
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
	start := time.Now()

	// Bound the whole setup (dial, handshake, channel open, exec request).
	// x/crypto/ssh is not context-aware, so the connection deadline is what
	// aborts those round-trips: without it a server that completes the
	// handshake but stalls the channel-open or exec request would hang the
	// tool past its timeout. The deadline is cleared once the command runs;
	// the watcher below owns cancellation from then on.
	conn, err := (&net.Dialer{}).DialContext(runCtx, "tcp", b.addr)
	if err != nil {
		return b.earlyResult(ctx, runCtx, start, timeout, err, "")
	}
	if deadline, ok := runCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, b.addr, &ssh.ClientConfig{
		User:            b.config.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(b.signer)},
		HostKeyCallback: b.hostKey,
		Timeout:         timeout,
	})
	if err != nil {
		_ = conn.Close()
		return b.earlyResult(ctx, runCtx, start, timeout, err, "")
	}
	client := ssh.NewClient(sshConn, chans, reqs)
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return b.earlyResult(ctx, runCtx, start, timeout, err, "")
	}
	defer sess.Close()
	out := newBoundedBuffer(maxSandboxOutput)
	sess.Stdin = nil
	sess.Stdout = out
	sess.Stderr = out
	if err := sess.Start(b.remoteCommand(req.Command)); err != nil {
		return b.earlyResult(ctx, runCtx, start, timeout, err, out.String())
	}
	// The command is running: the connection deadline must not cut its output
	// stream; the timeout is enforced by the kill path below.
	_ = conn.SetDeadline(time.Time{})

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	var runErr error
	var timedOut, canceled bool
	select {
	case runErr = <-done:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		canceled = errors.Is(runCtx.Err(), context.Canceled)
		// Best effort: signal and close so the remote process is asked to
		// stop. Unlike Docker there is no guaranteed orphan kill; closing the
		// connection is the hard stop.
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		_ = client.Close()
		select {
		case runErr = <-done:
		case <-time.After(sandboxKillGrace):
			runErr = errors.New("ssh session did not exit after kill")
		}
	}
	duration := time.Since(start)

	exitCode := 0
	var exitErr *ssh.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitStatus()
		if exitCode < 0 {
			exitCode = -1
		}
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
		return result, fmt.Errorf("ssh sandbox: command timed out after %s", timeout)
	}
	if canceled {
		if ctx.Err() != nil {
			return result, fmt.Errorf("ssh sandbox: command canceled: %w", ctx.Err())
		}
		return result, fmt.Errorf("ssh sandbox: command aborted: %w", runCtx.Err())
	}
	if exitCode == -1 && runErr != nil {
		return result, fmt.Errorf("ssh sandbox: %w", runErr)
	}
	return result, nil
}

// earlyResult maps a setup-phase failure to the same result/error shape as a
// running-command timeout or cancellation, so TerminalTool and RunGoTool
// formatting behave identically on every backend.
func (b *SSHBackend) earlyResult(ctx, runCtx context.Context, start time.Time, timeout time.Duration, err error, output string) (ExecResult, error) {
	result := ExecResult{Output: output, ExitCode: -1, Duration: time.Since(start)}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
		return result, fmt.Errorf("ssh sandbox: command timed out after %s", timeout)
	}
	if runCtx.Err() != nil {
		if ctx.Err() != nil {
			return result, fmt.Errorf("ssh sandbox: command canceled: %w", ctx.Err())
		}
		return result, fmt.Errorf("ssh sandbox: command aborted: %w", runCtx.Err())
	}
	return result, fmt.Errorf("ssh sandbox: %w", err)
}
