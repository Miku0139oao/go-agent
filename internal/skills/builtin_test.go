package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The embedded built-ins must be usable through the normal loader: listed in
// the index, viewable, with frontmatter that parses.
func TestSeedBuiltinsLoadsGrillMe(t *testing.T) {
	dir := t.TempDir()
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("SeedBuiltins: %v", err)
	}
	l := NewLoader(dir, nil, nil)
	list, err := l.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, m := range list {
		if m.Name == "grill-me" {
			found = true
			if m.Description == "" {
				t.Fatalf("grill-me has no description: %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("grill-me not listed after seeding: %+v", list)
	}
	detail, err := l.View("grill-me")
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if !strings.Contains(detail.Content, "Grill Me") || !strings.Contains(detail.Content, "Verdict") {
		t.Fatalf("grill-me body looks wrong: %.80q", detail.Content)
	}
}

// A user-edited copy of a built-in must survive later runs.
func TestSeedBuiltinsNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("SeedBuiltins: %v", err)
	}
	file := filepath.Join(dir, "grill-me", "SKILL.md")
	custom := "---\nname: grill-me\ndescription: edited by the user\n---\n\ncustom body\n"
	if err := os.WriteFile(file, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("second SeedBuiltins: %v", err)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != custom {
		t.Fatalf("seeding overwrote a user edit:\n%s", got)
	}
}

// An interrupted first seed leaves an empty directory; the next run must
// complete it instead of walking past it forever.
func TestSeedBuiltinsCompletesEmptyDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "grill-me"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("SeedBuiltins: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "grill-me", "SKILL.md")); err != nil {
		t.Fatalf("empty seed directory was not completed: %v", err)
	}
}

// A directory with content is the user's business, even without SKILL.md.
func TestSeedBuiltinsSkipsPopulatedDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "grill-me")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(target, "notes.md")
	if err := os.WriteFile(notes, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("SeedBuiltins: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("seeding filled a populated directory; want it untouched (err=%v)", err)
	}
	if data, err := os.ReadFile(notes); err != nil || string(data) != "mine\n" {
		t.Fatalf("user file changed: %q, %v", data, err)
	}
}

// Atomic seeding must not leave temp files behind.
func TestSeedBuiltinsNoTempLeftovers(t *testing.T) {
	dir := t.TempDir()
	if err := SeedBuiltins(dir); err != nil {
		t.Fatalf("SeedBuiltins: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".go-agent-seed-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestSeedBuiltinsEmptyDir(t *testing.T) {
	if err := SeedBuiltins("   "); err != nil {
		t.Fatalf("blank dir must be a no-op: %v", err)
	}
}
