package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/Miku0139oao/go-agent/internal/store"
)

// slashFork branches the active session at a message seq.
//
//	/fork        copy the whole conversation into a new session
//	/fork <seq>  copy the messages with seq <= <seq>
//
// The new session becomes the active runner; the source session is untouched.
// atSeq is a messages.seq value (an internal ordering key, not a turn number),
// so the no-argument form is the everyday option. File checkpoints are not
// copied, so /rollback inside the branch cannot undo edits made before the
// fork; roll back the original session for those.
func slashFork(ctx context.Context, s *Session, args []string) (string, bool, error) {
	if s == nil || s.Opts.Store == nil {
		return "", false, errors.New("no session store configured")
	}
	if s.Opts.NewSessionFn == nil {
		return "", false, errors.New("branching a session is not available in this front end")
	}

	atSeq := 0
	switch len(args) {
	case 0:
		// Copy everything.
	case 1:
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 0 {
			return "usage: /fork [seq]", false, nil
		}
		atSeq = n // 0 means everything to the store as well
	default:
		return "usage: /fork [seq]", false, nil
	}

	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	sourceID := runner.SessionID()

	forked, err := s.Opts.Store.ForkSession(ctx, sourceID, atSeq)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Sprintf("source session %s not found — nothing to fork", shortID(sourceID)), false, nil
		}
		return "", false, err
	}

	next, err := s.Opts.NewSessionFn(ctx, forked.ID)
	if err != nil {
		if delErr := s.Opts.Store.DeleteSession(ctx, forked.ID); delErr != nil {
			return "", false, fmt.Errorf("%w (also could not remove the half-created fork %s: %v)", err, shortID(forked.ID), delErr)
		}
		return "", false, fmt.Errorf("%w (the half-created fork was removed)", err)
	}
	s.Runner = next

	copied := 0
	if msgs, err := s.Opts.Store.GetAllMessages(ctx, forked.ID); err == nil {
		copied = len(msgs)
	}
	cut := "all"
	if atSeq > 0 {
		cut = strconv.Itoa(atSeq)
	}
	return fmt.Sprintf("forked session %s from %s at seq %s (%d messages; files/checkpoints are not copied — roll back the original session for pre-fork files)",
		shortID(forked.ID), shortID(sourceID), cut, copied), false, nil
}
