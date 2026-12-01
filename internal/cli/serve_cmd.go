package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/server"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newServeCmd serves the optional read-only local dashboard.
func newServeCmd() *cobra.Command {
	var listen string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the read-only local dashboard",
		Long: `Serve a small read-only web dashboard for this home directory: recent
sessions and their messages, cron run history, usage statistics and memory
files. The dashboard never writes anything.

The default listen address is server.listen (127.0.0.1:8069, loopback only).
Binding any other interface requires server.bearer_token_env to name an
environment variable holding a token; every request must then send
"Authorization: Bearer <token>".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, paths, err := loadConfigForHome(cmd)
			if err != nil {
				return err
			}
			addr := strings.TrimSpace(cfg.Server.Listen)
			if strings.TrimSpace(listen) != "" {
				addr = strings.TrimSpace(listen)
			}
			token := ""
			if env := strings.TrimSpace(cfg.Server.BearerTokenEnv); env != "" {
				token = strings.TrimSpace(os.Getenv(env))
				if token == "" {
					return fmt.Errorf("serve: environment variable %s (server.bearer_token_env) is empty", env)
				}
			}
			if !config.IsLoopbackListen(addr) && token == "" {
				return fmt.Errorf("serve: listen address %q is not loopback; set server.bearer_token_env so the dashboard requires a bearer token", addr)
			}
			st, err := store.Open(paths.StateDB)
			if err != nil {
				return err
			}
			defer st.Close()
			srv, err := server.New(server.Options{
				Store:  st,
				Home:   paths.Home,
				Listen: addr,
				Token:  token,
			})
			if err != nil {
				return err
			}
			ctx, stop := commandSignalContext(cmd)
			defer stop()
			fmt.Fprintf(cmd.OutOrStdout(), "Dashboard: http://%s (read-only)\n", displayListenAddr(addr))
			return srv.ListenAndServe(ctx, addr)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "",
		"override the configured listen address (server.listen)")
	return cmd
}

// displayListenAddr makes a wildcard listen address printable.
func displayListenAddr(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "127.0.0.1" + addr
	}
	return addr
}
