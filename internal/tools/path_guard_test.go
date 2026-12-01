package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// symlinkOrSkip creates a symlink, skipping the test when the platform or the
// account cannot. Windows without SeCreateSymbolicLinkPrivilege returns
// ERROR_PRIVILEGE_NOT_HELD, which is not EPERM, so any error skips.
func symlinkOrSkip(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Skipf("os.Symlink unsupported here: %v", err)
	}
}

func TestResolveWithinWorkspaceRelativeAndAbsolute(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(base, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "a", "b.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, rel, err := ResolveWithinWorkspace(base, filepath.Join("a", "b.txt"))
	if err != nil {
		t.Fatalf("relative inside: %v", err)
	}
	if want := filepath.Join("a", "b.txt"); rel != want {
		t.Fatalf("rel = %q, want %q", rel, want)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("resolved = %q, want an absolute path", resolved)
	}

	if _, rel, err = ResolveWithinWorkspace(base, file); err != nil {
		t.Fatalf("absolute inside: %v", err)
	}
	if want := filepath.Join("a", "b.txt"); rel != want {
		t.Fatalf("absolute rel = %q, want %q", rel, want)
	}
}

func TestResolveWithinWorkspaceRejectsEscapes(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "work")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		target string
	}{
		{"parent traversal", filepath.Join("..", "outside.txt")},
		{"absolute outside", outside},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ResolveWithinWorkspace(base, tc.target)
			if err == nil || !strings.Contains(err.Error(), "outside the working directory") {
				t.Fatalf("err = %v, want an outside-the-working-directory rejection", err)
			}
			if strings.Contains(err.Error(), base) || strings.Contains(err.Error(), root) {
				t.Fatalf("error leaks the workspace path: %v", err)
			}
		})
	}
}

func TestResolveWithinWorkspaceMissingFile(t *testing.T) {
	base := t.TempDir()
	_, _, err := ResolveWithinWorkspace(base, filepath.Join("nope", "missing.txt"))
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("err = %v, want a no-such-file error", err)
	}
}

func TestResolveWithinWorkspaceSymlinks(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "work")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(base, "inside.txt")
	if err := os.WriteFile(inside, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("link to outside is rejected", func(t *testing.T) {
		symlinkOrSkip(t, outside, filepath.Join(base, "link-out"))
		_, _, err := ResolveWithinWorkspace(base, "link-out")
		if err == nil || !strings.Contains(err.Error(), "outside the working directory") {
			t.Fatalf("err = %v, want a rejection", err)
		}
	})

	t.Run("link to inside is accepted", func(t *testing.T) {
		symlinkOrSkip(t, inside, filepath.Join(base, "link-in"))
		_, rel, err := ResolveWithinWorkspace(base, "link-in")
		if err != nil {
			t.Fatalf("link inside: %v", err)
		}
		if rel != "inside.txt" {
			t.Fatalf("rel = %q, want the resolved target", rel)
		}
	})
}

func TestResolveWithinWorkspaceEmptyBaseUsesCWD(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cwd.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	_, rel, err := ResolveWithinWorkspace("", "cwd.txt")
	if err != nil {
		t.Fatalf("empty base: %v", err)
	}
	if rel != "cwd.txt" {
		t.Fatalf("rel = %q", rel)
	}
}
