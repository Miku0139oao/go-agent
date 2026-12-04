package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// appendStored writes one stored message on the runner's session.
func appendStored(t *testing.T, h *harness, sessionID, role, content, toolCallID, toolName, callsJSON string) *store.Message {
	t.Helper()
	m := &store.Message{
		SessionID:     sessionID,
		Role:          role,
		Content:       content,
		ToolCallID:    toolCallID,
		ToolName:      toolName,
		ToolCallsJSON: callsJSON,
	}
	if err := h.store.AppendMessage(context.Background(), m); err != nil {
		t.Fatalf("AppendMessage(%s): %v", role, err)
	}
	return m
}

// toolIDsAfter returns the tool_call IDs of the tool messages that directly
// follow the first assistant message carrying tool calls.
func toolIDsAfter(t *testing.T, msgs []llm.Message) []string {
	t.Helper()
	for i, m := range msgs {
		if m.Role != llm.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		var ids []string
		for j := i + 1; j < len(msgs) && msgs[j].Role == llm.RoleTool; j++ {
			ids = append(ids, msgs[j].ToolCallID)
		}
		return ids
	}
	t.Fatal("no assistant message with tool calls in the wire payload")
	return nil
}

const twoCallsJSON = `[{"id":"c1","name":"t","arguments":"{}"},{"id":"c2","name":"t","arguments":"{}"}]`

// TestWireMessagesRepairsLostToolResult pins the P0 hole: when persisting one
// tool result failed, the next payload must still carry a result for every
// recorded tool_call, and the placeholder must land in the store exactly once
// so later turns neither re-synthesize nor duplicate it.
func TestWireMessagesRepairsLostToolResult(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
		textReply("still ok"),
	}}
	runner := h.newRunner(provider, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "run both tools", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", twoCallsJSON)
	// Simulate a partially failed batch: c1 landed, c2 was lost to the store.
	appendStored(t, h, sid, "tool", "one result", "c1", "t", "")

	if _, err := runner.RunTurn(context.Background(), "continue", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	wire := provider.lastRequest(t).Messages
	if got := toolIDsAfter(t, wire); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Fatalf("tool result sequence = %v, want [c1 c2] directly after the assistant", got)
	}
	for _, m := range wire {
		if m.Role == llm.RoleTool && m.ToolCallID == "c2" && m.Content != lostToolResultContent {
			t.Fatalf("c2 placeholder content = %q, want %q", m.Content, lostToolResultContent)
		}
		if m.Role == llm.RoleTool && m.ToolCallID == "c1" && m.Content != "one result" {
			t.Fatalf("c1 content = %q, want the persisted result", m.Content)
		}
	}

	all, err := h.store.GetAllMessages(context.Background(), sid)
	if err != nil {
		t.Fatalf("GetAllMessages: %v", err)
	}
	countLost := 0
	for _, m := range all {
		if m.Role == "tool" && m.ToolCallID == "c2" {
			countLost++
			if m.Content != lostToolResultContent {
				t.Fatalf("stored placeholder content = %q", m.Content)
			}
		}
	}
	if countLost != 1 {
		t.Fatalf("stored placeholder rows for c2 = %d, want 1", countLost)
	}

	// A second turn must reuse the stored placeholder, not synthesize a new one.
	if _, err := runner.RunTurn(context.Background(), "again", nil); err != nil {
		t.Fatalf("second RunTurn: %v", err)
	}
	wire = provider.lastRequest(t).Messages
	if got := toolIDsAfter(t, wire); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Fatalf("tool result sequence after second turn = %v, want [c1 c2]", got)
	}
	for _, m := range wire {
		if m.Role == llm.RoleTool && m.ToolCallID == "c2" && m.Content != lostToolResultContent {
			t.Fatalf("second turn changed the placeholder: %q", m.Content)
		}
	}
	all, err = h.store.GetAllMessages(context.Background(), sid)
	if err != nil {
		t.Fatalf("GetAllMessages after second turn: %v", err)
	}
	countLost = 0
	for _, m := range all {
		if m.Role == "tool" && m.ToolCallID == "c2" {
			countLost++
		}
	}
	if countLost != 1 {
		t.Fatalf("placeholder rows for c2 after second turn = %d, want 1", countLost)
	}
}

// TestWireMessagesRepairsFullyOrphanedCalls covers a batch whose every result
// was lost: each call gets its own placeholder directly after the assistant.
func TestWireMessagesRepairsFullyOrphanedCalls(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "run both tools", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", twoCallsJSON)

	wire, err := runner.wireMessages(context.Background(), false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	ids := toolIDsAfter(t, wire)
	if len(ids) != 2 || ids[0] != "c1" || ids[1] != "c2" {
		t.Fatalf("tool result sequence = %v, want [c1 c2]", ids)
	}
	for _, m := range wire {
		if m.Role == llm.RoleTool && m.Content != lostToolResultContent {
			t.Fatalf("placeholder content = %q", m.Content)
		}
	}
}

// TestWireMessagesMovesDisplacedToolResult pins the ordering repair: a result
// row that sorts far from its assistant (as a repaired placeholder did before
// it gained the assistant's seq) is emitted next to the call exactly once.
func TestWireMessagesMovesDisplacedToolResult(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "run it", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", `[{"id":"c1","name":"t","arguments":"{}"}]`)
	appendStored(t, h, sid, "user", "meanwhile", "", "", "")
	appendStored(t, h, sid, "tool", "late result", "c1", "t", "")

	wire, err := runner.wireMessages(context.Background(), false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	ids := toolIDsAfter(t, wire)
	if len(ids) != 1 || ids[0] != "c1" {
		t.Fatalf("tool result sequence = %v, want just c1 next to the assistant", ids)
	}
	count := 0
	for _, m := range wire {
		if m.Role == llm.RoleTool && m.ToolCallID == "c1" {
			count++
			if m.Content != "late result" {
				t.Fatalf("moved result content = %q", m.Content)
			}
		}
	}
	if count != 1 {
		t.Fatalf("tool results for c1 = %d, want 1 (no duplicate at the tail)", count)
	}
}

// TestWireMessagesDropsDuplicateToolResults keeps a double-written result row
// (a timed-out attempt that did commit, then its retry) from producing two
// results for one call, which providers reject.
func TestWireMessagesDropsDuplicateToolResults(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "run it", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", `[{"id":"c1","name":"t","arguments":"{}"}]`)
	appendStored(t, h, sid, "tool", "first write", "c1", "t", "")
	appendStored(t, h, sid, "tool", "retry write", "c1", "t", "")

	wire, err := runner.wireMessages(context.Background(), false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	count := 0
	for _, m := range wire {
		if m.Role == llm.RoleTool && m.ToolCallID == "c1" {
			count++
			if m.Content != "first write" {
				t.Fatalf("emitted duplicate row %q instead of the first write", m.Content)
			}
		}
	}
	if count != 1 {
		t.Fatalf("tool results for c1 = %d, want 1", count)
	}
}

// TestWireMessagesNudgeFollowsRepair pins that the memory nudge still lands on
// the user message after tool placeholders shifted the wire indices.
func TestWireMessagesNudgeFollowsRepair(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	appendStored(t, h, sid, "user", "ask away", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", twoCallsJSON)

	wire, err := runner.wireMessages(context.Background(), true, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	for _, m := range wire {
		switch m.Role {
		case llm.RoleTool:
			if len(m.Content) >= len(memoryNudge) && m.Content[len(m.Content)-len(memoryNudge):] == memoryNudge {
				t.Fatal("nudge was appended to a tool placeholder")
			}
		case llm.RoleUser:
			if len(m.Content) < len(memoryNudge) || m.Content[len(m.Content)-len(memoryNudge):] != memoryNudge {
				t.Fatalf("nudge missing from user message: %q", m.Content)
			}
		}
	}
}

// TestWireMessagesPairsReusedCallIDsByPosition pins the provider-reused-ID
// case: Gemini and Antigravity number tool calls per response
// ("gemini-call-1" every round), so a global ID lookup would pair the second
// round's result with the first round's call, drop the second result, and
// leave its tool_use dangling. Pairing is positional and per call slot.
func TestWireMessagesPairsReusedCallIDsByPosition(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	call := `[{"id":"gemini-call-1","name":"echo","arguments":"{}"}]`
	appendStored(t, h, sid, "user", "round one", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", call)
	appendStored(t, h, sid, "tool", "echo:first", "gemini-call-1", "echo", "")
	appendStored(t, h, sid, "user", "round two", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", call)
	appendStored(t, h, sid, "tool", "echo:second", "gemini-call-1", "echo", "")

	wire, err := runner.wireMessages(context.Background(), false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	var got []string
	for _, m := range wire {
		switch m.Role {
		case llm.RoleAssistant:
			got = append(got, "assistant:"+m.ToolCalls[0].ID)
		case llm.RoleTool:
			got = append(got, "tool:"+m.ToolCallID+"="+m.Content)
		case llm.RoleUser:
			// The newest user turn carries an ephemeral date note; the
			// pairing assertions below care only about the stored text.
			content := m.Content
			if i := strings.Index(content, "\n\n[current date: "); i >= 0 {
				content = content[:i]
			}
			got = append(got, "user:"+content)
		}
	}
	want := []string{
		"user:round one",
		"assistant:gemini-call-1",
		"tool:gemini-call-1=echo:first",
		"user:round two",
		"assistant:gemini-call-1",
		"tool:gemini-call-1=echo:second",
	}
	if len(got) != len(want) {
		t.Fatalf("wire = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wire[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestWireMessagesReusedIDsWithLostFirstRound keeps the rounds independent
// when the first round's result was lost: the second round's real result must
// stay with its own call, and only the first round gets a placeholder.
func TestWireMessagesReusedIDsWithLostFirstRound(t *testing.T) {
	h := newHarness(t)
	runner := h.newRunner(&mockProvider{}, tools.NewRegistry())
	sid := runner.SessionID()

	call := `[{"id":"gemini-call-1","name":"echo","arguments":"{}"}]`
	appendStored(t, h, sid, "user", "round one", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", call)
	appendStored(t, h, sid, "user", "round two", "", "", "")
	appendStored(t, h, sid, "assistant", "", "", "", call)
	appendStored(t, h, sid, "tool", "echo:second", "gemini-call-1", "echo", "")

	wire, err := runner.wireMessages(context.Background(), false, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("wireMessages: %v", err)
	}
	var tools []llm.Message
	for _, m := range wire {
		if m.Role == llm.RoleTool {
			tools = append(tools, m)
		}
	}
	if len(tools) != 2 {
		t.Fatalf("tool messages = %d, want 2", len(tools))
	}
	if tools[0].Content != lostToolResultContent {
		t.Fatalf("first round result = %q, want the lost-result placeholder", tools[0].Content)
	}
	if tools[1].Content != "echo:second" {
		t.Fatalf("second round result = %q, want the real result of its own call", tools[1].Content)
	}
}
