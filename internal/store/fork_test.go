package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// forkTestSource builds a source session titled "Parent" holding six messages
// where the middle pair is compressed into a summary (summary seq = 3).
func forkTestSource(t *testing.T, s *Store) (*Session, []*Message, *Message) {
	t.Helper()
	ctx := context.Background()
	sess := &Session{Source: "cli", Title: "Parent", Provider: "openai", Model: "gpt-4o"}
	if err := s.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	msgs := make([]*Message, 0, 6)
	roles := []string{"user", "assistant"}
	for i := 0; i < 6; i++ {
		msgs = append(msgs, mustAppend(t, s, sess.ID, roles[i%2], fmt.Sprintf("message %d body", i+1)))
	}
	summary, err := s.CompressMessages(ctx, sess.ID, []int64{msgs[2].ID, msgs[3].ID}, "distilled middle summary", 3)
	if err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}
	return sess, msgs, summary
}

func TestForkSessionCopiesAtSeq(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	source, _, _ := forkTestSource(t, s)
	sourceBefore, err := s.GetAllMessages(ctx, source.ID)
	if err != nil {
		t.Fatalf("GetAllMessages source: %v", err)
	}

	// All messages ordered by (seq, id): five originals plus the spliced
	// summary at seq 3.
	wantAll := len(sourceBefore)
	if wantAll != 7 {
		t.Fatalf("source messages = %d, want 7", wantAll)
	}

	cases := []struct {
		name      string
		atSeq     int
		wantCount int
	}{
		{"everything at 0", 0, 7},
		{"prefix at 2", 2, 2},
		{"cut on the summary seq", 3, 4},
		{"mid tail", 5, 6},
		{"past the end", 999, 7},
		{"negative means everything", -1, 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forked, err := s.ForkSession(ctx, source.ID, tc.atSeq)
			if err != nil {
				t.Fatalf("ForkSession(%d): %v", tc.atSeq, err)
			}
			if forked.ID == source.ID || forked.ID == "" {
				t.Fatalf("forked ID = %q, source = %q", forked.ID, source.ID)
			}
			if forked.ParentSessionID != source.ID {
				t.Fatalf("ParentSessionID = %q, want %q", forked.ParentSessionID, source.ID)
			}
			if forked.ExternalChatID != "" {
				t.Fatalf("ExternalChatID = %q, want empty", forked.ExternalChatID)
			}
			if forked.InputTokens != 0 || forked.OutputTokens != 0 || forked.CacheReadTokens != 0 {
				t.Fatalf("token counters not zeroed: %+v", forked)
			}
			if forked.Title != "Parent (fork)" {
				t.Fatalf("Title = %q", forked.Title)
			}
			if forked.Source != source.Source || forked.Provider != source.Provider || forked.Model != source.Model {
				t.Fatalf("metadata not inherited: %+v", forked)
			}

			copied, err := s.GetAllMessages(ctx, forked.ID)
			if err != nil {
				t.Fatalf("GetAllMessages fork: %v", err)
			}
			if len(copied) != tc.wantCount {
				t.Fatalf("copied %d messages, want %d", len(copied), tc.wantCount)
			}
			for i, msg := range copied {
				want := sourceBefore[i]
				if msg.Seq != want.Seq || msg.Role != want.Role || msg.Content != want.Content ||
					msg.IsCompressed != want.IsCompressed || msg.ToolCallsJSON != want.ToolCallsJSON ||
					msg.ToolCallID != want.ToolCallID || msg.ToolName != want.ToolName ||
					!msg.CreatedAt.Equal(want.CreatedAt) {
					t.Fatalf("message %d = %+v, want %+v", i, msg, want)
				}
			}

			// The source is untouched.
			sourceAfter, err := s.GetAllMessages(ctx, source.ID)
			if err != nil {
				t.Fatalf("GetAllMessages source after fork: %v", err)
			}
			if len(sourceAfter) != len(sourceBefore) {
				t.Fatalf("source message count changed: %d -> %d", len(sourceBefore), len(sourceAfter))
			}
			for i := range sourceAfter {
				if sourceAfter[i].ID != sourceBefore[i].ID || sourceAfter[i].Content != sourceBefore[i].Content ||
					sourceAfter[i].IsCompressed != sourceBefore[i].IsCompressed {
					t.Fatalf("source message %d changed: %+v -> %+v", i, sourceBefore[i], sourceAfter[i])
				}
			}
			got, err := s.GetSession(ctx, source.ID)
			if err != nil {
				t.Fatalf("GetSession source: %v", err)
			}
			if got.ParentSessionID != "" || got.Title != "Parent" {
				t.Fatalf("source session changed: %+v", got)
			}
		})
	}

	t.Run("repeated forks get distinct ids", func(t *testing.T) {
		a, err := s.ForkSession(ctx, source.ID, 0)
		if err != nil {
			t.Fatalf("first fork: %v", err)
		}
		b, err := s.ForkSession(ctx, source.ID, 0)
		if err != nil {
			t.Fatalf("second fork: %v", err)
		}
		if a.ID == b.ID {
			t.Fatalf("two forks share ID %q", a.ID)
		}
		if b.ParentSessionID != source.ID {
			t.Fatalf("b parent = %q", b.ParentSessionID)
		}
	})
}

// activeForkHistory returns the fork's active messages, failing the test when
// the history contains an orphaned tool call (an assistant tool_calls message
// without a following tool result for every call).
func activeForkHistory(t *testing.T, s *Store, sessionID string) []*Message {
	t.Helper()
	active, err := s.GetActiveMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	for i, msg := range active {
		ids, ok := toolCallIDs(msg.ToolCallsJSON)
		if msg.Role != "assistant" || !ok {
			continue
		}
		answered := map[string]bool{}
		for j := i + 1; j < len(active); j++ {
			if active[j].Role != "tool" {
				break
			}
			answered[active[j].ToolCallID] = true
		}
		for _, id := range ids {
			if !answered[id] {
				t.Fatalf("orphaned tool call %q in active history: %+v", id, active)
			}
		}
	}
	return active
}

func TestForkSessionToolCallBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	mustAppend(t, s, sess.ID, "user", "run a tool")
	toolCall := &Message{
		SessionID:     sess.ID,
		Role:          "assistant",
		Content:       "checking",
		ToolCallsJSON: `[{"id":"call-x","name":"terminal","arguments":"{}"}]`,
	}
	if err := s.AppendMessage(ctx, toolCall); err != nil {
		t.Fatalf("append tool call: %v", err)
	}
	toolResult := &Message{
		SessionID:  sess.ID,
		Role:       "tool",
		Content:    "tool output",
		ToolCallID: "call-x",
		ToolName:   "terminal",
	}
	if err := s.AppendMessage(ctx, toolResult); err != nil {
		t.Fatalf("append tool result: %v", err)
	}
	mustAppend(t, s, sess.ID, "assistant", "final answer")

	cases := []struct {
		name         string
		atSeq        int
		wantCount    int
		wantTailRole string
	}{
		{"cut before the tool call", 1, 1, "user"},
		{"cut on the tool call extends forward", 2, 3, "tool"},
		{"cut on the tool result", 3, 3, "tool"},
		{"cut on the final answer", 4, 4, "assistant"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forked, err := s.ForkSession(ctx, sess.ID, tc.atSeq)
			if err != nil {
				t.Fatalf("ForkSession(%d): %v", tc.atSeq, err)
			}
			active := activeForkHistory(t, s, forked.ID)
			if len(active) != tc.wantCount {
				t.Fatalf("active count = %d, want %d (%v)", len(active), tc.wantCount, messageSeqs(active))
			}
			if got := active[len(active)-1].Role; got != tc.wantTailRole {
				t.Fatalf("tail role = %q, want %q", got, tc.wantTailRole)
			}
			if tc.atSeq == 2 {
				// The tool result past the cut was copied with it.
				if active[2].Seq != toolResult.Seq || active[2].ToolCallID != "call-x" {
					t.Fatalf("extended tool result = %+v", active[2])
				}
			}
		})
	}

	t.Run("missing results drop the incomplete batch", func(t *testing.T) {
		broken := mustCreateSession(t, s, "cli")
		mustAppend(t, s, broken.ID, "user", "run two tools")
		partial := &Message{
			SessionID:     broken.ID,
			Role:          "assistant",
			Content:       "calling both",
			ToolCallsJSON: `[{"id":"call-a"},{"id":"call-b"}]`,
		}
		if err := s.AppendMessage(ctx, partial); err != nil {
			t.Fatalf("append partial tool call: %v", err)
		}
		if err := s.AppendMessage(ctx, &Message{
			SessionID: broken.ID, Role: "tool", Content: "only a", ToolCallID: "call-a", ToolName: "terminal",
		}); err != nil {
			t.Fatalf("append partial result: %v", err)
		}

		for _, atSeq := range []int{2, 3, 0} {
			forked, err := s.ForkSession(ctx, broken.ID, atSeq)
			if err != nil {
				t.Fatalf("ForkSession(%d): %v", atSeq, err)
			}
			all, err := s.GetAllMessages(ctx, forked.ID)
			if err != nil {
				t.Fatalf("GetAllMessages: %v", err)
			}
			if len(all) != 1 || all[0].Role != "user" {
				t.Fatalf("atSeq %d: copied %+v, want only the user message", atSeq, all)
			}
			active := activeForkHistory(t, s, forked.ID)
			if len(active) != 1 {
				t.Fatalf("atSeq %d: active = %+v", atSeq, active)
			}
		}
	})

	t.Run("complete batch copies whole", func(t *testing.T) {
		whole := mustCreateSession(t, s, "cli")
		mustAppend(t, s, whole.ID, "user", "ask")
		if err := s.AppendMessage(ctx, &Message{
			SessionID: whole.ID, Role: "assistant", Content: "calling",
			ToolCallsJSON: `[{"id":"call-a"},{"id":"call-b"}]`,
		}); err != nil {
			t.Fatalf("append call: %v", err)
		}
		for _, id := range []string{"call-a", "call-b"} {
			if err := s.AppendMessage(ctx, &Message{
				SessionID: whole.ID, Role: "tool", Content: "result " + id, ToolCallID: id, ToolName: "terminal",
			}); err != nil {
				t.Fatalf("append result %s: %v", id, err)
			}
		}
		// Cut between the two results: both must come along.
		forked, err := s.ForkSession(ctx, whole.ID, 3)
		if err != nil {
			t.Fatalf("ForkSession: %v", err)
		}
		active := activeForkHistory(t, s, forked.ID)
		if len(active) != 4 {
			t.Fatalf("active = %v", messageSeqs(active))
		}
	})
}

func TestForkSessionFTSAndSummary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	first := mustAppend(t, s, sess.ID, "user", "earlier question")
	second := mustAppend(t, s, sess.ID, "assistant", "earlier answer")
	if _, err := s.CompressMessages(ctx, sess.ID, []int64{first.ID, second.ID}, "the zeppelin index marker", 0); err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}
	mustAppend(t, s, sess.ID, "user", "follow-up")

	forked, err := s.ForkSession(ctx, sess.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}

	all, err := s.GetAllMessages(ctx, forked.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	sawSummary := false
	for _, m := range all {
		if m.Role == "summary" {
			sawSummary = true
			if m.Content != "the zeppelin index marker" || m.IsCompressed {
				t.Fatalf("summary = %+v", m)
			}
		}
	}
	if !sawSummary {
		t.Fatalf("summary not copied: %+v", all)
	}

	// The insert trigger indexed the copies; no manual rebuild.
	hits, err := s.SearchMessages(ctx, "zeppelin", "", 10)
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	found := false
	for _, hit := range hits {
		if hit.SessionID == forked.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("fork not searchable: %+v", hits)
	}
}

func TestForkSessionExternalChatCleared(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	source := &Session{
		Source: "discord", ExternalChatID: "chan-1",
		Title: "Discord chat", Provider: "openai", Model: "gpt-4o",
	}
	if err := s.CreateSession(ctx, source); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	mustAppend(t, s, source.ID, "user", "from discord")

	forked, err := s.ForkSession(ctx, source.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if forked.ExternalChatID != "" {
		t.Fatalf("fork kept external chat %q", forked.ExternalChatID)
	}
	if forked.Source != "discord" {
		t.Fatalf("fork source = %q, want discord", forked.Source)
	}
	found, err := s.FindLatestSessionByExternalChat(ctx, "discord", "chan-1")
	if err != nil {
		t.Fatalf("FindLatestSessionByExternalChat: %v", err)
	}
	if found.ID != source.ID {
		t.Fatalf("gateway lookup returned %s, want the source %s", found.ID, source.ID)
	}
}

func TestForkSessionErrorsAndEmpty(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, err := s.ForkSession(ctx, "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty source = %v, want ErrNotFound", err)
	}
	if _, err := s.ForkSession(ctx, "   ", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blank source = %v, want ErrNotFound", err)
	}
	if _, err := s.ForkSession(ctx, "missing", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing source = %v, want ErrNotFound", err)
	}

	empty := mustCreateSession(t, s, "cli")
	forked, err := s.ForkSession(ctx, empty.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession(empty): %v", err)
	}
	all, err := s.GetAllMessages(ctx, forked.ID)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("empty fork has %d messages", len(all))
	}
	if forked.Title != "fork" {
		t.Fatalf("untitled fork title = %q", forked.Title)
	}

	// forkTitle accumulates suffixes; no deduplication.
	if got := forkTitle("X (fork)"); got != "X (fork) (fork)" {
		t.Fatalf("forkTitle = %q", got)
	}
	if got := forkTitle("  "); got != "fork" {
		t.Fatalf("blank forkTitle = %q", got)
	}
}

func TestForkSessionCascade(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	source := mustCreateSession(t, s, "cli")
	mustAppend(t, s, source.ID, "user", "the zanzibar token")
	forked, err := s.ForkSession(ctx, source.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}

	if err := s.DeleteSession(ctx, source.ID); err != nil {
		t.Fatalf("DeleteSession source: %v", err)
	}
	// Deleting the parent does not cascade into the branch.
	all, err := s.GetAllMessages(ctx, forked.ID)
	if err != nil || len(all) != 1 || all[0].Content != "the zanzibar token" {
		t.Fatalf("fork after parent delete = %+v, %v", all, err)
	}
	hits, err := s.SearchMessages(ctx, "zanzibar", "", 10)
	if err != nil || len(hits) != 1 || hits[0].SessionID != forked.ID {
		t.Fatalf("search after parent delete = %+v, %v", hits, err)
	}
	if _, err := s.ForkSession(ctx, source.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forking the deleted source = %v, want ErrNotFound", err)
	}

	if err := s.DeleteSession(ctx, forked.ID); err != nil {
		t.Fatalf("DeleteSession fork: %v", err)
	}
	if all, err := s.GetAllMessages(ctx, forked.ID); err != nil || len(all) != 0 {
		t.Fatalf("fork messages after delete = %+v, %v", all, err)
	}
	if hits, err := s.SearchMessages(ctx, "zanzibar", "", 10); err != nil || len(hits) != 0 {
		t.Fatalf("search after fork delete = %+v, %v", hits, err)
	}
}

func TestForkTitle(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "fork"},
		{"   ", "fork"},
		{"Plan", "Plan (fork)"},
		{"  Plan  ", "Plan (fork)"},
		{"X (fork)", "X (fork) (fork)"},
	}
	for _, tc := range cases {
		if got := forkTitle(tc.in); got != tc.want {
			t.Errorf("forkTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
