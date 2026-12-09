package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// fakeDiscordREST serves channel messages for PurgeHistory tests. Messages are
// stored newest first, matching the Discord API.
type fakeDiscordREST struct {
	rest.Rest
	msgs      []discord.Message
	bulk      [][]snowflake.ID
	singles   []snowflake.ID
	attempts  int
	gone      map[snowflake.ID]bool
	failIDs   map[snowflake.ID]error
	bulkErr   error
	singleErr error
	fetchErr  error
}

func (f *fakeDiscordREST) GetMessages(_ snowflake.ID, _, before, _ snowflake.ID, limit int, _ ...rest.RequestOpt) ([]discord.Message, error) {
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	out := make([]discord.Message, 0, limit)
	for _, m := range f.msgs {
		if before != 0 && m.ID >= before {
			continue
		}
		out = append(out, m)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeDiscordREST) BulkDeleteMessages(_ snowflake.ID, ids []snowflake.ID, _ ...rest.RequestOpt) error {
	if f.bulkErr != nil {
		return f.bulkErr
	}
	f.bulk = append(f.bulk, append([]snowflake.ID(nil), ids...))
	return nil
}

func (f *fakeDiscordREST) DeleteMessage(_ snowflake.ID, id snowflake.ID, _ ...rest.RequestOpt) error {
	f.attempts++
	if err := f.failIDs[id]; err != nil {
		return err
	}
	if f.gone[id] {
		return &rest.Error{Code: rest.JSONErrorCodeUnknownMessage, Message: "Unknown Message"}
	}
	if f.singleErr != nil {
		return f.singleErr
	}
	f.singles = append(f.singles, id)
	return nil
}

func newPurgeTestAdapter(fake *fakeDiscordREST) (*DiscordAdapter, Target) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "test-token")
	a.dc = &bot.Client{Rest: fake}
	return a, Target{Platform: "discord", ChatID: snowflake.ID(42).String()}
}

// purgeTestMessages builds count messages one minute apart going backwards
// from now, followed by older messages past Discord's bulk-delete window.
func purgeTestMessages(now time.Time, recent, expired int) []discord.Message {
	msgs := make([]discord.Message, 0, recent+expired)
	for i := 0; i < recent; i++ {
		msgs = append(msgs, discord.Message{
			ID:        snowflake.ID(100000 - i),
			CreatedAt: now.Add(-time.Duration(i) * time.Minute),
		})
	}
	for i := 0; i < expired; i++ {
		msgs = append(msgs, discord.Message{
			ID:        snowflake.ID(90000 - i),
			CreatedAt: now.Add(-discordBulkDeleteWindow - time.Duration(i+1)*time.Minute),
		})
	}
	return msgs
}

// flattenIDs joins bulk-deleted chunks for assertions.
func flattenIDs(chunks [][]snowflake.ID) []snowflake.ID {
	var out []snowflake.ID
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	return out
}

func TestDiscordPurgeHistoryDeletesRecentMessages(t *testing.T) {
	now := time.Now()
	fake := &fakeDiscordREST{msgs: purgeTestMessages(now, 150, 5)}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, "", 1000)
	if err != nil {
		t.Fatalf("PurgeHistory: %v", err)
	}
	if deleted != 150 || capped {
		t.Fatalf("deleted=%d capped=%v, want 150/false", deleted, capped)
	}
	ids := flattenIDs(fake.bulk)
	if len(ids) != 150 {
		t.Fatalf("bulk-deleted %d ids, want 150: %v", len(ids), ids)
	}
	for _, id := range ids {
		if id < 90001 { // the expired block starts below 90001
			t.Fatalf("deleted an out-of-window message %d", id)
		}
	}
	if len(fake.singles) != 0 {
		t.Fatalf("single deletes = %v, want none", fake.singles)
	}
}

func TestDiscordPurgeHistoryRespectsLimit(t *testing.T) {
	now := time.Now()
	fake := &fakeDiscordREST{msgs: purgeTestMessages(now, 150, 0)}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, "", 120)
	if err != nil {
		t.Fatalf("PurgeHistory: %v", err)
	}
	if deleted != 120 || !capped {
		t.Fatalf("deleted=%d capped=%v, want 120/true", deleted, capped)
	}
	if got := len(flattenIDs(fake.bulk)); got != 120 {
		t.Fatalf("bulk-deleted %d ids, want 120", got)
	}
	if len(fake.singles) != 0 {
		t.Fatalf("single deletes = %v, want none", fake.singles)
	}
}

func TestDiscordPurgeHistoryFallsBackToSingleDeletes(t *testing.T) {
	fake := &fakeDiscordREST{
		msgs:    purgeTestMessages(time.Now(), 3, 0),
		bulkErr: errors.New("bulk refused"),
	}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, "", 100)
	if err != nil {
		t.Fatalf("PurgeHistory: %v", err)
	}
	if deleted != 3 || capped {
		t.Fatalf("deleted=%d capped=%v, want 3/false", deleted, capped)
	}
	if len(fake.singles) != 3 {
		t.Fatalf("single deletes = %v, want 3", fake.singles)
	}
}

func TestDiscordPurgeHistoryFailureIsReported(t *testing.T) {
	fake := &fakeDiscordREST{
		msgs:      purgeTestMessages(time.Now(), 3, 0),
		bulkErr:   errors.New("bulk refused"),
		singleErr: errors.New("forbidden"),
	}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, _, err := adapter.PurgeHistory(context.Background(), target, "", 100)
	if err == nil || deleted != 0 {
		t.Fatalf("PurgeHistory = %d, %v; want 0 and an error", deleted, err)
	}

	fetch := &fakeDiscordREST{fetchErr: errors.New("missing permission")}
	adapter, target = newPurgeTestAdapter(fetch)
	if _, _, err := adapter.PurgeHistory(context.Background(), target, "", 100); err == nil {
		t.Fatal("fetch failure was not reported")
	}
}

// TestDiscordPurgeHistoryLeavesConfirmMessage pins the beforeID cursor: the
// message that triggered the clear and anything newer survive, so a turn that
// starts during the purge is never deleted.
func TestDiscordPurgeHistoryLeavesConfirmMessage(t *testing.T) {
	fake := &fakeDiscordREST{msgs: purgeTestMessages(time.Now(), 5, 0)}
	adapter, target := newPurgeTestAdapter(fake)

	confirmID := snowflake.ID(100000) // the newest message in the fixture
	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, confirmID.String(), 100)
	if err != nil {
		t.Fatalf("PurgeHistory: %v", err)
	}
	if deleted != 4 || capped {
		t.Fatalf("deleted=%d capped=%v, want 4/false", deleted, capped)
	}
	for _, id := range flattenIDs(fake.bulk) {
		if id == confirmID {
			t.Fatal("the confirm message was deleted")
		}
	}
}

// TestDiscordPurgeHistoryToleratesAlreadyDeleted pins the 404 tolerance: a
// message someone else deleted between the fetch and the delete no longer
// strands the rest of the chunk.
func TestDiscordPurgeHistoryToleratesAlreadyDeleted(t *testing.T) {
	fake := &fakeDiscordREST{
		msgs:    purgeTestMessages(time.Now(), 4, 0),
		bulkErr: errors.New("bulk refused"),
		gone:    map[snowflake.ID]bool{99998: true}, // one mid-chunk id vanished
	}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, "", 100)
	if err != nil {
		t.Fatalf("PurgeHistory: %v", err)
	}
	if deleted != 4 || capped {
		t.Fatalf("deleted=%d capped=%v, want 4/false", deleted, capped)
	}
	if len(fake.singles) != 3 {
		t.Fatalf("single deletes = %v, want the other 3", fake.singles)
	}
}

// TestDiscordPurgeHistorySkipsAnUndeletableMessage pins the skip behavior: a
// single stubborn message (e.g. a system notice) no longer strands the rest
// of the purge — later messages are still deleted, the count covers what went
// through, and the error names how many were skipped.
func TestDiscordPurgeHistorySkipsAnUndeletableMessage(t *testing.T) {
	fake := &fakeDiscordREST{
		msgs:    purgeTestMessages(time.Now(), 4, 0),
		bulkErr: errors.New("bulk refused"),
		failIDs: map[snowflake.ID]error{99999: errors.New("cannot delete system message")},
	}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, capped, err := adapter.PurgeHistory(context.Background(), target, "", 100)
	if err == nil || deleted != 3 || capped {
		t.Fatalf("PurgeHistory = %d/%v, %v; want 3 deleted and an error", deleted, capped, err)
	}
	if !strings.Contains(err.Error(), "1 message(s) could not be deleted") {
		t.Fatalf("error = %v", err)
	}
	if len(fake.singles) != 3 {
		t.Fatalf("single deletes = %v, want the other 3", fake.singles)
	}
}

// TestDiscordPurgeHistoryStopsOnChannelWideFailure pins the futile-error
// guard: when the bot lacks permission, the purge stops after the first
// failed single delete instead of retrying every remaining id.
func TestDiscordPurgeHistoryStopsOnChannelWideFailure(t *testing.T) {
	fake := &fakeDiscordREST{
		msgs:      purgeTestMessages(time.Now(), 4, 0),
		bulkErr:   errors.New("bulk refused"),
		singleErr: &rest.Error{Code: rest.JSONErrorCodeLackPermissionsToPerformAction, Message: "Missing Permissions"},
	}
	adapter, target := newPurgeTestAdapter(fake)

	deleted, _, err := adapter.PurgeHistory(context.Background(), target, "", 100)
	if err == nil || deleted != 0 {
		t.Fatalf("PurgeHistory = %d, %v; want 0 and an error", deleted, err)
	}
	if fake.attempts != 1 {
		t.Fatalf("single-delete attempts = %d, want 1", fake.attempts)
	}
}
