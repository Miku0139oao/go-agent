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

// WhatsApp manage actions.
const (
	whatsappActionShow       = "show"
	whatsappActionPresence   = "presence"
	whatsappActionAbout      = "about"
	whatsappActionGroups     = "groups"
	whatsappActionGroupInfo  = "group_info"
	whatsappActionGroupPhoto = "group_photo"
	whatsappActionInviteLink = "invite_link"
	whatsappActionReact      = "react"
)

// maxWhatsAppAboutRunes is WhatsApp's cap on the profile about text.
const maxWhatsAppAboutRunes = 139

// maxGroupParticipantsListed bounds the participant list of group_info; big
// groups would otherwise flood the model's context.
const maxGroupParticipantsListed = 50

// whatsappManageArgs is the JSON payload of one whatsapp_manage call.
type whatsappManageArgs struct {
	Action   string `json:"action"`
	Presence string `json:"presence"`
	Text     string `json:"text"`
	Group    string `json:"group"`
	Path     string `json:"path"`
	Clear    bool   `json:"clear"`
	Reset    bool   `json:"reset"`
	Emoji    string `json:"emoji"`
	Message  string `json:"message"`
	To       string `json:"to"`
}

// whatsappManageConfig wires one whatsapp_manage tool.
type whatsappManageConfig struct {
	// manager is the live WhatsApp adapter's management surface.
	manager WhatsAppManager
	// workDir roots group-photo paths; only files inside it may be read.
	workDir string
	// current is the chat the session is bound to; nil outside chat sessions
	// (cron), where a reaction target always has to be named.
	current *Target
	// allowedChats lists the operator's gateway.send_targets destinations:
	// the chats a session without a bound chat (or from another chat) may
	// still act on.
	allowedChats []config.SendTargetConfig
	// lastInbound reports the last message the router admitted in the bound
	// chat, so react defaults to the triggering message.
	lastInbound func() (InboundRef, bool)
	logf        func(format string, args ...any)
}

// whatsappManageTool inspects and changes the bot's WhatsApp side: presence,
// about text, its groups (list, info, photo, invite link) and reactions.
type whatsappManageTool struct {
	cfg whatsappManageConfig
}

// newWhatsAppManageTool creates the whatsapp_manage tool.
func newWhatsAppManageTool(cfg whatsappManageConfig) *whatsappManageTool {
	return &whatsappManageTool{cfg: cfg}
}

// Name implements tools.Tool.
func (t *whatsappManageTool) Name() string { return tools.WhatsAppManageToolName }

// Description implements tools.Tool.
func (t *whatsappManageTool) Description() string {
	var b strings.Builder
	b.WriteString("Inspect and manage the bot's WhatsApp side. Actions: ")
	b.WriteString(`show (own JID, LID and push name); presence (available or unavailable); `)
	fmt.Fprintf(&b, "about (profile about text, at most %d characters); ", maxWhatsAppAboutRunes)
	b.WriteString(`groups (joined groups with participant counts, for finding a group's JID); `)
	b.WriteString(`group_info (name, topic, announce/locked flags, participants — group is a JID or a group name (exact, or a unique substring)); `)
	b.WriteString(`group_photo (set the group picture from path — JPEG or PNG inside the working directory, PNG is converted to JPEG — or clear=true to remove it; the bot must be a group admin); `)
	b.WriteString(`invite_link (the group's invite URL; reset=true revokes the old link and issues a new one); `)
	b.WriteString(`react (add an emoji reaction to the message that triggered this turn; WhatsApp needs the target message's author JID, so only that message can be reacted to). `)
	if t.boundChat() != nil {
		b.WriteString("to defaults to the current chat and message to the message that triggered this turn. ")
	}
	b.WriteString("Unlike Discord, WhatsApp does not let a linked device change the account's own profile photo; bot identity pictures are only possible per group (group_photo). ")
	return b.String()
}

// ParametersSchema implements tools.Tool.
func (t *whatsappManageTool) ParametersSchema() map[string]any {
	toDesc := "Reaction target chat JID. Defaults to the current chat; other chats must be configured in gateway.send_targets."
	messageDesc := "Message ID to react to. Defaults to the message that triggered this turn; WhatsApp can only react to that message."
	if t.boundChat() == nil {
		toDesc = "Reaction target chat JID (required: this session has no WhatsApp chat bound; must be configured in gateway.send_targets)."
		messageDesc = "Message ID to react to (required, and it must be the tracked inbound message: this session has no WhatsApp chat bound)."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{
					whatsappActionShow, whatsappActionPresence, whatsappActionAbout, whatsappActionGroups,
					whatsappActionGroupInfo, whatsappActionGroupPhoto, whatsappActionInviteLink, whatsappActionReact,
				},
			},
			"presence": map[string]any{
				"type":        "string",
				"enum":        []string{"available", "unavailable"},
				"description": "presence: the availability to broadcast.",
			},
			"text": map[string]any{
				"type":        "string",
				"description": "about: the new about text.",
			},
			"group": map[string]any{
				"type":        "string",
				"description": "group_info/group_photo/invite_link: a WhatsApp group JID (…@g.us) or a group name (exact, or a unique substring); group actions only reach groups the bot has joined.",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "group_photo: image file inside the working directory (JPEG or PNG, ≤8 MiB).",
			},
			"clear": map[string]any{
				"type":        "boolean",
				"description": "group_photo: remove the group picture instead of setting one.",
			},
			"reset": map[string]any{
				"type":        "boolean",
				"description": "invite_link: revoke the current invite link and issue a new one.",
			},
			"emoji": map[string]any{
				"type":        "string",
				"description": "react: the reaction emoji.",
			},
			"message": map[string]any{
				"type":        "string",
				"description": messageDesc,
			},
			"to": map[string]any{
				"type":        "string",
				"description": toDesc,
			},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

// Execute implements tools.Tool.
func (t *whatsappManageTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if t.cfg.manager == nil {
		return "", errors.New("whatsapp_manage: the WhatsApp adapter is not running")
	}
	var in whatsappManageArgs
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", fmt.Errorf("whatsapp_manage: decode arguments: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", errors.New("whatsapp_manage: unexpected trailing data after the arguments object")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case whatsappActionShow:
		return t.show(ctx)
	case whatsappActionPresence:
		return t.presence(ctx, in)
	case whatsappActionAbout:
		return t.about(ctx, in)
	case whatsappActionGroups:
		return t.groups(ctx)
	case whatsappActionGroupInfo:
		return t.groupInfo(ctx, in)
	case whatsappActionGroupPhoto:
		return t.groupPhoto(ctx, in)
	case whatsappActionInviteLink:
		return t.inviteLink(ctx, in)
	case whatsappActionReact:
		return t.react(ctx, in)
	case "":
		return "", errors.New("whatsapp_manage: action is required")
	default:
		return "", fmt.Errorf("whatsapp_manage: unknown action %q", action)
	}
}

// show reports the bot's own WhatsApp identity.
func (t *whatsappManageTool) show(ctx context.Context) (string, error) {
	self, err := t.cfg.manager.WhatsAppSelf(ctx)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "WhatsApp account: %s", self.JID)
	if self.LID != "" {
		fmt.Fprintf(&b, "\nLID: %s", self.LID)
	}
	if self.PushName != "" {
		fmt.Fprintf(&b, "\nPush name: %s", self.PushName)
	}
	return b.String(), nil
}

// presence broadcasts availability.
func (t *whatsappManageTool) presence(ctx context.Context, in whatsappManageArgs) (string, error) {
	presence := strings.ToLower(strings.TrimSpace(in.Presence))
	switch presence {
	case "available", "unavailable":
	default:
		return "", fmt.Errorf("whatsapp_manage: presence must be available or unavailable, got %q", in.Presence)
	}
	if err := t.cfg.manager.WhatsAppSetPresence(ctx, presence); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	return fmt.Sprintf("Presence set: %s.", presence), nil
}

// about sets the profile about text.
func (t *whatsappManageTool) about(ctx context.Context, in whatsappManageArgs) (string, error) {
	text := redact.Redact(strings.TrimSpace(in.Text))
	if text == "" {
		return "", errors.New("whatsapp_manage: about requires text")
	}
	if count := utf8.RuneCountInString(text); count > maxWhatsAppAboutRunes {
		return "", fmt.Errorf("whatsapp_manage: about is capped at %d characters, got %d", maxWhatsAppAboutRunes, count)
	}
	if err := t.cfg.manager.WhatsAppSetAbout(ctx, text); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: about updated")
	}
	return "About text updated.", nil
}

// groups lists joined groups.
func (t *whatsappManageTool) groups(ctx context.Context) (string, error) {
	groups, err := t.cfg.manager.WhatsAppGroups(ctx)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if len(groups) == 0 {
		return "The bot has not joined any WhatsApp groups.", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Joined groups (%d):", len(groups))
	for _, group := range groups {
		fmt.Fprintf(&b, "\n- %s (%s, %d participants)", group.Name, group.JID, group.Participants)
	}
	return b.String(), nil
}

// groupInfo reports one group's metadata and participants.
func (t *whatsappManageTool) groupInfo(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: group_info requires group (JID or exact name)")
	}
	detail, err := t.cfg.manager.WhatsAppGroupInfo(ctx, group)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)", detail.Name, detail.JID)
	if detail.Topic != "" {
		fmt.Fprintf(&b, "\nTopic: %s", redact.Redact(detail.Topic))
	}
	fmt.Fprintf(&b, "\nAnnounce-only: %t; locked: %t; participants: %d", detail.Announce, detail.Locked, len(detail.Participants))
	listed := detail.Participants
	if len(listed) > maxGroupParticipantsListed {
		listed = listed[:maxGroupParticipantsListed]
	}
	for _, participant := range listed {
		role := ""
		switch {
		case participant.SuperAdmin:
			role = " (super admin)"
		case participant.Admin:
			role = " (admin)"
		}
		fmt.Fprintf(&b, "\n- %s%s", participant.JID, role)
	}
	if omitted := len(detail.Participants) - len(listed); omitted > 0 {
		fmt.Fprintf(&b, "\n… and %d more participant(s)", omitted)
	}
	return b.String(), nil
}

// groupPhoto sets or clears a group picture.
func (t *whatsappManageTool) groupPhoto(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: group_photo requires group")
	}
	if in.Clear {
		if strings.TrimSpace(in.Path) != "" {
			return "", errors.New("whatsapp_manage: group_photo takes either path or clear, not both")
		}
		if err := t.cfg.manager.WhatsAppSetGroupPhoto(ctx, group, nil); err != nil {
			return "", fmt.Errorf("whatsapp_manage: %w", err)
		}
		return "Removed the group picture.", nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", errors.New("whatsapp_manage: group_photo requires path (JPEG or PNG inside the working directory) or clear=true")
	}
	media, err := loadManageImage(t.cfg.workDir, in.Path, "image/jpeg", "image/png")
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	// whatsmeow (and WhatsApp) only accept JPEG group photos, so a PNG is
	// re-encoded before upload instead of risking an invalid-format rejection.
	data := media.Data
	if media.MIMEType != "image/jpeg" {
		data, err = encodeJPEG(media.Data)
		if err != nil {
			return "", fmt.Errorf("whatsapp_manage: re-encode %q as JPEG: %w", media.Filename, err)
		}
	}
	if err := t.cfg.manager.WhatsAppSetGroupPhoto(ctx, group, data); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: group photo updated from %q (%d bytes, image/jpeg)", media.Filename, len(data))
	}
	return fmt.Sprintf("Updated the group picture (image/jpeg, %d bytes).", len(data)), nil
}

// inviteLink returns (and optionally resets) a group's invite link.
func (t *whatsappManageTool) inviteLink(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: invite_link requires group")
	}
	link, err := t.cfg.manager.WhatsAppGroupInviteLink(ctx, group, in.Reset)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if in.Reset {
		return fmt.Sprintf("New invite link (the previous link was revoked): %s", link), nil
	}
	return fmt.Sprintf("Invite link: %s", link), nil
}

// react adds an emoji reaction to the message that triggered the turn.
// WhatsApp reactions are keyed by the target message's author JID, so the
// only message the tool can address is the tracked inbound message; naming
// any other message is refused rather than sending a mis-keyed reaction.
func (t *whatsappManageTool) react(ctx context.Context, in whatsappManageArgs) (string, error) {
	emoji := strings.TrimSpace(in.Emoji)
	if emoji == "" {
		return "", errors.New("whatsapp_manage: react requires emoji")
	}
	chat, err := t.resolveChat(in.To)
	if err != nil {
		return "", err
	}
	message := strings.TrimSpace(in.Message)
	sender := ""
	if t.cfg.lastInbound != nil {
		if ref, ok := t.cfg.lastInbound(); ok && ref.Platform == "whatsapp" && ref.ChatID == chat {
			if message == "" {
				message = ref.MessageID
			}
			if message == ref.MessageID {
				sender = ref.UserID
			}
		}
	}
	if message == "" {
		return "", errors.New("whatsapp_manage: message is required: no inbound message is tracked for this chat")
	}
	if sender == "" {
		return "", errors.New("whatsapp_manage: WhatsApp reactions are keyed by the target message's author JID; only the message that triggered this turn (the tracked inbound message) can be reacted to")
	}
	if err := t.cfg.manager.WhatsAppAddReaction(ctx, chat, sender, message, emoji); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	return fmt.Sprintf("Reacted with %s to message %s.", emoji, message), nil
}

// resolveChat applies the reaction target policy: the bound chat and the
// configured gateway.send_targets destinations are permitted, nothing else —
// WhatsApp chat ids address real phone numbers.
func (t *whatsappManageTool) resolveChat(raw string) (string, error) {
	chat := strings.TrimSpace(raw)
	current := t.boundChat()
	if chat == "" {
		if current == nil {
			return "", errors.New("whatsapp_manage: to is required: this session has no WhatsApp chat bound")
		}
		chat = current.ChatID
	}
	if current != nil && chat == current.ChatID {
		return chat, nil
	}
	if sendTargetAllowed(t.cfg.allowedChats, "whatsapp", chat) {
		return chat, nil
	}
	return "", fmt.Errorf("whatsapp_manage: chat %s is not permitted; add \"whatsapp:%s\" to gateway.send_targets to allow it", chat, chat)
}

// boundChat returns the session's bound chat when it is a WhatsApp chat. The
// tool is registered in chats of both platforms, so a Discord-bound session
// has no WhatsApp chat default.
func (t *whatsappManageTool) boundChat() *Target {
	if t.cfg.current != nil && t.cfg.current.Platform == "whatsapp" {
		return t.cfg.current
	}
	return nil
}
