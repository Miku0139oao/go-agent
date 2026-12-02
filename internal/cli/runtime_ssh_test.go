package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// writeSSHTestFiles writes an unencrypted ed25519 key and a known_hosts file,
// returning their paths in a form safe to embed in YAML.
func writeSSHTestFiles(t *testing.T) (keyPath, knownPath string) {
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
		t.Fatalf("marshal key: %v", err)
	}
	dir := t.TempDir()
	keyPath = filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	knownPath = filepath.Join(dir, "known_hosts")
	line := knownhosts.Line([]string{"10.0.0.5"}, signer.PublicKey())
	if err := os.WriteFile(knownPath, []byte(line+"\n"), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return filepath.ToSlash(keyPath), filepath.ToSlash(knownPath)
}

func TestBuildExecBackendSSH(t *testing.T) {
	keyPath, knownPath := writeSSHTestFiles(t)
	cfg := config.DefaultConfig()
	cfg.Sandbox.Backend = "ssh"
	cfg.Sandbox.SSH = config.SSHConfig{
		Host:       "10.0.0.5",
		Port:       2222,
		User:       "agent",
		KeyPath:    keyPath,
		KnownHosts: knownPath,
	}
	backend, err := buildExecBackend(cfg)
	if err != nil {
		t.Fatalf("buildExecBackend: %v", err)
	}
	if backend == nil || backend.Name() != tools.BackendSSH {
		t.Fatalf("backend = %v, want the ssh backend", backend)
	}

	// The local backend stays nil.
	cfg.Sandbox.Backend = "local"
	if backend, err := buildExecBackend(cfg); backend != nil || err != nil {
		t.Fatalf("local backend = %v, %v", backend, err)
	}

	// A bad key path is a startup error naming the backend.
	cfg.Sandbox.Backend = "ssh"
	cfg.Sandbox.SSH.KeyPath = filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))
	if _, err := buildExecBackend(cfg); err == nil || !strings.Contains(err.Error(), "ssh backend") {
		t.Fatalf("missing key = %v, want an ssh backend error", err)
	}
}

func TestSplitPathList(t *testing.T) {
	sep := string(os.PathListSeparator)
	got := splitPathList(" /a" + sep + sep + "/b " + sep)
	want := []string{"/a", "/b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("splitPathList = %v, want %v", got, want)
	}
	if got := splitPathList("   "); got != nil {
		t.Fatalf("splitPathList(blank) = %v, want nil", got)
	}
}

// TestLoadRuntimeSSHWarning pins the honest startup warning: terminal runs on
// the remote host, the local file tools are gone by default (audit #9), and
// the opt-in says plainly that they are NOT the remote files.
func TestLoadRuntimeSSHWarning(t *testing.T) {
	keyPath, knownPath := writeSSHTestFiles(t)
	writeHome := func(extra string) string {
		home := t.TempDir()
		body := `provider: openai
model: gpt-4o
sandbox:
  backend: ssh
  ssh:
    host: 10.0.0.5
    port: 2222
    user: agent
    key_path: ` + keyPath + `
    known_hosts: ` + knownPath + "\n" + extra
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return home
	}

	rt, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: writeHome(""), SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	if rt.ExecBackend == nil || rt.ExecBackend.Name() != tools.BackendSSH {
		t.Fatalf("ExecBackend = %v, want the ssh backend", rt.ExecBackend)
	}
	warnings := strings.Join(rt.WarningsSnapshot(), "\n")
	if !strings.Contains(warnings, "terminal commands run on 10.0.0.5") {
		t.Fatalf("warnings do not name the remote host:\n%s", warnings)
	}
	if !strings.Contains(warnings, "disabled until file I/O runs through the backend (audit #9)") {
		t.Fatalf("warnings do not explain the disabled file tools:\n%s", warnings)
	}
	_ = rt.Close()

	rt, err = LoadRuntime(context.Background(), RuntimeOptions{HomeDir: writeHome("    allow_unconfined_file_tools: true\n"), SkipMCP: true})
	if err != nil {
		t.Fatalf("LoadRuntime with the opt-in: %v", err)
	}
	defer func() { _ = rt.Close() }()
	warnings = strings.Join(rt.WarningsSnapshot(), "\n")
	if !strings.Contains(warnings, "NOT the remote files") {
		t.Fatalf("opt-in warning does not say the file tools are local, not remote:\n%s", warnings)
	}
	if !strings.Contains(warnings, "not a confinement boundary") {
		t.Fatalf("opt-in warning does not disclaim confinement:\n%s", warnings)
	}
}
