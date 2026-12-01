package memory

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// PendingDirName is the subdirectory of a memory directory that holds staged
// writes awaiting approval (memory.write_approval).
const PendingDirName = "pending"

// PendingDir returns the staging directory for a memory store rooted at dir.
func PendingDir(dir string) string { return filepath.Join(dir, PendingDirName) }

// Pending actions.
const (
	PendingAdd     = "add"
	PendingReplace = "replace"
	PendingRemove  = "remove"
)

// PendingOp is one staged memory write awaiting user approval.
type PendingOp struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	Target    Target    `json:"target"`
	Action    string    `json:"action"`
	Content   string    `json:"content,omitempty"`
	OldText   string    `json:"old_text,omitempty"`
}

// pendingIDClock serialises pending-operation IDs so their timestamps are
// strictly increasing within this process. time.Now can return the same
// instant for back-to-back calls (coarse platform timers), which would
// otherwise let the random ID suffix decide list order.
var (
	pendingIDMu   sync.Mutex
	pendingIDLast time.Time
)

// newPendingID returns a unique ID and the timestamp it encodes. The timestamp
// is bumped past the previous ID's when the clock has not advanced, so
// successive operations keep their creation order.
func newPendingID(now time.Time) (string, time.Time, error) {
	pendingIDMu.Lock()
	ts := now.UTC()
	if !ts.After(pendingIDLast) {
		ts = pendingIDLast.Add(time.Nanosecond)
	}
	pendingIDLast = ts
	pendingIDMu.Unlock()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, fmt.Errorf("memory: generate pending id: %w", err)
	}
	id := ts.Format("20060102T150405.000000000") + "-" + hex.EncodeToString(b[:])
	return id, ts, nil
}

func validatePendingID(id string) error {
	if strings.TrimSpace(id) == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("memory: invalid pending id %q", id)
	}
	return nil
}

// StagedWriter wraps a Store so that every write is validated minimally and
// recorded as a pending operation in PendingDir instead of touching MEMORY.md
// or USER.md. Reads pass through.
type StagedWriter struct {
	Base       *Store
	PendingDir string
}

// NewStagedWriter creates a staged writer for base, staging into pendingDir.
func NewStagedWriter(base *Store, pendingDir string) *StagedWriter {
	return &StagedWriter{Base: base, PendingDir: pendingDir}
}

// Staged reports that this writer stages its writes (memory.write_approval).
func (w *StagedWriter) Staged() bool { return true }

func (w *StagedWriter) base() (*Store, error) {
	if w == nil || w.Base == nil {
		return nil, errors.New("memory: no store configured")
	}
	return w.Base, nil
}

// Read implements the same read path as Store.
func (w *StagedWriter) Read(target Target) (string, Stats, error) {
	base, err := w.base()
	if err != nil {
		return "", Stats{}, err
	}
	return base.Read(target)
}

// Add stages an append operation. Threat-pattern content is refused at stage
// time, mirroring Store.Add.
func (w *StagedWriter) Add(target Target, entry string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	bullets := normalizeEntry(entry)
	if len(bullets) == 0 {
		return Stats{}, ErrEmptyEntry
	}
	if err := validateEntryContent(bullets); err != nil {
		return Stats{}, err
	}
	_, stats, err := base.Read(target)
	if err != nil {
		return Stats{}, err
	}
	if _, err := WritePendingOperation(w.PendingDir, PendingOp{Target: target, Action: PendingAdd, Content: entry}); err != nil {
		return stats, err
	}
	return stats, nil
}

// Replace stages a replace operation. Threat-pattern replacement content is
// refused at stage time, mirroring Store.Replace.
func (w *StagedWriter) Replace(target Target, oldText, newText string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(oldText) == "" {
		return Stats{}, fmt.Errorf("%w: search text must not be empty", ErrEntryNotFound)
	}
	bullets := normalizeEntry(newText)
	if len(bullets) == 0 {
		return Stats{}, ErrEmptyEntry
	}
	if err := validateEntryContent(bullets); err != nil {
		return Stats{}, err
	}
	_, stats, err := base.Read(target)
	if err != nil {
		return Stats{}, err
	}
	if _, err := WritePendingOperation(w.PendingDir, PendingOp{Target: target, Action: PendingReplace, OldText: oldText, Content: newText}); err != nil {
		return stats, err
	}
	return stats, nil
}

// Remove stages a remove operation.
func (w *StagedWriter) Remove(target Target, matchText string) (Stats, error) {
	base, err := w.base()
	if err != nil {
		return Stats{}, err
	}
	if strings.TrimSpace(matchText) == "" {
		return Stats{}, fmt.Errorf("%w: match text must not be empty", ErrEntryNotFound)
	}
	_, stats, err := base.Read(target)
	if err != nil {
		return Stats{}, err
	}
	if _, err := WritePendingOperation(w.PendingDir, PendingOp{Target: target, Action: PendingRemove, OldText: matchText}); err != nil {
		return stats, err
	}
	return stats, nil
}

// WritePendingOperation serializes op into dir (0600) and fills ID/CreatedAt.
func WritePendingOperation(dir string, op PendingOp) (PendingOp, error) {
	now := time.Now().UTC()
	id, createdAt, err := newPendingID(now)
	if err != nil {
		return PendingOp{}, err
	}
	op.ID = id
	op.CreatedAt = createdAt
	if op.Action != PendingAdd && op.Action != PendingReplace && op.Action != PendingRemove {
		return PendingOp{}, fmt.Errorf("memory: unknown pending action %q", op.Action)
	}
	if _, _, err := targetFile(op.Target); err != nil {
		return PendingOp{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return PendingOp{}, fmt.Errorf("memory: create pending dir: %w", err)
	}
	data, err := json.MarshalIndent(op, "", "  ")
	if err != nil {
		return PendingOp{}, fmt.Errorf("memory: encode pending op: %w", err)
	}
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return PendingOp{}, fmt.Errorf("memory: write pending op: %w", err)
	}
	return op, nil
}

// ListPendingOperations returns staged operations, oldest first.
func ListPendingOperations(dir string) ([]PendingOp, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("memory: read pending dir: %w", err)
	}
	var ops []PendingOp
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		op, err := LoadPendingOperation(dir, strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	sort.Slice(ops, func(i, j int) bool {
		if !ops[i].CreatedAt.Equal(ops[j].CreatedAt) {
			return ops[i].CreatedAt.Before(ops[j].CreatedAt)
		}
		return ops[i].ID < ops[j].ID
	})
	return ops, nil
}

// LoadPendingOperation reads one staged operation by ID.
func LoadPendingOperation(dir, id string) (PendingOp, error) {
	if err := validatePendingID(id); err != nil {
		return PendingOp{}, err
	}
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return PendingOp{}, fmt.Errorf("memory: pending operation %q not found", id)
		}
		return PendingOp{}, fmt.Errorf("memory: read pending op: %w", err)
	}
	var op PendingOp
	if err := json.Unmarshal(data, &op); err != nil {
		return PendingOp{}, fmt.Errorf("memory: decode pending op %q: %w", id, err)
	}
	op.ID = id
	return op, nil
}

// RemovePendingOperation deletes a staged operation.
func RemovePendingOperation(dir, id string) error {
	if err := validatePendingID(id); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, id+".json")); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("memory: pending operation %q not found", id)
		}
		return fmt.Errorf("memory: remove pending op: %w", err)
	}
	return nil
}

// ApplyPendingOperation applies op to base through the regular Store
// validations and removes its pending file on success.
func ApplyPendingOperation(base *Store, dir string, op PendingOp) (Stats, error) {
	if base == nil {
		return Stats{}, errors.New("memory: no store configured")
	}
	var (
		stats Stats
		err   error
	)
	switch op.Action {
	case PendingAdd:
		stats, err = base.Add(op.Target, op.Content)
	case PendingReplace:
		stats, err = base.Replace(op.Target, op.OldText, op.Content)
	case PendingRemove:
		stats, err = base.Remove(op.Target, op.OldText)
	default:
		return Stats{}, fmt.Errorf("memory: unknown pending action %q", op.Action)
	}
	if err != nil {
		return stats, err
	}
	if rerr := RemovePendingOperation(dir, op.ID); rerr != nil {
		return stats, rerr
	}
	return stats, nil
}

// Diff renders a compact, human-readable preview of what the operation would
// change.
func (op PendingOp) Diff() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s", op.Target, op.Action)
	switch op.Action {
	case PendingAdd:
		b.WriteString("\n")
		for _, bullet := range normalizeEntry(op.Content) {
			fmt.Fprintf(&b, "  + - %s\n", bullet)
		}
	case PendingReplace:
		fmt.Fprintf(&b, " %q\n", op.OldText)
		fmt.Fprintf(&b, "  - entry containing %q\n", op.OldText)
		for _, line := range splitLines(strings.TrimSpace(op.Content)) {
			fmt.Fprintf(&b, "  + - %s\n", strings.TrimSpace(line))
		}
	case PendingRemove:
		fmt.Fprintf(&b, " %q\n", op.OldText)
		fmt.Fprintf(&b, "  - entry containing %q\n", op.OldText)
	}
	return strings.TrimRight(b.String(), "\n")
}

// targetFile validates a target without touching the locked store state.
func targetFile(target Target) (string, int, error) {
	switch target {
	case TargetMemory:
		return memoryFileName, 0, nil
	case TargetUser:
		return userFileName, 0, nil
	default:
		return "", 0, fmt.Errorf("%w: %q", ErrInvalidTarget, string(target))
	}
}
