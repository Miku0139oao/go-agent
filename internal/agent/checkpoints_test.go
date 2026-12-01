package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestRunTurnCheckpointsFileEditsAndRollback(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "write_file", `{"path":"notes.txt","content":"v2"}`)),
		textReply("done"),
	}}
	reg := tools.NewRegistry()
	reg.Register(tools.NewWriteFileTool(h.workDir))
	runner := h.newRunner(provider, reg)

	path := filepath.Join(h.workDir, "notes.txt")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := runner.RunTurn(context.Background(), "update notes", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "v2" {
		t.Fatalf("file after turn = %q", data)
	}

	recorder := runner.Checkpoints()
	if recorder == nil {
		t.Fatal("runner has no checkpoint recorder")
	}
	turns, err := recorder.ListTurns()
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != 1 || turns[0].Files != 1 {
		t.Fatalf("turns = %+v", turns)
	}

	// Conversation rollback and file rollback are independent: /undo removes
	// the turn's messages, /rollback restores the files.
	if _, _, err := runner.UndoLastTurn(context.Background()); err != nil {
		t.Fatalf("UndoLastTurn: %v", err)
	}
	report, err := recorder.RestoreTurn(turns[0].TurnID)
	if err != nil {
		t.Fatalf("RestoreTurn: %v", err)
	}
	if len(report.Restored) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if data, _ := os.ReadFile(path); string(data) != "v1" {
		t.Fatalf("file after rollback = %q", data)
	}
}

func TestRunTurnNewFileCheckpointRemovesIt(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "write_file", `{"path":"generated.txt","content":"new"}`)),
		textReply("done"),
	}}
	reg := tools.NewRegistry()
	reg.Register(tools.NewWriteFileTool(h.workDir))
	runner := h.newRunner(provider, reg)

	if _, err := runner.RunTurn(context.Background(), "create a file", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	path := filepath.Join(h.workDir, "generated.txt")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file was not created: %v", err)
	}
	turns, _ := runner.Checkpoints().ListTurns()
	if len(turns) != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	report, err := runner.Checkpoints().RestoreTurn(turns[0].TurnID)
	if err != nil {
		t.Fatalf("RestoreTurn: %v", err)
	}
	if len(report.Removed) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("generated file still exists: %v", err)
	}
}

func TestRunTurnNoOpWriteLeavesNoCheckpoint(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", toolCall("call-1", "write_file", `{"path":"same.txt","content":"same"}`)),
		textReply("done"),
	}}
	reg := tools.NewRegistry()
	reg.Register(tools.NewWriteFileTool(h.workDir))
	runner := h.newRunner(provider, reg)

	path := filepath.Join(h.workDir, "same.txt")
	if err := os.WriteFile(path, []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.RunTurn(context.Background(), "rewrite the same content", nil); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	turns, err := runner.Checkpoints().ListTurns()
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if len(turns) != 0 {
		t.Fatalf("no-op write created checkpoints: %+v", turns)
	}
}
