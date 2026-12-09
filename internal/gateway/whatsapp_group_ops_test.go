package gateway

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// allowedWhatsAppChats authorizes contacts for the group/contact tests.
func allowedWhatsAppChats(ids ...string) []config.SendTargetConfig {
	out := make([]config.SendTargetConfig, 0, len(ids))
	for _, id := range ids {
		out = append(out, config.SendTargetConfig{Platform: "whatsapp", ChatID: id})
	}
	return out
}

// TestWhatsAppManageEditAndRevoke pins the edit/revoke defaults: both target
// the bot's own newest message unless an explicit message is named, the
// triggering user message is refused for edit (and keyed as its author for
// revoke), and text bounds are enforced.
func TestWhatsAppManageEditAndRevoke(t *testing.T) {
	inbound := InboundRef{Platform: "whatsapp", ChatID: "g1@g.us", MessageID: "M1",
		UserID: "85257309830@s.whatsapp.net", ParticipantJID: "999@lid"}
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil,
		func() (InboundRef, bool) { return inbound, true })

	// Without any tracked bot message there is nothing to default to — and
	// the user's triggering message must never be the fallback.
	if _, err := f.exec(`{"action":"edit","text":"fixed"}`); err == nil || !strings.Contains(err.Error(), "no recent message from the bot") {
		t.Fatalf("edit without a bot message: err = %v", err)
	}
	f.mgr.lastSent = map[string]string{"g1@g.us": "BOT1"}
	if _, err := f.exec(`{"action":"edit","text":"fixed"}`); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if len(f.mgr.edits) != 1 || f.mgr.edits[0] != "g1@g.us|BOT1|fixed" {
		t.Fatalf("edits = %v", f.mgr.edits)
	}
	// The triggering (user) message is not editable.
	if _, err := f.exec(`{"action":"edit","message":"M1","text":"fixed"}`); err == nil || !strings.Contains(err.Error(), "belongs to the user") {
		t.Fatalf("edit inbound: err = %v", err)
	}
	// An explicit message id passes through.
	if _, err := f.exec(`{"action":"edit","message":"BOT2","text":"fixed"}`); err != nil {
		t.Fatalf("edit explicit: %v", err)
	}
	if f.mgr.edits[1] != "g1@g.us|BOT2|fixed" {
		t.Fatalf("edit explicit = %q", f.mgr.edits[1])
	}
	if _, err := f.exec(`{"action":"edit","text":""}`); err == nil || !strings.Contains(err.Error(), "requires text") {
		t.Fatalf("edit without text: err = %v", err)
	}
	long := strings.Repeat("x", maxWhatsAppEditRunes+1)
	if _, err := f.exec(fmt.Sprintf(`{"action":"edit","text":%q}`, long)); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("edit cap: err = %v", err)
	}

	// A bare revoke deletes the bot's newest message, never the trigger.
	if _, err := f.exec(`{"action":"revoke"}`); err != nil {
		t.Fatalf("revoke default: %v", err)
	}
	if len(f.mgr.revokes) != 1 || f.mgr.revokes[0] != "g1@g.us||BOT1" {
		t.Fatalf("revokes = %v", f.mgr.revokes)
	}
	// Naming the tracked inbound message keys the author from the ref — the
	// participant identity (LID), not the canonicalized phone number.
	if _, err := f.exec(`{"action":"revoke","message":"M1"}`); err != nil {
		t.Fatalf("revoke inbound: %v", err)
	}
	if f.mgr.revokes[1] != "g1@g.us|999@lid|M1" {
		t.Fatalf("revoke inbound = %q", f.mgr.revokes[1])
	}
	// Another message with an explicit author passes it through.
	if _, err := f.exec(`{"action":"revoke","message":"M2","author":"222@s.whatsapp.net"}`); err != nil {
		t.Fatalf("revoke with author: %v", err)
	}
	if f.mgr.revokes[2] != "g1@g.us|222@s.whatsapp.net|M2" {
		t.Fatalf("revoke explicit = %q", f.mgr.revokes[2])
	}
	// An author key without a message would mis-key the bot's own default.
	if _, err := f.exec(`{"action":"revoke","author":"222@s.whatsapp.net"}`); err == nil || !strings.Contains(err.Error(), "requires message") {
		t.Fatalf("author without message: err = %v", err)
	}
	// Another message without an author: the adapter defaults to the bot.
	if _, err := f.exec(`{"action":"revoke","message":"M3"}`); err != nil {
		t.Fatalf("revoke own: %v", err)
	}
	if f.mgr.revokes[3] != "g1@g.us||M3" {
		t.Fatalf("revoke own = %q", f.mgr.revokes[3])
	}
	// No tracked bot message and no explicit message: an error, not a guess.
	g := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil, nil)
	if _, err := g.exec(`{"action":"revoke"}`); err == nil || !strings.Contains(err.Error(), "no recent message from the bot") {
		t.Fatalf("revoke without a bot message: err = %v", err)
	}
}

// TestWhatsAppManageReactRemove pins the take-back form and its conflict with
// an emoji.
func TestWhatsAppManageReactRemove(t *testing.T) {
	inbound := InboundRef{Platform: "whatsapp", ChatID: "g1@g.us", MessageID: "M1", UserID: "u1@s.whatsapp.net"}
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil,
		func() (InboundRef, bool) { return inbound, true })
	if _, err := f.exec(`{"action":"react","remove":true}`); err != nil {
		t.Fatalf("remove reaction: %v", err)
	}
	if len(f.mgr.reacts) != 1 || f.mgr.reacts[0] != "g1@g.us|u1@s.whatsapp.net|M1|" {
		t.Fatalf("reacts = %v", f.mgr.reacts)
	}
	if _, err := f.exec(`{"action":"react","emoji":"👍","remove":true}`); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("emoji+remove: err = %v", err)
	}
	if _, err := f.exec(`{"action":"react"}`); err == nil || !strings.Contains(err.Error(), "requires emoji") {
		t.Fatalf("react without emoji: err = %v", err)
	}
	// A LID-addressed group keys the reaction with the raw participant
	// identity, not the canonicalized phone number.
	lid := InboundRef{Platform: "whatsapp", ChatID: "g1@g.us", MessageID: "M1",
		UserID: "85257309830@s.whatsapp.net", ParticipantJID: "999@lid"}
	g := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil,
		func() (InboundRef, bool) { return lid, true })
	if _, err := g.exec(`{"action":"react","emoji":"👍"}`); err != nil {
		t.Fatalf("react in a LID group: %v", err)
	}
	if len(g.mgr.reacts) != 1 || g.mgr.reacts[0] != "g1@g.us|999@lid|M1|👍" {
		t.Fatalf("lid reacts = %v", g.mgr.reacts)
	}
}

// TestWhatsAppManageGroupCreateAndJoin pins group creation validation, the
// contact allowlist on participants, and the invite-link join.
func TestWhatsAppManageGroupCreateAndJoin(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"},
		allowedWhatsAppChats("85257309830@s.whatsapp.net", "222@s.whatsapp.net"), nil)
	if _, err := f.exec(`{"action":"group_create","name":"` + strings.Repeat("x", 26) + `"}`); err == nil || !strings.Contains(err.Error(), "1-25") {
		t.Fatalf("group name cap: err = %v", err)
	}
	// A participant outside the allowlist must not be contacted.
	if _, err := f.exec(`{"action":"group_create","name":"家人","participants":["99999999"]}`); err == nil || !strings.Contains(err.Error(), "not an allowed WhatsApp contact") {
		t.Fatalf("group_create unlisted participant: err = %v", err)
	}
	f.mgr.createdGroup = WhatsAppGroup{JID: "new@g.us", Name: "家人", Participants: 3}
	out, err := f.exec(`{"action":"group_create","name":"家人","participants":["85257309830","222@s.whatsapp.net"]}`)
	if err != nil {
		t.Fatalf("group_create: %v", err)
	}
	if f.mgr.createName != "家人" || fmt.Sprint(f.mgr.createMembers) != fmt.Sprint([]string{"85257309830", "222@s.whatsapp.net"}) {
		t.Fatalf("group_create call = %q %v", f.mgr.createName, f.mgr.createMembers)
	}
	if !strings.Contains(out, "new@g.us") || !strings.Contains(out, "3 participant") {
		t.Fatalf("group_create output = %q", out)
	}

	if _, err := f.exec(`{"action":"group_join"}`); err == nil || !strings.Contains(err.Error(), "requires link") {
		t.Fatalf("group_join without link: err = %v", err)
	}
	f.mgr.joinJID = "joined@g.us"
	out, err = f.exec(`{"action":"group_join","link":"https://chat.whatsapp.com/abc123"}`)
	if err != nil {
		t.Fatalf("group_join: %v", err)
	}
	if f.mgr.joinLink != "https://chat.whatsapp.com/abc123" || !strings.Contains(out, "joined@g.us") {
		t.Fatalf("group_join = %q / %q", f.mgr.joinLink, out)
	}
	// A group that gates joins on admin approval is only a pending request.
	f.mgr.joinPending = true
	out, err = f.exec(`{"action":"group_join","link":"https://chat.whatsapp.com/req123"}`)
	if err != nil {
		t.Fatalf("group_join pending: %v", err)
	}
	if !strings.Contains(out, "admin approval") {
		t.Fatalf("pending join output = %q", out)
	}

	if _, err := f.exec(`{"action":"group_leave","group":"g1@g.us"}`); err != nil {
		t.Fatalf("group_leave: %v", err)
	}
	if f.mgr.leaveRef != "g1@g.us" {
		t.Fatalf("leave ref = %q", f.mgr.leaveRef)
	}
}

// TestWhatsAppManageGroupUpdate pins the change-batch contract: at least one
// change, pointer topic semantics (empty clears), and the name cap.
func TestWhatsAppManageGroupUpdate(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil, nil)
	if _, err := f.exec(`{"action":"group_update","group":"g1@g.us"}`); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Fatalf("empty update: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_update","group":"g1@g.us","name":"` + strings.Repeat("x", 26) + `"}`); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("group name cap: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_update","group":"g1@g.us","name":"新群名","topic":"新說明","announce":true}`); err != nil {
		t.Fatalf("group_update: %v", err)
	}
	if f.mgr.updateRef != "g1@g.us" || f.mgr.updateArgs.Name != "新群名" {
		t.Fatalf("update call = %q %+v", f.mgr.updateRef, f.mgr.updateArgs)
	}
	if f.mgr.updateArgs.Topic == nil || *f.mgr.updateArgs.Topic != "新說明" {
		t.Fatalf("topic = %v", f.mgr.updateArgs.Topic)
	}
	if f.mgr.updateArgs.Announce == nil || !*f.mgr.updateArgs.Announce {
		t.Fatalf("announce = %v", f.mgr.updateArgs.Announce)
	}
	if f.mgr.updateArgs.Locked != nil {
		t.Fatalf("locked = %v, want nil", f.mgr.updateArgs.Locked)
	}

	if _, err := f.exec(`{"action":"group_update","group":"g1@g.us","topic":""}`); err != nil {
		t.Fatalf("clear topic: %v", err)
	}
	if f.mgr.updateArgs.Topic == nil || *f.mgr.updateArgs.Topic != "" {
		t.Fatalf("clearing topic = %v, want a pointer to \"\"", f.mgr.updateArgs.Topic)
	}
}

// TestWhatsAppManageGroupMembers pins the membership batch validation and
// dispatch: the add list is allowlist-gated, and equivalent spellings of one
// number collide across lists.
func TestWhatsAppManageGroupMembers(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"},
		allowedWhatsAppChats("222@s.whatsapp.net", "333@s.whatsapp.net", "85257309830@s.whatsapp.net"), nil)
	if _, err := f.exec(`{"action":"group_members","group":"g1@g.us"}`); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Fatalf("empty members: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_members","group":"g1@g.us","add":["222@s.whatsapp.net"],"demote":["222@s.whatsapp.net"]}`); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("duplicate member: err = %v", err)
	}
	// "+852…" and "852…@s.whatsapp.net" are the same user as "852…".
	if _, err := f.exec(`{"action":"group_members","group":"g1@g.us","add":["85257309830"],"remove_members":["+85257309830"]}`); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("equivalent spellings: err = %v", err)
	}
	// Adding an unlisted number initiates contact; it must be refused.
	if _, err := f.exec(`{"action":"group_members","group":"g1@g.us","add":["99999999"]}`); err == nil || !strings.Contains(err.Error(), "not an allowed WhatsApp contact") {
		t.Fatalf("unlisted add: err = %v", err)
	}
	// add+promote is a legitimate sequence (promote a member as they arrive),
	// and a repeat inside one list is deduped rather than refused — even the
	// promote list of an add+promote pair.
	f.mgr.membersAffected = nil
	if _, err := f.exec(`{"action":"group_members","group":"g1@g.us","add":["222@s.whatsapp.net","222@s.whatsapp.net"],"promote":["222@s.whatsapp.net","+222@s.whatsapp.net"]}`); err != nil {
		t.Fatalf("add+promote: %v", err)
	}
	if got := f.mgr.membersChange; len(got.Add) != 1 || len(got.Promote) != 1 {
		t.Fatalf("add+promote change = %+v, want one add and one promote", got)
	}
	f.mgr.membersAffected = []string{"222@s.whatsapp.net (add)", "333@s.whatsapp.net (demote)"}
	out, err := f.exec(`{"action":"group_members","group":"g1@g.us","add":["222@s.whatsapp.net"],"demote":["333@s.whatsapp.net"]}`)
	if err != nil {
		t.Fatalf("group_members: %v", err)
	}
	if f.mgr.membersRef != "g1@g.us" || len(f.mgr.membersChange.Add) != 1 || len(f.mgr.membersChange.Demote) != 1 {
		t.Fatalf("members call = %q %+v", f.mgr.membersRef, f.mgr.membersChange)
	}
	if !strings.Contains(out, "222@s.whatsapp.net") || !strings.Contains(out, "333@s.whatsapp.net") {
		t.Fatalf("members output = %q", out)
	}
}

// TestWhatsAppManageContact pins the contact profile formatting and its
// allowlist.
func TestWhatsAppManageContact(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"},
		allowedWhatsAppChats("85253191668@s.whatsapp.net"), nil)
	if _, err := f.exec(`{"action":"contact"}`); err == nil || !strings.Contains(err.Error(), "requires user") {
		t.Fatalf("contact without user: err = %v", err)
	}
	if _, err := f.exec(`{"action":"contact","user":"99999999"}`); err == nil || !strings.Contains(err.Error(), "not an allowed WhatsApp contact") {
		t.Fatalf("contact unlisted user: err = %v", err)
	}
	f.mgr.contactInfo = WhatsAppContactInfo{
		JID: "222@s.whatsapp.net", PushName: "SandyHo", Status: "工作中", PictureURL: "https://pps.example/x.jpg",
	}
	out, err := f.exec(`{"action":"contact","user":"85253191668"}`)
	if err != nil {
		t.Fatalf("contact: %v", err)
	}
	if f.mgr.contactRef != "85253191668" {
		t.Fatalf("contact ref = %q", f.mgr.contactRef)
	}
	for _, want := range []string{"SandyHo", "工作中", "https://pps.example/x.jpg"} {
		if !strings.Contains(out, want) {
			t.Fatalf("contact output missing %q:\n%s", want, out)
		}
	}
}

// TestWhatsAppManageGroupMutationPolicy pins that group mutations reach only
// the bound chat or an allowed destination: injected chat content must not
// be able to join an attacker's group and then publish workspace content
// into it.
func TestWhatsAppManageGroupMutationPolicy(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, nil, nil)
	f.mgr.groupDetail = WhatsAppGroupDetail{JID: "other@g.us", Name: "別的群"}
	if _, err := f.exec(`{"action":"group_update","group":"別的群","name":"x"}`); err == nil || !strings.Contains(err.Error(), "not the current chat") {
		t.Fatalf("group_update other group: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_members","group":"other@g.us","remove_members":["222@s.whatsapp.net"]}`); err == nil || !strings.Contains(err.Error(), "not the current chat") {
		t.Fatalf("group_members other group: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_leave","group":"other@g.us"}`); err == nil || !strings.Contains(err.Error(), "not the current chat") {
		t.Fatalf("group_leave other group: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_photo","group":"別的群","clear":true}`); err == nil || !strings.Contains(err.Error(), "not the current chat") {
		t.Fatalf("group_photo other group: err = %v", err)
	}
	// A configured destination is permitted.
	g := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "g1@g.us"}, allowedWhatsAppChats("other@g.us"), nil)
	g.mgr.groupDetail = WhatsAppGroupDetail{JID: "other@g.us", Name: "別的群"}
	if _, err := g.exec(`{"action":"group_leave","group":"other@g.us"}`); err != nil {
		t.Fatalf("group_leave allowed: %v", err)
	}
}
