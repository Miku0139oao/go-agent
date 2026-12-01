package skills

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestSameDirSymlinkedRoot mirrors the Windows 8.3 short-name failure mode:
// the same directory reached through two spellings (a symlink and its target)
// must compare equal, and containment checks must accept either spelling.
func TestSameDirSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "linkspell")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	skillDir := filepath.Join(real, "devops", "docker")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkSkillDir := filepath.Join(link, "devops", "docker")

	if !sameDir(skillDir, linkSkillDir) {
		t.Fatalf("sameDir(%q, %q) = false, want true", skillDir, linkSkillDir)
	}
	if !isWithin(link, skillDir) {
		t.Fatalf("isWithin(%q, %q) = false, want true", link, skillDir)
	}
	if !isWithin(real, linkSkillDir) {
		t.Fatalf("isWithin(%q, %q) = false, want true", real, linkSkillDir)
	}
	if sameDir(skillDir, real) {
		t.Fatalf("sameDir(%q, %q) = true, want false", skillDir, real)
	}
	// A sibling directory must not be reported as contained.
	if isWithin(skillDir, real) {
		t.Fatalf("isWithin(%q, %q) = true, want false", skillDir, real)
	}

	if runtime.GOOS == "windows" && !sameDir(skillDir, filepath.Join(real, "DEVOPS", "DOCKER")) {
		t.Fatalf("sameDir should be case-insensitive on Windows")
	}
}

// TestInstallOverwriteThroughSecondSpelling installs a skill once and then
// overwrites it through a different spelling of the root, which is the exact
// shape of the Windows CI failure (os.MkdirTemp short name vs EvalSymlinks
// long name).
func TestInstallOverwriteThroughSecondSpelling(t *testing.T) {
	skillMD := "---\nname: docker\ndescription: Spelling test\n---\n\nbody v2\n"
	archive := makeTarGz(t, []tarEntry{
		{name: "skills-repo-main", typeflag: tar.TypeDir},
		{name: "skills-repo-main/SKILL.md", data: []byte(skillMD)},
	})
	srv := newArchiveServer(t, map[string][]byte{
		"/acme/skills-repo/tar.gz/main": archive,
	})

	root := t.TempDir()
	primary := filepath.Join(root, "skills")
	// Installed at the root here, but overwritten into a category below: the
	// install must recognize the differently-spelled existing directory as
	// contained in the (short-name/symlink) root and move it, not reject it.
	writeSkill(t, primary, "docker", "name: docker\ndescription: Old\n", "old body")

	link := filepath.Join(t.TempDir(), "skills-link")
	if err := os.Symlink(primary, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	opts := testInstallOptions(srv)
	opts.Overwrite = true
	opts.Category = "devops"
	results, err := InstallFromGitHub(context.Background(), link, "acme/skills-repo", opts)
	if err != nil {
		t.Fatalf("InstallFromGitHub: %v", err)
	}
	if len(results) != 1 || results[0].Name != "docker" {
		t.Fatalf("results = %+v", results)
	}
	raw, err := os.ReadFile(filepath.Join(primary, "devops", "docker", SkillFileName))
	if err != nil {
		t.Fatalf("read installed skill: %v", err)
	}
	if string(raw) != skillMD {
		t.Fatalf("installed SKILL.md = %q, want %q", raw, skillMD)
	}
}
