package tools

import (
	"context"
	"testing"
)

// TestCommandGuardModeCeilingClampsModes pins §9.2: a guard ceiling (a profile
// home's configured mode) can never be widened — not by /yolo-style SetMode
// calls, not by an "allow always" approval decision — while narrowing still
// works, and the primary home (no ceiling) is unaffected.
func TestCommandGuardModeCeilingClampsModes(t *testing.T) {
	guest := NewCommandGuard(ApprovalDenyDangerous, nil)
	guest.SetModeCeiling(ApprovalDenyDangerous)
	if guest.ModeCeiling() != ApprovalDenyDangerous {
		t.Fatalf("ceiling = %q", guest.ModeCeiling())
	}
	for _, wider := range []ApprovalMode{ApprovalAsk, ApprovalAskAll, ApprovalYOLO} {
		guest.SetMode(wider)
		if got := guest.Mode(); got != ApprovalDenyDangerous {
			t.Fatalf("SetMode(%q) widened past a deny-dangerous ceiling: mode = %q", wider, got)
		}
	}
	// Narrowing (or repeating the ceiling) is always allowed.
	guest.SetMode(ApprovalDenyDangerous)
	if got := guest.Mode(); got != ApprovalDenyDangerous {
		t.Fatalf("mode = %q", got)
	}

	// A wider ceiling admits narrower modes but still clamps yolo.
	ask := NewCommandGuard(ApprovalAsk, nil)
	ask.SetModeCeiling(ApprovalAsk)
	ask.SetMode(ApprovalAskAll)
	if got := ask.Mode(); got != ApprovalAskAll {
		t.Fatalf("ask-all under an ask ceiling = %q, want ask-all", got)
	}
	ask.SetMode(ApprovalYOLO)
	if got := ask.Mode(); got != ApprovalAsk {
		t.Fatalf("yolo under an ask ceiling = %q, want ask", got)
	}

	// Removing the ceiling restores unrestricted switching.
	ask.SetModeCeiling("")
	ask.SetMode(ApprovalYOLO)
	if got := ask.Mode(); got != ApprovalYOLO {
		t.Fatalf("yolo after removing the ceiling = %q", got)
	}

	// No ceiling at all (the primary home) keeps today's behavior.
	primary := NewCommandGuard(ApprovalAsk, nil)
	primary.SetMode(ApprovalYOLO)
	if got := primary.Mode(); got != ApprovalYOLO {
		t.Fatalf("primary yolo = %q", got)
	}
}

// TestCommandGuardCeilingSurvivesAllowAlways pins the second half of §9.2: a
// DecisionAllowAlways (the approval button's /yolo equivalent) still cannot
// widen a guard past its ceiling.
func TestCommandGuardCeilingSurvivesAllowAlways(t *testing.T) {
	guard := NewCommandGuard(ApprovalDenyDangerous, ApprovalFunc(
		func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
			return DecisionAllowAlways, nil
		}))
	guard.SetModeCeiling(ApprovalDenyDangerous)

	// RequireApproval always asks and applies DecisionAllowAlways via SetMode.
	if err := guard.RequireApproval(context.Background(), "write SOUL.md", "", t.TempDir(), "protected file"); err != nil {
		t.Fatalf("RequireApproval: %v", err)
	}
	if got := guard.Mode(); got != ApprovalDenyDangerous {
		t.Fatalf("allow-always widened past the ceiling: mode = %q", got)
	}

	// The prompt path (Check -> prompt -> DecisionAllowAlways) clamps too: an
	// ask-mode guard whose ceiling is ask cannot be turned into yolo by the
	// "allow always" button.
	asked := NewCommandGuard(ApprovalAsk, ApprovalFunc(
		func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
			return DecisionAllowAlways, nil
		}))
	asked.SetModeCeiling(ApprovalAsk)
	if err := asked.Check(context.Background(), "rm -rf /tmp/x", t.TempDir()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if got := asked.Mode(); got != ApprovalAsk {
		t.Fatalf("prompt allow-always widened past the ceiling: mode = %q", got)
	}
}
