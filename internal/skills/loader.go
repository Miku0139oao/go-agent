// Package skills implements the agentskills.io-compatible procedural skills
// system with progressive disclosure.
//
// A skill is a directory containing a SKILL.md file (YAML frontmatter plus a
// markdown body) and optional support files under references/, scripts/,
// templates/ and assets/. The index exposed to the model contains only each
// skill's name, category and a clipped description (skills_list); the full
// instructions are loaded on demand (skill_view).
package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// SkillFileName is the entrypoint file of every skill directory.
	SkillFileName = "SKILL.md"
	// maxScanDepth is how many directory levels below a root are searched.
	maxScanDepth = 4
	// maxIndexDescription caps the description length in the prompt index.
	maxIndexDescription = 140
)

// Support directory names, relative to a skill's directory.
var supportDirNames = []string{"references", "scripts", "templates", "assets"}

// Directories that are never scanned for skills.
var skipDirNames = map[string]struct{}{
	".git":         {},
	".archive":     {},
	".pending":     {},
	"node_modules": {},
	"references":   {},
	"scripts":      {},
	"templates":    {},
	"assets":       {},
}

// Sentinel errors.
var (
	ErrSkillNotFound = errors.New("skills: skill not found")
	ErrPathTraversal = errors.New("skills: path escapes the skill directory")
	ErrSkillExists   = errors.New("skills: skill already exists")
	ErrInvalidName   = errors.New("skills: invalid skill name")
	ErrInvalidSlug   = errors.New("skills: invalid category")
	ErrOutsideRoot   = errors.New("skills: skill is outside the managed directory")
	ErrPatchMatch    = errors.New("skills: patch target must match exactly once")
	ErrSupportPath   = errors.New("skills: invalid support file path")
)

// SkillMeta is the lightweight index entry for one skill.
type SkillMeta struct {
	Name        string   `json:"name"`
	Category    string   `json:"category,omitempty"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
	Platforms   []string `json:"platforms,omitempty"`
	Dir         string   `json:"dir"`
	SkillFile   string   `json:"skill_file"`
	Source      string   `json:"source"` // "primary" or "extra"
}

// SkillDetail is a fully loaded skill.
type SkillDetail struct {
	Meta         SkillMeta
	Content      string   // SKILL.md body without YAML frontmatter
	SupportFiles []string // slash-separated paths relative to the skill dir
}

// Frontmatter is the optional YAML header of a SKILL.md file.
type Frontmatter struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Tags        []string `yaml:"tags,omitempty"`
	Platforms   []string `yaml:"platforms,omitempty"`
}

// ParseFrontmatter splits an optional YAML frontmatter block from a markdown
// document. When the document does not start with a terminated "---" block the
// whole input is returned as the body with an empty Frontmatter.
func ParseFrontmatter(raw string) (Frontmatter, string, error) {
	var fm Frontmatter
	raw = strings.TrimPrefix(raw, string(rune(0xFEFF)))

	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	if !strings.HasPrefix(normalized, "---") {
		return fm, raw, nil
	}
	firstLineEnd := strings.IndexByte(normalized, '\n')
	if firstLineEnd < 0 || strings.TrimSpace(normalized[:firstLineEnd]) != "---" {
		return fm, raw, nil
	}

	rest := normalized[firstLineEnd+1:]
	lines := strings.Split(rest, "\n")

	closeIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "---" || trimmed == "..." {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		// Unterminated header: treat the document as plain markdown.
		return fm, raw, nil
	}

	yamlText := strings.Join(lines[:closeIdx], "\n")
	if strings.TrimSpace(yamlText) != "" {
		if err := yaml.Unmarshal([]byte(yamlText), &fm); err != nil {
			return Frontmatter{}, "", fmt.Errorf("skills: parse frontmatter: %w", err)
		}
	}
	body := strings.Join(lines[closeIdx+1:], "\n")
	return fm, body, nil
}

// Loader discovers skills on disk.
type Loader struct {
	primaryDir string
	extraDirs  []string
	disabled   map[string]struct{}
}

// NewLoader creates a Loader. Skills in primaryDir shadow same-named skills in
// extraDirs. Names in disabled are hidden from listings (case-insensitive).
func NewLoader(primaryDir string, extraDirs []string, disabled []string) *Loader {
	l := &Loader{
		primaryDir: primaryDir,
		extraDirs:  append([]string(nil), extraDirs...),
		disabled:   make(map[string]struct{}, len(disabled)),
	}
	for _, name := range disabled {
		name = strings.TrimSpace(name)
		if name != "" {
			l.disabled[strings.ToLower(name)] = struct{}{}
		}
	}
	return l
}

// PrimaryDir returns the primary skill directory.
func (l *Loader) PrimaryDir() string { return l.primaryDir }

// List returns all enabled, platform-compatible skills sorted by name. The sort
// is deterministic so the prompt index stays stable for prompt caching.
func (l *Loader) List() ([]SkillMeta, error) {
	seen := make(map[string]struct{})
	var found []SkillMeta

	if err := l.scanRoot(l.primaryDir, "primary", seen, &found); err != nil {
		return nil, err
	}
	for _, extra := range l.extraDirs {
		if err := l.scanRoot(extra, "extra", seen, &found); err != nil {
			return nil, err
		}
	}

	skills := make([]SkillMeta, 0, len(found))
	for _, meta := range found {
		if _, off := l.disabled[strings.ToLower(meta.Name)]; off {
			continue
		}
		if !platformAllowed(meta.Platforms) {
			continue
		}
		skills = append(skills, meta)
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	return skills, nil
}

func (l *Loader) scanRoot(root, source string, seen map[string]struct{}, out *[]SkillMeta) error {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("skills: resolve root %q: %w", root, err)
	}
	info, err := os.Stat(rootAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("skills: stat root %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil
	}

	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("skills: read %q: %w", dir, err)
		}

		if depth > 0 {
			for _, entry := range entries {
				if entry.IsDir() || entry.Name() != SkillFileName {
					continue
				}
				relDir, err := filepath.Rel(rootAbs, dir)
				if err != nil {
					return fmt.Errorf("skills: relative path for %q: %w", dir, err)
				}
				meta, err := loadMeta(dir, filepath.ToSlash(relDir), source)
				if err != nil {
					return err
				}
				// First seen wins: primaryDir beats extraDirs, earlier roots
				// beat later roots, lexicographic order breaks ties inside a root.
				if _, dup := seen[meta.Name]; dup {
					return nil
				}
				seen[meta.Name] = struct{}{}
				*out = append(*out, meta)
				return nil // a skill directory is not searched for nested skills
			}
		}

		if depth >= maxScanDepth {
			return nil
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				continue
			}
			if _, skip := skipDirNames[entry.Name()]; skip {
				continue
			}
			if err := walk(filepath.Join(dir, entry.Name()), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(rootAbs, 0)
}

func loadMeta(dir, relDir, source string) (SkillMeta, error) {
	skillFile := filepath.Join(dir, SkillFileName)
	raw, err := os.ReadFile(skillFile)
	if err != nil {
		return SkillMeta{}, fmt.Errorf("skills: read %q: %w", skillFile, err)
	}
	fm, _, err := ParseFrontmatter(string(raw))
	if err != nil {
		return SkillMeta{}, fmt.Errorf("skills: %q: %w", skillFile, err)
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = filepath.Base(filepath.Clean(dir))
	}

	meta := SkillMeta{
		Name:        name,
		Category:    categoryFromRelDir(relDir),
		Description: strings.TrimSpace(fm.Description),
		Tags:        cleanStrings(fm.Tags),
		Platforms:   cleanStrings(fm.Platforms),
		Dir:         dir,
		SkillFile:   skillFile,
		Source:      source,
	}
	return meta, nil
}

func categoryFromRelDir(relDir string) string {
	relDir = strings.Trim(strings.ReplaceAll(relDir, "\\", "/"), "/")
	if relDir == "" || relDir == "." {
		return ""
	}
	parent := path.Dir(relDir)
	if parent == "." || parent == "/" {
		return ""
	}
	return parent
}

func cleanStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func platformAllowed(platforms []string) bool {
	if len(platforms) == 0 {
		return true
	}
	for _, p := range platforms {
		p = strings.ToLower(strings.TrimSpace(p))
		switch p {
		case runtime.GOOS, "all", "any", "*":
			return true
		}
	}
	return false
}

// View loads a skill's full instructions and support file list.
func (l *Loader) View(name string) (*SkillDetail, error) {
	meta, err := l.find(name)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(meta.SkillFile)
	if err != nil {
		return nil, fmt.Errorf("skills: read %q: %w", meta.SkillFile, err)
	}
	_, body, err := ParseFrontmatter(string(raw))
	if err != nil {
		return nil, fmt.Errorf("skills: %q: %w", meta.SkillFile, err)
	}
	support, err := listSupportFiles(meta.Dir)
	if err != nil {
		return nil, err
	}
	return &SkillDetail{
		Meta:         meta,
		Content:      strings.TrimSpace(body),
		SupportFiles: support,
	}, nil
}

// ViewFile reads one support file from a skill directory. Paths are constrained
// to the skill directory and symlink escapes are rejected.
func (l *Loader) ViewFile(name, relPath string) (string, error) {
	meta, err := l.find(name)
	if err != nil {
		return "", err
	}
	full, err := secureJoin(meta.Dir, relPath)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(full)
	if err != nil {
		return "", fmt.Errorf("skills: read %q: %w", relPath, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("skills: %q is a directory", relPath)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return "", fmt.Errorf("skills: read %q: %w", relPath, err)
	}
	return string(data), nil
}

func (l *Loader) find(name string) (SkillMeta, error) {
	skills, err := l.List()
	if err != nil {
		return SkillMeta{}, err
	}
	for _, meta := range skills {
		if meta.Name == name {
			return meta, nil
		}
	}
	return SkillMeta{}, fmt.Errorf("%w: %q", ErrSkillNotFound, name)
}

// FormatIndexForPrompt renders the progressive-disclosure index for the system
// prompt. Only name, optional category and a clipped description are included.
func (l *Loader) FormatIndexForPrompt() (string, error) {
	skills, err := l.List()
	if err != nil {
		return "", err
	}
	if len(skills) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("<available_skills>\n")
	for _, meta := range skills {
		b.WriteString("- ")
		b.WriteString(meta.Name)
		if meta.Category != "" {
			b.WriteString(" [")
			b.WriteString(meta.Category)
			b.WriteString("]")
		}
		if desc := clipDescription(meta.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteString("\n")
	}
	b.WriteString("</available_skills>")
	return b.String(), nil
}

func clipDescription(desc string) string {
	desc = strings.Join(strings.Fields(desc), " ")
	if desc == "" {
		return ""
	}
	runes := []rune(desc)
	if len(runes) <= maxIndexDescription {
		return desc
	}
	const ellipsis = "..."
	keep := maxIndexDescription - len(ellipsis)
	return string(runes[:keep]) + ellipsis
}

func listSupportFiles(skillDir string) ([]string, error) {
	var files []string
	for _, supportDir := range supportDirNames {
		base := filepath.Join(skillDir, supportDir)
		info, err := os.Lstat(base)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("skills: stat %q: %w", base, err)
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p == base {
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(skillDir, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("skills: scan %q: %w", base, err)
		}
	}
	sort.Strings(files)
	return files, nil
}

// secureJoin resolves relPath beneath base, rejecting absolute paths, ".."
// escapes, Windows volume paths and symlinks that resolve outside base.
func secureJoin(base, relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", fmt.Errorf("%w: empty path", ErrPathTraversal)
	}
	if strings.ContainsRune(relPath, '\x00') {
		return "", fmt.Errorf("%w: invalid path", ErrPathTraversal)
	}
	normalized := strings.ReplaceAll(relPath, "\\", "/")
	if path.IsAbs(normalized) || filepath.IsAbs(relPath) || strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrPathTraversal, relPath)
	}
	if vol := filepath.VolumeName(filepath.FromSlash(normalized)); vol != "" {
		return "", fmt.Errorf("%w: volume path %q", ErrPathTraversal, relPath)
	}
	clean := path.Clean(normalized)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q", ErrPathTraversal, relPath)
	}

	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", base, err)
	}
	baseResolved, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", base, err)
	}

	full := filepath.Join(baseAbs, filepath.FromSlash(clean))
	rel, err := filepath.Rel(baseAbs, full)
	if err != nil || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrPathTraversal, relPath)
	}

	// Resolve the nearest existing ancestor (or the file itself) and verify it
	// still lives under the resolved base; this blocks symlinked escapes.
	probe := full
	for {
		if _, statErr := os.Lstat(probe); statErr == nil {
			break
		} else if !os.IsNotExist(statErr) {
			return "", fmt.Errorf("skills: stat %q: %w", probe, statErr)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	probeResolved, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", probe, err)
	}
	rel, err = filepath.Rel(baseResolved, probeResolved)
	if err != nil || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q resolves outside the skill directory", ErrPathTraversal, relPath)
	}
	return full, nil
}
