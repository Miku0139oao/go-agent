package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestPruneMCPMedia pins the retention sweep for saved MCP tool-result media:
// only old, regular, correctly named files directly under the directory go;
// everything else stays.
func TestPruneMCPMedia(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mcp_media")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	fresh := time.Now()
	write := func(name string, when time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
		return p
	}
	oldPNG := write("mcp_0123456789abcdef.png", old)
	oldTemp := write(".mcp_media_abc", old)
	freshPNG := write("mcp_0123456789abcdefabcdef.jpg", fresh)
	unrelated := write("tool_session_1_x.log", old)
	badName := write("mcp_nothex.png", old)

	if files, size, err := PruneMCPMedia(dir, time.Now().Add(-7*24*time.Hour)); err != nil || files != 2 || size != 8 {
		t.Fatalf("PruneMCPMedia = %d files, %d bytes, %v; want 2, 8", files, size, err)
	}
	for _, p := range []string{oldPNG, oldTemp} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s survived the sweep", p)
		}
	}
	for _, p := range []string{freshPNG, unrelated, badName} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was removed: %v", p, err)
		}
	}

	// Zero and empty inputs are no-ops.
	if files, _, err := PruneMCPMedia("", time.Now()); err != nil || files != 0 {
		t.Fatalf("empty dir: %d files, %v", files, err)
	}
	if files, _, err := PruneMCPMedia(dir, time.Time{}); err != nil || files != 0 {
		t.Fatalf("zero cutoff: %d files, %v", files, err)
	}
	if files, _, err := PruneMCPMedia(filepath.Join(dir, "missing"), time.Now()); err != nil || files != 0 {
		t.Fatalf("missing dir: %d files, %v", files, err)
	}

	// A symlinked media dir is refused, never followed.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		if _, _, err := PruneMCPMedia(link, time.Now()); err == nil {
			t.Fatal("symlinked media dir was accepted")
		}
	}
}
