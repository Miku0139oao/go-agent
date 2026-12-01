package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
)

// defaultEnvTemplate is written by `go-agent config init`. Real process
// environment variables always take precedence over this file.
const defaultEnvTemplate = `# go-agent secrets.
# Process environment variables take precedence over values in this file.
# Uncomment the providers and integrations you use.

# OPENAI_API_KEY=
# ANTHROPIC_API_KEY=
# OPENROUTER_API_KEY=
# DISCORD_BOT_TOKEN=
# TAVILY_API_KEY=
# BRAVE_API_KEY=
`

// secretKeyPattern matches environment/header names whose values must never be
// echoed by `config show`.
var secretKeyPattern = regexp.MustCompile(`(?i)(token|secret|password|passwd|api[-_]?key|authorization|auth)`)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Initialize, inspect and edit go-agent configuration",
	}

	var force bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create the home directory, config.yaml, SOUL.md and a .env template",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConfigInit(cmd, force)
		},
	}
	initCmd.Flags().BoolVar(&force, "force", false, "overwrite existing files")

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Print the effective configuration (secrets are never shown)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConfigShow(cmd)
		},
	}

	getCmd := &cobra.Command{
		Use:   "get <dot.key>",
		Short: "Print one configuration value",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigGet(cmd, args[0])
		},
	}

	setCmd := &cobra.Command{
		Use:   "set <dot.key> <value>",
		Short: "Validate and set one configuration value",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigSet(cmd, args[0], args[1])
		},
	}

	cmd.AddCommand(initCmd, showCmd, getCmd, setCmd)
	return cmd
}

// runConfigInit creates the home layout and starter files.
func runConfigInit(cmd *cobra.Command, force bool) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return err
	}
	out := cmd.OutOrStdout()

	files := []struct {
		path    string
		content string
		label   string
		mode    fs.FileMode
	}{
		{paths.ConfigFile, config.DefaultYAML(), "config.yaml", 0o644},
		{paths.SoulFile, strings.TrimRight(agent.DefaultSoulPrompt, "\n") + "\n", "SOUL.md", 0o644},
		{paths.EnvFile, defaultEnvTemplate, ".env", 0o600},
	}
	for _, f := range files {
		wrote, err := writeFileIfAllowedMode(f.path, f.content, force, f.mode)
		if err != nil {
			return err
		}
		if wrote {
			fmt.Fprintf(out, "wrote   %s\n", f.path)
		} else {
			fmt.Fprintf(out, "kept    %s (already exists; use --force to overwrite)\n", f.path)
		}
	}

	fmt.Fprintf(out, "\nhome: %s\n", paths.Home)
	fmt.Fprintln(out, "next: add your API key to .env, then run `go-agent` (or `go-agent -q \"hello\"`).")
	return nil
}

// writeFileIfAllowed writes content unless the file exists and force is false.
// It reports whether it wrote.
func writeFileIfAllowed(path, content string, force bool) (bool, error) {
	return writeFileIfAllowedMode(path, content, force, 0o644)
}

func writeFileIfAllowedMode(path, content string, force bool, mode fs.FileMode) (bool, error) {
	if !force {
		switch _, err := os.Stat(path); {
		case err == nil:
			return false, nil
		case !errors.Is(err, fs.ErrNotExist):
			return false, fmt.Errorf("stat %s: %w", path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	if mode == 0o600 {
		_ = os.Chmod(path, 0o600)
	}
	return true, nil
}

// runConfigShow prints the effective configuration with secret-looking map
// values redacted.
func runConfigShow(cmd *cobra.Command) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	cfg, _, err := config.Load(home)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(sanitizedConfig(cfg))
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "# effective configuration")
	_, err = out.Write(data)
	return err
}

// sanitizedConfig deep-copies the MCP server maps and redacts values under
// secret-looking keys. Config itself never stores API keys; MCP server env and
// headers are the only places literal secrets can appear.
func sanitizedConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return config.DefaultConfig()
	}
	out := *cfg
	if len(cfg.MCPServers) == 0 {
		return &out
	}
	out.MCPServers = make(map[string]config.MCPServerConfig, len(cfg.MCPServers))
	for name, server := range cfg.MCPServers {
		if len(server.Env) > 0 {
			env := make(map[string]string, len(server.Env))
			for k, v := range server.Env {
				env[k] = redactSecret(k, v)
			}
			server.Env = env
		}
		if len(server.Headers) > 0 {
			headers := make(map[string]string, len(server.Headers))
			for k, v := range server.Headers {
				headers[k] = redactSecret(k, v)
			}
			server.Headers = headers
		}
		out.MCPServers[name] = server
	}
	return &out
}

// redactSecret hides values whose key looks like a credential.
func redactSecret(key, value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	if secretKeyPattern.MatchString(key) {
		return "***"
	}
	return value
}

// runConfigGet prints one effective configuration value (with secrets redacted).
func runConfigGet(cmd *cobra.Command, dotPath string) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	cfg, _, err := config.Load(home)
	if err != nil {
		return err
	}
	value, err := config.GetField(sanitizedConfig(cfg), dotPath)
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), value)
	return nil
}

// runConfigSet validates and atomically saves one configuration value.
func runConfigSet(cmd *cobra.Command, dotPath, value string) error {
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
		return err
	}
	if err := config.SetField(cfg, dotPath, value); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	effective, err := config.GetField(cfg, dotPath)
	if err != nil {
		effective = value
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s = %s\n", dotPath, effective)
	return nil
}
