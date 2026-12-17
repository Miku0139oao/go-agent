//go:build tos

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func TestMinimalLiveTextHidesToolTrace(t *testing.T) {
	in := "⚙️ working · 12.3s · 3 tools\n" +
		"↪ steer · 換個角度\n" +
		"… +5 earlier\n" +
		"🔧 tos_get_card · `\"青龍\" in cards` …\n" +
		"✓ tos_get_card · `青龍` (0.4s)\n" +
		"✓ tos_counters · `中毒` (0.2s)\n" +
		"\n──────────────\n" +
		"## 結論\n青龍可以解這關。"
	out := minimalLiveText(in)
	for _, want := range []string{"⏳ 查詢中 · 12.3s", "🔎 查卡片、查解盾", "──────────────", "## 結論", "👀 已收到補充：換個角度 · 會併入本次回答"} {
		if !strings.Contains(out, want) {
			t.Fatalf("minimal body missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"steer", `"青龍" in cards`, "working", "earlier"} {
		if strings.Contains(out, banned) {
			t.Fatalf("minimal body leaked %q:\n%s", banned, out)
		}
	}
}

// TestMinimalLiveTextSteerReceipt pins the steer acknowledgement's exact
// shape: only the newest steer shows, while the turn runs; a finished record
// carries no stale "will be folded in" promise.
func TestMinimalLiveTextSteerReceipt(t *testing.T) {
	in := "⚙️ working · 9.2s · 2 tools\n" +
		"↪ steer · 先查第 3 波\n" +
		"↪ steer · 不對，應該是為歌姬獻上喝采\n" +
		"🔧 tos_get_stage · `…` …"
	out := minimalLiveText(in)
	if !strings.Contains(out, "👀 已收到補充：不對，應該是為歌姬獻上喝采 · 會併入本次回答") {
		t.Fatalf("steer receipt missing:\n%s", out)
	}
	if strings.Contains(out, "先查第 3 波") {
		t.Fatalf("older steer kept in the minimal receipt:\n%s", out)
	}

	done := minimalLiveText("✅ done · 2 tools · 9.2s\n↪ steer · 不對，應該是為歌姬獻上喝采")
	if strings.Contains(done, "已收到補充") {
		t.Fatalf("finished record shows a stale steer receipt:\n%s", done)
	}
}

func TestMinimalLiveTextDoneAndFailure(t *testing.T) {
	done := minimalLiveText("✅ done · 3 tools · 8.1s\n✓ tos_search · `x` (1.0s)")
	if !strings.HasPrefix(done, "✅ 完成 · 8.1s") || !strings.Contains(done, "查資料") {
		t.Fatalf("done = %q", done)
	}
	plainDone := minimalLiveText("✅ done · 0.4s")
	if plainDone != "✅ 完成 · 0.4s" {
		t.Fatalf("plain done = %q", plainDone)
	}
	failed := minimalLiveText("✗ failed · upstream timed out\n✗ terminal · `go test` — exit 1")
	if !strings.HasPrefix(failed, "✗ 失敗 · upstream timed out") {
		t.Fatalf("failed = %q", failed)
	}
}

func TestMinimalLiveTextPassesPlainMessages(t *testing.T) {
	for _, in := range []string{"你好", "✅ 完成", "", "一般答案\n第二行"} {
		if got := minimalLiveText(in); got != in {
			t.Fatalf("minimalLiveText(%q) = %q, want unchanged", in, got)
		}
	}
}

func TestTOSIdentityBridge(t *testing.T) {
	var calls atomic.Int32
	var sawRoles []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/discord/identity" {
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("X-Internal-Token"); got != "secret" {
			t.Errorf("token = %q", got)
		}
		var req struct {
			DiscordID string   `json:"discord_id"`
			Roles     []string `json:"roles"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		sawRoles = req.Roles
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"linked": true,
			"user": map[string]any{
				"id": 7, "username": "tester", "role": "user", "status": "active",
			},
			"plan":                 "pro",
			"plan_source":          "role",
			"chat_daily_quota":     100,
			"mcp_token":            "tos_abc",
			"mcp_token_expires_at": "2026-12-13T12:00:00Z",
		})
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{
		TOSBaseURL:          srv.URL,
		TOSInternalTokenEnv: "TEST_TOS_TOKEN",
	}, "token")
	a.SetEnvLookup(func(name string) string {
		if name == "TEST_TOS_TOKEN" {
			return "secret"
		}
		return ""
	})

	id, err := a.tosIdentityFor(context.Background(), "42", []string{"role-pro"})
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if !id.Linked || id.UserID != 7 || id.Plan != "pro" || id.ChatDaily != 100 || id.MCPToken != "tos_abc" {
		t.Fatalf("identity = %+v", id)
	}
	if len(sawRoles) != 1 || sawRoles[0] != "role-pro" {
		t.Fatalf("roles sent = %v", sawRoles)
	}
	// The 60s cache must answer without another bridge call.
	if _, err := a.tosIdentityFor(context.Background(), "42", []string{"role-pro"}); err != nil {
		t.Fatalf("cached identity: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("bridge calls = %d, want 1", calls.Load())
	}
}

// TestTOSIdentityRolesWireFormat pins the bridge contract that keeps feedback
// clicks from clearing role plans: nil roles (unknown) must omit the field
// entirely (read-only lookup), while a confirmed empty list must send roles:[]
// so tos-mcpd may clear a stale role-mapped plan.
func TestTOSIdentityRolesWireFormat(t *testing.T) {
	bodies := make(chan map[string]json.RawMessage, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		bodies <- body
		_ = json.NewEncoder(w).Encode(map[string]any{"linked": false})
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{
		TOSBaseURL:          srv.URL,
		TOSInternalTokenEnv: "TEST_TOS_TOKEN",
	}, "token")
	a.SetEnvLookup(func(name string) string {
		if name == "TEST_TOS_TOKEN" {
			return "secret"
		}
		return ""
	})
	ctx := context.Background()

	if _, err := a.tosIdentityFor(ctx, "1", nil); err != nil {
		t.Fatalf("nil roles: %v", err)
	}
	if _, err := a.tosIdentityFor(ctx, "2", []string{}); err != nil {
		t.Fatalf("empty roles: %v", err)
	}
	if _, err := a.tosIdentityFor(ctx, "3", []string{"role-pro"}); err != nil {
		t.Fatalf("roles: %v", err)
	}

	if body := <-bodies; body["roles"] != nil {
		t.Fatalf("nil roles must omit the field, got %s", body["roles"])
	}
	if body := <-bodies; string(body["roles"]) != "[]" {
		t.Fatalf("confirmed empty roles = %q, want []", body["roles"])
	}
	if body := <-bodies; string(body["roles"]) != `["role-pro"]` {
		t.Fatalf("roles = %q", body["roles"])
	}
}

// TestGuildMemberRolesCacheKeepsEmptyListDistinct pins the tri-state cache: a
// confirmed empty list must survive the cache as non-nil (so the bridge can
// send roles:[]), while a failed lookup must stay nil (read-only).
func TestGuildMemberRolesCacheKeepsEmptyListDistinct(t *testing.T) {
	now := time.Now()
	a := &DiscordAdapter{guildMembers: map[string]guildMemberEntry{
		"111:222": {ok: true, roles: []string{}, fetched: now},
		"111:333": {ok: false, roles: nil, fetched: now},
		"111:444": {ok: false, roles: []string{}, fetched: now},
	}}
	ctx := context.Background()

	roles, ok := a.guildMemberRoles(ctx, "111", "222")
	if !ok || roles == nil || len(roles) != 0 {
		t.Fatalf("member without roles = %v ok=%v, want non-nil empty", roles, ok)
	}
	roles, ok = a.guildMemberRoles(ctx, "111", "333")
	if ok || roles != nil {
		t.Fatalf("unknown lookup = %v ok=%v, want nil/false", roles, ok)
	}
	roles, ok = a.guildMemberRoles(ctx, "111", "444")
	if ok || roles == nil || len(roles) != 0 {
		t.Fatalf("confirmed non-member = %v ok=%v, want non-nil empty", roles, ok)
	}
}

// TestGuildMemberGone pins the error classification: only Discord's
// definitive unknown-member/user answers count as "no roles", never auth,
// guild or transport errors.
func TestGuildMemberGone(t *testing.T) {
	httpErr := func(code rest.JSONErrorCode) error {
		return &rest.Error{Response: &http.Response{StatusCode: http.StatusNotFound}, Code: code}
	}
	if !guildMemberGone(httpErr(rest.JSONErrorCodeUnknownMember)) {
		t.Fatal("unknown member should be definitive")
	}
	if !guildMemberGone(httpErr(rest.JSONErrorCodeUnknownUser)) {
		t.Fatal("unknown user should be definitive")
	}
	var typedNil *rest.Error
	for _, err := range []error{
		httpErr(rest.JSONErrorCodeUnknownGuild),
		&rest.Error{Response: &http.Response{StatusCode: http.StatusForbidden}},
		errors.New("connection reset"),
		error(typedNil), // disgo can return this for a non-2xx body of `null`
	} {
		if guildMemberGone(err) {
			t.Fatalf("%v must not be treated as a confirmed non-member", err)
		}
	}
}

// fakeMemberREST overrides only GetMember; guildMemberRoles never touches the
// rest of the REST surface. calls counts lookups per user so tests can tell a
// cache hit from a fresh REST call.
type fakeMemberREST struct {
	rest.Rest
	members map[snowflake.ID]*discord.Member
	errs    map[snowflake.ID]error
	calls   map[snowflake.ID]int
}

func (f *fakeMemberREST) GetMember(_ snowflake.ID, userID snowflake.ID, _ ...rest.RequestOpt) (*discord.Member, error) {
	if f.calls != nil {
		f.calls[userID]++
	}
	if err := f.errs[userID]; err != nil {
		return nil, err
	}
	if m, ok := f.members[userID]; ok {
		return m, nil
	}
	return nil, errors.New("member not found")
}

// TestGuildMemberRolesClassifiesLookupErrors drives the real GetMember error
// branch: a definitive unknown-member answer becomes a confirmed empty list
// (and survives the negative cache), while transient or malformed failures
// stay nil — the difference between clearing a role plan and leaving it
// alone.
func TestGuildMemberRolesClassifiesLookupErrors(t *testing.T) {
	var typedNil *rest.Error
	fake := &fakeMemberREST{
		members: map[snowflake.ID]*discord.Member{
			2: {RoleIDs: []snowflake.ID{9}},
		},
		errs: map[snowflake.ID]error{
			3: &rest.Error{Response: &http.Response{StatusCode: http.StatusNotFound}, Code: rest.JSONErrorCodeUnknownMember},
			4: &rest.Error{Response: &http.Response{StatusCode: http.StatusForbidden}},
			5: error(typedNil),
		},
		calls: map[snowflake.ID]int{},
	}
	a := &DiscordAdapter{dc: &bot.Client{Rest: fake}}
	ctx := context.Background()

	roles, ok := a.guildMemberRoles(ctx, "1", "2")
	if !ok || len(roles) != 1 || roles[0] != "9" {
		t.Fatalf("member roles = %v ok=%v, want [9]/true", roles, ok)
	}

	roles, ok = a.guildMemberRoles(ctx, "1", "3")
	if ok || roles == nil || len(roles) != 0 {
		t.Fatalf("unknown member = %v ok=%v, want non-nil empty/false", roles, ok)
	}
	// The negative cache must preserve the confirmed-empty state without a
	// second REST call.
	if roles, ok = a.guildMemberRoles(ctx, "1", "3"); ok || roles == nil || len(roles) != 0 {
		t.Fatalf("cached unknown member = %v ok=%v, want non-nil empty/false", roles, ok)
	}

	for _, user := range []string{"4", "5"} {
		roles, ok = a.guildMemberRoles(ctx, "1", user)
		if ok || roles != nil {
			t.Fatalf("transient failure for %s = %v ok=%v, want nil/false", user, roles, ok)
		}
	}
	if got := fake.calls[2]; got != 1 {
		t.Fatalf("member lookups for user 2 = %d, want 1 (positive cache)", got)
	}
	if got := fake.calls[3]; got != 1 {
		t.Fatalf("member lookups for user 3 = %d, want 1 (negative cache)", got)
	}
}

func TestUserAllowedGuildModeFailsClosedWithoutClient(t *testing.T) {
	allow := NewDiscordAdapter(config.DiscordConfig{
		AllowedUserIDs: []string{"42"},
		AccessMode:     "guild",
	}, "token")
	if !allow.userAllowed(context.Background(), "42") {
		t.Fatal("guild mode without guild_id must fall back to the allowlist")
	}
	if allow.userAllowed(context.Background(), "43") {
		t.Fatal("unlisted user admitted")
	}

	guild := NewDiscordAdapter(config.DiscordConfig{
		AccessMode: "guild",
		GuildID:    "100",
	}, "token")
	if guild.userAllowed(context.Background(), "42") {
		t.Fatal("guild mode must fail closed when Discord cannot be asked")
	}
}

func TestChatTurnGateWithoutBridgeOrStore(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	ok, note := a.chatTurnGate(context.Background(), "42", nil)
	if !ok || note != "" {
		t.Fatalf("gate = %v %q", ok, note)
	}
}

// TestChatTurnGateLegacyDeploymentSkipsQuota pins the compatibility contract:
// a deployment without tos_base_url (the pre-integration allowlist/guild
// setup) is never capped, even though the CLI attaches the gateway store for
// the feedback prompts.
func TestChatTurnGateLegacyDeploymentSkipsQuota(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.SetQuotaStore(st)
	for i := 1; i <= 5; i++ {
		ok, note := a.chatTurnGate(context.Background(), "42", nil)
		if !ok || note != "" {
			t.Fatalf("turn %d gate = %v %q; without tos_base_url the gate must not cap", i, ok, note)
		}
	}
	day := time.Now().UTC().Format("2006-01-02")
	req, _, err := st.MCPQuotaFor(context.Background(), "discord", "g:42", day)
	if err != nil {
		t.Fatalf("MCPQuotaFor: %v", err)
	}
	if req != 0 {
		t.Fatalf("quota requests = %d, want 0 (no accounting without tos_base_url)", req)
	}
}

// TestChatTurnGateQuotaOnlyWithBridge pins the other half: with the bridge
// configured, the per-identity cap still applies and refuses with the quota
// notice.
func TestChatTurnGateQuotaOnlyWithBridge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"linked": true,
			"user": map[string]any{
				"id": 7, "username": "tester", "role": "user", "status": "active",
			},
			"chat_daily_quota": 1,
		})
	}))
	defer srv.Close()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	a := NewDiscordAdapter(config.DiscordConfig{
		TOSBaseURL:          srv.URL,
		TOSInternalTokenEnv: "TEST_TOS_TOKEN",
	}, "token")
	a.SetEnvLookup(func(name string) string {
		if name == "TEST_TOS_TOKEN" {
			return "secret"
		}
		return ""
	})
	a.SetQuotaStore(st)
	ok, note := a.chatTurnGate(context.Background(), "42", nil)
	if !ok || note != "" {
		t.Fatalf("first gate = %v %q, want allowed", ok, note)
	}
	ok, note = a.chatTurnGate(context.Background(), "42", nil)
	if ok {
		t.Fatal("second gate allowed past chat_daily_quota=1")
	}
	if !strings.Contains(note, "額度已用完") {
		t.Fatalf("second gate note = %q, want quota notice", note)
	}
}

func TestFilterCommandSets(t *testing.T) {
	all := discordSlashCommands()
	names := func(cmds []discord.ApplicationCommandCreate) map[string]bool {
		out := make(map[string]bool, len(cmds))
		for _, c := range cmds {
			out[strings.ToLower(c.CommandName())] = true
		}
		return out
	}
	pub := names(filterPublicCommands(all))
	for _, want := range []string{"help", "ask", "card", "stage", "counter", "extreme", "checkup", "admin", "new", "stop"} {
		if !pub[want] {
			t.Fatalf("public set missing %q: %v", want, pub)
		}
	}
	for _, banned := range []string{"steer", "yolo", "skill", "mcp", "bg"} {
		if pub[banned] {
			t.Fatalf("public set leaked operator command %q", banned)
		}
	}
	ops := names(filterOperatorCommands(all))
	for _, banned := range []string{"ask", "card", "stage", "counter", "extreme", "checkup", "admin"} {
		if ops[banned] {
			t.Fatalf("operator set leaked tos command %q", banned)
		}
	}
	if !ops["help"] || !ops["steer"] {
		t.Fatalf("operator set missing core commands: %v", ops)
	}
}

func TestTOSLabelFallsBack(t *testing.T) {
	cases := map[string]string{
		"tos_get_card":           "查卡片",
		"mcp__tos__tos_counters": "查解盾",
		"web_search":             "搜尋資料",
		"terminal":               "執行工具",
		"something_unknown":      "處理中",
	}
	for in, want := range cases {
		if got := tosToolLabel(in); got != want {
			t.Fatalf("tosToolLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
