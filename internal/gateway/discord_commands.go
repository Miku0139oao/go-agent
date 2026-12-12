package gateway

import (
	"context"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/skills"
)

// Native Discord application commands. The gateway's slash commands are
// published with Discord after Ready so they appear in Discord's "/" picker,
// and interaction events are translated back into the same "/command args"
// text the text pipeline already understands. Replies keep flowing through
// the normal SendText path, so a native command answers exactly like typing
// it: the interaction gets an ephemeral deferred response that is deleted
// once the command has been dispatched, and the answer arrives as an ordinary
// channel message.
const (
	// slashCommandRegisterTimeout bounds one command registration REST call.
	slashCommandRegisterTimeout = 30 * time.Second
	// slashInteractionCleanupTimeout bounds deleting the deferred ephemeral
	// placeholder after the command was dispatched.
	slashInteractionCleanupTimeout = 10 * time.Second
)

// discordSlashCommands returns the application commands registered with
// Discord. The set mirrors the router's text commands (see helpText).
func discordSlashCommands() []discord.ApplicationCommandCreate {
	choices := func(values ...string) []discord.ApplicationCommandOptionChoiceString {
		out := make([]discord.ApplicationCommandOptionChoiceString, 0, len(values))
		for _, value := range values {
			out = append(out, discord.ApplicationCommandOptionChoiceString{Name: value, Value: value})
		}
		return out
	}
	stringOption := func(name, description string, required bool, values ...string) discord.ApplicationCommandOption {
		option := discord.ApplicationCommandOptionString{
			Name:        name,
			Description: description,
			Required:    required,
		}
		if len(values) > 0 {
			option.Choices = choices(values...)
		}
		return option
	}
	return append([]discord.ApplicationCommandCreate{
		discord.SlashCommandCreate{Name: "help", Description: "List available commands"},
		discord.SlashCommandCreate{Name: "status", Description: "Show this chat's session, model and usage status"},
		discord.SlashCommandCreate{Name: "new", Description: "Start a fresh session"},
		discord.SlashCommandCreate{Name: "reset", Description: "Start a fresh session (alias for /new)"},
		discord.SlashCommandCreate{Name: "stop", Description: "Cancel the active turn"},
		discord.SlashCommandCreate{
			Name:        "steer",
			Description: "Redirect the active turn without restarting it",
			Options: []discord.ApplicationCommandOption{
				stringOption("guidance", "What the running turn should do instead", true),
			},
		},
		discord.SlashCommandCreate{Name: "compress", Description: "Compress conversation history now"},
		discord.SlashCommandCreate{
			Name:        "model",
			Description: "Switch model, or show the current one",
			Options: []discord.ApplicationCommandOption{
				stringOption("model", "Provider/model to switch to, e.g. openrouter:anthropic/claude-sonnet-4", false),
			},
		},
		discord.SlashCommandCreate{Name: "undo", Description: "Remove the last turn from history"},
		discord.SlashCommandCreate{Name: "retry", Description: "Undo the last turn and run its prompt again"},
		discord.SlashCommandCreate{Name: "export", Description: "Send the session transcript as Markdown"},
		discord.SlashCommandCreate{
			Name:        "effort",
			Description: "Show or set the reasoning effort",
			Options: []discord.ApplicationCommandOption{
				stringOption("level", "Reasoning effort", false, "off", "low", "medium", "high", "xhigh", "max"),
			},
		},
		discord.SlashCommandCreate{Name: "skills", Description: "List available skills"},
		discord.SlashCommandCreate{Name: "memory", Description: "Show MEMORY.md and USER.md snapshots"},
		discord.SlashCommandCreate{
			Name:        "yolo",
			Description: "Set the approval mode for this chat",
			Options: []discord.ApplicationCommandOption{
				stringOption("mode", "Approval mode", false, "on", "off", "ask", "ask-all", "deny"),
			},
		},
		discord.SlashCommandCreate{
			Name:        "clear",
			Description: "Delete recent chat messages and stored history",
			Options: []discord.ApplicationCommandOption{
				stringOption("confirm", "Add to actually delete", false, "confirm"),
			},
		},
		discord.SlashCommandCreate{
			Name:        "btw",
			Description: "Ask a read-only side question about this conversation",
			Options: []discord.ApplicationCommandOption{
				stringOption("question", "Question about the conversation so far", true),
			},
		},
		discord.SlashCommandCreate{
			Name:        "bg",
			Description: "Start a background subagent job",
			Options: []discord.ApplicationCommandOption{
				stringOption("task", "Task for the background job", true),
			},
		},
		discord.SlashCommandCreate{
			Name:        "mcp",
			Description: "List MCP servers and their tools",
			Options: []discord.ApplicationCommandOption{
				stringOption("server", "Show one server's tools", false),
			},
		},
		discord.SlashCommandCreate{
			Name:        "skill",
			Description: "Load an installed skill into the conversation",
			Options: []discord.ApplicationCommandOption{
				// One /skill command with autocomplete instead of one command
				// per skill: Discord caps global commands at 100, and the skill
				// library changes at runtime.
				discord.ApplicationCommandOptionString{
					Name:         "name",
					Description:  "Installed skill (start typing to search)",
					Autocomplete: true,
				},
				stringOption("args", "Extra instructions for this run", false),
			},
		},
	}, tosSlashCommands()...)
}

// discordCommandOptionOrder lists each command's options in the order they are
// appended to the synthesized text. Discord delivers options as a map, so the
// declaration order has to be restated here.
var discordCommandOptionOrder = map[string][]string{
	"steer":  {"guidance"},
	"model":  {"model"},
	"effort": {"level"},
	"yolo":   {"mode"},
	"clear":  {"confirm"},
	"btw":    {"question"},
	"bg":     {"task"},
	"mcp":    {"server"},
	"skill":  {"name", "args"},
}

// slashCommandText rebuilds the "/command args" text from an interaction so a
// native command runs through the same pipeline as typing it. For /skill the
// name and args options stay separated by skillNameSeparator: the gateway
// already knows which skill the user picked from autocomplete, and re-splitting
// the joined text could resolve a longer skill name that merely starts with
// the selected one.
func slashCommandText(data discord.SlashCommandInteractionData) string {
	name := strings.ToLower(strings.TrimSpace(data.CommandName()))
	var b strings.Builder
	b.WriteString("/")
	b.WriteString(name)
	wroteName := false
	for _, optionName := range discordCommandOptionOrder[name] {
		option, ok := data.Options[optionName]
		if !ok || option.Type != discord.ApplicationCommandOptionTypeString {
			continue
		}
		value := strings.TrimSpace(option.String())
		if value == "" {
			continue
		}
		sep := " "
		if name == "skill" {
			switch optionName {
			case "name":
				wroteName = true
			case "args":
				if !wroteName {
					// No skill name was chosen: keep the text as a bare
					// "/skill" so the gateway answers with its usage line.
					// A separator here would become part of the command token
					// (strings.Fields does not split on NUL) and the command
					// would never dispatch.
					continue
				}
				sep = skillNameSeparator
			}
		}
		b.WriteString(sep)
		b.WriteString(value)
	}
	return b.String()
}

// onApplicationCommand answers native Discord slash commands without blocking
// disgo's single gateway read loop.
func (a *DiscordAdapter) onApplicationCommand(e *events.ApplicationCommandInteractionCreate) {
	if e == nil {
		return
	}
	a.mu.Lock()
	ctx := a.runCtx
	started := a.started
	if started {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		order  *chatFIFO
		ticket uint64
	)
	if channelID := e.Channel().ID(); channelID != 0 && started {
		// A native command joins its channel's arrival queue like a message,
		// so it cannot overtake older messages still downloading. /stop and
		// the read-only listings (/help, /skills, /memory, /mcp) preempt the
		// queue and answer mid-turn; everything else, /steer included, keeps
		// message order (a /steer with no active turn becomes a prompt).
		preempt := false
		if e.Data != nil {
			preempt = preemptsArrivalQueue(e.Data.CommandName())
		}
		if !preempt {
			order = a.channelOrder(channelID.String())
			ticket = order.take()
		}
	}
	if !started {
		a.handleApplicationCommand(ctx, e, order, ticket)
		return
	}
	go func() {
		defer a.wg.Done()
		a.handleApplicationCommand(ctx, e, order, ticket)
	}()
}

// handleApplicationCommand turns one interaction into the synthetic text
// command it represents, holding the channel's arrival ticket until the
// router callback returns.
func (a *DiscordAdapter) handleApplicationCommand(ctx context.Context, e *events.ApplicationCommandInteractionCreate, order *chatFIFO, ticket uint64) {
	released := order == nil
	defer func() {
		if !released {
			order.skip(ticket)
		}
	}()
	if e == nil || e.Data == nil {
		return
	}
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		// Only slash commands are registered; nothing else to answer.
		return
	}
	channel := e.Channel().ID().String()
	isDM := e.GuildID() == nil
	user := e.User()

	if !a.allowedForCommand(ctx, user, channel, isDM) {
		// Still answer the interaction, or Discord shows "This interaction
		// failed" to the invoker.
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Only authorized users can use this bot.",
			Flags:   discord.MessageFlagEphemeral,
		}, rest.WithCtx(nonNilCtx(ctx)))
		return
	}

	// Public-mode tos commands answer here instead of being translated into
	// gateway text. handleTOSSlash owns the channel ticket, so mark it
	// released before handing off.
	if a.cfg.PublicCommands {
		if name := strings.ToLower(strings.TrimSpace(data.CommandName())); isTOSSlashCommand(name) {
			released = true
			a.handleTOSSlash(ctx, e, data, order, ticket)
			return
		}
	}

	a.mu.Lock()
	cb := a.onMessage
	a.mu.Unlock()
	if cb == nil {
		// Shutting down: answer before the token expires instead of deferring
		// a placeholder nobody will finish.
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "The bot is shutting down; try again shortly.",
			Flags:   discord.MessageFlagEphemeral,
		}, rest.WithCtx(nonNilCtx(ctx)))
		return
	}

	// Acknowledge before any queue wait: a running turn can hold this chat's
	// arrival ticket for minutes, far past Discord's 3-second window. The
	// ephemeral "thinking" placeholder is deleted below; the answer arrives
	// as a normal channel message through the router's usual reply path.
	if err := e.DeferCreateMessage(true, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		a.logf("discord: defer slash command /%s: %v", data.CommandName(), err)
	}

	dispatch := func(cb func(context.Context, IncomingMessage), in IncomingMessage) {
		if order != nil {
			order.wait(ticket)
			released = true
			defer order.done(ticket)
		}
		cb(ctx, in)
	}
	// The synthetic message carries no platform message ID: an interaction is
	// not a channel message, so a reply reference or inbound cursor pointing
	// at it would be wrong.
	dispatch(cb, IncomingMessage{
		Target: Target{
			Platform:    a.Name(),
			ChatID:      channel,
			UserID:      user.ID.String(),
			DisplayName: displayName(user),
		},
		Text:        slashCommandText(data),
		IsDM:        isDM,
		IsMentioned: true,
		Timestamp:   e.CreatedAt(),
	})

	// The deferred placeholder has served its purpose. Deleting it is best
	// effort: if the token already expired the invoker is left with a stale
	// ephemeral notice, which is harmless.
	if client := e.Client(); client != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), slashInteractionCleanupTimeout)
		defer cancel()
		if err := client.Rest.DeleteInteractionResponse(e.ApplicationID(), e.Token(), rest.WithCtx(cleanupCtx)); err != nil {
			a.logf("discord: delete slash command placeholder: %v", err)
		}
	}
}

// SkillLister supplies the installed skills for /skill autocomplete.
type SkillLister func() []skills.SkillMeta

const (
	// maxAutocompleteChoices is Discord's cap on autocomplete suggestions.
	maxAutocompleteChoices = 25
	// autocompleteNameRunes is Discord's cap on a choice's display name.
	autocompleteNameRunes = 100
	// autocompleteTimeout bounds answering one autocomplete interaction.
	autocompleteTimeout = 10 * time.Second
)

// SetSkillLister installs the source for /skill autocomplete choices. Nil
// leaves the name option free-form (a typed name still resolves).
func (a *DiscordAdapter) SetSkillLister(lister SkillLister) {
	a.mu.Lock()
	a.skillLister = lister
	a.mu.Unlock()
}

// onAutocompleteInteraction answers the /skill name option with the installed
// skill command names. Choice values are command names, not skill names: skill
// names may contain spaces, and the command name is what /skill resolves.
// The answer runs off disgo's gateway read loop so a slow skill scan cannot
// delay heartbeats or other events.
func (a *DiscordAdapter) onAutocompleteInteraction(e *events.AutocompleteInteractionCreate) {
	if e == nil || !strings.EqualFold(e.Data.CommandName, "skill") {
		return
	}
	focused, ok := e.Data.Option("name")
	if !ok || !focused.Focused {
		return
	}
	a.mu.Lock()
	lister := a.skillLister
	ctx := a.runCtx
	started := a.started
	a.mu.Unlock()
	answer := func() {
		reqCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), autocompleteTimeout)
		defer cancel()
		// Autocomplete interactions may omit the channel object; IsAllowed
		// falls back to the mention rule when no channel is attached.
		channel := ""
		if ch := e.Channel(); ch.MessageChannel != nil {
			channel = ch.ID().String()
		}
		var choices []discord.AutocompleteChoice
		if lister != nil && a.allowedForCommand(reqCtx, e.User(), channel, e.GuildID() == nil) {
			query := strings.ToLower(strings.TrimSpace(focused.String()))
			for _, cmd := range skills.Commands(lister(), gatewayReservedCommands()) {
				if len(choices) >= maxAutocompleteChoices {
					break
				}
				if !autocompleteMatches(cmd, query) {
					continue
				}
				label := cmd.Name
				if desc := skills.OneLine(cmd.Skill.Description); desc != "" {
					label += " — " + desc
				}
				choices = append(choices, discord.AutocompleteChoiceString{
					Name:  clipAutocompleteName(label),
					Value: cmd.Name,
				})
			}
		}
		if err := e.AutocompleteResult(choices, rest.WithCtx(reqCtx)); err != nil {
			a.logf("discord: answer /skill autocomplete: %v", err)
		}
	}
	if !started {
		answer()
		return
	}
	go answer()
}

// autocompleteMatches filters a skill command by the focused query: empty
// shows everything, otherwise the command name, the skill's own name or its
// description must contain the query.
func autocompleteMatches(cmd skills.Command, query string) bool {
	if query == "" {
		return true
	}
	if strings.Contains(strings.ToLower(cmd.Name), query) {
		return true
	}
	if strings.Contains(strings.ToLower(cmd.Skill.Name), query) {
		return true
	}
	return strings.Contains(strings.ToLower(cmd.Skill.Description), query)
}

// clipAutocompleteName caps a choice label at Discord's 100-rune limit.
func clipAutocompleteName(label string) string {
	runes := []rune(label)
	if len(runes) <= autocompleteNameRunes {
		return label
	}
	return strings.TrimSpace(string(runes[:autocompleteNameRunes-1])) + "…"
}

// startCommandRegistration publishes the command set after Ready without
// blocking the gateway read loop. It registers once per adapter run: Ready
// fires again on every reconnect, but the set only changes when the process
// restarts, and SetGlobalCommands replaces the whole global set (so re-sending
// the same list would be idempotent anyway).
func (a *DiscordAdapter) startCommandRegistration(ctx context.Context, appID snowflake.ID, guilds []discord.UnavailableGuild) {
	if appID == 0 || !a.cfg.SlashCommandsEnabled() {
		return
	}
	a.mu.Lock()
	if a.commandsRegistered {
		a.mu.Unlock()
		return
	}
	a.commandsRegistered = true
	started := a.started
	if started {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	run := func() {
		if a.registerSlashCommands(ctx, appID, guilds) {
			return
		}
		// Leave the flag unset so the next Ready retries. A registration that
		// failed on a laggy start used to stay missing until the next process
		// restart, with no log line anywhere.
		a.mu.Lock()
		a.commandsRegistered = false
		a.mu.Unlock()
	}
	if !started {
		run()
		return
	}
	go func() {
		defer a.wg.Done()
		run()
	}()
}

// registerSlashCommands pushes the command set to Discord: once globally (the
// set DMs and all guilds fall back to) and once per guild (guild-scoped
// commands appear instantly instead of waiting for global propagation).
// Failures are logged, not fatal: the text commands keep working either way.
// It reports whether every publish call succeeded so the caller can retry on
// the next Ready.
func (a *DiscordAdapter) registerSlashCommands(ctx context.Context, appID snowflake.ID, guilds []discord.UnavailableGuild) bool {
	client := a.client()
	if client == nil {
		return false
	}
	commands := discordSlashCommands()
	if a.cfg.PublicCommands {
		// Public servers get the member-facing set only: operator commands
		// (/steer, /yolo, /skill, …) stay off the picker.
		commands = filterPublicCommands(commands)
	} else {
		// Public-command registration is opt-in: without it the tos commands
		// must not appear at all.
		commands = filterOperatorCommands(commands)
	}
	ok := true
	if !a.publishCommands(ctx, "global", func(regCtx context.Context) error {
		_, err := client.Rest.SetGlobalCommands(appID, commands, rest.WithCtx(regCtx))
		return err
	}) {
		ok = false
	}
	for _, guild := range guilds {
		// READY lists every guild as unavailable until its GUILD_CREATE
		// arrives, and guild-scoped registration only needs the ID, so
		// unavailable guilds are registered too. Skipping them left only the
		// global set, which Discord propagates for up to an hour — the
		// commands looked missing in the meantime.
		if guild.ID == 0 {
			continue
		}
		guildID := guild.ID
		if !a.publishCommands(ctx, "guild "+guildID.String(), func(regCtx context.Context) error {
			_, err := client.Rest.SetGuildCommands(appID, guildID, commands, rest.WithCtx(regCtx))
			return err
		}) {
			ok = false
		}
	}
	return ok
}

// publishCommands runs one registration call, retrying transient failures
// before giving up. Registration happens once per process; without the retry
// a single failed REST call on a flaky start left the slash commands missing
// until the gateway was restarted again.
func (a *DiscordAdapter) publishCommands(ctx context.Context, label string, fn func(context.Context) error) bool {
	for attempt := 1; attempt <= 3; attempt++ {
		regCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), slashCommandRegisterTimeout)
		err := fn(regCtx)
		cancel()
		if err == nil {
			return true
		}
		if attempt == 3 {
			a.logf("discord: register %s slash commands: %v", label, err)
			return false
		}
		delay := time.Duration(attempt) * a.registerRetryDelay
		if delay <= 0 {
			continue
		}
		select {
		case <-time.After(delay):
		case <-nonNilCtx(ctx).Done():
			return false
		}
	}
	return false
}

// preemptsArrivalQueue reports whether a native slash command answers without
// joining its channel's arrival queue. /stop and the read-only listings
// (/help, /skills, /memory, /mcp) answer immediately even mid-turn; every
// other command queues like a message so it cannot overtake an earlier message
// (notably /steer with no active turn, which becomes an ordinary prompt).
func preemptsArrivalQueue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "stop", "help", "skills", "memory", "mcp":
		return true
	}
	return false
}
