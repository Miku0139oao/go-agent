package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Discord manage actions.
const (
	discordActionShow     = "show"
	discordActionAvatar   = "avatar"
	discordActionUsername = "username"
	discordActionNickname = "nickname"
	discordActionStatus   = "status"
	discordActionChannels = "channels"
	discordActionRecent   = "recent"
	discordActionReact    = "react"
	discordActionPin      = "pin"
	discordActionUnpin    = "unpin"
	discordActionThread   = "thread"
	discordActionDM       = "dm"
)

// discordManageArgs is the JSON payload of one discord_manage call. Exactly
// which fields each action reads is documented in the tool description and
// enforced in Execute.
type discordManageArgs struct {
	Action       string `json:"action"`
	Path         string `json:"path"`
	Clear        bool   `json:"clear"`
	Name         string `json:"name"`
	Guild        string `json:"guild"`
	Status       string `json:"status"`
	Activity     string `json:"activity"`
	ActivityType string `json:"activity_type"`
	ActivityURL  string `json:"activity_url"`
	Channel      string `json:"channel"`
	Message      string `json:"message"`
	Emoji        string `json:"emoji"`
	Limit        int    `json:"limit"`
	User         string `json:"user"`
	Text         string `json:"text"`
}

// discordManageConfig wires one discord_manage tool.
type discordManageConfig struct {
	// manager is the live Discord adapter's management surface.
	manager DiscordManager
	// workDir roots avatar image paths; only files inside it may be read.
	workDir string
	// current is the chat the session is bound to; nil outside chat sessions
	// (cron), where channel always has to be named.
	current *Target
	// allowedChats lists the operator's gateway.send_targets destinations:
	// channels other than the bound chat that count as permitted targets even
	// when they are not guild channels (DM channels).
	allowedChats []config.SendTargetConfig
	// allowedUsers lists gateway.discord.allowed_user_ids: the only users the
	// dm action may open a DM with.
	allowedUsers []string
	// lastInbound reports the last message the router admitted in the bound
	// chat, so react/pin defaults can target the triggering message.
	lastInbound func() (InboundRef, bool)
	logf        func(format string, args ...any)
}

// discordManageTool inspects and changes the bot's Discord identity (avatar,
// username, per-guild nickname, presence) and operates its channels: listing,
// recent messages, reactions, pins, threads and DMs.
type discordManageTool struct {
	cfg discordManageConfig
}

// newDiscordManageTool creates the discord_manage tool.
func newDiscordManageTool(cfg discordManageConfig) *discordManageTool {
	return &discordManageTool{cfg: cfg}
}

// Name implements tools.Tool.
func (t *discordManageTool) Name() string { return tools.DiscordManageToolName }

// Description implements tools.Tool.
func (t *discordManageTool) Description() string {
	var b strings.Builder
	b.WriteString("Inspect and manage the bot's Discord side. Actions: ")
	b.WriteString(`show (bot identity and guilds); avatar (path to a PNG/JPEG/GIF inside the working directory, or clear=true to remove it); `)
	b.WriteString(`username (global bot username, 2-32 characters); nickname (the bot's nickname in one guild: guild + name, or clear=true); `)
	b.WriteString(`status (presence: status online/idle/dnd/invisible, plus activity_type playing/watching/listening/streaming/competing/custom/none with activity text — streaming also needs activity_url); `)
	b.WriteString(`channels (list guild channels, optional guild filter); recent (last messages of a channel: channel, limit ≤50); `)
	b.WriteString(`react (add an emoji reaction to a message); pin / unpin (pin or unpin a message); `)
	b.WriteString(`thread (create a thread named name, under a message when message is given); dm (send text to a user, user must be in the operator's allowed user IDs). `)
	if t.boundChat() != nil {
		b.WriteString("channel defaults to the current chat; message defaults to the message that triggered this turn (react/pin/unpin/thread). ")
	}
	b.WriteString("Channels other than the current chat are allowed only when they are guild channels of a server the bot is in, or destinations configured in gateway.send_targets. ")
	b.WriteString("Reactions use a unicode emoji (or Discord's name:id form). ")
	b.WriteString("Discord rate-limits identity changes: usernames can change about twice per hour, avatars likewise.")
	return b.String()
}

// ParametersSchema implements tools.Tool.
func (t *discordManageTool) ParametersSchema() map[string]any {
	channelDesc := "Discord channel ID. Defaults to the current chat."
	messageDesc := "Message ID. Defaults to the message that triggered this turn."
	if t.boundChat() == nil {
		channelDesc = "Discord channel ID: required (this session has no Discord chat bound), unless it is a gateway.send_targets destination."
		messageDesc = "Message ID (required: this session has no Discord chat bound)."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{
					discordActionShow, discordActionAvatar, discordActionUsername, discordActionNickname,
					discordActionStatus, discordActionChannels, discordActionRecent, discordActionReact,
					discordActionPin, discordActionUnpin, discordActionThread, discordActionDM,
				},
			},
			"path": map[string]any{
				"type":        "string",
				"description": "avatar: image file inside the working directory (PNG, JPEG or GIF, ≤8 MiB).",
			},
			"clear": map[string]any{
				"type":        "boolean",
				"description": "avatar/nickname: remove the current avatar or nickname instead of setting one.",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "username: the new bot username (2-32 characters). nickname: the new nickname (1-32 characters). thread: the thread title (1-100 characters).",
			},
			"guild": map[string]any{
				"type":        "string",
				"description": "nickname: guild ID or exact name (defaults to the only guild when the bot is in one). channels: optional guild ID or name filter.",
			},
			"status": map[string]any{
				"type":        "string",
				"enum":        []string{"online", "idle", "dnd", "invisible"},
				"description": "status: presence status, defaults to online.",
			},
			"activity_type": map[string]any{
				"type":        "string",
				"enum":        []string{"playing", "watching", "listening", "streaming", "competing", "custom", "none"},
				"description": "status: activity line type; none clears it, custom shows activity as the custom status text.",
			},
			"activity": map[string]any{
				"type":        "string",
				"description": "status: activity text (a game/app name, or the custom status text); requires activity_type.",
			},
			"activity_url": map[string]any{
				"type":        "string",
				"description": "status: stream URL, required when activity_type is streaming.",
			},
			"channel": map[string]any{
				"type":        "string",
				"description": channelDesc,
			},
			"message": map[string]any{
				"type":        "string",
				"description": messageDesc,
			},
			"emoji": map[string]any{
				"type":        "string",
				"description": "react: the reaction emoji (unicode, or name:id for custom emojis).",
			},
			"limit": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     maxDiscordRecentLimit,
				"description": fmt.Sprintf("recent: how many messages to return (default %d, maximum %d).", defaultDiscordRecentLimit, maxDiscordRecentLimit),
			},
			"user": map[string]any{
				"type":        "string",
				"description": "dm: Discord user ID of the recipient.",
			},
			"text": map[string]any{
				"type":        "string",
				"description": "dm: the DM text.",
			},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

const (
	defaultDiscordRecentLimit = 20
	maxDiscordRecentLimit     = 50
)

// Execute implements tools.Tool.
func (t *discordManageTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if t.cfg.manager == nil {
		return "", errors.New("discord_manage: the Discord adapter is not running")
	}
	var in discordManageArgs
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", fmt.Errorf("discord_manage: decode arguments: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", errors.New("discord_manage: unexpected trailing data after the arguments object")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case discordActionShow:
		return t.show(ctx)
	case discordActionAvatar:
		return t.avatar(ctx, in)
	case discordActionUsername:
		return t.username(ctx, in)
	case discordActionNickname:
		return t.nickname(ctx, in)
	case discordActionStatus:
		return t.status(ctx, in)
	case discordActionChannels:
		return t.channels(ctx, in)
	case discordActionRecent:
		return t.recent(ctx, in)
	case discordActionReact:
		return t.react(ctx, in)
	case discordActionPin, discordActionUnpin:
		return t.pin(ctx, in, action == discordActionPin)
	case discordActionThread:
		return t.thread(ctx, in)
	case discordActionDM:
		return t.dm(ctx, in)
	case "":
		return "", errors.New("discord_manage: action is required")
	default:
		return "", fmt.Errorf("discord_manage: unknown action %q", action)
	}
}

// show reports the bot identity, avatar URL and guilds with nicknames.
func (t *discordManageTool) show(ctx context.Context) (string, error) {
	self, err := t.cfg.manager.DiscordSelf(ctx)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Bot %s (id %s)", self.Username, self.ID)
	avatar := self.AvatarURL
	if avatar == "" {
		avatar = "none (default avatar)"
	}
	fmt.Fprintf(&b, "\nAvatar: %s", avatar)
	if len(self.Guilds) == 0 {
		b.WriteString("\nGuilds: none")
		return b.String(), nil
	}
	b.WriteString("\nGuilds:")
	for _, guild := range self.Guilds {
		fmt.Fprintf(&b, "\n- %s (id %s)", guild.Name, guild.ID)
		if guild.Nick != "" {
			fmt.Fprintf(&b, ", nickname %q", guild.Nick)
		}
	}
	return b.String(), nil
}

// avatar sets or clears the bot avatar from a workspace image.
func (t *discordManageTool) avatar(ctx context.Context, in discordManageArgs) (string, error) {
	if in.Clear {
		if strings.TrimSpace(in.Path) != "" {
			return "", errors.New("discord_manage: avatar takes either path or clear, not both")
		}
		if err := t.cfg.manager.DiscordSetAvatar(ctx, nil, ""); err != nil {
			return "", fmt.Errorf("discord_manage: %w", err)
		}
		return "Removed the bot avatar.", nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", errors.New("discord_manage: avatar requires path (PNG/JPEG/GIF inside the working directory) or clear=true")
	}
	media, err := loadManageImage(t.cfg.workDir, in.Path, "image/png", "image/jpeg", "image/gif")
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if err := t.cfg.manager.DiscordSetAvatar(ctx, media.Data, media.MIMEType); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: avatar updated from %q (%d bytes, %s)", media.Filename, len(media.Data), media.MIMEType)
	}
	return fmt.Sprintf("Updated the bot avatar (%s, %d bytes).", media.MIMEType, len(media.Data)), nil
}

// username renames the bot globally.
func (t *discordManageTool) username(ctx context.Context, in discordManageArgs) (string, error) {
	name := strings.TrimSpace(in.Name)
	if count := utf8.RuneCountInString(name); count < 2 || count > 32 {
		return "", fmt.Errorf("discord_manage: username must be 2-32 characters, got %d", count)
	}
	if err := t.cfg.manager.DiscordSetUsername(ctx, name); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: username set to %q", name)
	}
	return fmt.Sprintf("Renamed the bot to %s.", name), nil
}

// nickname sets or clears the bot's nickname in one guild.
func (t *discordManageTool) nickname(ctx context.Context, in discordManageArgs) (string, error) {
	name := strings.TrimSpace(in.Name)
	if !in.Clear {
		if count := utf8.RuneCountInString(name); count < 1 || count > 32 {
			return "", fmt.Errorf("discord_manage: nickname must be 1-32 characters, got %d", count)
		}
	} else if name != "" {
		return "", errors.New("discord_manage: nickname takes either name or clear=true, not both")
	}
	if err := t.cfg.manager.DiscordSetNickname(ctx, strings.TrimSpace(in.Guild), name); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if in.Clear {
		return "Removed the bot nickname.", nil
	}
	return fmt.Sprintf("Set the bot nickname to %s.", name), nil
}

// status sets the bot presence.
func (t *discordManageTool) status(ctx context.Context, in discordManageArgs) (string, error) {
	status := strings.ToLower(strings.TrimSpace(in.Status))
	switch status {
	case "", "online", "idle", "dnd", "invisible":
	default:
		return "", fmt.Errorf("discord_manage: unknown status %q (use online, idle, dnd or invisible)", in.Status)
	}
	activityType := strings.ToLower(strings.TrimSpace(in.ActivityType))
	switch activityType {
	case "", "playing", "watching", "listening", "streaming", "competing", "custom", "none":
	default:
		return "", fmt.Errorf("discord_manage: unknown activity_type %q", in.ActivityType)
	}
	activity := strings.TrimSpace(in.Activity)
	if activity != "" && utf8.RuneCountInString(activity) > 128 {
		return "", errors.New("discord_manage: activity text is capped at 128 characters")
	}
	if activityType != "" && activityType != "none" && activity == "" {
		return "", fmt.Errorf("discord_manage: activity_type %q requires activity text", activityType)
	}
	if activityType == "" && activity != "" {
		return "", errors.New("discord_manage: activity text requires activity_type (playing, watching, listening, streaming, competing or custom)")
	}
	if activityType == "none" && activity != "" {
		return "", errors.New("discord_manage: activity_type none clears the activity; drop activity or pick a type")
	}
	url := strings.TrimSpace(in.ActivityURL)
	if activityType == "streaming" && url == "" {
		return "", errors.New("discord_manage: streaming requires activity_url (a valid URL such as https://www.twitch.tv/directory)")
	}
	if activityType != "streaming" && url != "" {
		return "", errors.New("discord_manage: activity_url is only valid with activity_type streaming")
	}
	presence := DiscordPresence{Status: status, ActivityType: activityType, Activity: activity, ActivityURL: url}
	if err := t.cfg.manager.DiscordSetPresence(ctx, presence); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: presence status=%q activity_type=%q activity=%q", status, activityType, activity)
	}
	label := status
	if label == "" {
		label = "online"
	}
	switch activityType {
	case "":
		return fmt.Sprintf("Presence set: %s.", label), nil
	case "none":
		return fmt.Sprintf("Presence set: %s, activity cleared.", label), nil
	default:
		return fmt.Sprintf("Presence set: %s, %s %q.", label, activityType, activity), nil
	}
}

// channels lists guild channels (optionally one guild).
func (t *discordManageTool) channels(ctx context.Context, in discordManageArgs) (string, error) {
	guilds, err := t.cfg.manager.DiscordGuildChannels(ctx, strings.TrimSpace(in.Guild))
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(guilds) == 0 {
		return "No guild channels found (is the guild argument correct?).", nil
	}
	var b strings.Builder
	for i, guild := range guilds {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s (id %s):", guild.GuildName, guild.GuildID)
		if len(guild.Channels) == 0 {
			b.WriteString(" no channels")
			continue
		}
		for _, channel := range guild.Channels {
			fmt.Fprintf(&b, "\n- %s  #%s (%s)", channel.ID, channel.Name, channel.Type)
		}
	}
	return b.String(), nil
}

// recent returns the latest messages of a channel.
func (t *discordManageTool) recent(ctx context.Context, in discordManageArgs) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultDiscordRecentLimit
	}
	if limit > maxDiscordRecentLimit {
		return "", fmt.Errorf("discord_manage: limit is capped at %d", maxDiscordRecentLimit)
	}
	messages, err := t.cfg.manager.DiscordRecentMessages(ctx, channel, limit)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if len(messages) == 0 {
		return fmt.Sprintf("No messages found in channel %s.", channel), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Last %d message(s) in channel %s:", len(messages), channel)
	for _, m := range messages {
		when := m.At.Local().Format("01-02 15:04")
		fmt.Fprintf(&b, "\n- %s  %s  %s: %s", m.ID, when, m.Author, m.Content)
	}
	return b.String(), nil
}

// react adds a reaction to a message.
func (t *discordManageTool) react(ctx context.Context, in discordManageArgs) (string, error) {
	emoji := strings.TrimSpace(in.Emoji)
	if emoji == "" {
		return "", errors.New("discord_manage: react requires emoji")
	}
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	message, err := t.resolveMessage(channel, in.Message)
	if err != nil {
		return "", err
	}
	if err := t.cfg.manager.DiscordAddReaction(ctx, channel, message, emoji); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Reacted with %s to message %s in channel %s.", emoji, message, channel), nil
}

// pin pins or unpins a message.
func (t *discordManageTool) pin(ctx context.Context, in discordManageArgs, pinned bool) (string, error) {
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	message, err := t.resolveMessage(channel, in.Message)
	if err != nil {
		return "", err
	}
	if err := t.cfg.manager.DiscordSetPinned(ctx, channel, message, pinned); err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if pinned {
		return fmt.Sprintf("Pinned message %s in channel %s.", message, channel), nil
	}
	return fmt.Sprintf("Unpinned message %s in channel %s.", message, channel), nil
}

// thread creates a thread, optionally under a message.
func (t *discordManageTool) thread(ctx context.Context, in discordManageArgs) (string, error) {
	name := strings.TrimSpace(in.Name)
	if count := utf8.RuneCountInString(name); count < 1 || count > 100 {
		return "", fmt.Errorf("discord_manage: thread name must be 1-100 characters, got %d", count)
	}
	channel, err := t.resolveChannel(ctx, in.Channel)
	if err != nil {
		return "", err
	}
	message := strings.TrimSpace(in.Message)
	if message == "" && t.cfg.lastInbound != nil {
		if ref, ok := t.cfg.lastInbound(); ok && ref.Platform == "discord" && ref.ChatID == channel {
			message = ref.MessageID
		}
	}
	threadID, err := t.cfg.manager.DiscordCreateThread(ctx, channel, message, name)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	return fmt.Sprintf("Created thread %s (%s) in channel %s.", threadID, name, channel), nil
}

// dm sends a direct message to an allow-listed user.
func (t *discordManageTool) dm(ctx context.Context, in discordManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("discord_manage: dm requires user (a Discord user ID)")
	}
	text := redact.Redact(strings.TrimSpace(in.Text))
	if text == "" {
		return "", errors.New("discord_manage: dm requires text")
	}
	allowed := false
	for _, id := range t.cfg.allowedUsers {
		if strings.TrimSpace(id) == user {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("discord_manage: user %s is not in gateway.discord.allowed_user_ids; DMs are limited to the operator's allow-list", user)
	}
	channelID, err := t.cfg.manager.DiscordSendDM(ctx, user, text)
	if err != nil {
		return "", fmt.Errorf("discord_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: discord_manage: sent a DM to user %s via channel %s", user, channelID)
	}
	return fmt.Sprintf("Sent a DM to user %s (channel %s).", user, channelID), nil
}

// boundChat returns the session's bound chat when it is a Discord chat. The
// tool is registered in chats of both platforms, so a WhatsApp-bound session
// has no Discord channel default.
func (t *discordManageTool) boundChat() *Target {
	if t.cfg.current != nil && t.cfg.current.Platform == "discord" {
		return t.cfg.current
	}
	return nil
}

// resolveChannel applies the channel policy: the bound chat and configured
// destinations are always permitted; any other channel must be a guild
// channel of a guild the bot belongs to.
func (t *discordManageTool) resolveChannel(ctx context.Context, raw string) (string, error) {
	channel := strings.TrimSpace(raw)
	current := t.cfg.current
	if channel == "" {
		if current == nil || current.Platform != "discord" {
			return "", errors.New("discord_manage: channel is required: this session has no Discord chat bound")
		}
		channel = current.ChatID
	}
	if current != nil && current.Platform == "discord" && channel == current.ChatID {
		return channel, nil
	}
	if sendTargetAllowed(t.cfg.allowedChats, "discord", channel) {
		return channel, nil
	}
	if err := t.cfg.manager.DiscordRequireGuildChannel(ctx, channel); err != nil {
		return "", fmt.Errorf("discord_manage: channel %s is not permitted: %w", channel, err)
	}
	return channel, nil
}

// resolveMessage applies the message default: the triggering inbound message
// of the bound chat, when the target channel is that chat.
func (t *discordManageTool) resolveMessage(channel, raw string) (string, error) {
	message := strings.TrimSpace(raw)
	if message != "" {
		return message, nil
	}
	if t.cfg.lastInbound != nil {
		if ref, ok := t.cfg.lastInbound(); ok && ref.Platform == "discord" && ref.ChatID == channel && ref.MessageID != "" {
			return ref.MessageID, nil
		}
	}
	return "", errors.New("discord_manage: message is required: no inbound message is tracked for this channel")
}
