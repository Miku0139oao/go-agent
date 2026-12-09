package gateway

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // register the PNG decoder for encodeJPEG
	"strings"
	"time"
)

// maxManageImageBytes caps one profile picture (bot avatar or WhatsApp group
// photo). Both platforms reject oversized pictures, and 8 MiB keeps a single
// manage call's memory bounded well under the media-send cap.
const maxManageImageBytes = 8 * 1024 * 1024

// manageImageAllowed reports whether mime is an acceptable profile-picture
// format. Discord avatars take PNG/JPEG/GIF; WhatsApp group photos take
// JPEG/PNG.
func manageImageAllowed(mime string, allowed ...string) bool {
	for _, want := range allowed {
		if mime == want {
			return true
		}
	}
	return false
}

// loadManageImage loads path from the workspace as a profile picture. It uses
// the same containment, credential and classification rules as send_media,
// with the picture size cap and a caller-supplied format list.
func loadManageImage(workDir, path string, allowed ...string) (OutboundMedia, error) {
	media, err := loadOutboundMedia(workDir, path, string(MediaKindImage), func(MediaKind) int64 {
		return maxManageImageBytes
	})
	if err != nil {
		return OutboundMedia{}, err
	}
	if !manageImageAllowed(media.MIMEType, allowed...) {
		return OutboundMedia{}, fmt.Errorf("picture %q is %s; accepted formats: %s",
			media.Filename, media.MIMEType, strings.Join(allowed, ", "))
	}
	return media, nil
}

// maxManageImagePixels bounds the decoded pixel count of a profile picture.
// A small compressed file can carry huge declared dimensions, which would
// decompress into a multi-hundred-megabyte buffer; 4096×4096 is far above any
// real profile picture and keeps one decode under ~64 MiB of RGBA.
const maxManageImagePixels = 4096 * 4096

// encodeJPEG re-encodes an image (PNG) as JPEG at quality 90. WhatsApp only
// accepts JPEG group photos, so PNG pictures are converted before upload.
func encodeJPEG(data []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxManageImagePixels/cfg.Height {
		return nil, fmt.Errorf("image dimensions %dx%d are too large", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// InboundRef identifies the message that started the current turn in a chat.
// It lets manage tools default "the message" of a reaction, quote, edit,
// revoke or thread to the one that triggered the turn, without the model
// having to know platform IDs.
type InboundRef struct {
	Platform  string
	ChatID    string
	MessageID string
	UserID    string
	// ParticipantJID is the platform-native author identity when it differs
	// from UserID: WhatsApp message keys name the sender's LID in
	// LID-addressed groups, while UserID is canonicalized to the phone number
	// for policy matching.
	ParticipantJID string
	At             time.Time
}

// DiscordSelf is the bot's own Discord identity.
type DiscordSelf struct {
	ID        string
	Username  string
	AvatarURL string
	Guilds    []DiscordGuild
}

// DiscordGuild is one guild the bot is in, with the bot's nickname there.
type DiscordGuild struct {
	ID   string
	Name string
	Nick string
}

// DiscordGuildChannels is one guild's channel list.
type DiscordGuildChannels struct {
	GuildID   string
	GuildName string
	Channels  []DiscordChannelInfo
}

// DiscordChannelInfo is one channel of a guild.
type DiscordChannelInfo struct {
	ID   string
	Name string
	Type string
}

// DiscordRecentMessage is one message of a channel history page.
type DiscordRecentMessage struct {
	ID      string
	Author  string
	Content string
	At      time.Time
	// ChannelID is set on guild search results; history listings already know
	// their channel and leave it empty.
	ChannelID string
}

// DiscordThreadInfo is one active thread of a guild.
type DiscordThreadInfo struct {
	ID           string
	Name         string
	ParentID     string
	Archived     bool
	Locked       bool
	MessageCount int
}

// DiscordBan is one entry of a guild's ban list.
type DiscordBan struct {
	UserID   string
	Username string
	Reason   string
}

// DiscordMember is one guild member's overview.
type DiscordMember struct {
	ID       string
	Username string
	Nick     string
	// Roles are the member's role names (role IDs resolve through the guild's
	// role list; unknown IDs are kept as ids).
	Roles    []string
	JoinedAt time.Time
	// TimedOutUntil is the end of an active communication timeout, nil when
	// the member is not timed out.
	TimedOutUntil *time.Time
}

// DiscordRole is one role of a guild.
type DiscordRole struct {
	ID       string
	Name     string
	Color    int
	Position int
	Managed  bool
}

// DiscordAuditEntry is one audit-log entry, reduced to the fields an operator
// needs at a glance.
type DiscordAuditEntry struct {
	ID     string
	Action string
	User   string
	Target string
	Reason string
	At     time.Time
}

// DiscordPresence is one requested bot presence: a status and/or an activity.
type DiscordPresence struct {
	// Status is online, idle, dnd or invisible; empty defaults to online.
	Status string
	// ActivityType is playing, watching, listening, streaming, competing,
	// custom, or none to clear the activity line. Empty leaves it unset in
	// the presence payload (Discord clears it).
	ActivityType string
	// Activity is the activity text (its state line for custom).
	Activity string
	// ActivityURL is required for streaming activities.
	ActivityURL string
}

// DiscordManager is the management surface behind discord_manage. The Discord
// adapter implements it; tests mock it.
type DiscordManager interface {
	DiscordSelf(ctx context.Context) (DiscordSelf, error)
	DiscordSetAvatar(ctx context.Context, data []byte, mime string) error
	// DiscordSetGuildAvatar sets the bot's per-guild avatar, or removes it when
	// data is nil.
	DiscordSetGuildAvatar(ctx context.Context, guild string, data []byte, mime string) error
	// DiscordSetBanner sets the bot's global banner, or removes it when data is
	// nil.
	DiscordSetBanner(ctx context.Context, data []byte, mime string) error
	DiscordSetUsername(ctx context.Context, username string) error
	DiscordSetNickname(ctx context.Context, guild, nickname string) error
	DiscordSetPresence(ctx context.Context, presence DiscordPresence) error
	DiscordGuildChannels(ctx context.Context, guild string) ([]DiscordGuildChannels, error)
	// DiscordRecentMessages reads a channel page: before/after are message-id
	// cursors (either may be empty for the latest page).
	DiscordRecentMessages(ctx context.Context, channelID, beforeID, afterID string, limit int) ([]DiscordRecentMessage, error)
	DiscordGetMessage(ctx context.Context, channelID, messageID string) (DiscordRecentMessage, error)
	DiscordPinnedMessages(ctx context.Context, channelID string) ([]DiscordRecentMessage, error)
	DiscordAddReaction(ctx context.Context, channelID, messageID, emoji string) error
	DiscordRemoveReaction(ctx context.Context, channelID, messageID, emoji string) error
	DiscordSetPinned(ctx context.Context, channelID, messageID string, pinned bool) error
	DiscordCreateThread(ctx context.Context, channelID, messageID, name string) (string, error)
	DiscordThreads(ctx context.Context, guild string) ([]DiscordThreadInfo, error)
	// DiscordUpdateThread renames/archives/unarchives/locks/unlocks a thread;
	// nil pointers leave a property unchanged.
	DiscordUpdateThread(ctx context.Context, threadID, name string, archived, locked *bool) error
	DiscordDeleteMessage(ctx context.Context, channelID, messageID string) error
	// DiscordPurgeMessages deletes the newest limit messages of a channel and
	// returns how many were removed.
	DiscordPurgeMessages(ctx context.Context, channelID string, limit int) (int, error)
	DiscordEditMessage(ctx context.Context, channelID, messageID, text string) error
	DiscordSendDM(ctx context.Context, userID, text string) (string, error)

	// Moderation.
	DiscordTimeoutMember(ctx context.Context, guild, user string, minutes int) error
	DiscordKickMember(ctx context.Context, guild, user, reason string) error
	DiscordBanMember(ctx context.Context, guild, user string, deleteMessageSeconds int, reason string) error
	DiscordUnbanMember(ctx context.Context, guild, user string) error
	DiscordBans(ctx context.Context, guild string, limit int) ([]DiscordBan, error)
	DiscordMemberInfo(ctx context.Context, guild, user string) (DiscordMember, error)
	DiscordSetMemberNickname(ctx context.Context, guild, user, nickname string) error
	DiscordRoles(ctx context.Context, guild string) ([]DiscordRole, error)
	DiscordAddMemberRole(ctx context.Context, guild, user, role string) error
	DiscordRemoveMemberRole(ctx context.Context, guild, user, role string) error
	// DiscordSearchMessages searches one guild's message index. channelID and
	// authorID are optional filters.
	DiscordSearchMessages(ctx context.Context, guild, query, channelID, authorID string, limit int) ([]DiscordRecentMessage, error)
	DiscordAuditLog(ctx context.Context, guild string, limit int) ([]DiscordAuditEntry, error)

	// DiscordRequireGuildChannel reports nil when channelID is a channel of a
	// guild the bot belongs to. Manage operations on a channel other than the
	// bound chat and the configured destinations go through this check, so a
	// prompt-injected channel id cannot reach DMs or unknown servers.
	DiscordRequireGuildChannel(ctx context.Context, channelID string) error
}

// WhatsAppSelf is the bot's own WhatsApp identity.
type WhatsAppSelf struct {
	JID      string
	LID      string
	PushName string
}

// WhatsAppGroup is one joined group in a listing.
type WhatsAppGroup struct {
	JID          string
	Name         string
	Participants int
}

// WhatsAppParticipant is one group member.
type WhatsAppParticipant struct {
	JID         string
	PhoneNumber string
	Admin       bool
	SuperAdmin  bool
}

// WhatsAppGroupDetail is one group's full metadata.
type WhatsAppGroupDetail struct {
	JID          string
	Name         string
	Topic        string
	Announce     bool
	Locked       bool
	Participants []WhatsAppParticipant
}

// WhatsAppGroupJoin is the outcome of joining a group through an invite link.
type WhatsAppGroupJoin struct {
	JID string
	// Pending reports that the group requires admin approval, so the join is
	// only a request: the bot is not a member yet.
	Pending bool
}

// WhatsAppGroupUpdate is one requested change to a group's properties. An
// empty name leaves the name unchanged; a nil topic leaves the topic
// unchanged (a pointer to "" removes it); nil booleans leave the flags
// unchanged.
type WhatsAppGroupUpdate struct {
	Name     string
	Topic    *string
	Announce *bool
	Locked   *bool
}

// WhatsAppMemberChange lists the participant changes of one group_members
// call. Each list holds user JIDs; the same JID may appear in at most one
// list.
type WhatsAppMemberChange struct {
	Add     []string
	Remove  []string
	Promote []string
	Demote  []string
}

// WhatsAppContactInfo is one WhatsApp user's public profile.
type WhatsAppContactInfo struct {
	JID        string
	PushName   string
	Status     string
	PictureURL string
}

// WhatsAppManager is the management surface behind whatsapp_manage. The
// WhatsApp adapter implements it; tests mock it.
type WhatsAppManager interface {
	WhatsAppSelf(ctx context.Context) (WhatsAppSelf, error)
	WhatsAppSetPresence(ctx context.Context, presence string) error
	WhatsAppSetAbout(ctx context.Context, text string) error
	WhatsAppGroups(ctx context.Context) ([]WhatsAppGroup, error)
	WhatsAppGroupInfo(ctx context.Context, group string) (WhatsAppGroupDetail, error)
	WhatsAppSetGroupPhoto(ctx context.Context, group string, data []byte) error
	WhatsAppGroupInviteLink(ctx context.Context, group string, reset bool) (string, error)
	WhatsAppAddReaction(ctx context.Context, chatJID, senderJID, messageID, emoji string) error

	// WhatsAppEditMessage replaces the text of one of the bot's own messages
	// (within WhatsApp's edit window).
	WhatsAppEditMessage(ctx context.Context, chatJID, messageID, text string) error
	// WhatsAppLastSentMessage reports the newest message the bot sent to the
	// chat, so edit and revoke can default to the bot's own message.
	WhatsAppLastSentMessage(chatJID string) (string, bool)
	// WhatsAppRevokeMessage deletes one message for everyone. authorJID keys
	// the target message's author: the bot's own JID for its messages, the
	// participant's JID when a group admin revokes someone else's.
	WhatsAppRevokeMessage(ctx context.Context, chatJID, authorJID, messageID string) error
	// WhatsAppSendPoll creates a poll (question plus 2–12 options, of which
	// each voter may pick selectable) in the target chat.
	WhatsAppSendPoll(ctx context.Context, chatJID, question string, options []string, selectable int) error
	WhatsAppCreateGroup(ctx context.Context, name string, participants []string) (WhatsAppGroup, error)
	WhatsAppUpdateGroup(ctx context.Context, group string, update WhatsAppGroupUpdate) error
	// WhatsAppUpdateGroupMembers applies one participant change batch,
	// returning the affected JIDs.
	WhatsAppUpdateGroupMembers(ctx context.Context, group string, change WhatsAppMemberChange) ([]string, error)
	WhatsAppLeaveGroup(ctx context.Context, group string) error
	// WhatsAppJoinGroup joins through an invite link and reports the group
	// JID (Pending when the group gates joins on admin approval).
	WhatsAppJoinGroup(ctx context.Context, link string) (WhatsAppGroupJoin, error)
	WhatsAppContact(ctx context.Context, userJID string) (WhatsAppContactInfo, error)
}
