package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Environment variables used to turn the test binary into a fake docker CLI.
// TestMain intercepts invocations before flag parsing so no real Docker daemon
// (or container runtime) is ever needed, on any platform.
const (
	sandboxHelperEnv = "GO_AGENT_SANDBOX_HELPER"
	sandboxModeEnv   = "GO_AGENT_SANDBOX_MODE"
	sandboxRMLogEnv  = "GO_AGENT_SANDBOX_RM_LOG"
)

func TestMain(m *testing.M) {
	if os.Getenv(sandboxHelperEnv) == "1" {
		os.Exit(runSandboxHelperProcess())
	}
	os.Exit(m.Run())
}

// runSandboxHelperProcess emulates the docker CLI. The backend always invokes
// it with "run ..." for execution and "rm -f <name>" for orphan cleanup.
func runSandboxHelperProcess() int {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "rm" {
		if path := os.Getenv(sandboxRMLogEnv); path != "" {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = fmt.Fprintln(f, strings.Join(args, " "))
				_ = f.Close()
			}
		}
		return 0
	}
	switch os.Getenv(sandboxModeEnv) {
	case "fail":
		fmt.Fprintln(os.Stdout, "helper-stdout")
		fmt.Fprintln(os.Stderr, "helper-stderr")
		return 42
	case "sleep":
		fmt.Fprintln(os.Stdout, "helper-started")
		time.Sleep(60 * time.Second)
		return 0
	default:
		fmt.Fprintln(os.Stdout, "helper-stdout")
		fmt.Fprintln(os.Stderr, "helper-stderr")
		return 0
	}
}

// TestHelperProcess is the canonical self-exec helper anchor. Real helper
// invocations never reach it: TestMain exits before running any test. It is
// kept so the helper pattern is discoverable by name.
func TestHelperProcess(t *testing.T) {
	if os.Getenv(sandboxHelperEnv) != "1" {
		t.Skip("only meaningful when re-executed as the fake docker binary")
	}
}

// testHelperBinary returns the current test executable, used as DockerBinary.
func testHelperBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func containsArg(args []string, want string) bool {
	return slices.Contains(args, want)
}

func containsPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func argIndex(args []string, want string) int {
	return slices.Index(args, want)
}

// ---------------------------------------------------------------------------
// configuration
// ---------------------------------------------------------------------------

func TestDockerSandboxConfigDefaults(t *testing.T) {
	cfg := DockerSandboxConfig{}.WithDefaults()

	if cfg.Image != "alpine:3.20" {
		t.Errorf("Image = %q, want alpine:3.20", cfg.Image)
	}
	if cfg.Network != "none" {
		t.Errorf("Network = %q, want none", cfg.Network)
	}
	if cfg.MountWorkDir == nil || !*cfg.MountWorkDir {
		t.Errorf("MountWorkDir = %v, want true", cfg.MountWorkDir)
	}
	if cfg.ReadOnlyRoot == nil || !*cfg.ReadOnlyRoot {
		t.Errorf("ReadOnlyRoot = %v, want true", cfg.ReadOnlyRoot)
	}
	if cfg.MemoryLimit != "512m" {
		t.Errorf("MemoryLimit = %q, want 512m", cfg.MemoryLimit)
	}
	if cfg.CPULimit != "1.0" {
		t.Errorf("CPULimit = %q, want 1.0", cfg.CPULimit)
	}
	if cfg.PIDsLimit != 128 {
		t.Errorf("PIDsLimit = %d, want 128", cfg.PIDsLimit)
	}
	if cfg.Shell != "sh" {
		t.Errorf("Shell = %q, want sh", cfg.Shell)
	}
	if cfg.DockerBinary != "docker" {
		t.Errorf("DockerBinary = %q, want docker", cfg.DockerBinary)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("defaulted config should validate: %v", err)
	}
}

func TestDockerSandboxConfigWithDefaultsPreservesOverrides(t *testing.T) {
	no := false
	extra := []string{"--env", "A=1"}
	cfg := DockerSandboxConfig{
		Image:        "ubuntu:24.04",
		Network:      "bridge",
		MountWorkDir: &no,
		ReadOnlyRoot: &no,
		MemoryLimit:  "1g",
		CPULimit:     "0.5",
		PIDsLimit:    64,
		Shell:        "bash",
		ExtraArgs:    extra,
		DockerBinary: "docker-test",
	}.WithDefaults()

	if cfg.Image != "ubuntu:24.04" || cfg.Network != "bridge" ||
		cfg.MemoryLimit != "1g" || cfg.CPULimit != "0.5" ||
		cfg.PIDsLimit != 64 || cfg.Shell != "bash" || cfg.DockerBinary != "docker-test" {
		t.Fatalf("overrides not preserved: %+v", cfg)
	}
	if *cfg.MountWorkDir || *cfg.ReadOnlyRoot {
		t.Fatalf("false overrides not preserved: mount=%v readOnly=%v", *cfg.MountWorkDir, *cfg.ReadOnlyRoot)
	}
	extra[1] = "B=2"
	if cfg.ExtraArgs[1] != "A=1" {
		t.Fatalf("WithDefaults aliased caller slice: %v", cfg.ExtraArgs)
	}
}

func TestDockerSandboxConfigValidate(t *testing.T) {
	valid := DockerSandboxConfig{Image: "alpine:3.20"}.WithDefaults()
	if err := valid.Validate(); err != nil {
		t.Fatalf("defaults should validate: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*DockerSandboxConfig)
		wantErr bool
	}{
		{"empty image", func(c *DockerSandboxConfig) { c.Image = "" }, true},
		{"whitespace image", func(c *DockerSandboxConfig) { c.Image = "alpine 3.20" }, true},
		{"negative pids", func(c *DockerSandboxConfig) { c.PIDsLimit = -1 }, true},
		{"zero pids ok", func(c *DockerSandboxConfig) { c.PIDsLimit = 0 }, false},
		{"good memory 1g", func(c *DockerSandboxConfig) { c.MemoryLimit = "1g" }, false},
		{"good memory 256MiB", func(c *DockerSandboxConfig) { c.MemoryLimit = "256MiB" }, false},
		{"bad memory", func(c *DockerSandboxConfig) { c.MemoryLimit = "lots" }, true},
		{"negative memory", func(c *DockerSandboxConfig) { c.MemoryLimit = "-512m" }, true},
		{"good cpu", func(c *DockerSandboxConfig) { c.CPULimit = "2.5" }, false},
		{"zero cpu", func(c *DockerSandboxConfig) { c.CPULimit = "0" }, true},
		{"negative cpu", func(c *DockerSandboxConfig) { c.CPULimit = "-1.0" }, true},
		{"garbage cpu", func(c *DockerSandboxConfig) { c.CPULimit = "fast" }, true},
		{"image leading dash", func(c *DockerSandboxConfig) { c.Image = "-alpine" }, true},
		{"network host rejected", func(c *DockerSandboxConfig) { c.Network = "host" }, true},
		{"privileged", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--privileged"} }, true},
		{"privileged true", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--privileged=true"} }, true},
		{"privileged false ok", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--privileged=false"} }, false},
		{"pid host", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--pid=host"} }, true},
		{"pid host split", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--pid", "host"} }, true},
		{"pid container blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--pid=container:other"} }, true},
		{"cap add blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--cap-add=SYS_ADMIN"} }, true},
		{"volume bind blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-v", "/:/host"} }, true},
		{"mount blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--mount", "type=bind,source=/,target=/host"} }, true},
		{"security opt blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--security-opt=seccomp=unconfined"} }, true},
		{"network flag blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--network=host"} }, true},
		{"sticky volume blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-v/:/host"} }, true},
		{"shorthand user blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-u0"} }, true},
		{"cluster volume blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-ditv/:/host"} }, true},
		{"volumes from blocked", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--volumes-from", "other"} }, true},
		{"extra env ok", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"--env", "FOO=bar"} }, false},
		{"sticky env ok", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-eFOO=bar"} }, false},
		{"sticky port ok", func(c *DockerSandboxConfig) { c.ExtraArgs = []string{"-p8080:80"} }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			cfg.ExtraArgs = nil
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("Validate() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// argument construction
// ---------------------------------------------------------------------------

func TestDockerBackendName(t *testing.T) {
	if got := NewDockerBackend(DockerSandboxConfig{}).Name(); got != BackendDocker {
		t.Fatalf("Name() = %q, want %q", got, BackendDocker)
	}
	var _ ExecBackend = NewDockerBackend(DockerSandboxConfig{})
}

func TestDockerBackendBuildRunArgs(t *testing.T) {
	workDir := t.TempDir()
	backend := NewDockerBackend(DockerSandboxConfig{})
	args, err := backend.BuildRunArgs("go-agent-sbx-test", ExecRequest{
		Command:    "echo hi",
		WorkingDir: workDir,
	})
	if err != nil {
		t.Fatalf("BuildRunArgs: %v", err)
	}

	prefix := []string{"run", "--rm", "--init", "--name", "go-agent-sbx-test"}
	if len(args) < len(prefix) || !slices.Equal(args[:len(prefix)], prefix) {
		t.Fatalf("args do not start with %v: %v", prefix, args)
	}
	for _, want := range []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network=none",
		"--memory=512m",
		"--cpus=1.0",
		"--pids-limit=128",
		"--read-only",
	} {
		if !containsArg(args, want) {
			t.Errorf("missing %q in %v", want, args)
		}
	}
	if !containsPair(args, "--tmpfs", "/tmp:rw,noexec,nosuid,size=128m") {
		t.Errorf("missing read-only tmpfs in %v", args)
	}

	abs, err := filepath.Abs(workDir)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	wantMount := "type=bind,source=" + abs + ",target=/workspace"
	if !containsPair(args, "--mount", wantMount) {
		t.Errorf("missing workspace mount %q in %v", wantMount, args)
	}
	if !containsPair(args, "-w", "/workspace") {
		t.Errorf("missing working dir in %v", args)
	}

	tail := []string{"alpine:3.20", "sh", "-c", "echo hi"}
	if len(args) < len(tail) || !slices.Equal(args[len(args)-len(tail):], tail) {
		t.Fatalf("args do not end with %v: %v", tail, args)
	}
}

func TestDockerBackendBuildRunArgsOverrides(t *testing.T) {
	workDir := t.TempDir()
	backend := NewDockerBackend(DockerSandboxConfig{
		Image:        "ubuntu:24.04",
		Network:      "bridge",
		MemoryLimit:  "1g",
		CPULimit:     "0.5",
		PIDsLimit:    64,
		Shell:        "bash",
		ExtraArgs:    []string{"--env", "FOO=bar"},
		DockerBinary: "docker-test",
	})
	args, err := backend.BuildRunArgs("go-agent-sbx-custom", ExecRequest{
		Command:    "ls",
		WorkingDir: workDir,
	})
	if err != nil {
		t.Fatalf("BuildRunArgs: %v", err)
	}

	for _, want := range []string{
		"--network=bridge",
		"--memory=1g",
		"--cpus=0.5",
		"--pids-limit=64",
	} {
		if !containsArg(args, want) {
			t.Errorf("missing %q in %v", want, args)
		}
	}

	envIdx := argIndex(args, "--env")
	imageIdx := argIndex(args, "ubuntu:24.04")
	shellIdx := argIndex(args, "bash")
	if envIdx < 0 || imageIdx < 0 || shellIdx < 0 {
		t.Fatalf("expected --env, image and shell in %v", args)
	}
	if !(envIdx < imageIdx && imageIdx < shellIdx) {
		t.Fatalf("extra args must precede image which must precede shell: %v", args)
	}
	tail := []string{"ubuntu:24.04", "bash", "-c", "ls"}
	if !slices.Equal(args[len(args)-len(tail):], tail) {
		t.Fatalf("args do not end with %v: %v", tail, args)
	}
}

func TestDockerBackendBuildRunArgsDisablesMountAndReadOnly(t *testing.T) {
	no := false
	backend := NewDockerBackend(DockerSandboxConfig{
		MountWorkDir: &no,
		ReadOnlyRoot: &no,
	})
	args, err := backend.BuildRunArgs("go-agent-sbx-plain", ExecRequest{
		Command:    "true",
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildRunArgs: %v", err)
	}
	for _, unwanted := range []string{"-v", "--mount", "-w", "--read-only", "--tmpfs", "/workspace"} {
		if containsArg(args, unwanted) {
			t.Errorf("unexpected %q in %v", unwanted, args)
		}
	}
	if !containsArg(args, "--cap-drop=ALL") {
		t.Errorf("hardening caps missing in %v", args)
	}
}

func TestDockerBackendBuildRunArgsErrors(t *testing.T) {
	backend := NewDockerBackend(DockerSandboxConfig{})

	if _, err := backend.BuildRunArgs("go-agent-sbx-empty", ExecRequest{Command: "   "}); err == nil {
		t.Fatal("empty command should be rejected")
	}
	if _, err := backend.BuildRunArgs("", ExecRequest{Command: "true"}); err == nil {
		t.Fatal("empty container name should be rejected")
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := backend.BuildRunArgs("go-agent-sbx-dir", ExecRequest{Command: "true", WorkingDir: missing}); err == nil {
		t.Fatal("missing working dir should be rejected")
	}

	// A config that skipped NewDockerBackend's defaults must still be caught.
	raw := &DockerBackend{config: DockerSandboxConfig{Image: "alpine:3.20", PIDsLimit: -1}}
	if _, err := raw.BuildRunArgs("go-agent-sbx-bad", ExecRequest{Command: "true"}); err == nil {
		t.Fatal("invalid config should be rejected")
	}
}

// ---------------------------------------------------------------------------
// execution against the fake docker binary
// ---------------------------------------------------------------------------

func TestDockerBackendExecuteSuccess(t *testing.T) {
	t.Setenv(sandboxHelperEnv, "1")
	t.Setenv(sandboxModeEnv, "ok")

	backend := NewDockerBackend(DockerSandboxConfig{DockerBinary: testHelperBinary(t)})
	res, err := backend.Execute(context.Background(), ExecRequest{
		Command: "echo hi",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, want 0", res.ExitCode)
	}
	if res.TimedOut {
		t.Fatal("TimedOut = true, want false")
	}
	if !strings.Contains(res.Output, "helper-stdout") || !strings.Contains(res.Output, "helper-stderr") {
		t.Fatalf("combined output missing streams: %q", res.Output)
	}
	if res.Duration <= 0 {
		t.Fatalf("Duration = %v", res.Duration)
	}
}

func TestDockerBackendExecuteNonZeroExit(t *testing.T) {
	t.Setenv(sandboxHelperEnv, "1")
	t.Setenv(sandboxModeEnv, "fail")

	backend := NewDockerBackend(DockerSandboxConfig{DockerBinary: testHelperBinary(t)})
	res, err := backend.Execute(context.Background(), ExecRequest{
		Command: "false",
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("non-zero exit should not be an error, got %v", err)
	}
	if res.ExitCode != 42 {
		t.Fatalf("ExitCode = %d, want 42", res.ExitCode)
	}
	if res.TimedOut {
		t.Fatal("TimedOut = true, want false")
	}
	if !strings.Contains(res.Output, "helper-stdout") {
		t.Fatalf("output missing: %q", res.Output)
	}
}

func TestDockerBackendExecuteTimeoutCleansUp(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "rm.log")
	t.Setenv(sandboxHelperEnv, "1")
	t.Setenv(sandboxModeEnv, "sleep")
	t.Setenv(sandboxRMLogEnv, logPath)

	backend := NewDockerBackend(DockerSandboxConfig{DockerBinary: testHelperBinary(t)})
	start := time.Now()
	res, err := backend.Execute(context.Background(), ExecRequest{
		Command: "sleep 60",
		Timeout: 500 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("timeout should return an error")
	}
	if !res.TimedOut {
		t.Fatal("TimedOut = false, want true")
	}
	if elapsed < 500*time.Millisecond {
		t.Fatalf("returned before the timeout elapsed: %v", elapsed)
	}
	if !strings.Contains(res.Output, "helper-started") {
		t.Fatalf("output before kill missing: %q", res.Output)
	}

	data, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("cleanup rm was not invoked (log missing): %v", readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("cleanup rm invoked %d times: %q", len(lines), string(data))
	}
	if !strings.HasPrefix(lines[0], "rm -f go-agent-sbx-") {
		t.Fatalf("unexpected cleanup invocation: %q", lines[0])
	}
	if name := strings.TrimPrefix(lines[0], "rm -f "); len(name) != len("go-agent-sbx-")+16 {
		t.Fatalf("container name %q is not go-agent-sbx-<16 hex>", name)
	}
}

func TestDockerBackendExecuteMissingBinary(t *testing.T) {
	backend := NewDockerBackend(DockerSandboxConfig{
		DockerBinary: filepath.Join(t.TempDir(), "definitely-missing-docker"),
	})
	res, err := backend.Execute(context.Background(), ExecRequest{
		Command: "echo hi",
		Timeout: 5 * time.Second,
	})
	if err == nil {
		t.Fatal("missing docker binary should be an error")
	}
	if !strings.Contains(err.Error(), "failed to start") {
		t.Fatalf("error should mention the failed start: %v", err)
	}
	if res.Output != "" || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("result should be zero on start failure: %+v", res)
	}
}

// ---------------------------------------------------------------------------
// bounded output
// ---------------------------------------------------------------------------

func TestSandboxBoundedBuffer(t *testing.T) {
	b := newBoundedBuffer(16) // 8 byte head, 8 byte ring tail
	if _, err := b.Write([]byte("0123456789abcdef")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := b.String(); got != "0123456789abcdef" {
		t.Fatalf("String() = %q", got)
	}

	if _, err := b.Write([]byte("GHIJ")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "01234567") {
		t.Fatalf("head not retained: %q", got)
	}
	if !strings.HasSuffix(got, "cdefGHIJ") {
		t.Fatalf("tail not retained: %q", got)
	}
	if !strings.Contains(got, "truncated 4 bytes") {
		t.Fatalf("missing truncation marker: %q", got)
	}
	if b.Len() != 20 {
		t.Fatalf("Len() = %d, want 20", b.Len())
	}
}
