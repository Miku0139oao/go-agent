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
	whatsappActionEdit       = "edit"
	whatsappActionRevoke     = "revoke"
	whatsappActionPoll       = "poll"
	whatsappActionGroupNew   = "group_create"
	whatsappActionGroupUpd   = "group_update"
	whatsappActionGroupMemb  = "group_members"
	whatsappActionGroupLeave = "group_leave"
	whatsappActionGroupJoin  = "group_join"
	whatsappActionContact    = "contact"
)

// maxWhatsAppAboutRunes is WhatsApp's cap on the profile about text.
const maxWhatsAppAboutRunes = 139

// maxGroupParticipantsListed bounds the participant list of group_info; big
// groups would otherwise flood the model's context.
const maxGroupParticipantsListed = 50

// maxWhatsAppGroupNameRunes is WhatsApp's cap on a group name.
const maxWhatsAppGroupNameRunes = 25

// maxWhatsAppGroupTopicRunes is WhatsApp's practical cap on a group
// description.
const maxWhatsAppGroupTopicRunes = 512

// maxWhatsAppEditRunes bounds one edited message's text.
const maxWhatsAppEditRunes = 4000

// WhatsApp poll limits: a poll carries a question of up to 255 characters
// and 2–12 options of up to 100 characters each, of which one voter may pick
// between 1 and all of them.
const (
	maxWhatsAppPollQuestionRunes = 255
	maxWhatsAppPollOptionRunes   = 100
	maxWhatsAppPollOptions       = 12
)

// whatsappManageArgs is the JSON payload of one whatsapp_manage call.
type whatsappManageArgs struct {
	Action        string   `json:"action"`
	Presence      string   `json:"presence"`
	Text          string   `json:"text"`
	Group         string   `json:"group"`
	Path          string   `json:"path"`
	Clear         bool     `json:"clear"`
	Reset         bool     `json:"reset"`
	Emoji         string   `json:"emoji"`
	Message       string   `json:"message"`
	To            string   `json:"to"`
	Remove        bool     `json:"remove"`
	Author        string   `json:"author"`
	Name          string   `json:"name"`
	Topic         *string  `json:"topic"`
	Announce      *bool    `json:"announce"`
	Locked        *bool    `json:"locked"`
	Add           []string `json:"add"`
	RemoveMembers []string `json:"remove_members"`
	Promote       []string `json:"promote"`
	Demote        []string `json:"demote"`
	Members       []string `json:"participants"`
	Link          string   `json:"link"`
	User          string   `json:"user"`
	Options       []string `json:"options"`
	Selectable    int      `json:"selectable"`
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
	b.WriteString("Inspect and manage the bot's WhatsApp side. Identity: ")
	b.WriteString(`show (own JID, LID and push name); presence (available or unavailable); `)
	fmt.Fprintf(&b, "about (profile about text, at most %d characters); contact (a user's push name, status and picture URL: user is a phone number or JID). ", maxWhatsAppAboutRunes)
	b.WriteString("Groups: ")
	b.WriteString(`groups (joined groups with participant counts, for finding a group's JID); `)
	b.WriteString(`group_info (name, topic, announce/locked flags, participants — group is a JID or a group name (exact, or a unique substring)); `)
	b.WriteString(`group_photo (set the group picture from path — JPEG or PNG inside the working directory, PNG is converted to JPEG — or clear=true to remove it; the bot must be a group admin); `)
	b.WriteString(`invite_link (the group's invite URL; reset=true revokes the old link and issues a new one); `)
	b.WriteString(`group_create (name ≤25 characters, participants optional: phone numbers or JIDs); group_update (name and/or topic, announce, locked — the bot must be a group admin); `)
	b.WriteString(`group_members (add / remove_members / promote / demote participant lists; the bot must be a group admin); group_leave; group_join (link: a chat.whatsapp.com invite URL). `)
	b.WriteString("Messages: ")
	b.WriteString(`react (add an emoji reaction to the message that triggered this turn, or remove=true to take it back; WhatsApp needs the target message's author JID, so only that message can be reacted to); `)
	b.WriteString(`edit (replace the text of one of the bot's own messages: text, plus message — defaults to the bot's most recent message in the chat; WhatsApp enforces the edit window); `)
	b.WriteString(`revoke (delete a message for everyone: message defaults to the bot's most recent message; to revoke a user's message as a group admin, message must name the triggering message, optionally with author); `)
	b.WriteString(`poll (create a poll: text is the question, options holds 2–12 labels, selectable says how many one voter may pick — default 1; to names the chat). `)
	if t.boundChat() != nil {
		b.WriteString("to defaults to the current chat and react's message to the message that triggered this turn. ")
	}
	b.WriteString("group_create participants and group_members add are limited to allowed contacts (the bound chat's user or gateway.send_targets destinations); contact lookups are limited the same way. ")
	b.WriteString("Unlike Discord, WhatsApp does not let a linked device change the account's own profile photo; bot identity pictures are only possible per group (group_photo). ")
	return b.String()
}

// ParametersSchema implements tools.Tool.
func (t *whatsappManageTool) ParametersSchema() map[string]any {
	toDesc := "Target chat JID. Defaults to the current chat; other chats must be configured in gateway.send_targets (react/edit/revoke/poll)."
	messageDesc := "Message ID (react/edit/revoke). react defaults to — and can only address — the message that triggered this turn; edit and revoke default to the bot's most recent message in the chat."
	if t.boundChat() == nil {
		toDesc = "Target chat JID (required: this session has no WhatsApp chat bound; must be configured in gateway.send_targets)."
		messageDesc = "Message ID (react/edit/revoke). react always requires it and it must be the tracked inbound message; edit and revoke default to the bot's most recent message in the target chat."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{
					whatsappActionShow, whatsappActionPresence, whatsappActionAbout, whatsappActionGroups,
					whatsappActionGroupInfo, whatsappActionGroupPhoto, whatsappActionInviteLink, whatsappActionReact,
					whatsappActionEdit, whatsappActionRevoke, whatsappActionPoll, whatsappActionGroupNew, whatsappActionGroupUpd,
					whatsappActionGroupMemb, whatsappActionGroupLeave, whatsappActionGroupJoin, whatsappActionContact,
				},
			},
			"presence": map[string]any{
				"type":        "string",
				"enum":        []string{"available", "unavailable"},
				"description": "presence: the availability to broadcast.",
			},
			"text": map[string]any{
				"type":        "string",
				"description": fmt.Sprintf("about: the new about text. edit: the replacement message text (≤%d characters). poll: the poll question (≤%d characters).", maxWhatsAppEditRunes, maxWhatsAppPollQuestionRunes),
			},
			"options": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": fmt.Sprintf("poll: 2–%d option labels (each ≤%d characters, no duplicates).", maxWhatsAppPollOptions, maxWhatsAppPollOptionRunes),
			},
			"selectable": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     maxWhatsAppPollOptions,
				"description": "poll: how many options one voter may pick (default 1, at most the number of options).",
			},
			"group": map[string]any{
				"type":        "string",
				"description": "group_info/group_photo/invite_link/group_update/group_members/group_leave: a WhatsApp group JID (…@g.us) or a group name (exact, or a unique substring); group actions only reach groups the bot has joined, and group_photo/group_update/group_members/group_leave (plus invite_link with reset=true) additionally require the group to be the current chat or a gateway.send_targets destination.",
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
				"description": "invite_link: revoke the current invite link and issue a new one (reset counts as a mutation, so the group must be the current chat or a gateway.send_targets destination).",
			},
			"emoji": map[string]any{
				"type":        "string",
				"description": "react: the reaction emoji (omit with remove=true).",
			},
			"remove": map[string]any{
				"type":        "boolean",
				"description": "react: remove the bot's reaction instead of adding one.",
			},
			"message": map[string]any{
				"type":        "string",
				"description": messageDesc,
			},
			"to": map[string]any{
				"type":        "string",
				"description": toDesc,
			},
			"author": map[string]any{
				"type":        "string",
				"description": "revoke: the target message's author JID when revoking someone else's message (group admins only); requires message (naming the tracked inbound message defaults the author to its sender).",
			},
			"name": map[string]any{
				"type":        "string",
				"description": fmt.Sprintf("group_create: the new group name (≤%d characters). group_update: the new name.", maxWhatsAppGroupNameRunes),
			},
			"topic": map[string]any{
				"type":        "string",
				"description": "group_update: the new description; an empty string removes it.",
			},
			"announce": map[string]any{
				"type":        "boolean",
				"description": "group_update: announce-only mode (only admins may send messages).",
			},
			"locked": map[string]any{
				"type":        "boolean",
				"description": "group_update: locked mode (only admins may edit group info).",
			},
			"add": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "group_members: phone numbers or user JIDs to add.",
			},
			"remove_members": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "group_members: phone numbers or user JIDs to remove.",
			},
			"promote": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "group_members: phone numbers or user JIDs to promote to admin.",
			},
			"demote": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "group_members: phone numbers or user JIDs to demote from admin.",
			},
			"participants": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "group_create: phone numbers or user JIDs to include.",
			},
			"link": map[string]any{
				"type":        "string",
				"description": "group_join: a chat.whatsapp.com invite URL (or its bare code).",
			},
			"user": map[string]any{
				"type":        "string",
				"description": "contact: the user's phone number or JID.",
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
	case whatsappActionEdit:
		return t.edit(ctx, in)
	case whatsappActionRevoke:
		return t.revoke(ctx, in)
	case whatsappActionPoll:
		return t.poll(ctx, in)
	case whatsappActionGroupNew:
		return t.groupCreate(ctx, in)
	case whatsappActionGroupUpd:
		return t.groupUpdate(ctx, in)
	case whatsappActionGroupMemb:
		return t.groupMembers(ctx, in)
	case whatsappActionGroupLeave:
		return t.groupLeave(ctx, in)
	case whatsappActionGroupJoin:
		return t.groupJoin(ctx, in)
	case whatsappActionContact:
		return t.contact(ctx, in)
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
		// LID-addressed groups list opaque LIDs; the phone number makes the
		// list actionable.
		phone := ""
		if participant.PhoneNumber != "" && participant.PhoneNumber != participant.JID {
			phone = " [" + participant.PhoneNumber + "]"
		}
		fmt.Fprintf(&b, "\n- %s%s%s", participant.JID, phone, role)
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
	if err := t.checkGroupMutation(ctx, group); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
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
	if in.Reset {
		// Resetting revokes the current link, so it is a mutation and follows
		// the same destination policy as the other group mutations. Reading
		// the existing link stays available for any joined group.
		if err := t.checkGroupMutation(ctx, group); err != nil {
			return "", fmt.Errorf("whatsapp_manage: %w", err)
		}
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

// react adds (or, with remove, takes back) an emoji reaction on the message
// that triggered the turn. WhatsApp reactions are keyed by the target
// message's author JID, so the only message the tool can address is the
// tracked inbound message; naming any other message is refused rather than
// sending a mis-keyed reaction.
func (t *whatsappManageTool) react(ctx context.Context, in whatsappManageArgs) (string, error) {
	emoji := strings.TrimSpace(in.Emoji)
	if !in.Remove && emoji == "" {
		return "", errors.New("whatsapp_manage: react requires emoji (or remove=true)")
	}
	if in.Remove && emoji != "" {
		return "", errors.New("whatsapp_manage: react takes either emoji or remove=true, not both")
	}
	chat, err := t.resolveChat(in.To)
	if err != nil {
		return "", err
	}
	message := strings.TrimSpace(in.Message)
	sender := ""
	if ref, ok := t.trackedInbound(chat); ok {
		if message == "" {
			message = ref.MessageID
		}
		if message == ref.MessageID {
			// The message key must name the participant identity the original
			// message carries (a LID in LID-addressed groups); UserID is the
			// policy-canonicalized phone number and may not match.
			sender = ref.ParticipantJID
			if sender == "" {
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
	if in.Remove {
		return fmt.Sprintf("Removed the reaction from message %s.", message), nil
	}
	return fmt.Sprintf("Reacted with %s to message %s.", emoji, message), nil
}

// poll creates a WhatsApp poll in the target chat. WhatsApp enforces its own
// limits too; the checks here keep a rejected send from looking like a
// transport failure.
func (t *whatsappManageTool) poll(ctx context.Context, in whatsappManageArgs) (string, error) {
	chat, err := t.resolveChat(in.To)
	if err != nil {
		return "", err
	}
	// Every outbound text path redacts registered secrets; the poll question
	// and its options leave the process the same way.
	question := redact.Redact(strings.TrimSpace(in.Text))
	if question == "" {
		return "", errors.New("whatsapp_manage: poll requires text (the poll question)")
	}
	if n := len([]rune(question)); n > maxWhatsAppPollQuestionRunes {
		return "", fmt.Errorf("whatsapp_manage: the poll question is %d characters; WhatsApp allows at most %d", n, maxWhatsAppPollQuestionRunes)
	}
	if len(in.Options) < 2 || len(in.Options) > maxWhatsAppPollOptions {
		return "", fmt.Errorf("whatsapp_manage: poll needs 2 to %d options, got %d", maxWhatsAppPollOptions, len(in.Options))
	}
	options := make([]string, 0, len(in.Options))
	seen := make(map[string]bool, len(in.Options))
	for _, raw := range in.Options {
		option := redact.Redact(strings.TrimSpace(raw))
		if option == "" {
			return "", errors.New("whatsapp_manage: poll options must be non-empty")
		}
		if n := len([]rune(option)); n > maxWhatsAppPollOptionRunes {
			return "", fmt.Errorf("whatsapp_manage: poll option %q is %d characters; WhatsApp allows at most %d", option, n, maxWhatsAppPollOptionRunes)
		}
		if seen[option] {
			return "", fmt.Errorf("whatsapp_manage: poll option %q appears twice", option)
		}
		seen[option] = true
		options = append(options, option)
	}
	selectable := in.Selectable
	if selectable == 0 {
		selectable = 1
	}
	if selectable < 1 || selectable > len(options) {
		return "", fmt.Errorf("whatsapp_manage: selectable must be between 1 and the number of options (%d), got %d", len(options), selectable)
	}
	if err := t.cfg.manager.WhatsAppSendPoll(ctx, chat, question, options, selectable); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: sent poll %q (%d options, selectable %d) to %s", question, len(options), selectable, chat)
	}
	return fmt.Sprintf("Sent the poll %q to %s (%d options; each voter may pick %d).", question, chat, len(options), selectable), nil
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
