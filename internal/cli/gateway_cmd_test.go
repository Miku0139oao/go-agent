package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
)

func TestGatewaySurfaces(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Gateway.WhatsApp.Enabled = true
	cfg.Gateway.Discord.Enabled = true
	cfg.Webhook.Enabled = true

	wa, dc, wh := gatewaySurfaces(false, false, cfg)
	if !wa || !dc || !wh {
		t.Fatalf("gatewaySurfaces(cronOnly=false) = (%v, %v, %v), want all true", wa, dc, wh)
	}

	// --cron-only must run just the scheduler: an enabled adapter or webhook in
	// the config must not start anyway.
	wa, dc, wh = gatewaySurfaces(true, false, cfg)
	if wa || dc || wh {
		t.Fatalf("gatewaySurfaces(cronOnly=true) = (%v, %v, %v), want all false", wa, dc, wh)
	}

	wa, dc, wh = gatewaySurfaces(false, true, cfg)
	if !wa || !dc || wh {
		t.Fatalf("gatewaySurfaces(noWebhook=true) = (%v, %v, %v), want (true, true, false)", wa, dc, wh)
	}
}

func TestPrintGatewaySummaryCronOnly(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	printGatewaySummary(cmd, config.DefaultConfig(), true, false, false, 2, "", 0)
	got := out.String()
	if !strings.Contains(got, "cron only") {
		t.Fatalf("summary does not mention cron-only mode:\n%s", got)
	}
	if !strings.Contains(got, "cron:     active (2 enabled job(s))") {
		t.Fatalf("summary does not report the scheduler:\n%s", got)
	}
}
