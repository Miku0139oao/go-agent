package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// writeHomeFile creates rel under home with content.
func writeHomeFile(t *testing.T, home, rel, content string) {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readArchive returns every entry's header and content keyed by name.
func readArchive(t *testing.T, path string) (map[string]*tar.Header, map[string][]byte) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	headers := make(map[string]*tar.Header)
	data := make(map[string][]byte)
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		headers[header.Name] = header
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s: %v", header.Name, err)
		}
		data[header.Name] = body
	}
	return headers, data
}

func TestCreateArchive(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	writeHomeFile(t, home, "config.yaml", "provider: openai\nmodel: gpt-4o\n")
	writeHomeFile(t, home, "SOUL.md", "soul")
	writeHomeFile(t, home, ".env", "OPENAI_API_KEY=sk-secret-value\n")
	writeHomeFile(t, home, "auth/claude.json", `{"access_token":"secret"}`)
	writeHomeFile(t, home, "whatsapp.db", "device-identity")
	writeHomeFile(t, home, "memories/MEMORY.md", "remembered")
	writeHomeFile(t, home, "skills/writer/SKILL.md", "# writer")
	writeHomeFile(t, home, "tmp/spill.txt", "scratch")

	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	res, err := Create(context.Background(), Options{
		Paths:   paths,
		OutPath: out,
		SnapshotDB: func(ctx context.Context, dst string) error {
			st, err := store.Open(paths.StateDB)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			return st.BackupTo(ctx, dst)
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Entries < 6 {
		t.Fatalf("entries = %d, want the archived home files", res.Entries)
	}
	if info, err := os.Stat(out); err != nil {
		t.Fatalf("stat archive: %v", err)
	} else if info.Size() != res.Bytes {
		t.Fatalf("archive size = %d, result bytes = %d", info.Size(), res.Bytes)
	}

	headers, data := readArchive(t, out)
	for _, want := range []string{"config.yaml", "SOUL.md", "memories/MEMORY.md", "skills/writer/SKILL.md", "state.db"} {
		if _, ok := headers[want]; !ok {
			t.Fatalf("archive is missing %s", want)
		}
	}
	for _, excluded := range []string{".env", "auth/claude.json", "whatsapp.db", "tmp/spill.txt"} {
		if _, ok := headers[excluded]; ok {
			t.Fatalf("archive must not contain %s", excluded)
		}
	}
	if string(data["config.yaml"]) != "provider: openai\nmodel: gpt-4o\n" {
		t.Fatalf("config.yaml content = %q", data["config.yaml"])
	}
	if !strings.HasPrefix(string(data["state.db"]), "SQLite format 3\x00") {
		t.Fatalf("state.db is not a SQLite snapshot: %q", data["state.db"][:16])
	}
	if got := headers["config.yaml"].Mode; got != 0o600 {
		t.Fatalf("config.yaml mode = %o, want 0600", got)
	}
	if got := headers["memories/"].Mode; got != 0o700 {
		t.Fatalf("memories/ mode = %o, want 0700", got)
	}
}

func TestCreateRefusesExistingArchive(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	writeHomeFile(t, home, "config.yaml", "provider: openai\n")
	out := filepath.Join(t.TempDir(), "existing.tar.gz")
	if err := os.WriteFile(out, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Create(context.Background(), Options{Paths: paths, OutPath: out})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want an existing-destination error", err)
	}
	if data, readErr := os.ReadFile(out); readErr != nil || string(data) != "existing" {
		t.Fatalf("existing archive was modified: %q (%v)", data, readErr)
	}
}

func TestCreateRequiresSnapshotForStateDB(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	writeHomeFile(t, home, "state.db", "not-a-real-database")
	_, err := Create(context.Background(), Options{
		Paths:   paths,
		OutPath: filepath.Join(t.TempDir(), "backup.tar.gz"),
	})
	if err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("error = %v, want a missing-snapshot error", err)
	}
}

func TestCreateWithoutStateDB(t *testing.T) {
	home := t.TempDir()
	paths := config.NewPaths(home)
	writeHomeFile(t, home, "SOUL.md", "soul")
	out := filepath.Join(t.TempDir(), "backup.tar.gz")
	if _, err := Create(context.Background(), Options{Paths: paths, OutPath: out}); err != nil {
		t.Fatalf("Create without state.db: %v", err)
	}
	headers, _ := readArchive(t, out)
	if _, ok := headers["SOUL.md"]; !ok {
		t.Fatal("archive is missing SOUL.md")
	}
	if _, ok := headers["state.db"]; ok {
		t.Fatal("archive must not invent a state.db")
	}
}
