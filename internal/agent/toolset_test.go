package agent

import (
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
