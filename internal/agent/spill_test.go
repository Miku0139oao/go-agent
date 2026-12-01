package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// slowReadOnlyTool sleeps before returning, so concurrency is measurable.
type slowReadOnlyTool struct {
	name  string
	delay time.Duration
	saw   *atomic.Int32
}

func (s *slowReadOnlyTool) Name() string                     { return s.name }
func (s *slowReadOnlyTool) Description() string              { return "slow read-only tool" }
func (s *slowReadOnlyTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (s *slowReadOnlyTool) IsReadOnly() bool                 { return true }
func (s *slowReadOnlyTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	s.saw.Add(1)
	return "done:" + s.name, nil
}

func TestParallelReadOnlyToolsAreConcurrentAndOrdered(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	reg := tools.NewRegistry()
	var saw atomic.Int32
	for _, name := range []string{"slow_a", "slow_b", "slow_c"} {
		reg.Register(&slowReadOnlyTool{name: name, delay: 100 * time.Millisecond, saw: &saw})
	}
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("",
			toolCall("c1", "slow_a", "{}"),
			toolCall("c2", "slow_b", "{}"),
			toolCall("c3", "slow_c", "{}")),
		textReply("done"),
	}}
	runner := h.newRunner(provider, reg)

	start := time.Now()
	if _, err := runner.RunTurn(ctx, "run all three", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	elapsed := time.Since(start)
	if got := saw.Load(); got != 3 {
		t.Fatalf("tools ran %d times, want 3", got)
	}
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("three 100ms read-only tools took %s; they did not run concurrently", elapsed)
	}

	// Persisted results follow the original tool-call order.
	msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	var stored []string
	for _, m := range msgs {
		if m.Role == "tool" {
			stored = append(stored, m.ToolCallID)
		}
	}
	if got := strings.Join(stored, ","); got != "c1,c2,c3" {
		t.Fatalf("stored tool order = %q, want c1,c2,c3", got)
	}

	// The next model request sees the same order.
	req := provider.lastRequest(t)
	var wired []string
	for _, m := range req.Messages {
		if m.Role == llm.RoleTool {
			wired = append(wired, m.ToolCallID)
		}
	}
	if got := strings.Join(wired, ","); got != "c1,c2,c3" {
		t.Fatalf("wire tool order = %q, want c1,c2,c3", got)
	}
}

// bigOutputTool returns a fixed large payload.
type bigOutputTool struct{ text string }

func (b *bigOutputTool) Name() string                     { return "big_output" }
func (b *bigOutputTool) Description() string              { return "returns a large payload" }
func (b *bigOutputTool) ParametersSchema() map[string]any { return map[string]any{"type": "object"} }
func (b *bigOutputTool) Execute(context.Context, json.RawMessage) (string, error) {
	return b.text, nil
}

func TestOversizedToolOutputSpillsToDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	full := strings.Repeat("line of output\n", 3000) // ~48 KB, 3000 lines
	reg := tools.NewRegistry()
	reg.Register(&bigOutputTool{text: full})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-big", "big_output", "{}")),
		textReply("ok"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(ctx, "produce a lot", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	var content string
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "call-big" {
			content = m.Content
		}
	}
	if content == "" {
		t.Fatal("tool result missing")
	}
	if len(content) > spillThresholdBytes+4096 {
		t.Fatalf("transcript tool output = %d bytes, not bounded", len(content))
	}
	if !strings.Contains(content, "line of output") {
		t.Fatalf("digest lost the head of the output: %q", content[:200])
	}
	if !strings.Contains(content, "full output:") || !strings.Contains(content, "saved to") {
		t.Fatalf("digest does not reference the spill file: %q", content[len(content)-300:])
	}
	// The omitted range must be named exactly so one read_file call retrieves
	// it: 3001 lines total, head 40, tail 60 → lines 41-2941.
	if !strings.Contains(content, "Lines 41-2941 are omitted") {
		t.Fatalf("digest does not name the omitted range: %q", content[len(content)-300:])
	}
	if !strings.Contains(content, "start_line=41 end_line=2941") {
		t.Fatalf("digest does not give read_file parameters: %q", content[len(content)-300:])
	}

	path := filepath.Join(h.paths.TmpDir, spillFileName(runner.SessionID(), "call-big"))
	if !strings.Contains(content, path) {
		t.Fatalf("digest does not contain the spill path %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("spill file: %v", err)
	}
	if string(data) != full {
		t.Fatalf("spill file has %d bytes, want the full %d", len(data), len(full))
	}
}

func TestSmallToolOutputIsNotSpilled(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	small := "just a few lines\nsecond line\n"
	reg := tools.NewRegistry()
	reg.Register(&bigOutputTool{text: small})
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-small", "big_output", "{}")),
		textReply("ok"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(ctx, "produce a little", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "call-small" {
			if m.Content != small {
				t.Fatalf("small output was modified: %q", m.Content)
			}
			return
		}
	}
	t.Fatal("tool result missing")
}

func TestReadFileOutputIsExemptFromSpill(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	path := filepath.Join(h.workDir, "large.txt")
	content := strings.Repeat("0123456789abcdef\n", 2000) // ~34 KB
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry()
	reg.Register(tools.NewReadFileTool(h.workDir))
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-read", "read_file", `{"path":"large.txt"}`)),
		textReply("ok"),
	}}
	runner := h.newRunner(provider, reg)
	if _, err := runner.RunTurn(ctx, "read the large file", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role != "tool" || m.ToolCallID != "call-read" {
			continue
		}
		if strings.Contains(m.Content, "saved to") || strings.Contains(m.Content, "middle omitted") {
			t.Fatalf("read_file output was spilled instead of paginated: %q", m.Content[:200])
		}
		if !strings.Contains(m.Content, "0123456789abcdef") {
			t.Fatal("read_file content missing")
		}
		return
	}
	t.Fatal("tool result missing")
}
