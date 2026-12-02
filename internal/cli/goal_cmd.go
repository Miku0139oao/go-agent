package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/tui"
)

// newGoalCmd implements `go-agent goal "<task>" --verify "<command>"`: a
// fix-until-verified loop that alternates agent turns with a shell check.
func newGoalCmd() *cobra.Command {
	var (
		verify     string
		maxCycles  int
		provider   string
		model      string
		effort     string
		yolo       bool
		maxIterSet int
	)
	cmd := &cobra.Command{
		Use:   `goal "<goal>" --verify "<shell command>"`,
		Short: "work toward a goal until a verification command passes",
		Long: `Run the agent in cycles until a verification command exits 0.

Each cycle is one agent turn followed by the verification command. A failing
command's exit code and output tail are fed back to the next cycle, so the
agent can fix exactly what broke. The loop stops when verification passes,
the agent replies [BLOCKED: reason], or --max-cycles is spent. A blocked or
unfinished goal exits non-zero.`,
		Example: `  go-agent goal "make the test suite pass" --verify "go test ./..."
  go-agent goal "fix the lint errors" --verify "golangci-lint run" --max-cycles 5`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			goalText := strings.TrimSpace(strings.Join(args, " "))
			if goalText == "" {
				return errors.New("goal description is required")
			}
			if strings.TrimSpace(verify) == "" {
				return errors.New(`--verify is required, e.g. --verify "go test ./..."`)
			}
			ctx, stop := commandSignalContext(cmd)
			defer stop()

			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			rt, err := LoadRuntime(ctx, RuntimeOptions{
				HomeDir:                 home,
				WorkDir:                 workdirFromCmd(cmd),
				ProviderOverride:        provider,
				ModelOverride:           model,
				ApprovalModeOverride:    yoloMode(yolo),
				ReasoningEffortOverride: effort,
			})
			if err != nil {
				return err
			}
			defer func() { _ = rt.Close() }()
			printWarnings(cmd, rt.WarningsSnapshot())

			guard := rt.ApprovalGuard("")
			runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
				Guard:         guard,
				MaxIterations: maxIterSet,
			})
			if err != nil {
				return err
			}

			res, runErr := tui.RunGoalLoop(ctx, tui.Options{
				Runner:        runner,
				Config:        rt.Cfg,
				Store:         rt.Store,
				Memory:        rt.Memory,
				Skills:        rt.SkillsLoader,
				SkillsManager: rt.SkillsManager,
				Guard:         guard,
			}, agent.GoalOptions{
				Goal:      goalText,
				Verify:    verify,
				MaxCycles: maxCycles,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
			if res != nil {
				fmt.Fprintln(cmd.OutOrStdout(), agent.FormatGoalResult(res, true))
			}
			if runErr != nil {
				return runErr
			}
			if res != nil && !res.Achieved {
				if res.Blocked != "" {
					return fmt.Errorf("goal blocked: %s", res.Blocked)
				}
				return fmt.Errorf("goal not achieved after %d cycle(s); last verification exit code %d",
					res.Cycles, res.LastVerificationExitCode)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&verify, "verify", "", "shell command that must exit 0 for the goal to be complete (required)")
	cmd.Flags().IntVar(&maxCycles, "max-cycles", agent.DefaultGoalMaxCycles, "maximum agent/verification cycles (capped at 50)")
	cmd.Flags().IntVar(&maxIterSet, "max-iterations", 0, "override the maximum tool-calling iterations per cycle (0 uses config)")
	cmd.Flags().StringVar(&provider, "provider", "", "override the configured provider for this run")
	cmd.Flags().StringVar(&model, "model", "", "override the configured model for this run")
	cmd.Flags().StringVar(&effort, "effort", "", "override reasoning effort for this run (off, low, medium, high, xhigh, max)")
	cmd.Flags().BoolVar(&yolo, "yolo", false, "run with approval mode yolo for this run")
	return cmd
}
