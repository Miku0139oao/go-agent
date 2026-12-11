package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFindLatestSessionByExternalChatPrefix(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	create := func(source, ext string, updated time.Time) *Session {
		t.Helper()
		sess := &Session{Source: source, ExternalChatID: ext, Provider: "fake", Model: "fake-model"}
		if err := s.CreateSession(ctx, sess); err != nil {
			t.Fatalf("CreateSession(%q): %v", ext, err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, updated, sess.ID); err != nil {
			t.Fatalf("set updated_at: %v", err)
		}
		return sess
	}

	base := time.Now().UTC().Add(-time.Hour)
	prefix := "webui|u_abc|"
	older := create("mcp", "webui|u_abc|conv-1", base)
	newer := create("mcp", "webui|u_abc|conv-2", base.Add(time.Minute))
	// Same source but outside the prefix: a longer guest id, and a different
	// source whose external ids look the same.
	create("mcp", "webui|u_abcd|conv-3", base.Add(2*time.Minute))
	create("discord", "webui|u_abc|conv-4", base.Add(3*time.Minute))
	create("mcp", "webui|u_xyz|conv-5", base.Add(4*time.Minute))

	got, err := s.FindLatestSessionByExternalChatPrefix(ctx, "mcp", prefix)
	if err != nil {
		t.Fatalf("FindLatestSessionByExternalChatPrefix: %v", err)
	}
	if got.ID != newer.ID {
		t.Fatalf("latest = %q, want %q", got.ExternalChatID, newer.ExternalChatID)
	}

	// Recency is updated_at, not creation order.
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, base.Add(5*time.Minute), older.ID); err != nil {
		t.Fatalf("touch older: %v", err)
	}
	got, err = s.FindLatestSessionByExternalChatPrefix(ctx, "mcp", prefix)
	if err != nil {
		t.Fatalf("FindLatestSessionByExternalChatPrefix after touch: %v", err)
	}
	if got.ID != older.ID {
		t.Fatalf("latest after touch = %q, want %q", got.ExternalChatID, older.ExternalChatID)
	}

	// Archived sessions must not be resumed when no explicit conversation id is passed.
	if _, err := s.ArchiveSession(ctx, older.ID, base.Add(6*time.Minute)); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	got, err = s.FindLatestSessionByExternalChatPrefix(ctx, "mcp", prefix)
	if err != nil || got.ID != newer.ID {
		t.Fatalf("after archive latest = (%+v, %v), want %q", got, err, newer.ID)
	}

	if _, err := s.FindLatestSessionByExternalChatPrefix(ctx, "mcp", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty prefix error = %v, want ErrNotFound", err)
	}
	if _, err := s.FindLatestSessionByExternalChatPrefix(ctx, "mcp", "nobody|"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown prefix error = %v, want ErrNotFound", err)
	}
}

func TestPrefixUpperBound(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"webui|u_abc|", "webui|u_abc}"},
		{"a", "b"},
		{"ab\x7f", "ac"},
		{"\x7f\x7f", "\x7f\x7f\x7f"},
	} {
		if got := prefixUpperBound(tc.in); got != tc.want {
			t.Fatalf("prefixUpperBound(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
