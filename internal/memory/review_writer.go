package memory

import (
	"fmt"
	"strings"
)

// ReviewWriter backs the background reviewer's memory tool. The reviewer is
// unattended: its report is never shown to the user, so a destructive entry
// change would apply with nobody seeing the proposal. Adds apply directly —
// they are the operation the review prompt asks for, and they stay
// threat-scanned and budget-bounded — while Replace and Remove only stage a
// pending operation for the user to approve with /memory pending.
type ReviewWriter struct {
	Base       *Store
	PendingDir string
}

// NewReviewWriter returns a ReviewWriter that stages destructive operations
// into base's pending directory.
func NewReviewWriter(base *Store) *ReviewWriter {
	if base == nil {
		return &ReviewWriter{}
	}
	return &ReviewWriter{Base: base, PendingDir: PendingDir(base.Dir())}
}

// Staged implements the Staged() bool convention in the negative: adds are
// applied, so the memory tool must not call the whole backend staged. The
// destructive-only behavior is advertised via StagesDestructiveOps.
func (w *ReviewWriter) Staged() bool { return false }

// StagesDestructiveOps reports that Replace and Remove are staged proposals
// while Add applies directly, so the memory tool reports them accurately.
func (w *ReviewWriter) StagesDestructiveOps() bool { return true }

func (w *ReviewWriter) base() (*Store, error) {
	if w == nil || w.Base == nil {
		return nil, fmt.Errorf("memory: no store configured")
	}
	if strings.TrimSpace(w.PendingDir) == "" {
		return nil, fmt.Errorf("memory: no pending directory configured")
	}
	return w.Base, nil
}

// Read implements the same sanitized read path as Store.
func (w *ReviewWriter) Read(target Target) (string, Stats, error) {
	base, err := w.base()
	if err != nil {
		return "", Stats{}, err
	}
	return base.Read(target)
}

// Add applies directly through the regular validations (threat scan, budget).
func (w *ReviewWriter) Add(target Target, entry string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	return base.Add(target, entry)
}

// Replace validates the change against the live file — so a typo or an
// ambiguous match fails now rather than at approval time — and stages it.
// The file is not modified.
func (w *ReviewWriter) Replace(target Target, oldText, newText string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	if _, _, err := targetFile(target); err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(oldText) == "" {
		return Stats{}, fmt.Errorf("%w: search text must not be empty", ErrEntryNotFound)
	}
	if err := validateEntryContent(normalizeEntry(newText)); err != nil {
		return Stats{}, err
	}

	content, stats, err := base.readRaw(target)
	if err != nil {
		return Stats{}, err
	}
	if _, err := uniqueMatch(contentLines(content), oldText); err != nil {
		return stats, err
	}
	if _, err := WritePendingOperation(w.PendingDir, PendingOp{
		Target: target, Action: PendingReplace, OldText: oldText, Content: newText,
	}); err != nil {
		return stats, err
	}
	return stats, nil
}

// Remove validates that matchText hits exactly one entry and stages the
// removal. The file is not modified.
func (w *ReviewWriter) Remove(target Target, matchText string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	if _, _, err := targetFile(target); err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(matchText) == "" {
		return Stats{}, fmt.Errorf("%w: match text must not be empty", ErrEntryNotFound)
	}

	content, stats, err := base.readRaw(target)
	if err != nil {
		return Stats{}, err
	}
	if _, err := uniqueMatch(contentLines(content), matchText); err != nil {
		return stats, err
	}
	if _, err := WritePendingOperation(w.PendingDir, PendingOp{
		Target: target, Action: PendingRemove, OldText: matchText,
	}); err != nil {
		return stats, err
	}
	return stats, nil
}
