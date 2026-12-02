package tools

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// genSSHKeyPair returns an ed25519 signer and its OpenSSH PEM encoding.
func genSSHKeyPair(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return signer, pem.EncodeToMemory(block)
}

// sshTestServer is an in-process SSH server over 127.0.0.1 so the backend is
// exercised against x/crypto's real client stack (handshake, host-key
// verification, channel and request handling).
//
// A nil handler stalls every exec request without replying, simulating a
// server that completes the handshake and then hangs.
type sshTestServer struct {
	addr    string
	ln      net.Listener
	cfg     *ssh.ServerConfig
	handler func(srv *sshTestServer, cmd string, ch ssh.Channel) uint32

	// killed is closed when the client sends any signal (the backend's kill
	// path). done is closed at cleanup. Handlers that must keep running use
	// these to block deterministically.
	killed   chan struct{}
	killOnce sync.Once
	done     chan struct{}
	doneOnce sync.Once

	mu       sync.Mutex
	conns    []net.Conn
	commands []string
	signals  []string
	wg       sync.WaitGroup
}

func startSSHTestServer(t *testing.T, hostSigner ssh.Signer, clientPub ssh.PublicKey, handler func(*sshTestServer, string, ssh.Channel) uint32) *sshTestServer {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), clientPub.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("ssh test server: unexpected client key")
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &sshTestServer{
		addr:    ln.Addr().String(),
		ln:      ln,
		cfg:     cfg,
		handler: handler,
		killed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	t.Cleanup(func() {
		srv.doneOnce.Do(func() { close(srv.done) })
		_ = ln.Close()
		srv.mu.Lock()
		for _, c := range srv.conns {
			_ = c.Close()
		}
		srv.mu.Unlock()
		srv.wg.Wait()
	})
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns = append(srv.conns, conn)
			srv.mu.Unlock()
			srv.wg.Add(1)
			go func() {
				defer srv.wg.Done()
				srv.serveConn(conn)
			}()
		}
	}()
	return srv
}

func (s *sshTestServer) serveConn(conn net.Conn) {
	serverConn, chans, reqs, err := ssh.NewServerConn(conn, s.cfg)
	if err != nil {
		return
	}
	defer serverConn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session channels")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer ch.Close()
			s.serveChannel(ch, chReqs)
		}()
	}
}

func (s *sshTestServer) serveChannel(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		switch req.Type {
		case "exec":
			var payload struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			if s.handler == nil {
				continue // stall: never reply, like a wedged sshd
			}
			_ = req.Reply(true, nil)
			s.mu.Lock()
			s.commands = append(s.commands, payload.Command)
			s.mu.Unlock()
			go func() {
				status := s.handler(s, payload.Command, ch)
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				_ = ch.Close()
			}()
		case "signal":
			var payload struct{ Signal string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			s.mu.Lock()
			s.signals = append(s.signals, payload.Signal)
			s.mu.Unlock()
			s.killOnce.Do(func() { close(s.killed) })
			// Mimic sshd tearing the channel down when the process is killed.
			_ = ch.Close()
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func (s *sshTestServer) commandSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// waitForSignal polls briefly for the client's kill signal. Session.Signal
// sends without a reply, so delivery races with the client closing the
// connection; the signal packet is always written before the close.
func (s *sshTestServer) waitForSignal(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, sig := range s.signals {
			if sig == want {
				s.mu.Unlock()
				return
			}
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server never received signal %q (got %v)", want, s.signals)
}

// newTestSSHBackend writes the client key and known_hosts files and builds a
// backend pointed at srv. knownHostKey may differ from srv's real host key to
// exercise the mismatch path.
func newTestSSHBackend(t *testing.T, srv *sshTestServer, clientPEM []byte, knownHostKey ssh.PublicKey, mutate func(*SSHSandboxConfig)) *SSHBackend {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, clientPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	knownPath := filepath.Join(dir, "known_hosts")
	line := knownhosts.Line([]string{srv.addr}, knownHostKey)
	if err := os.WriteFile(knownPath, []byte(line+"\n"), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	host, portStr, err := net.SplitHostPort(srv.addr)
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	cfg := SSHSandboxConfig{
		Host:       host,
		Port:       port,
		User:       "tester",
		KeyPath:    keyPath,
		KnownHosts: []string{knownPath},
		Shell:      "sh",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	backend, err := NewSSHBackend(cfg)
	if err != nil {
		t.Fatalf("NewSSHBackend: %v", err)
	}
	return backend
}

func TestSSHBackendExecuteSuccess(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, ch ssh.Channel) uint32 {
		_, _ = io.WriteString(ch, "hello out\n")
		_, _ = ch.Stderr().Write([]byte("hello err\n"))
		return 0
	})
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	res, err := backend.Execute(context.Background(), ExecRequest{
		Command: "echo hi",
		// A local working directory must be ignored: it has no meaning on the
		// remote host, and the remote command must not mention it.
		WorkingDir: `C:\local\workspace`,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if res.TimedOut {
		t.Fatal("TimedOut = true")
	}
	if !strings.Contains(res.Output, "hello out") || !strings.Contains(res.Output, "hello err") {
		t.Fatalf("Output %q does not combine stdout and stderr", res.Output)
	}
	cmds := srv.commandSnapshot()
	if len(cmds) != 1 {
		t.Fatalf("server saw %d exec requests, want 1: %v", len(cmds), cmds)
	}
	if want := "exec sh -c 'echo hi'"; cmds[0] != want {
		t.Fatalf("remote command = %q, want %q", cmds[0], want)
	}
	if strings.Contains(cmds[0], "local") {
		t.Fatalf("remote command leaked the local WorkingDir: %q", cmds[0])
	}
}

func TestSSHBackendWorkDirQuoting(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, _ ssh.Channel) uint32 { return 0 })
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), func(cfg *SSHSandboxConfig) {
		cfg.WorkDir = `/srv/app dir'x`
	})

	if _, err := backend.Execute(context.Background(), ExecRequest{Command: "pwd", Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	cmds := srv.commandSnapshot()
	if len(cmds) != 1 {
		t.Fatalf("server saw %d exec requests", len(cmds))
	}
	want := "cd '/srv/app dir'\\''x' && exec sh -c 'pwd'"
	if cmds[0] != want {
		t.Fatalf("remote command = %q, want %q", cmds[0], want)
	}
}

func TestSSHBackendNonZeroExit(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, ch ssh.Channel) uint32 {
		_, _ = io.WriteString(ch, "boom\n")
		return 3
	})
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	res, err := backend.Execute(context.Background(), ExecRequest{Command: "false", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("Execute with a non-zero remote exit = %v, want nil error", err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("ExitCode = %d, want 3", res.ExitCode)
	}
	if !strings.Contains(res.Output, "boom") {
		t.Fatalf("Output = %q, want the remote output", res.Output)
	}
}

func TestSSHBackendHostKeyMismatch(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	otherSigner, _ := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, _ ssh.Channel) uint32 { return 0 })
	// known_hosts pins a different host key than the one the server presents.
	backend := newTestSSHBackend(t, srv, clientPEM, otherSigner.PublicKey(), nil)

	res, err := backend.Execute(context.Background(), ExecRequest{Command: "echo hi", Timeout: 5 * time.Second})
	if err == nil {
		t.Fatalf("Execute with a mismatched host key = nil error, result %+v", res)
	}
	if res.ExitCode != -1 {
		t.Fatalf("ExitCode = %d, want -1", res.ExitCode)
	}
	if cmds := srv.commandSnapshot(); len(cmds) != 0 {
		t.Fatalf("server ran a command despite the host-key mismatch: %v", cmds)
	}
}

func TestSSHBackendHashedKnownHosts(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, _ ssh.Channel) uint32 { return 0 })

	// Hashed known_hosts entries (the usual defense for a readable file) must
	// verify exactly like plain ones.
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, clientPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	knownPath := filepath.Join(dir, "known_hosts")
	line := knownhosts.HashHostname(knownhosts.Normalize(srv.addr)) + " " + string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))
	if err := os.WriteFile(knownPath, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	backend, err := NewSSHBackend(SSHSandboxConfig{
		Host: host, Port: port, User: "tester",
		KeyPath: keyPath, KnownHosts: []string{knownPath}, Shell: "sh",
	})
	if err != nil {
		t.Fatalf("NewSSHBackend: %v", err)
	}
	if _, err := backend.Execute(context.Background(), ExecRequest{Command: "true", Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("Execute with a hashed known_hosts entry: %v", err)
	}
}

func TestSSHBackendTimeoutKillsRemote(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	started := make(chan struct{})
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(s *sshTestServer, _ string, _ ssh.Channel) uint32 {
		close(started)
		// Block until the client kills the session (or the test cleans up).
		select {
		case <-s.killed:
		case <-s.done:
		}
		return 0
	})
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	start := time.Now()
	res, err := backend.Execute(context.Background(), ExecRequest{Command: "sleep 100", Timeout: 200 * time.Millisecond})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Execute = %v, want a timeout error", err)
	}
	if !res.TimedOut {
		t.Fatalf("TimedOut = false, result %+v", res)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("timeout took %s; the kill path did not run promptly", elapsed)
	}
	select {
	case <-started:
	default:
		t.Fatal("the remote command never started")
	}
	srv.waitForSignal(t, "KILL")
}

// TestSSHBackendTimeoutDuringSetup pins the M4 fix: a server that completes
// the handshake but never answers the exec request must not hang the tool
// past its timeout. The connection deadline arms through Start and is cleared
// only once the command is running.
func TestSSHBackendTimeoutDuringSetup(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), nil) // nil handler stalls exec
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	start := time.Now()
	res, err := backend.Execute(context.Background(), ExecRequest{Command: "echo hi", Timeout: 200 * time.Millisecond})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Execute against a stalled server = %v, want a timeout error", err)
	}
	if !res.TimedOut {
		t.Fatalf("TimedOut = false, result %+v", res)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("stalled setup took %s; the connection deadline did not bound Start", elapsed)
	}
}

func TestSSHBackendCancel(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	started := make(chan struct{})
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(s *sshTestServer, _ string, _ ssh.Channel) uint32 {
		close(started)
		select {
		case <-s.killed:
		case <-s.done:
		}
		return 0
	})
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		res ExecResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := backend.Execute(ctx, ExecRequest{Command: "sleep 100", Timeout: 30 * time.Second})
		done <- outcome{res, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("remote command never started")
	}
	cancel()

	select {
	case got := <-done:
		if got.err == nil || !strings.Contains(got.err.Error(), "canceled") {
			t.Fatalf("Execute after cancel = %v, want a cancellation error", got.err)
		}
		if got.res.TimedOut {
			t.Fatal("TimedOut = true for a user cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancellation")
	}
}

func TestSSHBackendTruncatesLargeOutput(t *testing.T) {
	hostSigner, _ := genSSHKeyPair(t)
	clientSigner, clientPEM := genSSHKeyPair(t)
	srv := startSSHTestServer(t, hostSigner, clientSigner.PublicKey(), func(_ *sshTestServer, _ string, ch ssh.Channel) uint32 {
		_, _ = io.WriteString(ch, "BEGIN\n")
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for i := 0; i < 9; i++ {
			if _, err := ch.Write(chunk); err != nil {
				return 1
			}
		}
		_, _ = io.WriteString(ch, "END\n")
		return 0
	})
	backend := newTestSSHBackend(t, srv, clientPEM, hostSigner.PublicKey(), nil)

	res, err := backend.Execute(context.Background(), ExecRequest{Command: "cat big", Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res.Output, "BEGIN") || !strings.Contains(res.Output, "END") {
		t.Fatal("bounded output lost the head or the tail")
	}
	if !strings.Contains(res.Output, "[truncated") {
		t.Fatal("bounded output has no truncation marker")
	}
	if len(res.Output) > maxSandboxOutput+128 {
		t.Fatalf("Output is %d bytes, over the %d cap plus marker", len(res.Output), maxSandboxOutput)
	}
}

func TestSSHSandboxConfigValidate(t *testing.T) {
	base := SSHSandboxConfig{
		Host:       "10.0.0.5",
		User:       "agent",
		KeyPath:    "/keys/id_ed25519",
		KnownHosts: []string{"/keys/known_hosts"},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*SSHSandboxConfig)
		want   string
	}{
		{"missing host", func(c *SSHSandboxConfig) { c.Host = " " }, "host is required"},
		{"host with space", func(c *SSHSandboxConfig) { c.Host = "bad host" }, "invalid host"},
		{"host with option prefix", func(c *SSHSandboxConfig) { c.Host = "-oProxyCommand=evil" }, "invalid host"},
		{"host with user@", func(c *SSHSandboxConfig) { c.Host = "user@host" }, "invalid host"},
		{"invalid port", func(c *SSHSandboxConfig) { c.Port = -1 }, "invalid port"},
		{"port too large", func(c *SSHSandboxConfig) { c.Port = 70000 }, "invalid port"},
		{"missing user", func(c *SSHSandboxConfig) { c.User = "" }, "user is required"},
		{"user with space", func(c *SSHSandboxConfig) { c.User = "a b" }, "invalid user"},
		{"user with @", func(c *SSHSandboxConfig) { c.User = "a@b" }, "invalid user"},
		{"missing key", func(c *SSHSandboxConfig) { c.KeyPath = "" }, "key_path is required"},
		{"missing known_hosts", func(c *SSHSandboxConfig) { c.KnownHosts = nil }, "known_hosts is required"},
		{"empty known_hosts entry", func(c *SSHSandboxConfig) { c.KnownHosts = []string{" "} }, "must not be empty"},
		{"workdir with newline", func(c *SSHSandboxConfig) { c.WorkDir = "/srv\nrm -rf /" }, "must not contain NUL, CR or LF"},
	}
	for _, tc := range cases {
		cfg := base
		tc.mutate(&cfg)
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: Validate = nil, want an error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not contain %q", tc.name, err, tc.want)
		}
	}
}

func writeSSHKeyFile(t *testing.T, pemBytes []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pemBytes, mode); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return path
}

func TestNewSSHBackendKeyFailures(t *testing.T) {
	_, pemBytes := genSSHKeyPair(t)
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	base := SSHSandboxConfig{Host: "10.0.0.5", User: "agent", KnownHosts: []string{known}}

	// A missing key file is a startup error.
	cfg := base
	cfg.KeyPath = filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := NewSSHBackend(cfg); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("missing key = %v, want a private key error", err)
	}

	// A group/other-readable key is refused on POSIX systems.
	if runtime.GOOS != "windows" {
		cfg = base
		cfg.KeyPath = writeSSHKeyFile(t, pemBytes, 0o644)
		if _, err := NewSSHBackend(cfg); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("0644 key = %v, want a permission error", err)
		}
	}

	// An encrypted key has no passphrase channel: fail with a clear message.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	cfg = base
	cfg.KeyPath = writeSSHKeyFile(t, pem.EncodeToMemory(block), 0o600)
	if _, err := NewSSHBackend(cfg); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("encrypted key = %v, want an encrypted-key error", err)
	}

	// A missing known_hosts file fails closed.
	cfg = base
	cfg.KeyPath = writeSSHKeyFile(t, pemBytes, 0o600)
	cfg.KnownHosts = []string{filepath.Join(t.TempDir(), "nope")}
	if _, err := NewSSHBackend(cfg); err == nil || !strings.Contains(err.Error(), "known_hosts") {
		t.Fatalf("missing known_hosts = %v, want a known_hosts error", err)
	}
}

// remoteOnlyBackend simulates an execution backend that does not see the host
// workspace (the SSH shape).
type remoteOnlyBackend struct{}

func (remoteOnlyBackend) Name() string { return "remote-only" }
func (remoteOnlyBackend) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	return ExecResult{}, nil
}
func (remoteOnlyBackend) HostsWorkspace() bool { return false }

func TestTerminalRejectsWorkingDirOnRemoteBackend(t *testing.T) {
	tool := NewTerminalTool(t.TempDir(), NewCommandGuard(ApprovalYOLO, nil))
	tool.SetBackend(remoteOnlyBackend{})
	args, _ := json.Marshal(map[string]string{"command": "echo hi", "working_dir": "/srv/app"})
	_, err := tool.Execute(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "working_dir") {
		t.Fatalf("terminal with working_dir on a remote backend = %v, want a working_dir error", err)
	}
	// Without working_dir the same command is allowed to reach the backend.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"echo hi"}`)); err != nil {
		t.Fatalf("terminal without working_dir on a remote backend: %v", err)
	}
	// The model-facing text must not claim local execution on a remote backend.
	if desc := tool.Description(); !strings.Contains(desc, "remote") || !strings.Contains(desc, "refused") {
		t.Fatalf("remote terminal description = %q", desc)
	}
}

func TestVisionConfinedRejectsOutsidePath(t *testing.T) {
	workDir := t.TempDir()
	outside := t.TempDir()
	imagePath := filepath.Join(outside, "chart.png")
	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("body")...)
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewVisionTool(workDir, func(context.Context, VisionRequest) (string, error) { return "ok", nil })
	tool.SetConfined(true)
	args, _ := json.Marshal(map[string]string{"image": imagePath})
	if _, err := tool.Execute(context.Background(), args); err == nil || !strings.Contains(err.Error(), "escapes sandbox workspace") {
		t.Fatalf("confined vision on an outside path = %v, want a workspace error", err)
	}
	// Without confinement (local backend), the same path is readable.
	tool.SetConfined(false)
	if _, err := tool.Execute(context.Background(), args); err != nil {
		t.Fatalf("unconfined vision: %v", err)
	}
}
