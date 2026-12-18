package cli

// Ephemeral admin debug turns (POST /api/admin/ask, admin-console spec §14).
//
// The admin assistant runs on the ordinary SessionRunner loop, but each
// request is isolated: the runner is backed by a fresh in-memory SQLite store
// seeded with the browser-held history, uses only the admin read-only tools
// passed in the request, and is dropped when the turn ends. Nothing reaches
// the profile's state.db, so no session, message, conversation or memory is
// created; the browser is the only holder of the conversation.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// runAdminEphemeralTurn executes one admin debug turn against an in-memory
// store. It is the Ephemeral branch of the runtime's TurnFunc.
func runAdminEphemeralTurn(rt *Runtime, ctx context.Context, req mcpserve.TurnRequest) (*agent.TurnResult, error) {
	if rt == nil || rt.Cfg == nil {
		return nil, errors.New("admin ask: runtime is not loaded")
	}
	if strings.TrimSpace(req.Message) == "" {
		return nil, errors.New("admin ask: empty user message")
	}
	st, err := store.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	// The in-memory runner store cannot see the profile's spend ledger, so
	// observe the real daily budget here.
	if exceeded, msg := agent.CheckSpendBudget(ctx, rt.Store, rt.Cfg.Budget, "", time.Now()); exceeded &&
		!strings.EqualFold(strings.TrimSpace(rt.Cfg.Budget.OnExceed), config.BudgetWarn) {
		return nil, fmt.Errorf("admin ask: %w: %s", agent.ErrBudgetExceeded, msg)
	}

	providerName := rt.Cfg.Provider
	if rt.Provider != nil {
		if name := strings.TrimSpace(rt.Provider.Name()); name != "" {
			providerName = name
		}
	}
	sess := &store.Session{
		Source:         "admin-ask",
		ExternalChatID: "admin-ask|ephemeral",
		Provider:       providerName,
		Model:          rt.Cfg.Model,
		WorkingDir:     rt.WorkDir,
	}
	if err := st.CreateSession(ctx, sess); err != nil {
		return nil, err
	}
	for _, m := range req.History {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		if err := st.AppendMessage(ctx, &store.Message{SessionID: sess.ID, Role: role, Content: content}); err != nil {
			return nil, err
		}
	}

	// Only the request's tools may be callable: the session's allow-list is
	// exactly the admin read-only tool set, so no standard tool (terminal,
	// file writes, memory, skills) can enter the registry.
	allowed := make([]string, 0, len(req.ExtraTools))
	for _, t := range req.ExtraTools {
		if t != nil {
			allowed = append(allowed, t.Name())
		}
	}
	cfgCopy := *rt.Cfg
	cfgCopy.Tools.Enabled = append([]string(nil), allowed...)
	// Ephemeral admin turns never spawn subagents, background reviewers or an
	// auxiliary title model; the human's own profile keeps those settings.
	cfgCopy.Subagent.MaxDepth = 0
	cfgCopy.Memory.BackgroundReview = false

	runner, err := rt.NewSessionRunner(ctx, RunnerOptions{
		Source:                 "admin-ask",
		ExternalChatID:         sess.ExternalChatID,
		ResumeID:               sess.ID,
		MaxIterations:          req.MaxIterations,
		ExtraTools:             req.ExtraTools,
		ReplaceMCPTools:        true,
		AllowedTools:           allowed,
		StoreOverride:          st,
		ConfigOverride:         &cfgCopy,
		SoulOverride:           req.SoulOverride,
		DisableToolOutputSpill: true,
		DisableTitleGeneration: true,
		// The admin SSE stream emits deltas and then replaces them with
		// done.reply, which carries only the turn's last assistant text: a
		// closing follow-up question must end the turn rather than trigger a
		// hidden continuation that overwrites the answer the admin just read.
		DisableAutoContinue: true,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = runner.ShutdownBackground(drainCtx)
		cancel()
		rt.releaseRunner(runner)
	}()
	res, runErr := runner.RunTurn(ctx, req.Message, req.Sink)
	if res != nil && (res.Usage.InputTokens > 0 || res.Usage.OutputTokens > 0 ||
		res.Usage.CacheReadTokens > 0 || res.Usage.CacheCreationTokens > 0) {
		// Record the turn's usage in the profile's real ledger ("記入用量"):
		// the runner wrote it to the discarded in-memory store only.
		rt.recordUsage("admin-ask", "", providerName, rt.Cfg.Model, res.Usage)
	}
	return res, runErr
}
