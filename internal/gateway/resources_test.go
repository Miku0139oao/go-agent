package gateway

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestNewChatBindsPrimaryResources pins the seam's default: a chat created by
// an unrouted router is bound to the primary home, has no approval ceiling,
// and still gets a working guard.
func TestNewChatBindsPrimaryResources(t *testing.T) {
	f := newRouterFixture(t)
	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-bind"})
	if ch.profileName != primaryProfileName {
		t.Fatalf("profileName = %q", ch.profileName)
	}
	if ch.resources != &f.router.primary {
		t.Fatal("chat is not bound to the primary resources")
	}
	if ch.guard == nil || ch.procMgr == nil {
		t.Fatal("primary binding must still build the guard and process manager")
	}
	if ceiling := ch.guard.ModeCeiling(); ceiling != "" {
		t.Fatalf("primary guard has a ceiling %q", ceiling)
	}
}

// TestBindResourcesProfileCeiling pins §9.2 for the binding seam: a non-primary
// home's configured approval mode becomes the chat's ceiling, and /yolo cannot
// widen past it (the primary chat stays unrestricted).
func TestBindResourcesProfileCeiling(t *testing.T) {
	f := newRouterFixture(t)
	cfg := config.DefaultConfig()
	cfg.ApprovalMode = config.ApprovalDenyDangerous
	res := &Resources{
		Name:       "guest",
		Config:     cfg,
		WorkingDir: filepath.Join(t.TempDir(), "guest-workspace"),
	}
	ch := f.router.newChat("discord", "chan-guest-ceiling")
	f.router.bindResources(ch, res)

	if ch.profileName != "guest" || ch.resources != res {
		t.Fatalf("binding = %q / %p", ch.profileName, ch.resources)
	}
	if got := ch.guard.Mode(); got != "deny-dangerous" {
		t.Fatalf("guard mode = %q", got)
	}
	if got := ch.guard.ModeCeiling(); got != "deny-dangerous" {
		t.Fatalf("guard ceiling = %q", got)
	}
	reply := f.router.commandYolo(ch, "on")
	if got := ch.guard.Mode(); got != "deny-dangerous" {
		t.Fatalf("/yolo widened past the profile ceiling: mode = %q (reply %q)", got, reply)
	}

	primary := f.router.newChat("discord", "chan-primary-yolo")
	f.router.commandYolo(primary, "on")
	if got := primary.guard.Mode(); got != "yolo" {
		t.Fatalf("primary /yolo = %q, want yolo", got)
	}
}

// TestBoundChatUsesProfileStore pins §6.2 end to end: a chat bound to another
// home's resources keeps its sessions in that home's store, and the primary
// store never sees them (and vice versa).
func TestBoundChatUsesProfileStore(t *testing.T) {
	f := newRouterFixture(t)
	guestPath := filepath.Join(t.TempDir(), "guest-state.db")
	guestStore, err := store.Open(guestPath)
	if err != nil {
		t.Fatalf("open guest store: %v", err)
	}
	t.Cleanup(func() { _ = guestStore.Close() })

	guest := &Resources{
		Name:            "guest",
		Config:          f.cfg,
		Store:           guestStore,
		Memory:          f.memoryStore,
		SkillsLoader:    f.skills,
		WorkingDir:      f.workingDir,
		ProviderFactory: f.factory,
	}
	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-guest"})
	f.router.bindResources(ch, guest)

	sendMessage(t, f.router, f.adapter, "chan-guest", "user-1", "hello from the guest chat")
	if got := f.adapter.lastText(); got == "" {
		t.Fatal("no reply for the bound chat")
	}

	ctx := context.Background()
	if _, err := guestStore.FindLatestSessionByExternalChat(ctx, "discord", "chan-guest"); err != nil {
		t.Fatalf("guest store has no session for the chat: %v", err)
	}
	if _, err := f.store.FindLatestSessionByExternalChat(ctx, "discord", "chan-guest"); err == nil {
		t.Fatal("primary store received the bound chat's session")
	}
	// §6.3: the profile store never holds outbox rows; delivery stays primary.
	if rows, err := guestStore.OutboxEntriesForChat(ctx, "discord", "chan-guest"); err != nil {
		t.Fatalf("guest outbox listing: %v", err)
	} else if len(rows) != 0 {
		t.Fatalf("guest store holds %d outbox rows", len(rows))
	}
}

// TestRecordUsageAttributesProfile pins §6.5: auxiliary usage (subagent, /btw,
// vision) is written to the home's own ledger with its profile name.
func TestRecordUsageAttributesProfile(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	r := NewRouter(RouterConfig{Resources: Resources{
		Name:   "guest",
		Store:  st,
		Config: config.DefaultConfig(),
	}})
	r.recordUsage(&r.primary, "subagent", "sess-g", "mock", "gpt-4o", llm.Usage{InputTokens: 10, OutputTokens: 5})
	primary := Resources{Store: st, Config: config.DefaultConfig()}
	r.recordUsage(&primary, "btw", "sess-p", "mock", "gpt-4o", llm.Usage{InputTokens: 3, OutputTokens: 1})
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT profile, source FROM usage_ledger ORDER BY id`)
	if err != nil {
		t.Fatalf("query ledger: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var got [][2]string
	for rows.Next() {
		var profile, source string
		if err := rows.Scan(&profile, &source); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, [2]string{profile, source})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ledger rows = %v", got)
	}
	if got[0] != [2]string{"guest", "subagent"} {
		t.Fatalf("first row = %v, want guest/subagent", got[0])
	}
	if got[1] != [2]string{primaryProfileName, "btw"} {
		t.Fatalf("second row = %v, want default/btw", got[1])
	}
}

// TestOutboxWritesGoToDeliveryStore pins §6.3: outbox rows are written to the
// delivery store, never to a profile's resources store.
func TestOutboxWritesGoToDeliveryStore(t *testing.T) {
	profileStore, err := store.Open(filepath.Join(t.TempDir(), "profile.db"))
	if err != nil {
		t.Fatalf("open profile store: %v", err)
	}
	t.Cleanup(func() { _ = profileStore.Close() })
	deliveryStore, err := store.Open(filepath.Join(t.TempDir(), "delivery.db"))
	if err != nil {
		t.Fatalf("open delivery store: %v", err)
	}
	t.Cleanup(func() { _ = deliveryStore.Close() })

	r := NewRouter(RouterConfig{
		Resources:     Resources{Config: config.DefaultConfig(), Store: profileStore},
		DeliveryStore: deliveryStore,
	})
	ctx := context.Background()
	if _, err := r.enqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  newOutboxKey(store.OutboxKindDeliver),
		Platform: "discord",
		ChatID:   "chan-outbox",
		Kind:     store.OutboxKindDeliver,
		Body:     "hello",
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	rows, err := deliveryStore.OutboxEntriesForChat(ctx, "discord", "chan-outbox")
	if err != nil || len(rows) != 1 {
		t.Fatalf("delivery store rows = %d, %v", len(rows), err)
	}
	profileRows, err := profileStore.OutboxEntriesForChat(ctx, "discord", "chan-outbox")
	if err != nil {
		t.Fatalf("profile outbox listing: %v", err)
	}
	if len(profileRows) != 0 {
		t.Fatalf("profile store received %d outbox rows", len(profileRows))
	}
}
