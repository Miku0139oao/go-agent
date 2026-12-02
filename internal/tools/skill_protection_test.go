package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSkillManageProtectionMatrix(t *testing.T) {
	ctx := context.Background()
	_, mgr := newTestSkills(t)
	tool := NewSkillManageTool(mgr)

	var pinned, locked bool
	var lookupErr error
	tool.Protection = func(context.Context, string) (bool, bool, error) {
		return pinned, locked, lookupErr
	}

	create := map[string]any{
		"action": "create", "name": "demo", "description": "d", "content": "body",
	}
	patch := map[string]any{
		"action": "patch", "name": "demo", "old_text": "body", "new_text": "body two",
	}
	writeFile := map[string]any{
		"action": "write_file", "name": "demo", "file_path": "references/a.md", "content": "x",
	}
	deleteArgs := map[string]any{"action": "delete", "name": "demo"}

	if _, err := tool.Execute(ctx, mustJSON(t, create)); err != nil {
		t.Fatalf("unprotected create: %v", err)
	}

	// Locked refuses every agent-initiated mutation, including create (so a
	// locked record cannot be resurrected after its directory was removed).
	locked = true
	for _, args := range []map[string]any{
		create,
		{"action": "create", "name": "ghost", "description": "d", "content": "body"},
		patch, writeFile, deleteArgs,
	} {
		if _, err := tool.Execute(ctx, mustJSON(t, args)); err == nil ||
			!strings.Contains(err.Error(), "locked by the user") {
			t.Fatalf("locked %v err = %v", args["action"], err)
		}
	}

	// Pinned refuses deletion only; patch stays allowed.
	locked = false
	pinned = true
	if _, err := tool.Execute(ctx, mustJSON(t, deleteArgs)); err == nil ||
		!strings.Contains(err.Error(), "pinned by the user") {
		t.Fatalf("pinned delete err = %v", err)
	}
	if _, err := tool.Execute(ctx, mustJSON(t, patch)); err != nil {
		t.Fatalf("pinned patch refused: %v", err)
	}

	// A protection lookup error fails closed for every mutating action.
	pinned = false
	lookupErr = errors.New("store unavailable")
	for _, args := range []map[string]any{create, patch, writeFile, deleteArgs} {
		if _, err := tool.Execute(ctx, mustJSON(t, args)); err == nil ||
			!strings.Contains(err.Error(), "cannot verify protection state") {
			t.Fatalf("lookup-error %v err = %v", args["action"], err)
		}
	}

	// Read-only search is unaffected by protection.
	lookupErr = nil
	locked = true
	if _, err := tool.Execute(ctx, mustJSON(t, map[string]any{"action": "search", "query": "demo"})); err != nil {
		t.Fatalf("search refused under lock: %v", err)
	}

	// Nil Protection keeps the historical behavior (tests/back-compat only).
	tool.Protection = nil
	if _, err := tool.Execute(ctx, mustJSON(t, deleteArgs)); err != nil {
		t.Fatalf("nil Protection delete: %v", err)
	}
}
