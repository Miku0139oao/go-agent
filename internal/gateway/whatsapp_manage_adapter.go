package gateway

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// This file implements WhatsAppManager on the WhatsApp adapter: the
// management surface behind the whatsapp_manage tool.

// waClient returns the live client, or nil before Start.
func (a *WhatsAppAdapter) waClient() *whatsmeow.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.client
}

// WhatsAppSelf reports the bot's own WhatsApp identity.
func (a *WhatsAppAdapter) WhatsAppSelf(ctx context.Context) (WhatsAppSelf, error) {
	a.mu.Lock()
	client := a.client
	ownJID, ownLID := a.ownJID, a.ownLID
	a.mu.Unlock()
	if client == nil {
		return WhatsAppSelf{}, errors.New("whatsapp adapter is not running")
	}
	self := WhatsAppSelf{JID: ownJID.String()}
	if !ownLID.IsEmpty() {
		self.LID = ownLID.String()
	}
	if client.Store != nil {
		self.PushName = client.Store.PushName
	}
	return self, nil
}

// WhatsAppSetPresence broadcasts the availability state.
func (a *WhatsAppAdapter) WhatsAppSetPresence(ctx context.Context, presence string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	var state types.Presence
	switch strings.ToLower(strings.TrimSpace(presence)) {
	case "available":
		state = types.PresenceAvailable
	case "unavailable":
		state = types.PresenceUnavailable
	default:
		return fmt.Errorf("unknown presence %q", presence)
	}
	if err := client.SendPresence(ctx, state); err != nil {
		return fmt.Errorf("broadcast presence: %w", err)
	}
	return nil
}

// WhatsAppSetAbout sets the profile about text.
func (a *WhatsAppAdapter) WhatsAppSetAbout(ctx context.Context, text string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	about := text
	if err := client.SetStatusMessage(ctx, types.SetStatusInput{Text: &about}); err != nil {
		return fmt.Errorf("update the about text: %w", err)
	}
	return nil
}

// WhatsAppGroups lists the joined groups.
func (a *WhatsAppAdapter) WhatsAppGroups(ctx context.Context) ([]WhatsAppGroup, error) {
	client := a.waClient()
	if client == nil {
		return nil, errors.New("whatsapp adapter is not running")
	}
	groups, err := client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("list joined groups: %w", err)
	}
	out := make([]WhatsAppGroup, 0, len(groups))
	for _, group := range groups {
		if group == nil {
			continue
		}
		count := group.ParticipantCount
		if count == 0 {
			count = len(group.Participants)
		}
		out = append(out, WhatsAppGroup{JID: group.JID.String(), Name: group.GroupName.Name, Participants: count})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// resolveGroup turns a group JID or exact/unique name into live group info.
// Only a reference containing '@' is parsed as a JID: ParseJID accepts any
// plain string (treating it as a server), so a bare group name must fall
// through to the name search instead.
func (a *WhatsAppAdapter) resolveGroup(ctx context.Context, client *whatsmeow.Client, ref string) (*types.GroupInfo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("group is required")
	}
	if strings.Contains(ref, "@") {
		jid, err := types.ParseJID(ref)
		if err != nil {
			return nil, fmt.Errorf("invalid group JID %q", ref)
		}
		if jid.Server != types.GroupServer {
			return nil, fmt.Errorf("%q is not a group JID (want …@g.us)", ref)
		}
		info, err := client.GetGroupInfo(ctx, jid.ToNonAD())
		if err != nil {
			return nil, fmt.Errorf("read group %s: %w", ref, err)
		}
		return info, nil
	}
	groups, err := client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve group %q: %w", ref, err)
	}
	var exact, loose []*types.GroupInfo
	for _, group := range groups {
		if group == nil {
			continue
		}
		name := group.GroupName.Name
		if strings.EqualFold(name, ref) {
			exact = append(exact, group)
		} else if strings.Contains(strings.ToLower(name), strings.ToLower(ref)) {
			loose = append(loose, group)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = loose
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no joined group matches %q; run the groups action to list them", ref)
	case 1:
		info, err := client.GetGroupInfo(ctx, matches[0].JID)
		if err != nil {
			return nil, fmt.Errorf("read group %s: %w", matches[0].GroupName.Name, err)
		}
		return info, nil
	default:
		var names []string
		for _, group := range matches {
			names = append(names, group.GroupName.Name)
		}
		return nil, fmt.Errorf("%q matches %d groups (%s); use the exact name or the group JID", ref, len(matches), strings.Join(names, ", "))
	}
}

// WhatsAppGroupInfo reports one group's metadata and participants.
func (a *WhatsAppAdapter) WhatsAppGroupInfo(ctx context.Context, group string) (WhatsAppGroupDetail, error) {
	client := a.waClient()
	if client == nil {
		return WhatsAppGroupDetail{}, errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return WhatsAppGroupDetail{}, err
	}
	detail := WhatsAppGroupDetail{
		JID:      info.JID.String(),
		Name:     info.GroupName.Name,
		Topic:    info.GroupTopic.Topic,
		Announce: info.GroupAnnounce.IsAnnounce,
		Locked:   info.GroupLocked.IsLocked,
	}
	for _, participant := range info.Participants {
		entry := WhatsAppParticipant{
			JID:        participant.JID.String(),
			Admin:      participant.IsAdmin,
			SuperAdmin: participant.IsSuperAdmin,
		}
		if !participant.PhoneNumber.IsEmpty() {
			entry.PhoneNumber = participant.PhoneNumber.String()
		}
		detail.Participants = append(detail.Participants, entry)
	}
	return detail, nil
}

// WhatsAppSetGroupPhoto sets a group picture, or removes it when data is nil.
// The bot must be a group admin; WhatsApp enforces that and the error is
// surfaced.
func (a *WhatsAppAdapter) WhatsAppSetGroupPhoto(ctx context.Context, group string, data []byte) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return err
	}
	if _, err := client.SetGroupPhoto(ctx, info.JID, data); err != nil {
		return fmt.Errorf("update the group picture: %w", err)
	}
	return nil
}

// WhatsAppGroupInviteLink returns a group's invite link, optionally revoking
// the previous one.
func (a *WhatsAppAdapter) WhatsAppGroupInviteLink(ctx context.Context, group string, reset bool) (string, error) {
	client := a.waClient()
	if client == nil {
		return "", errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return "", err
	}
	link, err := client.GetGroupInviteLink(ctx, info.JID, reset)
	if err != nil {
		return "", fmt.Errorf("get the invite link: %w", err)
	}
	return link, nil
}

// WhatsAppAddReaction adds an emoji reaction to a message. senderJID is the
// target message author's JID and is required: whatsmeow's BuildReaction
// keys the reaction by it (FromMe=false and, in groups, the participant),
// and without it the reaction would reference the bot's own message.
func (a *WhatsAppAdapter) WhatsAppAddReaction(ctx context.Context, chatJID, senderJID, messageID, emoji string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	chat, err := parseChatJID(chatJID)
	if err != nil {
		return err
	}
	raw := strings.TrimSpace(senderJID)
	if raw == "" {
		return errors.New("a reaction needs the target message author's JID")
	}
	sender, err := types.ParseJID(raw)
	if err != nil {
		return fmt.Errorf("invalid sender JID %q", raw)
	}
	message := client.BuildReaction(chat, sender.ToNonAD(), types.MessageID(strings.TrimSpace(messageID)), emoji)
	if _, err := client.SendMessage(ctx, chat, message); err != nil {
		return fmt.Errorf("react to message %s: %w", messageID, err)
	}
	return nil
}

// WhatsAppSendPoll creates a poll in the target chat and records the sent
// message so the edit/revoke defaults can name the bot's newest message.
func (a *WhatsAppAdapter) WhatsAppSendPoll(ctx context.Context, chatJID, question string, options []string, selectable int) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	chat, err := parseChatJID(chatJID)
	if err != nil {
		return err
	}
	// Record the pre-generated id before sending so a fast self-chat echo
	// arriving concurrently cannot race ahead of the echo cache.
	msgID := client.GenerateMessageID()
	a.recordSentID(string(msgID))
	resp, err := client.SendMessage(ctx, chat, client.BuildPollCreation(question, options, selectable), whatsmeow.SendRequestExtra{ID: msgID})
	if err != nil {
		return fmt.Errorf("send the poll: %w", err)
	}
	a.recordLastSent(chat, string(resp.ID))
	return nil
}

// The adapter is the production WhatsAppManager; fail the build if a method
// drifts off the interface.
var _ WhatsAppManager = (*WhatsAppAdapter)(nil)
