// Package cli wires go-agent's configuration, store, tools, gateways and
// terminal front ends into the `go-agent` command.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tui"
)

// rootFlags holds the root command's flag values.
type rootFlags struct {
	query         string
	querySet      bool
	plain         bool
	resume        string
	yolo          bool
	provider      string
	model         string
	effort        string
	images        []string
	maxIterations int
}

// BuildVersion is the release version, injected at build time with
// -ldflags "-X github.com/Miku0139oao/go-agent/internal/cli.BuildVersion=X.Y.Z" (GoReleaser does
// this, dropping the tag's leading "v"); source builds report "dev".
var BuildVersion = "dev"

// NewRootCmd builds the `go-agent` command tree.
func NewRootCmd() *cobra.Command {
	var (
		homeFlag    string
		workdirFlag string
		f           rootFlags
	)

	cmd := &cobra.Command{
		Use:     "go-agent",
		Version: BuildVersion,
		Short:   "A lean, pure-Go personal AI agent",
		Long: `go-agent is a lean, pure-Go AI agent with a full-screen terminal UI,
a streaming plain REPL, headless single-query mode, persistent memory and
skills, scheduled jobs, MCP tool servers, and WhatsApp/Discord gateways.`,
		SilenceUsage: true,
		Args:         cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f.querySet = cmd.Flags().Changed("query")
			if strings.TrimSpace(f.query) == "" && len(args) > 0 {
				f.query = strings.Join(args, " ")
				f.querySet = true
			}
			return runRoot(cmd, f)
		},
	}

	cmd.PersistentFlags().StringVar(&homeFlag, "home", "",
		"go-agent home directory (default $GO_AGENT_HOME or ~/.go-agent)")
	cmd.PersistentFlags().String("profile", "",
		"profile to use: default, or a name under <home>/profiles (default $GO_AGENT_PROFILE or the active profile)")
	cmd.PersistentFlags().StringVar(&workdirFlag, "workdir", "",
		"working directory for tools (default: current directory)")

	cmd.Flags().StringVarP(&f.query, "query", "q", "",
		`run a single prompt headlessly (use "-" to read the prompt from stdin)`)
	cmd.Flags().BoolVar(&f.plain, "plain", false,
		"use a line-oriented streaming REPL instead of the full-screen TUI")
	cmd.Flags().StringVar(&f.resume, "resume", "",
		"resume an existing session ID")
	cmd.Flags().BoolVar(&f.yolo, "yolo", false,
		"run with approval mode yolo for this execution")
	cmd.Flags().StringVar(&f.provider, "provider", "",
		"override the configured provider for this execution")
	cmd.Flags().StringVar(&f.model, "model", "",
		"override the configured model for this execution")
	cmd.Flags().StringVar(&f.effort, "effort", "",
		"override reasoning effort for this execution (off, low, medium, high, xhigh, max)")
	cmd.Flags().StringArrayVar(&f.images, "image", nil,
		"attach an image file (PNG, JPEG, WebP or GIF, <= 5 MiB) to the -q prompt; repeatable")
	cmd.Flags().IntVar(&f.maxIterations, "max-iterations", 0,
		"override the maximum tool-calling iterations for this run (0 uses config)")

	cmd.AddCommand(
		newConfigCmd(),
		newSecurityCmd(),
		newModelCmd(),
		newSessionsCmd(),
		newDBCmd(),
		newSkillsCmd(),
		newMemoryCmd(),
		newCronCmd(),
		newUsageCmd(),
		newGatewayCmd(),
		newWebhookCmd(),
		newWhatsAppCmd(),
		newServeCmd(),
		newMCPCmd(),
		newServiceCmd(),
		newBackupCmd(),
		newSetupCmd(),
		newLoginCmd(),
		newLogoutCmd(),
		newAuthCmd(),
		newProfileCmd(),
		newACPCmd(),
		newGoalCmd(),
		newUpgradeCmd(),
		newVersionCmd(),
	)
	return cmd
}

// newVersionCmd prints the build version, mirroring `go-agent --version`.
// Without it the root command's arbitrary-args fallback treats the word
// "version" as a one-shot prompt and starts a full agent turn.
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the go-agent version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintf(cmd.OutOrStdout(), "go-agent version %s\n", BuildVersion)
			return nil
		},
	}
}

// Execute runs the CLI and returns any error for main to report.
func Execute() error {
	// A Windows self-upgrade leaves the previous executable as <exe>.old;
	// remove it once the process that owned it has exited.
	cleanupOldBinary()
	return NewRootCmd().Execute()
}

// runnerHolder keeps the active runner addressable for callbacks that only
// receive a context (the TUI's NewSessionFn and SwitchModelFn).
type runnerHolder struct {
	mu     sync.Mutex
	runner *agent.SessionRunner
}

func (h *runnerHolder) get() *agent.SessionRunner {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runner
}

func (h *runnerHolder) set(r *agent.SessionRunner) {
	h.mu.Lock()
	h.runner = r
	h.mu.Unlock()
}

// runRoot executes the default (chat) command.
func runRoot(cmd *cobra.Command, f rootFlags) error {
	ctx, stop := commandSignalContext(cmd)
	defer stop()

	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir:                 home,
		WorkDir:                 workdirFromCmd(cmd),
		ProviderOverride:        f.provider,
		ModelOverride:           f.model,
		ApprovalModeOverride:    yoloMode(f.yolo),
		ReasoningEffortOverride: f.effort,
	})
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	printWarnings(cmd, rt.WarningsSnapshot())

	guard := rt.ApprovalGuard("")
	runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
		Guard:         guard,
		ResumeID:      f.resume,
		MaxIterations: f.maxIterations,
	})
	if err != nil {
		return err
	}

	holder := &runnerHolder{runner: runner}
	opts := tui.Options{
		Runner:        runner,
		Config:        rt.Cfg,
		Store:         rt.Store,
		Memory:        rt.Memory,
		Skills:        rt.SkillsLoader,
		SkillsManager: rt.SkillsManager,
		Curator:       rt.Curator,
		Guard:         guard,
		NewSessionFn: func(ctx context.Context, resumeID string) (*agent.SessionRunner, error) {
			next, err := rt.NewSessionRunner(ctx, RunnerOptions{
				Guard:         guard,
				ResumeID:      resumeID,
				MaxIterations: f.maxIterations,
			})
			if err != nil {
				return nil, err
			}
			holder.set(next)
			return next, nil
		},
		SwitchModelFn: func(ctx context.Context, provider, model string) error {
			active := holder.get()
			if active == nil {
				return errors.New("no active session")
			}
			kind := strings.TrimSpace(provider)
			if kind == "" {
				kind = active.ProviderName()
			}
			p, err := rt.ProviderFor(kind, model)
			if err != nil {
				return err
			}
			return active.SetModel(ctx, kind, model, p)
		},
		WorkDir: rt.WorkDir,
	}

	if len(f.images) > 0 && !f.querySet {
		return errors.New("--image can only be attached to a single prompt (-q/--query)")
	}
	if f.querySet {
		prompt, err := resolveQuery(cmd, f.query)
		if err != nil {
			return err
		}
		if len(f.images) > 0 {
			images, err := loadLocalImages(f.images)
			if err != nil {
				return err
			}
			return tui.RunSingleQueryWithMedia(ctx, opts, prompt, images, cmd.OutOrStdout(), cmd.ErrOrStderr())
		}
		return tui.RunSingleQuery(ctx, opts, prompt, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}

	plain := f.plain || !isTerminal(os.Stdin) || !isTerminal(os.Stdout)
	if plain {
		replCtx := ctx
		if isTerminal(os.Stdin) {
			// Let RunPlainREPL handle os.Interrupt itself (cancel active turn
			// mid-flight, exit at idle prompt) while SIGTERM still stops everything.
			stop()
			var stopTerm context.CancelFunc
			replCtx, stopTerm = commandTermContext(cmd)
			defer stopTerm()
		}
		// The startup pass must use the context this front end actually runs
		// on; the signal ctx above is cancelled in the TTY branch.
		rt.StartCurator(replCtx)
		return tui.RunPlainREPL(replCtx, opts, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	}
	rt.StartCurator(ctx)
	return tui.RunTUI(ctx, opts)
}

// yoloMode maps the --yolo flag to a config approval mode override.
func yoloMode(yolo bool) string {
	if yolo {
		return config.ApprovalYOLO
	}
	return ""
}

// commandSignalContext derives a context cancelled by SIGINT/SIGTERM.
func commandSignalContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	base := context.Background()
	if cmd != nil {
		if ctx := cmd.Context(); ctx != nil {
			base = ctx
		}
	}
	return signal.NotifyContext(base, os.Interrupt, syscall.SIGTERM)
}

// commandTermContext derives a context cancelled only by SIGTERM, used when an
// interactive front end handles SIGINT (Ctrl+C) directly.
func commandTermContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	base := context.Background()
	if cmd != nil {
		if ctx := cmd.Context(); ctx != nil {
			base = ctx
		}
	}
	return signal.NotifyContext(base, syscall.SIGTERM)
}

// resolveQuery turns the -q flag (or stdin when "-" / empty) into one prompt.
//
//   - "-" reads the whole prompt from stdin;
//   - a non-empty query is used directly without blocking on stdin (so
//     non-TTY runners with an open stdin pipe never hang);
//   - an empty query flag reads the prompt from stdin.
func resolveQuery(cmd *cobra.Command, query string) (string, error) {
	in := cmd.InOrStdin()
	trimmed := strings.TrimSpace(query)

	readStdin := func() (string, error) {
		data, err := io.ReadAll(in)
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		return strings.TrimSpace(string(data)), nil
	}

	if trimmed == "-" {
		prompt, err := readStdin()
		if err != nil {
			return "", err
		}
		if prompt == "" {
			return "", errors.New("no prompt on stdin")
		}
		return prompt, nil
	}

	if trimmed != "" {
		return trimmed, nil
	}

	prompt, err := readStdin()
	if err != nil {
		return "", err
	}
	if prompt == "" {
		return "", errors.New("empty query (pass a prompt or use -q -)")
	}
	return prompt, nil
}

// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// homeFromCmd resolves the --home flag with the GO_AGENT_HOME fallback. It
// always returns the BASE home (the directory holding config.yaml, state.db and
// the profiles/ directory), never the active profile's home: the profile
// command must keep operating on the base so a profile can never nest inside
// another profile.
func homeFromCmd(cmd *cobra.Command) string {
	if cmd != nil {
		if v, err := cmd.Flags().GetString("home"); err == nil && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return config.ResolveHomeDir()
}

// profileFromCmd returns the --profile flag value, or "".
func profileFromCmd(cmd *cobra.Command) string {
	if cmd != nil {
		if v, err := cmd.Flags().GetString("profile"); err == nil {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// underProfileCmd reports whether cmd belongs to the `profile` command tree.
func underProfileCmd(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "profile" {
			return true
		}
	}
	return false
}

// effectiveHomeFromCmd resolves the home directory the conversation and config
// commands should use. An explicit --home without --profile uses that directory
// directly (isolating from ambient GO_AGENT_PROFILE / active_profile); when
// --profile is also passed, it is resolved beneath that --home. Non-default
// profiles must already exist on disk so a typo never silently bootstraps an
// unhardened directory. The profile management command always sees the base home.
func effectiveHomeFromCmd(cmd *cobra.Command) (string, error) {
	base := homeFromCmd(cmd)
	if cmd == nil || underProfileCmd(cmd) {
		return base, nil
	}
	explicitProfile := profileFromCmd(cmd)
	explicitHome := cmd.Flags().Changed("home")
	if !explicitHome {
		if v, err := cmd.Flags().GetString("home"); err == nil && strings.TrimSpace(v) != "" {
			explicitHome = true
		}
	}
	if explicitHome && explicitProfile == "" {
		return base, nil
	}
	name, home, err := config.ResolveProfileHome(base, explicitProfile)
	if err != nil {
		return "", err
	}
	if name != config.DefaultProfileName {
		if info, statErr := os.Stat(home); statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				return "", fmt.Errorf("profile %q does not exist (create it with `go-agent profile create %s`)", name, name)
			}
			return "", fmt.Errorf("stat profile %q: %w", name, statErr)
		} else if !info.IsDir() {
			return "", fmt.Errorf("profile %q path %s is not a directory", name, home)
		}
	}
	return home, nil
}

// workdirFromCmd resolves the --workdir flag.
func workdirFromCmd(cmd *cobra.Command) string {
	if cmd != nil {
		if v, err := cmd.Flags().GetString("workdir"); err == nil && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// printWarnings reports non-fatal startup problems to stderr.
func printWarnings(cmd *cobra.Command, warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
	}
}
