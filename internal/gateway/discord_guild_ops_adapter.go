package gateway

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
)

// This file implements the guild-operation half of DiscordManager on the
// Discord adapter: message deletion/purging/editing, pins, thread lists and
// updates, and the moderation actions (timeout, kick, ban, member and role
// management, search, audit log).

// DiscordDeleteMessage deletes one message.
func (a *DiscordAdapter) DiscordDeleteMessage(ctx context.Context, channelID, messageID string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return err
	}
	message, err := manageSnowflake("message id", messageID)
	if err != nil {
		return err
	}
	switch err := client.Rest.DeleteMessage(channel, message, rest.WithCtx(ctx)); {
	case err == nil, discordMessageGone(err):
		return nil
	default:
		return fmt.Errorf("delete message %s in channel %s: %w", messageID, channelID, err)
	}
}

// DiscordPurgeMessages deletes the newest limit messages of a channel. The
// listing page is fetched first; deletion reuses the /clear machinery (bulk
// pages with a per-message fallback for messages older than the bulk window).
func (a *DiscordAdapter) DiscordPurgeMessages(ctx context.Context, channelID string, limit int) (int, error) {
	client := a.client()
	if client == nil {
		return 0, errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return 0, err
	}
	messages, err := client.Rest.GetMessages(channel, 0, 0, 0, limit, rest.WithCtx(ctx))
	if err != nil {
		return 0, fmt.Errorf("read channel %s: %w", channelID, err)
	}
	ids := make([]snowflake.ID, 0, len(messages))
	for _, message := range messages {
		ids = append(ids, message.ID)
	}
	deleted, err := deleteDiscordMessages(ctx, client.Rest, channel, ids)
	if err != nil {
		return deleted, err
	}
	return deleted, nil
}

// DiscordEditMessage replaces a message's text. The caller keeps the text
// within one Discord message; the gateway's mention policy applies to edits
// too.
func (a *DiscordAdapter) DiscordEditMessage(ctx context.Context, channelID, messageID, text string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return err
	}
	message, err := manageSnowflake("message id", messageID)
	if err != nil {
		return err
	}
	if _, err := client.Rest.UpdateMessage(channel, message, newAgentUpdate(text), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("edit message %s in channel %s: %w", messageID, channelID, err)
	}
	return nil
}

// DiscordThreads lists one guild's active threads.
func (a *DiscordAdapter) DiscordThreads(ctx context.Context, guild string) ([]DiscordThreadInfo, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return nil, err
	}
	active, err := client.Rest.GetActiveGuildThreads(guildID, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("list active threads: %w", err)
	}
	out := make([]DiscordThreadInfo, 0, len(active.Threads))
	for _, thread := range active.Threads {
		meta := thread.ThreadMetadata
		out = append(out, DiscordThreadInfo{
			ID:           thread.ID().String(),
			Name:         thread.Name(),
			ParentID:     thread.ParentID().String(),
			Archived:     meta.Archived,
			Locked:       meta.Locked,
			MessageCount: thread.MessageCount,
		})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// DiscordUpdateThread renames/archives/locks a thread. Nil pointers leave the
// property unchanged; an empty name does too.
func (a *DiscordAdapter) DiscordUpdateThread(ctx context.Context, threadID, name string, archived, locked *bool) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	thread, err := manageSnowflake("thread id", threadID)
	if err != nil {
		return err
	}
	// UpdateChannel with GuildThreadUpdate accepts `name` on ordinary guild
	// channels too, so an unchecked call could rename a whole text channel.
	// Verify the target really is a thread first.
	channel, err := client.Rest.GetChannel(thread, rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("read thread %s: %w", threadID, err)
	}
	switch channel.Type() {
	case discord.ChannelTypeGuildNewsThread, discord.ChannelTypeGuildPublicThread, discord.ChannelTypeGuildPrivateThread:
	default:
		return fmt.Errorf("channel %s is not a thread (type %d); thread_update only changes threads", threadID, channel.Type())
	}
	update := discord.GuildThreadUpdate{Archived: archived, Locked: locked}
	if name != "" {
		update.Name = &name
	}
	if _, err := client.Rest.UpdateChannel(thread, update, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("update thread %s: %w", threadID, err)
	}
	return nil
}

// DiscordTimeoutMember times out (or, with minutes 0, clears the timeout of)
// a guild member. Discord caps the timeout at 28 days.
func (a *DiscordAdapter) DiscordTimeoutMember(ctx context.Context, guild, user string, minutes int) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	var update discord.MemberUpdate
	if minutes <= 0 {
		update.CommunicationDisabledUntil = omit.NewNilPtr[time.Time]()
	} else {
		until := time.Now().Add(time.Duration(minutes) * time.Minute)
		update.CommunicationDisabledUntil = omit.NewPtr(until)
	}
	if _, err := client.Rest.UpdateMember(guildID, userID, update, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("update the timeout of member %s: %w", user, err)
	}
	return nil
}

// DiscordKickMember removes a member from a guild.
func (a *DiscordAdapter) DiscordKickMember(ctx context.Context, guild, user, reason string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	opts := []rest.RequestOpt{rest.WithCtx(ctx)}
	if reason != "" {
		opts = append(opts, rest.WithReason(reason))
	}
	if err := client.Rest.RemoveMember(guildID, userID, opts...); err != nil {
		return fmt.Errorf("kick member %s: %w", user, err)
	}
	return nil
}

// DiscordBanMember bans a user, optionally deleting their recent messages.
func (a *DiscordAdapter) DiscordBanMember(ctx context.Context, guild, user string, deleteMessageSeconds int, reason string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	opts := []rest.RequestOpt{rest.WithCtx(ctx)}
	if reason != "" {
		opts = append(opts, rest.WithReason(reason))
	}
	if err := client.Rest.AddBan(guildID, userID, time.Duration(deleteMessageSeconds)*time.Second, opts...); err != nil {
		return fmt.Errorf("ban user %s: %w", user, err)
	}
	return nil
}

// DiscordUnbanMember lifts a guild ban.
func (a *DiscordAdapter) DiscordUnbanMember(ctx context.Context, guild, user string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	if err := client.Rest.DeleteBan(guildID, userID, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("unban user %s: %w", user, err)
	}
	return nil
}

// DiscordBans lists a guild's ban entries.
func (a *DiscordAdapter) DiscordBans(ctx context.Context, guild string, limit int) ([]DiscordBan, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return nil, err
	}
	bans, err := client.Rest.GetBans(guildID, 0, 0, limit, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("list bans: %w", err)
	}
	out := make([]DiscordBan, 0, len(bans))
	for _, ban := range bans {
		entry := DiscordBan{UserID: ban.User.ID.String(), Username: ban.User.Username}
		if ban.Reason != nil {
			entry.Reason = *ban.Reason
		}
		out = append(out, entry)
	}
	return out, nil
}

// DiscordMemberInfo reports one guild member, including role names.
func (a *DiscordAdapter) DiscordMemberInfo(ctx context.Context, guild, user string) (DiscordMember, error) {
	client := a.client()
	if client == nil {
		return DiscordMember{}, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return DiscordMember{}, err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return DiscordMember{}, err
	}
	member, err := client.Rest.GetMember(guildID, userID, rest.WithCtx(ctx))
	if err != nil {
		return DiscordMember{}, fmt.Errorf("read member %s: %w", user, err)
	}
	out := DiscordMember{
		ID:            member.User.ID.String(),
		Username:      member.User.Username,
		TimedOutUntil: member.CommunicationDisabledUntil,
	}
	if member.Nick != nil {
		out.Nick = *member.Nick
	}
	if member.JoinedAt != nil {
		out.JoinedAt = *member.JoinedAt
	}
	// Role names make the listing readable; a failed role read leaves the ids.
	names := map[snowflake.ID]string{}
	if roles, err := client.Rest.GetRoles(guildID, rest.WithCtx(ctx)); err == nil {
		for _, role := range roles {
			names[role.ID] = role.Name
		}
	}
	for _, roleID := range member.RoleIDs {
		if name, ok := names[roleID]; ok {
			out.Roles = append(out.Roles, name)
		} else {
			out.Roles = append(out.Roles, roleID.String())
		}
	}
	return out, nil
}

// DiscordSetMemberNickname sets (or, with an empty nickname, clears) another
// member's nickname.
func (a *DiscordAdapter) DiscordSetMemberNickname(ctx context.Context, guild, user, nickname string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	nick := nickname
	if _, err := client.Rest.UpdateMember(guildID, userID, discord.MemberUpdate{Nick: &nick}, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("update the nickname of member %s: %w", user, err)
	}
	return nil
}

// DiscordRoles lists a guild's roles, highest position first.
func (a *DiscordAdapter) DiscordRoles(ctx context.Context, guild string) ([]DiscordRole, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return nil, err
	}
	roles, err := client.Rest.GetRoles(guildID, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i].Position > roles[j].Position })
	out := make([]DiscordRole, 0, len(roles))
	for _, role := range roles {
		out = append(out, DiscordRole{
			ID:       role.ID.String(),
			Name:     role.Name,
			Color:    role.Color,
			Position: role.Position,
			Managed:  role.Managed,
		})
	}
	return out, nil
}

// DiscordAddMemberRole grants a role to a member.
func (a *DiscordAdapter) DiscordAddMemberRole(ctx context.Context, guild, user, role string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	roleID, err := manageSnowflake("role id", role)
	if err != nil {
		return err
	}
	if err := client.Rest.AddMemberRole(guildID, userID, roleID, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("add role %s to member %s: %w", role, user, err)
	}
	return nil
}

// DiscordRemoveMemberRole revokes a role from a member.
func (a *DiscordAdapter) DiscordRemoveMemberRole(ctx context.Context, guild, user, role string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	userID, err := manageSnowflake("user id", user)
	if err != nil {
		return err
	}
	roleID, err := manageSnowflake("role id", role)
	if err != nil {
		return err
	}
	if err := client.Rest.RemoveMemberRole(guildID, userID, roleID, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("remove role %s from member %s: %w", role, user, err)
	}
	return nil
}

// DiscordSearchMessages searches a guild's message index, optionally limited
// to one channel and one author.
func (a *DiscordAdapter) DiscordSearchMessages(ctx context.Context, guild, query, channelID, authorID string, limit int) ([]DiscordRecentMessage, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return nil, err
	}
	search := discord.GuildMessagesSearch{Content: query, Limit: limit}
	if strings.TrimSpace(channelID) != "" {
		channel, err := manageSnowflake("channel id", channelID)
		if err != nil {
			return nil, err
		}
		search.ChannelIDs = []snowflake.ID{channel}
	}
	if strings.TrimSpace(authorID) != "" {
		author, err := manageSnowflake("author id", authorID)
		if err != nil {
			return nil, err
		}
		search.AuthorIDs = []snowflake.ID{author}
	}
	// disgo retries HTTP 202 (guild message index not ready) indefinitely
	// until the context ends; bound it so the turn cannot hang for hours on a
	// guild Discord is still indexing.
	searchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := client.Rest.SearchGuildMessages(searchCtx, guildID, search, rest.WithCtx(searchCtx))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("search guild messages: Discord's message index is not ready yet (timed out after 30s); try again later or narrow the search")
		}
		return nil, fmt.Errorf("search guild messages: %w", err)
	}
	out := make([]DiscordRecentMessage, 0, len(result.Messages))
	for _, message := range result.Messages {
		out = append(out, discordRecentFromMessage(message))
	}
	return out, nil
}

// discordAuditActionName names the audit-log events an operator is likely to
// look for. disgo exposes the codes without names, so the common ones are
// mapped here; the rest render as "event N".
func discordAuditActionName(event discord.AuditLogEvent) string {
	switch event {
	case discord.AuditLogEventGuildUpdate:
		return "guild_update"
	case discord.AuditLogEventChannelCreate:
		return "channel_create"
	case discord.AuditLogEventChannelUpdate:
		return "channel_update"
	case discord.AuditLogEventChannelDelete:
		return "channel_delete"
	case discord.AuditLogEventMemberKick:
		return "member_kick"
	case discord.AuditLogEventMemberBanAdd:
		return "member_ban_add"
	case discord.AuditLogEventMemberBanRemove:
		return "member_ban_remove"
	case discord.AuditLogEventMemberUpdate:
		return "member_update"
	case discord.AuditLogEventMemberRoleUpdate:
		return "member_role_update"
	case discord.AuditLogEventRoleCreate:
		return "role_create"
	case discord.AuditLogEventRoleUpdate:
		return "role_update"
	case discord.AuditLogEventRoleDelete:
		return "role_delete"
	case discord.AuditLogEventMessageDelete:
		return "message_delete"
	case discord.AuditLogEventMessageBulkDelete:
		return "message_bulk_delete"
	case discord.AuditLogEventMessagePin:
		return "message_pin"
	case discord.AuditLogEventMessageUnpin:
		return "message_unpin"
	case discord.AuditLogThreadCreate:
		return "thread_create"
	case discord.AuditLogThreadUpdate:
		return "thread_update"
	case discord.AuditLogThreadDelete:
		return "thread_delete"
	default:
		return fmt.Sprintf("event %d", int(event))
	}
}

// DiscordAuditLog lists a guild's newest audit-log entries.
func (a *DiscordAdapter) DiscordAuditLog(ctx context.Context, guild string, limit int) ([]DiscordAuditEntry, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return nil, err
	}
	log, err := client.Rest.GetAuditLog(guildID, 0, 0, 0, 0, limit, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("read the audit log: %w", err)
	}
	names := map[snowflake.ID]string{}
	for _, user := range log.Users {
		names[user.ID] = user.Username
	}
	targets := map[snowflake.ID]string{}
	for _, user := range log.Users {
		targets[user.ID] = user.Username
	}
	for _, channel := range log.Threads {
		targets[channel.ID()] = channel.Name()
	}
	out := make([]DiscordAuditEntry, 0, len(log.AuditLogEntries))
	for _, entry := range log.AuditLogEntries {
		row := DiscordAuditEntry{
			ID:     entry.ID.String(),
			Action: discordAuditActionName(entry.ActionType),
			User:   names[entry.UserID],
		}
		if row.User == "" {
			row.User = entry.UserID.String()
		}
		if entry.TargetID != nil {
			row.Target = targets[*entry.TargetID]
			if row.Target == "" {
				row.Target = entry.TargetID.String()
			}
		}
		if entry.Reason != nil {
			row.Reason = *entry.Reason
		}
		// Audit-log entry IDs are snowflakes and carry their creation time.
		row.At = entry.ID.Time()
		out = append(out, row)
	}
	return out, nil
}
