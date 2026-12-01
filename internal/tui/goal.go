package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/agent"
)

// splitGoalArgs splits a slash-command line into arguments, honoring double
// quotes so /goal "fix the tests" --verify "go test ./..." works. Backslashes
// are literal (Windows paths survive); a double quote cannot be escaped.
func splitGoalArgs(line string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		inQuote bool
		started bool
	)
	flush := func() {
		if started {
			args = append(args, cur.String())
			cur.Reset()
			started = false
		}
	}
	for _, r := range line {
		switch {
		case r == '"':
			inQuote = !inQuote
			started = true
		case (r == ' ' || r == '\t' || r == '\n' || r == '\r') && !inQuote:
			flush()
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if inQuote {
		return nil, errors.New("unclosed double quote")
	}
	flush()
	return args, nil
}

// parseGoalSlashArgs parses ["<goal words>...", "--verify", cmd] and
// --max-cycles, accepting both "--flag value" and "--flag=value".
func parseGoalSlashArgs(args []string) (agent.GoalOptions, error) {
	var opts agent.GoalOptions
	var goalParts []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, inline, hasInline := strings.Cut(arg, "=")
		takeValue := func() (string, bool) {
			if hasInline {
				return inline, true
			}
			if i+1 >= len(args) {
				return "", false
			}
			i++
			return args[i], true
		}
		switch name {
		case "--verify":
			value, ok := takeValue()
			if !ok {
				return opts, errors.New("--verify needs a command, e.g. /goal \"fix tests\" --verify \"go test ./...\"")
			}
			opts.Verify = value
		case "--max-cycles":
			value, ok := takeValue()
			if !ok {
				return opts, errors.New("--max-cycles needs a number")
			}
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return opts, fmt.Errorf("--max-cycles must be a positive integer, got %q", value)
			}
			opts.MaxCycles = n
		default:
			if strings.HasPrefix(arg, "--") {
				return opts, fmt.Errorf("unknown option %q", arg)
			}
			goalParts = append(goalParts, arg)
		}
	}
	opts.Goal = strings.TrimSpace(strings.Join(goalParts, " "))
	if opts.Goal == "" {
		return opts, errors.New(`usage: /goal "<goal>" --verify "<shell command>" [--max-cycles N]`)
	}
	if strings.TrimSpace(opts.Verify) == "" {
		return opts, errors.New(`/goal needs --verify, e.g. /goal "make tests pass" --verify "go test ./..."`)
	}
	return opts, nil
}

// slashGoal runs the verification loop in the active session.
func slashGoal(ctx context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	opts, err := parseGoalSlashArgs(args)
	if err != nil {
		return "", false, err
	}
	res, runErr := agent.RunGoal(ctx, runner, opts, nil)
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
