package store

import (
	"context"
	"testing"
	"time"
)

func TestSubagentJobLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	job := &SubagentJob{
		ID:        "job-1",
		SessionID: "sess-1",
		Goal:      "index the logs",
		Status:    SubagentRunning,
		Branch:    "agent/job-1",
		Worktree:  "/repo/.worktrees/agent-job-1",
	}
	if err := st.CreateSubagentJob(ctx, job); err != nil {
		t.Fatalf("CreateSubagentJob: %v", err)
	}
	if job.CreatedAt.IsZero() || job.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not filled: %+v", job)
	}

	got, err := st.GetSubagentJob(ctx, "job-1", "sess-1")
	if err != nil {
		t.Fatalf("GetSubagentJob: %v", err)
	}
	if got.Goal != "index the logs" || got.Status != SubagentRunning ||
		got.Branch != "agent/job-1" || got.Worktree != "/repo/.worktrees/agent-job-1" {
		t.Fatalf("job roundtrip = %+v", got)
	}

	if err := st.UpdateSubagentJobResult(ctx, "job-1", SubagentCompleted,
		"done", "", 3, " main.go | 2 ++\n 1 file changed"); err != nil {
		t.Fatalf("UpdateSubagentJobResult: %v", err)
	}
	got, err = st.GetSubagentJob(ctx, "job-1", "sess-1")
	if err != nil {
		t.Fatalf("GetSubagentJob after update: %v", err)
	}
	if got.Status != SubagentCompleted || got.Output != "done" || got.Iterations != 3 ||
		got.DiffStat == "" {
		t.Fatalf("updated job = %+v", got)
	}
	if !got.UpdatedAt.After(got.CreatedAt) && !got.UpdatedAt.Equal(got.CreatedAt) {
		t.Fatalf("updated_at not advanced: %+v", got)
	}

	if err := st.UpdateSubagentJobResult(ctx, "missing", SubagentCompleted, "", "", 0, ""); err != ErrNotFound {
		t.Fatalf("update missing err = %v, want ErrNotFound", err)
	}
	if _, err := st.GetSubagentJob(ctx, "missing", "sess-1"); err != ErrNotFound {
		t.Fatalf("get missing err = %v, want ErrNotFound", err)
	}
	// A job owned by another session reads as not found, not as a leak.
	if _, err := st.GetSubagentJob(ctx, "job-1", "sess-2"); err != ErrNotFound {
		t.Fatalf("cross-session get err = %v, want ErrNotFound", err)
	}
	if got, err := st.GetSubagentJob(ctx, "job-1", ""); err != nil || got.ID != "job-1" {
		t.Fatalf("explicit all-sessions get = %+v, %v", got, err)
	}
}

func TestListSubagentJobsNewestFirst(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for i, id := range []string{"old", "middle", "new"} {
		job := &SubagentJob{
			ID:        id,
			SessionID: "sess",
			Goal:      id,
			Status:    SubagentRunning,
			CreatedAt: time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC),
		}
		if err := st.CreateSubagentJob(ctx, job); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if err := st.CreateSubagentJob(ctx, &SubagentJob{
		ID: "other-chat", SessionID: "sess-2", Goal: "other", Status: SubagentRunning,
		CreatedAt: time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("create other-chat: %v", err)
	}

	jobs, err := st.ListSubagentJobs(ctx, "sess", 2)
	if err != nil {
		t.Fatalf("ListSubagentJobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].ID != "new" || jobs[1].ID != "middle" {
		t.Fatalf("list = %+v", jobs)
	}
	empty, err := st.ListSubagentJobs(ctx, "sess", 0)
	if err != nil {
		t.Fatalf("ListSubagentJobs default: %v", err)
	}
	if len(empty) != 3 {
		t.Fatalf("default list = %d jobs, want 3", len(empty))
	}
	for _, job := range empty {
		if job.SessionID != "sess" {
			t.Fatalf("session-scoped list leaked %+v", job)
		}
	}
	all, err := st.ListSubagentJobs(ctx, "", 0)
	if err != nil {
		t.Fatalf("explicit all-sessions list: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("all-sessions list = %d jobs, want 4", len(all))
	}
}
