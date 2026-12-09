package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// This file holds the discord_manage actions that operate a guild and its
// channels: message fetch/delete/purge/edit, pins, thread lists and updates,
// moderation (timeout/kick/ban), member and role management, search and the
// audit log.

// message returns one message by id.
func (t *discordManageTool) message(ctx context.Context, in discordManageArgs) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	messageID, err := t.resolveMessage(channel, in.Message)
	if err != nil {
		return "", err
	}
	m, err := t.cfg.manager.DiscordGetMessage(ctx, channel, messageID)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	when := m.At.Local().Format("2006-01-02 15:04")
	return fmt.Sprintf("Message %s in channel %s:\n%s  %s: %s", m.ID, channel, when, m.Author, m.Content), nil
}

// pins lists the pinned messages of a channel.
func (t *discordManageTool) pins(ctx context.Context, in discordManageArgs) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	messages, err := t.cfg.manager.DiscordPinnedMessages(ctx, channel)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(messages) == 0 {
		return fmt.Sprintf("No pinned messages in channel %s.", channel), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Pinned messages in channel %s (%d):", channel, len(messages))
	for _, m := range messages {
		when := m.At.Local().Format("01-02 15:04")
		fmt.Fprintf(&b, "\n- %s  %s  %s: %s", m.ID, when, m.Author, m.Content)
	}
	return b.String(), nil
}

// unreact removes the bot's own reaction from a message.
func (t *discordManageTool) unreact(ctx context.Context, in discordManageArgs) (string, error) {
	emoji := strings.TrimSpace(in.Emoji)
	if emoji == "" {
		return "", errors.New("discord_manage: unreact requires emoji")
	}
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	message, err := t.resolveMessage(channel, in.Message)
	if err != nil {
		return "", err
	}
	if err := t.cfg.manager.DiscordRemoveReaction(ctx, channel, message, emoji); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Removed the %s reaction from message %s in channel %s.", emoji, message, channel), nil
}

// deleteMessage deletes one message.
func (t *discordManageTool) deleteMessage(ctx context.Context, in discordManageArgs) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	message, err := t.resolveMessage(channel, in.Message)
	if err != nil {
		return "", err
	}
	if err := t.cfg.manager.DiscordDeleteMessage(ctx, channel, message); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: deleted message %s in channel %s", message, channel)
	}
	return fmt.Sprintf("Deleted message %s in channel %s.", message, channel), nil
}

// purge deletes the newest messages of a channel.
func (t *discordManageTool) purge(ctx context.Context, in discordManageArgs) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > maxDiscordPurgeLimit {
		return "", fmt.Errorf("discord_manage: purge is capped at %d messages per call", maxDiscordPurgeLimit)
	}
	deleted, err := t.cfg.manager.DiscordPurgeMessages(ctx, channel, limit)
	if err != nil {
		return "", fmt.Errorf("discord_manage: deleted %d message(s) before the purge failed: %w", deleted, err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: purged %d message(s) from channel %s", deleted, channel)
	}
	return fmt.Sprintf("Deleted %d message(s) from channel %s.", deleted, channel), nil
}

// edit replaces a message's text.
func (t *discordManageTool) edit(ctx context.Context, in discordManageArgs) (string, error) {
	text := redact.Redact(strings.TrimSpace(in.Text))
	if text == "" {
		return "", errors.New("discord_manage: edit requires text")
	}
	if count := utf8.RuneCountInString(text); count > maxDiscordEditRunes {
		return "", fmt.Errorf("discord_manage: edit text is capped at %d characters, got %d", maxDiscordEditRunes, count)
	}
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	// Edit only ever works on the bot's own messages, so it cannot take the
	// turn trigger as a default (that message belongs to the user).
	message := strings.TrimSpace(in.Message)
	if message == "" {
		return "", errors.New("discord_manage: edit requires message: the id of the bot's own message to edit (see recent)")
	}
	if err := t.cfg.manager.DiscordEditMessage(ctx, channel, message, text); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Edited message %s in channel %s.", message, channel), nil
}

// threads lists a guild's active threads.
func (t *discordManageTool) threads(ctx context.Context, in discordManageArgs) (string, error) {
	threads, err := t.cfg.manager.DiscordThreads(ctx, strings.TrimSpace(in.Guild))
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(threads) == 0 {
		return "No active threads.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Active threads (%d):", len(threads))
	for _, thread := range threads {
		state := ""
		if thread.Archived {
			state += " [archived]"
		}
		if thread.Locked {
			state += " [locked]"
		}
		fmt.Fprintf(&b, "\n- %s  %s (parent %s, %d messages)%s", thread.ID, thread.Name, thread.ParentID, thread.MessageCount, state)
	}
	return b.String(), nil
}

// threadUpdate renames/archives/locks a thread.
func (t *discordManageTool) threadUpdate(ctx context.Context, in discordManageArgs) (string, error) {
	threadID, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(in.Name)
	if name != "" {
		if count := utf8.RuneCountInString(name); count < 1 || count > 100 {
			return "", fmt.Errorf("discord_manage: thread_update name must be 1-100 characters, got %d", count)
		}
	}
	if name == "" && in.Archived == nil && in.Locked == nil {
		return "", errors.New("discord_manage: thread_update needs at least one of name, archived or locked")
	}
	if err := t.cfg.manager.DiscordUpdateThread(ctx, threadID, name, in.Archived, in.Locked); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	var changes []string
	if name != "" {
		changes = append(changes, fmt.Sprintf("renamed to %q", name))
	}
	if in.Archived != nil {
		if *in.Archived {
			changes = append(changes, "archived")
		} else {
			changes = append(changes, "unarchived")
		}
	}
	if in.Locked != nil {
		if *in.Locked {
			changes = append(changes, "locked")
		} else {
			changes = append(changes, "unlocked")
		}
	}
	return fmt.Sprintf("Thread %s %s.", threadID, strings.Join(changes, ", ")), nil
}

// timeout times out a guild member, or clears an active timeout.
func (t *discordManageTool) timeout(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: timeout requires user (a Discord user ID)")
	}
	if in.Minutes == nil {
		return "", errors.New("discord_manage: timeout requires minutes (1-40320; 0 explicitly clears an active timeout)")
	}
	minutes := *in.Minutes
	if minutes < 0 || minutes > maxDiscordTimeoutMinutes {
		return "", fmt.Errorf("discord_manage: minutes must be 0-%d (28 days), got %d", maxDiscordTimeoutMinutes, minutes)
	}
	if err := t.cfg.manager.DiscordTimeoutMember(ctx, strings.TrimSpace(in.Guild), user, minutes); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: timeout user %s for %d minute(s)", user, minutes)
	}
	if minutes == 0 {
		return fmt.Sprintf("Cleared the timeout of user %s.", user), nil
	}
	return fmt.Sprintf("Timed out user %s for %d minute(s).", user, minutes), nil
}

// moderationReason validates and redacts an audit-log reason.
func moderationReason(raw string) (string, error) {
	reason := redact.Redact(strings.TrimSpace(raw))
	if count := utf8.RuneCountInString(reason); count > maxDiscordReasonRunes {
		return "", fmt.Errorf("reason is capped at %d characters, got %d", maxDiscordReasonRunes, count)
	}
	return reason, nil
}

// kick removes a member from a guild.
func (t *discordManageTool) kick(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: kick requires user (a Discord user ID)")
	}
	reason, err := moderationReason(in.Reason)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if err := t.cfg.manager.DiscordKickMember(ctx, strings.TrimSpace(in.Guild), user, reason); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: kicked user %s (reason %q)", user, reason)
	}
	return fmt.Sprintf("Kicked user %s.", user), nil
}

// ban bans a user, optionally deleting their recent messages.
func (t *discordManageTool) ban(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: ban requires user (a Discord user ID)")
	}
	if in.DeleteMessages < 0 || in.DeleteMessages > maxDiscordBanDeleteSeconds {
		return "", fmt.Errorf("discord_manage: delete_messages must be 0-%d seconds, got %d", maxDiscordBanDeleteSeconds, in.DeleteMessages)
	}
	reason, err := moderationReason(in.Reason)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if err := t.cfg.manager.DiscordBanMember(ctx, strings.TrimSpace(in.Guild), user, in.DeleteMessages, reason); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: banned user %s (delete %ds, reason %q)", user, in.DeleteMessages, reason)
	}
	return fmt.Sprintf("Banned user %s.", user), nil
}

// unban lifts a guild ban.
func (t *discordManageTool) unban(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: unban requires user (a Discord user ID)")
	}
	if err := t.cfg.manager.DiscordUnbanMember(ctx, strings.TrimSpace(in.Guild), user); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Unbanned user %s.", user), nil
}

// bans lists a guild's bans.
func (t *discordManageTool) bans(ctx context.Context, in discordManageArgs) (string, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > maxDiscordAuditLimit {
		return "", fmt.Errorf("discord_manage: limit is capped at %d", maxDiscordAuditLimit)
	}
	bans, err := t.cfg.manager.DiscordBans(ctx, strings.TrimSpace(in.Guild), limit)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(bans) == 0 {
		return "No banned users.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Bans (%d):", len(bans))
	for _, ban := range bans {
		fmt.Fprintf(&b, "\n- %s  %s", ban.UserID, ban.Username)
		if ban.Reason != "" {
			fmt.Fprintf(&b, " — %s", redact.Redact(ban.Reason))
		}
	}
	return b.String(), nil
}

// member reports one guild member.
func (t *discordManageTool) member(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: member requires user (a Discord user ID)")
	}
	member, err := t.cfg.manager.DiscordMemberInfo(ctx, strings.TrimSpace(in.Guild), user)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (id %s)", member.Username, member.ID)
	if member.Nick != "" {
		fmt.Fprintf(&b, ", nickname %q", member.Nick)
	}
	if !member.JoinedAt.IsZero() {
		fmt.Fprintf(&b, "\nJoined: %s", member.JoinedAt.Local().Format("2006-01-02 15:04"))
	}
	if len(member.Roles) > 0 {
		fmt.Fprintf(&b, "\nRoles: %s", strings.Join(member.Roles, ", "))
	}
	if member.TimedOutUntil != nil && member.TimedOutUntil.After(time.Now()) {
		fmt.Fprintf(&b, "\nTimed out until: %s", member.TimedOutUntil.Local().Format("2006-01-02 15:04"))
	}
	return b.String(), nil
}

// memberNick sets or clears another member's nickname.
func (t *discordManageTool) memberNick(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: member_nick requires user (a Discord user ID)")
	}
	name := strings.TrimSpace(in.Name)
	if !in.Clear {
		if count := utf8.RuneCountInString(name); count < 1 || count > 32 {
			return "", fmt.Errorf("discord_manage: member_nick name must be 1-32 characters, got %d", count)
		}
	} else if name != "" {
		return "", errors.New("discord_manage: member_nick takes either name or clear=true, not both")
	}
	if err := t.cfg.manager.DiscordSetMemberNickname(ctx, strings.TrimSpace(in.Guild), user, name); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if in.Clear {
		return fmt.Sprintf("Cleared the nickname of user %s.", user), nil
	}
	return fmt.Sprintf("Set the nickname of user %s to %s.", user, name), nil
}

// roles lists a guild's roles.
func (t *discordManageTool) roles(ctx context.Context, in discordManageArgs) (string, error) {
	roles, err := t.cfg.manager.DiscordRoles(ctx, strings.TrimSpace(in.Guild))
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(roles) == 0 {
		return "No roles found.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Roles (%d, highest first):", len(roles))
	for _, role := range roles {
		extra := ""
		if role.Managed {
			extra = " [managed]"
		}
		fmt.Fprintf(&b, "\n- %s  %s (position %d, color #%06x)%s", role.ID, role.Name, role.Position, role.Color, extra)
	}
	return b.String(), nil
}

// role grants or revokes one role for one member.
func (t *discordManageTool) role(ctx context.Context, in discordManageArgs, add bool) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: role_add/role_remove require user (a Discord user ID)")
	}
	role := strings.TrimSpace(in.Role)
	if role == "" {
		return "", errors.New("discord_manage: role_add/role_remove require role (a role ID; see the roles action)")
	}
	guild := strings.TrimSpace(in.Guild)
	if add {
		if err := t.cfg.manager.DiscordAddMemberRole(ctx, guild, user, role); err != nil {
			return "", fmt.Errorf("discord_manage: %w", err)
		}
		return fmt.Sprintf("Added role %s to user %s.", role, user), nil
	}
	if err := t.cfg.manager.DiscordRemoveMemberRole(ctx, guild, user, role); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Removed role %s from user %s.", role, user), nil
}

// search searches the guild's message index.
func (t *discordManageTool) search(ctx context.Context, in discordManageArgs) (string, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return "", errors.New("discord_manage: search requires query")
	}
	if utf8.RuneCountInString(query) > 1024 {
		return "", errors.New("discord_manage: search query is capped at 1024 characters")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > maxDiscordSearchLimit {
		return "", fmt.Errorf("discord_manage: search limit is capped at %d", maxDiscordSearchLimit)
	}
	channel := ""
	if strings.TrimSpace(in.Channel) != "" {
		resolved, err := t.resolveChannel(ctx, in.Channel)
		if err != nil {
			return "", err
		}
		channel = resolved
	}
	messages, err := t.cfg.manager.DiscordSearchMessages(ctx, strings.TrimSpace(in.Guild), query, channel, strings.TrimSpace(in.Author), limit)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(messages) == 0 {
		return fmt.Sprintf("No messages match %q.", query), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d message(s) matching %q:", len(messages), query)
	for _, m := range messages {
		when := m.At.Local().Format("01-02 15:04")
		channelLabel := m.ChannelID
		if channelLabel == "" {
			channelLabel = channel
		}
		fmt.Fprintf(&b, "\n- [%s] %s  %s  %s: %s", channelLabel, m.ID, when, m.Author, m.Content)
	}
	return b.String(), nil
}

// audit lists recent audit-log entries.
func (t *discordManageTool) audit(ctx context.Context, in discordManageArgs) (string, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > maxDiscordAuditLimit {
		return "", fmt.Errorf("discord_manage: limit is capped at %d", maxDiscordAuditLimit)
	}
	entries, err := t.cfg.manager.DiscordAuditLog(ctx, strings.TrimSpace(in.Guild), limit)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(entries) == 0 {
		return "No audit-log entries.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Audit log (%d):", len(entries))
	for _, entry := range entries {
		when := entry.At.Local().Format("01-02 15:04")
		fmt.Fprintf(&b, "\n- %s  %s  %s", when, entry.Action, entry.User)
		if entry.Target != "" {
			fmt.Fprintf(&b, " → %s", entry.Target)
		}
		if entry.Reason != "" {
			fmt.Fprintf(&b, " — %s", redact.Redact(entry.Reason))
		}
	}
	return b.String(), nil
}
