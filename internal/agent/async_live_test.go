package agent

import (
	"context"
	"testing"
)

// TestAsyncAgentManagerLiveCount pins the idle-reset guard's input: LiveCount
// tracks running jobs and is nil-safe for runners with subagents disabled.
func TestAsyncAgentManagerLiveCount(t *testing.T) {
	var nilManager *AsyncAgentManager
	if got := nilManager.LiveCount(); got != 0 {
		t.Fatalf("nil manager LiveCount = %d, want 0", got)
	}

	m := newAsyncAgentManager(nil, nil, 0)
	if got := m.LiveCount(); got != 0 {
		t.Fatalf("fresh manager LiveCount = %d, want 0", got)
	}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.track("job-1", cancel)
	m.track("job-2", cancel)
	if got := m.LiveCount(); got != 2 {
		t.Fatalf("LiveCount with two jobs = %d, want 2", got)
	}
	m.release("job-1")
	if got := m.LiveCount(); got != 1 {
		t.Fatalf("LiveCount after one release = %d, want 1", got)
	}
	m.release("job-2")
	if got := m.LiveCount(); got != 0 {
		t.Fatalf("LiveCount after all released = %d, want 0", got)
	}
}
