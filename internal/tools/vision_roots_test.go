package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVisionAllowedRoots pins the MCP media contract: a confined
// vision_analyze may read the workspace and the extra allowed roots (where
// MCP tool results save images) and nothing else, and credential files stay
// denied even inside an allowed root.
func TestVisionAllowedRoots(t *testing.T) {
	workDir := t.TempDir()
	mediaDir := t.TempDir()
	outside := t.TempDir()
	write := func(dir, name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, testPNG(), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		return p
	}
	write(workDir, "local.png")
	media := write(mediaDir, "mcp_0123456789abcdef.png")
	elsewhere := write(outside, "private.png")

	calls := 0
	tool := NewVisionTool(workDir, func(context.Context, VisionRequest) (string, error) {
		calls++
		return "a chart", nil
	})
	tool.SetConfined(true)
	tool.SetAllowedRoots([]string{mediaDir})

	run := func(image string) error {
		args, _ := json.Marshal(map[string]string{"image": image})
		_, err := tool.Execute(context.Background(), args)
		return err
	}
	if err := run(media); err != nil {
		t.Fatalf("MCP media path rejected: %v", err)
	}
	if err := run(filepath.Join(workDir, "local.png")); err != nil {
		t.Fatalf("workspace path rejected: %v", err)
	}
	if err := run(elsewhere); err == nil || !strings.Contains(err.Error(), "escapes sandbox workspace") {
		t.Fatalf("outside path = %v, want a workspace error", err)
	}

	// Credential files are denied even when the path itself would be allowed:
	// the confined check rejects the outside path first (defense in depth),
	// and the unconfined tool must still refuse the credential store.
	home, _ := os.UserHomeDir()
	if home != "" {
		tool.SetConfined(false)
		args, _ := json.Marshal(map[string]string{"image": filepath.Join(home, ".ssh", "id_ed25519")})
		if _, err := tool.Execute(context.Background(), args); err == nil || !strings.Contains(err.Error(), "credential") {
			t.Fatalf("credential path = %v, want a credential denial", err)
		}
		tool.SetConfined(true)
	}

	// An unconfined tool ignores the roots but still denies credentials.
	tool.SetConfined(false)
	if err := run(elsewhere); err != nil {
		t.Fatalf("unconfined outside path: %v", err)
	}
	if calls == 0 {
		t.Fatal("vision function never ran")
	}
}
