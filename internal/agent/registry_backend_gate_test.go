package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// hostlessBackend implements tools.HostWorkspaceBackend with
// HostsWorkspace=false: the SSH shape.
type hostlessBackend struct{}

func (hostlessBackend) Name() string { return "hostless-test" }
func (hostlessBackend) Execute(ctx context.Context, req tools.ExecRequest) (tools.ExecResult, error) {
	return tools.ExecResult{}, nil
}
func (hostlessBackend) HostsWorkspace() bool { return false }

// TestRegistryOmitsHostFileToolsForHostlessBackend pins the deny-by-default
// gate: when the backend does not see the host workspace (SSH), the local file
// tools and run_go are not registered, terminal still is, and a nil Warn must
// not panic (H2).
func TestRegistryOmitsHostFileToolsForHostlessBackend(t *testing.T) {
	var warnings []string
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:     t.TempDir(),
		Backend:     hostlessBackend{},
		EnableRunGo: true, // even with a toolchain present, run_go is local-only
		Warn:        func(msg string) { warnings = append(warnings, msg) },
	})
	for _, name := range []string{"read_file", "write_file", "patch", "search_files", "run_go"} {
		if _, ok := reg.Get(name); ok {
			t.Errorf("%s is registered for a backend that does not see the host workspace", name)
		}
	}
	if _, ok := reg.Get("terminal"); !ok {
		t.Fatal("terminal is missing for a remote backend")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "file tools") || !strings.Contains(warnings[0], "allow_unconfined_file_tools") {
		t.Fatalf("warnings = %v, want one explaining the disabled file tools and the opt-in", warnings)
	}
	// A nil Warn (the NewSessionRunner default and the gateway registry leave
	// it nil) must not panic (H2).
	_ = BuildStandardRegistry(StandardRegistryOpts{WorkDir: t.TempDir(), Backend: hostlessBackend{}})
}

// TestRegistryAllowUnconfinedFileToolsOptIn pins the explicit opt-in: the
// local file tools come back, still confined to the local workDir, and run_go
// stays unavailable.
func TestRegistryAllowUnconfinedFileToolsOptIn(t *testing.T) {
	work := t.TempDir()
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:                  work,
		Backend:                  hostlessBackend{},
		EnableRunGo:              true,
		AllowUnconfinedFileTools: true,
	})
	for _, name := range []string{"read_file", "write_file", "patch", "search_files"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("%s is missing with the explicit opt-in", name)
		}
	}
	if _, ok := reg.Get("run_go"); ok {
		t.Fatal("run_go must stay unavailable even with allow_unconfined_file_tools")
	}
	// The opt-in keeps the LOCAL tools; they must still refuse paths outside
	// the local workspace, because they are not a confinement boundary for the
	// remote host and must not become a local escape either.
	write, _ := reg.Get("write_file")
	args, _ := json.Marshal(map[string]string{
		"path":    filepath.Join(t.TempDir(), "outside.txt"),
		"content": "x",
	})
	if _, err := write.Execute(context.Background(), args); err == nil {
		t.Fatal("opted-in write_file escaped the local workspace")
	}
}

// TestRegistryKeepsFileToolsForHostWorkspaceBackend pins that an explicit
// HostsWorkspace=true backend (Docker's shape) keeps today's tool surface.
func TestRegistryKeepsFileToolsForHostWorkspaceBackend(t *testing.T) {
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir: t.TempDir(),
		Backend: hostWorkspaceBackend{},
	})
	for _, name := range []string{"read_file", "write_file", "patch", "search_files", "terminal"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("%s is missing for a backend that sees the host workspace", name)
		}
	}
}

// hostWorkspaceBackend is hostlessBackend with HostsWorkspace=true.
type hostWorkspaceBackend struct{ hostlessBackend }

func (hostWorkspaceBackend) HostsWorkspace() bool { return true }

// TestBackendSeesHostWorkspace pins the nil/unknown defaults: a nil or
// plain ExecBackend keeps the pre-SSH behavior (true), only an explicit
// HostsWorkspace=false hides the workspace.
func TestBackendSeesHostWorkspace(t *testing.T) {
	if !tools.BackendSeesHostWorkspace(nil) {
		t.Fatal("nil backend must report the host workspace")
	}
	if !tools.BackendSeesHostWorkspace(fakeBackend{}) {
		t.Fatal("a backend without HostsWorkspace must keep the old behavior")
	}
	if tools.BackendSeesHostWorkspace(hostlessBackend{}) {
		t.Fatal("HostsWorkspace=false must hide the workspace")
	}
	if !tools.BackendSeesHostWorkspace(hostWorkspaceBackend{}) {
		t.Fatal("HostsWorkspace=true must expose the workspace")
	}
	if !tools.BackendSeesHostWorkspace(tools.NewDockerBackend(tools.DockerSandboxConfig{Image: "img"})) {
		t.Fatal("DockerBackend must report the host workspace (it mounts workDir)")
	}
}
