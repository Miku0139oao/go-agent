package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// fakeDiscordManager records the management calls the discord_manage tool
// makes, so tests assert the tool's policy and dispatch, not disgo.
type fakeDiscordManager struct {
	self    DiscordSelf
	selfErr error

	requireErr   error
	requireCalls []string

	avatarCalls int
	avatarData  []byte
	avatarMIME  string

	username     string
	usernameCall bool

	nicknameGuild string
	nickname      string
	nicknameCall  bool

	presence []DiscordPresence

	channels      []DiscordGuildChannels
	channelsErr   error
	channelsGuild string

	recent        []DiscordRecentMessage
	recentErr     error
	recentChannel string
	recentLimit   int

	reactions []string
	pins      []string

	threads    []string
	threadID   string
	threadErr  error
	threadCall bool

	dmUser    string
	dmText    string
	dmChannel string
	dmErr     error

	// calls logs the guild-operation actions ("action|arg|arg").
	calls []string

	bannerCalls int
	bannerData  []byte

	guildAvatarGuild string
	guildAvatarData  []byte

	recentBefore string
	recentAfter  string

	got    DiscordRecentMessage
	gotErr error

	pinnedList []DiscordRecentMessage

	deleted      []string
	edited       []string
	purgeChannel string
	purgeLimit   int
	purgeDeleted int
	purgeErr     error

	threadList    []DiscordThreadInfo
	threadRef     string
	threadUpdates []string

	timeouts    []string
	kicks       []string
	banOps      []string
	unbans      []string
	banList     []DiscordBan
	bansGuild   string
	member      DiscordMember
	memberKey   string
	memberNicks []string
	roleList    []DiscordRole
	roleOps     []string
	searchArgs  []string
	searchRes   []DiscordRecentMessage
	auditList   []DiscordAuditEntry
	auditArgs   []string
}

func (f *fakeDiscordManager) rec(parts ...string) {
	f.calls = append(f.calls, strings.Join(parts, "|"))
}

func (f *fakeDiscordManager) DiscordSelf(ctx context.Context) (DiscordSelf, error) {
	return f.self, f.selfErr
}

func (f *fakeDiscordManager) DiscordSetAvatar(ctx context.Context, data []byte, mime string) error {
	f.avatarCalls++
	f.avatarData = data
	f.avatarMIME = mime
	return nil
}

func (f *fakeDiscordManager) DiscordSetUsername(ctx context.Context, username string) error {
	f.username = username
	f.usernameCall = true
	return nil
}

func (f *fakeDiscordManager) DiscordSetNickname(ctx context.Context, guild, nickname string) error {
	f.nicknameGuild = guild
	f.nickname = nickname
	f.nicknameCall = true
	return nil
}

func (f *fakeDiscordManager) DiscordSetPresence(ctx context.Context, presence DiscordPresence) error {
	f.presence = append(f.presence, presence)
	return nil
}

func (f *fakeDiscordManager) DiscordGuildChannels(ctx context.Context, guild string) ([]DiscordGuildChannels, error) {
	f.channelsGuild = guild
	return f.channels, f.channelsErr
}

func (f *fakeDiscordManager) DiscordRecentMessages(ctx context.Context, channelID, beforeID, afterID string, limit int) ([]DiscordRecentMessage, error) {
	f.recentChannel = channelID
	f.recentBefore = beforeID
	f.recentAfter = afterID
	f.recentLimit = limit
	return f.recent, f.recentErr
}

func (f *fakeDiscordManager) DiscordSetGuildAvatar(ctx context.Context, guild string, data []byte, mime string) error {
	f.guildAvatarGuild = guild
	f.guildAvatarData = data
	f.rec("guild_avatar", guild)
	return nil
}

func (f *fakeDiscordManager) DiscordSetBanner(ctx context.Context, data []byte, mime string) error {
	f.bannerCalls++
	f.bannerData = data
	f.rec("banner")
	return nil
}

func (f *fakeDiscordManager) DiscordGetMessage(ctx context.Context, channelID, messageID string) (DiscordRecentMessage, error) {
	f.rec("message", channelID, messageID)
	return f.got, f.gotErr
}

func (f *fakeDiscordManager) DiscordPinnedMessages(ctx context.Context, channelID string) ([]DiscordRecentMessage, error) {
	f.rec("pins", channelID)
	return f.pinnedList, nil
}

func (f *fakeDiscordManager) DiscordRemoveReaction(ctx context.Context, channelID, messageID, emoji string) error {
	f.rec("unreact", channelID, messageID, emoji)
	return nil
}

func (f *fakeDiscordManager) DiscordDeleteMessage(ctx context.Context, channelID, messageID string) error {
	f.deleted = append(f.deleted, channelID+"|"+messageID)
	return nil
}

func (f *fakeDiscordManager) DiscordPurgeMessages(ctx context.Context, channelID string, limit int) (int, error) {
	f.purgeChannel = channelID
	f.purgeLimit = limit
	return f.purgeDeleted, f.purgeErr
}

func (f *fakeDiscordManager) DiscordEditMessage(ctx context.Context, channelID, messageID, text string) error {
	f.edited = append(f.edited, channelID+"|"+messageID+"|"+text)
	return nil
}

func (f *fakeDiscordManager) DiscordThreads(ctx context.Context, guild string) ([]DiscordThreadInfo, error) {
	f.threadRef = guild
	return f.threadList, nil
}

func (f *fakeDiscordManager) DiscordUpdateThread(ctx context.Context, threadID, name string, archived, locked *bool) error {
	f.threadUpdates = append(f.threadUpdates, fmt.Sprintf("%s|%s|%v|%v", threadID, name, boolPtrText(archived), boolPtrText(locked)))
	return nil
}

func (f *fakeDiscordManager) DiscordTimeoutMember(ctx context.Context, guild, user string, minutes int) error {
	f.timeouts = append(f.timeouts, fmt.Sprintf("%s|%s|%d", guild, user, minutes))
	return nil
}

func (f *fakeDiscordManager) DiscordKickMember(ctx context.Context, guild, user, reason string) error {
	f.kicks = append(f.kicks, guild+"|"+user+"|"+reason)
	return nil
}

func (f *fakeDiscordManager) DiscordBanMember(ctx context.Context, guild, user string, deleteMessageSeconds int, reason string) error {
	f.banOps = append(f.banOps, fmt.Sprintf("%s|%s|%d|%s", guild, user, deleteMessageSeconds, reason))
	return nil
}

func (f *fakeDiscordManager) DiscordUnbanMember(ctx context.Context, guild, user string) error {
	f.unbans = append(f.unbans, guild+"|"+user)
	return nil
}

func (f *fakeDiscordManager) DiscordBans(ctx context.Context, guild string, limit int) ([]DiscordBan, error) {
	f.bansGuild = guild
	return f.banList, nil
}

func (f *fakeDiscordManager) DiscordMemberInfo(ctx context.Context, guild, user string) (DiscordMember, error) {
	f.memberKey = guild + "|" + user
	return f.member, nil
}

func (f *fakeDiscordManager) DiscordSetMemberNickname(ctx context.Context, guild, user, nickname string) error {
	f.memberNicks = append(f.memberNicks, guild+"|"+user+"|"+nickname)
	return nil
}

func (f *fakeDiscordManager) DiscordRoles(ctx context.Context, guild string) ([]DiscordRole, error) {
	f.rec("roles", guild)
	return f.roleList, nil
}

func (f *fakeDiscordManager) DiscordAddMemberRole(ctx context.Context, guild, user, role string) error {
	f.roleOps = append(f.roleOps, "add|"+guild+"|"+user+"|"+role)
	return nil
}

func (f *fakeDiscordManager) DiscordRemoveMemberRole(ctx context.Context, guild, user, role string) error {
	f.roleOps = append(f.roleOps, "remove|"+guild+"|"+user+"|"+role)
	return nil
}

func (f *fakeDiscordManager) DiscordSearchMessages(ctx context.Context, guild, query, channelID, authorID string, limit int) ([]DiscordRecentMessage, error) {
	f.searchArgs = []string{guild, query, channelID, authorID, strconv.Itoa(limit)}
	return f.searchRes, nil
}

func (f *fakeDiscordManager) DiscordAuditLog(ctx context.Context, guild string, limit int) ([]DiscordAuditEntry, error) {
	f.auditArgs = []string{guild, strconv.Itoa(limit)}
	return f.auditList, nil
}

// boolPtrText renders an optional bool for the recorded-call log.
func boolPtrText(b *bool) string {
	if b == nil {
		return "nil"
	}
	return strconv.FormatBool(*b)
}

func (f *fakeDiscordManager) DiscordAddReaction(ctx context.Context, channelID, messageID, emoji string) error {
	f.reactions = append(f.reactions, channelID+"|"+messageID+"|"+emoji)
	return nil
}

func (f *fakeDiscordManager) DiscordSetPinned(ctx context.Context, channelID, messageID string, pinned bool) error {
	state := "pin"
	if !pinned {
		state = "unpin"
	}
	f.pins = append(f.pins, state+"|"+channelID+"|"+messageID)
	return nil
}

func (f *fakeDiscordManager) DiscordCreateThread(ctx context.Context, channelID, messageID, name string) (string, error) {
	f.threadCall = true
	f.threads = append(f.threads, channelID+"|"+messageID+"|"+name)
	if f.threadErr != nil {
		return "", f.threadErr
	}
	if f.threadID == "" {
		return "9001", nil
	}
	return f.threadID, nil
}

func (f *fakeDiscordManager) DiscordSendDM(ctx context.Context, userID, text string) (string, error) {
	f.dmUser = userID
	f.dmText = text
	if f.dmErr != nil {
		return "", f.dmErr
	}
	if f.dmChannel == "" {
		return "7007", nil
	}
	return f.dmChannel, nil
}

func (f *fakeDiscordManager) DiscordRequireGuildChannel(ctx context.Context, channelID string) error {
	f.requireCalls = append(f.requireCalls, channelID)
	return f.requireErr
}

// discordManageFixture wires a discord_manage tool over a fake manager in a
// temp workspace.
type discordManageFixture struct {
	t    *testing.T
	dir  string
	mgr  *fakeDiscordManager
	tool *discordManageTool
}

func newDiscordManageFixture(t *testing.T, current *Target, allowedChats []config.SendTargetConfig, allowedUsers []string, lastInbound func() (InboundRef, bool)) *discordManageFixture {
	t.Helper()
	f := &discordManageFixture{t: t, dir: t.TempDir(), mgr: &fakeDiscordManager{}}
	f.tool = newDiscordManageTool(discordManageConfig{
		manager:      f.mgr,
		workDir:      f.dir,
		current:      current,
		allowedChats: allowedChats,
		allowedUsers: allowedUsers,
		lastInbound:  lastInbound,
	})
	return f
}

func (f *discordManageFixture) write(name string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o644); err != nil {
		f.t.Fatalf("write %s: %v", name, err)
	}
}

func (f *discordManageFixture) exec(args string) (string, error) {
	f.t.Helper()
	return f.tool.Execute(context.Background(), json.RawMessage(args))
}

// TestDiscordManageDecodeIsStrict pins the argument contract: unknown fields
// and trailing data fail the call instead of being silently ignored.
func TestDiscordManageDecodeIsStrict(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"show","nickname":"typo"}`); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("unknown field: err = %v, want a decode error", err)
	}
	if _, err := f.exec(`{"action":"show"}{"action":"show"}`); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("trailing data: err = %v, want a trailing-data error", err)
	}
	if _, err := f.exec(`{}`); err == nil || !strings.Contains(err.Error(), "action is required") {
		t.Fatalf("missing action: err = %v", err)
	}
	if _, err := f.exec(`{"action":"explode"}`); err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Fatalf("unknown action: err = %v", err)
	}
}

// TestDiscordManageShow pins the identity summary.
func TestDiscordManageShow(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	f.mgr.self = DiscordSelf{
		ID: "42", Username: "Mikubot03", AvatarURL: "https://cdn.example/avatar.png",
		Guilds: []DiscordGuild{{ID: "7", Name: "牢大的水杯", Nick: "小幫手"}},
	}
	out, err := f.exec(`{"action":"show"}`)
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	for _, want := range []string{"Mikubot03", "42", "https://cdn.example/avatar.png", "牢大的水杯", "小幫手"} {
		if !strings.Contains(out, want) {
			t.Fatalf("show output missing %q:\n%s", want, out)
		}
	}
}

// TestDiscordManageAvatar pins the picture rules: a PNG inside the workspace
// is accepted, a WebP is refused (Discord avatars take PNG/JPEG/GIF only), and
// path plus clear together is a usage error.
func TestDiscordManageAvatar(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	f.write("icon.png", mediaPNG)
	if _, err := f.exec(`{"action":"avatar","path":"icon.png"}`); err != nil {
		t.Fatalf("avatar png: %v", err)
	}
	if f.mgr.avatarCalls != 1 || f.mgr.avatarMIME != "image/png" || len(f.mgr.avatarData) == 0 {
		t.Fatalf("avatar call = %d, mime %q, %d bytes", f.mgr.avatarCalls, f.mgr.avatarMIME, len(f.mgr.avatarData))
	}

	f.write("icon.webp", mediaWebP)
	if _, err := f.exec(`{"action":"avatar","path":"icon.webp"}`); err == nil || !strings.Contains(err.Error(), "image/png") {
		t.Fatalf("webp avatar: err = %v, want an accepted-formats error", err)
	}

	if _, err := f.exec(`{"action":"avatar","path":"icon.png","clear":true}`); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("path+clear: err = %v", err)
	}
	if _, err := f.exec(`{"action":"avatar","clear":true}`); err != nil {
		t.Fatalf("clear avatar: %v", err)
	}
	if f.mgr.avatarData != nil {
		t.Fatal("clearing must pass nil image data")
	}
	if _, err := f.exec(`{"action":"avatar","path":"../escape.png"}`); err == nil {
		t.Fatal("a path outside the workspace must be refused")
	}
}

// TestDiscordManageUsername pins the length validation.
func TestDiscordManageUsername(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"username","name":"x"}`); err == nil || !strings.Contains(err.Error(), "2-32") {
		t.Fatalf("short username: err = %v", err)
	}
	if _, err := f.exec(`{"action":"username","name":"Mikubot04"}`); err != nil {
		t.Fatalf("username: %v", err)
	}
	if !f.mgr.usernameCall || f.mgr.username != "Mikubot04" {
		t.Fatalf("username call = %v %q", f.mgr.usernameCall, f.mgr.username)
	}
}

// TestDiscordManageNickname pins nickname set and clear.
func TestDiscordManageNickname(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"nickname","guild":"7","name":"小幫手"}`); err != nil {
		t.Fatalf("nickname: %v", err)
	}
	if f.mgr.nicknameGuild != "7" || f.mgr.nickname != "小幫手" {
		t.Fatalf("nickname call = %q in %q", f.mgr.nickname, f.mgr.nicknameGuild)
	}
	if _, err := f.exec(`{"action":"nickname","guild":"7","clear":true}`); err != nil {
		t.Fatalf("clear nickname: %v", err)
	}
	if f.mgr.nickname != "" {
		t.Fatalf("clear nickname sent %q, want empty", f.mgr.nickname)
	}
	if _, err := f.exec(`{"action":"nickname","name":"x","clear":true}`); err == nil {
		t.Fatal("name plus clear must be refused")
	}
}

// TestDiscordManageStatus pins presence validation: streaming needs a URL,
// none clears the activity, and unknown enums fail before any call.
func TestDiscordManageStatus(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"status","activity_type":"streaming","activity":"live"}`); err == nil || !strings.Contains(err.Error(), "activity_url") {
		t.Fatalf("streaming without url: err = %v", err)
	}
	if _, err := f.exec(`{"action":"status","status":"busy"}`); err == nil {
		t.Fatal("unknown status must fail")
	}
	if _, err := f.exec(`{"action":"status","activity_type":"watching"}`); err == nil {
		t.Fatal("activity type without text must fail")
	}
	if _, err := f.exec(`{"action":"status","activity":"with logs"}`); err == nil || !strings.Contains(err.Error(), "requires activity_type") {
		t.Fatalf("activity without type must fail: err = %v", err)
	}
	if _, err := f.exec(`{"action":"status","status":"idle","activity_type":"custom","activity":"維修中"}`); err != nil {
		t.Fatalf("custom status: %v", err)
	}
	if len(f.mgr.presence) != 1 {
		t.Fatalf("presence calls = %d", len(f.mgr.presence))
	}
	got := f.mgr.presence[0]
	if got.Status != "idle" || got.ActivityType != "custom" || got.Activity != "維修中" {
		t.Fatalf("presence = %+v", got)
	}
	if _, err := f.exec(`{"action":"status","activity_type":"none"}`); err != nil {
		t.Fatalf("clear activity: %v", err)
	}
}

// TestDiscordManageReactDefaultsToInbound pins the reaction default: the
// message that triggered the turn in the bound chat, with a real sender id.
func TestDiscordManageReactDefaultsToInbound(t *testing.T) {
	inbound := InboundRef{Platform: "discord", ChatID: "c1", MessageID: "555", UserID: "u1"}
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil,
		func() (InboundRef, bool) { return inbound, true })
	if _, err := f.exec(`{"action":"react","emoji":"👍"}`); err != nil {
		t.Fatalf("react: %v", err)
	}
	if len(f.mgr.reactions) != 1 || f.mgr.reactions[0] != "c1|555|👍" {
		t.Fatalf("reactions = %v", f.mgr.reactions)
	}

	// No tracked inbound message: react must ask for one instead of guessing.
	g := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := g.exec(`{"action":"react","emoji":"👍"}`); err == nil || !strings.Contains(err.Error(), "message is required") {
		t.Fatalf("react without message: err = %v", err)
	}

	// A message id on a different channel must not fall back to the inbound
	// default of the bound chat.
	if _, err := f.exec(`{"action":"react","emoji":"👍","channel":"c2","message":"666"}`); err != nil {
		t.Fatalf("explicit channel: %v", err)
	}
}

// TestDiscordManageChannelPolicy pins the outside-channel policy: the bound
// chat is always fine, a gateway.send_targets destination is fine, and
// anything else must pass the adapter's guild-membership check.
func TestDiscordManageChannelPolicy(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"react","emoji":"👍","message":"1"}`); err != nil {
		t.Fatalf("bound chat: %v", err)
	}
	if len(f.mgr.requireCalls) != 0 {
		t.Fatalf("bound chat must not hit the guild check: %v", f.mgr.requireCalls)
	}

	// Another guild channel: the adapter is asked to verify it.
	if _, err := f.exec(`{"action":"react","emoji":"👍","channel":"c2","message":"1"}`); err != nil {
		t.Fatalf("guild channel: %v", err)
	}
	if len(f.mgr.requireCalls) != 1 || f.mgr.requireCalls[0] != "c2" {
		t.Fatalf("require calls = %v", f.mgr.requireCalls)
	}

	// The adapter refuses (a DM the tool may not touch).
	f.mgr.requireErr = errors.New("not a guild channel")
	if _, err := f.exec(`{"action":"react","emoji":"👍","channel":"dm1","message":"1"}`); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("refused channel: err = %v", err)
	}

	// A configured destination is permitted without the guild check.
	g := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"},
		[]config.SendTargetConfig{{Platform: "discord", ChatID: "dm1"}}, nil, nil)
	g.mgr.requireErr = errors.New("must not be consulted")
	if _, err := g.exec(`{"action":"react","emoji":"👍","channel":"dm1","message":"1"}`); err != nil {
		t.Fatalf("send_targets channel: %v", err)
	}
	if len(g.mgr.requireCalls) != 0 {
		t.Fatalf("send_targets channel hit the guild check: %v", g.mgr.requireCalls)
	}
}

// TestDiscordManageRecentAndChannels pins recent/limit handling and the
// channel listing format.
func TestDiscordManageRecentAndChannels(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil, nil)
	if _, err := f.exec(`{"action":"recent","limit":51}`); err == nil || !strings.Contains(err.Error(), "capped") {
		t.Fatalf("limit cap: err = %v", err)
	}
	f.mgr.recent = []DiscordRecentMessage{{ID: "9", Author: "miku0139__", Content: "hello"}}
	if out, err := f.exec(`{"action":"recent"}`); err != nil || !strings.Contains(out, "hello") || !strings.Contains(out, "miku0139__") {
		t.Fatalf("recent: out=%q err=%v", out, err)
	}
	if f.mgr.recentChannel != "c1" || f.mgr.recentLimit != defaultDiscordRecentLimit {
		t.Fatalf("recent call = channel %q limit %d", f.mgr.recentChannel, f.mgr.recentLimit)
	}

	f.mgr.channels = []DiscordGuildChannels{{GuildID: "7", GuildName: "牢大的水杯", Channels: []DiscordChannelInfo{
		{ID: "11", Name: "一般", Type: "text"},
		{ID: "12", Name: "語音", Type: "voice"},
	}}}
	out, err := f.exec(`{"action":"channels","guild":"牢大的水杯"}`)
	if err != nil {
		t.Fatalf("channels: %v", err)
	}
	if f.mgr.channelsGuild != "牢大的水杯" {
		t.Fatalf("channels guild = %q", f.mgr.channelsGuild)
	}
	for _, want := range []string{"牢大的水杯", "11", "#一般", "text", "12", "voice"} {
		if !strings.Contains(out, want) {
			t.Fatalf("channels output missing %q:\n%s", want, out)
		}
	}
}

// TestDiscordManageThreadAndPin pins thread creation (default message +
// explicit name) and the pin/unpin wire calls.
func TestDiscordManageThreadAndPin(t *testing.T) {
	inbound := InboundRef{Platform: "discord", ChatID: "c1", MessageID: "555", UserID: "u1"}
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, nil,
		func() (InboundRef, bool) { return inbound, true })
	if _, err := f.exec(`{"action":"thread","name":"每日報告"}`); err != nil {
		t.Fatalf("thread: %v", err)
	}
	if len(f.mgr.threads) != 1 || f.mgr.threads[0] != "c1|555|每日報告" {
		t.Fatalf("threads = %v", f.mgr.threads)
	}
	if _, err := f.exec(`{"action":"thread"}`); err == nil || !strings.Contains(err.Error(), "1-100") {
		t.Fatalf("thread without name: err = %v", err)
	}
	if _, err := f.exec(`{"action":"pin","message":"555"}`); err != nil {
		t.Fatalf("pin: %v", err)
	}
	if _, err := f.exec(`{"action":"unpin","message":"555"}`); err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if len(f.mgr.pins) != 2 || f.mgr.pins[0] != "pin|c1|555" || f.mgr.pins[1] != "unpin|c1|555" {
		t.Fatalf("pins = %v", f.mgr.pins)
	}
}

// TestDiscordManageDMAllowList pins the DM guard: only operator-listed users.
func TestDiscordManageDMAllowList(t *testing.T) {
	f := newDiscordManageFixture(t, &Target{Platform: "discord", ChatID: "c1"}, nil, []string{"42"}, nil)
	if _, err := f.exec(`{"action":"dm","user":"43","text":"hi"}`); err == nil || !strings.Contains(err.Error(), "allowed_user_ids") {
		t.Fatalf("dm to stranger: err = %v", err)
	}
	out, err := f.exec(`{"action":"dm","user":"42","text":"hi"}`)
	if err != nil {
		t.Fatalf("dm: %v", err)
	}
	if f.mgr.dmUser != "42" || f.mgr.dmText != "hi" || !strings.Contains(out, "7007") {
		t.Fatalf("dm call = user %q text %q out %q", f.mgr.dmUser, f.mgr.dmText, out)
	}
}

// TestGatewaySendToolsIncludesManageTools pins the cron-side wiring: manage
// tools are supplied whenever their platform gateway is enabled, independent
// of gateway.send_targets, while send_message still requires a destination.
func TestGatewaySendToolsIncludesManageTools(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Gateway.Discord.Enabled = true
	r := NewRouter(RouterConfig{Resources: Resources{Config: cfg}})
	r.RegisterAdapter(&fakeDiscordAdapter{mockAdapter: newMockAdapter("discord"), fakeDiscordManager: &fakeDiscordManager{}})

	tools := r.GatewaySendTools(t.TempDir())
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name())
	}
	if len(names) != 1 || names[0] != "discord_manage" {
		t.Fatalf("tools = %v, want [discord_manage]", names)
	}

	// Disabled discord: nothing is supplied.
	cfg.Gateway.Discord.Enabled = false
	if tools := r.GatewaySendTools(t.TempDir()); len(tools) != 0 {
		t.Fatalf("tools with discord disabled = %d", len(tools))
	}
}

// fakeDiscordAdapter is an Adapter that also implements DiscordManager.
type fakeDiscordAdapter struct {
	*mockAdapter
	*fakeDiscordManager
}

var _ Adapter = (*fakeDiscordAdapter)(nil)
var _ DiscordManager = (*fakeDiscordAdapter)(nil)

// fakePinsREST serves canned pin pages, one per call.
type fakePinsREST struct {
	rest.Rest
	pages   []*discord.ChannelPins
	calls   int
	befores []time.Time
}

func (f *fakePinsREST) GetChannelPins(_ snowflake.ID, before time.Time, _ int, _ ...rest.RequestOpt) (*discord.ChannelPins, error) {
	f.befores = append(f.befores, before)
	f.calls++
	if f.calls > len(f.pages) {
		return &discord.ChannelPins{}, nil
	}
	return f.pages[f.calls-1], nil
}

// pinsPage builds one page of n pins starting at baseID (descending).
func pinsPage(baseID int, n int, hasMore bool, pinnedAt time.Time) *discord.ChannelPins {
	page := &discord.ChannelPins{HasMore: hasMore}
	for i := 0; i < n; i++ {
		id := snowflake.ID(baseID - i)
		page.Items = append(page.Items, discord.MessagePin{
			PinnedAt: pinnedAt,
			Message:  discord.Message{ID: id, Content: fmt.Sprintf("pin %d", id)},
		})
	}
	return page
}

// TestDiscordPinnedMessagesPagination pins the pin pagination: repeated pins
// across a same-second page boundary are deduped, the 200-pin cap applies
// even when it is reached on the final page, and a stalled cursor stops with
// a stated truncation instead of looping.
func TestDiscordPinnedMessagesPagination(t *testing.T) {
	at := time.Now()
	adapter := NewDiscordAdapter(config.DiscordConfig{}, "test-token")

	// Page 1: 3 pins, has more. Page 2 repeats one of them and adds 2 — the
	// repeat must not be listed twice.
	fake := &fakePinsREST{pages: []*discord.ChannelPins{
		pinsPage(1000, 3, true, at),
		{Items: []discord.MessagePin{
			{PinnedAt: at, Message: discord.Message{ID: 998}},
			{PinnedAt: at, Message: discord.Message{ID: 997}},
			{PinnedAt: at, Message: discord.Message{ID: 996}},
		}},
	}}
	adapter.dc = &bot.Client{Rest: fake}
	pins, err := adapter.DiscordPinnedMessages(context.Background(), "42")
	if err != nil {
		t.Fatalf("DiscordPinnedMessages: %v", err)
	}
	if len(pins) != 5 {
		t.Fatalf("pins = %d, want 5 (one repeat deduped): %+v", len(pins), pins)
	}
	if fake.calls != 2 {
		t.Fatalf("pages fetched = %d, want 2", fake.calls)
	}

	// Final page pushes past the cap: the result is trimmed and states the
	// truncation.
	fake = &fakePinsREST{pages: []*discord.ChannelPins{
		pinsPage(5000, 150, true, at),
		pinsPage(4849, 100, false, at),
	}}
	adapter.dc = &bot.Client{Rest: fake}
	pins, err = adapter.DiscordPinnedMessages(context.Background(), "42")
	if err != nil {
		t.Fatalf("DiscordPinnedMessages: %v", err)
	}
	if len(pins) != 201 {
		t.Fatalf("pins = %d, want 200 + truncation sentinel", len(pins))
	}
	if !strings.Contains(pins[len(pins)-1].Content, "truncated") {
		t.Fatalf("last pin = %+v, want a truncation sentinel", pins[len(pins)-1])
	}

	// A cursor that stops making progress must not loop forever.
	fake = &fakePinsREST{pages: []*discord.ChannelPins{
		pinsPage(9000, 2, true, at),
		pinsPage(9000, 2, true, at),
	}}
	adapter.dc = &bot.Client{Rest: fake}
	pins, err = adapter.DiscordPinnedMessages(context.Background(), "42")
	if err != nil {
		t.Fatalf("DiscordPinnedMessages: %v", err)
	}
	if len(pins) != 3 {
		t.Fatalf("pins = %d, want 2 + progress sentinel", len(pins))
	}
	if fake.calls != 2 {
		t.Fatalf("pages fetched = %d, want 2 (stopped on no progress)", fake.calls)
	}
}
