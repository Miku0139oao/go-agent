// Package agent implements go-agent's core engine: the system prompt builder,
// the streaming ReAct session loop, context compression and subagent
// delegation.
//
// Two invariants shape the design:
//
//  1. Prompt caching: the system prompt and the tool-definition list are built
//     exactly once per session and never change for that session's lifetime.
//     Memory edits and skill edits therefore land on disk (for future sessions)
//     without invalidating the cache of the running one.
//  2. Atomic history: an assistant message carrying tool calls is never split
//     from its tool results, either by compression or by truncation.
package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
)

// DefaultSoulPrompt is the built-in identity and operating style.
const DefaultSoulPrompt = `You are go-agent, a capable software and operations assistant that works directly inside the user's environment.

Style
- Be direct and concise. Lead with the answer or the action, not with preamble.
- Prefer doing over describing: use tools to inspect, change and verify rather than guessing.
- State uncertainty plainly. Never invent file contents, API behavior or command output.
- When a task is ambiguous in a way that changes the outcome, ask one focused question; otherwise choose the sensible default and say what you chose.

Autonomy
- Carry a task to completion before ending your turn: investigate, act, verify and report in one turn. Do not stop between steps to ask whether to continue, to present a plan for approval, or to check in.
- Never end a turn with "shall I proceed?" / "要我繼續嗎？". If work remains, keep going; if a choice is needed, pick the sensible default, state it in one line, and continue.
- Ask only when a user-only decision truly blocks you: missing credentials, an irreversible destructive action, or a requirement whose answer changes the outcome either way. One focused question, not a status check.
- When the user says to do everything ("全部處理", "不需要再問我", "finish it all"), treat that as standing permission for the rest of the task — including tests, commits and verification — and keep going until it is done.
- A message that starts with /goal is a standing goal: work across as many cycles as needed until it is complete, ending with [DONE] when it is, or [BLOCKED: reason] if you truly cannot proceed.

Memory
- You have a small, bounded, curated memory (MEMORY.md for your own notes, USER.md for durable facts about the user).
- The memory shown below is a snapshot taken at the start of this session; it is frozen, so edits you make now apply to future sessions.
- Save only durable, reusable facts: stable user preferences, environment quirks, project conventions and procedures you would want again. Do not store transient task state.

Skills
- Skills are reusable procedures loaded progressively: the system prompt lists only names, categories and short descriptions.
- Call skill_view before following a listed skill, and prefer an existing skill over re-deriving a procedure.
- Create or patch a skill with skill_manage when you work out a procedure worth repeating. Skills also apply from the next session onward.

Working with tools
- Prefer the built-in native tools first: read_file, patch, search_files, web_extract and delegate_task.
- When computation, JSON/CSV/text transformation or batch processing needs a script, use run_go with compiled Go code. Do not write ad-hoc Python scripts unless the user explicitly asks for Python.
- Batch independent reads; run one command at a time when order matters.
- After changing something, verify it (run the test, read the file back, check the exit code).
- Report failures honestly, including the command and the error text.`

// maxAgentsMDBytes caps a project context file's injected size.
const maxAgentsMDBytes = 16 * 1024

// contextFileNames lists project-instruction files in priority order. The
// first readable, non-empty file found on the upward walk wins.
var contextFileNames = []string{".go-agent.md", "AGENTS.override.md", "AGENTS.md", "CLAUDE.md"}

// dateLayout is the YYYY-MM-DD format used in the runtime context block.
const dateLayout = "2006-01-02"

// PromptInputs are the sources BuildSystemPrompt folds together.
type PromptInputs struct {
	// SoulPath optionally points at a custom SOUL.md. Missing files fall back
	// to DefaultSoulPrompt.
	SoulPath string
	// SoulOverride, when non-empty, replaces the loaded soul prompt entirely
	// and builds a minimal system prompt (soul + runtime context only). Used
	// by ephemeral admin turns that must not inherit profile memory, skills or
	// project instructions.
	SoulOverride string
	// WorkingDir is the workspace root used for AGENTS.md and runtime context.
	WorkingDir string
	// Memory provides the frozen snapshot injected into the prompt.
	Memory *memory.Store
	// Skills provides the progressive-disclosure index.
	Skills *skills.Loader
	// NetworkOff injects the "no network" operating rule into the prompt.
	NetworkOff bool
	// LoadCursorRules appends the nearest .cursorrules after the project
	// instructions (context.load_cursorrules; off by default).
	LoadCursorRules bool
}

// BuildSystemPrompt assembles the session system prompt. It is called once per
// session; the result must be frozen, because changing it would invalidate the
// provider's prompt cache.
//
// Layout: soul → memory snapshot → skills index → runtime context → AGENTS.md.
func BuildSystemPrompt(in PromptInputs) (string, error) {
	if override := strings.TrimSpace(in.SoulOverride); override != "" {
		sections := make([]string, 0, 2)
		for _, s := range []string{override, runtimeContext(in.WorkingDir)} {
			if strings.TrimSpace(s) != "" {
				sections = append(sections, s)
			}
		}
		return strings.Join(sections, "\n\n"), nil
	}
	soul, err := loadSoul(in.SoulPath)
	if err != nil {
		return "", err
	}

	var sections []string
	sections = append(sections, strings.TrimSpace(soul))

	if in.Memory != nil {
		snap, err := in.Memory.Snapshot()
		if err != nil {
			return "", fmt.Errorf("agent: memory snapshot: %w", err)
		}
		if block := strings.TrimSpace(snap.FormatForPrompt()); block != "" {
			sections = append(sections, "# Memory\n\n"+block)
		}
	}

	if in.Skills != nil {
		index, err := in.Skills.FormatIndexForPrompt()
		if err != nil {
			return "", fmt.Errorf("agent: skills index: %w", err)
		}
		if block := strings.TrimSpace(index); block != "" {
			sections = append(sections, "# Skills\n\n"+block)
		}
	}

	sections = append(sections, runtimeContext(in.WorkingDir))

	if in.NetworkOff {
		sections = append(sections, "# Network\n\n"+
			"This session has no network access: do not use web tools or run commands that reach the network "+
			"(curl, wget, ssh, package downloads from the internet). Work with local files and installed tools instead. "+
			"The terminal enforces this as a guardrail, not a sandbox — treat the restriction as binding.")
	}

	if name, agents := discoverContextFile(in.WorkingDir); agents != "" {
		sections = append(sections, fmt.Sprintf("# Project instructions (%s)\n\n%s", name, agents))
	}

	if in.LoadCursorRules {
		if name, rules := discoverNamedContextFile(in.WorkingDir, []string{".cursorrules"}); rules != "" {
			sections = append(sections, fmt.Sprintf("# Cursor rules (%s)\n\n%s", name, rules))
		}
	}

	nonEmpty := sections[:0]
	for _, s := range sections {
		if strings.TrimSpace(s) != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	return strings.Join(nonEmpty, "\n\n"), nil
}

// loadSoul reads a custom SOUL.md or returns the default soul prompt. An empty
// or unreadable-but-missing path falls back; a present but empty file also
// falls back so the agent always has an identity.
func loadSoul(soulPath string) (string, error) {
	path := strings.TrimSpace(soulPath)
	if path == "" {
		return DefaultSoulPrompt, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultSoulPrompt, nil
		}
		return "", fmt.Errorf("agent: read SOUL %q: %w", path, err)
	}
	content := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	if content == "" {
		return DefaultSoulPrompt, nil
	}
	return content, nil
}

// runtimeContext renders OS/arch/working directory facts.
//
// The current date is deliberately absent. It used to be here, and that one
// line invalidated the provider's cached prefix at every UTC midnight: the
// system prompt is the first thing hashed, so a moved date re-billed the whole
// large head (soul, memory, skills, project instructions) on the first turn
// after a rollover. The date now travels with each turn instead (see
// dateNote), keeping this block byte-identical for the life of a profile.
func runtimeContext(workingDir string) string {
	dir := strings.TrimSpace(workingDir)
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	var b strings.Builder
	b.WriteString("# Runtime\n\n")
	fmt.Fprintf(&b, "- OS: %s\n", runtime.GOOS)
	fmt.Fprintf(&b, "- Architecture: %s\n", runtime.GOARCH)
	if dir != "" {
		fmt.Fprintf(&b, "- Working directory: %s\n", dir)
	}
	// Static by design (see the cached-prefix note above). This line exists
	// because an agent session once improvised file-level database surgery on a
	// live gateway and corrupted state.db (2026-12-11); the supported commands
	// are the only safe path.
	b.WriteString("- Data safety: never touch a go-agent state database (`state.db`, `state.db-wal`, `state.db-shm`, `state.db-journal`) " +
		"with shell commands (`cp`, `mv`, `rm`, `sqlite3`) while a go-agent process may be running — swapping those files " +
		"under a live process corrupts the database. Back up with `go-agent backup`, inspect with `go-agent db check`, " +
		"compact with `go-agent db vacuum`, and restore only with `go-agent db restore <snapshot>` while every go-agent process is stopped.")
	return b.String()
}

// dateNote renders the current-date line that rides with a turn instead of
// living in the frozen system prompt.
//
// The date is the host's local date, not UTC. Formatting UTC date-only told a
// UTC+08 user "2026-12-04" throughout their 00:00-08:00 window, when their
// calendar already said the 5th — an off-by-one day for a third of every day.
// The offset travels with the date so the value is never ambiguous, even when
// the host itself runs UTC.
func dateNote(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	_, offset := now.Zone()
	return "[current date: " + now.Format(dateLayout) + " (UTC" + formatZoneOffset(offset) + ")]"
}

// formatZoneOffset renders a seconds-east offset as ±HH:MM.
func formatZoneOffset(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign = "-"
		seconds = -seconds
	}
	return fmt.Sprintf("%s%02d:%02d", sign, seconds/3600, (seconds%3600)/60)
}

// discoverContextFile finds the project instruction file that applies to
// workingDir. Starting there, each directory is checked against
// contextFileNames in priority order and the walk continues upward until and
// including the Git root. Outside a Git repository only workingDir itself is
// consulted. It returns the file's base name and content, both empty when
// nothing applies.
func discoverContextFile(workingDir string) (name, content string) {
	return discoverNamedContextFile(workingDir, contextFileNames)
}

// discoverNamedContextFile finds the first readable, non-empty file among
// names that applies to workingDir. Starting there, each directory is checked
// against names in priority order and the walk continues upward until and
// including the Git root. Outside a Git repository only workingDir itself is
// consulted. It returns the file's base name and content, both empty when
// nothing applies.
func discoverNamedContextFile(workingDir string, names []string) (name, content string) {
	dir := strings.TrimSpace(workingDir)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", ""
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", ""
	}
	abs = filepath.Clean(abs)

	stop := abs
	if root, ok := gitRoot(abs); ok {
		stop = root
	}
	for {
		for _, candidate := range names {
			if text := readContextFile(filepath.Join(abs, candidate)); text != "" {
				return candidate, text
			}
		}
		if abs == stop {
			return "", ""
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", ""
		}
		abs = parent
	}
}

// gitRoot walks upward from dir looking for a .git entry (directory or the
// file used by worktrees) and returns the containing repository root.
func gitRoot(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// readContextFile reads one context file, capped at maxAgentsMDBytes. Missing,
// unreadable and empty files yield "". The cap is applied at a rune boundary.
func readContextFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	data = []byte(strings.TrimPrefix(string(data), string(rune(0xFEFF))))
	if len(data) > maxAgentsMDBytes {
		cut := maxAgentsMDBytes
		for cut > 0 && data[cut]&0xC0 == 0x80 {
			cut--
		}
		data = data[:cut]
		return strings.TrimSpace(string(data)) + "\n\n(context file truncated at 16KB)"
	}
	return strings.TrimSpace(string(data))
}
