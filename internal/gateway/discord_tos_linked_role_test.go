//go:build tos

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// linkedRoleTestREST stands in for disgo's member endpoints.
type linkedRoleTestREST struct {
	rest.Rest // unused endpoints; only the ones below are exercised

	mu       sync.Mutex
	members  []discord.Member
	getErr   error
	addErr   map[snowflake.ID]error
	added    []snowflake.ID
	removed  []snowflake.ID
	getCalls int
}

func (f *linkedRoleTestREST) GetMembers(_ snowflake.ID, limit int, after snowflake.ID, _ ...rest.RequestOpt) ([]discord.Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.getErr != nil {
		return nil, f.getErr
	}
	var out []discord.Member
	for _, m := range f.members {
		if m.User.ID > after {
			out = append(out, m)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (f *linkedRoleTestREST) AddMemberRole(_, userID, _ snowflake.ID, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.addErr[userID]; err != nil {
		return err
	}
	f.added = append(f.added, userID)
	return nil
}

func (f *linkedRoleTestREST) RemoveMemberRole(_, userID, _ snowflake.ID, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, userID)
	return nil
}

func (f *linkedRoleTestREST) snapshot() (added, removed []snowflake.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]snowflake.ID(nil), f.added...), append([]snowflake.ID(nil), f.removed...)
}

func linkedMembersServer(t *testing.T, members []map[string]any, truncated bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/discord/linked-members" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Internal-Token") != "secret" {
			http.Error(w, "bad token", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"members": members, "truncated": truncated})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newLinkedRoleTestAdapter(t *testing.T, baseURL string, fake *linkedRoleTestREST, roleID, guildID string) *DiscordAdapter {
	t.Helper()
	a := NewDiscordAdapter(config.DiscordConfig{
		GuildID:             guildID,
		LinkedRoleID:        roleID,
		TOSBaseURL:          baseURL,
		TOSInternalTokenEnv: "TEST_TOS_TOKEN",
	}, "token")
	a.SetEnvLookup(func(name string) string {
		if name == "TEST_TOS_TOKEN" {
			return "secret"
		}
		return ""
	})
	a.dc = &bot.Client{Rest: fake}
	return a
}

func TestLinkedRoleSyncAddsLinkedAndRemovesUnlinked(t *testing.T) {
	const roleID, guildID = "9001", "8001"
	srv := linkedMembersServer(t, []map[string]any{
		{"user_id": 1, "discord_id": "1001"},
		{"user_id": 2, "discord_id": "1002"},
		{"user_id": 3, "discord_id": "1005"}, // 已連結但不在伺服器：略過
	}, false)
	fake := &linkedRoleTestREST{members: []discord.Member{
		{User: discord.User{ID: 1001}},                                // 已連結、沒有角色 → 加
		{User: discord.User{ID: 1002}, RoleIDs: []snowflake.ID{9001}}, // 已連結、已有角色 → 不變
		{User: discord.User{ID: 1003}, RoleIDs: []snowflake.ID{9001}}, // 未連結、有角色 → 移除
		{User: discord.User{ID: 1004}},                                // 未連結、沒有角色 → 不變
	}}
	a := newLinkedRoleTestAdapter(t, srv.URL, fake, roleID, guildID)
	a.linkedRoleSyncOnce(context.Background())
	added, removed := fake.snapshot()
	if !reflect.DeepEqual(added, []snowflake.ID{1001}) {
		t.Fatalf("added = %v，期望 [1001]", added)
	}
	if !reflect.DeepEqual(removed, []snowflake.ID{1003}) {
		t.Fatalf("removed = %v，期望 [1003]", removed)
	}
}

func TestLinkedRoleSyncTruncatedListSkipsRemovals(t *testing.T) {
	srv := linkedMembersServer(t, []map[string]any{
		{"user_id": 1, "discord_id": "1001"},
	}, true)
	fake := &linkedRoleTestREST{members: []discord.Member{
		{User: discord.User{ID: 1001}},                                // 已連結、沒有角色 → 仍可加
		{User: discord.User{ID: 1003}, RoleIDs: []snowflake.ID{9001}}, // 未列入清單、有角色 → 不該移除
	}}
	a := newLinkedRoleTestAdapter(t, srv.URL, fake, "9001", "8001")
	a.linkedRoleSyncOnce(context.Background())
	added, removed := fake.snapshot()
	if !reflect.DeepEqual(added, []snowflake.ID{1001}) {
		t.Fatalf("added = %v，期望 [1001]", added)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %v，清單截斷時不應移除任何角色", removed)
	}
}

func TestLinkedRoleSyncMemberListFailureChangesNothing(t *testing.T) {
	srv := linkedMembersServer(t, []map[string]any{
		{"user_id": 1, "discord_id": "1001"},
	}, false)
	fake := &linkedRoleTestREST{
		members: []discord.Member{{User: discord.User{ID: 1001}}},
		getErr:  errors.New("discord unavailable"),
	}
	a := newLinkedRoleTestAdapter(t, srv.URL, fake, "9001", "8001")
	a.linkedRoleSyncOnce(context.Background())
	added, removed := fake.snapshot()
	if len(added) != 0 || len(removed) != 0 {
		t.Fatalf("added=%v removed=%v，成員清單失敗時不應變更角色", added, removed)
	}
}

func TestLinkedRoleSyncEnabledRequiresAllParts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	full := func() *DiscordAdapter {
		return newLinkedRoleTestAdapter(t, srv.URL, &linkedRoleTestREST{}, "9001", "8001")
	}
	if !full().linkedRoleSyncEnabled() {
		t.Fatalf("完整設定時應啟用")
	}
	for name, mutate := range map[string]func(*DiscordAdapter){
		"no role":  func(a *DiscordAdapter) { a.cfg.LinkedRoleID = "" },
		"no guild": func(a *DiscordAdapter) { a.cfg.GuildID = "" },
		"no base":  func(a *DiscordAdapter) { a.cfg.TOSBaseURL = "" },
		"no token": func(a *DiscordAdapter) { a.envLookup = func(string) string { return "" } },
	} {
		a := full()
		mutate(a)
		if a.linkedRoleSyncEnabled() {
			t.Fatalf("%s：應停用", name)
		}
	}
}

func TestLinkedRoleDiffRespectsAllowRemovals(t *testing.T) {
	linked := map[snowflake.ID]struct{}{1001: {}}
	members := []discord.Member{
		{User: discord.User{ID: 1001}},
		{User: discord.User{ID: 1002}, RoleIDs: []snowflake.ID{9001}},
	}
	add, remove := linkedRoleDiff(members, linked, 9001, false)
	if !reflect.DeepEqual(add, []snowflake.ID{1001}) || len(remove) != 0 {
		t.Fatalf("allowRemovals=false → add=%v remove=%v", add, remove)
	}
	add, remove = linkedRoleDiff(members, linked, 9001, true)
	if !reflect.DeepEqual(add, []snowflake.ID{1001}) || !reflect.DeepEqual(remove, []snowflake.ID{1002}) {
		t.Fatalf("allowRemovals=true → add=%v remove=%v", add, remove)
	}
}

func TestListGuildMembersPaginates(t *testing.T) {
	var all []discord.Member
	for id := snowflake.ID(101); id <= 105; id++ {
		all = append(all, discord.Member{User: discord.User{ID: id}})
	}
	fetch := func(_ snowflake.ID, limit int, after snowflake.ID, _ ...rest.RequestOpt) ([]discord.Member, error) {
		var page []discord.Member
		for _, m := range all {
			if m.User.ID > after {
				page = append(page, m)
			}
		}
		if len(page) > limit {
			page = page[:limit]
		}
		return page, nil
	}
	got, complete, err := listGuildMembers(context.Background(), fetch, 8001, 2, 100)
	if err != nil || !complete {
		t.Fatalf("listGuildMembers err=%v complete=%v", err, complete)
	}
	var ids []snowflake.ID
	for _, m := range got {
		ids = append(ids, m.User.ID)
	}
	if !reflect.DeepEqual(ids, []snowflake.ID{101, 102, 103, 104, 105}) {
		t.Fatalf("ids = %v", ids)
	}
	// 達到安全上限 → 回報不完整，呼叫端不得據此移除角色。
	got, complete, err = listGuildMembers(context.Background(), fetch, 8001, 2, 3)
	if err != nil {
		t.Fatalf("listGuildMembers capped err=%v", err)
	}
	if complete || len(got) < 3 {
		t.Fatalf("capped → complete=%v len=%d，期望 complete=false 且至少 3 筆", complete, len(got))
	}
}
