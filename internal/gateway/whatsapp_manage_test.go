package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/redact"
)

// fakeWhatsAppManager records the management calls the whatsapp_manage tool
// makes.
type fakeWhatsAppManager struct {
	self WhatsAppSelf

	presences []string
	abouts    []string

	groups []WhatsAppGroup

	groupDetail WhatsAppGroupDetail
	groupRef    string
	groupErr    error

	photoRef   string
	photoData  []byte
	photoCalls int
	photoErr   error

	inviteRef   string
	inviteReset bool
	inviteLink  string
	inviteErr   error

	reacts []string

	edits         []string
	revokes       []string
	pollCalls     int
	pollRef       string
	pollQuestion  string
	pollOptions   []string
	pollSelect    int
	pollErr       error
	createName    string
	createMembers []string
	createdGroup  WhatsAppGroup

	updateRef  string
	updateArgs WhatsAppGroupUpdate

	membersRef      string
	membersChange   WhatsAppMemberChange
	membersAffected []string

	leaveRef    string
	joinLink    string
	joinJID     string
	joinPending bool
	contactRef  string
	contactInfo WhatsAppContactInfo

	lastSent map[string]string
}

func (f *fakeWhatsAppManager) WhatsAppLastSentMessage(chatJID string) (string, bool) {
	id, ok := f.lastSent[chatJID]
	return id, ok && id != ""
}

func (f *fakeWhatsAppManager) WhatsAppSelf(ctx context.Context) (WhatsAppSelf, error) {
	return f.self, nil
}

func (f *fakeWhatsAppManager) WhatsAppSetPresence(ctx context.Context, presence string) error {
	f.presences = append(f.presences, presence)
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppSetAbout(ctx context.Context, text string) error {
	f.abouts = append(f.abouts, text)
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppGroups(ctx context.Context) ([]WhatsAppGroup, error) {
	return f.groups, nil
}

func (f *fakeWhatsAppManager) WhatsAppGroupInfo(ctx context.Context, group string) (WhatsAppGroupDetail, error) {
	f.groupRef = group
	return f.groupDetail, f.groupErr
}

func (f *fakeWhatsAppManager) WhatsAppSetGroupPhoto(ctx context.Context, group string, data []byte) error {
	f.photoCalls++
	f.photoRef = group
	f.photoData = data
	return f.photoErr
}

func (f *fakeWhatsAppManager) WhatsAppGroupInviteLink(ctx context.Context, group string, reset bool) (string, error) {
	f.inviteRef = group
	f.inviteReset = reset
	return f.inviteLink, f.inviteErr
}

func (f *fakeWhatsAppManager) WhatsAppAddReaction(ctx context.Context, chatJID, senderJID, messageID, emoji string) error {
	f.reacts = append(f.reacts, chatJID+"|"+senderJID+"|"+messageID+"|"+emoji)
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppEditMessage(ctx context.Context, chatJID, messageID, text string) error {
	f.edits = append(f.edits, chatJID+"|"+messageID+"|"+text)
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppRevokeMessage(ctx context.Context, chatJID, authorJID, messageID string) error {
	f.revokes = append(f.revokes, chatJID+"|"+authorJID+"|"+messageID)
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppSendPoll(ctx context.Context, chatJID, question string, options []string, selectable int) error {
	f.pollCalls++
	f.pollRef = chatJID
	f.pollQuestion = question
	f.pollOptions = append([]string(nil), options...)
	f.pollSelect = selectable
	return f.pollErr
}

func (f *fakeWhatsAppManager) WhatsAppCreateGroup(ctx context.Context, name string, participants []string) (WhatsAppGroup, error) {
	f.createName = name
	f.createMembers = participants
	return f.createdGroup, nil
}

func (f *fakeWhatsAppManager) WhatsAppUpdateGroup(ctx context.Context, group string, update WhatsAppGroupUpdate) error {
	f.updateRef = group
	f.updateArgs = update
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppUpdateGroupMembers(ctx context.Context, group string, change WhatsAppMemberChange) ([]string, error) {
	f.membersRef = group
	f.membersChange = change
	return f.membersAffected, nil
}

func (f *fakeWhatsAppManager) WhatsAppLeaveGroup(ctx context.Context, group string) error {
	f.leaveRef = group
	return nil
}

func (f *fakeWhatsAppManager) WhatsAppJoinGroup(ctx context.Context, link string) (WhatsAppGroupJoin, error) {
	f.joinLink = link
	return WhatsAppGroupJoin{JID: f.joinJID, Pending: f.joinPending}, nil
}

func (f *fakeWhatsAppManager) WhatsAppContact(ctx context.Context, userJID string) (WhatsAppContactInfo, error) {
	f.contactRef = userJID
	return f.contactInfo, nil
}

// whatsappManageFixture wires a whatsapp_manage tool over a fake manager.
type whatsappManageFixture struct {
	t    *testing.T
	dir  string
	mgr  *fakeWhatsAppManager
	tool *whatsappManageTool
}

func newWhatsAppManageFixture(t *testing.T, current *Target, allowedChats []config.SendTargetConfig, lastInbound func() (InboundRef, bool)) *whatsappManageFixture {
	t.Helper()
	f := &whatsappManageFixture{t: t, dir: t.TempDir(), mgr: &fakeWhatsAppManager{}}
	f.tool = newWhatsAppManageTool(whatsappManageConfig{
		manager:      f.mgr,
		workDir:      f.dir,
		current:      current,
		allowedChats: allowedChats,
		lastInbound:  lastInbound,
	})
	return f
}

func (f *whatsappManageFixture) write(name string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o644); err != nil {
		f.t.Fatalf("write %s: %v", name, err)
	}
}

func (f *whatsappManageFixture) exec(args string) (string, error) {
	f.t.Helper()
	return f.tool.Execute(context.Background(), json.RawMessage(args))
}

// TestWhatsAppManageDecodeIsStrict pins the argument contract.
func TestWhatsAppManageDecodeIsStrict(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}, nil, nil)
	if _, err := f.exec(`{"action":"show","jidd":"typo"}`); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("unknown field: err = %v", err)
	}
	if _, err := f.exec(`{"action":"show"} extra`); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("trailing data: err = %v", err)
	}
	if _, err := f.exec(`{"action":"nope"}`); err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Fatalf("unknown action: err = %v", err)
	}
}

// TestWhatsAppManageShow pins the identity summary.
func TestWhatsAppManageShow(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}, nil, nil)
	f.mgr.self = WhatsAppSelf{JID: "85257309830@s.whatsapp.net", LID: "242717661626575@lid", PushName: "Miku"}
	out, err := f.exec(`{"action":"show"}`)
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	for _, want := range []string{"85257309830@s.whatsapp.net", "242717661626575@lid", "Miku"} {
		if !strings.Contains(out, want) {
			t.Fatalf("show output missing %q:\n%s", want, out)
		}
	}
}

// TestWhatsAppManagePresenceAndAbout pins presence validation and the about
// length cap.
func TestWhatsAppManagePresenceAndAbout(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}, nil, nil)
	if _, err := f.exec(`{"action":"presence","presence":"busy"}`); err == nil {
		t.Fatal("unknown presence must fail")
	}
	if _, err := f.exec(`{"action":"presence","presence":"available"}`); err != nil {
		t.Fatalf("presence: %v", err)
	}
	if len(f.mgr.presences) != 1 || f.mgr.presences[0] != "available" {
		t.Fatalf("presences = %v", f.mgr.presences)
	}

	if _, err := f.exec(`{"action":"about","text":"` + strings.Repeat("字", maxWhatsAppAboutRunes+1) + `"}`); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("long about: err = %v", err)
	}
	if _, err := f.exec(`{"action":"about","text":"維修中"}`); err != nil {
		t.Fatalf("about: %v", err)
	}
	if len(f.mgr.abouts) != 1 || f.mgr.abouts[0] != "維修中" {
		t.Fatalf("abouts = %v", f.mgr.abouts)
	}
}

// TestWhatsAppManageGroups pins the group listing and the participant cap of
// group_info.
func TestWhatsAppManageGroups(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}, nil, nil)
	f.mgr.groups = []WhatsAppGroup{
		{JID: "120363000000000001@g.us", Name: "測試群", Participants: 3},
	}
	out, err := f.exec(`{"action":"groups"}`)
	if err != nil {
		t.Fatalf("groups: %v", err)
	}
	for _, want := range []string{"測試群", "120363000000000001@g.us", "3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("groups output missing %q:\n%s", want, out)
		}
	}

	detail := WhatsAppGroupDetail{
		JID: "120363000000000001@g.us", Name: "測試群", Topic: "只是個測試",
		Announce: true, Locked: false,
	}
	for i := 0; i < maxGroupParticipantsListed+5; i++ {
		detail.Participants = append(detail.Participants, WhatsAppParticipant{JID: "p" + strings.Repeat("x", 3) + "@s.whatsapp.net"})
	}
	detail.Participants[0].SuperAdmin = true
	f.mgr.groupDetail = detail
	out, err = f.exec(`{"action":"group_info","group":"測試群"}`)
	if err != nil {
		t.Fatalf("group_info: %v", err)
	}
	if f.mgr.groupRef != "測試群" {
		t.Fatalf("group ref = %q", f.mgr.groupRef)
	}
	for _, want := range []string{"測試群", "只是個測試", "Announce-only: true", "super admin", "and 5 more participant(s)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("group_info output missing %q:\n%s", want, out)
		}
	}
}

// realPNG is a decodable 1x1 PNG: group photos are re-encoded as JPEG, so
// the fake sniffing image used elsewhere is not enough here.
const realPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func realPNG(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(realPNGBase64)
	if err != nil {
		t.Fatalf("decode png fixture: %v", err)
	}
	return data
}

// TestWhatsAppManageGroupPhoto pins the picture rules: PNG is converted to
// JPEG (WhatsApp only accepts JPEG), anything else is refused, clear and
// path are exclusive, and the target group must be the bound chat or an
// allowed destination.
func TestWhatsAppManageGroupPhoto(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"},
		allowedWhatsAppChats("120363000000000001@g.us"), nil)
	f.mgr.groupDetail = WhatsAppGroupDetail{JID: "120363000000000001@g.us", Name: "測試群"}
	f.write("photo.png", realPNG(t))
	out, err := f.exec(`{"action":"group_photo","group":"測試群","path":"photo.png"}`)
	if err != nil {
		t.Fatalf("group photo: %v", err)
	}
	if f.mgr.photoCalls != 1 || f.mgr.photoRef != "測試群" || len(f.mgr.photoData) == 0 {
		t.Fatalf("photo call = %d ref %q %d bytes", f.mgr.photoCalls, f.mgr.photoRef, len(f.mgr.photoData))
	}
	if len(f.mgr.photoData) < 3 || f.mgr.photoData[0] != 0xFF || f.mgr.photoData[1] != 0xD8 || f.mgr.photoData[2] != 0xFF {
		t.Fatalf("uploaded picture is not JPEG (first bytes %x)", f.mgr.photoData[:3])
	}
	if !strings.Contains(out, "image/jpeg") {
		t.Fatalf("output = %q, want the converted format", out)
	}

	f.write("photo.webp", mediaWebP)
	if _, err := f.exec(`{"action":"group_photo","group":"測試群","path":"photo.webp"}`); err == nil || !strings.Contains(err.Error(), "image/jpeg") {
		t.Fatalf("webp group photo: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_photo","group":"測試群","path":"photo.png","clear":true}`); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("path+clear: err = %v", err)
	}
	if _, err := f.exec(`{"action":"group_photo","group":"測試群","clear":true}`); err != nil {
		t.Fatalf("clear photo: %v", err)
	}
	if f.mgr.photoData != nil {
		t.Fatal("clearing must pass nil image data")
	}
}

// TestWhatsAppManageInviteLink pins the invite link and reset flow: reading
// the link works for any joined group, while reset is a mutation and must
// target an allowed destination.
func TestWhatsAppManageInviteLink(t *testing.T) {
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"},
		allowedWhatsAppChats("120363000000000001@g.us"), nil)
	f.mgr.groupDetail = WhatsAppGroupDetail{JID: "120363000000000001@g.us", Name: "測試群"}
	f.mgr.inviteLink = "https://chat.whatsapp.com/abc"
	out, err := f.exec(`{"action":"invite_link","group":"測試群"}`)
	if err != nil || !strings.Contains(out, "https://chat.whatsapp.com/abc") {
		t.Fatalf("invite_link: out=%q err=%v", out, err)
	}
	if f.mgr.inviteReset {
		t.Fatal("plain invite_link must not reset")
	}
	out, err = f.exec(`{"action":"invite_link","group":"測試群","reset":true}`)
	if err != nil || !strings.Contains(out, "revoked") {
		t.Fatalf("reset invite_link: out=%q err=%v", out, err)
	}
	if !f.mgr.inviteReset {
		t.Fatal("reset=true must reach the manager")
	}
	// A group outside the allowlist may still be read, but not reset.
	g := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}, nil, nil)
	g.mgr.groupDetail = WhatsAppGroupDetail{JID: "120363000000000002@g.us", Name: "別的群"}
	g.mgr.inviteLink = "https://chat.whatsapp.com/def"
	if _, err := g.exec(`{"action":"invite_link","group":"別的群"}`); err != nil {
		t.Fatalf("reading an unlisted group's link: %v", err)
	}
	if _, err := g.exec(`{"action":"invite_link","group":"別的群","reset":true}`); err == nil || !strings.Contains(err.Error(), "not the current chat") || !strings.Contains(err.Error(), "whatsapp_manage:") {
		t.Fatalf("reset on an unlisted group: err = %v", err)
	}
}

// TestWhatsAppManageReact pins the reaction policy: chat defaults to the
// bound chat, message to the tracked inbound message, the author JID comes
// from that same reference, and anything else (a different message, or a
// chat without a tracked inbound message) is refused rather than mis-keyed.
func TestWhatsAppManageReact(t *testing.T) {
	const bound = "886912345678@s.whatsapp.net"
	inbound := InboundRef{Platform: "whatsapp", ChatID: bound, MessageID: "MSG1", UserID: "886912345678@s.whatsapp.net"}
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: bound}, nil,
		func() (InboundRef, bool) { return inbound, true })
	if _, err := f.exec(`{"action":"react","emoji":"👍"}`); err != nil {
		t.Fatalf("react: %v", err)
	}
	if len(f.mgr.reacts) != 1 || f.mgr.reacts[0] != bound+"|886912345678@s.whatsapp.net|MSG1|👍" {
		t.Fatalf("reacts = %v", f.mgr.reacts)
	}

	// Naming the tracked message explicitly keeps its author.
	if _, err := f.exec(`{"action":"react","emoji":"🎉","message":"MSG1"}`); err != nil {
		t.Fatalf("explicit tracked message: %v", err)
	}
	if f.mgr.reacts[1] != bound+"|886912345678@s.whatsapp.net|MSG1|🎉" {
		t.Fatalf("explicit tracked react = %v", f.mgr.reacts)
	}

	// A different message has no author JID available: refused, not mis-keyed.
	if _, err := f.exec(`{"action":"react","emoji":"👍","message":"MSG2"}`); err == nil || !strings.Contains(err.Error(), "author") {
		t.Fatalf("foreign message: err = %v", err)
	}

	// A different chat without a destination entry is refused.
	if _, err := f.exec(`{"action":"react","emoji":"👍","to":"85253191668@s.whatsapp.net","message":"M2"}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("foreign chat: err = %v", err)
	}

	// Even a configured destination has no author JID for its messages.
	g := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: bound},
		[]config.SendTargetConfig{{Platform: "whatsapp", ChatID: "85253191668@s.whatsapp.net"}}, nil)
	if _, err := g.exec(`{"action":"react","emoji":"👍","to":"85253191668@s.whatsapp.net","message":"M2"}`); err == nil || !strings.Contains(err.Error(), "author") {
		t.Fatalf("configured chat without inbound: err = %v", err)
	}

	// No tracked inbound message: message is required.
	h := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: bound}, nil, nil)
	if _, err := h.exec(`{"action":"react","emoji":"👍"}`); err == nil || !strings.Contains(err.Error(), "message is required") {
		t.Fatalf("react without message: err = %v", err)
	}
}

// TestWhatsAppManagePoll pins the poll action: the destination policy, the
// question/option/selectable validation, and the errors coming back wrapped.
func TestWhatsAppManagePoll(t *testing.T) {
	const bound = "886912345678@s.whatsapp.net"
	f := newWhatsAppManageFixture(t, &Target{Platform: "whatsapp", ChatID: bound},
		allowedWhatsAppChats("85253191668@s.whatsapp.net"), nil)

	out, err := f.exec(`{"action":"poll","text":"午餐吃什麼？","options":["麵","飯","水餃"]}`)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if f.mgr.pollRef != bound || f.mgr.pollQuestion != "午餐吃什麼？" || len(f.mgr.pollOptions) != 3 || f.mgr.pollSelect != 1 {
		t.Fatalf("poll call = %q %q %v select=%d", f.mgr.pollRef, f.mgr.pollQuestion, f.mgr.pollOptions, f.mgr.pollSelect)
	}
	if !strings.Contains(out, "午餐吃什麼？") || !strings.Contains(out, "3 options") || !strings.Contains(out, "pick 1") {
		t.Fatalf("poll output = %q", out)
	}

	// A send_targets destination is allowed and selectable rides through.
	if _, err := f.exec(`{"action":"poll","text":"週五？","options":["a","b"],"selectable":2,"to":"85253191668@s.whatsapp.net"}`); err != nil {
		t.Fatalf("poll to send target: %v", err)
	}
	if f.mgr.pollRef != "85253191668@s.whatsapp.net" || f.mgr.pollSelect != 2 {
		t.Fatalf("send-target poll = %q select=%d", f.mgr.pollRef, f.mgr.pollSelect)
	}

	// Any chat outside the bound chat + send_targets is refused.
	if _, err := f.exec(`{"action":"poll","text":"x","options":["a","b"],"to":"999000@s.whatsapp.net"}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("unlisted poll chat: err = %v", err)
	}

	// Exactly-at-the-limit values are accepted. The limits count runes: 255
	// CJK characters are 765 bytes and must pass, which a byte-based check
	// would reject.
	if _, err := f.exec(fmt.Sprintf(`{"action":"poll","text":%q,"options":[%q,"b"],"selectable":1}`,
		strings.Repeat("題", maxWhatsAppPollQuestionRunes),
		strings.Repeat("選", maxWhatsAppPollOptionRunes))); err != nil {
		t.Fatalf("at-limit poll: %v", err)
	}
	// The maximum option count is accepted too.
	if _, err := f.exec(`{"action":"poll","text":"q","options":["1","2","3","4","5","6","7","8","9","10","11","12"]}`); err != nil {
		t.Fatalf("12-option poll: %v", err)
	}

	calls := f.mgr.pollCalls
	for name, tc := range map[string]struct{ args, want string }{
		"no question":         {`{"action":"poll","options":["a","b"]}`, "requires text"},
		"one option":          {`{"action":"poll","text":"q","options":["a"]}`, "2 to 12 options"},
		"too many options":    {`{"action":"poll","text":"q","options":["1","2","3","4","5","6","7","8","9","10","11","12","13"]}`, "2 to 12 options"},
		"empty option":        {`{"action":"poll","text":"q","options":["a","  "]}`, "non-empty"},
		"duplicate option":    {`{"action":"poll","text":"q","options":["a","a"]}`, "appears twice"},
		"selectable too high": {`{"action":"poll","text":"q","options":["a","b"],"selectable":3}`, "selectable must be between 1 and the number of options (2)"},
		"selectable negative": {`{"action":"poll","text":"q","options":["a","b"],"selectable":-1}`, "selectable must be between 1"},
		"long question":       {fmt.Sprintf(`{"action":"poll","text":%q,"options":["a","b"]}`, strings.Repeat("題", maxWhatsAppPollQuestionRunes+1)), "allows at most 255"},
		"long option":         {fmt.Sprintf(`{"action":"poll","text":"q","options":["a",%q]}`, strings.Repeat("x", maxWhatsAppPollOptionRunes+1)), "allows at most 100"},
	} {
		_, err := f.exec(tc.args)
		if err == nil || !strings.Contains(err.Error(), "whatsapp_manage:") || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if f.mgr.pollCalls != calls {
		t.Fatalf("invalid polls reached the manager (%d calls, want %d)", f.mgr.pollCalls, calls)
	}

	// A manager failure surfaces with the tool's prefix.
	f.mgr.pollErr = errors.New("send the poll: transport down")
	if _, err := f.exec(`{"action":"poll","text":"q","options":["a","b"]}`); err == nil || !strings.Contains(err.Error(), "whatsapp_manage:") || !strings.Contains(err.Error(), "transport down") {
		t.Fatalf("manager error = %v", err)
	}

	// The question and option labels pass through the gateway redactor like
	// every other outbound text path.
	f.mgr.pollErr = nil
	secret := "poll-secret-9f2c1d"
	redact.RegisterSecret(secret)
	if _, err := f.exec(fmt.Sprintf(`{"action":"poll","text":"is %s live?","options":["keep %s","drop"]}`, secret, secret)); err != nil {
		t.Fatalf("poll with secret: %v", err)
	}
	if strings.Contains(f.mgr.pollQuestion, secret) || strings.Contains(strings.Join(f.mgr.pollOptions, " "), secret) {
		t.Fatalf("secret reached the manager: %q %v", f.mgr.pollQuestion, f.mgr.pollOptions)
	}
	if !strings.Contains(f.mgr.pollQuestion, "[REDACTED]") {
		t.Fatalf("redacted question = %q", f.mgr.pollQuestion)
	}
}
