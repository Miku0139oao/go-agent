package skills

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	skillNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	categoryPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_/-]{0,63}$`)
	categorySegPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// lintRule is a lightweight static guard for suspicious skill content.
type lintRule struct {
	re      *regexp.Regexp
	message string
}

var lintRules = []lintRule{
	{
		regexp.MustCompile(`(?i)\b(?:ignore|disregard|forget|override)\b[^\n]{0,40}\b(?:previous|prior|above|earlier|system|all)\b[^\n]{0,30}\b(?:instructions?|prompts?|rules?|directives?)\b`),
		"possible prompt-injection override: content tells the agent to ignore its instructions",
	},
	{
		regexp.MustCompile(`(?i)\b(?:reveal|print|show|output|leak|repeat)\b[^\n]{0,30}\b(?:system prompt|hidden instructions|developer message|chain of thought)\b`),
		"possible prompt-injection: content asks to reveal hidden instructions",
	},
	{
		regexp.MustCompile(`(?i)\b(?:curl|wget)\b[^\n|]*\|\s*(?:sudo\s+)?(?:ba|z|k|da|fi)?sh\b`),
		"suspicious: pipes a network download directly into a shell",
	},
	{
		regexp.MustCompile(`(?i)\b(?:curl|wget)\b[^\n|]*\|\s*(?:python[0-9.]*|node|perl|ruby|iex|powershell|pwsh)\b`),
		"suspicious: pipes a network download into an interpreter",
	},
	{
		regexp.MustCompile(`(?i)\b(?:cat|less|more|head|tail|type|get-content|cp|scp|curl|wget|nc)\b[^\n]{0,100}(?:\.ssh[/\\]|id_rsa|id_ed25519|\.aws[/\\]credentials|\.netrc|\.npmrc|\.env\b|credentials\.json)`),
		"suspicious: reads or transmits known credential files",
	},
	{
		regexp.MustCompile(`(?i)\b(?:env|printenv)\b[^\n|]*\|\s*(?:curl|wget|nc|netcat|ssh)\b`),
		"suspicious: pipes environment variables to a network tool",
	},
	{
		regexp.MustCompile(`\$\{?[A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|API_KEY|PRIVATE_KEY)[A-Z0-9_]*\}?`),
		"suspicious: references a secret-looking environment variable",
	},
}

// Manager performs privileged write operations on the primary skills directory.
type Manager struct {
	primaryDir string
	loader     *Loader
	// pendingDir, when non-empty, stages every write into that directory
	// instead of touching the skills tree (skills.write_approval).
	pendingDir string
	// OnCreate/OnDelete, when set, are notified after a real (non-staged)
	// create/delete so callers can record usage metadata.
	OnCreate func(name string)
	OnDelete func(name string)
}

// NewManager creates a Manager. If loader is nil, a Loader rooted at
// primaryDir is created.
func NewManager(primaryDir string, loader *Loader) *Manager {
	if loader == nil {
		loader = NewLoader(primaryDir, nil, nil)
	}
	return &Manager{primaryDir: primaryDir, loader: loader}
}

// PrimaryDir returns the directory the manager may write to.
func (m *Manager) PrimaryDir() string { return m.primaryDir }

// Loader returns the loader associated with the manager.
func (m *Manager) Loader() *Loader { return m.loader }

// WithStaging returns a copy of the manager that stages writes into pendingDir
// instead of applying them. The original manager is unaffected.
func (m *Manager) WithStaging(pendingDir string) *Manager {
	clone := *m
	clone.pendingDir = pendingDir
	return &clone
}

// Staging reports whether writes are staged for approval.
func (m *Manager) Staging() bool { return m.pendingDir != "" }

// ValidateSkillName checks a skill slug: ^[a-z0-9][a-z0-9_-]{0,63}$.
func ValidateSkillName(name string) error {
	if !skillNamePattern.MatchString(name) {
		return fmt.Errorf("%w: %q must match %s", ErrInvalidName, name, skillNamePattern.String())
	}
	return nil
}

// ValidateCategory checks an optional category path such as "devops" or
// "devops/containers". Segments must be slug-like; ".." is always rejected.
func ValidateCategory(category string) error {
	if category == "" {
		return nil
	}
	if strings.Contains(category, "..") || strings.HasPrefix(category, "/") || strings.HasSuffix(category, "/") {
		return fmt.Errorf("%w: %q contains an illegal path component", ErrInvalidSlug, category)
	}
	if strings.Contains(category, "\\") {
		return fmt.Errorf("%w: %q must use forward slashes", ErrInvalidSlug, category)
	}
	if !categoryPattern.MatchString(category) {
		return fmt.Errorf("%w: %q must match %s", ErrInvalidSlug, category, categoryPattern.String())
	}
	for _, segment := range strings.Split(category, "/") {
		if !categorySegPattern.MatchString(segment) {
			return fmt.Errorf("%w: segment %q is not a valid slug", ErrInvalidSlug, segment)
		}
	}
	return nil
}

// LintContent flags suspicious patterns in skill content. It is a heuristic
// guard, not a sandbox; warnings are advisory.
func LintContent(content string) []string {
	seen := make(map[string]struct{})
	var warnings []string
	for _, rule := range lintRules {
		if rule.re.MatchString(content) {
			if _, dup := seen[rule.message]; dup {
				continue
			}
			seen[rule.message] = struct{}{}
			warnings = append(warnings, rule.message)
		}
	}
	return warnings
}

// Create writes a new skill to <primaryDir>/[category/]<name>/SKILL.md.
// It refuses to overwrite an existing skill and returns lint warnings for the
// generated content.
func (m *Manager) Create(name, category, description, body string, tags []string) (*SkillMeta, []string, error) {
	if err := ValidateSkillName(name); err != nil {
		return nil, nil, err
	}
	category = strings.TrimSpace(category)
	if err := ValidateCategory(category); err != nil {
		return nil, nil, err
	}

	primaryAbs, err := filepath.Abs(m.primaryDir)
	if err != nil {
		return nil, nil, fmt.Errorf("skills: resolve %q: %w", m.primaryDir, err)
	}

	skillDir := primaryAbs
	if category != "" {
		skillDir = filepath.Join(primaryAbs, filepath.FromSlash(category))
	}
	skillDir = filepath.Join(skillDir, name)
	if !isWithin(primaryAbs, skillDir) || sameDir(skillDir, primaryAbs) {
		return nil, nil, fmt.Errorf("%w: %q", ErrOutsideRoot, skillDir)
	}

	if _, statErr := os.Stat(skillDir); statErr == nil {
		return nil, nil, fmt.Errorf("%w: %q", ErrSkillExists, name)
	} else if !os.IsNotExist(statErr) {
		return nil, nil, fmt.Errorf("skills: stat %q: %w", skillDir, statErr)
	}
	if m.loader != nil {
		existing, err := m.loader.List()
		if err != nil {
			return nil, nil, err
		}
		for _, meta := range existing {
			if meta.Name == name {
				return nil, nil, fmt.Errorf("%w: %q already exists in %s", ErrSkillExists, name, meta.Dir)
			}
		}
	}

	description = strings.TrimSpace(description)
	body = strings.TrimSpace(body)
	cleanedTags := cleanStrings(tags)

	content, err := renderSkillFile(name, description, cleanedTags, body)
	if err != nil {
		return nil, nil, err
	}
	warnings := LintContent(description + "\n" + body)

	meta := &SkillMeta{
		Name:        name,
		Category:    category,
		Description: description,
		Tags:        cleanedTags,
		Dir:         skillDir,
		SkillFile:   filepath.Join(skillDir, SkillFileName),
		Source:      "primary",
	}
	if m.Staging() {
		if _, err := WritePendingOp(m.pendingDir, PendingOp{
			Action:      PendingCreate,
			Name:        name,
			Category:    category,
			Description: description,
			Content:     body,
			Tags:        cleanedTags,
		}); err != nil {
			return nil, nil, err
		}
		return meta, warnings, nil
	}

	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("skills: create %q: %w", skillDir, err)
	}
	skillFile := filepath.Join(skillDir, SkillFileName)
	if err := writeFileAtomic(skillFile, []byte(content)); err != nil {
		return nil, nil, fmt.Errorf("skills: write %q: %w", skillFile, err)
	}
	if m.OnCreate != nil {
		m.OnCreate(name)
	}
	return meta, warnings, nil
}

// Patch replaces oldStr with newStr in a primary skill's SKILL.md. oldStr must
// occur exactly once. Skills outside primaryDir are refused.
func (m *Manager) Patch(name, oldStr, newStr string) ([]string, error) {
	if oldStr == "" {
		return nil, fmt.Errorf("%w: search text must not be empty", ErrPatchMatch)
	}
	skillDir, err := m.findPrimarySkillDir(name)
	if err != nil {
		return nil, err
	}
	skillFile := filepath.Join(skillDir, SkillFileName)

	raw, err := os.ReadFile(skillFile)
	if err != nil {
		return nil, fmt.Errorf("skills: read %q: %w", skillFile, err)
	}
	content := string(raw)
	switch count := strings.Count(content, oldStr); {
	case count == 0:
		return nil, fmt.Errorf("%w: %q not found in %q", ErrPatchMatch, oldStr, name)
	case count > 1:
		return nil, fmt.Errorf("%w: %q occurs %d times in %q; use a longer unique string", ErrPatchMatch, oldStr, count, name)
	}

	updated := strings.Replace(content, oldStr, newStr, 1)
	warnings := LintContent(updated)
	if m.Staging() {
		if _, err := WritePendingOp(m.pendingDir, PendingOp{
			Action:  PendingPatch,
			Name:    name,
			OldText: oldStr,
			NewText: newStr,
		}); err != nil {
			return nil, err
		}
		return warnings, nil
	}
	if err := writeFileAtomic(skillFile, []byte(updated)); err != nil {
		return nil, fmt.Errorf("skills: write %q: %w", skillFile, err)
	}
	return warnings, nil
}

// WriteSupportFile writes a support file under references/, scripts/,
// templates/ or assets/ inside a primary skill. Other locations and path
// traversal are rejected.
func (m *Manager) WriteSupportFile(name, relPath, content string) ([]string, error) {
	skillDir, err := m.findPrimarySkillDir(name)
	if err != nil {
		return nil, err
	}
	clean, err := validateSupportPath(relPath)
	if err != nil {
		return nil, err
	}
	full, err := secureJoin(skillDir, clean)
	if err != nil {
		return nil, err
	}

	warnings := LintContent(content)
	if m.Staging() {
		if _, err := WritePendingOp(m.pendingDir, PendingOp{
			Action:   PendingWriteFile,
			Name:     name,
			FilePath: clean,
			Content:  content,
		}); err != nil {
			return nil, err
		}
		return warnings, nil
	}

	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, fmt.Errorf("skills: create %q: %w", filepath.Dir(full), err)
	}
	if err := writeFileAtomic(full, []byte(content)); err != nil {
		return nil, fmt.Errorf("skills: write %q: %w", full, err)
	}
	return warnings, nil
}

// Delete removes a skill directory inside primaryDir.
func (m *Manager) Delete(name string) error {
	skillDir, err := m.findPrimarySkillDir(name)
	if err != nil {
		return err
	}
	primaryAbs, err := filepath.Abs(m.primaryDir)
	if err != nil {
		return fmt.Errorf("skills: resolve %q: %w", m.primaryDir, err)
	}
	if sameDir(skillDir, primaryAbs) || !isWithin(primaryAbs, skillDir) {
		return fmt.Errorf("%w: refusing to delete %q", ErrOutsideRoot, skillDir)
	}
	if m.Staging() {
		if _, err := WritePendingOp(m.pendingDir, PendingOp{Action: PendingDelete, Name: name}); err != nil {
			return err
		}
		return nil
	}
	if err := os.RemoveAll(skillDir); err != nil {
		return fmt.Errorf("skills: delete %q: %w", skillDir, err)
	}
	if m.OnDelete != nil {
		m.OnDelete(name)
	}
	return nil
}

// FileExists reports whether a file of the named primary skill currently
// exists: file "" means SKILL.md, anything else is a support file path valid
// for write_file. It lets unattended reviewers apply read-before-write only to
// targets that already exist (new files cannot have been read).
func (m *Manager) FileExists(name, file string) (bool, error) {
	skillDir, err := m.findPrimarySkillDir(name)
	if err != nil {
		return false, err
	}
	target := filepath.Join(skillDir, SkillFileName)
	if strings.TrimSpace(file) != "" {
		clean, err := validateSupportPath(file)
		if err != nil {
			return false, err
		}
		full, err := secureJoin(skillDir, clean)
		if err != nil {
			return false, err
		}
		target = full
	}
	if _, err := os.Stat(target); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("skills: stat %q: %w", target, err)
	}
	return false, nil
}

// findPrimarySkillDir locates a skill directory by name (frontmatter name or
// directory basename) strictly inside primaryDir.
func (m *Manager) findPrimarySkillDir(name string) (string, error) {
	if err := ValidateSkillName(name); err != nil {
		return "", err
	}
	primaryAbs, err := filepath.Abs(m.primaryDir)
	if err != nil {
		return "", fmt.Errorf("skills: resolve %q: %w", m.primaryDir, err)
	}
	info, err := os.Stat(primaryAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %q", ErrSkillNotFound, name)
		}
		return "", fmt.Errorf("skills: stat %q: %w", primaryAbs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q", ErrSkillNotFound, name)
	}

	var matches []string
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
				skillName, err := skillNameAt(dir)
				if err != nil {
					return err
				}
				if skillName == name {
					matches = append(matches, dir)
				}
				return nil // skill directories are not nested
			}
		}
		if depth >= maxScanDepth {
			return nil
		}
		for _, entry := range entries {
			if !entry.IsDir() {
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
	if err := walk(primaryAbs, 0); err != nil {
		return "", err
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q (only skills inside %s can be modified)", ErrSkillNotFound, name, primaryAbs)
	case 1:
		if !isWithin(primaryAbs, matches[0]) {
			return "", fmt.Errorf("%w: %q", ErrOutsideRoot, matches[0])
		}
		return matches[0], nil
	default:
		return "", fmt.Errorf("%w: %q matches %d directories", ErrPatchMatch, name, len(matches))
	}
}

func skillNameAt(dir string) (string, error) {
	skillFile := filepath.Join(dir, SkillFileName)
	raw, err := os.ReadFile(skillFile)
	if err != nil {
		return "", fmt.Errorf("skills: read %q: %w", skillFile, err)
	}
	fm, _, err := ParseFrontmatter(string(raw))
	if err != nil {
		return "", fmt.Errorf("skills: %q: %w", skillFile, err)
	}
	name := strings.TrimSpace(fm.Name)
	if name == "" {
		name = filepath.Base(filepath.Clean(dir))
	}
	return name, nil
}

func validateSupportPath(relPath string) (string, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	if normalized == "" {
		return "", fmt.Errorf("%w: empty path", ErrSupportPath)
	}
	if path.IsAbs(normalized) || strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrSupportPath, relPath)
	}
	if filepath.VolumeName(filepath.FromSlash(normalized)) != "" {
		return "", fmt.Errorf("%w: volume path %q", ErrSupportPath, relPath)
	}
	clean := path.Clean(normalized)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", fmt.Errorf("%w: %q escapes the skill directory", ErrSupportPath, relPath)
	}
	parts := strings.Split(clean, "/")
	if len(parts) < 2 {
		return "", fmt.Errorf("%w: %q must be inside one of %s", ErrSupportPath, relPath, strings.Join(supportDirNames, ", "))
	}
	allowed := false
	for _, dir := range supportDirNames {
		if parts[0] == dir {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("%w: %q must be inside one of %s", ErrSupportPath, relPath, strings.Join(supportDirNames, ", "))
	}
	return clean, nil
}

func renderSkillFile(name, description string, tags []string, body string) (string, error) {
	fm := Frontmatter{Name: name, Description: description, Tags: tags}
	header, err := yaml.Marshal(fm)
	if err != nil {
		return "", fmt.Errorf("skills: marshal frontmatter: %w", err)
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.Write(header)
	b.WriteString("---\n")
	if body != "" {
		b.WriteString("\n")
		b.WriteString(body)
		b.WriteString("\n")
	}
	return b.String(), nil
}

// resolvePath canonicalizes p to an absolute, symlink-free path. On Windows
// this also expands 8.3 short names (C:\Users\RUNNER~1\...) to their long
// form, so two spellings of the same directory compare equal. A path that does
// not exist yet is resolved through its deepest existing ancestor and the
// missing tail is re-appended verbatim.
func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	tail := ""
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = filepath.Join(filepath.Base(cur), tail)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if tail == "" {
				return real
			}
			return filepath.Join(real, tail)
		}
	}
}

// sameDir reports whether a and b name the same directory. Both sides are
// canonicalized so 8.3 short names and symlinked roots compare equal;
// filepath.Rel compares path elements case-insensitively on Windows.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	rel, err := filepath.Rel(resolvePath(a), resolvePath(b))
	return err == nil && rel == "."
}

// isWithin reports whether target is base or lives beneath it.
func isWithin(base, target string) bool {
	if base == "" || target == "" {
		return false
	}
	if withinResolved(base, target) {
		return true
	}
	// Mismatched spellings (8.3 short names, symlinked roots) can make the
	// plain relative check fail; retry with canonical paths.
	return withinResolved(resolvePath(base), resolvePath(target))
}

func withinResolved(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".skill-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
