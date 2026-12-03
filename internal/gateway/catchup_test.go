package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// catchUpTestREST serves the newest page of channel messages, like Discord's
// GET /channels/{id}/messages without before/after. Messages are stored newest
// first, matching the API.
type catchUpTestREST struct {
	rest.Rest
	msgs    []discord.Message
	err     error
	guild   bool // serve the chat as a guild text channel instead of a DM
	started chan<- struct{}
	release <-chan struct{}
}

// GetChannel answers the channel-type lookup catch-up performs to tell a DM
// from a guild channel: REST message lists carry no guild_id.
func (f *catchUpTestREST) GetChannel(channelID snowflake.ID, _ ...rest.RequestOpt) (discord.Channel, error) {
	kind := discord.ChannelTypeDM
	if f.guild {
		kind = discord.ChannelTypeGuildText
	}
	var raw discord.UnmarshalChannel
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%s","type":%d}`, channelID, kind)), &raw); err != nil {
		return nil, err
	}
	return raw.Channel, nil
}

func (f *catchUpTestREST) GetMessages(_ snowflake.ID, _, _, _ snowflake.ID, limit int, _ ...rest.RequestOpt) ([]discord.Message, error) {
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.release != nil {
		<-f.release
	}
	if f.err != nil {
		return nil, f.err
	}
	if limit > len(f.msgs) {
		limit = len(f.msgs)
	}
	return append([]discord.Message(nil), f.msgs[:limit]...), nil
}

// catchUpTestMsg builds one fetched message.
func catchUpTestMsg(id int64, userID int64, isBot bool, text string, at time.Time) discord.Message {
	return discord.Message{
		ID:        snowflake.ID(id),
		Author:    discord.User{ID: snowflake.ID(userID), Username: "alice", Bot: isBot},
		Content:   text,
		CreatedAt: at,
	}
}

// newCatchUpTestAdapter wires an adapter to a real in-memory cursor store and
// a fake REST client, collecting dispatched texts.
func newCatchUpTestAdapter(t *testing.T, cfg config.DiscordConfig, fake *catchUpTestREST) (*DiscordAdapter, *store.Store, func() []string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := NewDiscordAdapter(cfg, "token")
	a.botUserID = "999"
	a.started = true
	a.runCtx = ctx
	a.dc = &bot.Client{Rest: fake}
	a.SetInboundCursorStore(st)

	var mu sync.Mutex
	var got []string
	a.onMessage = func(_ context.Context, m IncomingMessage) {
		mu.Lock()
		got = append(got, m.Text)
		mu.Unlock()
	}
	texts := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
	return a, st, texts
}

// TestDiscordCatchUpReplaysMissedMessages pins the core catch-up contract: on
// Ready the adapter fetches the chat's newest page, replays the messages after
// the stored cursor in send order, skips the bot's own messages and denied
// senders, and advances the cursor past the whole page so nothing is fetched
// twice.
func TestDiscordCatchUpReplaysMissedMessages(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fake := &catchUpTestREST{msgs: []discord.Message{ // newest first, as Discord returns them
		catchUpTestMsg(105, 999, true, "bot reply", now),
		catchUpTestMsg(104, 42, false, "four", now),
		catchUpTestMsg(103, 42, false, "three", now),
		catchUpTestMsg(102, 7, false, "stranger", now),
		catchUpTestMsg(101, 42, false, "one", now),
		catchUpTestMsg(100, 42, false, "seen already", now),
		catchUpTestMsg(99, 42, false, "older than cursor", now),
	}}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}

	a.beginCatchUp(ctx)
	a.wg.Wait()

	want := []string{"one", "three", "four"}
	got := texts()
	if len(got) != len(want) {
		t.Fatalf("dispatched %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dispatched %v, want %v", got, want)
		}
	}
	if cur, err := st.InboundCursor(ctx, "discord", "7777"); err != nil || cur != "105" {
		t.Fatalf("cursor = %q, %v; want 105 (past the whole fetched page)", cur, err)
	}
}

// TestDiscordCatchUpRunsBeforeLiveMessages pins the queue reservation: a live
// event that duplicates a replayed message is dropped by the cursor, and a
// genuinely new live message dispatches only after the replay, in order.
func TestDiscordCatchUpRunsBeforeLiveMessages(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	fake := &catchUpTestREST{
		msgs:    []discord.Message{catchUpTestMsg(101, 42, false, "one", now)},
		started: started,
		release: release,
	}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}

	a.beginCatchUp(ctx)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("catch-up never started its fetch")
	}
	// 101 is also what the replay is about to deliver; 102 arrived for real
	// after it. Both take queue tickets behind the reserved gate.
	a.onMessageCreate(discordEvent(101, 7777, 42, "one"))
	a.onMessageCreate(discordEvent(102, 7777, 42, "two"))
	close(release)
	a.wg.Wait()

	want := []string{"one", "two"}
	got := texts()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("dispatched %v, want %v (replay first, duplicate dropped)", got, want)
	}
	if cur, err := st.InboundCursor(ctx, "discord", "7777"); err != nil || cur != "102" {
		t.Fatalf("cursor = %q, %v; want 102", cur, err)
	}
}

// TestDiscordCatchUpSkipsAgedMessages pins the absence bound: a missed
// message older than the catch-up window is not answered, but the cursor
// still advances past it so it is never fetched again.
func TestDiscordCatchUpSkipsAgedMessages(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fake := &catchUpTestREST{msgs: []discord.Message{ // newest first
		catchUpTestMsg(102, 42, false, "recent", now),
		catchUpTestMsg(101, 42, false, "stale", now.Add(-catchUpMaxAge-time.Hour)),
	}}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}

	a.beginCatchUp(ctx)
	a.wg.Wait()

	if got := texts(); len(got) != 1 || got[0] != "recent" {
		t.Fatalf("dispatched %v, want [recent]", got)
	}
	if cur, err := st.InboundCursor(ctx, "discord", "7777"); err != nil || cur != "102" {
		t.Fatalf("cursor = %q, %v; want 102", cur, err)
	}
}

// TestDiscordCatchUpGuildChannelsRequireAnAddress pins the guild gate during a
// replay: a missed guild message that never addressed the bot is dropped while
// an addressed one is answered. REST message lists carry no guild_id, so the
// DM/guild split must come from the channel lookup.
func TestDiscordCatchUpGuildChannelsRequireAnAddress(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fake := &catchUpTestREST{guild: true, msgs: []discord.Message{ // newest first
		catchUpTestMsg(103, 42, false, "<@999> addressed", now),
		catchUpTestMsg(102, 42, false, "not addressed", now),
		catchUpTestMsg(101, 42, false, "also not addressed", now.Add(-time.Minute)),
	}}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}

	a.beginCatchUp(ctx)
	a.wg.Wait()

	if got := texts(); len(got) != 1 || got[0] != "addressed" {
		t.Fatalf("dispatched %v, want [addressed]", got)
	}
}

// TestDiscordCatchUpSkipsStaleGuildMessages pins the guild grace window: in a
// live channel an old backlog is not answered, while the same age in a DM
// still is.
func TestDiscordCatchUpSkipsStaleGuildMessages(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	stale := now.Add(-catchUpGuildMaxAge - time.Minute)

	fake := &catchUpTestREST{guild: true, msgs: []discord.Message{
		catchUpTestMsg(102, 42, false, "<@999> recent guild", now),
		catchUpTestMsg(101, 42, false, "<@999> stale guild", stale),
	}}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}
	a.beginCatchUp(ctx)
	a.wg.Wait()
	if got := texts(); len(got) != 1 || got[0] != "recent guild" {
		t.Fatalf("guild dispatched %v, want [recent guild]", got)
	}

	dm := &catchUpTestREST{msgs: []discord.Message{
		catchUpTestMsg(102, 42, false, "stale dm", stale),
	}}
	b, dst, dtexts := newCatchUpTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, dm)
	if err := dst.SetInboundCursor(ctx, "discord", "8888", "100"); err != nil {
		t.Fatalf("seed dm cursor: %v", err)
	}
	if err := b.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}
	b.beginCatchUp(ctx)
	b.wg.Wait()
	if got := dtexts(); len(got) != 1 || got[0] != "stale dm" {
		t.Fatalf("dm dispatched %v, want [stale dm]", got)
	}
}

// TestDiscordCatchUpDisabled pins the escape hatch: catch_up: false leaves
// the adapter inert even with a cursor store configured.
func TestDiscordCatchUpDisabled(t *testing.T) {
	ctx := context.Background()
	off := false
	fake := &catchUpTestREST{msgs: []discord.Message{
		catchUpTestMsg(101, 42, false, "one", time.Now()),
	}}
	a, st, texts := newCatchUpTestAdapter(t, config.DiscordConfig{
		AllowedUserIDs: []string{"42"},
		CatchUp:        &off,
	}, fake)
	if err := st.SetInboundCursor(ctx, "discord", "7777", "100"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	if err := a.loadCursors(ctx); err != nil {
		t.Fatalf("loadCursors: %v", err)
	}

	a.beginCatchUp(ctx)
	a.wg.Wait()

	if got := texts(); len(got) != 0 {
		t.Fatalf("dispatched %v with catch-up disabled", got)
	}
	if cur, err := st.InboundCursor(ctx, "discord", "7777"); err != nil || cur != "100" {
		t.Fatalf("cursor = %q, %v; want 100 (untouched)", cur, err)
	}
}
