package skills

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Pending actions staged by the background reviewer when skills.write_approval
// is enabled.
const (
	PendingCreate    = "create"
	PendingPatch     = "patch"
	PendingWriteFile = "write_file"
	PendingDelete    = "delete"
)

// PendingOp is one staged skill write awaiting user approval.
type PendingOp struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	Action      string    `json:"action"`
	Name        string    `json:"name"`
	Category    string    `json:"category,omitempty"`
	Description string    `json:"description,omitempty"`
	Content     string    `json:"content,omitempty"`
	Tags        []string  `json:"tags,omitempty"`
	OldText     string    `json:"old_text,omitempty"`
	NewText     string    `json:"new_text,omitempty"`
	FilePath    string    `json:"file_path,omitempty"`
}

func newPendingOpID(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("skills: generate pending id: %w", err)
	}
	return now.UTC().Format("20060102T150405.000000000") + "-" + hex.EncodeToString(b[:]), nil
}

func validatePendingOpID(id string) error {
	if strings.TrimSpace(id) == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("skills: invalid pending id %q", id)
	}
	return nil
}

// WritePendingOp serializes op into dir (0600) and fills ID/CreatedAt.
func WritePendingOp(dir string, op PendingOp) (PendingOp, error) {
	switch op.Action {
	case PendingCreate, PendingPatch, PendingWriteFile, PendingDelete:
	default:
		return PendingOp{}, fmt.Errorf("skills: unknown pending action %q", op.Action)
	}
	now := time.Now().UTC()
	id, err := newPendingOpID(now)
	if err != nil {
		return PendingOp{}, err
	}
	op.ID = id
	op.CreatedAt = now
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return PendingOp{}, fmt.Errorf("skills: create pending dir: %w", err)
	}
	data, err := json.MarshalIndent(op, "", "  ")
	if err != nil {
		return PendingOp{}, fmt.Errorf("skills: encode pending op: %w", err)
	}
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return PendingOp{}, fmt.Errorf("skills: write pending op: %w", err)
	}
	return op, nil
}

// ListPendingOps returns staged operations, oldest first.
func ListPendingOps(dir string) ([]PendingOp, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("skills: read pending dir: %w", err)
	}
	var ops []PendingOp
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		op, err := LoadPendingOp(dir, strings.TrimSuffix(entry.Name(), ".json"))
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

// LoadPendingOp reads one staged operation by ID.
func LoadPendingOp(dir, id string) (PendingOp, error) {
	if err := validatePendingOpID(id); err != nil {
		return PendingOp{}, err
	}
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		if os.IsNotExist(err) {
			return PendingOp{}, fmt.Errorf("skills: pending operation %q not found", id)
		}
		return PendingOp{}, fmt.Errorf("skills: read pending op: %w", err)
	}
	var op PendingOp
	if err := json.Unmarshal(data, &op); err != nil {
		return PendingOp{}, fmt.Errorf("skills: decode pending op %q: %w", id, err)
	}
	op.ID = id
	return op, nil
}

// RemovePendingOp deletes a staged operation.
func RemovePendingOp(dir, id string) error {
	if err := validatePendingOpID(id); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, id+".json")); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("skills: pending operation %q not found", id)
		}
		return fmt.Errorf("skills: remove pending op: %w", err)
	}
	return nil
}

// ApplyPendingOp applies a staged operation through a real (non-staging)
// Manager and removes its pending file on success.
func ApplyPendingOp(mgr *Manager, dir string, op PendingOp) error {
	if mgr == nil {
		return fmt.Errorf("skills: no manager configured")
	}
	if mgr.Staging() {
		return fmt.Errorf("skills: cannot apply a pending operation through a staging manager")
	}
	var err error
	switch op.Action {
	case PendingCreate:
		_, _, err = mgr.Create(op.Name, op.Category, op.Description, op.Content, op.Tags)
	case PendingPatch:
		_, err = mgr.Patch(op.Name, op.OldText, op.NewText)
	case PendingWriteFile:
		_, err = mgr.WriteSupportFile(op.Name, op.FilePath, op.Content)
	case PendingDelete:
		err = mgr.Delete(op.Name)
	default:
		return fmt.Errorf("skills: unknown pending action %q", op.Action)
	}
	if err != nil {
		return err
	}
	return RemovePendingOp(dir, op.ID)
}

// Diff renders a compact, human-readable preview of the staged operation.
func (op PendingOp) Diff() string {
	var b strings.Builder
	switch op.Action {
	case PendingCreate:
		fmt.Fprintf(&b, "create %q", op.Name)
		if op.Category != "" {
			fmt.Fprintf(&b, " in %q", op.Category)
		}
		b.WriteString("\n")
		if desc := strings.TrimSpace(op.Description); desc != "" {
			fmt.Fprintf(&b, "  description: %s\n", desc)
		}
		for _, line := range splitPreview(op.Content) {
			fmt.Fprintf(&b, "  + %s\n", line)
		}
	case PendingPatch:
		fmt.Fprintf(&b, "patch %q\n", op.Name)
		for _, line := range splitPreview(op.OldText) {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
		for _, line := range splitPreview(op.NewText) {
			fmt.Fprintf(&b, "  + %s\n", line)
		}
	case PendingWriteFile:
		fmt.Fprintf(&b, "write_file %q -> %s\n", op.Name, op.FilePath)
		for _, line := range splitPreview(op.Content) {
			fmt.Fprintf(&b, "  + %s\n", line)
		}
	case PendingDelete:
		fmt.Fprintf(&b, "delete %q (the whole skill directory moves out of the index)\n", op.Name)
	}
	return strings.TrimRight(b.String(), "\n")
}

// splitPreview splits content into display lines, capping very long bodies.
func splitPreview(content string) []string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	const maxLines = 120
	if len(lines) > maxLines {
		lines = append(lines[:maxLines:maxLines], "…")
	}
	return lines
}
