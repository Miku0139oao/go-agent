// Package tui implements go-agent's terminal front ends. All three entry
// points share the same agent.SessionRunner and the same slash-command
// dispatcher:
//
//   - RunTUI        Bubble Tea v2 interactive interface (app.go)
//   - RunPlainREPL  line-oriented streaming REPL for --plain / non-TTY use
//   - RunSingleQuery one-shot -q runner that streams to stdout
package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/toolfmt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Options bundles everything the three front ends need. Exactly one of the
// callbacks is required for session switching (/new, /resume) and model
// switching (/model) respectively; the matching slash commands report a
// friendly error when they are missing.
type Options struct {
	// Runner is the initial session.
	Runner *agent.SessionRunner
	// Config is the loaded configuration (may be nil).
	Config *config.Config
	// Store is the persistence layer, used by /sessions.
	Store *store.Store
	// Memory is the curated memory store, used by /memory.
	Memory *memory.Store
	// Skills is the skills loader, used by /skills.
	Skills *skills.Loader
	// SkillsManager applies staged skill writes for /skills approve.
	SkillsManager *skills.Manager
	// Curator, when set, runs idle curation passes when
	// skills.curate.idle_minutes > 0 (TUI and plain REPL only).
	Curator *curator.Curator
	// Guard gates terminal commands. The TUI attaches its approval modal to
	// this guard and /yolo toggles its mode.
	Guard *tools.CommandGuard
	// NewSessionFn creates a fresh session (resumeID == "") or resumes an
	// existing one. Used by /new and /resume.
	NewSessionFn func(ctx context.Context, resumeID string) (*agent.SessionRunner, error)
	// SwitchModelFn switches the active provider/model. Used by /model.
	SwitchModelFn func(ctx context.Context, provider, model string) error
	// WorkDir roots @ references and their completion. Empty falls back to
	// os.Getwd.
	WorkDir string
}

// Session couples the immutable options with the currently active runner so
// /new and /resume can swap sessions without rebuilding the front end.
type Session struct {
	Opts   Options
	Runner *agent.SessionRunner
}

// NewSession wraps opts in a Session.
func NewSession(opts Options) *Session {
	return &Session{Opts: opts, Runner: opts.Runner}
}

// Active returns the current runner, or an error when no session is attached.
func (s *Session) Active() (*agent.SessionRunner, error) {
	if s == nil || s.Runner == nil {
		return nil, errors.New("tui: no active session")
	}
	return s.Runner, nil
}

// ResetDeleted replaces the active runner with a fresh session when the
// runner's stored session row was deleted by another process (for example
// `go-agent sessions delete`). Front ends call it after a turn error so the
// next turn does not keep failing on the messages→sessions foreign key. A
// live session is never replaced. It reports whether the swap happened.
func (s *Session) ResetDeleted(ctx context.Context) (bool, error) {
	if s == nil || s.Runner == nil || s.Opts.Store == nil || s.Opts.NewSessionFn == nil {
		return false, nil
	}
	exists, err := s.Opts.Store.SessionExists(ctx, s.Runner.SessionID())
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	runner, err := s.Opts.NewSessionFn(ctx, "")
	if err != nil {
		return false, err
	}
	s.Runner = runner
	return true, nil
}

// ---------------------------------------------------------------------------
// slash commands
// ---------------------------------------------------------------------------

// slashArgSource identifies a dynamic argument completion source. Sources are
// derived from live state (sessions, models, provider capabilities) instead of
// the literal alternatives embedded in a usage string.
type slashArgSource int

const (
	slashArgNone slashArgSource = iota
	slashArgResume
	slashArgModel
	slashArgEffort
	slashArgCompress
)

// slashArity says how a command consumes its arguments.
type slashArity int

const (
	// slashArityNone takes no arguments.
	slashArityNone slashArity = iota
	// slashArityRest consumes one free-form value: the whole remainder after
	// the command name. The completion menu only opens while the cursor sits
	// at the end of the line.
	slashArityRest
	// slashArityPositional consumes whitespace-separated values; completion
	// applies to the token under the cursor.
	slashArityPositional
)

// slashSpec describes one slash command.
type slashSpec struct {
	name    string
	usage   string
	summary string
	// noArgs marks commands whose bare form runs immediately (Enter executes
	// instead of moving to an argument phase). It is explicit rather than
	// parsed from usage so optional arguments never delay an execution.
	noArgs bool
	// argSource selects a dynamic argument completion source; slashArgNone
	// falls back to the literal alternatives in usage.
	argSource slashArgSource
	argArity  slashArity
	// midTurn marks commands safe to run while a turn is in flight: they must
	// never touch the runner's turn-held mutex (no Stats, no model/effort
	// changes, no session switches). The TUI lets these through submit's busy
	// gate instead of asking the user to wait.
	midTurn bool
	run     func(ctx context.Context, s *Session, args []string) (output string, quit bool, err error)
}

// slashRegistry is the single source of truth for the help text, the TUI's
// autocomplete bar and the dispatcher. It is a function rather than a package
// variable so slashHelp can reference the registry without an initialization
// cycle.
func slashRegistry() []slashSpec {
	return []slashSpec{
		{name: "help", usage: "/help", summary: "show this help", noArgs: true, midTurn: true, run: slashHelp},
		{name: "status", usage: "/status", summary: "session, model, token and approval status", noArgs: true, run: slashStatus},
		{name: "steer", usage: "/steer <guidance>", summary: "redirect the running turn (the TUI also steers on any message while busy)", run: slashSteer},
		{name: "new", usage: "/new", summary: "start a new session", noArgs: true, run: slashNew},
		{name: "model", usage: "/model [provider:]<model> [window] [effort]", summary: "switch model (optionally with a context window and effort)", noArgs: true, argSource: slashArgModel, argArity: slashArityPositional, run: slashModel},
		{name: "compress", usage: "/compress [ratio]", summary: "compress the history, or set the trigger ratio (0.50–0.90)", noArgs: true, argSource: slashArgCompress, argArity: slashArityRest, run: slashCompress},
		{name: "undo", usage: "/undo", summary: "remove the last turn from the session", noArgs: true, run: slashUndo},
		{name: "rollback", usage: "/rollback [turn_id|list]", summary: "restore files to before a turn's edits", run: slashRollback},
		{name: "retry", usage: "/retry", summary: "run the last prompt again", noArgs: true, run: slashRetry},
		{name: "export", usage: "/export [path]", summary: "export the transcript as Markdown", noArgs: true, run: slashExport},
		{name: "effort", usage: "/effort [off|low|medium|high|xhigh|max]", summary: "show or set reasoning effort (takes effect from the next round)", argSource: slashArgEffort, argArity: slashArityRest, midTurn: true, run: slashEffort},
		{name: "skills", usage: "/skills [pending|approve|discard] [id|all]", summary: "list skills or review staged skill writes", midTurn: true, run: slashSkills},
		{name: "memory", usage: "/memory [pending|approve|discard] [id|all]", summary: "show curated memory usage or review staged writes", midTurn: true, run: slashMemory},
		{name: "agents", usage: "/agents [list|status <id>|cancel <id>|steer <id> <message>]", summary: "inspect or control background subagent jobs", noArgs: true, midTurn: true, run: slashAgents},
		{name: "goal", usage: `/goal "<goal>" [--verify "<cmd>"] [--max-cycles N]`, summary: "keep working toward a goal across cycles until [DONE] (or a verifier passes)", run: slashGoal},
		{name: "yolo", usage: "/yolo [ask|yolo|deny]", summary: "toggle command approval mode", run: slashYolo},
		{name: "sessions", usage: "/sessions", summary: "list recent sessions", noArgs: true, midTurn: true, run: slashSessions},
		{name: "fork", usage: "/fork [seq]", summary: "branch this session at a message seq", noArgs: true, run: slashFork},
		{name: "resume", usage: "/resume <id>", summary: "resume a session by id", argSource: slashArgResume, argArity: slashArityRest, run: slashResume},
		{name: "quit", usage: "/quit", summary: "exit", noArgs: true, run: slashQuit},
	}
}

// SlashAllowsMidTurn reports whether a slash command may run while a turn is
// in flight. Such a command must not take the runner's mutex; see the midTurn
// field on slashSpec.
func SlashAllowsMidTurn(name string) bool {
	name = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "/")))
	for _, spec := range slashRegistry() {
		if spec.name == name {
			return spec.midTurn
		}
	}
	return false
}

// reviewCommandApplies reports whether a slash line invokes the mutating
// approve/discard form of /skills or /memory. Those apply staged file writes
// shared with the running turn's skill_manage/memory tools, so they wait for
// the turn to finish even though the listing command itself is safe mid-turn.
func reviewCommandApplies(line string) bool {
	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "/"))
	if len(fields) < 2 {
		return false
	}
	switch strings.ToLower(fields[0]) {
	case "skills", "memory":
	default:
		return false
	}
	switch strings.ToLower(fields[1]) {
	case "approve", "accept", "discard", "reject":
		return true
	}
	return false
}

// HandleSlashCommand dispatches a slash command. It reports handled=false for
// ordinary prompts (everything not starting with "/"). The returned output is
// plain text suitable for a terminal; shouldQuit reports an exit request.
func HandleSlashCommand(ctx context.Context, s *Session, line string) (handled bool, output string, shouldQuit bool, err error) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return false, "", false, nil
	}
	fields := strings.Fields(trimmed)
	name := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	args := fields[1:]
	if name == "goal" {
		// /goal carries free-form text plus shell commands, so it needs
		// quote-aware splitting instead of plain Fields.
		parsed, splitErr := splitGoalArgs(trimmed)
		if splitErr != nil {
			return true, "", false, splitErr
		}
		args = parsed[1:]
	}
	for _, spec := range slashRegistry() {
		if spec.name == name {
			out, quit, runErr := spec.run(ctx, s, args)
			return true, out, quit, runErr
		}
	}
	return true, fmt.Sprintf("unknown command %q — try /help", fields[0]), false, nil
}

// slashName returns the lower-cased command word of a slash line, or "" when
// the line is not a slash command.
func slashName(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "/") {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(fields[0], "/"))
}

// isRetryCommand reports whether line invokes /retry. The REPL and the TUI
// intercept it before generic dispatch because retrying re-runs a turn.
func isRetryCommand(line string) bool { return slashName(line) == "retry" }

// isUndoCommand reports whether line invokes /undo. The TUI intercepts it so it
// can also prune the rendered transcript.
func isUndoCommand(line string) bool { return slashName(line) == "undo" }

// SlashCommands returns the command names in help/dispatch order. The TUI uses
// it to build its autocomplete hint bar.
func SlashCommands() []string {
	registry := slashRegistry()
	names := make([]string, 0, len(registry))
	for _, spec := range registry {
		names = append(names, spec.name)
	}
	return names
}

func slashHelp(_ context.Context, s *Session, _ []string) (string, bool, error) {
	var b strings.Builder
	b.WriteString("commands:\n")
	for _, spec := range slashRegistry() {
		fmt.Fprintf(&b, "  %-24s %s\n", spec.usage, spec.summary)
	}
	if cmds := skillCommandsFor(s); len(cmds) > 0 {
		b.WriteString("\nskills (invoking one loads its instructions and starts a turn):\n")
		for _, cmd := range cmds {
			fmt.Fprintf(&b, "  %-24s %s\n", "/"+cmd.Name+" [args]", skillSummary(cmd))
		}
	}
	b.WriteString("\nanything else is sent to the agent")
	return b.String(), false, nil
}

func slashStatus(ctx context.Context, s *Session, _ []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	stats, err := runner.Stats(ctx)
	if err != nil {
		return "", false, err
	}
	cache := "0%"
	if denom := stats.InputTokens + stats.CacheReadTokens; denom > 0 {
		cache = fmt.Sprintf("%.0f%%", 100*float64(stats.CacheReadTokens)/float64(denom))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "provider  %s\n", stats.Provider)
	fmt.Fprintf(&b, "model     %s\n", stats.Model)
	fmt.Fprintf(&b, "session   %s (%s)\n", shortID(stats.SessionID), stats.Source)
	fmt.Fprintf(&b, "messages  %d active\n", stats.ActiveMessages)
	fmt.Fprintf(&b, "tokens    %s in · %s out · cache %s\n",
		formatCount(stats.InputTokens), formatCount(stats.OutputTokens), cache)
	fmt.Fprintf(&b, "approval  %s", approvalModeLabel(guardMode(s.Opts.Guard)))
	return b.String(), false, nil
}

// slashSteer queues guidance for the running turn. The TUI intercepts /steer
// so it can deliver guidance even while its own submit path is busy; reaching
// this handler from the plain REPL means no turn is running, and the guidance
// becomes the next turn's first user message.
func slashSteer(_ context.Context, s *Session, args []string) (string, bool, error) {
	text := strings.TrimSpace(strings.Join(args, " "))
	if text == "" {
		return "usage: /steer <guidance for the active turn>", false, nil
	}
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	if !runner.Steer(text) {
		return "steering message was empty", false, nil
	}
	return "steering message queued — it reaches the model at the next step", false, nil
}

func slashNew(ctx context.Context, s *Session, _ []string) (string, bool, error) {
	if s == nil || s.Opts.NewSessionFn == nil {
		return "", false, errors.New("starting a new session is not available in this front end")
	}
	runner, err := s.Opts.NewSessionFn(ctx, "")
	if err != nil {
		return "", false, err
	}
	s.Runner = runner
	return fmt.Sprintf("started session %s (%s/%s)", shortID(runner.SessionID()), runner.ProviderName(), runner.ModelName()), false, nil
}

func slashModel(ctx context.Context, s *Session, args []string) (string, bool, error) {
	usage := "usage: /model [provider:]<model> [window] [effort]"
	if len(args) == 0 {
		return usage, false, nil
	}
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	if s.Opts.SwitchModelFn == nil {
		return "", false, errors.New("model switching is not configured")
	}
	arg := strings.TrimSpace(args[0])
	provider, model := "", arg
	if head, tail, ok := strings.Cut(arg, ":"); ok && strings.TrimSpace(head) != "" {
		provider, model = strings.TrimSpace(head), strings.TrimSpace(tail)
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return usage, false, nil
	}
	window := 0
	if len(args) > 1 {
		parsed, parseErr := parseContextWindow(args[1])
		if parseErr != nil {
			return "", false, parseErr
		}
		window = parsed
	}
	effort := ""
	if len(args) > 2 {
		effort = strings.ToLower(strings.TrimSpace(args[2]))
		if effort == "default" {
			effort = ""
		}
		switch effort {
		case "", "off", "low", "medium", "high", "xhigh", "max":
		default:
			return "", false, fmt.Errorf("invalid effort %q (want off, low, medium, high, xhigh or max)", args[2])
		}
	}
	if len(args) > 3 {
		return usage, false, nil
	}
	if err := s.Opts.SwitchModelFn(ctx, provider, model); err != nil {
		return "", false, err
	}
	// A window override belongs to the model it was set for; a switch without
	// one falls back to the new model's configured window.
	if err := runner.SetContextWindowOverride(window); err != nil {
		return "", false, err
	}
	if len(args) > 2 {
		if err := runner.SetReasoningEffort(effort); err != nil {
			return "", false, err
		}
	}
	shownProvider := provider
	if shownProvider == "" {
		shownProvider = runner.ProviderName()
	}
	msg := fmt.Sprintf("model → %s/%s", shownProvider, model)
	if window > 0 {
		msg += " (window " + shortTokens(window) + ")"
	}
	return msg, false, nil
}

// parseContextWindow accepts "auto" (clear the override), "200k", "1m" or a
// raw token count of at least 1024.
func parseContextWindow(token string) (int, error) {
	t := strings.ToLower(strings.TrimSpace(token))
	if t == "" {
		return 0, errors.New("empty context window")
	}
	if t == "auto" {
		return 0, nil
	}
	mult := 1
	switch {
	case strings.HasSuffix(t, "k"):
		mult, t = 1_000, strings.TrimSuffix(t, "k")
	case strings.HasSuffix(t, "m"):
		mult, t = 1_000_000, strings.TrimSuffix(t, "m")
	}
	n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(t), "_", ""))
	if err != nil || n <= 0 || n*mult < 1024 || n*mult > 10_000_000 {
		return 0, fmt.Errorf("invalid context window %q (use auto, 200k, 1m or a token count)", token)
	}
	return n * mult, nil
}

func slashCompress(ctx context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	if len(args) > 0 {
		raw := strings.TrimSpace(args[0])
		raw = strings.TrimSuffix(raw, "%")
		ratio, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil {
			return "", false, fmt.Errorf("invalid compression ratio %q (want 0.5–0.9)", args[0])
		}
		if ratio > 1 && ratio <= 100 {
			ratio /= 100
		}
		if err := runner.SetCompressThreshold(ratio); err != nil {
			return "", false, err
		}
		// 0 clears the override; report the configured threshold that takes
		// effect again rather than a 0% the runner will never use.
		effective := runner.CompressThreshold()
		if ratio == 0 {
			return fmt.Sprintf("compression threshold → default (%d%% of the context window)", int(effective*100)), false, nil
		}
		return fmt.Sprintf("compression threshold → %d%% of the context window", int(effective*100)), false, nil
	}
	res, err := runner.Compress(ctx, nil)
	if err != nil {
		return "", false, err
	}
	if res == nil || res.CompressedCount == 0 {
		kept := 0
		if res != nil {
			kept = res.KeptCount
		}
		return fmt.Sprintf("nothing to compress (%d active messages)", kept), false, nil
	}
	return fmt.Sprintf("compressed %d messages into a summary (%d active messages remain)",
		res.CompressedCount, res.KeptCount), false, nil
}

// undoLastTurn removes the newest active turn and returns its prompt and the
// number of message rows deleted. store.ErrNotFound means there was nothing to
// undo.
func undoLastTurn(ctx context.Context, s *Session) (string, int, error) {
	runner, err := s.Active()
	if err != nil {
		return "", 0, err
	}
	return runner.UndoLastTurn(ctx)
}

// UndoForRetry removes the newest turn and returns the prompt it contained so
// the caller can run it again. It returns store.ErrNotFound when the session
// has no turn to retry.
func UndoForRetry(ctx context.Context, s *Session) (string, error) {
	prompt, _, err := undoLastTurn(ctx, s)
	if err != nil {
		return "", err
	}
	return prompt, nil
}

func slashUndo(ctx context.Context, s *Session, _ []string) (string, bool, error) {
	prompt, removed, err := undoLastTurn(ctx, s)
	if errors.Is(err, store.ErrNotFound) {
		return "nothing to undo", false, nil
	}
	if err != nil {
		return "", false, err
	}
	msg := fmt.Sprintf("removed the last turn (%d message(s))", removed)
	if p := strings.TrimSpace(prompt); p != "" {
		msg += ": " + clipLine(p, 80)
	}
	return msg, false, nil
}

// slashRetry is the direct-invocation fallback. The plain REPL and the TUI
// intercept /retry so it can undo and immediately re-run the turn; reaching
// this handler means the front end has no turn loop to restart.
func slashRetry(context.Context, *Session, []string) (string, bool, error) {
	return "retry is handled by the interactive front ends — use /retry in the TUI or the REPL to run the last prompt again", false, nil
}

func slashExport(ctx context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	transcript, err := runner.ExportMarkdown(ctx)
	if err != nil {
		return "", false, err
	}
	path := strings.TrimSpace(strings.Join(args, " "))
	if path == "" {
		return transcript, false, nil
	}
	if err := os.WriteFile(path, []byte(transcript), 0o644); err != nil {
		return "", false, fmt.Errorf("export transcript: %w", err)
	}
	return fmt.Sprintf("exported %d bytes to %s", len(transcript), path), false, nil
}

func slashEffort(_ context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	if len(args) == 0 {
		return "reasoning effort: " + effortLabel(runner.ReasoningEffort()), false, nil
	}
	level := strings.ToLower(strings.TrimSpace(args[0]))
	if level == "default" {
		level = ""
	}
	if err := runner.SetReasoningEffort(level); err != nil {
		return "", false, err
	}
	return "reasoning effort → " + effortLabel(level) + " (takes effect from the next round)", false, nil
}

// effortLabel renders a reasoning-effort value for display; the empty value is
// the provider/model default.
func effortLabel(level string) string {
	if strings.TrimSpace(level) == "" {
		return "default"
	}
	return level
}

func slashSkills(ctx context.Context, s *Session, args []string) (string, bool, error) {
	if s == nil || s.Opts.Skills == nil {
		return "no skills loader configured", false, nil
	}
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "pending":
			return skillsPendingReport(s), false, nil
		case "approve", "accept":
			return skillsApprove(s, args[1:]), false, nil
		case "discard", "reject":
			return skillsDiscard(s, args[1:]), false, nil
		}
	}
	list, err := s.Opts.Skills.List()
	if err != nil {
		return "", false, err
	}
	if len(list) == 0 {
		return "no skills installed", false, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d skill(s):\n", len(list))
	for _, meta := range list {
		b.WriteString("  - ")
		b.WriteString(meta.Name)
		if meta.Category != "" {
			b.WriteString(" [")
			b.WriteString(meta.Category)
			b.WriteString("]")
		}
		if desc := strings.TrimSpace(meta.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(clipLine(desc, 100))
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), false, nil
}

// slashAgents lists, inspects, cancels or steers background subagent jobs.
func slashAgents(_ context.Context, s *Session, args []string) (string, bool, error) {
	runner, err := s.Active()
	if err != nil {
		return "", false, err
	}
	jobs := runner.AgentJobs()
	if jobs == nil {
		return "background subagents are unavailable (set subagent.max_depth > 0)", false, nil
	}
	action := "list"
	if len(args) > 0 {
		action = strings.ToLower(strings.TrimSpace(args[0]))
		args = args[1:]
	}
	switch action {
	case "list":
		list, err := jobs.List(20)
		if err != nil {
			return "", false, err
		}
		return strings.TrimRight(tools.FormatAgentJobs(list), "\n"), false, nil
	case "status", "show":
		if len(args) == 0 {
			return "usage: /agents status <id>", false, nil
		}
		job, ok := jobs.Get(args[0])
		if !ok {
			return fmt.Sprintf("no subagent job %q", args[0]), false, nil
		}
		return strings.TrimRight(tools.FormatAgentJobDetail(job), "\n"), false, nil
	case "cancel":
		if len(args) == 0 {
			return "usage: /agents cancel <id>", false, nil
		}
		if !jobs.Cancel(args[0]) {
			return fmt.Sprintf("no running job %q", args[0]), false, nil
		}
		return fmt.Sprintf("cancellation requested for %s", args[0]), false, nil
	case "steer":
		if len(args) < 2 {
			return "usage: /agents steer <id> <message>", false, nil
		}
		message := strings.Join(args[1:], " ")
		if !jobs.Steer(args[0], message) {
			return fmt.Sprintf("no running job %q", args[0]), false, nil
		}
		return fmt.Sprintf("steering message queued for %s", args[0]), false, nil
	default:
		return "usage: /agents [list|status <id>|cancel <id>|steer <id> <message>]", false, nil
	}
}

// skillsPendingReport renders staged skill writes with their diffs.
func skillsPendingReport(s *Session) string {
	dir := skills.PendingDir(s.Opts.Skills.PrimaryDir())
	ops, err := skills.ListPendingOps(dir)
	if err != nil {
		return "skills: " + err.Error()
	}
	if len(ops) == 0 {
		return "no pending skill changes\n(stage reviewer writes with: go-agent config set skills.write_approval true)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d pending skill change(s):\n", len(ops))
	for _, op := range ops {
		fmt.Fprintf(&b, "\n%s  %s\n", op.CreatedAt.Local().Format("2006-01-02 15:04"), op.ID)
		for _, line := range strings.Split(op.Diff(), "\n") {
			b.WriteString("  ")
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	b.WriteString("\napprove: /skills approve [id|all]   discard: /skills discard [id|all]")
	return strings.TrimRight(b.String(), "\n")
}

// skillsApprove applies staged skill writes; args[0] defaults to "all".
func skillsApprove(s *Session, args []string) string {
	return applySkillsOps(s, args, true)
}

// skillsDiscard drops staged skill writes; args[0] defaults to "all".
func skillsDiscard(s *Session, args []string) string {
	return applySkillsOps(s, args, false)
}

func applySkillsOps(s *Session, args []string, approve bool) string {
	dir := skills.PendingDir(s.Opts.Skills.PrimaryDir())
	target := "all"
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		target = strings.TrimSpace(args[0])
	}
	var ops []skills.PendingOp
	var err error
	if strings.EqualFold(target, "all") {
		ops, err = skills.ListPendingOps(dir)
	} else {
		var op skills.PendingOp
		op, err = skills.LoadPendingOp(dir, target)
		ops = []skills.PendingOp{op}
	}
	if err != nil {
		return "skills: " + err.Error()
	}
	if len(ops) == 0 {
		return "no pending skill changes"
	}
	var ok, failed []string
	for _, op := range ops {
		if approve {
			if s.Opts.SkillsManager == nil {
				return "no skills manager configured"
			}
			if err := skills.ApplyPendingOp(s.Opts.SkillsManager, dir, op); err != nil {
				failed = append(failed, fmt.Sprintf("%s %s %q: %v", op.ID, op.Action, op.Name, err))
				continue
			}
			ok = append(ok, fmt.Sprintf("applied %s (%s %s)", op.ID, op.Action, op.Name))
		} else {
			if err := skills.RemovePendingOp(dir, op.ID); err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", op.ID, err))
				continue
			}
			ok = append(ok, fmt.Sprintf("discarded %s (%s %s)", op.ID, op.Action, op.Name))
		}
	}
	out := strings.Join(ok, "\n")
	if len(failed) > 0 {
		if out != "" {
			out += "\n"
		}
		out += "failed:\n  " + strings.Join(failed, "\n  ")
	}
	return out
}

func slashMemory(_ context.Context, s *Session, args []string) (string, bool, error) {
	if s == nil || s.Opts.Memory == nil {
		return "no memory store configured", false, nil
	}
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "pending":
			return memoryPendingReport(s), false, nil
		case "approve", "accept":
			return memoryApplyOps(s, args[1:], true), false, nil
		case "discard", "reject":
			return memoryApplyOps(s, args[1:], false), false, nil
		}
	}
	snap, err := s.Opts.Memory.Snapshot()
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("memory  %d/%d chars (%d%%), %d entries\nuser    %d/%d chars (%d%%), %d entries",
		snap.MemoryStats.Chars, snap.MemoryStats.Limit, snap.MemoryStats.Percent, snap.MemoryStats.EntryCount,
		snap.UserStats.Chars, snap.UserStats.Limit, snap.UserStats.Percent, snap.UserStats.EntryCount), false, nil
}

// memoryPendingReport renders staged memory writes with their diffs.
func memoryPendingReport(s *Session) string {
	dir := memory.PendingDir(s.Opts.Memory.Dir())
	ops, err := memory.ListPendingOperations(dir)
	if err != nil {
		return "memory: " + err.Error()
	}
	if len(ops) == 0 {
		return "no pending memory changes"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d pending memory change(s):\n", len(ops))
	for _, op := range ops {
		fmt.Fprintf(&b, "\n%s  %s\n", op.CreatedAt.Local().Format("2006-01-02 15:04"), op.ID)
		for _, line := range strings.Split(op.Diff(), "\n") {
			b.WriteString("  ")
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	b.WriteString("\napprove: /memory approve [id|all]   discard: /memory discard [id|all]")
	return strings.TrimRight(b.String(), "\n")
}

// memoryApplyOps applies or discards staged memory writes.
func memoryApplyOps(s *Session, args []string, approve bool) string {
	dir := memory.PendingDir(s.Opts.Memory.Dir())
	target := "all"
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		target = strings.TrimSpace(args[0])
	}
	var ops []memory.PendingOp
	var err error
	if strings.EqualFold(target, "all") {
		ops, err = memory.ListPendingOperations(dir)
	} else {
		var op memory.PendingOp
		op, err = memory.LoadPendingOperation(dir, target)
		ops = []memory.PendingOp{op}
	}
	if err != nil {
		return "memory: " + err.Error()
	}
	if len(ops) == 0 {
		return "no pending memory changes"
	}
	var ok, failed []string
	for _, op := range ops {
		if approve {
			if _, err := memory.ApplyPendingOperation(s.Opts.Memory, dir, op); err != nil {
				failed = append(failed, fmt.Sprintf("%s %s %s: %v", op.ID, op.Target, op.Action, err))
				continue
			}
			ok = append(ok, fmt.Sprintf("applied %s (%s %s)", op.ID, op.Target, op.Action))
		} else {
			if err := memory.RemovePendingOperation(dir, op.ID); err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", op.ID, err))
				continue
			}
			ok = append(ok, fmt.Sprintf("discarded %s (%s %s)", op.ID, op.Target, op.Action))
		}
	}
	out := strings.Join(ok, "\n")
	if len(failed) > 0 {
		if out != "" {
			out += "\n"
		}
		out += "failed:\n  " + strings.Join(failed, "\n  ")
	}
	return out
}

func slashYolo(_ context.Context, s *Session, args []string) (string, bool, error) {
	if s == nil || s.Opts.Guard == nil {
		return "", false, errors.New("no command guard configured")
	}
	guard := s.Opts.Guard
	if len(args) == 0 {
		if guard.Mode() == tools.ApprovalYOLO {
			guard.SetMode(tools.ApprovalAsk)
		} else {
			guard.SetMode(tools.ApprovalYOLO)
		}
	} else {
		switch strings.ToLower(args[0]) {
		case "on", "yolo", "yes", "true":
			guard.SetMode(tools.ApprovalYOLO)
		case "off", "ask", "no", "false":
			guard.SetMode(tools.ApprovalAsk)
		case "ask-all", "all", "strict":
			guard.SetMode(tools.ApprovalAskAll)
		case "deny", "deny-dangerous", "safe":
			guard.SetMode(tools.ApprovalDenyDangerous)
		default:
			return "usage: /yolo [ask|ask-all|yolo|deny]", false, nil
		}
	}
	mode := approvalModeLabel(guard.Mode())
	if guard.Mode() == tools.ApprovalYOLO {
		return "approval mode: " + mode + " (dangerous commands run without asking)", false, nil
	}
	return "approval mode: " + mode, false, nil
}

func slashSessions(ctx context.Context, s *Session, _ []string) (string, bool, error) {
	if s == nil || s.Opts.Store == nil {
		return "", false, errors.New("no session store configured")
	}
	sessions, err := s.Opts.Store.ListVisibleSessions(ctx, 10, 0)
	if err != nil {
		return "", false, err
	}
	if len(sessions) == 0 {
		return "no sessions yet", false, nil
	}
	var b strings.Builder
	b.WriteString("recent sessions:\n")
	for _, sess := range sessions {
		title := strings.TrimSpace(sess.Title)
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(&b, "  %s  %s  %s\n", shortID(sess.ID), clipLine(title, 48),
			sess.UpdatedAt.UTC().Format("2006-01-02 15:04"))
	}
	return strings.TrimRight(b.String(), "\n"), false, nil
}

func slashResume(ctx context.Context, s *Session, args []string) (string, bool, error) {
	if len(args) == 0 {
		return "usage: /resume <session-id>", false, nil
	}
	if s == nil || s.Opts.NewSessionFn == nil {
		return "", false, errors.New("resuming a session is not available in this front end")
	}
	id := strings.TrimSpace(args[0])
	runner, err := s.Opts.NewSessionFn(ctx, id)
	if err != nil {
		return "", false, err
	}
	s.Runner = runner
	return fmt.Sprintf("resumed session %s (%s/%s)", shortID(runner.SessionID()), runner.ProviderName(), runner.ModelName()), false, nil
}

func slashQuit(context.Context, *Session, []string) (string, bool, error) {
	return "bye", true, nil
}

// ---------------------------------------------------------------------------
// approval helpers
// ---------------------------------------------------------------------------

type replLine struct {
	text string
	err  error
}

// promptApprovalHandler asks a human on stderr/stdin. When lines is set (the
// plain REPL's single-reader channel), approval prompts share stdin without
// racing the main prompt loop and immediately honor ctx cancellation.
type promptApprovalHandler struct {
	in    *bufio.Reader
	lines <-chan replLine
	out   io.Writer
}

func (h *promptApprovalHandler) RequestApproval(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	fmt.Fprintf(h.out, "\n  ⚠ approval required: %s\n", req.Command)
	if detail := strings.TrimSpace(req.Detail); detail != "" {
		const maxLines = 20
		detailLines := strings.Split(detail, "\n")
		shown := detailLines
		if len(shown) > maxLines {
			shown = shown[:maxLines]
		}
		for _, line := range shown {
			fmt.Fprintf(h.out, "    %s\n", line)
		}
		if extra := len(detailLines) - len(shown); extra > 0 {
			fmt.Fprintf(h.out, "    … (+%d lines)\n", extra)
		}
	}
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		fmt.Fprintf(h.out, "    risk: %s\n", reason)
	}
	fmt.Fprint(h.out, "    [y] allow once  [a] allow session  [A] always approve  [N] deny: ")

	var line string
	if h.lines != nil {
		select {
		case res, ok := <-h.lines:
			if !ok || (res.err != nil && !errors.Is(res.err, io.EOF)) {
				return tools.DecisionDeny, nil
			}
			line = res.text
		case <-ctx.Done():
			return tools.DecisionDeny, ctx.Err()
		}
	} else {
		var err error
		line, err = h.in.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return tools.DecisionDeny, nil
		}
	}
	// Uppercase A is deliberate and enables yolo for this chat/process; keep
	// it distinguishable from lowercase a (session) before case folding.
	answer := strings.TrimSpace(line)
	if answer == "A" {
		return tools.DecisionAllowAlways, nil
	}
	switch strings.ToLower(answer) {
	case "y", "yes":
		return tools.DecisionAllowOnce, nil
	case "a", "always":
		return tools.DecisionAllowSession, nil
	case "yolo":
		return tools.DecisionAllowAlways, nil
	default:
		return tools.DecisionDeny, nil
	}
}

// safeApprovalHandler decides without a human: dangerous commands (and every
// command when the guard is in ask-all mode) are denied; ordinary ones in
// ApprovalAsk mode are allowed.
type safeApprovalHandler struct {
	guard *tools.CommandGuard
}

func (h safeApprovalHandler) RequestApproval(_ context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	if h.guard != nil && h.guard.Mode() == tools.ApprovalAskAll {
		return tools.DecisionDeny, nil
	}
	if strings.TrimSpace(req.Reason) != "" {
		return tools.DecisionDeny, nil
	}
	return tools.DecisionAllowOnce, nil
}

// stdinIsTerminal reports whether os.Stdin is an interactive device.
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// installHeadlessApproval attaches a non-TUI approval handler to guard. It
// returns a restore func, which resets the handler to nil (the guard has no
// handler getter, so the safe fail-closed default is the best restore).
func installHeadlessApproval(guard *tools.CommandGuard, in *bufio.Reader, out io.Writer) func() {
	if guard == nil {
		return func() {}
	}
	if stdinIsTerminal() && in != nil {
		guard.SetHandler(&promptApprovalHandler{in: in, out: out})
	} else {
		guard.SetHandler(safeApprovalHandler{guard: guard})
	}
	return func() { guard.SetHandler(nil) }
}

// ---------------------------------------------------------------------------
// streaming printer shared by -q and the plain REPL
// ---------------------------------------------------------------------------

// streamPrinter renders agent events in a plain, line-oriented way: assistant
// text to out, tool activity and notices to logOut.
type streamPrinter struct {
	mu       sync.Mutex
	out      io.Writer
	logOut   io.Writer
	wrote    bool
	lastByte byte
	sawError bool
}

func newStreamPrinter(out, logOut io.Writer) *streamPrinter {
	if out == nil {
		out = io.Discard
	}
	if logOut == nil {
		logOut = io.Discard
	}
	return &streamPrinter{out: out, logOut: logOut}
}

// begin resets the per-turn bookkeeping.
func (p *streamPrinter) begin() {
	p.mu.Lock()
	p.wrote = false
	p.lastByte = 0
	p.sawError = false
	p.mu.Unlock()
}

func (p *streamPrinter) sink(ev agent.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev.Type {
	case agent.EventTextDelta:
		if ev.Text == "" {
			return
		}
		_, _ = io.WriteString(p.out, ev.Text)
		p.wrote = true
		p.lastByte = ev.Text[len(ev.Text)-1]
	case agent.EventThinkingDelta:
		// Reasoning stays out of the plain transcript.
	case agent.EventToolStart:
		an := toolfmt.Analyze(ev.ToolName, ev.ToolArgs)
		line := toolfmt.Sanitize(ev.ToolName)
		if summary := toolfmt.Fit(an.Summary, 100, an.Kind); summary != "" {
			line += " " + summary
		}
		fmt.Fprintf(p.logOut, "  → %s\n", line)
	case agent.EventToolEnd:
		status := "✓"
		switch toolfmt.EndStatus(ev.ToolName, ev.ToolOutput, ev.ToolErr) {
		case toolfmt.Failed:
			status = "✗"
		case toolfmt.Cancelled:
			status = "⊘"
		}
		fmt.Fprintf(p.logOut, "  %s %s (%s)\n", status, toolfmt.Sanitize(ev.ToolName), toolfmt.Duration(ev.ToolDuration))
	case agent.EventNotice:
		fmt.Fprintf(p.logOut, "  · %s\n", ev.Text)
	case agent.EventCompressed:
		fmt.Fprintf(p.logOut, "  ⇣ %s\n", ev.Text)
	case agent.EventError:
		if ev.Err != nil {
			p.sawError = true
			fmt.Fprintf(p.logOut, "  ✗ %v\n", ev.Err)
		}
	}
}

// finish ends the stream: it guarantees a trailing newline on stdout and
// reports an error that never surfaced as an EventError.
func (p *streamPrinter) finish(turnErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.wrote && p.lastByte != '\n' {
		_, _ = io.WriteString(p.out, "\n")
		p.lastByte = '\n'
	}
	if turnErr != nil && !p.sawError && !errors.Is(turnErr, context.Canceled) {
		fmt.Fprintf(p.logOut, "  ✗ %v\n", turnErr)
	}
}

// ---------------------------------------------------------------------------
// single query (-q)
// ---------------------------------------------------------------------------

// RunSingleQuery runs one prompt through opts.Runner. Assistant text streams
// to stdout; tool activity and notices go to stderr. A non-interactive stdin
// makes the approval handler deny dangerous commands; an interactive one asks
// on stderr.
func RunSingleQuery(ctx context.Context, opts Options, prompt string, stdout, stderr io.Writer) error {
	return RunSingleQueryWithMedia(ctx, opts, prompt, nil, stdout, stderr)
}

// RunSingleQueryWithMedia is RunSingleQuery with inline images attached to the
// user turn. It is the -q entry point used with --image.
func RunSingleQueryWithMedia(ctx context.Context, opts Options, prompt string, images []llm.ImagePart, stdout, stderr io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := opts.Runner
	if runner == nil {
		return errors.New("tui: single query requires an active session")
	}
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		return errors.New("tui: empty prompt")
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
	_, err := runner.RunTurnWithMedia(ctx, prompt, images, printer.sink)
	printer.finish(err)
	return err
}

// ---------------------------------------------------------------------------
// plain REPL
// ---------------------------------------------------------------------------

// RunPlainREPL runs a line-oriented streaming REPL. It is the front end for
// --plain and for terminals that cannot host the full TUI. Ctrl+C cancels the
// turn currently running without exiting; at the idle prompt it terminates.
func RunPlainREPL(ctx context.Context, opts Options, in io.Reader, out, errOut io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}

	session := NewSession(opts)
	runner, err := session.Active()
	if err != nil {
		return err
	}

	reader := bufio.NewReader(in)
	lines := make(chan replLine)
	stopRead := make(chan struct{})
	defer close(stopRead)
	go func() {
		defer close(lines)
		for {
			raw, readErr := reader.ReadString('\n')
			if len(raw) > 0 || readErr != nil {
				select {
				case lines <- replLine{text: strings.TrimRight(raw, "\r\n"), err: readErr}:
				case <-stopRead:
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	if opts.Guard != nil {
		if stdinIsTerminal() {
			opts.Guard.SetHandler(&promptApprovalHandler{lines: lines, out: errOut})
		} else {
			opts.Guard.SetHandler(safeApprovalHandler{guard: opts.Guard})
		}
		defer opts.Guard.SetHandler(nil)
	}

	fmt.Fprintf(out, "go-agent · %s/%s · session %s · approval %s\n",
		runner.ProviderName(), runner.ModelName(), shortID(runner.SessionID()),
		approvalModeLabel(guardMode(opts.Guard)))
	fmt.Fprintln(out, "type /help for commands, /quit to exit; Ctrl+C cancels a running turn")
	fmt.Fprintln(out)

	printer := newStreamPrinter(out, errOut)
	skipExpand := false
	// @url: uses its own cached WebExtractTool instance; nil when the web is
	// disabled, which turns @url into a notice.
	urlFetch := newURLExtract(opts.Config)

	// Idle curator: one pass per idle window, off the read loop. It never runs
	// while a turn is in flight, and it stops with the REPL context.
	var idleCurator *replIdleCurator
	if opts.Curator != nil && opts.Config != nil && opts.Config.Skills.Curate.IdleMinutes > 0 {
		idleCurator = startREPLIdleCurator(ctx, opts.Curator,
			time.Duration(opts.Config.Skills.Curate.IdleMinutes)*time.Minute)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprint(out, "> ")

		// At the idle prompt on a TTY, SIGINT exits the REPL cleanly; mid-turn
		// SIGINT is handled inside runTurnWithInterrupt without quitting.
		var idleSig chan os.Signal
		if stdinIsTerminal() {
			idleSig = make(chan os.Signal, 1)
			signal.Notify(idleSig, os.Interrupt)
		}
		var (
			res replLine
			ok  bool
		)
		select {
		case <-ctx.Done():
			if idleSig != nil {
				signal.Stop(idleSig)
			}
			fmt.Fprintln(out)
			return ctx.Err()
		case <-idleSig:
			signal.Stop(idleSig)
			fmt.Fprintln(out)
			return nil
		case res, ok = <-lines:
			if idleSig != nil {
				signal.Stop(idleSig)
			}
		}
		if !ok {
			fmt.Fprintln(out)
			return nil
		}
		if idleCurator != nil {
			idleCurator.ping()
		}
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			fmt.Fprintln(out)
			return res.err
		}
		line := strings.TrimSpace(res.text)
		if line == "" {
			if errors.Is(res.err, io.EOF) {
				fmt.Fprintln(out)
				return nil
			}
			continue
		}
		skipExpand = false

		if isRetryCommand(line) {
			// /retry undoes the newest turn and immediately re-runs its prompt;
			// it must bypass the synchronous slash dispatcher. The stored
			// prompt is already expanded, so @ references must not expand
			// again.
			retryPrompt, undoErr := UndoForRetry(ctx, session)
			switch {
			case errors.Is(undoErr, store.ErrNotFound):
				fmt.Fprintln(out, "nothing to retry")
				continue
			case undoErr != nil:
				fmt.Fprintf(errOut, "  ✗ %v\n", undoErr)
				continue
			case strings.TrimSpace(retryPrompt) == "":
				fmt.Fprintln(out, "nothing to retry")
				continue
			}
			fmt.Fprintf(errOut, "  ↻ retrying: %s\n", clipLine(retryPrompt, 100))
			line = retryPrompt
			skipExpand = true
		} else if cmd, ok := replSkillCommand(session, line); ok {
			// /<skill> [args] loads the skill's instructions into the turn;
			// the composed prompt is literal text and must not expand @ refs.
			prompt, skillErr := replSkillPrompt(ctx, session, cmd, line)
			if skillErr != nil {
				fmt.Fprintf(errOut, "  ✗ %v\n", skillErr)
				continue
			}
			fmt.Fprintf(errOut, "  ⚡ skill %s\n", cmd.Skill.Name)
			line = prompt
			skipExpand = true
		} else if handled, output, quit, cmdErr := HandleSlashCommand(ctx, session, line); handled {
			if output != "" {
				fmt.Fprintln(out, output)
			}
			if cmdErr != nil {
				fmt.Fprintf(errOut, "  ✗ %v\n", cmdErr)
			}
			if quit {
				return nil
			}
			continue
		}

		runner, err = session.Active()
		if err != nil {
			return err
		}

		if !skipExpand {
			expanded := newRefExpander(replWorkDir(opts)).withURLFetch(urlFetch, func(raw string) {
				fmt.Fprintf(errOut, "  ⌛ fetching %s…\n", raw)
			}).expand(ctx, line)
			for _, notice := range expanded.Notices {
				fmt.Fprintf(errOut, "  %s\n", notice)
			}
			line = expanded.Prompt
		}

		if idleCurator != nil {
			idleCurator.setBusy(true)
		}
		interrupted, turnErr := runTurnWithInterrupt(ctx, runner, line, printer)
		if idleCurator != nil {
			idleCurator.setBusy(false)
			idleCurator.ping()
		}
		if interrupted {
			fmt.Fprintln(errOut, "  ⎿ interrupted")
		}
		if turnErr != nil {
			if reset, resetErr := session.ResetDeleted(ctx); reset {
				fmt.Fprintln(errOut, "  (the stored session was deleted; started a new session — resend your message)")
			} else if resetErr != nil {
				fmt.Fprintf(errOut, "  ✗ starting a new session: %v\n", resetErr)
			}
		}
	}
}

// replWorkDir resolves the @ reference workspace for the plain REPL.
func replWorkDir(opts Options) string {
	if wd := strings.TrimSpace(opts.WorkDir); wd != "" {
		return wd
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

// runTurnWithInterrupt runs one turn, cancelling it when the process receives
// SIGINT. It reports whether the turn was interrupted by that signal, plus the
// turn error so the caller can recover from a deleted session.
func runTurnWithInterrupt(ctx context.Context, runner *agent.SessionRunner, prompt string, printer *streamPrinter) (bool, error) {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	stop := make(chan struct{})
	var mu sync.Mutex
	wasInterrupted := false
	go func() {
		select {
		case <-sigCh:
			mu.Lock()
			wasInterrupted = true
			mu.Unlock()
			cancel()
		case <-stop:
		}
	}()

	printer.begin()
	_, err := runner.RunTurn(turnCtx, prompt, printer.sink)
	printer.finish(err)
	close(stop)

	mu.Lock()
	interruptedBySignal := wasInterrupted
	mu.Unlock()
	if interruptedBySignal && ctx.Err() == nil {
		return true, err
	}
	return errors.Is(err, context.Canceled) && ctx.Err() == nil, err
}

// ---------------------------------------------------------------------------
// small formatting helpers (shared with the TUI)
// ---------------------------------------------------------------------------

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "—"
	}
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func approvalModeLabel(mode tools.ApprovalMode) string {
	switch mode {
	case tools.ApprovalYOLO:
		return "YOLO"
	case tools.ApprovalAskAll:
		return "ASK-ALL"
	case tools.ApprovalDenyDangerous:
		return "DENY"
	case tools.ApprovalPlan:
		return "PLAN"
	default:
		return "ASK"
	}
}

func guardMode(guard *tools.CommandGuard) tools.ApprovalMode {
	if guard == nil {
		return tools.ApprovalDenyDangerous
	}
	return guard.Mode()
}

// formatCount renders a token count compactly (1234 → 1.2k).
func formatCount(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "0ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}

// clipLine collapses whitespace and truncates to max display runes.
func clipLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 || len([]rune(s)) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max-1]) + "…"
}

// replIdleCurator runs one curator pass per idle window in the plain REPL. It
// lives off the read loop, refuses to run while a turn is in flight, and stops
// when the REPL context ends.
type replIdleCurator struct {
	cur      *curator.Curator
	activity chan struct{}
	busy     atomic.Bool
}

func startREPLIdleCurator(ctx context.Context, cur *curator.Curator, idle time.Duration) *replIdleCurator {
	r := &replIdleCurator{cur: cur, activity: make(chan struct{}, 1)}
	go func() {
		timer := time.NewTimer(idle)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idle)
			case <-timer.C:
				if !r.busy.Load() {
					_, _ = r.cur.Run(ctx, curator.RunOptions{Trigger: curator.TriggerIdle})
				}
				timer.Reset(idle)
			}
		}
	}()
	return r
}

// ping restarts the idle window (non-blocking; one pending ping suffices).
func (r *replIdleCurator) ping() {
	select {
	case r.activity <- struct{}{}:
	default:
	}
}

func (r *replIdleCurator) setBusy(busy bool) { r.busy.Store(busy) }
