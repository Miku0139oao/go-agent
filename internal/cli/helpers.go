package cli

import (
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go-agent/internal/config"
	"go-agent/internal/skills"
	"go-agent/internal/store"
)

// newSkillsLoader builds a skills loader from the effective configuration.
func newSkillsLoader(cfg *config.Config, paths config.Paths) *skills.Loader {
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	return skills.NewLoader(paths.SkillsDir, cfg.Skills.ExtraDirs, cfg.Skills.Disabled)
}

// openStoreOnly opens state.db for commands that need nothing else. It ensures
// the home layout exists first.
func openStoreOnly(cmd *cobra.Command) (*store.Store, config.Paths, error) {
	paths := config.NewPaths(homeFromCmd(cmd))
	if err := paths.EnsureDirs(); err != nil {
		return nil, paths, err
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		return nil, paths, err
	}
	return st, paths, nil
}

// loadConfigForHome loads config.yaml plus .env for read-only commands.
func loadConfigForHome(cmd *cobra.Command) (*config.Config, config.Paths, error) {
	paths := config.NewPaths(homeFromCmd(cmd))
	if err := paths.EnsureDirs(); err != nil {
		return nil, paths, err
	}
	cfg, paths, err := config.Load(paths.Home)
	return cfg, paths, err
}

// clip shortens s to at most n runes for table output.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	if n == 1 {
		return "…"
	}
	return string(runes[:n-1]) + "…"
}

// dash replaces an empty value with an em dash for table output.
func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
