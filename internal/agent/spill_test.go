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
	"unicode/utf8"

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

func TestSpillRetentionHelpers(t *testing.T) {
	tmp := t.TempDir()
	session := "sess-1"
	mustWriteSpill := func(name, content string) string {
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	mustWriteSpill("tool_sess-1_call1.log", "one")
	mustWriteSpill("tool_sess-1_call2.log", "two")
	mustWriteSpill("tool_other_call.log", "other")
	mustWriteSpill("notes.txt", "not a spill file")

	files, size, err := SpillUsage(tmp, session)
	if err != nil || files != 2 || size != 6 {
		t.Fatalf("SpillUsage = %d, %d, %v", files, size, err)
	}

	files, removedSize, err := RemoveSpilledOutput(tmp, session)
	if err != nil || files != 2 || removedSize != 6 {
		t.Fatalf("RemoveSpilledOutput = %d, %d, %v", files, removedSize, err)
	}
	for _, keep := range []string{"tool_other_call.log", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(tmp, keep)); err != nil {
			t.Fatalf("%s was removed: %v", keep, err)
		}
	}
	if files, _, err := SpillUsage(tmp, session); err != nil || files != 0 {
		t.Fatalf("usage after removal = %d, %v", files, err)
	}

	old := mustWriteSpill("tool_aged_call.log", "aged")
	past := time.Now().AddDate(0, 0, -10)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	mustWriteSpill("tool_fresh_call.log", "fresh")
	files, size, err = PruneSpilledOutput(tmp, time.Now().AddDate(0, 0, -7))
	if err != nil || files != 1 || size != 4 {
		t.Fatalf("PruneSpilledOutput = %d, %d, %v", files, size, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("aged spill file not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "tool_fresh_call.log")); err != nil {
		t.Fatalf("fresh spill file removed: %v", err)
	}
}

func TestClampToolOutputToIsRuneSafeAndBounded(t *testing.T) {
	// A single-line JSON payload of CJK text, like a tos_get_stage result.
	text := `{"stage":"承擔罪孽的擁抱","waves":[` +
		strings.Repeat(`{"技能":"悸動指數 -20，心動臨界"}`, 400) + `]}`
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) == len(text) {
		t.Fatalf("fixture is not multi-byte UTF-8")
	}
	got := clampToolOutputTo(text, 4096)
	if len(got) > 4096 {
		t.Fatalf("clamped to %d bytes, want <= 4096", len(got))
	}
	if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatal("clamp split a multi-byte rune")
	}
	if !strings.Contains(got, "…[middle omitted]…") {
		t.Fatalf("missing middle marker: %q", got[:80])
	}
	if !strings.HasPrefix(got, `{"stage":"承擔罪孽的擁抱"`) || !strings.HasSuffix(got, `]}`) {
		t.Fatalf("head/tail structure lost: %q … %q", got[:80], got[len(got)-40:])
	}
	if clampToolOutputTo(text, 0) != text {
		t.Fatal("limit 0 must keep the output whole")
	}
	if clampToolOutputTo("short", 4096) != "short" {
		t.Fatal("output under the limit was modified")
	}

	// Every cut point inside a run of 3-byte runes must still yield valid
	// UTF-8, never a replacement character, and never exceed the limit.
	runes := strings.Repeat("心動臨界悸動指數", 50)
	for limit := 40; limit <= 55; limit++ {
		c := clampToolOutputTo(runes, limit)
		if len(c) > limit || !utf8.ValidString(c) || strings.ContainsRune(c, utf8.RuneError) {
			t.Fatalf("limit %d: len=%d valid=%v", limit, len(c), utf8.ValidString(c))
		}
		if !strings.HasPrefix(c, "心") || !strings.HasSuffix(c, "數") {
			t.Fatalf("limit %d: head/tail lost: %q", limit, c)
		}
	}
}

// TestGuestInlineLimitKeepsOutputInMemoryWithoutReadFileHint mirrors the
// browser guest surface: no spill file, no read_file footer, no server path,
// and a 64 KiB inline bound aligned with the hosted MCP server's ceiling.
func TestGuestInlineLimitKeepsOutputInMemoryWithoutReadFileHint(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// ~40 KiB single-line JSON: bigger than the 16 KiB spill bound, under the
	// guest inline limit, so the guest model must receive it whole.
	medium := `{"waves":[` + strings.Repeat(`{"技能":"悸動指數 -20"}`, 700) + `]}`
	if len(medium) <= spillThresholdBytes || len(medium) >= guestLimitForTest {
		t.Fatalf("fixture is %d bytes, want between %d and %d", len(medium), spillThresholdBytes, guestLimitForTest)
	}
	// ~88 KiB: over the guest inline limit, so it is clamped in memory.
	large := strings.Repeat("心動臨界 悸動指數 -20 ", 4000)
	for _, tc := range []struct {
		name string
		text string
	}{{"medium", medium}, {"large", large}} {
		t.Run(tc.name, func(t *testing.T) {
			h := h
			reg := tools.NewRegistry()
			reg.Register(&bigOutputTool{text: tc.text})
			provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
				toolReply("", toolCall("call-guest", "big_output", "{}")),
				textReply("ok"),
			}}
			cfg := h.cfg(provider, reg)
			cfg.DisableToolOutputSpill = true
			cfg.InlineToolOutputLimit = guestLimitForTest
			runner, err := NewSessionRunner(ctx, cfg, "")
			if err != nil {
				t.Fatalf("NewSessionRunner: %v", err)
			}
			if _, err := runner.RunTurn(ctx, "produce a lot", nil); err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			msgs, err := h.store.GetActiveMessages(ctx, runner.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			var content string
			for _, m := range msgs {
				if m.Role == "tool" && m.ToolCallID == "call-guest" {
					content = m.Content
				}
			}
			if content == "" {
				t.Fatal("tool result missing")
			}
			for _, banned := range []string{"read_file", "saved to", "tool_", "/tmp"} {
				if strings.Contains(content, banned) {
					t.Fatalf("guest tool output mentions %q: %q", banned, content[len(content)-200:])
				}
			}
			if !utf8.ValidString(content) || strings.ContainsRune(content, utf8.RuneError) {
				t.Fatal("guest tool output is not valid UTF-8")
			}
			if tc.name == "medium" {
				if content != tc.text {
					t.Fatalf("40 KiB result was modified: %d bytes stored, want %d", len(content), len(tc.text))
				}
			} else {
				if len(content) > guestLimitForTest {
					t.Fatalf("inline clamp left %d bytes, want <= %d", len(content), guestLimitForTest)
				}
				if !strings.Contains(content, "…[middle omitted]…") {
					t.Fatal("large result was not clamped")
				}
			}
			entries, err := os.ReadDir(h.paths.TmpDir)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "tool_") {
					t.Fatalf("guest turn wrote a spill file: %s", e.Name())
				}
			}
		})
	}
}

// guestLimitForTest mirrors cli.guestInlineToolOutputLimit; the two must stay
// equal (the CLI package cannot be imported from an external-caller test).
const guestLimitForTest = 64 * 1024

func TestSpillRetentionRefusesSymlinkedDir(t *testing.T) {
	base := t.TempDir()
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "tool_x_1.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "tmp-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := RemoveSpilledOutput(link, "x"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("RemoveSpilledOutput = %v, want symlink refusal", err)
	}
	if _, _, err := PruneSpilledOutput(link, time.Now()); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("PruneSpilledOutput = %v, want symlink refusal", err)
	}
	if _, err := os.Stat(filepath.Join(target, "tool_x_1.log")); err != nil {
		t.Fatal("symlink target content was touched")
	}
}
