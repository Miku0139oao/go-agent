package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func TestWebhookRunsEmpty(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	out := mustRun(t, home, "", "webhook", "runs")
	if !strings.Contains(out, "No webhook runs recorded.") {
		t.Fatalf("output = %q", out)
	}
}

func TestWebhookRunsListsRecordedRun(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")

	paths := config.NewPaths(home)
	st, err := store.Open(paths.StateDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	run := &store.WebhookRun{
		HookName:   "github-push",
		ReceivedAt: time.Now().UTC(),
		Status:     "running",
	}
	if err := st.RecordWebhookRun(context.Background(), run); err != nil {
		t.Fatalf("RecordWebhookRun: %v", err)
	}
	if err := st.FinishWebhookRun(context.Background(), run.ID, store.WebhookRunResult{
		Status:     "ok",
		SessionID:  "sess-1234567890",
		Delivered:  true,
		FinishedAt: time.Now().UTC(),
		Duration:   1500 * time.Millisecond,
	}); err != nil {
		t.Fatalf("FinishWebhookRun: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	out := mustRun(t, home, "", "webhook", "runs")
	if !strings.Contains(out, "github-push") || !strings.Contains(out, "ok") || !strings.Contains(out, "sess-123") {
		t.Fatalf("output = %q", out)
	}
	if !strings.Contains(out, "1.5s") {
		t.Fatalf("output lacks the duration: %q", out)
	}

	filtered := mustRun(t, home, "", "webhook", "runs", "--hook", "nope")
	if !strings.Contains(filtered, "No webhook runs recorded.") {
		t.Fatalf("filtered output = %q", filtered)
	}
}

func TestConfigSetWebhookEnabled(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "webhook.enabled", "true")

	cfg, _, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if !cfg.Webhook.Enabled {
		t.Fatal("webhook.enabled was not persisted")
	}
	// gateway status loads and validates the config; it must stay healthy.
	mustRun(t, home, "", "gateway", "status")
}

func TestWebhookProfileApprovalLock(t *testing.T) {
	if !webhookProfileLocksApproval("deny-dangerous") {
		t.Fatal("deny-dangerous must lock the approval mode")
	}
	if !webhookProfileLocksApproval("  Deny-Dangerous ") {
		t.Fatal("the lock check must be case- and space-insensitive")
	}
	for _, mode := range []string{"", "yolo", "ask", "ask-all"} {
		if webhookProfileLocksApproval(mode) {
			t.Fatalf("mode %q must not lock the approval mode", mode)
		}
	}
}
