package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// setupFixedOutputLLM points the test home at a mock provider that always
// replies with exactly n runes.
func setupFixedOutputLLM(t *testing.T, home string, n int) {
	t.Helper()
	reply := strings.Repeat("x", n)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		chunk := map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": reply},
				"finish_reason": nil,
			}},
		}
		data, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", data)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("OPENAI_API_KEY", "test-key")
	mustRun(t, home, "", "config", "init")
	mustRun(t, home, "", "config", "set", "provider", "openai")
	mustRun(t, home, "", "config", "set", "model", "gpt-4o")
	mustRun(t, home, "", "config", "set", "base_url", srv.URL)
}

// TestCronRunAppliesRawDeliveryConfig pins the composition-root wiring that
// the unit tests bypass: `cron run` must copy cron.deliver_raw and
// cron.raw_output_limit from the config onto the scheduler. The stored run
// summary is the observable: wrapped runs keep the 4000-rune cap, raw runs use
// the configured raw cap.
func TestCronRunAppliesRawDeliveryConfig(t *testing.T) {
	home := t.TempDir()
	const outputLen = 5000
	setupFixedOutputLLM(t, home, outputLen)

	out := mustRun(t, home, "", "cron", "add",
		"--name", "long-output", "--schedule", "@hourly", "--prompt", "go long")
	id := cronID(t, out)

	// Default config: deliver_raw is off, so the wrapped path truncates at
	// DefaultOutputSummaryLimit (4000 runes).
	mustRun(t, home, "", "cron", "run", id)

	// Enable raw delivery with a custom raw cap. A run with the flag unset on
	// the job inherits both knobs from the config.
	mustRun(t, home, "", "config", "set", "cron.deliver_raw", "true")
	mustRun(t, home, "", "config", "set", "cron.raw_output_limit", "4500")
	mustRun(t, home, "", "cron", "run", id)

	st, err := store.Open(config.NewPaths(home).StateDB)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	runs, err := st.ListCronRuns(context.Background(), id, 2)
	if err != nil {
		t.Fatalf("ListCronRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	// Newest first.
	raw, wrapped := runs[0], runs[1]
	if got := utf8.RuneCountInString(wrapped.OutputSummary); got != 4000 {
		t.Fatalf("wrapped run summary = %d runes, want 4000 (cron.deliver_raw was off)", got)
	}
	if got := utf8.RuneCountInString(raw.OutputSummary); got != 4500 {
		t.Fatalf("raw run summary = %d runes, want 4500 (cron.deliver_raw/cron.raw_output_limit not wired)", got)
	}
}
