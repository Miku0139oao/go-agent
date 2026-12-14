package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestBuildStandardRegistryAllowedTools pins the fail-closed allow-list
// filter: a non-nil list is the complete surface, an empty list exposes no
// tools at all, and nil keeps today's unrestricted behavior.
func TestBuildStandardRegistryAllowedTools(t *testing.T) {
	dir := t.TempDir()
	extra := &namedTool{name: "ext_custom"}

	// nil: unrestricted; standard tools and extras are present.
	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir: dir,
		Extra:   []tools.Tool{extra},
	})
	if _, ok := reg.Get("read_file"); !ok {
		t.Fatal("nil allow-list dropped read_file")
	}
	if _, ok := reg.Get("ext_custom"); !ok {
		t.Fatal("nil allow-list dropped an extra tool")
	}

	// A non-nil list is the complete allow-list across standard and extra
	// tools alike.
	reg = BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:      dir,
		Extra:        []tools.Tool{extra},
		AllowedTools: []string{"read_file", "ext_custom"},
	})
	if names := reg.Names(); len(names) != 2 {
		t.Fatalf("allow-list registry = %v, want exactly read_file and ext_custom", names)
	}
	if _, ok := reg.Get("terminal"); ok {
		t.Fatal("allow-list did not drop terminal")
	}

	// An empty, non-nil list exposes nothing (fail closed).
	reg = BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:      dir,
		Extra:        []tools.Tool{extra},
		AllowedTools: []string{},
	})
	if names := reg.Names(); len(names) != 0 {
		t.Fatalf("empty allow-list registry = %v, want none", names)
	}

	// DisallowedTools removes names after any allow-list filter, so
	// tools.disabled works even when tools.enabled is empty (AllowedTools nil).
	reg = BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:         dir,
		Extra:           []tools.Tool{extra},
		DisallowedTools: []string{"terminal", "ext_custom"},
	})
	if _, ok := reg.Get("terminal"); ok {
		t.Fatal("DisallowedTools did not drop terminal")
	}
	if _, ok := reg.Get("ext_custom"); ok {
		t.Fatal("DisallowedTools did not drop an extra tool")
	}
	if _, ok := reg.Get("read_file"); !ok {
		t.Fatal("DisallowedTools dropped read_file too")
	}

	// Naming a tool that this registry cannot register is not an error; the
	// name is simply absent.
	reg = BuildStandardRegistry(StandardRegistryOpts{
		WorkDir:      dir,
		AllowedTools: []string{"read_file", "web_search"},
	})
	if names := reg.Names(); len(names) != 1 || names[0] != "read_file" {
		t.Fatalf("unavailable allowed tool = %v, want [read_file]", names)
	}
}

// fakeBackend satisfies tools.ExecBackend without running anything.
type fakeBackend struct{}

func (fakeBackend) Name() string { return "fake" }
func (fakeBackend) Execute(ctx context.Context, req tools.ExecRequest) (tools.ExecResult, error) {
	return tools.ExecResult{}, nil
}

// TestRegistrySandboxesFileTools pins that configuring an ExecBackend turns
// on the file tools' mount-root confinement.
func TestRegistrySandboxesFileTools(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "host.txt"), []byte("host"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := BuildStandardRegistry(StandardRegistryOpts{
		WorkDir: work,
		Backend: fakeBackend{},
	})
	write, ok := reg.Get("write_file")
	if !ok {
		t.Fatal("write_file missing")
	}
	args, _ := json.Marshal(map[string]string{"path": filepath.Join(outside, "x.txt"), "content": "x"})
	if _, err := write.Execute(context.Background(), args); err == nil {
		t.Fatal("registry-configured write_file escaped the sandbox mount")
	}

	// Without a backend the same write is fine.
	reg = BuildStandardRegistry(StandardRegistryOpts{WorkDir: work, FileSafety: tools.FileSafetyOptions{DisableInstructionGate: true}})
	write, _ = reg.Get("write_file")
	// No guard handler: instruction gate off so AGENTS-like names do not
	// matter; this target is ordinary anyway.
	if _, err := write.Execute(context.Background(), args); err != nil {
		t.Fatalf("non-sandboxed write refused: %v", err)
	}
}
