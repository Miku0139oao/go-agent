package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSandboxedFileToolsConfineToMountRoot pins the docker-sandbox boundary:
// with a backend configured, the backend only mounts WorkingDir, so the file
// tools must refuse anything outside that root even though they run in the
// host process. Before this, sandbox.backend=docker confined the terminal but
// read_file could still read host credentials and write_file could write the
// host filesystem.
func TestSandboxedFileToolsConfineToMountRoot(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "inside.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("host-only"), 0o644); err != nil {
		t.Fatal(err)
	}

	read := NewReadFileTool(work)
	read.SetSandboxed(true)
	if _, err := read.Execute(context.Background(), json.RawMessage(`{"path":"inside.txt"}`)); err != nil {
		t.Fatalf("inside read refused: %v", err)
	}
	if _, err := read.Execute(context.Background(), json.RawMessage(`{"path":`+jsonString(secret)+`}`)); err == nil {
		t.Fatal("sandboxed read_file read a host path outside the mount")
	} else if !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("refusal does not mention the sandbox boundary: %v", err)
	}

	write := NewWriteFileTool(work)
	write.SetSandboxed(true)
	if _, err := write.Execute(context.Background(), writeArgs("new.txt", "x")); err != nil {
		t.Fatalf("inside write refused: %v", err)
	}
	if _, err := write.Execute(context.Background(), writeArgs(filepath.Join(outside, "x.txt"), "x")); err == nil {
		t.Fatal("sandboxed write_file wrote outside the mount")
	}

	patch := NewPatchFileTool(work)
	patch.SetSandboxed(true)
	if _, err := patch.Execute(context.Background(), json.RawMessage(`{"path":`+jsonString(secret)+`,"old_string":"host","new_string":"pwned"}`)); err == nil {
		t.Fatal("sandboxed patch escaped the mount")
	}

	search := NewSearchFilesTool(work)
	search.SetSandboxed(true)
	raw, _ := json.Marshal(map[string]string{"path": outside, "pattern": "host"})
	if _, err := search.Execute(context.Background(), raw); err == nil {
		t.Fatal("sandboxed search_files searched outside the mount")
	}
	raw, _ = json.Marshal(map[string]string{"pattern": "ok"})
	if _, err := search.Execute(context.Background(), raw); err != nil {
		t.Fatalf("inside search refused: %v", err)
	}
}

// TestSandboxedFileToolsRejectSymlinkEscape pins that a symlink inside the
// mount pointing outside it is refused.
func TestSandboxedFileToolsRejectSymlinkEscape(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(target, []byte("host"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(work, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	read := NewReadFileTool(work)
	read.SetSandboxed(true)
	if _, err := read.Execute(context.Background(), json.RawMessage(`{"path":"link.txt"}`)); err == nil {
		t.Fatal("sandboxed read followed a symlink out of the mount")
	}
}
