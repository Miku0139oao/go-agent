//go:build tos

// Website-linked Discord role sync.
//
// Some channels are limited to members who registered on tos-ai.app with their
// Discord account. tos-mcpd knows which Discord IDs are linked to an active
// website account; this loop mirrors that set onto one Discord role (configured
// as linked_role_id) so channel overwrites can gate access. Every tick it asks
// tos-mcpd for the linked ID list, lists the guild's members over REST, and
// adds/removes the role to make the role's members equal the linked set.
//
// Safety: an incomplete view never removes anyone. A truncated server list,
// a member listing that hit the safety cap, or an unreadable page skips
// removals for that tick while confirmed additions still apply.
package gateway

import (
	"context"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

const (
	// tosLinkedRoleSyncInterval is how often the linked role is reconciled.
	tosLinkedRoleSyncInterval = 2 * time.Minute
	// tosLinkedRolePageLimit is the page size for listing guild members
	// (Discord's REST maximum is 1000).
	tosLinkedRolePageLimit = 1000
	// tosLinkedRoleMaxMembers caps one member listing: a larger guild is
	// listed incompletely and removals are skipped for that tick.
	tosLinkedRoleMaxMembers = 100000
)

type tosLinkedMembersWire struct {
	Members []struct {
		UserID    int64  `json:"user_id"`
		DiscordID string `json:"discord_id"`
	} `json:"members"`
	Truncated bool `json:"truncated"`
}

// linkedRoleSyncEnabled reports whether the linked role sync should run: it
// needs a role to manage, the guild to sync in and the tos internal bridge.
func (a *DiscordAdapter) linkedRoleSyncEnabled() bool {
	if a == nil {
		return false
	}
	return strings.TrimSpace(a.cfg.LinkedRoleID) != "" &&
		strings.TrimSpace(a.cfg.GuildID) != "" &&
		strings.TrimSpace(a.cfg.TOSBaseURL) != "" &&
		a.tosInternalToken() != ""
}

// linkedRoleSyncLoop reconciles the linked role until ctx is canceled.
func (a *DiscordAdapter) linkedRoleSyncLoop(ctx context.Context) {
	ticker := time.NewTicker(tosLinkedRoleSyncInterval)
	defer ticker.Stop()
	for {
		a.linkedRoleSyncOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// guildMembersFetch lists one page of guild members (client.Rest.GetMembers).
type guildMembersFetch func(guildID snowflake.ID, limit int, after snowflake.ID, opts ...rest.RequestOpt) ([]discord.Member, error)

// listGuildMembers pages through every guild member. complete is false when
// the safety cap was reached or a page stopped advancing, so the caller
// cannot trust the list as the whole membership.
func listGuildMembers(ctx context.Context, fetch guildMembersFetch, guildID snowflake.ID, pageLimit, maxMembers int) (members []discord.Member, complete bool, err error) {
	if pageLimit <= 0 {
		pageLimit = tosLinkedRolePageLimit
	}
	if maxMembers <= 0 {
		maxMembers = tosLinkedRoleMaxMembers
	}
	var after snowflake.ID
	for {
		page, err := fetch(guildID, pageLimit, after, rest.WithCtx(nonNilCtx(ctx)))
		if err != nil {
			return nil, false, err
		}
		members = append(members, page...)
		if len(page) < pageLimit {
			return members, true, nil
		}
		last := page[len(page)-1].User.ID
		if last == 0 || last == after {
			return members, false, nil
		}
		after = last
		if len(members) >= maxMembers {
			return members, false, nil
		}
	}
}

// linkedRoleDiff computes which members gain and lose the role. Removals are
// only computed when allowRemovals is true (the member list and the linked
// list are both known to be complete).
func linkedRoleDiff(members []discord.Member, linked map[snowflake.ID]struct{}, roleID snowflake.ID, allowRemovals bool) (add, remove []snowflake.ID) {
	for _, m := range members {
		hasRole := false
		for _, rid := range m.RoleIDs {
			if rid == roleID {
				hasRole = true
				break
			}
		}
		_, isLinked := linked[m.User.ID]
		switch {
		case isLinked && !hasRole:
			add = append(add, m.User.ID)
		case !isLinked && hasRole && allowRemovals:
			remove = append(remove, m.User.ID)
		}
	}
	return add, remove
}

// linkedRoleSyncOnce runs one reconcile pass: linked IDs → member list → role
// additions/removals. Individual REST failures are logged and retried on the
// next tick.
func (a *DiscordAdapter) linkedRoleSyncOnce(ctx context.Context) {
	if ctx.Err() != nil || !a.linkedRoleSyncEnabled() {
		return
	}
	client := a.client()
	if client == nil {
		return
	}
	roleID, err := snowflake.Parse(strings.TrimSpace(a.cfg.LinkedRoleID))
	if err != nil {
		a.logf("discord: linked role sync: linked_role_id 不合法：%v", err)
		return
	}
	guildID, err := snowflake.Parse(strings.TrimSpace(a.cfg.GuildID))
	if err != nil {
		a.logf("discord: linked role sync: guild_id 不合法：%v", err)
		return
	}
	wire, err := a.tosLinkedMembers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logf("discord: linked role sync: linked members: %v", err)
		}
		return
	}
	linked := make(map[snowflake.ID]struct{}, len(wire.Members))
	for _, m := range wire.Members {
		if uid, perr := snowflake.Parse(strings.TrimSpace(m.DiscordID)); perr == nil {
			linked[uid] = struct{}{}
		}
	}
	members, complete, err := listGuildMembers(ctx, client.Rest.GetMembers, guildID, tosLinkedRolePageLimit, tosLinkedRoleMaxMembers)
	if err != nil {
		if ctx.Err() == nil {
			a.logf("discord: linked role sync: list guild members: %v", err)
		}
		return
	}
	allowRemovals := complete && !wire.Truncated
	if !allowRemovals {
		a.logf("discord: linked role sync: 清單不完整（truncated=%v complete=%v），本次不撤銷身分組", wire.Truncated, complete)
	}
	add, remove := linkedRoleDiff(members, linked, roleID, allowRemovals)
	if len(add) == 0 && len(remove) == 0 {
		return
	}
	added, removed := 0, 0
	for _, uid := range add {
		if err := client.Rest.AddMemberRole(guildID, uid, roleID, rest.WithCtx(nonNilCtx(ctx))); err != nil {
			if ctx.Err() == nil {
				a.logf("discord: linked role sync: add role to %s: %v", uid, err)
			}
			continue
		}
		added++
	}
	for _, uid := range remove {
		if err := client.Rest.RemoveMemberRole(guildID, uid, roleID, rest.WithCtx(nonNilCtx(ctx))); err != nil {
			if ctx.Err() == nil {
				a.logf("discord: linked role sync: remove role from %s: %v", uid, err)
			}
			continue
		}
		removed++
	}
	if added > 0 || removed > 0 {
		a.logf("discord: linked role sync: +%d -%d（已連結 %d）", added, removed, len(linked))
	}
}

// tosLinkedMembers fetches the linked Discord ID list from tos-mcpd.
func (a *DiscordAdapter) tosLinkedMembers(ctx context.Context) (*tosLinkedMembersWire, error) {
	var out tosLinkedMembersWire
	if err := a.tosInternalPost(ctx, "/internal/discord/linked-members", map[string]any{}, &out, tosCheckupStatusTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}
