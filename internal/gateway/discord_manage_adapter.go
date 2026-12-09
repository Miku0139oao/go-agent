package gateway

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/omit"
	"github.com/disgoorg/snowflake/v2"
)

// This file implements DiscordManager on the Discord adapter: the management
// surface behind the discord_manage tool.

// manageSnowflake parses a Discord snowflake ID from a manage argument.
func manageSnowflake(kind, raw string) (snowflake.ID, error) {
	raw = strings.TrimSpace(raw)
	id, err := snowflake.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", kind, raw)
	}
	return id, nil
}

// discordIconType maps an accepted avatar MIME type to disgo's icon type.
func discordIconType(mime string) (discord.IconType, bool) {
	switch mime {
	case "image/png":
		return discord.IconTypePNG, true
	case "image/jpeg":
		return discord.IconTypeJPEG, true
	case "image/gif":
		return discord.IconTypeGIF, true
	default:
		return "", false
	}
}

// discordChannelTypeName renders a channel type for the channels listing.
func discordChannelTypeName(t discord.ChannelType) string {
	switch t {
	case discord.ChannelTypeGuildText:
		return "text"
	case discord.ChannelTypeGuildVoice:
		return "voice"
	case discord.ChannelTypeGuildCategory:
		return "category"
	case discord.ChannelTypeGuildNews:
		return "announcement"
	case discord.ChannelTypeGuildStageVoice:
		return "stage"
	case discord.ChannelTypeGuildForum:
		return "forum"
	case discord.ChannelTypeGuildMedia:
		return "media"
	default:
		return fmt.Sprintf("type %d", int(t))
	}
}

// cachedGuilds returns the guilds the bot is in, sorted by name.
func (a *DiscordAdapter) cachedGuilds() []discord.CacheGuild {
	client := a.client()
	if client == nil {
		return nil
	}
	var guilds []discord.CacheGuild
	for guild := range client.Caches.Guilds() {
		guilds = append(guilds, guild)
	}
	sort.Slice(guilds, func(i, j int) bool { return strings.ToLower(guilds[i].Name) < strings.ToLower(guilds[j].Name) })
	return guilds
}

// DiscordSelf reports the bot identity, avatar URL and guilds.
func (a *DiscordAdapter) DiscordSelf(ctx context.Context) (DiscordSelf, error) {
	client := a.client()
	if client == nil {
		return DiscordSelf{}, errors.New("discord adapter is not running")
	}
	self, ok := client.Caches.SelfUser()
	if !ok {
		return DiscordSelf{}, errors.New("the bot identity is not cached yet")
	}
	out := DiscordSelf{ID: self.ID.String(), Username: self.Username, AvatarURL: self.EffectiveAvatarURL()}
	for _, guild := range a.cachedGuilds() {
		entry := DiscordGuild{ID: guild.ID.String(), Name: guild.Name}
		// The bot's nickname is not in the guild cache (no member flag, and
		// the members intent is not requested), so read its own member via
		// REST; a failure just omits the nickname.
		if member, err := client.Rest.GetMember(guild.ID, self.ID, rest.WithCtx(ctx)); err == nil && member.Nick != nil {
			entry.Nick = *member.Nick
		}
		out.Guilds = append(out.Guilds, entry)
	}
	return out, nil
}

// resolveGuild turns a guild ID or exact name into a snowflake. With an empty
// reference it resolves only when the bot is in exactly one guild.
func (a *DiscordAdapter) resolveGuild(guildRef string) (snowflake.ID, error) {
	client := a.client()
	if client == nil {
		return 0, errors.New("discord adapter is not running")
	}
	var guilds []discord.CacheGuild
	for guild := range client.Caches.Guilds() {
		guilds = append(guilds, guild)
	}
	guildRef = strings.TrimSpace(guildRef)
	if guildRef == "" {
		if len(guilds) == 1 {
			return guilds[0].ID, nil
		}
		return 0, fmt.Errorf("guild is required: the bot is in %d guilds", len(guilds))
	}
	if id, err := snowflake.Parse(guildRef); err == nil {
		if _, ok := client.Caches.Guild(id); ok {
			return id, nil
		}
		return 0, fmt.Errorf("the bot is not in guild %s", guildRef)
	}
	for _, guild := range guilds {
		if strings.EqualFold(guild.Name, guildRef) {
			return guild.ID, nil
		}
	}
	return 0, fmt.Errorf("no guild named %q", guildRef)
}

// DiscordSetAvatar sets the bot avatar, or removes it when data is nil.
func (a *DiscordAdapter) DiscordSetAvatar(ctx context.Context, data []byte, mime string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	var update discord.UserUpdate
	if data == nil {
		update.Avatar = omit.NewNilPtr[discord.Icon]()
	} else {
		iconType, ok := discordIconType(mime)
		if !ok {
			return fmt.Errorf("unsupported avatar format %q", mime)
		}
		update.Avatar = omit.NewPtr(*discord.NewIconRaw(iconType, data))
	}
	if _, err := client.Rest.UpdateCurrentUser(update, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("update the bot avatar: %w", err)
	}
	return nil
}

// DiscordSetUsername renames the bot globally.
func (a *DiscordAdapter) DiscordSetUsername(ctx context.Context, username string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	if _, err := client.Rest.UpdateCurrentUser(discord.UserUpdate{Username: username}, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("rename the bot: %w", err)
	}
	return nil
}

// DiscordSetNickname sets (or, with an empty nickname, clears) the bot's
// nickname in one guild.
func (a *DiscordAdapter) DiscordSetNickname(ctx context.Context, guild, nickname string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	guildID, err := a.resolveGuild(guild)
	if err != nil {
		return err
	}
	nick := nickname
	if _, err := client.Rest.UpdateCurrentMember(guildID, discord.CurrentMemberUpdate{Nick: &nick}, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("update the bot nickname: %w", err)
	}
	return nil
}

// DiscordSetPresence replaces the bot presence: status plus an optional
// activity line.
func (a *DiscordAdapter) DiscordSetPresence(ctx context.Context, presence DiscordPresence) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	status := discord.OnlineStatusOnline
	switch strings.ToLower(strings.TrimSpace(presence.Status)) {
	case "", "online":
		status = discord.OnlineStatusOnline
	case "idle":
		status = discord.OnlineStatusIdle
	case "dnd":
		status = discord.OnlineStatusDND
	case "invisible":
		status = discord.OnlineStatusInvisible
	default:
		return fmt.Errorf("unknown presence status %q", presence.Status)
	}
	opts := []gateway.PresenceOpt{gateway.WithOnlineStatus(status)}
	switch strings.ToLower(strings.TrimSpace(presence.ActivityType)) {
	case "", "none":
		// disgo applies the options on top of the presence stored in the
		// gateway config, so simply omitting an activity option would
		// re-broadcast whatever activity was set earlier. Clear it explicitly.
		opts = append(opts, func(update *gateway.MessageDataPresenceUpdate) { update.Activities = nil })
	case "playing":
		opts = append(opts, gateway.WithPlayingActivity(presence.Activity))
	case "watching":
		opts = append(opts, gateway.WithWatchingActivity(presence.Activity))
	case "listening":
		opts = append(opts, gateway.WithListeningActivity(presence.Activity))
	case "streaming":
		opts = append(opts, gateway.WithStreamingActivity(presence.Activity, presence.ActivityURL))
	case "competing":
		opts = append(opts, gateway.WithCompetingActivity(presence.Activity))
	case "custom":
		opts = append(opts, gateway.WithCustomActivity(presence.Activity))
	default:
		return fmt.Errorf("unknown activity type %q", presence.ActivityType)
	}
	if err := client.SetPresence(ctx, opts...); err != nil {
		return fmt.Errorf("update the bot presence: %w", err)
	}
	return nil
}

// DiscordGuildChannels lists the channels of the bot's guilds (or one guild).
func (a *DiscordAdapter) DiscordGuildChannels(ctx context.Context, guildRef string) ([]DiscordGuildChannels, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	var guilds []discord.CacheGuild
	for guild := range client.Caches.Guilds() {
		guilds = append(guilds, guild)
	}
	if strings.TrimSpace(guildRef) != "" {
		guildID, err := a.resolveGuild(guildRef)
		if err != nil {
			return nil, err
		}
		for _, guild := range guilds {
			if guild.ID == guildID {
				guilds = []discord.CacheGuild{guild}
				break
			}
		}
	}
	sort.Slice(guilds, func(i, j int) bool { return strings.ToLower(guilds[i].Name) < strings.ToLower(guilds[j].Name) })
	out := make([]DiscordGuildChannels, 0, len(guilds))
	for _, guild := range guilds {
		channels, err := client.Rest.GetGuildChannels(guild.ID, rest.WithCtx(ctx))
		if err != nil {
			return nil, fmt.Errorf("list channels of guild %s: %w", guild.Name, err)
		}
		sort.SliceStable(channels, func(i, j int) bool { return channels[i].Position() < channels[j].Position() })
		infos := make([]DiscordChannelInfo, 0, len(channels))
		for _, channel := range channels {
			infos = append(infos, DiscordChannelInfo{
				ID:   channel.ID().String(),
				Name: channel.Name(),
				Type: discordChannelTypeName(channel.Type()),
			})
		}
		out = append(out, DiscordGuildChannels{GuildID: guild.ID.String(), GuildName: guild.Name, Channels: infos})
	}
	return out, nil
}

// summarizeDiscordMessage renders one message for the recent listing: a
// single line, clipped, with an attachment/embed placeholder for empty text.
func summarizeDiscordMessage(message discord.Message) string {
	text := strings.Join(strings.Fields(message.Content), " ")
	if text == "" {
		switch {
		case len(message.Attachments) > 0:
			text = fmt.Sprintf("[%d attachment(s)]", len(message.Attachments))
		case len(message.Embeds) > 0:
			text = "[embed]"
		}
	}
	if utf8.RuneCountInString(text) > 160 {
		text = string([]rune(text)[:160]) + "…"
	}
	return text
}

// DiscordRecentMessages returns the latest messages of a channel.
func (a *DiscordAdapter) DiscordRecentMessages(ctx context.Context, channelID string, limit int) ([]DiscordRecentMessage, error) {
	client := a.client()
	if client == nil {
		return nil, errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return nil, err
	}
	messages, err := client.Rest.GetMessages(channel, 0, 0, 0, limit, rest.WithCtx(ctx))
	if err != nil {
		return nil, fmt.Errorf("read channel %s: %w", channelID, err)
	}
	out := make([]DiscordRecentMessage, 0, len(messages))
	for _, message := range messages {
		out = append(out, DiscordRecentMessage{
			ID:      message.ID.String(),
			Author:  message.Author.EffectiveName(),
			Content: summarizeDiscordMessage(message),
			At:      message.CreatedAt,
		})
	}
	return out, nil
}

// DiscordAddReaction adds an emoji reaction to a message.
func (a *DiscordAdapter) DiscordAddReaction(ctx context.Context, channelID, messageID, emoji string) error {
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
	if err := client.Rest.AddReaction(channel, message, emoji, rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("react to message %s: %w", messageID, err)
	}
	return nil
}

// DiscordSetPinned pins or unpins a message.
func (a *DiscordAdapter) DiscordSetPinned(ctx context.Context, channelID, messageID string, pinned bool) error {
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
	if pinned {
		err = client.Rest.PinMessage(channel, message, rest.WithCtx(ctx))
	} else {
		err = client.Rest.UnpinMessage(channel, message, rest.WithCtx(ctx))
	}
	if err != nil {
		if pinned {
			return fmt.Errorf("pin message %s: %w", messageID, err)
		}
		return fmt.Errorf("unpin message %s: %w", messageID, err)
	}
	return nil
}

// DiscordCreateThread creates a public thread in a channel, or under a
// message when messageID is set.
func (a *DiscordAdapter) DiscordCreateThread(ctx context.Context, channelID, messageID, name string) (string, error) {
	client := a.client()
	if client == nil {
		return "", errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(messageID) != "" {
		message, err := manageSnowflake("message id", messageID)
		if err != nil {
			return "", err
		}
		thread, err := client.Rest.CreateThreadFromMessage(channel, message, discord.ThreadCreateFromMessage{
			Name:                name,
			AutoArchiveDuration: discord.AutoArchiveDuration24h,
		}, rest.WithCtx(ctx))
		if err != nil {
			return "", fmt.Errorf("create a thread on message %s: %w", messageID, err)
		}
		return thread.ID().String(), nil
	}
	thread, err := client.Rest.CreateThread(channel, discord.GuildPublicThreadCreate{
		Name:                name,
		AutoArchiveDuration: discord.AutoArchiveDuration24h,
	}, rest.WithCtx(ctx))
	if err != nil {
		return "", fmt.Errorf("create a thread: %w", err)
	}
	return thread.ID().String(), nil
}

// DiscordSendDM opens (or reuses) the DM channel with a user and sends text.
func (a *DiscordAdapter) DiscordSendDM(ctx context.Context, userID, text string) (string, error) {
	client := a.client()
	if client == nil {
		return "", errors.New("discord adapter is not running")
	}
	user, err := manageSnowflake("user id", userID)
	if err != nil {
		return "", err
	}
	channel, err := client.Rest.CreateDMChannel(user, rest.WithCtx(ctx))
	if err != nil {
		return "", fmt.Errorf("open a DM with user %s: %w", userID, err)
	}
	target := Target{Platform: "discord", ChatID: channel.ID().String()}
	if err := a.SendText(ctx, target, text); err != nil {
		return "", err
	}
	return channel.ID().String(), nil
}

// DiscordRequireGuildChannel reports nil when channelID is a channel of a
// guild the bot belongs to. DM channels and unknown channels fail.
func (a *DiscordAdapter) DiscordRequireGuildChannel(ctx context.Context, channelID string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord adapter is not running")
	}
	channel, err := manageSnowflake("channel id", channelID)
	if err != nil {
		return err
	}
	info, err := client.Rest.GetChannel(channel, rest.WithCtx(ctx))
	if err != nil {
		return fmt.Errorf("unknown channel %s", channelID)
	}
	guildChannel, ok := info.(interface{ GuildID() snowflake.ID })
	if !ok {
		return errors.New("not a guild channel (DMs are only reachable from their own session or gateway.send_targets)")
	}
	if _, ok := client.Caches.Guild(guildChannel.GuildID()); !ok {
		return errors.New("the channel belongs to a guild the bot is not in")
	}
	return nil
}
