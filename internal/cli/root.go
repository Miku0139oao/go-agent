// Package cli wires go-agent's configuration, store, tools, gateways and
// terminal front ends into the `go-agent` command.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"go-agent/internal/agent"
	"go-agent/internal/config"
	"go-agent/internal/tui"
)

// rootFlags holds the root command's flag values.
type rootFlags struct {
	query    string
	querySet bool
	plain    bool
	resume   string
	yolo     bool
	provider string
	model    string
}

// NewRootCmd builds the `go-agent` command tree.
func NewRootCmd() *cobra.Command {
	var (
		homeFlag    string
		workdirFlag string
		f           rootFlags
	)

	cmd := &cobra.Command{
		Use:   "go-agent",
		Short: "A lean, pure-Go personal AI agent",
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

	cmd.AddCommand(
		newConfigCmd(),
		newModelCmd(),
		newSessionsCmd(),
		newSkillsCmd(),
		newCronCmd(),
		newGatewayCmd(),
	)
	return cmd
}

// Execute runs the CLI and returns any error for main to report.
func Execute() error {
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

	rt, err := LoadRuntime(ctx, RuntimeOptions{
		HomeDir:              homeFromCmd(cmd),
		WorkDir:              workdirFromCmd(cmd),
		ProviderOverride:     f.provider,
		ModelOverride:        f.model,
		ApprovalModeOverride: yoloMode(f.yolo),
	})
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	printWarnings(cmd, rt.Warnings)

	guard := rt.ApprovalGuard("")
	runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
		Guard:    guard,
		ResumeID: f.resume,
	})
	if err != nil {
		return err
	}

	holder := &runnerHolder{runner: runner}
	opts := tui.Options{
		Runner: runner,
		Config: rt.Cfg,
		Store:  rt.Store,
		Memory: rt.Memory,
		Skills: rt.SkillsLoader,
		Guard:  guard,
		NewSessionFn: func(ctx context.Context, resumeID string) (*agent.SessionRunner, error) {
			next, err := rt.NewSessionRunner(ctx, RunnerOptions{
				Guard:    guard,
				ResumeID: resumeID,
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
	}

	if f.querySet {
		prompt, err := resolveQuery(cmd, f.query)
		if err != nil {
			return err
		}
		return tui.RunSingleQuery(ctx, opts, prompt, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}

	plain := f.plain || !isTerminal(os.Stdin) || !isTerminal(os.Stdout)
	if plain {
		return tui.RunPlainREPL(ctx, opts, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	}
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

// resolveQuery turns the -q flag (plus piped stdin) into one prompt.
//
//   - "-" reads the whole prompt from stdin;
//   - a non-empty query is used as-is, with piped stdin appended when present;
//   - an empty query flag with piped stdin uses stdin as the prompt.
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
		if !isTerminal(os.Stdin) {
			if extra, err := readStdin(); err == nil && extra != "" {
				return trimmed + "\n\n" + extra, nil
			}
		}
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

// homeFromCmd resolves the --home flag with the GO_AGENT_HOME fallback.
func homeFromCmd(cmd *cobra.Command) string {
	if cmd != nil {
		if v, err := cmd.Flags().GetString("home"); err == nil && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return config.ResolveHomeDir()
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
