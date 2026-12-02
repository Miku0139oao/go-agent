package llm

import (
	"strings"
	"testing"
)

func TestOpenAIWireEffort(t *testing.T) {
	deepseek := "deepseek-v4.1-flash"
	cases := []struct {
		model  string
		effort string
		want   string
	}{
		{deepseek, "", ""},
		{deepseek, "off", "none"},
		{deepseek, "low", "low"},
		{deepseek, "medium", "high"},
		{deepseek, "high", "high"},
		{deepseek, "xhigh", "max"},
		{deepseek, "max", "max"},
		{deepseek, "MAX", "max"},
		{deepseek, "turbo", ""},
		{"deepseek/deepseek-reasoner", "medium", "high"},
		{"gpt-5.2", "", ""},
		{"gpt-5.2", "off", ""},
		{"gpt-5.2", "low", "low"},
		{"gpt-5.2", "xhigh", "xhigh"},
		{"gpt-5.2", "max", "max"},
		{"llama3.3", "max", "max"},
	}
	for _, tc := range cases {
		if got := openAIWireEffort(tc.model, tc.effort); got != tc.want {
			t.Errorf("openAIWireEffort(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestEffortWireMappings(t *testing.T) {
	// Anthropic legacy budget: max shares xhigh's 32k budget.
	if got := anthropicThinkingBudget("max"); got != 32768 {
		t.Errorf("anthropicThinkingBudget(max) = %d, want 32768", got)
	}
	// Anthropic adaptive effort forwards max natively.
	if got := normalizeAnthropicEffort("max"); got != "max" {
		t.Errorf("normalizeAnthropicEffort(max) = %q, want max", got)
	}
	// Gemini: max maps to the largest thinking budget.
	if got := geminiThinkingBudget("max"); got != 32768 {
		t.Errorf("geminiThinkingBudget(max) = %d, want 32768", got)
	}
	// Responses: max degrades to xhigh, the wire's strongest value.
	if got := responsesEffort("max"); got != "xhigh" {
		t.Errorf("responsesEffort(max) = %q, want xhigh", got)
	}
}

func TestAnnotateEffortRejection(t *testing.T) {
	body := `{"error":{"message":"Unsupported value: 'reasoning_effort' does not support 'max'"}}`
	got := annotateEffortRejection(body, 400, "max")
	if !strings.Contains(got, body) {
		t.Fatalf("annotated body lost the provider detail: %q", got)
	}
	if !strings.Contains(got, `/effort`) || !strings.Contains(got, `"max"`) {
		t.Fatalf("annotation does not point at /effort with the rejected level: %q", got)
	}

	// A 400 that is not about effort passes through untouched.
	ctxBody := `{"error":{"message":"maximum context length exceeded"}}`
	if got := annotateEffortRejection(ctxBody, 400, "max"); got != ctxBody {
		t.Fatalf("unrelated 400 was annotated: %q", got)
	}
	// Server errors are not parameter rejections.
	if got := annotateEffortRejection(body, 500, "max"); got != body {
		t.Fatalf("a 500 was annotated as an effort rejection: %q", got)
	}
	// No effort was sent: nothing to explain.
	if got := annotateEffortRejection(body, 400, ""); got != body {
		t.Fatalf("a request without effort was annotated: %q", got)
	}
	// Anthropic-style thinking errors are recognized too.
	if got := annotateEffortRejection(`{"error":{"message":"thinking is not supported"}}`, 400, "high"); !strings.Contains(got, "/effort") {
		t.Fatalf("thinking rejection was not annotated: %q", got)
	}
}

func TestOpenAIReasoningShape(t *testing.T) {
	cases := []struct {
		kind    string
		model   string
		effort  string
		shape   bool
		comment string
	}{
		{KindOpenAI, "deepseek-v4.1-flash", "off", false, "off translates to none but must stay a chat-shaped request"},
		{KindOpenAI, "deepseek-v4.1-flash", "max", true, "explicit reasoning keeps the reasoning shape"},
		{KindOpenAI, "deepseek-v4.1-flash", "", false, "unset keeps the chat shape"},
		{KindOpenAI, "gpt-4.1", "off", false, "off keeps max_tokens"},
		{KindOpenAI, "gpt-4.1", "low", true, "explicit effort uses the reasoning shape"},
		{KindOpenAI, "gpt-5.2", "", true, "reasoning models always use the reasoning shape"},
		{KindCustom, "deepseek-v4.1-flash", "max", false, "custom relays keep max_tokens"},
		{KindOpenRouter, "deepseek/deepseek-r1", "off", false, "off keeps max_tokens on relays"},
	}
	for _, tc := range cases {
		if got := openAIReasoningShape(tc.kind, tc.model, tc.effort); got != tc.shape {
			t.Errorf("openAIReasoningShape(%q, %q, %q) = %v, want %v (%s)", tc.kind, tc.model, tc.effort, got, tc.shape, tc.comment)
		}
	}
}
