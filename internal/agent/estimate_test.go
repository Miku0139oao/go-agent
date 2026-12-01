package agent

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestEstimateTokensCJKAware pins the fix for the Chinese-session overflow:
// CJK runes cost about one token each, not a quarter.
func TestEstimateTokensCJKAware(t *testing.T) {
	zh := strings.Repeat("中文字", 400) // 1200 CJK runes
	est := EstimateTokens("", nil, []llm.Message{{Role: "user", Content: zh}})
	if est < 1000 {
		t.Fatalf("1200 CJK runes estimated at %d tokens; the old runeCount/4 heuristic under-counts by 4-8x", est)
	}
	if est > 1600 {
		t.Fatalf("1200 CJK runes estimated at %d tokens; over-counting triggers compression too early", est)
	}

	ascii := strings.Repeat("a", 1200)
	estASCII := EstimateTokens("", nil, []llm.Message{{Role: "user", Content: ascii}})
	if estASCII > 400 {
		t.Fatalf("1200 ASCII chars estimated at %d tokens, want ~300", estASCII)
	}
}

// TestEstimateTokensCountsImages: inline images were previously invisible to
// the estimator, so a pasted screenshot never moved the needle.
func TestEstimateTokensCountsImages(t *testing.T) {
	base := EstimateTokens("", nil, []llm.Message{{Role: "user", Content: "look"}})
	withImage := EstimateTokens("", nil, []llm.Message{{
		Role:    "user",
		Content: "look",
		Images:  []llm.ImagePart{{MIMEType: "image/png", Data: []byte("x")}},
	}})
	if withImage-base < imageTokenCost {
		t.Fatalf("image added %d tokens, want >= %d", withImage-base, imageTokenCost)
	}
}

// TestEstimateTokensCountsThinkingBlocks: replayed provider reasoning blocks
// ride the wire and must be counted, not just the visible text.
func TestEstimateTokensCountsThinkingBlocks(t *testing.T) {
	blocks := []llm.ThinkingBlock{{Type: "thinking", Thinking: strings.Repeat("reasoning ", 200), Signature: strings.Repeat("s", 400)}}
	with := EstimateTokens("", nil, []llm.Message{{Role: "assistant", Content: "answer", ThinkingBlocks: blocks}})
	without := EstimateTokens("", nil, []llm.Message{{Role: "assistant", Content: "answer"}})
	if with-without < 300 {
		t.Fatalf("thinking blocks added %d tokens, want >= 300", with-without)
	}
}
