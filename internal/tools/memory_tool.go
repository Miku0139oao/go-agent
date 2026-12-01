package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/memory"
)

// MemoryStore is the subset of memory.Store the memory tool needs. It is an
// interface so write approval can substitute a staged writer.
type MemoryStore interface {
	Read(memory.Target) (string, memory.Stats, error)
	Add(memory.Target, string) (memory.Stats, error)
	Replace(memory.Target, string, string) (memory.Stats, error)
	Remove(memory.Target, string) (memory.Stats, error)
}

// MemoryTool exposes the bounded curated memory files (MEMORY.md / USER.md) to
// the model.
type MemoryTool struct {
	mem MemoryStore
}

// NewMemoryTool creates a memory tool backed by mem.
func NewMemoryTool(mem MemoryStore) *MemoryTool { return &MemoryTool{mem: mem} }

// Name implements Tool.
func (t *MemoryTool) Name() string { return "memory" }

// Description implements Tool.
func (t *MemoryTool) Description() string {
	return "Read or edit the agent's bounded persistent memory. " +
		"target \"memory\" is the agent's own durable notes; target \"user\" is the user profile. " +
		"Actions: read, add (append a bullet), replace (old_text must match exactly one entry), remove (old_text must match exactly one entry). " +
		"Files have a hard character budget: replace or remove stale entries before adding more when full. " +
		"Changes affect future sessions; the current session's prompt snapshot is frozen."
}

// ParametersSchema implements Tool.
func (t *MemoryTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target": map[string]any{
				"type":        "string",
				"enum":        []string{"memory", "user"},
				"description": "\"memory\" for the agent's notes, \"user\" for facts about the user.",
			},
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"read", "add", "replace", "remove"},
				"description": "Operation to perform.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "Text to add or the replacement text for replace. One bullet per non-empty line.",
			},
			"old_text": map[string]any{
				"type":        "string",
				"description": "Case-sensitive substring identifying the single entry to replace or remove.",
			},
		},
		"required":             []string{"target", "action"},
		"additionalProperties": false,
	}
}

// memoryWriteNotice tells the model that a write is durable but does not
// change the frozen prompt of the running session (spec 1.2).
const memoryWriteNotice = "\nNote: written to disk immediately; it loads at the start of the next session. " +
	"This session's system prompt stays frozen."

// memoryStagedNotice tells the model that its write was queued instead of
// applied because memory.write_approval is enabled.
const memoryStagedNotice = "\nNote: memory.write_approval is on, so this change was staged for review, not applied. " +
	"The user can review it with /memory pending and approve with /memory approve all (or discard it). " +
	"Write only durable facts; do not retry staged writes."

// memoryProposalNotice tells the model that a destructive change was staged by
// an unattended backend (the background reviewer) as a proposal, while adds
// would apply directly.
const memoryProposalNotice = "\nNote: this change was staged as a proposal for the user to approve with /memory pending; it was not applied. " +
	"Do not retry staged writes."

// stagedBackend reports whether a backend stages its writes for approval.
func (t *MemoryTool) staged() bool {
	s, ok := t.mem.(interface{ Staged() bool })
	return ok && s.Staged()
}

// stagedDestructive reports whether the backend defers replace/remove for
// approval even though adds apply directly (the unattended reviewer).
func (t *MemoryTool) stagedDestructive() bool {
	s, ok := t.mem.(interface{ StagesDestructiveOps() bool })
	return ok && s.StagesDestructiveOps()
}

type memoryArgs struct {
	Target  string `json:"target"`
	Action  string `json:"action"`
	Content string `json:"content"`
	OldText string `json:"old_text"`
}

// Execute implements Tool.
func (t *MemoryTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	var args memoryArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("memory: invalid arguments: %w", err)
	}
	if t.mem == nil {
		return "", errors.New("memory: memory store is not configured")
	}

	target, err := parseMemoryTarget(args.Target)
	if err != nil {
		return "", err
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "read":
		content, stats, err := t.mem.Read(target)
		if err != nil {
			return "", fmt.Errorf("memory: read %s: %w", target, err)
		}
		return formatMemoryResult(target, content, stats), nil

	case "add":
		if strings.TrimSpace(args.Content) == "" {
			return "", errors.New("memory: add requires non-empty content")
		}
		stats, err := t.mem.Add(target, args.Content)
		if err != nil {
			return "", memoryError("add", target, err)
		}
		if t.staged() {
			return "Staged add for " + string(target) + " memory (not applied yet).\n" + memoryStagedNotice, nil
		}
		content, _, readErr := t.mem.Read(target)
		if readErr != nil {
			content = ""
		}
		return "Added to " + string(target) + " memory.\n" + formatMemoryResult(target, content, stats) + memoryWriteNotice, nil

	case "replace":
		if strings.TrimSpace(args.OldText) == "" {
			return "", errors.New("memory: replace requires old_text")
		}
		if strings.TrimSpace(args.Content) == "" {
			return "", errors.New("memory: replace requires content (use action \"remove\" to delete an entry)")
		}
		stats, err := t.mem.Replace(target, args.OldText, args.Content)
		if err != nil {
			return "", memoryError("replace", target, err)
		}
		if t.staged() {
			return "Staged replace for " + string(target) + " memory (not applied yet).\n" + memoryStagedNotice, nil
		}
		if t.stagedDestructive() {
			return "Staged replace for " + string(target) + " memory (not applied yet).\n" + memoryProposalNotice, nil
		}
		content, _, readErr := t.mem.Read(target)
		if readErr != nil {
			content = ""
		}
		return "Replaced matching entry in " + string(target) + " memory.\n" + formatMemoryResult(target, content, stats) + memoryWriteNotice, nil

	case "remove":
		if strings.TrimSpace(args.OldText) == "" {
			return "", errors.New("memory: remove requires old_text")
		}
		stats, err := t.mem.Remove(target, args.OldText)
		if err != nil {
			return "", memoryError("remove", target, err)
		}
		if t.staged() {
			return "Staged removal from " + string(target) + " memory (not applied yet).\n" + memoryStagedNotice, nil
		}
		if t.stagedDestructive() {
			return "Staged removal from " + string(target) + " memory (not applied yet).\n" + memoryProposalNotice, nil
		}
		content, _, readErr := t.mem.Read(target)
		if readErr != nil {
			content = ""
		}
		return "Removed matching entry from " + string(target) + " memory.\n" + formatMemoryResult(target, content, stats) + memoryWriteNotice, nil

	case "":
		return "", errors.New("memory: action is required (read, add, replace or remove)")
	default:
		return "", fmt.Errorf("memory: unknown action %q (want read, add, replace or remove)", args.Action)
	}
}

func parseMemoryTarget(raw string) (memory.Target, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(memory.TargetMemory):
		return memory.TargetMemory, nil
	case string(memory.TargetUser):
		return memory.TargetUser, nil
	case "":
		return "", errors.New("memory: target is required (\"memory\" or \"user\")")
	default:
		return "", fmt.Errorf("memory: invalid target %q (want \"memory\" or \"user\")", raw)
	}
}

// memoryError turns a memory sentinel error into an actionable message.
func memoryError(action string, target memory.Target, err error) error {
	switch {
	case errors.Is(err, memory.ErrLimitExceeded):
		return fmt.Errorf("memory: %s failed: %s memory is full. %v. "+
			"Remove or replace an existing entry first, then retry.", action, target, err)
	case errors.Is(err, memory.ErrAmbiguousMatch):
		return fmt.Errorf("memory: %s failed: %v. Use a longer, more specific old_text.", action, err)
	case errors.Is(err, memory.ErrEntryNotFound):
		return fmt.Errorf("memory: %s failed: %v. Read the memory file to see the current entries.", action, err)
	case errors.Is(err, memory.ErrDuplicateEntry):
		return fmt.Errorf("memory: %s failed: %v. Use replace to update the existing entry.", action, err)
	default:
		return fmt.Errorf("memory: %s failed: %w", action, err)
	}
}

// formatMemoryResult renders the file contents plus character budget stats.
func formatMemoryResult(target memory.Target, content string, stats memory.Stats) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s memory: %d entries, %d / %d chars (%d%%)",
		target, stats.EntryCount, stats.Chars, stats.Limit, stats.Percent)
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		b.WriteString("\n(empty)")
	} else {
		b.WriteString("\n\n")
		b.WriteString(trimmed)
	}
	return b.String()
}
