//go:build !tos

// Default build of the Discord gateway: the Tower of Saviors integration
// (identity bridge and quota gate, TOS slash commands, feedback prompts,
// minimal live style and the /checkup binding flow) is compiled out. Build
// with -tags tos to include it. This file supplies the inert counterparts the
// core gateway references; configuring TOS-only settings (tos_base_url, guild
// access mode, live_style: minimal) in a default build fails at startup
// instead of silently doing nothing.
package gateway

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// tosIdentity, tosIdentityEntry and guildMemberEntry keep the adapter's
// identity cache fields compiling; nothing populates them without the tos tag.
type tosIdentity struct {
	MCPToken    string
	MCPTokenExp time.Time
}

type tosIdentityEntry struct{}
type guildMemberEntry struct{}

// tosStartupCheck rejects TOS-only configuration when the integration is not
// compiled in, rather than starting a bot that silently ignores it.
func (a *DiscordAdapter) tosStartupCheck() error {
	if strings.TrimSpace(a.cfg.TOSBaseURL) != "" {
		return errors.New("discord: tos_base_url 已設定，但此建置未包含 TOS 整合；請以 `go build -tags tos` 重新編譯")
	}
	if a.cfg.GuildAccess() {
		return errors.New("discord: access_mode: guild 需要以 `go build -tags tos` 編譯的 go-agent")
	}
	if a.cfg.MinimalLive() {
		return errors.New("discord: live_style: minimal 需要以 `go build -tags tos` 編譯的 go-agent")
	}
	if strings.TrimSpace(a.cfg.LinkedRoleID) != "" {
		return errors.New("discord: linked_role_id 需要以 `go build -tags tos` 編譯的 go-agent")
	}
	return nil
}

func (a *DiscordAdapter) tosInternalToken() string { return "" }

func (a *DiscordAdapter) tosIdentityFor(context.Context, string, []string) (tosIdentity, error) {
	return tosIdentity{}, nil
}

func (a *DiscordAdapter) tosRolesFor(context.Context, *discord.Member, string) []string { return nil }

func (a *DiscordAdapter) chatTurnGate(context.Context, string, []string) (bool, string) {
	return true, ""
}

func (a *DiscordAdapter) userAllowed(_ context.Context, userID string) bool {
	return containsString(a.cfg.AllowedUserIDs, userID)
}

func (a *DiscordAdapter) SetQuotaStore(*store.Store)       {}
func (a *DiscordAdapter) SetEnvLookup(func(string) string) {}

// handleTOSComponent reports whether e is a TOS-only component interaction.
func (a *DiscordAdapter) handleTOSComponent(*events.ComponentInteractionCreate) bool { return false }

func (a *DiscordAdapter) onModalSubmit(*events.ModalSubmitInteractionCreate) {}

func (a *DiscordAdapter) startTOSBackground(context.Context) {}

func tosSlashCommands() []discord.ApplicationCommandCreate { return nil }

func isTOSSlashCommand(string) bool { return false }

func (a *DiscordAdapter) handleTOSSlash(context.Context, *events.ApplicationCommandInteractionCreate, discord.SlashCommandInteractionData, *chatFIFO, uint64) {
}

func minimalLiveText(text string) string { return text }

// filterPublicCommands keeps the core member-facing commands when
// public_commands is on in a default build.
func filterPublicCommands(commands []discord.ApplicationCommandCreate) []discord.ApplicationCommandCreate {
	keep := map[string]bool{"help": true, "status": true, "new": true, "reset": true, "stop": true}
	out := make([]discord.ApplicationCommandCreate, 0, len(keep))
	for _, cmd := range commands {
		if keep[strings.ToLower(cmd.CommandName())] {
			out = append(out, cmd)
		}
	}
	return out
}

// filterOperatorCommands keeps the full command set in a default build: there
// are no TOS-only commands to strip.
func filterOperatorCommands(commands []discord.ApplicationCommandCreate) []discord.ApplicationCommandCreate {
	return commands
}

// gatewayFeedbackRetention mirrors the feedback prompt retention so the
// delivery outbox's maintenance pass compiles without the tos tag.
const gatewayFeedbackRetention = 30 * 24 * time.Hour

func shouldPromptFeedback(error, bool, bool) bool { return false }

func (r *Router) promptFeedback(context.Context, Adapter, Target, FeedbackTurn) {}
