package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/skills"
)

// ---------------------------------------------------------------------------
// skills_list
// ---------------------------------------------------------------------------

// SkillsListTool lists the progressive-disclosure skill index.
type SkillsListTool struct {
	loader *skills.Loader
}

// NewSkillsListTool creates a skills_list tool.
func NewSkillsListTool(loader *skills.Loader) *SkillsListTool {
	return &SkillsListTool{loader: loader}
}

// Name implements Tool.
func (t *SkillsListTool) Name() string { return "skills_list" }

// Description implements Tool.
func (t *SkillsListTool) Description() string {
	return "List installed skills (name, category and a short description). " +
		"The index is intentionally compact; call skill_view to load a skill's full instructions on demand."
}

// ParametersSchema implements Tool.
func (t *SkillsListTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *SkillsListTool) IsReadOnly() bool { return true }

// Execute implements Tool.
func (t *SkillsListTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	if t.loader == nil {
		return "", errors.New("skills_list: skills loader is not configured")
	}
	list, err := t.loader.List()
	if err != nil {
		return "", fmt.Errorf("skills_list: %w", err)
	}
	if len(list) == 0 {
		return "No skills are installed. Use skill_manage with action \"create\" to add one.", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d skill(s) available. Call skill_view with a name to load instructions.\n", len(list))
	for _, meta := range list {
		b.WriteString("- ")
		b.WriteString(meta.Name)
		if meta.Category != "" {
			fmt.Fprintf(&b, " [%s]", meta.Category)
		}
		if desc := strings.TrimSpace(meta.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		var details []string
		if len(meta.Tags) > 0 {
			details = append(details, "tags: "+strings.Join(meta.Tags, ", "))
		}
		if meta.Source != "" {
			details = append(details, "source: "+meta.Source)
		}
		if len(details) > 0 {
			b.WriteString(" (")
			b.WriteString(strings.Join(details, "; "))
			b.WriteString(")")
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

// ---------------------------------------------------------------------------
// skill_view
// ---------------------------------------------------------------------------

// SkillViewTool loads one skill's full instructions or a support file.
type SkillViewTool struct {
	loader *skills.Loader
	// OnUse, when set, is called after a skill loads successfully so callers
	// can record usage metadata for the curator.
	OnUse func(name string)
	// reads, when set, records what was loaded for unattended read-before-write
	// enforcement in skill_manage.
	reads *SkillReadTracker
}

// NewSkillViewTool creates a skill_view tool.
func NewSkillViewTool(loader *skills.Loader) *SkillViewTool {
	return &SkillViewTool{loader: loader}
}

// SetReadTracker makes the tool record successful loads in tracker.
func (t *SkillViewTool) SetReadTracker(tracker *SkillReadTracker) {
	t.reads = tracker
}

// Name implements Tool.
func (t *SkillViewTool) Name() string { return "skill_view" }

// Description implements Tool.
func (t *SkillViewTool) Description() string {
	return "Load a skill's full SKILL.md instructions, or one of its support files " +
		"(references/, scripts/, templates/, assets/) via the file argument."
}

// ParametersSchema implements Tool.
func (t *SkillViewTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "Skill name as listed by skills_list."},
			"file": map[string]any{"type": "string", "description": "Optional support file path relative to the skill directory, e.g. \"references/guide.md\"."},
		},
		"required":             []string{"name"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *SkillViewTool) IsReadOnly() bool { return true }

type skillViewArgs struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// Execute implements Tool.
func (t *SkillViewTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args skillViewArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("skill_view: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", errors.New("skill_view: name is required")
	}
	if t.loader == nil {
		return "", errors.New("skill_view: skills loader is not configured")
	}

	if file := strings.TrimSpace(args.File); file != "" {
		content, err := t.loader.ViewFile(name, file)
		if err != nil {
			return "", fmt.Errorf("skill_view: %w", err)
		}
		t.recordUse(name)
		t.recordRead(name, file)
		return fmt.Sprintf("# %s / %s\n\n%s", name, file, content), nil
	}

	detail, err := t.loader.View(name)
	if err != nil {
		return "", fmt.Errorf("skill_view: %w", err)
	}
	t.recordUse(name)
	t.recordRead(name, "")

	var b strings.Builder
	b.WriteString("# ")
	b.WriteString(detail.Meta.Name)
	if detail.Meta.Category != "" {
		fmt.Fprintf(&b, " [%s]", detail.Meta.Category)
	}
	b.WriteString("\n")
	if desc := strings.TrimSpace(detail.Meta.Description); desc != "" {
		fmt.Fprintf(&b, "Description: %s\n", desc)
	}
	if detail.Meta.Source != "" {
		fmt.Fprintf(&b, "Source: %s\n", detail.Meta.Source)
	}
	if detail.Meta.Dir != "" {
		fmt.Fprintf(&b, "Directory: %s\n", detail.Meta.Dir)
	}
	if len(detail.SupportFiles) > 0 {
		fmt.Fprintf(&b, "Support files: %s\n", strings.Join(detail.SupportFiles, ", "))
	} else {
		b.WriteString("Support files: (none)\n")
	}
	b.WriteString("\n")
	b.WriteString(detail.Content)
	return b.String(), nil
}

// recordUse notifies the usage recorder, if any.
func (t *SkillViewTool) recordUse(name string) {
	if t.OnUse != nil {
		t.OnUse(name)
	}
}

// recordRead marks the loaded file for unattended read-before-write checks.
func (t *SkillViewTool) recordRead(name, file string) {
	if t.reads != nil {
		t.reads.Record(name, file)
	}
}

// ---------------------------------------------------------------------------
// skill_manage
// ---------------------------------------------------------------------------

// SkillManageTool creates, patches, extends and deletes managed skills, and
// can install skills from GitHub or search the installed index.
type SkillManageTool struct {
	mgr *skills.Manager
	// InstallOptions overrides installer settings. Production uses the zero
	// value (GitHub defaults); tests point it at a local archive server.
	InstallOptions skills.InstallOptions
	// unattended, when non-nil, enables the background-reviewer restrictions:
	// skill deletion and installation are refused, and patch/write_file of an
	// existing file require that the file was loaded through skill_view during
	// the current review pass (the tracker records those loads).
	unattended *SkillReadTracker
	// Protection reports the user's pin/lock state for a skill. A lookup error
	// fails closed (the mutation is refused). Nil means no enforcement (tests
	// only; production registries wire it from the store).
	Protection func(ctx context.Context, name string) (pinned, locked bool, err error)
}

// NewSkillManageTool creates a skill_manage tool.
func NewSkillManageTool(mgr *skills.Manager) *SkillManageTool {
	return &SkillManageTool{mgr: mgr}
}

// SetUnattended switches the tool into unattended-review mode. tracker must be
// the same tracker given to the reviewer's skill_view tool.
func (t *SkillManageTool) SetUnattended(tracker *SkillReadTracker) {
	t.unattended = tracker
}

// Name implements Tool.
func (t *SkillManageTool) Name() string { return "skill_manage" }

// Description implements Tool.
func (t *SkillManageTool) Description() string {
	return "Create, maintain, install or search reusable procedural skills. " +
		"Actions: create (name, description, content), patch (name, old_text, new_text), " +
		"write_file (name, file_path under references|scripts|templates|assets, content), delete (name), " +
		"install (source: GitHub \"owner/repo\" or a github.com URL; the content is security-linted and the install is refused on warnings), " +
		"search (query: filters installed skills by name, category, description or tags). " +
		"Skill content is linted for prompt-injection and credential patterns; warnings are returned in the result. " +
		"Skills load into future sessions via the index; the current session's prompt snapshot is frozen."
}

// ParametersSchema implements Tool.
func (t *SkillManageTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":      map[string]any{"type": "string", "enum": []string{"create", "patch", "write_file", "delete", "install", "search"}, "description": "Operation to perform."},
			"name":        map[string]any{"type": "string", "description": "Skill slug matching ^[a-z0-9][a-z0-9_-]{0,63}$; required for create, patch, write_file and delete."},
			"category":    map[string]any{"type": "string", "description": "Optional category path, e.g. \"devops\" or \"devops/containers\" (create, install)."},
			"description": map[string]any{"type": "string", "description": "One-line description shown in the skill index (create)."},
			"content":     map[string]any{"type": "string", "description": "Markdown body of SKILL.md (create) or support file content (write_file)."},
			"old_text":    map[string]any{"type": "string", "description": "Exact text to replace (patch); must match exactly once."},
			"new_text":    map[string]any{"type": "string", "description": "Replacement text (patch)."},
			"file_path":   map[string]any{"type": "string", "description": "Support file path for write_file, e.g. \"references/notes.md\"."},
			"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional tags (create)."},
			"source":      map[string]any{"type": "string", "description": "GitHub source for install: \"owner/repo\", \"owner/repo/sub/path\", or a github.com URL."},
			"query":       map[string]any{"type": "string", "description": "Case-insensitive search text for search (name, category, description or tags)."},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

type skillManageArgs struct {
	Action      string   `json:"action"`
	Name        string   `json:"name"`
	Category    string   `json:"category"`
	Description string   `json:"description"`
	Content     string   `json:"content"`
	OldText     string   `json:"old_text"`
	NewText     string   `json:"new_text"`
	FilePath    string   `json:"file_path"`
	Tags        []string `json:"tags"`
	Source      string   `json:"source"`
	Query       string   `json:"query"`
}

// Execute implements Tool.
func (t *SkillManageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args skillManageArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("skill_manage: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		return "", errors.New("skill_manage: action is required (create, patch, write_file, delete, install or search)")
	}
	if t.mgr == nil {
		return "", errors.New("skill_manage: skills manager is not configured")
	}
	switch action {
	case "create", "patch", "write_file", "delete":
		if name == "" {
			return "", errors.New("skill_manage: name is required")
		}
		if err := t.checkProtection(ctx, name, action); err != nil {
			return "", err
		}
	}

	switch action {
	case "create":
		meta, warnings, err := t.mgr.Create(name, args.Category, args.Description, args.Content, args.Tags)
		if err != nil {
			return "", fmt.Errorf("skill_manage: create failed: %w", err)
		}
		var b strings.Builder
		if t.mgr.Staging() {
			fmt.Fprintf(&b, "Staged skill %q for approval; it is not created yet.", meta.Name)
			if meta.Category != "" {
				fmt.Fprintf(&b, " Requested category %q.", meta.Category)
			}
			b.WriteString("\nNote: skills.write_approval is on. The user reviews staged skills with /skills pending and approves them with /skills approve all. Do not retry staged writes.")
		} else {
			fmt.Fprintf(&b, "Created skill %q", meta.Name)
			if meta.Category != "" {
				fmt.Fprintf(&b, " in category %q", meta.Category)
			}
			fmt.Fprintf(&b, " at %s", meta.SkillFile)
		}
		appendLintWarnings(&b, warnings)
		return b.String(), nil

	case "patch":
		if args.OldText == "" {
			return "", errors.New("skill_manage: patch requires old_text")
		}
		if err := t.requireRead(name, ""); err != nil {
			return "", err
		}
		warnings, err := t.mgr.Patch(name, args.OldText, args.NewText)
		if err != nil {
			return "", fmt.Errorf("skill_manage: patch failed: %w", err)
		}
		var b strings.Builder
		if t.mgr.Staging() {
			fmt.Fprintf(&b, "Staged a patch for skill %q for approval; the file is unchanged.", name)
			b.WriteString("\nNote: skills.write_approval is on; review with /skills pending and approve with /skills approve all.")
		} else {
			fmt.Fprintf(&b, "Patched skill %q.", name)
		}
		appendLintWarnings(&b, warnings)
		return b.String(), nil

	case "write_file":
		if strings.TrimSpace(args.FilePath) == "" {
			return "", errors.New("skill_manage: write_file requires file_path")
		}
		if err := t.requireRead(name, args.FilePath); err != nil {
			return "", err
		}
		warnings, err := t.mgr.WriteSupportFile(name, args.FilePath, args.Content)
		if err != nil {
			return "", fmt.Errorf("skill_manage: write_file failed: %w", err)
		}
		var b strings.Builder
		if t.mgr.Staging() {
			fmt.Fprintf(&b, "Staged support file %q for skill %q for approval; nothing was written.", args.FilePath, name)
			b.WriteString("\nNote: skills.write_approval is on; review with /skills pending and approve with /skills approve all.")
		} else {
			fmt.Fprintf(&b, "Wrote support file %q for skill %q.", args.FilePath, name)
		}
		appendLintWarnings(&b, warnings)
		return b.String(), nil

	case "delete":
		if t.unattended != nil {
			return "", errors.New("skill_manage: the background reviewer may not delete skills; only the user can remove a skill")
		}
		if err := t.mgr.Delete(name); err != nil {
			return "", fmt.Errorf("skill_manage: delete failed: %w", err)
		}
		if t.mgr.Staging() {
			return fmt.Sprintf("Staged deletion of skill %q for approval; it still exists. Note: skills.write_approval is on; approve with /skills approve all.", name), nil
		}
		return fmt.Sprintf("Deleted skill %q.", name), nil

	case "install":
		if t.unattended != nil {
			return "", errors.New("skill_manage: the background reviewer may not install skills; ask the user to run `go-agent skills install <source>`")
		}
		return t.install(ctx, args)

	case "search":
		return t.search(args)

	default:
		return "", fmt.Errorf("skill_manage: unknown action %q (want create, patch, write_file, delete, install or search)", args.Action)
	}
}

// install downloads skills from GitHub into the primary skills directory. The
// security lint always runs with warnings refused: clearing a warning is a
// human decision made through `go-agent skills install --allow-warnings`.
// checkProtection enforces the user's pin/lock policy for a mutating action.
// Locked refuses every agent-initiated mutation (create included, so a locked
// record cannot be resurrected after its directory was removed); pinned refuses
// deletion only. A lookup error refuses the mutation: a corrupted protection
// state must never read as "unlocked".
func (t *SkillManageTool) checkProtection(ctx context.Context, name, action string) error {
	if t.Protection == nil {
		return nil
	}
	pinned, locked, err := t.Protection(ctx, name)
	if err != nil {
		return fmt.Errorf("skill_manage: cannot verify protection state for %q; refusing to modify: %w", name, err)
	}
	if locked {
		return fmt.Errorf("skill_manage: skill %q is locked by the user; the agent cannot change it. Do not retry or work around it; tell the user what you would change", name)
	}
	if pinned && action == "delete" {
		return fmt.Errorf("skill_manage: skill %q is pinned by the user; ask them to unpin it before deleting", name)
	}
	return nil
}

func (t *SkillManageTool) install(ctx context.Context, args skillManageArgs) (string, error) {
	source := strings.TrimSpace(args.Source)
	if source == "" {
		return "", errors.New("skill_manage: install requires source (GitHub owner/repo or URL)")
	}
	if t.mgr.Staging() {
		return "", errors.New("skill_manage: agent installs are disabled while skills.write_approval is on; ask the user to review the source and run `go-agent skills install <source>`")
	}
	opts := t.InstallOptions
	opts.Category = strings.TrimSpace(args.Category)
	installed, err := skills.InstallFromGitHub(ctx, t.mgr.PrimaryDir(), source, opts)
	if err != nil {
		if errors.Is(err, skills.ErrLintWarnings) {
			return "", fmt.Errorf("skill_manage: install refused because the content tripped the security lint; the user can review it and run `go-agent skills install %s --allow-warnings`: %w", source, err)
		}
		return "", fmt.Errorf("skill_manage: install failed: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Installed %d skill(s) from %s:\n", len(installed), source)
	for _, sk := range installed {
		fmt.Fprintf(&b, "- %s", sk.Name)
		if sk.Category != "" {
			fmt.Fprintf(&b, " [%s]", sk.Category)
		}
		fmt.Fprintf(&b, ": %s (%d file(s), %s)\n", sk.Description, sk.Files, sk.Dir)
		if t.mgr.OnCreate != nil {
			t.mgr.OnCreate(sk.Name)
		}
	}
	b.WriteString("Installed skills load into future sessions; this session's skill index is already fixed.")
	return b.String(), nil
}

// search filters the installed skill index by a case-insensitive query.
func (t *SkillManageTool) search(args skillManageArgs) (string, error) {
	query := strings.ToLower(strings.TrimSpace(args.Query))
	if query == "" {
		return "", errors.New("skill_manage: search requires query")
	}
	loader := t.mgr.Loader()
	if loader == nil {
		return "", errors.New("skill_manage: skills loader is not configured")
	}
	list, err := loader.List()
	if err != nil {
		return "", fmt.Errorf("skill_manage: search failed: %w", err)
	}
	var b strings.Builder
	matches := 0
	for _, meta := range list {
		haystack := strings.ToLower(strings.Join([]string{
			meta.Name, meta.Category, meta.Description, strings.Join(meta.Tags, " "),
		}, " "))
		if !strings.Contains(haystack, query) {
			continue
		}
		if matches == 0 {
			b.WriteString("Matching skills (call skill_view to load instructions):\n")
		}
		matches++
		b.WriteString("- ")
		b.WriteString(meta.Name)
		if meta.Category != "" {
			fmt.Fprintf(&b, " [%s]", meta.Category)
		}
		if desc := strings.TrimSpace(meta.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteString("\n")
	}
	if matches == 0 {
		return fmt.Sprintf("No skills match %q. Use skill_manage with action \"search\" and a broader query, \"install\" to add skills from GitHub, or \"create\" to write one.", strings.TrimSpace(args.Query)), nil
	}
	return b.String(), nil
}

// requireRead enforces read-before-write in unattended mode for targets that
// already exist; creating a brand-new support file cannot require a prior
// read. file "" means SKILL.md.
func (t *SkillManageTool) requireRead(name, file string) error {
	if t.unattended == nil {
		return nil
	}
	exists, err := t.mgr.FileExists(name, file)
	if err != nil {
		return fmt.Errorf("skill_manage: %w", err)
	}
	if !exists || t.unattended.Has(name, file) {
		return nil
	}
	target := "SKILL.md"
	example := fmt.Sprintf("skill_view with name %q", name)
	if strings.TrimSpace(file) != "" {
		target = fmt.Sprintf("file %q", file)
		example = fmt.Sprintf("skill_view with name %q and file %q", name, file)
	}
	return fmt.Errorf("skill_manage: unattended review must load the current %s of skill %q before writing it; call %s first, then retry", target, name, example)
}

// appendLintWarnings renders lint warnings, if any, into the tool result.
func appendLintWarnings(b *strings.Builder, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	b.WriteString("\nLint warnings:")
	for _, w := range warnings {
		b.WriteString("\n- ")
		b.WriteString(w)
	}
}
