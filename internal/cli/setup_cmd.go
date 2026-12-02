package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
)

// Discord API details used by the guided setup probe and invite link.
const (
	discordApplicationURL   = "https://discord.com/api/v10/applications/@me"
	discordProbeUserAgent   = "DiscordBot (https://github.com/Miku0139oao/go-agent, 0.1)"
	discordInviteURL        = "https://discord.com/oauth2/authorize?client_id=%s&permissions=274877975552&scope=bot"
	discordProbeTimeout     = 10 * time.Second
	discordMessageContentIn = int64(1) << 18 // GATEWAY_MESSAGE_CONTENT
	discordMessageContentLt = int64(1) << 19 // GATEWAY_MESSAGE_CONTENT_LIMITED
)

// discordBotInfo is the subset of GET /applications/@me that setup displays.
type discordBotInfo struct {
	AppID                string
	Name                 string
	OwnerID              string
	MessageContentIntent bool
}

// discordProbeFunc validates a bot token and reads the application metadata.
// Tests replace it to avoid network access.
var discordProbeFunc = probeDiscordApplication

// probeDiscordApplication calls the Discord API with the bot token and
// extracts the app id/name, owner id and whether the Message Content intent is
// enabled. Errors never contain the token.
func probeDiscordApplication(ctx context.Context, token string) (discordBotInfo, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return discordBotInfo{}, errors.New("empty bot token")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, discordProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discordApplicationURL, nil)
	if err != nil {
		return discordBotInfo{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("User-Agent", discordProbeUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return discordBotInfo{}, fmt.Errorf("request discord API: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return discordBotInfo{}, fmt.Errorf("read discord response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return discordBotInfo{}, fmt.Errorf("discord API returned HTTP %d (is this a bot token?)", resp.StatusCode)
	}

	var payload struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Flags int64  `json:"flags"`
		Owner struct {
			ID string `json:"id"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return discordBotInfo{}, fmt.Errorf("parse discord response: %w", err)
	}
	return discordBotInfo{
		AppID:                payload.ID,
		Name:                 payload.Name,
		OwnerID:              payload.Owner.ID,
		MessageContentIntent: payload.Flags&(discordMessageContentIn|discordMessageContentLt) != 0,
	}, nil
}

// newSetupCmd builds the guided first-time setup wizard. The root command does
// not register it yet; the caller adds `newSetupCmd()` when ready.
func newSetupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "setup",
		Short: "Guided first-time setup for provider, model, safety and gateways",
		Long: `Walk through a short, friendly configuration wizard.

It writes ~/.go-agent/config.yaml, SOUL.md and .env (or the --home directory),
reusing any existing settings as the defaults so re-running it is safe.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSetup(cmd)
		},
	}
}

// runSetup walks the beginner through six configuration steps and saves the
// result. All reads go through cmd.InOrStdin and all writes to
// cmd.OutOrStdout so the wizard is testable with plain readers and buffers.
func runSetup(cmd *cobra.Command) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	out := cmd.OutOrStdout()
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return err
	}
	cfg, _, err := config.Load(paths.Home)
	if err != nil {
		return fmt.Errorf("load existing configuration: %w", err)
	}
	prompt := newSetupPrompt(cmd.InOrStdin(), out)
	envUpdates := make(map[string]string)

	fmt.Fprintln(out, "Welcome to go-agent! This wizard sets everything up in about two minutes.")
	fmt.Fprintln(out, "Press Enter to accept any [default].")
	fmt.Fprintln(out)

	// Step 1 — home directory, SOUL.md.
	fmt.Fprintln(out, "Step 1/6 — Home directory")
	fmt.Fprintf(out, "  home: %s\n", paths.Home)
	wroteSoul, err := writeFileIfAllowed(paths.SoulFile,
		strings.TrimRight(agent.DefaultSoulPrompt, "\n")+"\n", false)
	if err != nil {
		return err
	}
	if wroteSoul {
		fmt.Fprintln(out, "  wrote SOUL.md (your agent's personality; edit it any time)")
	} else {
		fmt.Fprintln(out, "  kept existing SOUL.md")
	}

	// Step 2 — provider, endpoint, model, reasoning effort and API key.
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Step 2/6 — LLM provider & model")
	existingProvider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	choice, err := prompt.choose("Choose your provider:", providerChoice(existingProvider), []string{
		"OpenAI (default model: gpt-4o)",
		"Anthropic Claude (default model: claude-sonnet-4-5)",
		"OpenRouter (OpenAI-compatible, base_url: https://openrouter.ai/api/v1)",
		"Custom OpenAI-compatible endpoint (Ollama, vLLM, a relay, ...)",
	})
	if err != nil {
		return err
	}
	preset := providerPresets[choice-1]
	targetProvider := preset.Provider
	if choice == 4 && (existingProvider == "ollama" || existingProvider == "lmstudio" || existingProvider == "custom") {
		targetProvider = existingProvider
	}
	sameProvider := existingProvider == targetProvider

	defaultModel := preset.DefaultModel
	if sameProvider && strings.TrimSpace(cfg.Model) != "" {
		defaultModel = cfg.Model
	}
	baseDefault := preset.DefaultBaseURL
	if sameProvider {
		baseDefault = strings.TrimSpace(cfg.BaseURL)
	}

	baseLabel := "Base URL (leave empty to use the default endpoint)"
	if choice == 3 || choice == 4 {
		baseLabel = "Base URL"
	}
	baseURL, err := prompt.ask(baseLabel, baseDefault)
	if err != nil {
		return err
	}
	if baseURL == "-" || strings.EqualFold(baseURL, "none") {
		baseURL = ""
	}

	model, err := prompt.ask("Model", defaultModel)
	if err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		model = config.DefaultModel
	}

	effortDefault := normalizeReasoningEffort(cfg.ReasoningEffort)
	effort, err := prompt.ask("Reasoning effort (off / low / medium / high / xhigh / max)", effortDefault)
	if err != nil {
		return err
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	switch effort {
	case "off", "low", "medium", "high", "xhigh", "max":
	default:
		fmt.Fprintf(out, "  unrecognized effort %q; using off\n", effort)
		effort = "off"
	}

	keyEnv := preset.KeyEnv
	if sameProvider && strings.TrimSpace(cfg.APIKeyEnv) != "" {
		keyEnv = strings.TrimSpace(cfg.APIKeyEnv)
	}
	apiKey, err := prompt.secret(fmt.Sprintf(
		"API key for %s (input hidden; Enter keeps the current %s)", preset.Label, keyEnv))
	if err != nil {
		return err
	}
	if apiKey != "" {
		envUpdates[keyEnv] = apiKey
		fmt.Fprintf(out, "  queued %s for %s\n", keyEnv, paths.EnvFile)
	} else if strings.TrimSpace(cfg.Env.Get(keyEnv)) != "" {
		fmt.Fprintf(out, "  keeping the existing %s\n", keyEnv)
	} else {
		fmt.Fprintf(out, "  no key entered; add %s to %s before chatting\n", keyEnv, paths.EnvFile)
	}

	cfg.Provider = targetProvider
	cfg.BaseURL = strings.TrimSpace(baseURL)
	cfg.Model = strings.TrimSpace(model)
	cfg.ReasoningEffort = effort

	// Step 3 — approval mode and background learning.
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Step 3/6 — Safety & learning")
	approvalModes := []string{
		config.ApprovalAsk,
		config.ApprovalAskAll,
		config.ApprovalDenyDangerous,
		config.ApprovalYOLO,
	}
	approvalChoice, err := prompt.choose("How should shell commands be gated?",
		approvalIndex(cfg.ApprovalMode), []string{
			"ask (recommended: safe commands run, dangerous commands prompt)",
			"ask-all (every command prompts for approval)",
			"deny-dangerous (safe commands run, dangerous commands are refused)",
			"yolo (every command runs without prompting)",
		})
	if err != nil {
		return err
	}
	cfg.ApprovalMode = approvalModes[approvalChoice-1]

	cfg.Memory.BackgroundReview, err = prompt.yesNo(
		"Enable background auto-learning review (the agent updates MEMORY.md/USER.md between turns)?",
		cfg.Memory.BackgroundReview)
	if err != nil {
		return err
	}

	// Step 4 — optional Discord bot.
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Step 4/6 — Discord bot (optional)")
	setupDiscord, err := prompt.yesNo("Set up the Discord bot gateway?", cfg.Gateway.Discord.Enabled)
	if err != nil {
		return err
	}
	if setupDiscord {
		fmt.Fprintln(out, "  Two toggles in https://discord.com/developers/applications:")
		fmt.Fprintln(out, "    1. Bot -> Privileged Gateway Intents: Message Content Intent = ON")
		fmt.Fprintln(out, "    2. Bot -> Authorization Flow: Requires OAuth2 Code Grant = OFF")

		discord := cfg.Gateway.Discord
		discord.Enabled = true
		envName := strings.TrimSpace(discord.TokenEnv)
		if envName == "" {
			envName = config.DefaultDiscordTokenEnv
		}
		enteredToken, err := prompt.secret("Discord bot token (input hidden; Enter keeps the current token)")
		if err != nil {
			return err
		}
		probeToken := enteredToken
		if enteredToken != "" {
			envUpdates[envName] = enteredToken
		} else {
			probeToken = strings.TrimSpace(cfg.Env.Get(envName))
		}
		suggestedIDs := strings.Join(discord.AllowedUserIDs, ", ")
		if probeToken != "" {
			info, probeErr := discordProbeFunc(ctx, probeToken)
			if probeErr != nil {
				fmt.Fprintf(out, "  warning: could not verify the bot token: %v\n", probeErr)
				fmt.Fprintf(out, "           the gateway will still read %s from .env\n", envName)
			} else {
				fmt.Fprintf(out, "  connected as %s (app id %s)\n", info.Name, info.AppID)
				if !info.MessageContentIntent {
					fmt.Fprintln(out, "  WARNING: Message Content Intent is OFF for this bot.")
					fmt.Fprintln(out, "           Enable Bot -> Privileged Gateway Intents -> Message Content Intent,")
					fmt.Fprintln(out, "           or the bot will not see normal server messages.")
				}
				if info.AppID != "" {
					fmt.Fprintf(out, "  invite URL (minimal permissions):\n    %s\n",
						fmt.Sprintf(discordInviteURL, info.AppID))
				}
				if suggestedIDs == "" && info.OwnerID != "" {
					suggestedIDs = info.OwnerID
				}
			}
		} else {
			fmt.Fprintf(out, "  no token entered; add %s to %s later\n", envName, paths.EnvFile)
		}

		allowed, err := prompt.ask(
			"Allowed Discord user IDs (comma separated; only these users may talk to the agent)", suggestedIDs)
		if err != nil {
			return err
		}
		discord.AllowedUserIDs = splitCSV(allowed)
		cfg.Gateway.Discord = discord
	} else {
		cfg.Gateway.Discord.Enabled = false
	}

	// Step 5 — optional WhatsApp.
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Step 5/6 — WhatsApp (optional)")
	wasWhatsAppEnabled := cfg.Gateway.WhatsApp.Enabled
	setupWhatsApp, err := prompt.yesNo("Set up the WhatsApp gateway?", wasWhatsAppEnabled)
	if err != nil {
		return err
	}
	runWhatsAppLogin := false
	if setupWhatsApp {
		whatsapp := cfg.Gateway.WhatsApp
		whatsapp.Enabled = true
		whatsapp.AllowSelfChat, err = prompt.yesNo(
			"Allow self-chat (message yourself to talk to the agent; recommended)",
			whatsapp.AllowSelfChat || !wasWhatsAppEnabled)
		if err != nil {
			return err
		}
		phones, err := prompt.ask(
			"Allowed phone numbers (comma separated, international format; optional)",
			strings.Join(whatsapp.AllowedPhones, ", "))
		if err != nil {
			return err
		}
		whatsapp.AllowedPhones = splitCSV(phones)
		runWhatsAppLogin, err = prompt.yesNo("Pair this WhatsApp account now (scan a QR code)?", false)
		if err != nil {
			return err
		}
		cfg.Gateway.WhatsApp = whatsapp
	} else {
		cfg.Gateway.WhatsApp.Enabled = false
	}

	// Step 6 — save and print next steps.
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Step 6/6 — Save")
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	fmt.Fprintf(out, "  saved %s\n", paths.ConfigFile)
	if err := updateEnvFile(paths.EnvFile, envUpdates); err != nil {
		return err
	}
	if len(envUpdates) > 0 {
		fmt.Fprintf(out, "  updated %s (mode 0600)\n", paths.EnvFile)
	}

	printSetupSummary(out, paths, cfg)

	if runWhatsAppLogin {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "Pairing WhatsApp...")
		if err := gateway.LoginWhatsAppQR(ctx, paths.WhatsAppDB, out); err != nil {
			return fmt.Errorf("whatsapp pairing: %w", err)
		}
	}
	return nil
}

// printSetupSummary prints the saved settings without any secret values.
func printSetupSummary(out io.Writer, paths config.Paths, cfg *config.Config) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Setup complete.")
	fmt.Fprintf(out, "  home:      %s\n", paths.Home)
	fmt.Fprintf(out, "  provider:  %s\n", cfg.Provider)
	fmt.Fprintf(out, "  model:     %s\n", cfg.Model)
	if strings.TrimSpace(cfg.BaseURL) != "" {
		fmt.Fprintf(out, "  base url:  %s\n", cfg.BaseURL)
	}
	fmt.Fprintf(out, "  reasoning: %s\n", dash(cfg.ReasoningEffort))
	fmt.Fprintf(out, "  approval:  %s\n", cfg.ApprovalMode)
	fmt.Fprintf(out, "  learning:  background review %s\n", boolLabel(cfg.Memory.BackgroundReview))
	if cfg.Gateway.Discord.Enabled {
		fmt.Fprintf(out, "  discord:   enabled (%d allowed user id(s))\n", len(cfg.Gateway.Discord.AllowedUserIDs))
	} else {
		fmt.Fprintln(out, "  discord:   disabled")
	}
	if cfg.Gateway.WhatsApp.Enabled {
		fmt.Fprintf(out, "  whatsapp:  enabled (self-chat %s, %d allowed phone(s))\n",
			boolLabel(cfg.Gateway.WhatsApp.AllowSelfChat), len(cfg.Gateway.WhatsApp.AllowedPhones))
	} else {
		fmt.Fprintln(out, "  whatsapp:  disabled")
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Next steps:")
	fmt.Fprintln(out, "  go-agent                 # start the full-screen chat")
	fmt.Fprintln(out, "  go-agent -q \"hello\"      # ask one question headlessly")
	fmt.Fprintln(out, "  go-agent gateway start   # run WhatsApp/Discord + scheduled jobs")
}

// providerPreset maps a menu entry to the configuration values it implies.
type providerPreset struct {
	Provider       string
	Label          string
	DefaultModel   string
	DefaultBaseURL string
	KeyEnv         string
}

var providerPresets = []providerPreset{
	{Provider: "openai", Label: "OpenAI", DefaultModel: config.DefaultModel, KeyEnv: "OPENAI_API_KEY"},
	{Provider: "anthropic", Label: "Anthropic Claude", DefaultModel: "claude-sonnet-4-5", KeyEnv: "ANTHROPIC_API_KEY"},
	{Provider: "openrouter", Label: "OpenRouter", DefaultModel: "openai/gpt-4o",
		DefaultBaseURL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY"},
	{Provider: "custom", Label: "custom OpenAI-compatible endpoint", DefaultModel: config.DefaultModel,
		DefaultBaseURL: "http://localhost:11434/v1", KeyEnv: "OPENAI_API_KEY"},
}

// providerChoice maps a configured provider onto its menu number.
func providerChoice(provider string) int {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic":
		return 2
	case "openrouter":
		return 3
	case "openai", "":
		return 1
	default:
		return 4
	}
}

// approvalIndex maps a configured approval mode onto its menu number.
func approvalIndex(mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.ApprovalAskAll:
		return 2
	case config.ApprovalDenyDangerous:
		return 3
	case config.ApprovalYOLO:
		return 4
	default:
		return 1
	}
}

// normalizeReasoningEffort returns one of the menu values for an existing
// setting.
func normalizeReasoningEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return "off"
	}
}

// splitCSV splits a comma-separated list, trimming whitespace and dropping
// empty entries.
func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// setupPrompt reads answers from in and writes prompts to out.
type setupPrompt struct {
	file   *os.File
	reader *bufio.Reader
	out    io.Writer
}

// newSetupPrompt wraps a reader; when it is a terminal file the secret prompt
// can read without echoing.
func newSetupPrompt(in io.Reader, out io.Writer) *setupPrompt {
	if in == nil {
		in = strings.NewReader("")
	}
	p := &setupPrompt{reader: bufio.NewReader(in), out: out}
	if f, ok := in.(*os.File); ok {
		p.file = f
	}
	return p
}

// readLine returns one trimmed input line. EOF is treated as an empty answer so
// piped or exhausted input always falls back to the default.
func (p *setupPrompt) readLine() (string, error) {
	line, err := p.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// ask prompts for a value with an optional default.
func (p *setupPrompt) ask(label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(p.out, "  %s [%s]: ", label, def)
	} else {
		fmt.Fprintf(p.out, "  %s: ", label)
	}
	value, err := p.readLine()
	if err != nil {
		return "", err
	}
	if value == "" {
		return def, nil
	}
	return value, nil
}

// secret prompts for a hidden value on terminals and a plain line elsewhere.
func (p *setupPrompt) secret(label string) (string, error) {
	fmt.Fprintf(p.out, "  %s: ", label)
	if p.file != nil && p.reader.Buffered() == 0 && term.IsTerminal(int(p.file.Fd())) {
		data, err := term.ReadPassword(int(p.file.Fd()))
		fmt.Fprintln(p.out)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	return p.readLine()
}

// yesNo prompts for a yes/no answer with a default.
func (p *setupPrompt) yesNo(label string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	fmt.Fprintf(p.out, "  %s [%s]: ", label, hint)
	value, err := p.readLine()
	if err != nil {
		return def, err
	}
	switch strings.ToLower(value) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	default:
		fmt.Fprintf(p.out, "  unrecognized answer %q; using %s\n", value, yesNoWord(def))
		return def, nil
	}
}

// choose prints a numbered menu and returns the selected 1-based number.
func (p *setupPrompt) choose(label string, def int, options []string) (int, error) {
	fmt.Fprintf(p.out, "  %s\n", label)
	for i, option := range options {
		fmt.Fprintf(p.out, "    %d) %s\n", i+1, option)
	}
	fmt.Fprintf(p.out, "  choice [%d]: ", def)
	value, err := p.readLine()
	if err != nil {
		return def, err
	}
	if value == "" {
		return def, nil
	}
	n, convErr := strconv.Atoi(value)
	if convErr != nil || n < 1 || n > len(options) {
		fmt.Fprintf(p.out, "  unrecognized choice %q; using %d\n", value, def)
		return def, nil
	}
	return n, nil
}

// yesNoWord renders a default for informational messages.
func yesNoWord(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// updateEnvFile merges updates into an existing .env file, preserving every
// untouched line (comments included), creating the file when needed, and
// enforcing 0600 permissions. Nothing is written for an empty update set.
func updateEnvFile(path string, updates map[string]string) error {
	if len(updates) == 0 {
		return nil
	}
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, err)
	}

	seen := make(map[string]struct{}, len(updates))
	var lines []string
	if len(existing) > 0 {
		for _, raw := range strings.Split(string(existing), "\n") {
			line := strings.TrimSuffix(raw, "\r")
			key, export, ok := envLineKey(line)
			if ok {
				if value, hit := updates[key]; hit {
					prefix := ""
					if export {
						prefix = "export "
					}
					lines = append(lines, prefix+key+"="+quoteEnvValue(value))
					seen[key] = struct{}{}
					continue
				}
			}
			lines = append(lines, line)
		}
	}

	missing := make([]string, 0, len(updates))
	for key := range updates {
		if _, ok := seen[key]; !ok {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, key := range missing {
		lines = append(lines, key+"="+quoteEnvValue(updates[key]))
	}

	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	content := []byte(strings.Join(lines, "\n") + "\n")
	tmp, err := os.CreateTemp(dir, ".env.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp %s: %w", path, err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	cleanup = false
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// envLineKey parses KEY=VALUE lines, reporting the key and whether an "export"
// prefix was present. Comments and blank lines return ok=false.
func envLineKey(line string) (key string, export bool, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false, false
	}
	if strings.HasPrefix(trimmed, "export") && len(trimmed) > len("export") && (trimmed[6] == ' ' || trimmed[6] == '\t') {
		trimmed = strings.TrimSpace(trimmed[6:])
		export = true
	}
	candidate, _, found := strings.Cut(trimmed, "=")
	if !found {
		return "", false, false
	}
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", false, false
	}
	for _, r := range candidate {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return "", false, false
		}
	}
	return candidate, export, true
}

// quoteEnvValue quotes values that would otherwise break the .env dialect.
func quoteEnvValue(value string) string {
	if value == "" {
		return ""
	}
	if !strings.ContainsAny(value, " \t#'\"") {
		return value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}
