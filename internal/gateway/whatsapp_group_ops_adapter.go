package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// This file implements the message and group operation half of
// WhatsAppManager on the WhatsApp adapter: editing/revoking messages and
// creating/updating/leaving/joining groups plus contact lookup.

// parseUserJID converts a manage argument into a user JID. A reference
// containing '@' must be a user JID; a bare number (with or without a leading
// plus) becomes a phone-number JID.
func parseUserJID(kind, ref string) (types.JID, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return types.JID{}, fmt.Errorf("%s is required", kind)
	}
	if strings.Contains(ref, "@") {
		jid, err := types.ParseJID(ref)
		if err != nil {
			return types.JID{}, fmt.Errorf("invalid %s %q", kind, ref)
		}
		switch jid.Server {
		case types.DefaultUserServer, types.HiddenUserServer:
			jid = jid.ToNonAD()
			// A jid-form reference can still carry a leading '+'; WhatsApp
			// user ids never do.
			jid.User = strings.TrimPrefix(jid.User, "+")
			if jid.User == "" {
				return types.JID{}, fmt.Errorf("invalid %s %q: the JID has no user part", kind, ref)
			}
			return jid, nil
		default:
			return types.JID{}, fmt.Errorf("%s %q is not a user JID (want …@s.whatsapp.net or …@lid)", kind, ref)
		}
	}
	digits := strings.TrimPrefix(ref, "+")
	if _, err := strconv.ParseUint(digits, 10, 64); err != nil {
		return types.JID{}, fmt.Errorf("%s %q is neither a phone number nor a user JID", kind, ref)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// WhatsAppEditMessage replaces the text of one of the bot's own messages.
// WhatsApp server-side enforces the edit window and self-authorship.
func (a *WhatsAppAdapter) WhatsAppEditMessage(ctx context.Context, chatJID, messageID, text string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	chat, err := parseChatJID(chatJID)
	if err != nil {
		return err
	}
	message := strings.TrimSpace(messageID)
	if message == "" {
		return errors.New("a message id is required")
	}
	edit := client.BuildEdit(chat, types.MessageID(message), &waE2E.Message{Conversation: proto.String(text)})
	if _, err := client.SendMessage(ctx, chat, edit); err != nil {
		return fmt.Errorf("edit message %s: %w", message, err)
	}
	return nil
}

// WhatsAppRevokeMessage deletes one message for everyone. authorJID keys the
// target message: the bot's own JID for its messages, the participant's JID
// when a group admin revokes someone else's.
func (a *WhatsAppAdapter) WhatsAppRevokeMessage(ctx context.Context, chatJID, authorJID, messageID string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	chat, err := parseChatJID(chatJID)
	if err != nil {
		return err
	}
	message := strings.TrimSpace(messageID)
	if message == "" {
		return errors.New("a message id is required")
	}
	var author types.JID
	if strings.TrimSpace(authorJID) == "" {
		// No author named: the bot's own message is the default target.
		a.mu.Lock()
		author = a.ownJID
		a.mu.Unlock()
		if author.IsEmpty() {
			return errors.New("no author JID given and the bot's own JID is not known yet")
		}
	} else {
		author, err = parseUserJID("author JID", authorJID)
		if err != nil {
			return err
		}
	}
	revoke := client.BuildRevoke(chat, author.ToNonAD(), types.MessageID(message))
	if _, err := client.SendMessage(ctx, chat, revoke); err != nil {
		return fmt.Errorf("revoke message %s: %w", message, err)
	}
	return nil
}

// WhatsAppCreateGroup creates a group named name with the given participants
// (phone numbers or user JIDs).
func (a *WhatsAppAdapter) WhatsAppCreateGroup(ctx context.Context, name string, participants []string) (WhatsAppGroup, error) {
	client := a.waClient()
	if client == nil {
		return WhatsAppGroup{}, errors.New("whatsapp adapter is not running")
	}
	jids := make([]types.JID, 0, len(participants))
	for _, raw := range participants {
		jid, err := parseUserJID("participant", raw)
		if err != nil {
			return WhatsAppGroup{}, err
		}
		jids = append(jids, jid)
	}
	info, err := client.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: jids})
	if err != nil {
		return WhatsAppGroup{}, fmt.Errorf("create the group: %w", err)
	}
	// Prefer the server's size attribute (it counts the bot and only actual
	// members); the participant list can include failed invites or the bot.
	members := info.ParticipantCount
	if members <= 0 {
		members = 1
		for _, participant := range info.Participants {
			if participant.Error == 0 && !participant.JID.IsEmpty() {
				members++
			}
		}
	}
	group := WhatsAppGroup{JID: info.JID.String(), Name: info.GroupName.Name, Participants: members}
	return group, nil
}

// WhatsAppUpdateGroup applies a group property change batch. The bot must be
// a group admin; WhatsApp enforces that and the errors are surfaced.
func (a *WhatsAppAdapter) WhatsAppUpdateGroup(ctx context.Context, group string, update WhatsAppGroupUpdate) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return err
	}
	var applied []string
	fail := func(action string, err error) error {
		if len(applied) > 0 {
			return fmt.Errorf("%s failed (%v); already applied: %s", action, err, strings.Join(applied, ", "))
		}
		return fmt.Errorf("%s failed: %w", action, err)
	}
	if update.Name != "" {
		if err := client.SetGroupName(ctx, info.JID, update.Name); err != nil {
			return fail("rename the group", err)
		}
		applied = append(applied, "name")
	}
	if update.Topic != nil {
		// Empty previous/new IDs let whatsmeow fetch the current topic id and
		// generate a new one; an empty topic deletes the description.
		if err := client.SetGroupTopic(ctx, info.JID, "", "", *update.Topic); err != nil {
			return fail("update the group topic", err)
		}
		applied = append(applied, "topic")
	}
	if update.Announce != nil {
		if err := client.SetGroupAnnounce(ctx, info.JID, *update.Announce); err != nil {
			return fail("update the announce setting", err)
		}
		applied = append(applied, "announce")
	}
	if update.Locked != nil {
		if err := client.SetGroupLocked(ctx, info.JID, *update.Locked); err != nil {
			return fail("update the locked setting", err)
		}
		applied = append(applied, "locked")
	}
	return nil
}

// WhatsAppUpdateGroupMembers applies one participant change batch. Lists are
// applied as separate server calls (each with its own action); the affected
// JIDs are returned.
func (a *WhatsAppAdapter) WhatsAppUpdateGroupMembers(ctx context.Context, group string, change WhatsAppMemberChange) ([]string, error) {
	client := a.waClient()
	if client == nil {
		return nil, errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return nil, err
	}
	batches := []struct {
		refs   []string
		action whatsmeow.ParticipantChange
		label  string
	}{
		{change.Add, whatsmeow.ParticipantChangeAdd, "add"},
		{change.Remove, whatsmeow.ParticipantChangeRemove, "remove"},
		{change.Promote, whatsmeow.ParticipantChangePromote, "promote"},
		{change.Demote, whatsmeow.ParticipantChangeDemote, "demote"},
	}
	var affected []string
	var failures []string
	for _, batch := range batches {
		if len(batch.refs) == 0 {
			continue
		}
		jids := make([]types.JID, 0, len(batch.refs))
		for _, raw := range batch.refs {
			jid, err := parseUserJID("participant", raw)
			if err != nil {
				return affected, err
			}
			jids = append(jids, jid)
		}
		results, err := client.UpdateGroupParticipants(ctx, info.JID, jids, batch.action)
		if err != nil {
			return affected, fmt.Errorf("%s participants: %w", batch.label, err)
		}
		for _, participant := range results {
			// The server reports per-user failures (privacy settings, not a
			// group member, …) in the participant node with a nil Go error;
			// those must not count as applied changes.
			if participant.Error != 0 {
				failures = append(failures, fmt.Sprintf("%s (%s, error %d)", participant.JID.String(), batch.label, participant.Error))
				continue
			}
			affected = append(affected, fmt.Sprintf("%s (%s)", participant.JID.String(), batch.label))
		}
	}
	if len(failures) > 0 {
		return affected, fmt.Errorf("WhatsApp rejected %d participant change(s): %s", len(failures), strings.Join(failures, ", "))
	}
	return affected, nil
}

// WhatsAppLeaveGroup leaves a group.
func (a *WhatsAppAdapter) WhatsAppLeaveGroup(ctx context.Context, group string) error {
	client := a.waClient()
	if client == nil {
		return errors.New("whatsapp adapter is not running")
	}
	info, err := a.resolveGroup(ctx, client, group)
	if err != nil {
		return err
	}
	if err := client.LeaveGroup(ctx, info.JID); err != nil {
		return fmt.Errorf("leave the group: %w", err)
	}
	return nil
}

// whatsAppInviteCode extracts the invite code from a group invite link (or
// accepts a bare code). Non-WhatsApp hosts are refused so a mistyped link
// cannot be silently treated as a code.
func whatsAppInviteCode(link string) (string, error) {
	trimmed := strings.TrimSpace(link)
	if trimmed == "" {
		return "", errors.New("an invite link is required")
	}
	// URL schemes are case-insensitive, and pasted links are often
	// auto-capitalized.
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"https://", "http://"} {
		if strings.HasPrefix(lower, prefix) {
			trimmed = trimmed[len(prefix):]
			break
		}
	}
	if host, rest, ok := strings.Cut(trimmed, "/"); ok {
		switch strings.ToLower(host) {
		case "chat.whatsapp.com":
			trimmed = rest
		case "www.whatsapp.com", "whatsapp.com":
			return "", errors.New("only group invite links (chat.whatsapp.com) are supported")
		default:
			return "", fmt.Errorf("%q is not a WhatsApp group invite link", link)
		}
	} else if strings.Contains(trimmed, ".") {
		// A host without a path ("https://chat.whatsapp.com") carries no code;
		// invite codes themselves never contain dots.
		return "", errors.New("the invite link has no code")
	}
	// Drop a query and a fragment, then anything after a trailing path
	// segment.
	for _, sep := range []string{"?", "#"} {
		if cut, _, ok := strings.Cut(trimmed, sep); ok {
			trimmed = cut
		}
	}
	if cut, _, ok := strings.Cut(trimmed, "/"); ok {
		trimmed = cut
	}
	if trimmed == "" {
		return "", errors.New("the invite link has no code")
	}
	return trimmed, nil
}

// WhatsAppJoinGroup joins a group through an invite link, returning the group
// JID. When the group gates joins on admin approval the join only becomes a
// request, which is reported as Pending (the follow-up group info lookup
// fails while the bot is not a member).
func (a *WhatsAppAdapter) WhatsAppJoinGroup(ctx context.Context, link string) (WhatsAppGroupJoin, error) {
	client := a.waClient()
	if client == nil {
		return WhatsAppGroupJoin{}, errors.New("whatsapp adapter is not running")
	}
	code, err := whatsAppInviteCode(link)
	if err != nil {
		return WhatsAppGroupJoin{}, err
	}
	jid, err := client.JoinGroupWithLink(ctx, code)
	if err != nil {
		return WhatsAppGroupJoin{}, fmt.Errorf("join the group: %w", err)
	}
	result := WhatsAppGroupJoin{JID: jid.String()}
	// A join that still needs admin approval reports ErrNotInGroup on the
	// follow-up lookup. Any other lookup failure does not turn a successful
	// join into a "pending approval" claim.
	if _, err := client.GetGroupInfo(ctx, jid); errors.Is(err, whatsmeow.ErrNotInGroup) {
		result.Pending = true
	}
	return result, nil
}

// WhatsAppContact reports one user's public profile: status text, picture URL
// and the locally cached name.
func (a *WhatsAppAdapter) WhatsAppContact(ctx context.Context, userJID string) (WhatsAppContactInfo, error) {
	client := a.waClient()
	if client == nil {
		return WhatsAppContactInfo{}, errors.New("whatsapp adapter is not running")
	}
	jid, err := parseUserJID("user JID", userJID)
	if err != nil {
		return WhatsAppContactInfo{}, err
	}
	out := WhatsAppContactInfo{JID: jid.String()}
	if infos, err := client.GetUserInfo(ctx, []types.JID{jid}); err == nil {
		if info, ok := infos[jid]; ok {
			out.Status = info.Status
		}
	} else {
		return WhatsAppContactInfo{}, fmt.Errorf("read the contact info: %w", err)
	}
	if picture, err := client.GetProfilePictureInfo(ctx, jid, nil); err == nil && picture != nil {
		out.PictureURL = picture.URL
	}
	if client.Store != nil && client.Store.Contacts != nil {
		if contact, err := client.Store.Contacts.GetContact(ctx, jid); err == nil {
			switch {
			case contact.FullName != "":
				out.PushName = contact.FullName
			case contact.PushName != "":
				out.PushName = contact.PushName
			case contact.BusinessName != "":
				out.PushName = contact.BusinessName
			}
		}
	}
	return out, nil
}
