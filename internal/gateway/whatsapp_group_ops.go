package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/redact"
	"go.mau.fi/whatsmeow/types"
)

// This file holds the whatsapp_manage actions that operate messages and
// groups: edit/revoke, group creation/updates/membership/leave/join, and
// contact lookup.

// trackedInbound returns the chat's turn-triggering inbound message, when it
// belongs to chat.
func (t *whatsappManageTool) trackedInbound(chat string) (InboundRef, bool) {
	if t.cfg.lastInbound == nil {
		return InboundRef{}, false
	}
	ref, ok := t.cfg.lastInbound()
	if !ok || ref.Platform != "whatsapp" || ref.ChatID != chat || ref.MessageID == "" {
		return InboundRef{}, false
	}
	return ref, true
}

// edit replaces the text of one of the bot's own recent messages.
func (t *whatsappManageTool) edit(ctx context.Context, in whatsappManageArgs) (string, error) {
	chat, err := t.resolveChat(in.To)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	text := redact.Redact(strings.TrimSpace(in.Text))
	if text == "" {
		return "", errors.New("whatsapp_manage: edit requires text")
	}
	if count := utf8.RuneCountInString(text); count > maxWhatsAppEditRunes {
		return "", fmt.Errorf("whatsapp_manage: edit text is capped at %d characters, got %d", maxWhatsAppEditRunes, count)
	}
	message := strings.TrimSpace(in.Message)
	if ref, ok := t.trackedInbound(chat); ok && message == ref.MessageID {
		return "", errors.New("whatsapp_manage: edit only works on the bot's own messages; the message that triggered this turn belongs to the user")
	}
	if message == "" {
		// The bot's own newest message is the useful default; the triggering
		// user message could never be edited.
		if last, ok := t.cfg.manager.WhatsAppLastSentMessage(chat); ok {
			message = last
		}
	}
	if message == "" {
		return "", errors.New("whatsapp_manage: edit needs message: no recent message from the bot is tracked in this chat")
	}
	if err := t.cfg.manager.WhatsAppEditMessage(ctx, chat, message, text); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	return fmt.Sprintf("Edited message %s.", message), nil
}

// revoke deletes a message for everyone.
func (t *whatsappManageTool) revoke(ctx context.Context, in whatsappManageArgs) (string, error) {
	chat, err := t.resolveChat(in.To)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	message := strings.TrimSpace(in.Message)
	author := strings.TrimSpace(in.Author)
	if author != "" && message == "" {
		// An explicit author keys a specific someone-else message; without a
		// message the default would mis-key the bot's own newest message.
		return "", errors.New("whatsapp_manage: revoke with author requires message (the id of the message to revoke)")
	}
	if message == "" {
		// No message named: the bot's own newest message is the default (a
		// bare revoke must never delete the user's triggering message).
		if last, ok := t.cfg.manager.WhatsAppLastSentMessage(chat); ok {
			message = last
		}
	}
	if message == "" {
		return "", errors.New("whatsapp_manage: revoke needs message: no recent message from the bot is tracked in this chat")
	}
	if author == "" {
		// Naming the tracked inbound message revokes the user's message; the
		// quote-style key needs that message's actual participant identity
		// (a LID in LID-addressed groups).
		if ref, ok := t.trackedInbound(chat); ok && message == ref.MessageID {
			author = ref.ParticipantJID
			if author == "" {
				author = ref.UserID
			}
		}
	}
	if err := t.cfg.manager.WhatsAppRevokeMessage(ctx, chat, author, message); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: revoked message %s (author %q)", message, author)
	}
	return fmt.Sprintf("Revoked message %s for everyone.", message), nil
}

// groupCreate creates a group. Every participant must pass the contact
// allowlist: creating a group invites (and messages) those numbers, so a
// prompt-injected chat cannot make the bot contact arbitrary users.
func (t *whatsappManageTool) groupCreate(ctx context.Context, in whatsappManageArgs) (string, error) {
	name := strings.TrimSpace(in.Name)
	if count := utf8.RuneCountInString(name); count < 1 || count > maxWhatsAppGroupNameRunes {
		return "", fmt.Errorf("whatsapp_manage: group_create name must be 1-%d characters, got %d", maxWhatsAppGroupNameRunes, count)
	}
	participants := make([]string, 0, len(in.Members))
	seen := map[string]struct{}{}
	for _, raw := range in.Members {
		jid, err := t.allowUserRef("participant", raw)
		if err != nil {
			return "", fmt.Errorf("whatsapp_manage: %w", err)
		}
		if _, dup := seen[jid.String()]; dup {
			continue
		}
		seen[jid.String()] = struct{}{}
		participants = append(participants, strings.TrimSpace(raw))
	}
	group, err := t.cfg.manager.WhatsAppCreateGroup(ctx, name, participants)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: created group %s (%s)", group.Name, group.JID)
	}
	return fmt.Sprintf("Created group %s (%s) with %d participant(s).", group.Name, group.JID, group.Participants), nil
}

// groupUpdate applies group property changes.
func (t *whatsappManageTool) groupUpdate(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: group_update requires group")
	}
	if err := t.checkGroupMutation(ctx, group); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	name := strings.TrimSpace(in.Name)
	if name != "" {
		if count := utf8.RuneCountInString(name); count > maxWhatsAppGroupNameRunes {
			return "", fmt.Errorf("whatsapp_manage: group name is capped at %d characters, got %d", maxWhatsAppGroupNameRunes, count)
		}
	}
	update := WhatsAppGroupUpdate{Name: name, Announce: in.Announce, Locked: in.Locked}
	if in.Topic != nil {
		topic := redact.Redact(strings.TrimSpace(*in.Topic))
		if count := utf8.RuneCountInString(topic); count > maxWhatsAppGroupTopicRunes {
			return "", fmt.Errorf("whatsapp_manage: group topic is capped at %d characters, got %d", maxWhatsAppGroupTopicRunes, count)
		}
		update.Topic = &topic
	}
	if name == "" && update.Topic == nil && in.Announce == nil && in.Locked == nil {
		return "", errors.New("whatsapp_manage: group_update needs at least one of name, topic, announce or locked")
	}
	if err := t.cfg.manager.WhatsAppUpdateGroup(ctx, group, update); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	var changes []string
	if name != "" {
		changes = append(changes, fmt.Sprintf("name %q", name))
	}
	if update.Topic != nil {
		if *update.Topic == "" {
			changes = append(changes, "topic removed")
		} else {
			changes = append(changes, "topic updated")
		}
	}
	if in.Announce != nil {
		changes = append(changes, fmt.Sprintf("announce=%t", *in.Announce))
	}
	if in.Locked != nil {
		changes = append(changes, fmt.Sprintf("locked=%t", *in.Locked))
	}
	return fmt.Sprintf("Updated group %s: %s.", group, strings.Join(changes, ", ")), nil
}

// groupMembers applies one participant change batch.
func (t *whatsappManageTool) groupMembers(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: group_members requires group")
	}
	if err := t.checkGroupMutation(ctx, group); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	total := len(in.Add) + len(in.RemoveMembers) + len(in.Promote) + len(in.Demote)
	if total == 0 {
		return "", errors.New("whatsapp_manage: group_members needs at least one of add, remove_members, promote or demote")
	}
	// Every added user must pass the contact allowlist: adding someone puts
	// them in the group and notifies them, i.e. it initiates contact.
	for _, raw := range in.Add {
		if _, err := t.allowUserRef("participant", raw); err != nil {
			return "", fmt.Errorf("whatsapp_manage: %w", err)
		}
	}
	// References are canonicalized first so equivalent spellings of one user
	// ("852…", "+852…", "852…@s.whatsapp.net") collide. Repeats within one
	// list are deduped silently; a participant in two different lists is
	// refused, because the server would apply the first change and fail the
	// second confusingly — except add+promote, which is a legitimate
	// sequence (a new member promoted as they arrive).
	type seenLists struct {
		first string
		lists map[string]bool
	}
	seen := map[string]*seenLists{}
	addRefs := make([]string, 0, len(in.Add))
	removeRefs := make([]string, 0, len(in.RemoveMembers))
	promoteRefs := make([]string, 0, len(in.Promote))
	demoteRefs := make([]string, 0, len(in.Demote))
	lists := []struct {
		refs  []string
		label string
		out   *[]string
	}{
		{in.Add, "add", &addRefs},
		{in.RemoveMembers, "remove_members", &removeRefs},
		{in.Promote, "promote", &promoteRefs},
		{in.Demote, "demote", &demoteRefs},
	}
	for _, list := range lists {
		for _, raw := range list.refs {
			jid, err := parseUserJID("participant", raw)
			if err != nil {
				return "", fmt.Errorf("whatsapp_manage: %w", err)
			}
			key := jid.String()
			if entry, ok := seen[key]; ok {
				if entry.lists[list.label] {
					continue
				}
				allowPair := (entry.lists["add"] && list.label == "promote") ||
					(entry.lists["promote"] && list.label == "add")
				if !allowPair {
					return "", fmt.Errorf("whatsapp_manage: %s appears in both %s and %s", raw, entry.first, list.label)
				}
				entry.lists[list.label] = true
				*list.out = append(*list.out, raw)
				continue
			}
			seen[key] = &seenLists{first: list.label, lists: map[string]bool{list.label: true}}
			*list.out = append(*list.out, raw)
		}
	}
	change := WhatsAppMemberChange{Add: addRefs, Remove: removeRefs, Promote: promoteRefs, Demote: demoteRefs}
	affected, err := t.cfg.manager.WhatsAppUpdateGroupMembers(ctx, group, change)
	if err != nil {
		// The batches apply independently: report what already changed so a
		// retry does not look like it should redo everything.
		if len(affected) > 0 {
			return "", fmt.Errorf("whatsapp_manage: applied %d change(s) before the failure (%s): %w",
				len(affected), strings.Join(affected, ", "), err)
		}
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: group %s membership update affected %d participant(s)", group, len(affected))
	}
	if len(affected) == 0 {
		return fmt.Sprintf("Applied the membership change to group %s.", group), nil
	}
	return fmt.Sprintf("Updated %d participant(s) in group %s:\n- %s", len(affected), group, strings.Join(affected, "\n- ")), nil
}

// groupLeave leaves a group.
func (t *whatsappManageTool) groupLeave(ctx context.Context, in whatsappManageArgs) (string, error) {
	group := strings.TrimSpace(in.Group)
	if group == "" {
		return "", errors.New("whatsapp_manage: group_leave requires group")
	}
	if err := t.checkGroupMutation(ctx, group); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if err := t.cfg.manager.WhatsAppLeaveGroup(ctx, group); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: left group %q", group)
	}
	return fmt.Sprintf("Left group %s.", group), nil
}

// groupJoin joins a group through an invite link.
func (t *whatsappManageTool) groupJoin(ctx context.Context, in whatsappManageArgs) (string, error) {
	link := strings.TrimSpace(in.Link)
	if link == "" {
		return "", errors.New("whatsapp_manage: group_join requires link (a chat.whatsapp.com invite URL)")
	}
	joined, err := t.cfg.manager.WhatsAppJoinGroup(ctx, link)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: whatsapp_manage: joined group %s (pending=%t)", joined.JID, joined.Pending)
	}
	if joined.Pending {
		return fmt.Sprintf("Requested to join group %s; the group requires admin approval.", joined.JID), nil
	}
	return fmt.Sprintf("Joined group %s.", joined.JID), nil
}

// contact reports one user's public profile.
func (t *whatsappManageTool) contact(ctx context.Context, in whatsappManageArgs) (string, error) {
	user := strings.TrimSpace(in.User)
	if user == "" {
		return "", errors.New("whatsapp_manage: contact requires user (a phone number or user JID)")
	}
	if _, err := t.allowUserRef("user", user); err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	info, err := t.cfg.manager.WhatsAppContact(ctx, user)
	if err != nil {
		return "", fmt.Errorf("whatsapp_manage: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Contact %s", info.JID)
	if info.PushName != "" {
		fmt.Fprintf(&b, ": %s", info.PushName)
	}
	if info.Status != "" {
		fmt.Fprintf(&b, "\nStatus: %s", redact.Redact(info.Status))
	}
	if info.PictureURL != "" {
		fmt.Fprintf(&b, "\nPicture: %s", info.PictureURL)
	}
	return b.String(), nil
}

// checkGroupMutation applies the destination policy to group-changing
// actions: the target must be the bound chat or a gateway.send_targets
// destination. Group membership alone is not enough — otherwise injected
// chat content could chain group_join with group_update/group_photo to
// publish workspace content into a group the operator never designated.
func (t *whatsappManageTool) checkGroupMutation(ctx context.Context, group string) error {
	group = strings.TrimSpace(group)
	current := t.boundChat()
	if current != nil && group == current.ChatID {
		return nil
	}
	if sendTargetAllowed(t.cfg.allowedChats, "whatsapp", group) {
		return nil
	}
	// The argument may be a group name: resolve it to the JID and check again.
	detail, err := t.cfg.manager.WhatsAppGroupInfo(ctx, group)
	if err != nil {
		return fmt.Errorf("group %s is not permitted (it must be the current chat or a gateway.send_targets destination): %w", group, err)
	}
	if current != nil && detail.JID == current.ChatID {
		return nil
	}
	if sendTargetAllowed(t.cfg.allowedChats, "whatsapp", detail.JID) {
		return nil
	}
	return fmt.Errorf("group %s (%s) is not the current chat and not a gateway.send_targets destination; add \"whatsapp:%s\" to allow changing it", group, detail.JID, detail.JID)
}

// allowUserRef parses a user reference and enforces the WhatsApp contact
// policy: a phone number may be contacted (group invite, group add, profile
// lookup) only when it is the bound chat's user or a configured
// gateway.send_targets destination. Prompt-injected chat content must not be
// able to make the bot initiate contact with arbitrary numbers.
func (t *whatsappManageTool) allowUserRef(kind, raw string) (types.JID, error) {
	jid, err := parseUserJID(kind, raw)
	if err != nil {
		return types.JID{}, err
	}
	if t.userAllowed(jid) {
		return jid, nil
	}
	return types.JID{}, fmt.Errorf("%s %s is not an allowed WhatsApp contact; add \"whatsapp:%s\" to gateway.send_targets to allow it", kind, jid.User, jid.String())
}

// userAllowed reports whether jid is the bound chat's own user or an allowed
// destination.
func (t *whatsappManageTool) userAllowed(jid types.JID) bool {
	matches := func(chatID string) bool {
		other, err := parseChatJID(chatID)
		if err != nil {
			return false
		}
		switch other.Server {
		case types.DefaultUserServer, types.HiddenUserServer:
		default:
			return false
		}
		if jid == other {
			return true
		}
		// A phone-number match also covers the LID/PN alias of one user only
		// when both sides are phone numbers; the LID↔PN mapping lives in the
		// adapter's store, not here.
		return jid.Server == types.DefaultUserServer && other.Server == types.DefaultUserServer &&
			strings.TrimPrefix(jid.User, "+") == strings.TrimPrefix(other.User, "+")
	}
	if current := t.boundChat(); current != nil && matches(current.ChatID) {
		return true
	}
	for _, entry := range t.cfg.allowedChats {
		if !strings.EqualFold(strings.TrimSpace(entry.Platform), "whatsapp") {
			continue
		}
		if matches(strings.TrimSpace(entry.ChatID)) {
			return true
		}
	}
	return false
}
