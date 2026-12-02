package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

const (
	// asyncJobTimeout bounds a background subagent even when the parent turn is
	// long over.
	asyncJobTimeout = 30 * time.Minute
	// subagentSteerPrefix marks parent guidance injected into a child loop.
	subagentSteerPrefix = "[Steering message from the parent agent — apply it to the rest of this task.]\n"
)

// asyncJob is the live control state of one background subagent.
type asyncJob struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	steer  []string
}

func (j *asyncJob) drainSteer() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.steer) == 0 {
		return nil
	}
	out := j.steer
	j.steer = nil
	return out
}

// AsyncAgentManager tracks background subagent jobs. Job history lives in
// state.db; this type only holds cancellation, steering and concurrency
// bookkeeping.
type AsyncAgentManager struct {
	store *store.Store
	// sessionID scopes job history to the owning session, so agent_manage in
	// one chat can never list or read another chat's delegated work. Nil or
	// empty keeps the unscoped whole-store behavior.
	sessionID func() string
	// max bounds concurrently running background jobs (subagent.max_concurrent);
	// zero leaves them unbounded.
	max int

	mu     sync.Mutex
	live   map[string]*asyncJob
	active int
	wg     sync.WaitGroup
}

// newAsyncAgentManager creates a manager backed by st, scoped to the session
// returned by sessionID (nil for an unscoped manager), allowing at most
// maxConcurrent background jobs at once (zero for no bound).
func newAsyncAgentManager(st *store.Store, sessionID func() string, maxConcurrent int) *AsyncAgentManager {
	return &AsyncAgentManager{
		store:     st,
		sessionID: sessionID,
		max:       maxConcurrent,
		live:      make(map[string]*asyncJob),
	}
}

// tryStart reserves one background-job slot. It reports the configured bound
// and whether a slot was free.
func (m *AsyncAgentManager) tryStart() (max int, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.max > 0 && m.active >= m.max {
		return m.max, false
	}
	m.active++
	return m.max, true
}

// releaseSlot frees a slot reserved by tryStart.
func (m *AsyncAgentManager) releaseSlot() {
	m.mu.Lock()
	if m.active > 0 {
		m.active--
	}
	m.mu.Unlock()
}

// owner returns the session jobs are scoped to, or "" when unscoped.
func (m *AsyncAgentManager) owner() string {
	if m == nil || m.sessionID == nil {
		return ""
	}
	return strings.TrimSpace(m.sessionID())
}

func (m *AsyncAgentManager) track(id string, cancel context.CancelFunc) *asyncJob {
	job := &asyncJob{cancel: cancel}
	m.mu.Lock()
	m.live[id] = job
	m.mu.Unlock()
	return job
}

func (m *AsyncAgentManager) release(id string) {
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
}

func (m *AsyncAgentManager) running(id string) (*asyncJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.live[id]
	return job, ok
}

// LiveCount reports how many background jobs are currently running for this
// manager. It takes only the manager's own lock, never the session runner's
// turn-held mutex, so callers on the hot path can consult it safely.
func (m *AsyncAgentManager) LiveCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.live)
}

// List implements tools.AgentJobManager, returning the newest jobs first.
// Only the owning session's jobs are visible; an unscoped manager (nil
// sessionID) is an explicit all-sessions read kept for non-session contexts.
func (m *AsyncAgentManager) List(limit int) ([]tools.AgentJobInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	jobs, err := m.store.ListSubagentJobs(ctx, m.owner(), limit)
	if err != nil {
		return nil, err
	}
	out := make([]tools.AgentJobInfo, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, agentJobInfo(job))
	}
	return out, nil
}

// Get implements tools.AgentJobManager. A job owned by another session is
// reported as not found.
func (m *AsyncAgentManager) Get(id string) (tools.AgentJobInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	job, err := m.store.GetSubagentJob(ctx, id, m.owner())
	if err != nil {
		return tools.AgentJobInfo{}, false
	}
	return agentJobInfo(job), true
}

// Cancel implements tools.AgentJobManager. Only live jobs can be cancelled.
func (m *AsyncAgentManager) Cancel(id string) bool {
	job, ok := m.running(id)
	if !ok {
		return false
	}
	job.cancel()
	return true
}

// Steer implements tools.AgentJobManager: the message is delivered before the
// child's next model call. Only live jobs accept steering.
func (m *AsyncAgentManager) Steer(id, message string) bool {
	job, ok := m.running(id)
	if !ok {
		return false
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return false
	}
	job.mu.Lock()
	job.steer = append(job.steer, message)
	job.mu.Unlock()
	return true
}

// Wait blocks until every tracked job has finished. Job history stays in the
// store; this is mainly useful for tests and orderly shutdown.
func (m *AsyncAgentManager) Wait() { m.wg.Wait() }

func agentJobInfo(job *store.SubagentJob) tools.AgentJobInfo {
	return tools.AgentJobInfo{
		ID:         job.ID,
		SessionID:  job.SessionID,
		Goal:       job.Goal,
		Status:     job.Status,
		Output:     job.Output,
		Error:      job.Error,
		Iterations: job.Iterations,
		Branch:     job.Branch,
		Worktree:   job.Worktree,
		DiffStat:   job.DiffStat,
		CreatedAt:  job.CreatedAt,
		UpdatedAt:  job.UpdatedAt,
	}
}

// newAgentTaskID returns a short random identifier used for job ids, branch
// names and worktree directories.
func newAgentTaskID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// prepareWorktree resolves the child's working directory and, when
// worktree_isolation is requested, creates a fresh Git worktree on branch
// agent/<jobID>. On failure the returned output carries the error.
func (r *SubagentRunner) prepareWorktree(ctx context.Context, task tools.DelegateTaskInput, jobID string, index int) (string, tools.DelegateTaskOutput, bool) {
	out := tools.DelegateTaskOutput{Index: index, Goal: task.Goal}
	workDir := strings.TrimSpace(task.WorkingDir)
	if workDir == "" {
		workDir = r.cfg.DefaultWorkDir
	}
	if !task.WorktreeIsolation {
		return workDir, out, true
	}
	if workDir == "" {
		out.Err = "worktree_isolation requires a working directory"
		return "", out, false
	}
	top, err := runGit(ctx, workDir, "rev-parse", "--show-toplevel")
	if err != nil {
		out.Err = "worktree_isolation requires a Git repository: " + err.Error()
		return "", out, false
	}
	repoRoot := filepath.FromSlash(strings.TrimSpace(top))
	if repoRoot == "" {
		out.Err = "worktree_isolation requires a Git repository"
		return "", out, false
	}
	branch := "agent/" + jobID
	path := filepath.Join(repoRoot, ".worktrees", "agent-"+jobID)
	if _, statErr := os.Stat(path); statErr == nil {
		out.Err = fmt.Sprintf("worktree_isolation: %s already exists", path)
		return "", out, false
	}
	if _, err := runGit(ctx, repoRoot, "worktree", "add", "-b", branch, path, "HEAD"); err != nil {
		out.Err = "worktree_isolation: " + err.Error()
		return "", out, false
	}
	out.Branch = branch
	out.Worktree = path
	return path, out, true
}

// runGit runs one git command rooted at dir and returns its trimmed combined
// output. Failures include the command's stderr.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		if text == "" {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), text)
	}
	return text, nil
}

// worktreeDiffStat summarizes a child worktree's changes against HEAD. git
// diff omits untracked files, so newly created files are listed separately.
func worktreeDiffStat(ctx context.Context, path string) string {
	var parts []string
	if out, err := runGit(ctx, path, "diff", "--stat", "HEAD"); err == nil {
		if out = strings.TrimSpace(out); out != "" {
			parts = append(parts, out)
		}
	}
	if out, err := runGit(ctx, path, "ls-files", "--others", "--exclude-standard"); err == nil {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		const maxUntracked = 50
		for i, line := range lines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			if i >= maxUntracked {
				parts = append(parts, fmt.Sprintf(" …and %d more untracked file(s)", len(lines)-maxUntracked))
				break
			}
			parts = append(parts, " "+line+" | (new file)")
		}
	}
	if len(parts) == 0 {
		return "(no changes)"
	}
	return strings.Join(parts, "\n")
}

var _ tools.AgentJobManager = (*AsyncAgentManager)(nil)
