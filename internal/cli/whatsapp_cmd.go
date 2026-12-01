package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
)

// newWhatsAppCmd builds `go-agent whatsapp`.
func newWhatsAppCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "whatsapp",
		Short: "Inspect and pin the WhatsApp web client version",
	}

	var (
		latest bool
		clear  bool
		set    string
	)
	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Show or pin the WhatsApp web client version",
		Long: "Show the client version the gateway will send, or pin another one.\n\n" +
			"WhatsApp rejects stale clients with a 405 close. The gateway recovers\n" +
			"from one by fetching the latest web version, persisting it to\n" +
			"<home>/version-override.json and reconnecting; --set pins a version\n" +
			"yourself and --clear returns to the version built into the binary.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			chosen := 0
			if latest {
				chosen++
			}
			if clear {
				chosen++
			}
			if strings.TrimSpace(set) != "" {
				chosen++
			}
			if chosen > 1 {
				return errors.New("whatsapp version: --latest, --set and --clear are mutually exclusive")
			}

			home, err := effectiveHomeFromCmd(cmd)
			if err != nil {
				return err
			}
			paths := config.NewPaths(home)
			out := cmd.OutOrStdout()
			switch {
			case clear:
				if err := gateway.ClearWhatsAppVersionOverride(paths.WhatsAppDB); err != nil {
					return err
				}
				fmt.Fprintln(out, "Version override cleared; the version built into the binary will be used.")
				return nil
			case strings.TrimSpace(set) != "":
				version, err := gateway.SaveWhatsAppVersionOverride(paths.WhatsAppDB, set, "manual")
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Pinned WhatsApp client version %s in %s.\n",
					version, gateway.WhatsAppVersionPath(paths.WhatsAppDB))
				fmt.Fprintln(out, "Restart the gateway (or retry `go-agent gateway whatsapp-login`) to apply it.")
				return nil
			case latest:
				ctx, stop := commandSignalContext(cmd)
				defer stop()
				version, err := gateway.FetchLatestWhatsAppVersion(ctx)
				if err != nil {
					return err
				}
				override, err := gateway.LoadWhatsAppVersionOverride(paths.WhatsAppDB)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Latest WhatsApp web version: %s\n", version)
				if override != "" && override != version {
					fmt.Fprintf(out, "Pinned override is %s; run `go-agent whatsapp version --set %s` to update it.\n", override, version)
				}
				return nil
			default:
				override, err := gateway.LoadWhatsAppVersionOverride(paths.WhatsAppDB)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "Built-in WhatsApp client version: %s\n", gateway.CurrentWhatsAppVersion())
				if override == "" {
					fmt.Fprintln(out, "Version override: none")
					return nil
				}
				fmt.Fprintf(out, "Version override: %s (%s)\n", override, gateway.WhatsAppVersionPath(paths.WhatsAppDB))
				return nil
			}
		},
	}
	versionCmd.Flags().BoolVar(&latest, "latest", false, "fetch the latest version from web.whatsapp.com")
	versionCmd.Flags().StringVar(&set, "set", "", "pin a version (three dot-separated numbers, e.g. 2.3000.1023) for the next start")
	versionCmd.Flags().BoolVar(&clear, "clear", false, "remove the pinned version override")

	cmd.AddCommand(versionCmd)
	return cmd
}
