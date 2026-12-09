package gateway

import (
	"fmt"
	"strings"
	"testing"
)

// TestDiscordManageDeleteEditPurge pins message deletion/editing/purging:
// defaults target the triggering message, purge has its own request cap, and
// edit text is required and bounded.
func TestDiscordManageDeleteEditPurge(t *testing.T) {
	inbound := InboundRef{Platform: "discord", ChatID: "c1", MessageID: "555", UserID: "u1"}
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil,
		func() (InboundRef, bool) { return inbound, true })

	if _, err := f.exec(`{"action":"delete"}`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(f.mgr.deleted) != 1 || f.mgr.deleted[0] != "c1|555" {
		t.Fatalf("deleted = %v", f.mgr.deleted)
	}

	f.mgr.purgeDeleted = 7
	out, err := f.exec(`{"action":"purge"}`)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if f.mgr.purgeChannel != "c1" || f.mgr.purgeLimit != 50 {
		t.Fatalf("purge call = %q limit %d", f.mgr.purgeChannel, f.mgr.purgeLimit)
	}
	if !strings.Contains(out, "7 message(s)") {
		t.Fatalf("purge output = %q", out)
	}
	if _, err := f.exec(`{"action":"purge","limit":101}`); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("purge cap: err = %v", err)
	}

	if _, err := f.exec(`{"action":"edit"}`); err == nil || !strings.Contains(err.Error(), "requires text") {
		t.Fatalf("edit without text: err = %v", err)
	}
	// edit never takes the turn trigger as a default: only the bot's own
	// messages are editable, so the id must be explicit.
	if _, err := f.exec(`{"action":"edit","text":"corrected"}`); err == nil || !strings.Contains(err.Error(), "requires message") {
		t.Fatalf("edit without message: err = %v", err)
	}
	if _, err := f.exec(`{"action":"edit","message":"555","text":"corrected"}`); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if len(f.mgr.edited) != 1 || f.mgr.edited[0] != "c1|555|corrected" {
		t.Fatalf("edited = %v", f.mgr.edited)
	}
	long := strings.Repeat("x", maxDiscordEditRunes+1)
	if _, err := f.exec(fmt.Sprintf(`{"action":"edit","text":%q}`, long)); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("edit cap: err = %v", err)
	}
}

// TestDiscordManageRecentCursorsAndMessage pins the history cursors and the
// single-message fetch.
func TestDiscordManageRecentCursorsAndMessage(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"recent","before":"900"}`); err != nil {
		t.Fatalf("recent before: %v", err)
	}
	if f.mgr.recentBefore != "900" || f.mgr.recentAfter != "" {
		t.Fatalf("cursors = before %q after %q", f.mgr.recentBefore, f.mgr.recentAfter)
	}
	if _, err := f.exec(`{"action":"recent","before":"1","after":"2"}`); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("both cursors: err = %v", err)
	}

	f.mgr.got = DiscordRecentMessage{ID: "5", Author: "miku0139__", Content: "hello"}
	out, err := f.exec(`{"action":"message","message":"5"}`)
	if err != nil {
		t.Fatalf("message: %v", err)
	}
	if !strings.Contains(out, "hello") || !strings.Contains(out, "5") {
		t.Fatalf("message output = %q", out)
	}

	f.mgr.pinnedList = []DiscordRecentMessage{{ID: "7", Author: "a", Content: "rules"}}
	out, err = f.exec(`{"action":"pins"}`)
	if err != nil {
		t.Fatalf("pins: %v", err)
	}
	if !strings.Contains(out, "rules") || !strings.Contains(out, "7") {
		t.Fatalf("pins output = %q", out)
	}
}

// TestDiscordManageThreadOps pins thread listing and updates.
func TestDiscordManageThreadOps(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	f.mgr.threadList = []DiscordThreadInfo{{ID: "t1", Name: "每日報告", ParentID: "c1", MessageCount: 3, Locked: true}}
	out, err := f.exec(`{"action":"threads","guild":"7"}`)
	if err != nil {
		t.Fatalf("threads: %v", err)
	}
	for _, want := range []string{"每日報告", "t1", "3 messages", "locked"} {
		if !strings.Contains(out, want) {
			t.Fatalf("threads output missing %q:\n%s", want, out)
		}
	}
	if f.mgr.threadRef != "7" {
		t.Fatalf("threads guild = %q", f.mgr.threadRef)
	}

	if _, err := f.exec(`{"action":"thread_update","channel":"t1"}`); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Fatalf("empty thread_update: err = %v", err)
	}
	if _, err := f.exec(`{"action":"thread_update","channel":"t1","archived":true,"name":"新名字"}`); err != nil {
		t.Fatalf("thread_update: %v", err)
	}
	if len(f.mgr.threadUpdates) != 1 || f.mgr.threadUpdates[0] != "t1|新名字|true|nil" {
		t.Fatalf("thread updates = %v", f.mgr.threadUpdates)
	}
	if _, err := f.exec(`{"action":"thread_update","channel":"t1","name":"` + strings.Repeat("長", 101) + `"}`); err == nil || !strings.Contains(err.Error(), "1-100") {
		t.Fatalf("thread name cap: err = %v", err)
	}
}

// TestDiscordManageModeration pins timeout/kick/ban bounds and dispatch.
func TestDiscordManageModeration(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"timeout","minutes":10}`); err == nil || !strings.Contains(err.Error(), "requires user") {
		t.Fatalf("timeout without user: err = %v", err)
	}
	// Omitting minutes must not silently clear an active timeout: only an
	// explicit 0 does.
	if _, err := f.exec(`{"action":"timeout","user":"42"}`); err == nil || !strings.Contains(err.Error(), "requires minutes") {
		t.Fatalf("timeout without minutes: err = %v", err)
	}
	if _, err := f.exec(`{"action":"timeout","user":"42","minutes":40321}`); err == nil || !strings.Contains(err.Error(), "0-40320") {
		t.Fatalf("timeout cap: err = %v", err)
	}
	if _, err := f.exec(`{"action":"timeout","user":"42","minutes":10,"guild":"7"}`); err != nil {
		t.Fatalf("timeout: %v", err)
	}
	if _, err := f.exec(`{"action":"timeout","user":"42","minutes":0,"guild":"7"}`); err != nil {
		t.Fatalf("clear timeout: %v", err)
	}
	if len(f.mgr.timeouts) != 2 || f.mgr.timeouts[0] != "7|42|10" || f.mgr.timeouts[1] != "7|42|0" {
		t.Fatalf("timeouts = %v", f.mgr.timeouts)
	}

	if _, err := f.exec(`{"action":"kick","user":"42","reason":"spam","guild":"7"}`); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(f.mgr.kicks) != 1 || f.mgr.kicks[0] != "7|42|spam" {
		t.Fatalf("kicks = %v", f.mgr.kicks)
	}
	long := strings.Repeat("r", maxDiscordReasonRunes+1)
	if _, err := f.exec(fmt.Sprintf(`{"action":"kick","user":"42","reason":%q}`, long)); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("reason cap: err = %v", err)
	}

	if _, err := f.exec(`{"action":"ban","user":"42","delete_messages":604801}`); err == nil || !strings.Contains(err.Error(), "0-604800") {
		t.Fatalf("ban window cap: err = %v", err)
	}
	if _, err := f.exec(`{"action":"ban","user":"42","delete_messages":3600,"reason":"raided","guild":"7"}`); err != nil {
		t.Fatalf("ban: %v", err)
	}
	if len(f.mgr.banOps) != 1 || f.mgr.banOps[0] != "7|42|3600|raided" {
		t.Fatalf("bans = %v", f.mgr.banOps)
	}
	if _, err := f.exec(`{"action":"unban","user":"42"}`); err != nil {
		t.Fatalf("unban: %v", err)
	}
	if len(f.mgr.unbans) != 1 || f.mgr.unbans[0] != "|42" {
		t.Fatalf("unbans = %v", f.mgr.unbans)
	}

	f.mgr.banList = []DiscordBan{{UserID: "42", Username: "spammer", Reason: "raided"}}
	out, err := f.exec(`{"action":"bans","guild":"7"}`)
	if err != nil {
		t.Fatalf("bans list: %v", err)
	}
	if !strings.Contains(out, "spammer") || !strings.Contains(out, "raided") {
		t.Fatalf("bans output = %q", out)
	}
}

// TestDiscordManageMemberAndRoles pins member info, nickname setting and role
// management.
func TestDiscordManageMemberAndRoles(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"member"}`); err == nil || !strings.Contains(err.Error(), "requires user") {
		t.Fatalf("member without user: err = %v", err)
	}
	f.mgr.member = DiscordMember{ID: "42", Username: "miku0139__", Nick: "老大", Roles: []string{"admin", "member"}}
	out, err := f.exec(`{"action":"member","user":"42","guild":"7"}`)
	if err != nil {
		t.Fatalf("member: %v", err)
	}
	if f.mgr.memberKey != "7|42" {
		t.Fatalf("member key = %q", f.mgr.memberKey)
	}
	for _, want := range []string{"miku0139__", "老大", "admin", "member"} {
		if !strings.Contains(out, want) {
			t.Fatalf("member output missing %q:\n%s", want, out)
		}
	}

	if _, err := f.exec(`{"action":"member_nick","user":"42","name":"` + strings.Repeat("x", 33) + `"}`); err == nil || !strings.Contains(err.Error(), "1-32") {
		t.Fatalf("member_nick cap: err = %v", err)
	}
	if _, err := f.exec(`{"action":"member_nick","user":"42","name":"新名","guild":"7"}`); err != nil {
		t.Fatalf("member_nick: %v", err)
	}
	if len(f.mgr.memberNicks) != 1 || f.mgr.memberNicks[0] != "7|42|新名" {
		t.Fatalf("member nicks = %v", f.mgr.memberNicks)
	}
	if _, err := f.exec(`{"action":"member_nick","user":"42","clear":true}`); err != nil {
		t.Fatalf("clear member nick: %v", err)
	}
	if f.mgr.memberNicks[1] != "|42|" {
		t.Fatalf("cleared nick = %q", f.mgr.memberNicks[1])
	}

	f.mgr.roleList = []DiscordRole{{ID: "9", Name: "admin", Position: 5, Color: 0xff0000}}
	out, err = f.exec(`{"action":"roles","guild":"7"}`)
	if err != nil {
		t.Fatalf("roles: %v", err)
	}
	if !strings.Contains(out, "admin") || !strings.Contains(out, "#ff0000") {
		t.Fatalf("roles output = %q", out)
	}

	if _, err := f.exec(`{"action":"role_add","user":"42"}`); err == nil || !strings.Contains(err.Error(), "require role") {
		t.Fatalf("role_add without role: err = %v", err)
	}
	if _, err := f.exec(`{"action":"role_add","user":"42","role":"9","guild":"7"}`); err != nil {
		t.Fatalf("role_add: %v", err)
	}
	if _, err := f.exec(`{"action":"role_remove","user":"42","role":"9","guild":"7"}`); err != nil {
		t.Fatalf("role_remove: %v", err)
	}
	if len(f.mgr.roleOps) != 2 || f.mgr.roleOps[0] != "add|7|42|9" || f.mgr.roleOps[1] != "remove|7|42|9" {
		t.Fatalf("role ops = %v", f.mgr.roleOps)
	}
}

// TestDiscordManageSearchAndAudit pins search validation/policy and the audit
// listing.
func TestDiscordManageSearchAndAudit(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"search"}`); err == nil || !strings.Contains(err.Error(), "requires query") {
		t.Fatalf("search without query: err = %v", err)
	}
	if _, err := f.exec(`{"action":"search","query":"x","limit":26}`); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("search limit cap: err = %v", err)
	}
	f.mgr.searchRes = []DiscordRecentMessage{{ID: "5", ChannelID: "c2", Author: "a", Content: "found it"}}
	out, err := f.exec(`{"action":"search","query":"found","guild":"7","channel":"c2","author":"42"}`)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	wantArgs := []string{"7", "found", "c2", "42", "10"}
	if fmt.Sprint(f.mgr.searchArgs) != fmt.Sprint(wantArgs) {
		t.Fatalf("search args = %v, want %v", f.mgr.searchArgs, wantArgs)
	}
	if len(f.mgr.requireCalls) != 1 || f.mgr.requireCalls[0] != "c2" {
		t.Fatalf("search channel policy calls = %v", f.mgr.requireCalls)
	}
	if !strings.Contains(out, "found it") || !strings.Contains(out, "[c2]") {
		t.Fatalf("search output = %q", out)
	}

	f.mgr.auditList = []DiscordAuditEntry{{ID: "1", Action: "member_kick", User: "mod", Target: "badguy", Reason: "spam"}}
	out, err = f.exec(`{"action":"audit","guild":"7"}`)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	for _, want := range []string{"member_kick", "mod", "badguy", "spam"} {
		if !strings.Contains(out, want) {
			t.Fatalf("audit output missing %q:\n%s", want, out)
		}
	}
	if len(f.mgr.auditArgs) != 2 || f.mgr.auditArgs[0] != "7" || f.mgr.auditArgs[1] != "20" {
		t.Fatalf("audit args = %v", f.mgr.auditArgs)
	}
}

// TestDiscordManageBannerAndGuildAvatar pins the new picture surfaces.
func TestDiscordManageBannerAndGuildAvatar(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	f.write("banner.png", mediaPNG)
	if _, err := f.exec(`{"action":"banner","path":"banner.png"}`); err != nil {
		t.Fatalf("banner: %v", err)
	}
	if f.mgr.bannerCalls != 1 || len(f.mgr.bannerData) == 0 {
		t.Fatalf("banner call = %d, %d bytes", f.mgr.bannerCalls, len(f.mgr.bannerData))
	}
	if _, err := f.exec(`{"action":"banner","clear":true}`); err != nil {
		t.Fatalf("clear banner: %v", err)
	}
	if f.mgr.bannerCalls != 2 || f.mgr.bannerData != nil {
		t.Fatalf("clear banner data = %v", f.mgr.bannerData)
	}

	if _, err := f.exec(`{"action":"avatar","path":"banner.png","guild":"7"}`); err != nil {
		t.Fatalf("guild avatar: %v", err)
	}
	if f.mgr.guildAvatarGuild != "7" || len(f.mgr.guildAvatarData) == 0 {
		t.Fatalf("guild avatar = %q, %d bytes", f.mgr.guildAvatarGuild, len(f.mgr.guildAvatarData))
	}
	if _, err := f.exec(`{"action":"avatar","clear":true,"guild":"7"}`); err != nil {
		t.Fatalf("clear guild avatar: %v", err)
	}
	if f.mgr.guildAvatarData != nil {
		t.Fatal("clearing the guild avatar must pass nil data")
	}
}
