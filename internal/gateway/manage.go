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

// encodeJPEG re-encodes an image (PNG) as JPEG at quality 90. WhatsApp only
// accepts JPEG group photos, so PNG pictures are converted before upload.
func encodeJPEG(data []byte) ([]byte, error) {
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

// InboundRef identifies the last message the router admitted in a chat. It
// lets manage tools default "the message" of a reaction or thread to the one
// that triggered the turn, without the model having to know platform IDs.
type InboundRef struct {
	Platform  string
	ChatID    string
	MessageID string
	UserID    string
	At        time.Time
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
	DiscordSetUsername(ctx context.Context, username string) error
	DiscordSetNickname(ctx context.Context, guild, nickname string) error
	DiscordSetPresence(ctx context.Context, presence DiscordPresence) error
	DiscordGuildChannels(ctx context.Context, guild string) ([]DiscordGuildChannels, error)
	DiscordRecentMessages(ctx context.Context, channelID string, limit int) ([]DiscordRecentMessage, error)
	DiscordAddReaction(ctx context.Context, channelID, messageID, emoji string) error
	DiscordSetPinned(ctx context.Context, channelID, messageID string, pinned bool) error
	DiscordCreateThread(ctx context.Context, channelID, messageID, name string) (string, error)
	DiscordSendDM(ctx context.Context, userID, text string) (string, error)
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
}
