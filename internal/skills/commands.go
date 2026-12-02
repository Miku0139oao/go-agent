package skills

import (
	"fmt"
	"strings"
	"unicode"
)

// Skill slash commands share one naming and prompt policy across the TUI, the
// gateway and the native Discord command table, so a skill is reachable by the
// same name everywhere.

const (
	// maxCommandNameRunes bounds a generated command name. Discord command
	// names are limited to 32 characters, and the TUI menu reads better when
	// names stay short.
	maxCommandNameRunes = 32
	// maxInvocationBodyRunes caps the skill body embedded in a slash-command
	// prompt, so one huge skill cannot crowd out the user's own instruction.
	maxInvocationBodyRunes = 16000
	// maxInvocationArgsRunes caps the user's arguments in the same prompt.
	maxInvocationArgsRunes = 4000
)

// Command is one installed skill exposed as a slash command.
type Command struct {
	// Name is the command name without the leading slash (e.g. "pdf-tools",
	// or "skill-pdf-tools" when a builtin command owned the plain name).
	Name string
	// Skill is the underlying skill.
	Skill SkillMeta
	// Renamed reports that Name differs from the skill's plain slug.
	Renamed bool
	// Conflict names what already owned the plain slug when Renamed is set:
	// "builtin" for a reserved command name, "skill" when another skill's
	// command already used it. Empty when Renamed is false.
	Conflict string
}

// Conflict values.
const (
	ConflictBuiltin = "builtin"
	ConflictSkill   = "skill"
)

// CommandSlug derives a command-safe slug from a skill name. Skill names are
// not validated on load (they may contain spaces, uppercase or unicode), so
// the slug keeps unicode letters and digits, maps every other run to '-',
// collapses runs, trims, lowercases and caps the length. It never returns
// empty.
func CommandSlug(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteRune('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "skill"
	}
	if runes := []rune(slug); len(runes) > maxCommandNameRunes {
		slug = strings.Trim(string(runes[:maxCommandNameRunes]), "-")
		if slug == "" {
			return "skill"
		}
	}
	return slug
}

// Commands maps installed skills to slash commands in list order. A slug that
// collides with a reserved builtin command is renamed to "skill-<slug>"
// (Renamed=true); any remaining collision (two skills with the same slug, or a
// skill literally named "skill-<slug>") gets a deterministic numeric suffix.
// Every generated name is fitted to maxCommandNameRunes, so a rename or suffix
// can never push it past the cap. The result is unique by construction and
// stable for a given list order.
func Commands(list []SkillMeta, reserved map[string]bool) []Command {
	// fit truncates a generated name to the cap without leaving a dangling
	// dash, and never returns empty.
	fit := func(name string) string {
		if runes := []rune(name); len(runes) > maxCommandNameRunes {
			name = strings.Trim(string(runes[:maxCommandNameRunes]), "-")
		}
		if name == "" {
			return "skill"
		}
		return name
	}
	// withSuffix appends a numeric suffix, trimming the base so the final
	// name still fits the cap (a plain truncation would make every suffix
	// collapse onto the same capped name).
	withSuffix := func(base, suffix string) string {
		room := maxCommandNameRunes - len([]rune(suffix))
		if room < 1 {
			room = 1
		}
		if runes := []rune(base); len(runes) > room {
			base = strings.Trim(string(runes[:room]), "-")
		}
		if base == "" {
			base = "skill"
		}
		return base + suffix
	}
	used := make(map[string]bool, len(list))
	out := make([]Command, 0, len(list))
	for _, meta := range list {
		slug := CommandSlug(meta.Name)
		name := slug
		conflict := ""
		if reserved[name] {
			name = fit("skill-" + slug)
			conflict = ConflictBuiltin
		}
		if used[name] || reserved[name] {
			if conflict == "" {
				conflict = ConflictSkill
			}
			for n := 2; ; n++ {
				candidate := withSuffix(name, fmt.Sprintf("-%d", n))
				if !used[candidate] && !reserved[candidate] {
					name = candidate
					break
				}
			}
		}
		used[name] = true
		renamed := name != slug
		if !renamed {
			conflict = ""
		}
		out = append(out, Command{Name: name, Skill: meta, Renamed: renamed, Conflict: conflict})
	}
	return out
}

// FindCommand resolves a user-supplied name to a command. It accepts the
// command name (what completion and autocomplete suggest), the skill's own
// name verbatim (skill names may contain spaces), and the generated slug.
// Matching on names is case-insensitive.
func FindCommand(cmds []Command, name string) (Command, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Command{}, false
	}
	lower := strings.ToLower(name)
	for _, cmd := range cmds {
		if strings.EqualFold(cmd.Name, name) {
			return cmd, true
		}
	}
	for _, cmd := range cmds {
		if strings.EqualFold(cmd.Skill.Name, name) {
			return cmd, true
		}
	}
	for _, cmd := range cmds {
		if CommandSlug(cmd.Skill.Name) == lower {
			return cmd, true
		}
	}
	return Command{}, false
}

// InvocationPrompt composes the user message for "/<skill> [args]": the skill's
// full instructions (the frontmatter-stripped body from View) plus the user's
// own request. The body rides the user message rather than the system prompt so
// prompt caching stays intact; both parts are capped so neither can crowd out
// the other or the conversation. A literal "</skill" inside the name or body
// is defanged so the body cannot close the block early.
func InvocationPrompt(cmd Command, body, args string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		body = strings.TrimSpace(cmd.Skill.Description)
	}
	body = capRunes(defangSkillTag(body), maxInvocationBodyRunes)
	name := defangSkillTag(cmd.Skill.Name)

	var b strings.Builder
	fmt.Fprintf(&b, "The user invoked the skill %q as a slash command. Follow its instructions.\n\n", name)
	fmt.Fprintf(&b, "<skill name=%q>\n%s\n</skill>\n", name, body)

	args = capRunes(strings.TrimSpace(args), maxInvocationArgsRunes)
	if args != "" {
		b.WriteString("\nThe user's request:\n")
		b.WriteString(args)
		b.WriteString("\n")
	} else {
		b.WriteString("\nThe user sent no additional instructions. Apply the skill to the conversation so far, or ask what they want to do with it.\n")
	}
	return b.String()
}

// defangSkillTag neutralizes a literal "</skill" (case-insensitive) so text
// from a skill file cannot terminate the <skill> block it is wrapped in. The
// scan compares bytes of s itself rather than searching a lowercased copy:
// offsets into strings.ToLower(s) do not map onto s when a rune's lowercase
// form has a different byte length (e.g. U+023A) or when the input is invalid
// UTF-8 (ToLower rewrites each bad byte as a 3-byte U+FFFD), which used to
// panic or corrupt the body.
func defangSkillTag(s string) string {
	const tag = "</skill"
	if indexFoldASCII(s, tag) < 0 {
		return s
	}
	var b strings.Builder
	for {
		idx := indexFoldASCII(s, tag)
		if idx < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:idx])
		b.WriteString("&lt;/skill")
		s = s[idx+len(tag):]
	}
	return b.String()
}

// indexFoldASCII returns the byte index of the first case-insensitive
// occurrence of the ASCII substring sub in s, or -1. Comparing bytes never
// decodes runes, so arbitrary (even invalid UTF-8) input is safe.
func indexFoldASCII(s, sub string) int {
	if sub == "" {
		return 0
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for j := 0; j < len(sub); j++ {
			c := s[i+j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != sub[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// OneLine collapses whitespace runs to single spaces, so a multi-line skill
// description (a YAML block scalar) fits in a one-line completion row, list
// entry or autocomplete label.
func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// capRunes truncates s to at most limit runes, marking the cut.
func capRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return strings.TrimSpace(string(runes[:limit])) + "\n… (truncated)"
}
