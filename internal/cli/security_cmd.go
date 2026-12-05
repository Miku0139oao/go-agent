package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// newSecurityCmd groups the security-policy helper commands.
func newSecurityCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "security",
		Short: "Inspect and edit security-policy helpers",
	}

	allowCodeCmd := &cobra.Command{
		Use:   "allow-code <file.go>",
		Short: "Sign a Go source file so run_go skips approval for that exact source",
		Long: `Sign a Go source file so run_go skips approval for that exact source.

The file's SHA-256 digest is appended to security.allow_go_code in config.yaml.
run_go hashes the script source the same way (CRLF normalized to LF, outer
whitespace trimmed), so identical source runs without approval in ask and
deny-dangerous modes while any edit to the source asks again. ask-all still
asks about every call, plan mode still refuses, and security.network=off still
keeps the script bridge's web tools away. There are no globs: a digest pins
exactly one source.`,
		Args: cobra.ExactArgs(1),
		RunE: runSecurityAllowCode,
	}

	cmd.AddCommand(allowCodeCmd)
	return cmd
}

func runSecurityAllowCode(cmd *cobra.Command, args []string) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	path := strings.TrimSpace(args[0])
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("security: read %s: %w", path, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return fmt.Errorf("security: %s is empty", path)
	}
	hash := tools.GoCodeHash(string(data))

	cfg, _, err := config.Load(paths.Home)
	if err != nil {
		return err
	}
	for _, existing := range cfg.Security.AllowGoCode {
		if strings.EqualFold(strings.TrimSpace(existing), hash) {
			fmt.Fprintf(cmd.OutOrStdout(), "%s is already signed: %s\n", path, hash)
			return nil
		}
	}
	cfg.Security.AllowGoCode = append(cfg.Security.AllowGoCode, hash)
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := config.Save(paths.ConfigFile, cfg); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "signed %s\n  %s\n  appended to security.allow_go_code in %s\n", path, hash, paths.ConfigFile)
	return nil
}
