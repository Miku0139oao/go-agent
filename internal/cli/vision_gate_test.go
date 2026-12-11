package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// countingProvider records Stream calls; the budget gate must prevent them.
type countingProvider struct{ calls atomic.Int32 }

func (p *countingProvider) Name() string { return "stub" }

func (p *countingProvider) Stream(context.Context, llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	p.calls.Add(1)
	return nil, errors.New("provider must not be called")
}

// vision_analyze runs a model call outside the main loop; pause mode must
// refuse it before reaching the provider.
func TestVisionAnalyzeHonorsBudgetPause(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.RecordUsage(ctx, store.UsageEntry{
		Profile: "default", Source: "cli", SessionID: "sess-vision",
		Provider: "mock", Model: "m", EstimatedUSD: 0.05,
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.Budget.SessionUSDLimit = 0.01
	cfg.Subagent.MaxDepth = 0
	workDir := t.TempDir()
	rt := &Runtime{Store: st, Cfg: cfg, WorkDir: workDir}

	provider := &countingProvider{}
	registry, _, _, err := rt.BuildRegistry(workDir, provider, "stub-model", rt.ApprovalGuard(""),
		func() string { return "sess-vision" }, nil, nil, false, false)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	tool, ok := registry.Get("vision_analyze")
	if !ok {
		t.Fatal("vision_analyze missing from the registry")
	}

	img := filepath.Join(workDir, "img.png")
	if err := os.WriteFile(img, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}
	args, _ := json.Marshal(map[string]any{"image": "img.png", "prompt": "what is this?"})
	if _, err := tool.Execute(ctx, args); err == nil || !strings.Contains(err.Error(), "budget exceeded") {
		t.Fatalf("vision err = %v, want a budget refusal", err)
	}
	if got := provider.calls.Load(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 (call refused)", got)
	}
}
