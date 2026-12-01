package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// slashRollback restores files to their state before a checkpointed turn.
//
//	/rollback            restore the newest checkpointed turn
//	/rollback <turn_id>  restore that turn
//	/rollback list       list checkpointed turns
func slashRollback(_ context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	recorder := runner.Checkpoints()
	if recorder == nil {
		return "", false, errors.New("rollback: checkpointing is unavailable in this session")
	}
	if len(args) == 0 {
		latest, ok := recorder.LatestTurn()
		if !ok {
			return "no file checkpoints for this session", false, nil
		}
		return rollbackTurn(recorder, latest.TurnID)
	}
	if len(args) > 1 {
		return "", false, errors.New("usage: /rollback [turn_id|list]")
	}
	if strings.EqualFold(args[0], "list") {
		return formatCheckpointTurns(recorder), false, nil
	}
	return rollbackTurn(recorder, args[0])
}

func rollbackTurn(recorder *tools.CheckpointRecorder, turnID string) (string, bool, error) {
	report, err := recorder.RestoreTurn(turnID)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "rolled back turn %s: %d restored, %d removed, %d skipped\n",
		report.TurnID, len(report.Restored), len(report.Removed), len(report.Skipped))
	for _, path := range report.Restored {
		fmt.Fprintf(&b, "  restored %s\n", path)
	}
	for _, path := range report.Removed {
		fmt.Fprintf(&b, "  removed %s\n", path)
	}
	for _, path := range report.Skipped {
		fmt.Fprintf(&b, "  skipped %s\n", path)
	}
	for _, path := range report.Errors {
		fmt.Fprintf(&b, "  failed %s\n", path)
	}
	return strings.TrimRight(b.String(), "\n"), false, nil
}

func formatCheckpointTurns(recorder *tools.CheckpointRecorder) string {
	turns, err := recorder.ListTurns()
	if err != nil {
		return "checkpoint list failed: " + err.Error()
	}
	if len(turns) == 0 {
		return "no file checkpoints for this session"
	}
	var b strings.Builder
	b.WriteString("file checkpoints (newest first):\n")
	for _, turn := range turns {
		when := "unknown time"
		if !turn.CreatedAt.IsZero() {
			when = turn.CreatedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(&b, "  turn %s · %s · %d file(s)", turn.TurnID, when, turn.Files)
		if turn.Skipped > 0 {
			fmt.Fprintf(&b, ", %d skipped", turn.Skipped)
		}
		b.WriteByte('\n')
	}
	b.WriteString("use /rollback <turn_id> to restore a turn, /rollback for the latest")
	return b.String()
}
