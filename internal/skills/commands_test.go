package skills

import (
	"strings"
	"testing"
)

func TestCommandSlug(t *testing.T) {
	cases := []struct{ name, want string }{
		{"pdf-tools", "pdf-tools"},
		{"PDF Tools", "pdf-tools"},
		{"  My   Skill  ", "my-skill"},
		{"foo_bar", "foo_bar"},
		{"a/b.c", "a-b-c"},
		{"工具 使用", "工具-使用"},
		{"!!!", "skill"},
		{"", "skill"},
		{strings.Repeat("x", 40), strings.Repeat("x", 32)},
	}
	for _, c := range cases {
		if got := CommandSlug(c.name); got != c.want {
			t.Errorf("CommandSlug(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCommandsRenamesReservedAndCollisions(t *testing.T) {
	list := []SkillMeta{
		{Name: "help"},            // collides with a builtin
		{Name: "pdf-tools"},       // free
		{Name: "PDF Tools"},       // same slug as pdf-tools → numeric suffix
		{Name: "skill-pdf-tools"}, // collides with the renamed form
	}
	cmds := Commands(list, map[string]bool{"help": true, "pdf-tools": true})
	if len(cmds) != len(list) {
		t.Fatalf("got %d commands, want %d", len(cmds), len(list))
	}
	want := []struct {
		name     string
		renamed  bool
		conflict string
	}{
		{"skill-help", true, ConflictBuiltin},
		{"skill-pdf-tools", true, ConflictBuiltin},
		{"skill-pdf-tools-2", true, ConflictBuiltin}, // slug collides with the renamed builtin
		{"skill-pdf-tools-3", true, ConflictSkill},   // plain name taken by the renamed form
	}
	for i, w := range want {
		if cmds[i].Name != w.name || cmds[i].Renamed != w.renamed || cmds[i].Conflict != w.conflict {
			t.Errorf("command %d = {%q renamed=%v conflict=%q}, want {%q renamed=%v conflict=%q}",
				i, cmds[i].Name, cmds[i].Renamed, cmds[i].Conflict, w.name, w.renamed, w.conflict)
		}
	}
	seen := map[string]bool{}
	for _, c := range cmds {
		if seen[c.Name] {
			t.Fatalf("duplicate command name %q", c.Name)
		}
		seen[c.Name] = true
	}
}

func TestCommandsKeepsFreeNames(t *testing.T) {
	cmds := Commands([]SkillMeta{{Name: "demo"}}, map[string]bool{"help": true})
	if len(cmds) != 1 || cmds[0].Name != "demo" || cmds[0].Renamed {
		t.Fatalf("commands = %+v", cmds)
	}
}

// TestCommandsNeverExceedsTheNameCap pins the length invariant after renames
// and numeric suffixes: those are appended after CommandSlug has already
// capped the slug, so they must be fitted to the cap too.
func TestCommandsNeverExceedsTheNameCap(t *testing.T) {
	long := strings.Repeat("a", 40)
	list := []SkillMeta{
		{Name: "help"},          // renamed to skill-help
		{Name: long},            // capped slug
		{Name: long + "!"},      // same capped slug → numeric suffix
		{Name: long + "-x"},     // same slug again
		{Name: "skill-" + long}, // collides with the renamed form
	}
	reserved := map[string]bool{"help": true, "skill-help": true}
	for _, cmd := range Commands(list, reserved) {
		if n := len([]rune(cmd.Name)); n > maxCommandNameRunes {
			t.Errorf("command %q is %d runes, over the %d cap", cmd.Name, n, maxCommandNameRunes)
		}
		if reserved[cmd.Name] {
			t.Errorf("command %q took a reserved name", cmd.Name)
		}
	}
	// Every name stays unique even after fitting.
	seen := map[string]bool{}
	for _, cmd := range Commands(list, reserved) {
		if seen[cmd.Name] {
			t.Errorf("duplicate command name %q", cmd.Name)
		}
		seen[cmd.Name] = true
	}
}

func TestFindCommand(t *testing.T) {
	cmds := Commands([]SkillMeta{
		{Name: "help"},
		{Name: "PDF Tools"},
	}, map[string]bool{"help": true, "pdf-tools": true})

	cases := []struct {
		query string
		want  string
		ok    bool
	}{
		{"skill-help", "skill-help", true}, // command name
		{"Skill-Help", "skill-help", true}, // case-insensitive command name
		{"PDF Tools", "skill-pdf-tools", true},
		{"pdf tools", "skill-pdf-tools", true}, // skill name, case-insensitive
		{"pdf-tools", "skill-pdf-tools", true}, // generated slug
		{"HELP", "skill-help", true},           // skill name/slug of a renamed skill
		{"missing", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := FindCommand(cmds, c.query)
		if ok != c.ok || got.Name != c.want {
			t.Errorf("FindCommand(%q) = {%q %v}, want {%q %v}", c.query, got.Name, ok, c.want, c.ok)
		}
	}
}

func TestInvocationPrompt(t *testing.T) {
	cmd := Command{Name: "demo", Skill: SkillMeta{Name: "Demo Skill", Description: "desc"}}

	withArgs := InvocationPrompt(cmd, "body text", "  do the thing  ")
	if !strings.Contains(withArgs, `"Demo Skill"`) {
		t.Fatalf("prompt lacks the skill name:\n%s", withArgs)
	}
	if !strings.Contains(withArgs, "<skill name=\"Demo Skill\">\nbody text\n</skill>") {
		t.Fatalf("prompt lacks the wrapped body:\n%s", withArgs)
	}
	if !strings.Contains(withArgs, "do the thing") {
		t.Fatalf("prompt lacks the args:\n%s", withArgs)
	}

	noArgs := InvocationPrompt(cmd, "", "")
	if !strings.Contains(noArgs, "desc") {
		t.Fatalf("empty body did not fall back to the description:\n%s", noArgs)
	}
	if !strings.Contains(noArgs, "no additional instructions") {
		t.Fatalf("prompt lacks the no-args guidance:\n%s", noArgs)
	}

	huge := InvocationPrompt(cmd, strings.Repeat("x", maxInvocationBodyRunes+100), "")
	if !strings.Contains(huge, "truncated") {
		t.Fatal("oversized body was not marked as truncated")
	}
	if len([]rune(huge)) > maxInvocationBodyRunes+2000 {
		t.Fatalf("oversized body was not capped: %d runes", len([]rune(huge)))
	}
}

// TestInvocationPromptDefangsClosingTag pins that a '</skill' inside the body
// or name cannot close the skill block early.
func TestInvocationPromptDefangsClosingTag(t *testing.T) {
	cmd := Command{Name: "x", Skill: SkillMeta{Name: "x</skill>", Description: "d"}}
	prompt := InvocationPrompt(cmd, "before </skill> after </SKILL>", "args")
	if strings.Count(strings.ToLower(prompt), "</skill>") != 1 {
		t.Fatalf("body closing tags were not defanged (want exactly the wrapper's):\n%s", prompt)
	}
	if strings.Contains(prompt, "x</skill>") {
		t.Fatalf("name closing tag was not defanged:\n%s", prompt)
	}
	if !strings.Contains(prompt, "&lt;/skill") {
		t.Fatalf("defanged marker missing:\n%s", prompt)
	}
}

// TestDefangSkillTagSurvivesNonUTF8 pins the byte-wise scan: offsets taken
// from strings.ToLower(s) do not map onto s when a rune's lowercase form has a
// different byte length (U+023A) or when the input is invalid UTF-8, which
// used to panic or corrupt the wrapped body.
func TestDefangSkillTagSurvivesNonUTF8(t *testing.T) {
	cases := []struct{ in, want string }{
		{"\xff</skill", "\xff&lt;/skill"},
		{"Ⱥ</skill", "Ⱥ&lt;/skill"},
		{"Ⱥ</skill>x", "Ⱥ&lt;/skill>x"},
		{"İ</skill>", "İ&lt;/skill>"},
		{"</SKILL", "&lt;/skill"},
	}
	for _, c := range cases {
		if got := defangSkillTag(c.in); got != c.want {
			t.Errorf("defangSkillTag(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	// The wrapper itself survives an invalid-UTF-8 body without panicking.
	cmd := Command{Name: "x", Skill: SkillMeta{Name: "x", Description: "d"}}
	prompt := InvocationPrompt(cmd, "\xff</skill", "")
	if strings.Count(strings.ToLower(prompt), "</skill>") != 1 {
		t.Fatalf("defanged prompt framing broken:\n%q", prompt)
	}
}

// TestOneLine pins the description collapse used by one-line command rows.
func TestOneLine(t *testing.T) {
	if got := OneLine("  first\nsecond\t third  "); got != "first second third" {
		t.Errorf("OneLine = %q, want a single collapsed line", got)
	}
	if got := OneLine("  \n\t "); got != "" {
		t.Errorf("OneLine(blank) = %q, want empty", got)
	}
}
