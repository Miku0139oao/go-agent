package mcpserve

import (
	"context"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// messageChars approximates the prompt cost of one stored message. It counts
// runes, not bytes, so a CJK conversation gets the same budget as a Latin
// one (the config documents MaxChars in characters).
func messageChars(m *store.Message) int {
	return utf8.RuneCountInString(m.Content) + utf8.RuneCountInString(m.ToolCallsJSON)
}

// nextUserIndex returns the index of the first user message at or after
// from, or len(msgs) when none exists.
func nextUserIndex(msgs []*store.Message, from int) int {
	for i := from; i < len(msgs); i++ {
		if msgs[i].Role == "user" {
			return i
		}
	}
	return len(msgs)
}

// trimHistory enforces the memory caps on one conversation before a new turn
// runs. It hides the oldest complete user turns (marking them compressed,
// which keeps them stored and searchable but out of the active window) until
// the window fits MaxMessages and MaxChars. The newest turn is always kept
// whole, even when it alone exceeds a cap.
func (s *Server) trimHistory(ctx context.Context, sessionID string) error {
	lim := s.deps.Memory
	if lim.MaxMessages <= 0 && lim.MaxChars <= 0 {
		return nil
	}
	msgs, err := s.deps.Store.GetActiveMessages(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		return nil
	}
	chars := 0
	for _, m := range msgs {
		chars += messageChars(m)
	}
	// over() evaluates the window that starts at cut: every message before
	// cut has been dropped from the active window.
	over := func(cut int) bool {
		return (lim.MaxMessages > 0 && len(msgs)-cut > lim.MaxMessages) ||
			(lim.MaxChars > 0 && chars > lim.MaxChars)
	}
	if !over(0) {
		return nil
	}
	cut := 0
	for over(cut) {
		next := nextUserIndex(msgs, cut+1)
		if next >= len(msgs) {
			// Only the newest turn is left; never trim inside a turn.
			break
		}
		for i := cut; i < next; i++ {
			chars -= messageChars(msgs[i])
		}
		cut = next
	}
	if cut == 0 {
		return nil
	}
	ids := make([]int64, 0, cut)
	for i := 0; i < cut; i++ {
		ids = append(ids, msgs[i].ID)
	}
	_, err = s.deps.Store.MarkMessagesCompressed(ctx, sessionID, ids)
	return err
}
