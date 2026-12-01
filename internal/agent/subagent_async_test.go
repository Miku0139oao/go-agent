package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func newAsyncRunner(t *testing.T, h *harness, provider llm.Provider, registry *tools.Registry, sessionID string) *SubagentRunner {
	t.Helper()
	if registry == nil {
		registry = tools.NewRegistry()
		registry.Register(&echoTool{name: "echo", saw: &atomic.Int32{}})
	}
	return NewSubagentRunner(SubagentConfig{
		Provider:       provider,
		Model:          "mock-model",
		MaxTokens:      1024,
		MaxDepth:       1,
		MaxIterations:  5,
		BaseRegistry:   registry,
		DefaultWorkDir: h.workDir,
		Store:          h.store,
		SessionID:      func() string { return sessionID },
	}, 0)
}

// blockingProvider keeps a child model call open until its context ends.
type blockingProvider struct{}

func (p *blockingProvider) Name() string { return "blocking" }

func (p *blockingProvider) Stream(ctx context.Context, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		<-ctx.Done()
		ch <- llm.StreamEvent{Type: llm.EventError, Err: ctx.Err()}
	}()
	return ch, nil
}

func TestAsyncCancelMarksJobCancelled(t *testing.T) {
	h := newHarness(t)
	sub := newAsyncRunner(t, h, &blockingProvider{}, nil, "sess-cancel")

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{
		{Goal: "block forever", Async: true},
	})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	jobID := outputs[0].JobID
	if jobID == "" {
		t.Fatalf("no job id: %+v", outputs[0])
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		if sub.AgentJobs().Cancel(jobID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never became cancellable")
		}
		time.Sleep(time.Millisecond)
	}
	sub.AgentJobs().Wait()

	job, err := h.store.GetSubagentJob(context.Background(), jobID, "sess-cancel")
	if err != nil {
		t.Fatalf("GetSubagentJob: %v", err)
	}
	if job.Status != store.SubagentCancelled {
		t.Fatalf("job status = %q, want cancelled (error %q)", job.Status, job.Error)
	}
	if sub.AgentJobs().Cancel(jobID) {
		t.Fatal("finished job still reports cancellable")
	}
}

func TestAsyncDelegationRunsInBackground(t *testing.T) {
	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("background report"),
	}}
	sub := newAsyncRunner(t, h, provider, nil, "sess-async")

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{
		{Goal: "background job", Async: true},
	})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if len(outputs) != 1 {
		t.Fatalf("outputs = %d, want 1", len(outputs))
	}
	out := outputs[0]
	if out.Status != tools.DelegateStatusStarted || out.JobID == "" || out.Err != "" {
		t.Fatalf("async output = %+v", out)
	}

	sub.AgentJobs().Wait()

	job, err := h.store.GetSubagentJob(context.Background(), out.JobID, "sess-async")
	if err != nil {
		t.Fatalf("GetSubagentJob: %v", err)
	}
	if job.Status != store.SubagentCompleted {
		t.Fatalf("job status = %q, want completed", job.Status)
	}
	if !strings.Contains(job.Output, "background report") {
		t.Fatalf("job output = %q", job.Output)
	}
	if job.SessionID != "sess-async" || job.Iterations != 1 {
		t.Fatalf("job row = %+v", job)
	}

	list, err := sub.AgentJobs().List(10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != out.JobID || list[0].Status != store.SubagentCompleted {
		t.Fatalf("list = %+v", list)
	}
}

func TestAsyncSteerReachesChild(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	provider := &mockProvider{
		replies: []func(llm.ChatRequest) *llm.CompletionResponse{
			toolReply("", llm.ToolCall{ID: "c1", Name: "echo", Arguments: `{"value":"x"}`}),
			textReply("done"),
		},
		gate: func(call int) {
			if call == 0 {
				<-release
			}
		},
	}
	sub := newAsyncRunner(t, h, provider, nil, "sess-steer")

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{
		{Goal: "steerable job", Async: true},
	})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	if !sub.AgentJobs().Steer(outputs[0].JobID, "focus on the failing test") {
		t.Fatal("Steer returned false for a running job")
	}
	close(release)
	sub.AgentJobs().Wait()

	if got := provider.requestCount(); got < 2 {
		t.Fatalf("provider calls = %d, want at least 2", got)
	}
	second := provider.requests[1]
	found := false
	for _, m := range second.Messages {
		if m.Role == llm.RoleUser &&
			strings.Contains(m.Content, subagentSteerPrefix) &&
			strings.Contains(m.Content, "focus on the failing test") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("steering message missing from second child request: %+v", second.Messages)
	}
}

func TestSyncWorktreeIsolation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")

	h := newHarness(t)
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		toolReply("", llm.ToolCall{ID: "w1", Name: "write_file", Arguments: `{"path":"child.txt","content":"hello from the child"}`}),
		textReply("wrote the file"),
	}}
	registry := tools.NewRegistry()
	registry.Register(tools.NewWriteFileTool(repo))
	sub := newAsyncRunner(t, h, provider, registry, "sess-worktree")

	outputs, err := sub.RunTasks(context.Background(), []tools.DelegateTaskInput{
		{Goal: "write child.txt", WorkingDir: repo, WorktreeIsolation: true},
	})
	if err != nil {
		t.Fatalf("RunTasks: %v", err)
	}
	out := outputs[0]
	if out.Err != "" {
		t.Fatalf("task failed: %s", out.Err)
	}
	if !strings.HasPrefix(out.Branch, "agent/") || out.Worktree == "" {
		t.Fatalf("worktree output = %+v", out)
	}
	if !strings.Contains(out.DiffStat, "child.txt") {
		t.Fatalf("diff stat missing child.txt: %q", out.DiffStat)
	}
	if _, err := os.Stat(filepath.Join(out.Worktree, "child.txt")); err != nil {
		t.Fatalf("child file missing from worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "child.txt")); !os.IsNotExist(err) {
		t.Fatalf("child wrote outside its worktree: %v", err)
	}
	if branch, err := runGit(context.Background(), out.Worktree, "rev-parse", "--abbrev-ref", "HEAD"); err != nil || branch != out.Branch {
		t.Fatalf("worktree branch = %q (err %v), want %q", branch, err, out.Branch)
	}
}

// agent_manage must not leak delegated work across sessions: a manager bound
// to one chat only lists and reads its own jobs.
func TestAgentJobsScopedToSession(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	job := &store.SubagentJob{ID: "job-a", SessionID: "sess-a", Goal: "g", Status: store.SubagentCompleted}
	if err := h.store.CreateSubagentJob(ctx, job); err != nil {
		t.Fatalf("CreateSubagentJob: %v", err)
	}

	a := newAsyncAgentManager(h.store, func() string { return "sess-a" }, 0)
	b := newAsyncAgentManager(h.store, func() string { return "sess-b" }, 0)

	infosA, err := a.List(10)
	if err != nil || len(infosA) != 1 || infosA[0].ID != "job-a" {
		t.Fatalf("owner List = %+v, %v", infosA, err)
	}
	if infosB, err := b.List(10); err != nil || len(infosB) != 0 {
		t.Fatalf("other session List = %+v, %v (cross-session leak)", infosB, err)
	}
	if _, ok := b.Get("job-a"); ok {
		t.Fatal("other session Get leaked a job")
	}
	if info, ok := a.Get("job-a"); !ok || info.ID != "job-a" {
		t.Fatalf("owner Get = %+v, %v", info, ok)
	}

	// An unscoped manager (non-session contexts, tests) still sees everything.
	all := newAsyncAgentManager(h.store, nil, 0)
	if infos, err := all.List(10); err != nil || len(infos) != 1 {
		t.Fatalf("unscoped List = %+v, %v", infos, err)
	}
}

// TestAsyncDelegationRespectsMaxConcurrent pins the bound: background jobs
// consume subagent.max_concurrent slots, a start beyond the bound is refused
// with a clear error, and cancelling a job frees its slot.
func TestAsyncDelegationRespectsMaxConcurrent(t *testing.T) {
	h := newHarness(t)
	sub := newAsyncRunner(t, h, &blockingProvider{}, nil, "sess-limit")
	ctx := context.Background()

	first, err := sub.RunTasks(ctx, []tools.DelegateTaskInput{{Goal: "block one", Async: true}})
	if err != nil {
		t.Fatalf("first RunTasks: %v", err)
	}
	if first[0].JobID == "" {
		t.Fatalf("first async job did not start: %+v", first[0])
	}

	second, err := sub.RunTasks(ctx, []tools.DelegateTaskInput{{Goal: "block two", Async: true}})
	if err != nil {
		t.Fatalf("second RunTasks: %v", err)
	}
	if second[0].JobID != "" || !strings.Contains(second[0].Err, "max_concurrent") {
		t.Fatalf("second async job = %+v, want a max_concurrent refusal", second[0])
	}

	// Cancelling the first job releases its slot once its goroutine exits.
	if !sub.AgentJobs().Cancel(first[0].JobID) {
		t.Fatal("cancel of the first job failed")
	}
	sub.AgentJobs().Wait()
	third, err := sub.RunTasks(ctx, []tools.DelegateTaskInput{{Goal: "block three", Async: true}})
	if err != nil {
		t.Fatalf("third RunTasks: %v", err)
	}
	if third[0].JobID == "" {
		t.Fatalf("slot was not released after cancel: %+v", third[0])
	}
	sub.AgentJobs().Cancel(third[0].JobID)
	sub.AgentJobs().Wait()
}
