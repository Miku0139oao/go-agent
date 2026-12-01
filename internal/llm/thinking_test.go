package llm

import "testing"

// TestAnthropicThinkingPolicy pins the family-aware thinking payload:
// adaptive + output_config.effort on Claude 4.6+/5.x, explicit disabled for
// "off", effort-only on Opus 5.5, and legacy budget_tokens only for pre-4.6
// models.
func TestAnthropicThinkingPolicy(t *testing.T) {
	type want struct {
		thinkingType string
		budget       int
		effort       string
		minMaxTokens int
	}
	cases := []struct {
		name   string
		model  string
		effort string
		want   want
	}{
		{"sonnet-5.5 high", "claude-sonnet-5-5", "high", want{thinkingType: "adaptive", effort: "high"}},
		{"sonnet-5.5 off", "claude-sonnet-5-5", "off", want{thinkingType: "disabled"}},
		{"sonnet-5.5 unset", "claude-sonnet-5-5", "", want{}},
		{"opus-5.5 off lowers effort", "claude-opus-5-5", "off", want{effort: "low"}},
		{"opus-5.5 high", "claude-opus-5-5", "high", want{effort: "high"}},
		{"sonnet-4.6 adaptive", "claude-sonnet-4-6", "medium", want{thinkingType: "adaptive", effort: "medium"}},
		{"opus-4.8 dots normalize", "claude-opus-4.8", "high", want{thinkingType: "adaptive", effort: "high"}},
		{"legacy 4.5 budget", "claude-sonnet-4-5", "high", want{thinkingType: "enabled", budget: 16384, minMaxTokens: 18432}},
		{"legacy off", "claude-sonnet-4-5", "off", want{}},
	}
	for _, tc := range cases {
		body := buildAnthropicRequest(ChatRequest{
			Model:           tc.model,
			MaxTokens:       4096,
			ReasoningEffort: tc.effort,
			Messages:        []Message{{Role: RoleUser, Content: "hi"}},
		})
		gotType, gotBudget, gotEffort := "", 0, ""
		if body.Thinking != nil {
			gotType, gotBudget = body.Thinking.Type, body.Thinking.BudgetTokens
		}
		if body.OutputConfig != nil {
			gotEffort = body.OutputConfig.Effort
		}
		if gotType != tc.want.thinkingType || gotBudget != tc.want.budget || gotEffort != tc.want.effort {
			t.Fatalf("%s: thinking=%q budget=%d effort=%q, want type=%q budget=%d effort=%q",
				tc.name, gotType, gotBudget, gotEffort, tc.want.thinkingType, tc.want.budget, tc.want.effort)
		}
		if tc.want.minMaxTokens > 0 && body.MaxTokens < tc.want.minMaxTokens {
			t.Fatalf("%s: max_tokens = %d, want >= %d (above the legacy budget)", tc.name, body.MaxTokens, tc.want.minMaxTokens)
		}
	}
}

// TestAnthropicThinkingOmittedWhenTurnLacksBlocks: a replayed tool-use turn
// without its thinking blocks must not send a thinking parameter.
func TestAnthropicThinkingOmittedWhenTurnLacksBlocks(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "run it"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "t", Arguments: "{}"}}},
		{Role: RoleTool, Content: "ok", ToolCallID: "c1"},
	}
	for _, model := range []string{"claude-sonnet-5-5", "claude-sonnet-4-5"} {
		body := buildAnthropicRequest(ChatRequest{Model: model, MaxTokens: 4096, ReasoningEffort: "high", Messages: msgs})
		if body.Thinking != nil || body.OutputConfig != nil {
			t.Fatalf("%s: thinking sent despite missing thinking blocks: %+v %+v", model, body.Thinking, body.OutputConfig)
		}
	}
}

// TestOpenAIReplaysReasoningContent pins the reasoning_content replay: an
// assistant tool-call message carrying Reasoning renders the field, and an
// empty Reasoning omits it.
func TestOpenAIReplaysReasoningContent(t *testing.T) {
	msgs := buildOpenAIMessages("", []Message{
		{Role: RoleUser, Content: "go"},
		{Role: RoleAssistant, Reasoning: "I need to call the tool.", ToolCalls: []ToolCall{{ID: "c1", Name: "t", Arguments: "{}"}}},
		{Role: RoleTool, Content: "result", ToolCallID: "c1", ToolName: "t"},
	})
	if len(msgs) < 3 {
		t.Fatalf("messages = %d", len(msgs))
	}
	if got := msgs[1].ReasoningContent; got != "I need to call the tool." {
		t.Fatalf("reasoning_content = %q", got)
	}
	plain := buildOpenAIMessages("", []Message{{Role: RoleAssistant, Content: "answer"}})
	if plain[0].ReasoningContent != "" {
		t.Fatalf("empty reasoning rendered as %q", plain[0].ReasoningContent)
	}
}
