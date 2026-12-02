package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// Compression defaults.
const (
	// DefaultHeadKeep is how many leading active messages are never compressed.
	DefaultHeadKeep = 2
	// DefaultTailKeep is how many trailing active messages are never compressed.
	DefaultTailKeep = 12
	// defaultSummaryMaxTokens caps the first summarization completion.
	defaultSummaryMaxTokens = 1500
	// retrySummaryMaxTokens caps the automatic retry after a reply that failed
	// validation. Reasoning-heavy models can spend the first budget on thinking
	// and return no text at all, so the retry is larger and turns reasoning off.
	retrySummaryMaxTokens = 4000
	// compressionTranscriptMaxRunes caps one message's contribution to the
	// summarization transcript.
	compressionTranscriptMaxRunes = 4000
)

// CompressionConfig tunes which messages a compression pass may replace.
type CompressionConfig struct {
	// HeadKeep protects the first N active messages.
	HeadKeep int
	// TailKeep protects the last N active messages.
	TailKeep int
	// PromptCacheKey, when set, is carried on the summarization request so
	// providers can route it to the same prompt cache as the session.
	PromptCacheKey string
	// IdleTimeout, when positive, aborts the summarization call when the
	// provider produces no event for that long.
	IdleTimeout time.Duration
}

// withDefaults fills non-positive fields.
func (c CompressionConfig) withDefaults() CompressionConfig {
	if c.HeadKeep <= 0 {
		c.HeadKeep = DefaultHeadKeep
	}
	if c.TailKeep <= 0 {
		c.TailKeep = DefaultTailKeep
	}
	return c
}

// CompressionResult reports what one compression pass did.
type CompressionResult struct {
	// CompressedCount is the number of messages folded into the summary.
	CompressedCount int
	// KeptCount is the number of messages still active afterwards
	// (protected head + protected tail + the new summary).
	KeptCount int
	// Summary is the distilled content stored as the role="summary" message.
	Summary string
	// Usage is the token usage of the summarization completion.
	Usage llm.Usage
	// BeforeTokens and AfterTokens are heuristic estimates (EstimateTokens
	// heuristics, not provider-reported): the transcript that was summarized
	// and the replacement summary. They are for observability only.
	BeforeTokens int
	AfterTokens  int
}

// imageTokenCost is the fixed context cost attributed to one inline image.
const imageTokenCost = 1024

// EstimateTokens approximates the prompt size in tokens. ASCII text is about
// four characters per token, but CJK, fullwidth and emoji runes cost about one
// token each — counting them at chars/4 underestimated Chinese sessions by
// 4-8x and let the context overflow before compression ever ran. Images carry
// a fixed cost and thinking blocks are counted in full. It intentionally does
// not tokenize precisely: it only needs to be good enough to decide when to
// compress.
func EstimateTokens(systemPrompt string, tools []llm.ToolDef, msgs []llm.Message) int {
	tokens := estimateTextTokens(systemPrompt)

	for _, t := range tools {
		tokens += estimateTextTokens(t.Name) + estimateTextTokens(t.Description)
		if data, err := json.Marshal(t.Parameters); err == nil {
			tokens += estimateTextTokens(string(data))
		}
		// Wrapper/name/formatting overhead the schema itself does not show.
		tokens += 8
	}

	for _, m := range msgs {
		tokens += estimateTextTokens(m.Content) + estimateTextTokens(m.ToolName)
		for _, tc := range m.ToolCalls {
			tokens += estimateTextTokens(tc.Name) + estimateTextTokens(tc.Arguments)
		}
		for _, tb := range m.ThinkingBlocks {
			tokens += estimateTextTokens(tb.Thinking) + estimateTextTokens(tb.Signature) + estimateTextTokens(tb.Data)
		}
		tokens += len(m.Images) * imageTokenCost
		tokens += 4                     // per-message role/delimiter overhead
		tokens += len(m.ToolCalls) * 12 // tool-call framing overhead
	}
	return tokens
}

// estimateTextTokens approximates the token count of s: ASCII ~4 chars/token,
// CJK/fullwidth/emoji ~1 token per rune, other non-ASCII ~2 chars/token.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii, other, wide := 0, 0, 0
	for _, r := range s {
		switch {
		case r < 0x80:
			ascii++
		case isWideTokenRune(r):
			wide++
		default:
			other++
		}
	}
	return (ascii+3)/4 + (other+1)/2 + wide
}

// isWideTokenRune reports whether r belongs to a script that tokenizes near
// one token per rune (CJK, kana, Hangul, fullwidth forms, emoji).
func isWideTokenRune(r rune) bool {
	switch {
	case r >= 0x2E80 && r <= 0x9FFF, // CJK radicals, kana, unified ideographs
		r >= 0xAC00 && r <= 0xD7AF,   // Hangul syllables
		r >= 0xF900 && r <= 0xFAFF,   // CJK compatibility ideographs
		r >= 0xFE30 && r <= 0xFE4F,   // CJK compatibility forms
		r >= 0xFF00 && r <= 0xFFEF,   // fullwidth forms
		r >= 0x1F300 && r <= 0x1FAFF: // emoji and pictographs
		return true
	}
	return false
}

// SelectCompressionSpan picks the active messages a compression pass may
// replace with a summary.
//
// The first headKeep and last tailKeep active messages are protected. The span
// is then expanded outward so that an assistant message carrying tool calls is
// never separated from the tool result messages that follow it: a boundary
// landing inside such a group moves to the group's edge. Injected local
// project-instructions messages are never compressed or included in the
// transcript: they carry standing rules and must survive in context.
//
// It returns the middle messages' IDs, the messages themselves, and the seq at
// which the summary should be spliced (the first compressed message's seq). It
// returns zero values when the conversation is too short or nothing is left to
// compress.
func SelectCompressionSpan(msgs []*store.Message, headKeep, tailKeep int) (middleIDs []int64, middleMsgs []*store.Message, summarySeq int) {
	cfg := CompressionConfig{HeadKeep: headKeep, TailKeep: tailKeep}.withDefaults()
	if len(msgs) < cfg.HeadKeep+cfg.TailKeep+2 {
		return nil, nil, 0
	}

	start := cfg.HeadKeep
	end := len(msgs) - cfg.TailKeep

	// A boundary landing on tool results must move back to the assistant that
	// issued the calls, so the tool-call/tool-result group stays whole.
	if owner := owningAssistant(msgs, start); owner >= 0 && owner < start {
		start = owner
	}
	// The tail boundary moves back the same way. Extending it forward instead
	// swallowed the protected tail: with a small protect_last_n the span
	// reached past the newest tool results and summarized work that had just
	// happened. Keeping the whole group inside the tail protects both.
	for end > start && end < len(msgs) && isToolResult(msgs[end]) {
		owner := owningAssistant(msgs, end)
		if owner < 0 {
			break // orphaned result: leaving it in the tail is harmless
		}
		if owner < start {
			break // the group's head is kept in the head; its results stay with it
		}
		if owner == start {
			// The span already contains the assistant that issued this
			// result, so cutting here would summarize away the tool_use while
			// leaving its tool_result active — providers reject that payload.
			// Pull the whole result run into the span instead.
			for end < len(msgs) && isToolResult(msgs[end]) && owningAssistant(msgs, end) >= start {
				end++
			}
			break
		}
		end = owner
	}

	// Anchor the cut to the most recent real user message: when a turn runs
	// many tool batches, the fixed tail can otherwise push the user's request
	// (and everything after it) into the summarized middle, leaving the model
	// with only a second-hand description of what it is being asked to do.
	if ui := lastUserMessageIndex(msgs); ui >= start && ui < end {
		end = ui
	}

	if start < 0 {
		start = 0
	}
	if end > len(msgs) {
		end = len(msgs)
	}
	if end <= start {
		return nil, nil, 0
	}

	middle := msgs[start:end]
	ids := make([]int64, 0, len(middle))
	kept := make([]*store.Message, 0, len(middle))
	for _, m := range middle {
		if isLocalContextMessage(m) {
			// Injected project instructions stay in context: summarizing them
			// away would silently drop rules the agent must keep following.
			continue
		}
		kept = append(kept, m)
		if m.ID > 0 {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil, 0
	}
	return ids, kept, kept[0].Seq
}

// isToolResult reports whether m is a tool-result message.
func isToolResult(m *store.Message) bool {
	return m != nil && m.Role == "tool"
}

// isUserTurn reports whether m is a real (non-summary) user message.
func isUserTurn(m *store.Message) bool {
	return m != nil && m.Role == "user"
}

// lastUserMessageIndex returns the index of the most recent real user message,
// or -1.
func lastUserMessageIndex(msgs []*store.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if isUserTurn(msgs[i]) {
			return i
		}
	}
	return -1
}

// isAssistantWithToolCalls reports whether m is an assistant message that
// issued tool calls.
func isAssistantWithToolCalls(m *store.Message) bool {
	return m != nil && m.Role == "assistant" && strings.TrimSpace(m.ToolCallsJSON) != "" && m.ToolCallsJSON != "null"
}

// owningAssistant returns the index of the assistant message that issued the
// tool call answered by the tool result at index i, or -1 when i is not a tool
// result or no owner is found.
func owningAssistant(msgs []*store.Message, i int) int {
	if i < 0 || i >= len(msgs) || !isToolResult(msgs[i]) {
		return -1
	}
	for j := i - 1; j >= 0; j-- {
		if msgs[j] == nil {
			continue
		}
		switch msgs[j].Role {
		case "assistant":
			return j
		case "tool":
			continue
		default:
			return -1
		}
	}
	return -1
}

// compressionPrompt instructs the summarizer. The section headings are stable so
// successive summaries stay comparable.
const compressionSystemPrompt = `You compress conversation history for an AI agent so it can keep working with a smaller context.

Write a dense, factual summary that preserves everything the agent needs to continue the task. Use exactly these sections:

## Decisions
Choices made and the reasons, including options that were rejected.

## Files Modified
Paths touched and what changed in each (created, edited, deleted, unchanged-but-inspected). Include line-level specifics when they matter.

## Open Tasks
Work still pending, blockers, and the next concrete step.

## Key Context
Identifiers, versions, commands, URLs, error messages, user preferences and constraints that are expensive to rediscover.

Rules:
- Preserve exact names: file paths, function names, commands, configuration keys, IDs.
- Record outcomes, not intentions: what actually ran and what it returned.
- Drop pleasantries, restatements and superseded plans.
- Write in plain prose and bullets; no preamble.
- If a section has nothing to report, write "- None".`

// CompressSession summarizes the compressible middle of a session's active
// history, marks those messages compressed, and inserts the summary in their
// place. Usage for the summarization call is added to the session's counters.
func CompressSession(ctx context.Context, st *store.Store, provider llm.Provider, model string, sessionID string, cfg CompressionConfig) (*CompressionResult, error) {
	if st == nil {
		return nil, errors.New("agent: compress: nil store")
	}
	if provider == nil {
		return nil, errors.New("agent: compress: nil provider")
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("agent: compress: empty session id")
	}

	msgs, err := st.GetActiveMessages(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("agent: compress: load history: %w", err)
	}

	cfg = cfg.withDefaults()
	ids, middle, summarySeq := SelectCompressionSpan(msgs, cfg.HeadKeep, cfg.TailKeep)
	if len(ids) == 0 {
		return &CompressionResult{KeptCount: len(msgs)}, nil
	}

	transcript := renderCompressionTranscript(middle)
	beforeTokens := estimateTextTokens(transcript)
	summary, usage, err := summarizeSpan(ctx, provider, model, cfg, transcript)
	if err != nil {
		return nil, fmt.Errorf("agent: compress: %w", err)
	}

	if _, err := st.CompressMessages(ctx, sessionID, ids, summary, summarySeq); err != nil {
		return nil, fmt.Errorf("agent: compress: store: %w", err)
	}
	if err := st.AddTokenUsage(ctx, sessionID, usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens); err != nil {
		return nil, fmt.Errorf("agent: compress: record usage: %w", err)
	}

	return &CompressionResult{
		CompressedCount: len(ids),
		KeptCount:       len(msgs) - len(middle) + 1,
		Summary:         summary,
		Usage:           usage,
		BeforeTokens:    beforeTokens,
		AfterTokens:     estimateTextTokens(summary),
	}, nil
}

// summarizerAttempt is one request shape for the summarization completion.
type summarizerAttempt struct {
	maxTokens int
	reasoning string
}

// summarizerAttempts is the attempt sequence: the default budget first, then
// one automatic retry with a larger output budget and reasoning explicitly off.
// A summary that failed validation (empty, truncated at the output limit, or a
// refusal) may still be produced by a more forgiving request; a truncated or
// empty summary committed as history would compound its losses with every
// later compression, so one retry is worth the call.
var summarizerAttempts = []summarizerAttempt{
	{maxTokens: defaultSummaryMaxTokens},
	{maxTokens: retrySummaryMaxTokens, reasoning: "off"},
}

// summarizeSpan runs the summarizer over transcript, retrying once after a
// reply that fails validateSummary. The usage of every attempt is summed so the
// caller records what was actually spent.
func summarizeSpan(ctx context.Context, provider llm.Provider, model string, cfg CompressionConfig, transcript string) (string, llm.Usage, error) {
	var (
		usage    llm.Usage
		firstErr error
	)
	for i, attempt := range summarizerAttempts {
		if i > 0 && ctx.Err() != nil {
			return "", usage, fmt.Errorf("%w (retry skipped: %v)", firstErr, ctx.Err())
		}
		resp, err := llm.Collect(ctx, provider, llm.ChatRequest{
			Model:        model,
			SystemPrompt: compressionSystemPrompt,
			Messages: []llm.Message{{
				Role:    llm.RoleUser,
				Content: "Summarize the following conversation segment.\n\n<conversation>\n" + transcript + "\n</conversation>",
			}},
			MaxTokens:       attempt.maxTokens,
			ReasoningEffort: attempt.reasoning,
			PromptCacheKey:  cfg.PromptCacheKey,
			IdleTimeout:     cfg.IdleTimeout,
			// A summary is a one-shot request; writing prompt cache for it
			// would just pay cache-write prices for a prefix nobody reuses.
			CacheTTL: "off",
		}, nil)
		if err != nil {
			if firstErr != nil {
				return "", usage, fmt.Errorf("%v (retry failed: %w)", firstErr, err)
			}
			return "", usage, fmt.Errorf("summarize: %w", err)
		}
		usage.InputTokens += resp.Usage.InputTokens
		usage.OutputTokens += resp.Usage.OutputTokens
		usage.CacheReadTokens += resp.Usage.CacheReadTokens
		usage.CacheCreationTokens += resp.Usage.CacheCreationTokens

		summary := strings.TrimSpace(resp.Content)
		verr := validateSummary(summary, resp.FinishReason)
		if verr == nil {
			return summary, usage, nil
		}
		if firstErr == nil {
			firstErr = diagnoseSummaryFailure(verr, resp)
			continue
		}
		return "", usage, diagnoseSummaryFailure(verr, resp)
	}
	return "", usage, firstErr
}

// diagnoseSummaryFailure enriches a summary-validation failure. When the
// summarizer produced thinking but no content, its output budget was spent on
// reasoning; the error must say so and point at the routing knobs, or the agent
// will try to debug its own harness over a bare "empty summary".
func diagnoseSummaryFailure(err error, resp *llm.CompletionResponse) error {
	if resp == nil || strings.TrimSpace(resp.Content) != "" || strings.TrimSpace(resp.Thinking) == "" {
		return err
	}
	return fmt.Errorf("%w (the summarizer spent its output budget on reasoning and returned no text; raise the budget or route summaries to a less reasoning-heavy model via summary_model or the compression model override)", err)
}

// renderCompressionTranscript renders the span for the summarizer, clipping
// very long messages.
func renderCompressionTranscript(msgs []*store.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if m == nil {
			continue
		}
		role := m.Role
		if role == "summary" {
			b.WriteString("[previous conversation summary]\n")
			b.WriteString(clipRunes(strings.TrimSpace(m.Content), compressionTranscriptMaxRunes))
			b.WriteString("\n\n")
			continue
		}
		b.WriteString(role)
		if m.Role == "tool" && strings.TrimSpace(m.ToolName) != "" {
			b.WriteString(" (")
			b.WriteString(m.ToolName)
			b.WriteString(")")
		}
		b.WriteString(":\n")
		if content := strings.TrimSpace(m.Content); content != "" {
			b.WriteString(clipRunes(content, compressionTranscriptMaxRunes))
			b.WriteString("\n")
		}
		if m.Role == "assistant" && strings.TrimSpace(m.ToolCallsJSON) != "" {
			var calls []llm.ToolCall
			if err := json.Unmarshal([]byte(m.ToolCallsJSON), &calls); err == nil {
				for _, tc := range calls {
					fmt.Fprintf(&b, "→ called %s(%s)\n", tc.Name, clipRunes(tc.Arguments, 600))
				}
			}
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// validateSummary rejects summaries that cannot safely replace real history:
// empty text, refusal-style replies, and output cut off at the summarizer's
// token limit. A truncated summary compounds its losses with every later
// compression, so it is treated as a failed pass and the original messages
// stay uncompressed.
func validateSummary(summary string, finishReason string) error {
	if llm.IsTruncatedFinish(finishReason) {
		return fmt.Errorf("summarizer output was cut off at the token limit (finish_reason=%s)", finishReason)
	}
	text := strings.TrimSpace(summary)
	if text == "" {
		return errors.New("summarizer returned an empty summary")
	}
	lower := strings.ToLower(text)
	for _, refusal := range []string{
		"i can't help", "i cannot help", "i can't assist", "i cannot assist",
		"i'm unable to", "i am unable to", "unable to summarize", "cannot summarize",
	} {
		if strings.HasPrefix(lower, refusal) && !strings.Contains(text, "## ") {
			return fmt.Errorf("summarizer refused the task: %q", clipRunes(text, 120))
		}
	}
	// The prompt mandates stable section headings; a reply without any of
	// them is a miss we should not commit as history.
	if !strings.Contains(text, "## ") {
		return fmt.Errorf("summarizer reply lacks the required sections: %q", clipRunes(text, 120))
	}
	return nil
}

// clipRunes truncates s to at most n runes.
func clipRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
