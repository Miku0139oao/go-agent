package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestCronAddDeliverRaw pins the CLI surface: --deliver-raw records an
// explicit per-job choice, --deliver-raw=false records an explicit wrapped
// choice, and leaving the flag off stores NULL so the job keeps following
// cron.deliver_raw.
func TestCronAddDeliverRaw(t *testing.T) {
	home := t.TempDir()
	mustRun(t, home, "", "config", "init")

	rawOut := mustRun(t, home, "", "cron", "add",
		"--name", "hermes-move", "--schedule", "@hourly", "--script", "echo hi",
		"--deliver-platform", "whatsapp", "--deliver-target", "chat-1",
		"--deliver-raw")
	rawID := cronID(t, rawOut)
	if !strings.Contains(rawOut, "deliver raw: true") {
		t.Fatalf("cron add output is missing the raw marker:\n%s", rawOut)
	}

	unsetOut := mustRun(t, home, "", "cron", "add",
		"--name", "unset", "--schedule", "@hourly", "--prompt", "p")
	unsetID := cronID(t, unsetOut)
	if strings.Contains(unsetOut, "deliver raw") {
		t.Fatalf("unset job reports a deliver raw choice:\n%s", unsetOut)
	}

	wrappedOut := mustRun(t, home, "", "cron", "add",
		"--name", "wrapped", "--schedule", "@hourly", "--prompt", "p",
		"--deliver-raw=false")
	wrappedID := cronID(t, wrappedOut)
	if !strings.Contains(wrappedOut, "deliver raw: false") {
		t.Fatalf("explicit wrapped job output:\n%s", wrappedOut)
	}

	st, err := store.Open(config.NewPaths(home).StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()

	assert := func(id string, wantSet bool, want bool) {
		t.Helper()
		job, err := st.GetCronJob(ctx, id)
		if err != nil {
			t.Fatalf("GetCronJob: %v", err)
		}
		switch {
		case !wantSet && job.DeliverRaw != nil:
			t.Fatalf("job %s deliver_raw = %v, want unset", id, *job.DeliverRaw)
		case wantSet && job.DeliverRaw == nil:
			t.Fatalf("job %s deliver_raw = nil, want %v", id, want)
		case wantSet && *job.DeliverRaw != want:
			t.Fatalf("job %s deliver_raw = %v, want %v", id, *job.DeliverRaw, want)
		}
	}
	assert(rawID, true, true)
	assert(unsetID, false, false)
	assert(wrappedID, true, false)
}
