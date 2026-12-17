//go:build tos

// Discord ↔ tos-ai identity bridge and chat quota gate (spec §5.2–5.4).
//
// The bot asks tos-mcpd who a Discord user is (linked website account, plan,
// role, per-user chat quota) and receives a short-lived user-bound MCP token.
// Registrations are never created here: an unlinked user stays a guest until
// they sign in on the website with Discord OAuth.
//
// The bridge is opt-in: an empty tos_base_url leaves the adapter's plain
// allowlist behaviour untouched (local development). Once configured, an
// unreachable bridge fails closed — a turn is refused rather than granted an
// unverified quota.
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// tosIdentityTTL caches one user's identity/plan/quota answer. Role edits
	// and plan changes therefore take effect within a minute.
	tosIdentityTTL = 60 * time.Second
	// tosIdentityTimeout bounds one bridge call; the turn waits on it.
	tosIdentityTimeout = 5 * time.Second
	// guildMemberTTL caches a positive membership+roles answer; guildMemberNegTTL
	// caches a negative one so a non-member cannot spend REST calls per message.
	guildMemberTTL    = 10 * time.Minute
	guildMemberNegTTL = 2 * time.Minute

	tosDefaultInternalTokenEnv = "TOS_INTERNAL_TOKEN"
	tosDefaultServiceTokenEnv  = "TOS_SERVICE_TOKEN"
)

// tosIdentity is the bridge's answer for one Discord user.
type tosIdentity struct {
	Linked      bool
	UserID      int64
	Username    string
	Role        string
	Status      string
	Plan        string
	PlanSource  string
	ChatDaily   int64 // -1 unlimited, 0 unset (gateway default), >0 explicit
	MCPToken    string
	MCPTokenExp time.Time
}

type tosIdentityEntry struct {
	id      tosIdentity
	fetched time.Time
}

type guildMemberEntry struct {
	ok bool
	// roles is the tri-state the bridge needs: nil means unknown (a transient
	// REST failure must stay read-only), a non-nil list — possibly empty —
	// means Discord confirmed exactly these roles. A confirmed non-member
	// stores an empty non-nil list so a stale role-mapped plan can be cleared.
	roles   []string
	fetched time.Time
}

// SetQuotaStore attaches the gateway store used for per-user daily chat quota
// accounting (client "discord"). A nil store disables the accounting.
func (a *DiscordAdapter) SetQuotaStore(s *store.Store) {
	a.quotaStore = s
}

// SetEnvLookup replaces the environment lookup used for bridge tokens.
// Tests use it; production reads the process environment.
func (a *DiscordAdapter) SetEnvLookup(fn func(string) string) {
	a.envLookup = fn
}

func (a *DiscordAdapter) env(name string) string {
	if a.envLookup != nil {
		return a.envLookup(name)
	}
	return os.Getenv(name)
}

// tosInternalToken resolves the internal bridge token (empty disables calls).
func (a *DiscordAdapter) tosInternalToken() string {
	name := strings.TrimSpace(a.cfg.TOSInternalTokenEnv)
	if name == "" {
		name = tosDefaultInternalTokenEnv
	}
	return strings.TrimSpace(a.env(name))
}

// tosStartupCheck refuses to start when the tos integration is half
// configured: with tos_base_url set, every chat turn fails closed at gate
// time without the internal bridge token, so refuse to start instead of
// running a bot that answers only errors.
func (a *DiscordAdapter) tosStartupCheck() error {
	if strings.TrimSpace(a.cfg.TOSBaseURL) != "" && a.tosInternalToken() == "" {
		return fmt.Errorf("discord: tos_base_url 已設定但 %s 為空；請在環境或 env 檔提供內部橋接 token", tosDefaultInternalTokenEnv)
	}
	return nil
}

// tosServiceToken resolves the read-only fallback MCP token.
func (a *DiscordAdapter) tosServiceToken() string {
	name := strings.TrimSpace(a.cfg.TOSServiceTokenEnv)
	if name == "" {
		name = tosDefaultServiceTokenEnv
	}
	return strings.TrimSpace(a.env(name))
}

// tosIdentityFor resolves one Discord user through the bridge, with a 60s
// cache. An adapter without tos_base_url reports an unlinked identity without
// any network call.
func (a *DiscordAdapter) tosIdentityFor(ctx context.Context, userID string, roles []string) (tosIdentity, error) {
	return a.tosIdentityLookup(ctx, userID, roles, true)
}

// tosIdentityLookup resolves one user; useCache=false neither reads nor writes
// the shared 60s cache. The feedback forward uses that: its role-blind answer
// (roles omitted) must never stand in for the real role list in the next
// turn's quota decision.
func (a *DiscordAdapter) tosIdentityLookup(ctx context.Context, userID string, roles []string, useCache bool) (tosIdentity, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return tosIdentity{}, fmt.Errorf("discord: empty user id")
	}
	base := strings.TrimRight(strings.TrimSpace(a.cfg.TOSBaseURL), "/")
	if base == "" {
		return tosIdentity{}, nil
	}
	now := time.Now()
	if useCache {
		a.identityMu.Lock()
		if e, ok := a.identities[userID]; ok && now.Sub(e.fetched) < tosIdentityTTL {
			id := e.id
			a.identityMu.Unlock()
			return id, nil
		}
		a.identityMu.Unlock()
	}

	token := a.tosInternalToken()
	if token == "" {
		return tosIdentity{}, fmt.Errorf("discord: %s 未設定", tosDefaultInternalTokenEnv)
	}
	payload := map[string]any{
		"discord_id": userID,
	}
	// Only send roles when they were actually determined (a guild member's
	// role list, possibly empty). A nil list means "unknown" — Discord REST
	// failed, or no guild is configured — and tos-mcpd treats a missing
	// roles field as a read-only lookup. Sending roles:null instead would be
	// read as "the user has no roles" and clear a role-mapped plan.
	if roles != nil {
		payload["roles"] = roles
	}
	if gid := strings.TrimSpace(a.cfg.GuildID); gid != "" {
		payload["guild_id"] = gid
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return tosIdentity{}, err
	}
	reqCtx, cancel := context.WithTimeout(nonNilCtx(ctx), tosIdentityTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/internal/discord/identity", bytes.NewReader(body))
	if err != nil {
		return tosIdentity{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return tosIdentity{}, fmt.Errorf("discord: identity bridge: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tosIdentity{}, fmt.Errorf("discord: identity bridge returned %s", resp.Status)
	}
	var wire struct {
		Linked bool `json:"linked"`
		User   struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
			Status   string `json:"status"`
		} `json:"user"`
		Plan              string `json:"plan"`
		PlanSource        string `json:"plan_source"`
		ChatDaily         int64  `json:"chat_daily_quota"`
		MCPToken          string `json:"mcp_token"`
		MCPTokenExpiresAt string `json:"mcp_token_expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return tosIdentity{}, fmt.Errorf("discord: identity bridge response: %w", err)
	}
	id := tosIdentity{
		Linked:     wire.Linked,
		UserID:     wire.User.ID,
		Username:   wire.User.Username,
		Role:       wire.User.Role,
		Status:     wire.User.Status,
		Plan:       wire.Plan,
		PlanSource: wire.PlanSource,
		ChatDaily:  wire.ChatDaily,
		MCPToken:   wire.MCPToken,
	}
	if wire.MCPTokenExpiresAt != "" {
		if exp, perr := time.Parse(time.RFC3339, wire.MCPTokenExpiresAt); perr == nil {
			id.MCPTokenExp = exp
		}
	}
	a.identityMu.Lock()
	if useCache {
		if a.identities == nil {
			a.identities = make(map[string]tosIdentityEntry)
		}
		a.identities[userID] = tosIdentityEntry{id: id, fetched: now}
	}
	a.identityMu.Unlock()
	return id, nil
}

// guildMemberRoles returns the user's roles in the configured guild and
// whether they are a member, with a positive/negative cache. It fails closed:
// an adapter that cannot ask Discord reports "not a member". The role list's
// nil-ness is meaningful — nil is "unknown" (bridge stays read-only), a
// non-nil list possibly empty is "confirmed", and a confirmed non-member gets
// an empty non-nil list so the bridge may clear a stale role-mapped plan.
func (a *DiscordAdapter) guildMemberRoles(ctx context.Context, guildID, userID string) ([]string, bool) {
	guildID = strings.TrimSpace(guildID)
	userID = strings.TrimSpace(userID)
	if guildID == "" || userID == "" {
		return nil, false
	}
	key := guildID + ":" + userID
	now := time.Now()
	a.memberMu.Lock()
	if e, ok := a.guildMembers[key]; ok {
		ttl := guildMemberTTL
		if !e.ok {
			ttl = guildMemberNegTTL
		}
		if now.Sub(e.fetched) < ttl {
			var roles []string
			if e.roles != nil {
				// make+copy keeps an empty-but-known list non-nil: appending
				// to a nil slice would turn "confirmed no roles" into
				// "unknown" and silently disable role-plan clearing.
				roles = make([]string, len(e.roles))
				copy(roles, e.roles)
			}
			a.memberMu.Unlock()
			return roles, e.ok
		}
	}
	a.memberMu.Unlock()

	client := a.client()
	if client == nil {
		return nil, false
	}
	gid, err := snowflake.Parse(guildID)
	if err != nil {
		return nil, false
	}
	uid, err := snowflake.Parse(userID)
	if err != nil {
		return nil, false
	}
	member, err := client.Rest.GetMember(gid, uid, rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		// A definitive "unknown member/user" confirms the user has no roles
		// here, so the bridge may clear their role plan. Anything else — 403,
		// unknown guild, timeout — stays unknown: it must not wipe plans on a
		// transient outage or a bot misconfiguration.
		var roles []string
		if guildMemberGone(err) {
			roles = []string{}
		}
		a.memberMu.Lock()
		if a.guildMembers == nil {
			a.guildMembers = make(map[string]guildMemberEntry)
		}
		a.guildMembers[key] = guildMemberEntry{ok: false, roles: roles, fetched: now}
		a.memberMu.Unlock()
		return roles, false
	}
	roles := make([]string, 0, len(member.RoleIDs))
	for _, r := range member.RoleIDs {
		roles = append(roles, r.String())
	}
	a.memberMu.Lock()
	if a.guildMembers == nil {
		a.guildMembers = make(map[string]guildMemberEntry)
	}
	a.guildMembers[key] = guildMemberEntry{ok: true, roles: roles, fetched: now}
	a.memberMu.Unlock()
	return roles, true
}

// guildMemberGone reports whether err is Discord definitively saying the user
// is not a member of the guild (unknown member / unknown user JSON errors).
func guildMemberGone(err error) bool {
	var rerr *rest.Error
	// disgo's newError can hand back a typed-nil *rest.Error (a non-2xx
	// response whose body is JSON null); a nil pointer carries no code and is
	// not a definitive answer.
	if !errors.As(err, &rerr) || rerr == nil {
		return false
	}
	return rerr.Code == rest.JSONErrorCodeUnknownMember || rerr.Code == rest.JSONErrorCodeUnknownUser
}

// userAllowed applies the configured access gate: guild membership in guild
// mode (fail closed), the explicit allowlist otherwise.
func (a *DiscordAdapter) userAllowed(ctx context.Context, userID string) bool {
	if a == nil {
		return false
	}
	if a.cfg.GuildAccess() {
		_, ok := a.guildMemberRoles(ctx, a.cfg.GuildID, userID)
		return ok
	}
	return containsString(a.cfg.AllowedUserIDs, userID)
}

// tosRolesFor resolves the role list used for role→plan mapping. A guild
// message carries its member object; otherwise (DMs, interactions) the roles
// come from the cached member lookup.
func (a *DiscordAdapter) tosRolesFor(ctx context.Context, member *discord.Member, userID string) []string {
	if member != nil {
		roles := make([]string, 0, len(member.RoleIDs))
		for _, r := range member.RoleIDs {
			roles = append(roles, r.String())
		}
		return roles
	}
	if a.cfg.GuildAccess() {
		roles, _ := a.guildMemberRoles(ctx, a.cfg.GuildID, userID)
		return roles
	}
	return nil
}

// chatTurnLimit is the per-day cap for one identity: -1 means unlimited.
func (a *DiscordAdapter) chatTurnLimit(id tosIdentity) int {
	if !id.Linked {
		return a.cfg.AnonymousDailyLimit()
	}
	switch {
	case id.ChatDaily < 0:
		return -1
	case id.ChatDaily > 0:
		return int(id.ChatDaily)
	default:
		return a.cfg.MemberDailyLimit()
	}
}

// chatTurnGate checks one user/bridge/quota and, when refused, returns the
// user-facing notice. The gate belongs to the tos integration: without
// tos_base_url (a plain allowlist or guild deployment) every message is
// admitted with no bridge lookup and no quota accounting, even when a store
// is attached for the feedback prompts. With the bridge configured, quota
// accounting runs when a store is attached.
func (a *DiscordAdapter) chatTurnGate(ctx context.Context, userID string, roles []string) (bool, string) {
	if a == nil {
		return false, ""
	}
	if strings.TrimSpace(a.cfg.TOSBaseURL) == "" {
		return true, ""
	}
	id, err := a.tosIdentityFor(ctx, userID, roles)
	if err != nil {
		a.logf("discord: identity bridge: %v", err)
		return false, "⚠️ 目前無法確認你的網站帳號（身分服務暫時不可用），請稍後再試。"
	}
	if id.Linked && id.Status != "" && id.Status != "active" {
		return false, "⛔ 你的網站帳號已停用，請聯繫管理員。"
	}
	if a.quotaStore == nil {
		return true, ""
	}
	limit := a.chatTurnLimit(id)
	if limit < 0 {
		return true, ""
	}
	guest := "g:" + userID
	if id.Linked {
		guest = fmt.Sprintf("u:%d", id.UserID)
	}
	day := time.Now().UTC().Format("2006-01-02")
	resv, err := a.quotaStore.ReserveMCPQuota(ctx, "discord", guest, day, limit, 0)
	if err != nil {
		a.logf("discord: chat quota: %v", err)
		return false, "⚠️ 配額檢查失敗，請稍後再試。"
	}
	if resv.Allowed {
		return true, ""
	}
	if id.Linked {
		return false, fmt.Sprintf("📊 今日聊天額度已用完（%d 次），額度將於 UTC 00:00 重置。", limit)
	}
	note := fmt.Sprintf("📊 訪客每日額度已用完（%d 次）。", limit)
	if login := strings.TrimSpace(a.cfg.LoginURL); login != "" {
		note += " 綁定網站帳號可提高額度：" + login
	}
	return false, note
}
