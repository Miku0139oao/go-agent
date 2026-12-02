package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/skills"
)

// gatewayReservedCommands is every gateway slash command name (without the
// leading slash). Skills can never take one of these names; a colliding skill
// is exposed as /skill-<slug> instead, and the rename is shown by /skills.
func gatewayReservedCommands() map[string]bool {
	names := []string{
		"stop", "steer", "new", "reset", "status", "compress", "model",
		"skills", "skill", "memory", "undo", "retry", "export", "effort",
		"yolo", "clear", "btw", "bg", "mcp", "help",
	}
	reserved := make(map[string]bool, len(names))
	for _, name := range names {
		reserved[name] = true
	}
	return reserved
}

// skillNameSeparator marks the boundary between the skill name and the user's
// arguments in a native Discord /skill invocation. Discord delivers the name
// and args as separate options, but the adapter forwards commands as text; the
// separator survives that round trip and cannot be typed in a chat message, so
// the gateway can honor an autocomplete selection exactly even when the chosen
// name is a prefix of another skill's name. Text-channel commands carry no
// separator and fall back to longest-prefix resolution.
const skillNameSeparator = "\x00"

// gatewaySkillCommands maps the installed skills of res's home to command
// names for the gateway. The gateway answers /skill <name> rather than one
// command per skill, so these names are what /skills shows and what the user
// types.
func (r *Router) gatewaySkillCommands(res *Resources) ([]skills.Command, error) {
	if res.SkillsLoader == nil {
		return nil, nil
	}
	list, err := res.SkillsLoader.List()
	if err != nil {
		return nil, err
	}
	return skills.Commands(list, gatewayReservedCommands()), nil
}

// commandSkill implements "/skill <name> [args]": it loads the skill's full
// instructions into a normal turn together with the user's own request. The
// name may be the generated command name, the skill's exact name (including
// spaces) or its slug; the longest leading word run that resolves wins, so
// "/skill PDF Tools rotate it" works for a skill literally named "PDF Tools".
// Arguments keep their raw form — newlines, indentation and all — because they
// are handed to the model verbatim.
//
// ticket is the command message's own arrival slot, which the command keeps
// for the whole turn (it is not skipped like other commands'): anything sent
// after the command therefore still queues behind it, even while the skill
// lookup below does disk I/O.
func (r *Router) commandSkill(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, args string, ticket uint64) {
	res := r.resourcesFor(ch)
	if !r.midTurnSteers(ch) && ch.turnActive() {
		if pos := ch.arrival.position(ticket); pos > 0 {
			r.reply(ctx, adapter, msg.Target, fmt.Sprintf("Queued (#%d) — the current turn is still running.", pos))
		}
	}
	ch.arrival.wait(ticket)
	defer ch.arrival.done(ticket)

	if res.SkillsLoader == nil {
		r.reply(ctx, adapter, msg.Target, "Skills are not configured.")
		return
	}
	name, trailing, hasName := splitSkillArgs(args)
	if !hasName {
		r.reply(ctx, adapter, msg.Target, "Usage: /skill <name> [args] — send /skills for the installed list.")
		return
	}
	cmds, err := r.gatewaySkillCommands(res)
	if err != nil {
		r.reply(ctx, adapter, msg.Target, "Could not list skills: "+err.Error())
		return
	}
	chosen, ok := resolveSkillCommand(cmds, name)
	if !ok {
		r.reply(ctx, adapter, msg.Target, fmt.Sprintf("Unknown skill %q — send /skills for the installed list.", firstWord(name)))
		return
	}
	rest := strings.TrimSpace(name[chosen.consumed:])
	if trailing != "" {
		if rest != "" {
			rest += "\n"
		}
		rest += trailing
	}
	detail, err := res.SkillsLoader.View(chosen.cmd.Skill.Name)
	if err != nil {
		r.reply(ctx, adapter, msg.Target, "Could not load skill "+chosen.cmd.Skill.Name+": "+err.Error())
		return
	}
	prompt := skills.InvocationPrompt(chosen.cmd, detail.Content, rest)
	if res.Store != nil {
		_ = res.Store.RecordSkillUse(ctx, chosen.cmd.Skill.Name)
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	r.runTurnLocked(ctx, adapter, msg, ch, prompt)
}

// splitSkillArgs splits the raw command remainder into the part naming the
// skill and the trailing arguments verbatim. A native Discord invocation
// carries an explicit separator between the two; a text invocation does not,
// and the whole remainder is the name candidate (the resolver then reports how
// much of it the resolved name consumed).
func splitSkillArgs(args string) (name, trailing string, ok bool) {
	if idx := strings.Index(args, skillNameSeparator); idx >= 0 {
		name = strings.TrimSpace(args[:idx])
		trailing = args[idx+len(skillNameSeparator):] // verbatim: newlines preserved
		return name, trailing, name != ""
	}
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return "", "", false
	}
	return trimmed, "", true
}

// skillResolution is a resolved skill plus how many bytes of the name
// candidate its name consumed.
type skillResolution struct {
	cmd      skills.Command
	consumed int
}

// resolveSkillCommand resolves the skill name at the start of raw. The name may
// be the generated command name, the skill's exact name (spaces included) or
// its slug. The longest leading word run that resolves wins, so a skill
// literally named "PDF Tools" works when followed by arguments; consumed is
// the byte offset in raw just past the resolved name, keeping the arguments
// raw (newlines and indentation preserved). A native Discord invocation never
// reaches this heuristic: its exact selection arrives before skillNameSeparator.
func resolveSkillCommand(cmds []skills.Command, raw string) (skillResolution, bool) {
	words, ends := wordEnds(raw)
	if len(words) == 0 {
		return skillResolution{}, false
	}
	for i := len(words); i >= 1; i-- {
		if cmd, found := skills.FindCommand(cmds, strings.Join(words[:i], " ")); found {
			return skillResolution{cmd: cmd, consumed: ends[i-1]}, true
		}
	}
	return skillResolution{}, false
}

// wordEnds splits s into whitespace-separated words and returns each word's
// end byte offset (exclusive) in s.
func wordEnds(s string) (words []string, ends []int) {
	inWord := false
	start := 0
	for i, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if inWord {
				words = append(words, s[start:i])
				ends = append(ends, i)
				inWord = false
			}
			continue
		}
		if !inWord {
			start = i
			inWord = true
		}
	}
	if inWord {
		words = append(words, s[start:])
		ends = append(ends, len(s))
	}
	return words, ends
}

// firstWord returns the first whitespace-separated word of s.
func firstWord(s string) string {
	if fields := strings.Fields(s); len(fields) > 0 {
		return fields[0]
	}
	return s
}
