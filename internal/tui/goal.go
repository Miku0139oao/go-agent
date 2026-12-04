package tui

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/agent"
)

// splitGoalArgs splits a slash-command line into arguments, honoring double
// quotes so /goal "fix the tests" --verify "go test ./..." works. The parser
// lives in the agent package so every client (TUI, ACP, CLI) shares it.
func splitGoalArgs(line string) ([]string, error) {
	return agent.SplitCommandArgs(line)
}

// parseGoalSlashArgs parses ["<goal words>...", "--verify", cmd] and
// --max-cycles, accepting both "--flag value" and "--flag=value". --verify is
// optional; without it the goal runs autonomously until the agent reports
// [DONE] or [BLOCKED: reason].
func parseGoalSlashArgs(args []string) (agent.GoalOptions, error) {
	return agent.ParseGoalArgs(args)
}

// slashGoal runs the goal loop in the active session: a verification loop when
// --verify was given, an autonomous [DONE]/[BLOCKED] loop otherwise.
func slashGoal(ctx context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	opts, err := parseGoalSlashArgs(args)
	if err != nil {
		return "", false, err
	}
	var res *agent.GoalResult
	var runErr error
	if strings.TrimSpace(opts.Verify) == "" {
		res, runErr = agent.RunAutonomousGoal(ctx, runner, opts, nil)
	} else {
		res, runErr = agent.RunGoal(ctx, runner, opts, nil)
	}
	if res == nil {
		return "", false, runErr
	}
	return agent.FormatGoalResult(res, true), false, runErr
}

// RunGoalLoop is the CLI entry point for `go-agent goal`. Assistant text
// streams to stdout; cycle notices and tool activity go to stderr, mirroring
// RunSingleQuery.
func RunGoalLoop(ctx context.Context, opts Options, goal agent.GoalOptions, stdout, stderr io.Writer) (*agent.GoalResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := opts.Runner
	if runner == nil {
		return nil, errors.New("tui: goal requires an active session")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	restore := installHeadlessApproval(opts.Guard, bufio.NewReader(os.Stdin), stderr)
	defer restore()

	printer := newStreamPrinter(stdout, stderr)
	printer.begin()
	res, err := agent.RunGoal(ctx, runner, goal, printer.sink)
	printer.finish(err)
	return res, err
}
