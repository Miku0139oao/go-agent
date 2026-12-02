package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// bgGoalRunes caps the task text accepted by /bg.
const bgGoalRunes = 4000

// commandBG starts one background subagent job for the chat. It is a thin
// alias for delegate_task with Async forced on: same registry, approval
// guard, concurrency bounds and completion reporting (agent_manage). It never
// runs a synchronous task and adds no steering path.
func (r *Router) commandBG(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, args string) {
	task := strings.TrimSpace(args)
	if task == "" {
		r.reply(ctx, adapter, msg.Target, "Usage: /bg <task for a background agent>")
		return
	}
	delegate := ch.currentDelegate()
	if delegate == nil && !ch.turnActive() {
		// No runner yet: create one (and therefore a persisted session id the
		// job row can reference). A turn starting meanwhile holds the lock;
		// ask the user to retry instead of queueing behind it.
		if !ch.mu.TryLock() {
			r.reply(ctx, adapter, msg.Target, "A turn is starting — send /bg again in a moment.")
			return
		}
		_, err := r.ensureRunner(ctx, ch, msg.Target, false)
		ch.mu.Unlock()
		if err != nil {
			r.reply(ctx, adapter, msg.Target, "Could not start background task: "+err.Error())
			return
		}
		delegate = ch.currentDelegate()
	}
	if delegate == nil {
		r.reply(ctx, adapter, msg.Target, "Background tasks are unavailable (subagents are disabled: subagent.max_depth).")
		return
	}

	outputs, err := delegate(ctx, []tools.DelegateTaskInput{{Goal: clipRunes(task, bgGoalRunes), Async: true}})
	if err != nil {
		// A batch error can accompany jobs that did start; report both so the
		// user does not re-run work that is already in flight.
		if started := startedJobIDs(outputs); len(started) > 0 {
			r.reply(ctx, adapter, msg.Target, fmt.Sprintf(
				"Started background job %s; another task failed to start: %v", strings.Join(started, ", "), err))
			return
		}
		r.reply(ctx, adapter, msg.Target, "Could not start background task: "+err.Error())
		return
	}
	if len(outputs) == 0 {
		r.reply(ctx, adapter, msg.Target, "Background task did not start.")
		return
	}
	out := outputs[0]
	if out.Err != "" {
		r.reply(ctx, adapter, msg.Target, "Could not start background task: "+out.Err)
		return
	}
	if out.Status != tools.DelegateStatusStarted || out.JobID == "" {
		r.reply(ctx, adapter, msg.Target, "Background task did not start.")
		return
	}
	r.reply(ctx, adapter, msg.Target, "Started background job "+out.JobID+".\n"+
		"Ask me for its status any time (agent_manage) — I can also steer or cancel it.")
}

// startedJobIDs lists the ids of outputs whose async job started.
func startedJobIDs(outputs []tools.DelegateTaskOutput) []string {
	var ids []string
	for _, out := range outputs {
		if out.Status == tools.DelegateStatusStarted && out.JobID != "" {
			ids = append(ids, out.JobID)
		}
	}
	return ids
}
