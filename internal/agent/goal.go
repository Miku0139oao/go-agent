package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Goal loop defaults. A cycle is one agent turn followed by one verification
// run; the loop stops when verification exits 0, the agent reports
// [BLOCKED: ...], or the cycle budget is spent.
const (
	// DefaultGoalMaxCycles is used when GoalOptions.MaxCycles is <= 0.
	DefaultGoalMaxCycles = 10
	// MaxGoalMaxCycles caps --max-cycles so a mistyped budget cannot run
	// forever.
	MaxGoalMaxCycles = 50
	// DefaultGoalVerifyTimeout bounds a single verification command.
	DefaultGoalVerifyTimeout = 10 * time.Minute
	// goalFeedbackBytes is how much failing output is fed back per cycle.
	goalFeedbackBytes = 8000
)

// GoalOptions configures a goal run.
type GoalOptions struct {
	// Goal is the task description given to the agent on the first cycle.
	Goal string
	// Verify is the shell command that must exit 0 for the goal to count as
	// achieved; its failing output is fed back to the next cycle.
	Verify string
	// MaxCycles bounds agent/verification cycles (default 10, capped at 50).
	MaxCycles int
	// VerifyTimeout bounds one verification run (default 10 minutes).
	VerifyTimeout time.Duration
}

// GoalCycleResult records one agent turn and its verification.
type GoalCycleResult struct {
	Index          int
	FinalText      string
	TurnError      string
	VerifyExitCode int // -1 when verification did not run
	VerifyOutput   string
}

// GoalResult reports what a goal run did.
type GoalResult struct {
	Goal      string
	Verify    string
	MaxCycles int
	Cycles    int
	// Verifications counts verification runs that actually executed.
	Verifications            int
	Achieved                 bool
	Blocked                  string
	LastVerificationExitCode int
	LastVerificationOutput   string
	CycleResults             []GoalCycleResult
}

// RunGoal alternates agent turns with a verification command until the command
// exits 0, the agent replies with [BLOCKED: reason], or MaxCycles is spent.
// Budget enforcement from the session runner applies unchanged: when a budget
// pause refuses a model call, the run stops with that error.
func RunGoal(ctx context.Context, r *SessionRunner, opts GoalOptions, sink EventSink) (*GoalResult, error) {
	return runGoal(ctx, r, opts, sink, nil)
}

// goalVerifier runs the verification command and reports its exit code and
// combined output. A non-zero exit is not an error.
type goalVerifier func(ctx context.Context, command string) (int, string, error)

func runGoal(ctx context.Context, r *SessionRunner, opts GoalOptions, sink EventSink, verify goalVerifier) (*GoalResult, error) {
	if r == nil {
		return nil, errors.New("agent: goal requires a session runner")
	}
	goal := strings.TrimSpace(opts.Goal)
	if goal == "" {
		return nil, errors.New("agent: goal description is required")
	}
	verifyCmd := strings.TrimSpace(opts.Verify)
	if verifyCmd == "" {
		return nil, errors.New("agent: goal requires a verification command")
	}
	maxCycles := goalCycleLimit(opts.MaxCycles)
	timeout := opts.VerifyTimeout
	if timeout <= 0 {
		timeout = DefaultGoalVerifyTimeout
	}
	if verify == nil {
		verify = func(ctx context.Context, command string) (int, string, error) {
			return runGoalVerify(ctx, r.cfg.WorkingDir, command, timeout, r.cfg.Env)
		}
	}

	res := &GoalResult{Goal: goal, Verify: verifyCmd, MaxCycles: maxCycles}
	prompt := goalInitialPrompt(goal, verifyCmd)

	for cycle := 1; cycle <= maxCycles; cycle++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("goal: cycle %d/%d", cycle, maxCycles)})
		turn, turnErr := r.RunTurn(ctx, prompt, sink)
		res.Cycles = cycle
		cycleRes := GoalCycleResult{Index: cycle, VerifyExitCode: -1}
		if turn != nil {
			cycleRes.FinalText = turn.FinalText
		}
		if turnErr != nil && !recoverableGoalTurnError(turnErr) {
			cycleRes.TurnError = turnErr.Error()
			res.CycleResults = append(res.CycleResults, cycleRes)
			return res, fmt.Errorf("goal: cycle %d: %w", cycle, turnErr)
		}
		if turnErr != nil {
			// Max iterations, stall detection and similar loop-level stops are
			// recoverable: a fresh turn with the verification result may still
			// make progress, and verification can even pass already.
			cycleRes.TurnError = turnErr.Error()
			emit(sink, Event{Type: EventNotice, Text: "goal: agent loop ended early: " + turnErr.Error()})
		} else if turn != nil && turn.Truncated {
			// The loop is no longer a hard error when the iteration budget runs
			// out — it returns a partial summary — but goal mode must still
			// record that the cycle ended early.
			cycleRes.TurnError = "iteration budget exhausted; partial summary returned"
			emit(sink, Event{Type: EventNotice, Text: "goal: agent loop ended early: " + cycleRes.TurnError})
		}
		if reason, blocked := extractGoalBlocked(cycleRes.FinalText); blocked {
			res.Blocked = reason
			res.CycleResults = append(res.CycleResults, cycleRes)
			emit(sink, Event{Type: EventNotice, Text: "goal: agent reported [BLOCKED]: " + reason})
			return res, nil
		}

		emit(sink, Event{Type: EventNotice, Text: "goal: running verification: " + verifyCmd})
		exitCode, output, verifyErr := verify(ctx, verifyCmd)
		cycleRes.VerifyExitCode = exitCode
		cycleRes.VerifyOutput = output
		res.Verifications++
		res.LastVerificationExitCode = exitCode
		res.LastVerificationOutput = output
		res.CycleResults = append(res.CycleResults, cycleRes)
		if verifyErr != nil {
			return res, fmt.Errorf("goal: verification: %w", verifyErr)
		}
		if exitCode == 0 {
			res.Achieved = true
			emit(sink, Event{Type: EventNotice, Text: "goal: verification passed — goal achieved"})
			return res, nil
		}
		emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("goal: verification failed (exit %d)", exitCode)})
		prompt = goalFeedbackPrompt(cycle, verifyCmd, exitCode, output)
	}

	emit(sink, Event{Type: EventNotice, Text: fmt.Sprintf("goal: stopped after %d cycles; verification still failing", maxCycles)})
	return res, nil
}

// goalCycleLimit normalizes a requested cycle budget.
func goalCycleLimit(maxCycles int) int {
	if maxCycles <= 0 {
		return DefaultGoalMaxCycles
	}
	if maxCycles > MaxGoalMaxCycles {
		return MaxGoalMaxCycles
	}
	return maxCycles
}

// runGoalVerify executes the verification command once with a timeout. env
// supplies the runtime environment (process env plus the home's .env); nil
// inherits the process environment.
func runGoalVerify(ctx context.Context, dir, command string, timeout time.Duration, env tools.EnvResolver) (int, string, error) {
	vctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var childEnv []string
	if env != nil {
		childEnv = env.ChildEnv(os.Environ())
	}
	exitCode, output, err := tools.RunShellCommandEnv(vctx, dir, command, childEnv)
	if err != nil {
		if ctx.Err() != nil {
			return -1, output, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			note := fmt.Sprintf("[verification timed out after %s]", timeout)
			if strings.TrimSpace(output) == "" {
				output = note
			} else {
				output = output + "\n" + note
			}
			return -1, output, nil
		}
		return -1, output, err
	}
	return exitCode, output, nil
}

// recoverableGoalTurnError reports whether a turn error is a loop-level stop
// that a new cycle can plausibly recover from, unlike authentication, budget or
// context errors.
func recoverableGoalTurnError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "reached max iterations") ||
		strings.Contains(msg, "possible loop") ||
		strings.Contains(msg, "possible stall")
}

// extractGoalBlocked finds the first [BLOCKED: reason] marker in text.
func extractGoalBlocked(text string) (string, bool) {
	const marker = "[BLOCKED:"
	idx := strings.Index(text, marker)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(marker):]
	if end := strings.Index(rest, "]"); end >= 0 {
		rest = rest[:end]
	} else if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	return strings.TrimSpace(rest), true
}

func goalInitialPrompt(goal, verify string) string {
	return "# Goal\n\n" + goal + "\n\n" +
		"Work toward this goal with the available tools. Each of your replies ends one\n" +
		"cycle; after every reply this verification command runs automatically:\n\n" +
		"```\n" + verify + "\n```\n\n" +
		"The goal is complete when the command exits 0. If you cannot make progress,\n" +
		"reply with [BLOCKED: reason]."
}

func goalFeedbackPrompt(cycle int, verify string, exitCode int, output string) string {
	return fmt.Sprintf("[Verification failed — cycle %d]\n\n", cycle) +
		"Command:\n```\n" + verify + "\n```\n" +
		fmt.Sprintf("Exit code: %d\n\n", exitCode) +
		"Output (tail):\n```\n" + goalOutputTail(output, goalFeedbackBytes) + "\n```\n\n" +
		"Continue working toward the goal and fix the failure above. Reply with your\n" +
		"next update; verification runs again afterward. If you cannot proceed, reply\n" +
		"with [BLOCKED: reason]."
}

// goalOutputTail keeps the last limit bytes of output, starting at a line
// boundary, so stale failures at the top do not crowd out the current one.
func goalOutputTail(output string, limit int) string {
	trimmed := strings.TrimRight(output, " \t\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return "(no output)"
	}
	if len(trimmed) <= limit {
		return trimmed
	}
	cut := trimmed[len(trimmed)-limit:]
	if nl := strings.IndexByte(cut, '\n'); nl >= 0 && nl+1 < len(cut) {
		cut = cut[nl+1:]
	}
	return "[... earlier output truncated ...]\n" + cut
}

// FormatGoalResult renders a compact multi-line summary. Verbose adds one line
// per cycle and the tail of the last failing verification output.
func FormatGoalResult(res *GoalResult, verbose bool) string {
	if res == nil {
		return "goal: no result"
	}
	var b strings.Builder
	switch {
	case res.Achieved:
		fmt.Fprintf(&b, "goal achieved after %d cycle(s)\n", res.Cycles)
	case res.Blocked != "":
		fmt.Fprintf(&b, "goal blocked after %d cycle(s): %s\n", res.Cycles, res.Blocked)
	default:
		fmt.Fprintf(&b, "goal not achieved after %d cycle(s)\n", res.Cycles)
	}
	fmt.Fprintf(&b, "verify: %s\n", res.Verify)
	if res.Verifications > 0 {
		fmt.Fprintf(&b, "last verification exit code: %d\n", res.LastVerificationExitCode)
	}
	if verbose {
		for _, c := range res.CycleResults {
			switch {
			case c.VerifyExitCode >= 0:
				fmt.Fprintf(&b, "  cycle %d: verify exit %d\n", c.Index, c.VerifyExitCode)
			case c.TurnError != "":
				fmt.Fprintf(&b, "  cycle %d: agent stopped early\n", c.Index)
			case c.VerifyOutput != "":
				fmt.Fprintf(&b, "  cycle %d: verification did not complete\n", c.Index)
			}
		}
		if res.Blocked == "" && !res.Achieved && strings.TrimSpace(res.LastVerificationOutput) != "" {
			b.WriteString("last output:\n")
			for _, line := range strings.Split(goalOutputTail(res.LastVerificationOutput, 2000), "\n") {
				b.WriteString("  ")
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
