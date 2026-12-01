package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// writeContextFile creates dir/name with content, creating dir first.
func writeContextFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestDiscoverContextFilePriority(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b")
	writeContextFile(t, deep, "AGENTS.md", "deep agents")
	writeContextFile(t, deep, ".go-agent.md", "deep go-agent")

	name, content := discoverContextFile(deep)
	if name != ".go-agent.md" || content != "deep go-agent" {
		t.Fatalf("deep discovery = %q %q", name, content)
	}

	if err := os.Remove(filepath.Join(deep, ".go-agent.md")); err != nil {
		t.Fatal(err)
	}
	writeContextFile(t, deep, "AGENTS.override.md", "deep override")
	name, content = discoverContextFile(deep)
	if name != "AGENTS.override.md" || content != "deep override" {
		t.Fatalf("override discovery = %q %q", name, content)
	}

	// No local files: walk up to the Git root; AGENTS.md beats CLAUDE.md there.
	writeContextFile(t, root, "CLAUDE.md", "root claude")
	writeContextFile(t, root, "AGENTS.md", "root agents")
	empty := filepath.Join(root, "a", "c")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	name, content = discoverContextFile(empty)
	if name != "AGENTS.md" || content != "root agents" {
		t.Fatalf("root discovery = %q %q", name, content)
	}

	if err := os.Remove(filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	name, content = discoverContextFile(empty)
	if name != "CLAUDE.md" || content != "root claude" {
		t.Fatalf("claude fallback = %q %q", name, content)
	}
}

func TestDiscoverContextFileStopsAtGitRoot(t *testing.T) {
	outer := t.TempDir()
	writeContextFile(t, outer, "AGENTS.md", "outside the repo")
	repo := filepath.Join(outer, "repo")
	writeContextFile(t, repo, ".git", "gitdir: elsewhere")
	work := filepath.Join(repo, "sub")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	if name, content := discoverContextFile(work); content != "" {
		t.Fatalf("discovery escaped the git root: %q %q", name, content)
	}

	writeContextFile(t, repo, "AGENTS.md", "repo rules")
	if name, content := discoverContextFile(work); name != "AGENTS.md" || content != "repo rules" {
		t.Fatalf("repo discovery = %q %q", name, content)
	}
}

func TestDiscoverContextFileWithoutGitOnlyChecksWorkDir(t *testing.T) {
	outer := t.TempDir()
	writeContextFile(t, outer, "AGENTS.md", "parent rules")
	work := filepath.Join(outer, "child")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if name, content := discoverContextFile(work); content != "" {
		t.Fatalf("non-repo discovery walked upward: %q %q", name, content)
	}
}

func TestBuildSystemPromptUsesContextFilePriority(t *testing.T) {
	work := t.TempDir()
	writeContextFile(t, work, "AGENTS.md", "agents body")
	writeContextFile(t, work, ".go-agent.md", "go-agent body")

	prompt, err := BuildSystemPrompt(PromptInputs{WorkingDir: work})
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	if !strings.Contains(prompt, "# Project instructions (.go-agent.md)") ||
		!strings.Contains(prompt, "go-agent body") {
		t.Fatalf("prompt missing .go-agent.md section: %q", prompt)
	}
	if strings.Contains(prompt, "agents body") {
		t.Fatalf("prompt also loaded a lower-priority AGENTS.md: %q", prompt)
	}
}

func readFileCall(id, path string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: "read_file", Arguments: fmt.Sprintf(`{"path":%q}`, path)}
}

// TestReadFileInjectsLocalContextOnce verifies that reading files in a
// subdirectory appends the directory's AGENTS.md as a system message exactly
// once, even across repeated reads and multiple files in one batch.
func TestReadFileInjectsLocalContextOnce(t *testing.T) {
	h := newHarness(t)
	pkg := filepath.Join(h.workDir, "pkg")
	writeContextFile(t, pkg, "AGENTS.md", "Use tabs in pkg.")
	writeContextFile(t, pkg, "main.go", "package main\n")
	writeContextFile(t, pkg, "other.go", "package pkg\n")

	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(h.workDir))

	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r1", "pkg/main.go"), readFileCall("r2", "pkg/other.go")),
		toolReply("", readFileCall("r3", "pkg/main.go")),
		textReply("done"),
	}}
	runner := h.newRunner(provider, registry)

	if _, err := runner.RunTurn(context.Background(), "read the package", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	provider.mu.Lock()
	requests := append([]llm.ChatRequest(nil), provider.requests...)
	provider.mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(requests))
	}

	countLocal := func(req llm.ChatRequest) int {
		n := 0
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "Use tabs in pkg.") {
				n++
				if m.Role != llm.RoleSystem {
					t.Fatalf("local context message role = %q, want system", m.Role)
				}
			}
		}
		return n
	}
	// First request predates any read; later requests carry exactly one copy.
	if got := countLocal(requests[0]); got != 0 {
		t.Fatalf("first request already carried local context %d time(s)", got)
	}
	for i, req := range requests[1:] {
		if got := countLocal(req); got != 1 {
			t.Fatalf("request %d carried local context %d time(s), want 1", i+1, got)
		}
	}

	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	systemCount := 0
	for _, m := range msgs {
		if m.Role == "system" && strings.Contains(m.Content, "Use tabs in pkg.") {
			systemCount++
		}
	}
	if systemCount != 1 {
		t.Fatalf("stored local context messages = %d, want 1", systemCount)
	}
}

// TestSelectCompressionSpanKeepsLocalContext verifies that an injected
// local-instructions message inside the compressible span is neither
// compressed nor handed to the summarizer, and that the summary lands at the
// first message that is actually compressed.
func TestSelectCompressionSpanKeepsLocalContext(t *testing.T) {
	injected := localContextHeaderPrefix + "pkg/AGENTS.md" + localContextHeaderSuffix + "\n\nUse tabs."
	msgs := []*store.Message{
		{ID: 1, Seq: 1, Role: "user", Content: "hello"},
		{ID: 2, Seq: 2, Role: "assistant", Content: "hi"},
		{ID: 3, Seq: 3, Role: "system", Content: injected},
		{ID: 4, Seq: 4, Role: "user", Content: "more"},
		{ID: 5, Seq: 5, Role: "assistant", Content: "sure"},
	}
	ids, middle, summarySeq := SelectCompressionSpan(msgs, 1, 1)
	// The tail is anchored to the most recent real user message ("more"), so
	// it holds messages 4-5; only message 2 stays compressible.
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("compressed ids = %v, want [2]", ids)
	}
	if summarySeq != 2 {
		t.Fatalf("summary seq = %d, want 2 (first compressed message)", summarySeq)
	}
	for _, m := range middle {
		if m.ID == 3 {
			t.Fatal("injected local instructions included in the compression transcript")
		}
	}
}

// TestSelectCompressionSpanAllLocalContext pins that a span holding nothing but
// injected instructions is left uncompressed instead of shrinking to nothing.
func TestSelectCompressionSpanAllLocalContext(t *testing.T) {
	msg := func(id int64, rel string) *store.Message {
		return &store.Message{
			ID:      id,
			Seq:     int(id),
			Role:    "system",
			Content: localContextHeaderPrefix + rel + localContextHeaderSuffix + "\n\nrules",
		}
	}
	msgs := []*store.Message{
		{ID: 1, Seq: 1, Role: "user", Content: "hello"},
		msg(2, "a/AGENTS.md"),
		msg(3, "b/AGENTS.md"),
		{ID: 4, Seq: 4, Role: "assistant", Content: "sure"},
	}
	if ids, middle, seq := SelectCompressionSpan(msgs, 1, 1); ids != nil || middle != nil || seq != 0 {
		t.Fatalf("all-protected span compressed: ids=%v middle=%d seq=%d", ids, len(middle), seq)
	}
}

// TestResumeKeepsInjectedLocalContext verifies that a resumed session restores
// the injected set from history and does not append a second copy of a
// directory's AGENTS.md.
func TestResumeKeepsInjectedLocalContext(t *testing.T) {
	h := newHarness(t)
	pkg := filepath.Join(h.workDir, "pkg")
	writeContextFile(t, pkg, "AGENTS.md", "Use tabs in pkg.")
	writeContextFile(t, pkg, "main.go", "package main\n")

	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(h.workDir))

	first := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r1", "pkg/main.go")),
		textReply("done"),
	}}
	runner := h.newRunner(first, registry)
	if _, err := runner.RunTurn(context.Background(), "read pkg/main.go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	second := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r2", "pkg/main.go")),
		textReply("done again"),
	}}
	resumed, err := NewSessionRunner(context.Background(), h.cfg(second, registry), runner.SessionID())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, err := resumed.RunTurn(context.Background(), "read it again", nil); err != nil {
		t.Fatalf("RunTurn after resume: %v", err)
	}

	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	count := 0
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("local context messages after resume = %d, want 1", count)
	}
}

// TestResumeReinjectsCompressedLocalContext verifies that instructions a
// compression pass removed from history come back on resume, rebuilt from the
// file's current content and exactly once: the directory stays in the injected
// registry, so a later read does not append a second copy.
func TestResumeReinjectsCompressedLocalContext(t *testing.T) {
	h := newHarness(t)
	pkg := filepath.Join(h.workDir, "pkg")
	writeContextFile(t, pkg, "AGENTS.md", "Use tabs in pkg.")
	writeContextFile(t, pkg, "main.go", "package main\n")

	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(h.workDir))

	first := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r1", "pkg/main.go")),
		textReply("done"),
	}}
	runner := h.newRunner(first, registry)
	if _, err := runner.RunTurn(context.Background(), "read pkg/main.go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var injected *store.Message
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			injected = m
		}
	}
	if injected == nil {
		t.Fatal("first turn did not inject local instructions")
	}

	// Compression drops the injected message from the active history, and the
	// file has changed since it was first read.
	if _, err := h.store.CompressMessages(context.Background(), runner.SessionID(), []int64{injected.ID}, "summary", 0); err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}
	writeContextFile(t, pkg, "AGENTS.md", "Use spaces in pkg.")

	second := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r2", "pkg/main.go")),
		textReply("done again"),
	}}
	resumed, err := NewSessionRunner(context.Background(), h.cfg(second, registry), runner.SessionID())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, err := resumed.RunTurn(context.Background(), "read it again", nil); err != nil {
		t.Fatalf("RunTurn after resume: %v", err)
	}

	msgs, err = h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages after resume: %v", err)
	}
	var restored []*store.Message
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			restored = append(restored, m)
		}
	}
	if len(restored) != 1 {
		t.Fatalf("local context messages after resume = %d, want 1", len(restored))
	}
	if !strings.Contains(restored[0].Content, "Use spaces in pkg.") {
		t.Fatalf("restored instructions not rebuilt from the current file: %q", restored[0].Content)
	}
}

// TestResumeDoesNotReinjectDeletedLocalContext verifies a removed instruction
// file is not resurrected on resume and does not shadow a lower-priority
// sibling: with .go-agent.md gone, the directory stays unregistered so a later
// read still injects the present AGENTS.md.
func TestResumeDoesNotReinjectDeletedLocalContext(t *testing.T) {
	h := newHarness(t)
	pkg := filepath.Join(h.workDir, "pkg")
	writeContextFile(t, pkg, ".go-agent.md", "Old rules.")
	writeContextFile(t, pkg, "main.go", "package main\n")

	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(h.workDir))

	first := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r1", "pkg/main.go")),
		textReply("done"),
	}}
	runner := h.newRunner(first, registry)
	if _, err := runner.RunTurn(context.Background(), "read pkg/main.go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var injected *store.Message
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			injected = m
		}
	}
	if injected == nil {
		t.Fatal("first turn did not inject local instructions")
	}

	if _, err := h.store.CompressMessages(context.Background(), runner.SessionID(), []int64{injected.ID}, "summary", 0); err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}
	if err := os.Remove(filepath.Join(pkg, ".go-agent.md")); err != nil {
		t.Fatalf("remove .go-agent.md: %v", err)
	}
	writeContextFile(t, pkg, "AGENTS.md", "New rules.")

	second := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r2", "pkg/main.go")),
		textReply("done again"),
	}}
	resumed, err := NewSessionRunner(context.Background(), h.cfg(second, registry), runner.SessionID())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	msgs, err = h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages after resume: %v", err)
	}
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			t.Fatalf("deleted instruction file was re-injected: %q", m.Content)
		}
	}
	if resumed.injectedContexts[filepath.Join(pkg, ".go-agent.md")] {
		t.Fatal("resume registered a deleted instruction file, which would shadow a present sibling")
	}

	// The sibling that does exist must still reach the model after resume.
	if _, err := resumed.RunTurn(context.Background(), "read it again", nil); err != nil {
		t.Fatalf("RunTurn after resume: %v", err)
	}
	msgs, err = h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages after read: %v", err)
	}
	var restored []*store.Message
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			restored = append(restored, m)
		}
	}
	if len(restored) != 1 || !strings.Contains(restored[0].Content, "New rules.") {
		t.Fatalf("sibling AGENTS.md was not injected after resume: %d message(s)", len(restored))
	}
}

// TestResumeRestoresNestedInstructionsRootToLeaf verifies that re-injected
// parent and child instructions keep the live root-to-leaf order, so the more
// specific child rules come last. A plain path sort would put "2024/…" before
// "AGENTS.md" and invert precedence.
func TestResumeRestoresNestedInstructionsRootToLeaf(t *testing.T) {
	h := newHarness(t)
	pkg := filepath.Join(h.workDir, "pkg")
	child := filepath.Join(pkg, "2024")
	writeContextFile(t, pkg, "AGENTS.md", "PARENT rules")
	writeContextFile(t, child, "AGENTS.md", "CHILD rules")
	writeContextFile(t, child, "x.go", "package x\n")

	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(h.workDir))

	first := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", readFileCall("r1", "pkg/2024/x.go")),
		textReply("done"),
	}}
	runner := h.newRunner(first, registry)
	if _, err := runner.RunTurn(context.Background(), "read pkg/2024/x.go", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	msgs, err := h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var ids []int64
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("live injection produced %d messages, want 2", len(ids))
	}
	if _, err := h.store.CompressMessages(context.Background(), runner.SessionID(), ids, "summary", 0); err != nil {
		t.Fatalf("CompressMessages: %v", err)
	}

	if _, err := NewSessionRunner(context.Background(), h.cfg(&mockProvider{}, registry), runner.SessionID()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	msgs, err = h.store.GetActiveMessages(context.Background(), runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages after resume: %v", err)
	}
	var restored []string
	for _, m := range msgs {
		if isLocalContextMessage(m) {
			restored = append(restored, m.Content)
		}
	}
	if len(restored) != 2 {
		t.Fatalf("restored %d instruction messages, want 2", len(restored))
	}
	if !strings.Contains(restored[0], "PARENT rules") || !strings.Contains(restored[1], "CHILD rules") {
		t.Fatalf("restore order is not root-to-leaf: %q then %q", restored[0], restored[1])
	}
}
