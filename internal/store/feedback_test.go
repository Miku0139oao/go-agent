package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestGatewayFeedbackLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Created two hours ago so the stats window can tell created_at and
	// rated_at apart: `since = now-1h` must count this row only because it is
	// rated now, never because of its creation time.
	row := GatewayFeedback{
		ShortID:   "ab12cd34ef56a78b",
		Platform:  "discord",
		ChatID:    "chan-1",
		UserID:    "user-1",
		SessionID: "sess-1",
		Question:  "青龍可以解這關嗎？",
		TurnMS:    4231,
		CreatedAt: now.Add(-2 * time.Hour),
	}
	if inserted, err := s.InsertGatewayFeedback(ctx, row); err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}

	got, err := s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Rating != 0 || !got.RatedAt.IsZero() {
		t.Fatalf("fresh row rating = %d ratedAt = %v, want unrated", got.Rating, got.RatedAt)
	}
	if got.Platform != "discord" || got.ChatID != "chan-1" || got.UserID != "user-1" ||
		got.SessionID != "sess-1" || got.TurnMS != 4231 || got.Question != row.Question {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	up, down, err := s.GatewayFeedbackStats(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if up != 0 || down != 0 {
		t.Fatalf("unrated stats = %d/%d, want 0/0", up, down)
	}

	// Scoping: another user, chat or platform can never rate this row.
	if _, err := s.RateGatewayFeedback(ctx, row.ShortID, "discord", "chan-1", "user-2", 1, ""); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("foreign user rate err = %v, want ErrGatewayFeedbackNotFound", err)
	}
	if _, err := s.RateGatewayFeedback(ctx, row.ShortID, "discord", "chan-2", "user-1", 1, ""); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("foreign chat rate err = %v, want ErrGatewayFeedbackNotFound", err)
	}
	if _, err := s.RateGatewayFeedback(ctx, row.ShortID, "whatsapp", "chan-1", "user-1", 1, ""); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("foreign platform rate err = %v, want ErrGatewayFeedbackNotFound", err)
	}

	rated, err := s.RateGatewayFeedback(ctx, row.ShortID, "discord", "chan-1", "user-1", 1, "")
	if err != nil {
		t.Fatalf("rate up: %v", err)
	}
	if rated.Rating != 1 || rated.RatedAt.IsZero() || rated.RatingSeq != 1 {
		t.Fatalf("rated row = %+v, want rating 1, rated_at and rating_seq 1", rated)
	}

	// The window is rated_at: the row was created outside `since`, so a
	// created_at predicate would report 0 here.
	up, down, err = s.GatewayFeedbackStats(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("stats after up: %v", err)
	}
	if up != 1 || down != 0 {
		t.Fatalf("stats after up = %d/%d, want 1/0 (window must use rated_at)", up, down)
	}
	if up, down, err = s.GatewayFeedbackStats(ctx, now.Add(time.Hour)); err != nil || up != 0 || down != 0 {
		t.Fatalf("future-window stats = %d/%d err=%v, want 0/0", up, down, err)
	}

	// A successful forward stamps forwarded_at for this rating generation.
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, rated.RatingSeq, ""); err != nil || !ok {
		t.Fatalf("mark ok: updated=%v err=%v", ok, err)
	}
	got, err = s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || got.ForwardedAt.IsZero() || got.ForwardError != "" {
		t.Fatalf("after ok forward: %+v err=%v", got, err)
	}

	// Regrading resets the forward bookkeeping: the new rating has not been
	// forwarded yet, so neither the old forwarded_at nor an old error survive.
	regraded, err := s.RateGatewayFeedback(ctx, row.ShortID, "discord", "chan-1", "user-1", -1, "wrong")
	if err != nil {
		t.Fatalf("regrade: %v", err)
	}
	if regraded.Rating != -1 || regraded.Reason != "wrong" || regraded.RatingSeq != 2 {
		t.Fatalf("regraded row = %+v, want rating -1 reason wrong with seq 2", regraded)
	}
	if !regraded.ForwardedAt.IsZero() || regraded.ForwardError != "" {
		t.Fatalf("regrade kept forward bookkeeping: %+v", regraded)
	}

	// An outcome from the superseded generation must not stamp the row: the
	// rating it belongs to is no longer current.
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, rated.RatingSeq, ""); err != nil || ok {
		t.Fatalf("stale-generation mark: updated=%v err=%v, want false/nil", ok, err)
	}
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, rated.RatingSeq, "stale failure"); err != nil || ok {
		t.Fatalf("stale-generation error mark: updated=%v err=%v, want false/nil", ok, err)
	}
	got, err = s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || !got.ForwardedAt.IsZero() || got.ForwardError != "" {
		t.Fatalf("stale mark changed the row: %+v err=%v", got, err)
	}
	up, down, err = s.GatewayFeedbackStats(ctx, now.Add(-time.Hour))
	if err != nil || up != 0 || down != 1 {
		t.Fatalf("stats after regrade = %d/%d err=%v, want 0/1", up, down, err)
	}

	// A failed forward records the error and clears forwarded_at: the current
	// rating has not reached tos-mcpd.
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, regraded.RatingSeq, "tos returned 502"); err != nil || !ok {
		t.Fatalf("mark error: updated=%v err=%v", ok, err)
	}
	got, err = s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || got.ForwardError != "tos returned 502" || !got.ForwardedAt.IsZero() {
		t.Fatalf("after failed forward: %+v err=%v", got, err)
	}
	// A later successful retry clears the error and stamps forwarded_at.
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, regraded.RatingSeq, ""); err != nil || !ok {
		t.Fatalf("mark ok 2: updated=%v err=%v", ok, err)
	}
	got, err = s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || got.ForwardError != "" || got.ForwardedAt.IsZero() {
		t.Fatalf("after retried forward: %+v err=%v", got, err)
	}
	// A later failure on the same generation clears forwarded_at again — this
	// pins the error branch itself, with no regrade in between to do the
	// clearing for it.
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, regraded.RatingSeq, "late failure"); err != nil || !ok {
		t.Fatalf("late error mark: updated=%v err=%v", ok, err)
	}
	got, err = s.GatewayFeedbackByID(ctx, row.ShortID)
	if err != nil || got.ForwardError != "late failure" || !got.ForwardedAt.IsZero() {
		t.Fatalf("error branch kept forwarded_at: %+v err=%v", got, err)
	}

	// The failure counter backs the /admin status line: one rated row with a
	// recorded error in the window, zero outside it.
	if failed, err := s.GatewayFeedbackForwardFailures(ctx, now.Add(-time.Hour)); err != nil || failed != 1 {
		t.Fatalf("forward failures = %d err=%v, want 1", failed, err)
	}
	if failed, err := s.GatewayFeedbackForwardFailures(ctx, now.Add(time.Hour)); err != nil || failed != 0 {
		t.Fatalf("future-window forward failures = %d err=%v, want 0", failed, err)
	}
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, row.ShortID, regraded.RatingSeq, ""); err != nil || !ok {
		t.Fatalf("mark ok 3: updated=%v err=%v", ok, err)
	}
	if failed, err := s.GatewayFeedbackForwardFailures(ctx, now.Add(-time.Hour)); err != nil || failed != 0 {
		t.Fatalf("forward failures after success = %d err=%v, want 0", failed, err)
	}

	if _, err := s.GatewayFeedbackByID(ctx, "missing"); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("missing get err = %v, want ErrGatewayFeedbackNotFound", err)
	}
}

func TestPruneGatewayFeedback(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, f := range []GatewayFeedback{
		{ShortID: "old", Platform: "discord", ChatID: "c", UserID: "u", CreatedAt: now.Add(-31 * 24 * time.Hour)},
		{ShortID: "recent", Platform: "discord", ChatID: "c", UserID: "u", CreatedAt: now.Add(-time.Hour)},
	} {
		if _, err := s.InsertGatewayFeedback(ctx, f); err != nil {
			t.Fatalf("insert %s: %v", f.ShortID, err)
		}
	}
	n, err := s.PruneGatewayFeedback(ctx, now.Add(-30*24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("prune = %d err=%v, want 1", n, err)
	}
	if _, err := s.GatewayFeedbackByID(ctx, "old"); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("old row survived prune: %v", err)
	}
	if _, err := s.GatewayFeedbackByID(ctx, "recent"); err != nil {
		t.Fatalf("recent row pruned: %v", err)
	}
	// Pruning again is a no-op.
	if n, err := s.PruneGatewayFeedback(ctx, now.Add(-30*24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("second prune = %d err=%v, want 0", n, err)
	}
}

func TestGatewayFeedbackValidationAndIdempotence(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.InsertGatewayFeedback(ctx, GatewayFeedback{Platform: "discord", ChatID: "c", UserID: "u"}); err == nil {
		t.Fatal("insert without short id should fail")
	}
	if _, err := s.InsertGatewayFeedback(ctx, GatewayFeedback{ShortID: "aa", Platform: "discord", ChatID: "", UserID: "u"}); err == nil {
		t.Fatal("insert without chat should fail")
	}
	if _, err := s.RateGatewayFeedback(ctx, "aa", "discord", "c", "u", 0, ""); err == nil {
		t.Fatal("rating 0 should be rejected")
	}

	// A padded short id is stored trimmed, so every lookup reaches the row.
	row := GatewayFeedback{ShortID: "  ab  ", Platform: "discord", ChatID: "c", UserID: "u"}
	inserted, err := s.InsertGatewayFeedback(ctx, row)
	if err != nil || !inserted {
		t.Fatalf("insert padded: inserted=%v err=%v", inserted, err)
	}
	if _, err := s.GatewayFeedbackByID(ctx, "ab"); err != nil {
		t.Fatalf("lookup trimmed id: %v", err)
	}

	// Re-inserting the same short id reports inserted=false and keeps the
	// first row: callers must mint a fresh id instead of binding buttons to
	// an older turn.
	row.Question = "second"
	inserted, err = s.InsertGatewayFeedback(ctx, row)
	if err != nil {
		t.Fatalf("re-insert: %v", err)
	}
	if inserted {
		t.Fatal("duplicate short id reported inserted=true")
	}
	got, err := s.GatewayFeedbackByID(ctx, "ab")
	if err != nil || got.Question != "" {
		t.Fatalf("re-insert changed the row: %+v err=%v", got, err)
	}
}

// TestFeedbackSchemaAddsRatingSeq pins the lazy column migration: a
// gateway_feedback table created before rating_seq existed gains the column on
// first use, and insert/rate/mark all work against it afterwards.
func TestFeedbackSchemaAddsRatingSeq(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := Open(path)
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	if _, err := seed.db.ExecContext(ctx, `CREATE TABLE gateway_feedback (
		short_id      TEXT PRIMARY KEY,
		platform      TEXT NOT NULL,
		chat_id       TEXT NOT NULL,
		user_id       TEXT NOT NULL,
		session_id    TEXT NOT NULL DEFAULT '',
		question      TEXT NOT NULL DEFAULT '',
		tools         TEXT NOT NULL DEFAULT '[]',
		turn_ms       INTEGER NOT NULL DEFAULT 0,
		rating        INTEGER NOT NULL DEFAULT 0,
		reason        TEXT NOT NULL DEFAULT '',
		created_at    DATETIME NOT NULL,
		rated_at      DATETIME,
		forwarded_at  DATETIME,
		forward_error TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatalf("seed legacy table: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed: %v", err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("reopen legacy: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.InsertGatewayFeedback(ctx, GatewayFeedback{
		ShortID: "legacy", Platform: "discord", ChatID: "c", UserID: "u",
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	rated, err := s.RateGatewayFeedback(ctx, "legacy", "discord", "c", "u", 1, "")
	if err != nil || rated.RatingSeq != 1 {
		t.Fatalf("rate legacy: %+v err=%v", rated, err)
	}
	if ok, err := s.MarkGatewayFeedbackForwarded(ctx, "legacy", rated.RatingSeq, ""); err != nil || !ok {
		t.Fatalf("mark legacy: updated=%v err=%v", ok, err)
	}
}

func TestDeleteGatewayFeedbackForChat(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	for _, f := range []GatewayFeedback{
		{ShortID: "one", Platform: "discord", ChatID: "chan-1", UserID: "u1"},
		{ShortID: "two", Platform: "discord", ChatID: "chan-2", UserID: "u1"},
	} {
		if _, err := s.InsertGatewayFeedback(ctx, f); err != nil {
			t.Fatalf("insert %s: %v", f.ShortID, err)
		}
	}

	n, err := s.DeleteGatewayFeedbackForChat(ctx, "discord", "chan-1")
	if err != nil || n != 1 {
		t.Fatalf("delete chat rows = %d err=%v, want 1", n, err)
	}
	if _, err := s.GatewayFeedbackByID(ctx, "one"); !errors.Is(err, ErrGatewayFeedbackNotFound) {
		t.Fatalf("chat row still readable: %v", err)
	}
	if _, err := s.GatewayFeedbackByID(ctx, "two"); err != nil {
		t.Fatalf("other chat row vanished: %v", err)
	}
	// A chat with no rows deletes nothing.
	if n, err := s.DeleteGatewayFeedbackForChat(ctx, "discord", "chan-none"); err != nil || n != 0 {
		t.Fatalf("empty chat = %d err=%v, want 0", n, err)
	}
	// An empty scope never matches (guards /clear calls with a missing id).
	if n, err := s.DeleteGatewayFeedbackForChat(ctx, "", ""); err != nil || n != 0 {
		t.Fatalf("empty scope = %d err=%v, want 0", n, err)
	}
}
