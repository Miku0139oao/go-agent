package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestBuildStandardRegistrySyntaxCheckWiring pins the production setter path:
// the registry's write_file warns on broken Go unless the option disables it.
func TestBuildStandardRegistrySyntaxCheckWiring(t *testing.T) {
	work := t.TempDir()
	reg := BuildStandardRegistry(StandardRegistryOpts{WorkDir: work})
	write, ok := reg.Get("write_file")
	if !ok {
		t.Fatal("write_file missing")
	}
	out, err := write.Execute(context.Background(), json.RawMessage(`{"path":"bad.go","content":"package\n"}`))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if !strings.Contains(out, "syntax check failed") {
		t.Fatalf("registry write_file did not warn: %q", out)
	}

	reg = BuildStandardRegistry(StandardRegistryOpts{WorkDir: work, DisableSyntaxCheck: true})
	write, ok = reg.Get("write_file")
	if !ok {
		t.Fatal("write_file missing")
	}
	out, err = write.Execute(context.Background(), json.RawMessage(`{"path":"bad2.go","content":"package\n"}`))
	if err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if strings.Contains(out, "syntax check failed") {
		t.Fatalf("DisableSyntaxCheck was ignored: %q", out)
	}
}
