package config

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// validSSHConfig returns a config with a complete sandbox.backend=ssh section.
func validSSHConfig() *Config {
	cfg := DefaultConfig()
	cfg.Sandbox.Backend = "ssh"
	cfg.Sandbox.SSH = SSHConfig{
		Host:       "10.0.0.5",
		Port:       2222,
		User:       "agent",
		KeyPath:    "/home/agent/.ssh/id_ed25519",
		KnownHosts: "/home/agent/.ssh/known_hosts",
	}
	return cfg
}

func TestValidateSSHBackend(t *testing.T) {
	if err := validSSHConfig().Validate(); err != nil {
		t.Fatalf("valid ssh config rejected: %v", err)
	}
	// Port 0 is defaulted (22) and must validate.
	cfg := validSSHConfig()
	cfg.Sandbox.SSH.Port = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("ssh config with the default port rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing host", func(c *Config) { c.Sandbox.SSH.Host = " " }, "sandbox.ssh.host is required"},
		{"host with space", func(c *Config) { c.Sandbox.SSH.Host = "bad host" }, "invalid sandbox.ssh.host"},
		{"host with option prefix", func(c *Config) { c.Sandbox.SSH.Host = "-oProxyCommand=evil" }, "invalid sandbox.ssh.host"},
		{"host with user@", func(c *Config) { c.Sandbox.SSH.Host = "u@h" }, "invalid sandbox.ssh.host"},
		{"missing user", func(c *Config) { c.Sandbox.SSH.User = "" }, "sandbox.ssh.user is required"},
		{"user with space", func(c *Config) { c.Sandbox.SSH.User = "a b" }, "invalid sandbox.ssh.user"},
		{"missing key_path", func(c *Config) { c.Sandbox.SSH.KeyPath = "" }, "sandbox.ssh.key_path is required"},
		{"missing known_hosts", func(c *Config) { c.Sandbox.SSH.KnownHosts = " " }, "sandbox.ssh.known_hosts is required"},
		{"invalid port", func(c *Config) { c.Sandbox.SSH.Port = 70000 }, "invalid sandbox.ssh.port"},
		{"negative port", func(c *Config) { c.Sandbox.SSH.Port = -1 }, "invalid sandbox.ssh.port"},
		{"workdir with newline", func(c *Config) { c.Sandbox.SSH.WorkDir = "/srv\r\nx" }, "must not contain NUL, CR or LF"},
		{"network off", func(c *Config) { c.Security.Network = "off" }, "cannot be combined with security.network=off"},
	}
	for _, tc := range cases {
		cfg := validSSHConfig()
		tc.mutate(cfg)
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%s: Validate = nil, want an error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not contain %q", tc.name, err, tc.want)
		}
	}

	// The opt-in is only meaningful under SSH.
	cfg = validSSHConfig()
	cfg.Sandbox.Backend = "docker"
	cfg.Sandbox.SSH.AllowUnconfinedFileTools = true
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "allow_unconfined_file_tools") {
		t.Fatalf("allow_unconfined_file_tools with docker = %v, want an error", err)
	}

	// An unknown backend names the valid values.
	cfg = DefaultConfig()
	cfg.Sandbox.Backend = "cloud"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "want local, docker or ssh") {
		t.Fatalf("unknown backend = %v, want the local/docker/ssh hint", err)
	}
}

func TestSSHConfigDefaultsAndTrimming(t *testing.T) {
	if got := DefaultConfig().Sandbox.SSH.Port; got != 22 {
		t.Fatalf("DefaultConfig SSH port = %d, want 22", got)
	}
	cfg := DefaultConfig()
	cfg.Sandbox.SSH.Port = 0
	cfg.Sandbox.SSH.Host = "  10.0.0.5  "
	cfg.Sandbox.SSH.User = " agent "
	cfg.Sandbox.SSH.KeyPath = " /keys/id "
	cfg.Sandbox.SSH.KnownHosts = " /keys/known_hosts "
	cfg.applyDefaults()
	if cfg.Sandbox.SSH.Port != 22 {
		t.Fatalf("applyDefaults SSH port = %d, want 22", cfg.Sandbox.SSH.Port)
	}
	if cfg.Sandbox.SSH.Host != "10.0.0.5" || cfg.Sandbox.SSH.User != "agent" ||
		cfg.Sandbox.SSH.KeyPath != "/keys/id" || cfg.Sandbox.SSH.KnownHosts != "/keys/known_hosts" {
		t.Fatalf("applyDefaults did not trim SSH fields: %+v", cfg.Sandbox.SSH)
	}
}

func TestSSHConfigYAMLRoundTrip(t *testing.T) {
	home := t.TempDir()
	writeConfigYAML(t, home, `provider: openai
model: gpt-4o
sandbox:
  backend: ssh
  ssh:
    host: 10.0.0.5
    port: 2222
    user: agent
    key_path: /keys/id_ed25519
    known_hosts: /keys/a:/keys/b
    workdir: /srv/app
    allow_unconfined_file_tools: true
`)
	cfg, _, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	ssh := cfg.Sandbox.SSH
	if ssh.Host != "10.0.0.5" || ssh.Port != 2222 || ssh.User != "agent" ||
		ssh.KeyPath != "/keys/id_ed25519" || ssh.KnownHosts != "/keys/a:/keys/b" ||
		ssh.WorkDir != "/srv/app" || !ssh.AllowUnconfinedFileTools {
		t.Fatalf("decoded ssh config = %+v", ssh)
	}

	// A misspelled key is rejected by the strict loader, not silently ignored.
	writeConfigYAML(t, home, "sandbox:\n  ssh:\n    hots: 10.0.0.5\n")
	if _, _, err := Load(home); err == nil {
		t.Fatal("strict loader accepted sandbox.ssh.hots")
	}
}

func TestSSHKeyPathRegisteredForRedaction(t *testing.T) {
	cfg := validSSHConfig()
	cfg.registerActiveSecrets()
	keyPath := cfg.Sandbox.SSH.KeyPath
	if redacted := redact.Redact("loading key " + keyPath); strings.Contains(redacted, keyPath) {
		t.Fatalf("SSH key path was not redacted: %q", redacted)
	}
}
