package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/skills"
)

// Skill slash commands: every installed skill is reachable as "/<slug> [args]"
// (renamed to "/skill-<slug>" when a builtin command owns the plain name).
// Invoking one loads the skill's SKILL.md into the model together with the
// user's instruction. The naming and prompt policy lives in internal/skills so
// the TUI, the gateway and Discord agree on it.

// builtinSlashNames is the set of builtin command names; skills never take one.
func builtinSlashNames() map[string]bool {
	registry := slashRegistry()
	reserved := make(map[string]bool, len(registry))
	for _, spec := range registry {
		reserved[spec.name] = true
	}
	return reserved
}

// skillCommandsFor derives the skill commands for a session, or nil when the
// session has no skill loader or the scan fails.
func skillCommandsFor(s *Session) []skills.Command {
	if s == nil || s.Opts.Skills == nil {
		return nil
	}
	list, err := s.Opts.Skills.List()
	if err != nil {
		return nil
	}
	return skills.Commands(list, builtinSlashNames())
}

// skillSummary renders a skill command's menu/help description, making a
// rename visible instead of letting the skill look shadowed.
func skillSummary(cmd skills.Command) string {
	desc := skills.OneLine(cmd.Skill.Description)
	if !cmd.Renamed {
		return desc
	}
	reason := "name already in use"
	if cmd.Conflict == skills.ConflictBuiltin {
		reason = "builtin command wins"
	}
	renamed := fmt.Sprintf("renamed from /%s (%s)", skills.CommandSlug(cmd.Skill.Name), reason)
	if desc == "" {
		return renamed
	}
	return desc + " — " + renamed
}

// skillSpecs converts skill commands into slash specs for the completion menu
// and the help text. They never carry a run function: invoking a skill starts
// a turn, so the TUI intercepts it before HandleSlashCommand.
func skillSpecs(cmds []skills.Command) []slashSpec {
	specs := make([]slashSpec, 0, len(cmds))
	for _, cmd := range cmds {
		specs = append(specs, slashSpec{
			name:    cmd.Name,
			usage:   "/" + cmd.Name + " [args]",
			summary: skillSummary(cmd),
			// Arguments are optional, so an exactly typed command runs on the
			// first Enter instead of parking in an argument phase.
			noArgs: true,
		})
	}
	return specs
}

// skillCmdsTTL bounds how long the cached skill command table is trusted.
// TUI-side mutations invalidate it explicitly; the TTL covers skills installed
// by another process (the CLI) while this TUI stays open.
const skillCmdsTTL = 5 * time.Second

// skillCommandList returns the session's skill commands, cached because the
// loader scans the disk and the completion menu re-queries on every keystroke.
func (m *Model) skillCommandList() []skills.Command {
	if !m.skillCmdsValid || time.Since(m.skillCmdsAt) > skillCmdsTTL {
		m.skillCmds = skillCommandsFor(m.sess)
		m.skillCmdsValid = true
		m.skillCmdsAt = time.Now()
	}
	return m.skillCmds
}

// invalidateSkillCommands drops the cached list after anything that may have
// installed, removed or renamed skills (a finished turn can run skill_manage;
// slash commands can approve staged writes).
func (m *Model) invalidateSkillCommands() { m.skillCmdsValid = false }

// skillCommandFor resolves a slash line's command word to a skill command.
// Only generated command names match here — builtins are checked first and a
// slash word never carries a skill name with spaces.
func (m *Model) skillCommandFor(line string) (skills.Command, bool) {
	name := slashName(line)
	if name == "" {
		return skills.Command{}, false
	}
	if _, builtin := slashSpecByName(name); builtin {
		return skills.Command{}, false
	}
	for _, cmd := range m.skillCommandList() {
		if strings.EqualFold(cmd.Name, name) {
			return cmd, true
		}
	}
	return skills.Command{}, false
}

// runSkillCommand starts a turn whose prompt is the skill's full instructions
// plus the typed arguments. The transcript shows the typed line, not the
// expanded prompt; expansion is skipped because a skill body is literal text.
func (m *Model) runSkillCommand(line string, cmd skills.Command) tea.Cmd {
	if m.sess.Runner == nil {
		m.appendNotice("no active session — use /new or /resume first")
		m.rerender()
		return nil
	}
	loader := m.sess.Opts.Skills
	if loader == nil {
		m.appendNotice("skills are not available in this session")
		m.rerender()
		return nil
	}
	detail, err := loader.View(cmd.Skill.Name)
	if err != nil {
		m.appendNotice("✗ " + err.Error())
		m.rerender()
		return nil
	}
	fields := strings.Fields(line)
	args := ""
	if len(fields) > 1 {
		args = strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
	}
	prompt := skills.InvocationPrompt(cmd, detail.Content, args)
	if m.sess.Opts.Store != nil {
		_ = m.sess.Opts.Store.RecordSkillUse(m.baseCtx, cmd.Skill.Name)
	}

	m.history = append(m.history, line)
	m.histIndex = len(m.history)
	m.follow = true
	m.focus = focusPrompt
	m.fullscreen = false
	m.turnStarts = append(m.turnStarts, len(m.items))
	m.items = append(m.items, &block{kind: blockUser, text: line, at: time.Now()})
	m.pendingImages = nil
	m.selected = -1
	m.activeAssistant = nil
	m.activeThinking = nil
	m.resetRefCompletion()
	m.rerender()
	return m.startTurn(prompt, false, nil)
}

// replSkillCommand resolves a slash line to a skill command in the plain REPL,
// which has no Model cache. Only generated command names match; builtins win.
func replSkillCommand(s *Session, line string) (skills.Command, bool) {
	name := slashName(line)
	if name == "" {
		return skills.Command{}, false
	}
	if _, builtin := slashSpecByName(name); builtin {
		return skills.Command{}, false
	}
	for _, cmd := range skillCommandsFor(s) {
		if strings.EqualFold(cmd.Name, name) {
			return cmd, true
		}
	}
	return skills.Command{}, false
}

// replSkillPrompt composes the turn prompt for a skill command line, mirroring
// the TUI path (view the skill, record the use).
func replSkillPrompt(ctx context.Context, s *Session, cmd skills.Command, line string) (string, error) {
	if s.Opts.Skills == nil {
		return "", fmt.Errorf("skills are not available in this session")
	}
	detail, err := s.Opts.Skills.View(cmd.Skill.Name)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(line)
	args := ""
	if len(fields) > 1 {
		args = strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
	}
	if s.Opts.Store != nil {
		_ = s.Opts.Store.RecordSkillUse(ctx, cmd.Skill.Name)
	}
	return skills.InvocationPrompt(cmd, detail.Content, args), nil
}
