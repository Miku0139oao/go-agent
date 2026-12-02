package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Checkpoint storage. Before write_file or patch changes a file, the original
// content is snapshotted under
// <home>/checkpoints/<session_id>/<turn_id>/ so /rollback can restore it.
const (
	// MaxCheckpointFileBytes is the per-file snapshot limit (5 MiB).
	MaxCheckpointFileBytes int64 = 5 * 1024 * 1024
	checkpointDirName            = "checkpoints"
)

// CheckpointHook is called with the absolute path of a file a tool is about to
// modify. Returning an error aborts the modification.
type CheckpointHook func(path string) error

type checkpointHookKey struct{}

// WithCheckpointHook returns a context carrying hook. File-mutating tools call
// it before changing anything; contexts flow into delegated subagents, so their
// writes are checkpointed into the turn that spawned them.
func WithCheckpointHook(ctx context.Context, hook CheckpointHook) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, checkpointHookKey{}, hook)
}

// checkpointBefore invokes the hook carried by ctx, if any.
func checkpointBefore(ctx context.Context, path string) error {
	hook, _ := ctx.Value(checkpointHookKey{}).(CheckpointHook)
	if hook == nil {
		return nil
	}
	return hook(path)
}

// checkpointEntry records one file's state before a turn's edit.
type checkpointEntry struct {
	Path     string `json:"path"`
	Existed  bool   `json:"existed"`
	Snapshot string `json:"snapshot,omitempty"`
	Mode     uint32 `json:"mode,omitempty"`
	Link     string `json:"link,omitempty"`
	Skipped  string `json:"skipped,omitempty"`
}

type checkpointManifest struct {
	SessionID string            `json:"session_id"`
	TurnID    string            `json:"turn_id"`
	CreatedAt time.Time         `json:"created_at"`
	Files     []checkpointEntry `json:"files"`
}

// CheckpointRecorder snapshots original file contents per session turn and
// restores them. It is safe for concurrent use.
type CheckpointRecorder struct {
	home      string
	sessionID string

	mu    sync.Mutex
	turns map[string]*checkpointManifest
}

// NewCheckpointRecorder returns a recorder rooted at home for sessionID, or
// nil when either is empty (checkpointing disabled).
func NewCheckpointRecorder(home, sessionID string) *CheckpointRecorder {
	home = strings.TrimSpace(home)
	sessionID = strings.TrimSpace(sessionID)
	if home == "" || sessionID == "" {
		return nil
	}
	return &CheckpointRecorder{
		home:      home,
		sessionID: sanitizeCheckpointComponent(sessionID),
		turns:     make(map[string]*checkpointManifest),
	}
}

// SessionID returns the session this recorder belongs to.
func (r *CheckpointRecorder) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// Snapshot records the current state of path for turnID. The first snapshot of
// a path within a turn wins; later edits in the same turn reuse it. Files over
// MaxCheckpointFileBytes are recorded as skipped rather than copied.
func (r *CheckpointRecorder) Snapshot(turnID, path string) error {
	if r == nil {
		return nil
	}
	turn, err := checkpointComponent(turnID)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("checkpoint: resolve %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	if pathInside(abs, filepath.Join(r.home, checkpointDirName)) {
		return nil // never snapshot the checkpoint store itself
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	manifest, err := r.manifest(turn)
	if err != nil {
		return err
	}
	for _, entry := range manifest.Files {
		if entry.Path == abs {
			return nil
		}
	}
	entry, err := r.capture(manifest, abs)
	if err != nil {
		return err
	}
	manifest.Files = append(manifest.Files, entry)
	return r.saveManifest(manifest)
}

// CheckpointTurn is one turn that has snapshots on disk.
type CheckpointTurn struct {
	TurnID    string
	CreatedAt time.Time
	Files     int
	Skipped   int
}

// ListTurns lists this session's checkpointed turns, newest first.
func (r *CheckpointRecorder) ListTurns() ([]CheckpointTurn, error) {
	if r == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(r.sessionDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checkpoint: list turns: %w", err)
	}
	var turns []CheckpointTurn
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.sessionDir(), ent.Name(), "manifest.json"))
		if err != nil {
			continue
		}
		var m checkpointManifest
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		turn := CheckpointTurn{TurnID: ent.Name(), CreatedAt: m.CreatedAt, Files: len(m.Files)}
		for _, f := range m.Files {
			if f.Skipped != "" {
				turn.Skipped++
			}
		}
		turns = append(turns, turn)
	}
	sort.SliceStable(turns, func(i, j int) bool {
		ni, errI := strconv.ParseInt(turns[i].TurnID, 10, 64)
		nj, errJ := strconv.ParseInt(turns[j].TurnID, 10, 64)
		if errI == nil && errJ == nil {
			return ni > nj
		}
		return turns[i].CreatedAt.After(turns[j].CreatedAt)
	})
	return turns, nil
}

// LatestTurn returns the newest checkpointed turn, if any.
func (r *CheckpointRecorder) LatestTurn() (CheckpointTurn, bool) {
	turns, err := r.ListTurns()
	if err != nil || len(turns) == 0 {
		return CheckpointTurn{}, false
	}
	return turns[0], true
}

// RestoreReport summarizes a rollback.
type RestoreReport struct {
	TurnID   string
	Restored []string
	Removed  []string
	Skipped  []string
	Errors   []string
}

// RestoreTurn restores every recorded file to its state before turnID and then
// deletes the turn's snapshot directory. Files recorded as skipped are
// reported and left untouched. All other failures are collected and the
// snapshots are kept so the rollback can be retried.
func (r *CheckpointRecorder) RestoreTurn(turnID string) (*RestoreReport, error) {
	if r == nil {
		return nil, errors.New("checkpoint: checkpointing is not enabled")
	}
	turn, err := checkpointComponent(turnID)
	if err != nil {
		return nil, err
	}
	dir := r.turnDir(turn)
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("checkpoint: no checkpoints for turn %s", turn)
	}
	if err != nil {
		return nil, fmt.Errorf("checkpoint: read manifest: %w", err)
	}
	var manifest checkpointManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("checkpoint: parse manifest for turn %s: %w", turn, err)
	}

	report := &RestoreReport{TurnID: turn}
	for _, entry := range manifest.Files {
		if entry.Skipped != "" {
			report.Skipped = append(report.Skipped, fmt.Sprintf("%s (%s)", entry.Path, entry.Skipped))
			continue
		}
		if !filepath.IsAbs(entry.Path) {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: recorded path is not absolute", entry.Path))
			continue
		}
		if entry.Link != "" {
			if err := restoreCheckpointSymlink(entry.Path, entry.Link); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", entry.Path, err))
			} else {
				report.Restored = append(report.Restored, entry.Path)
			}
			continue
		}
		if !entry.Existed {
			if err := os.Remove(entry.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", entry.Path, err))
			} else {
				report.Removed = append(report.Removed, entry.Path)
			}
			continue
		}
		if entry.Snapshot == "" {
			report.Skipped = append(report.Skipped, fmt.Sprintf("%s (no snapshot)", entry.Path))
			continue
		}
		// filepath.Base keeps a tampered manifest from escaping the turn dir.
		snapshot, err := os.ReadFile(filepath.Join(dir, filepath.Base(entry.Snapshot)))
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: read snapshot: %v", entry.Path, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(entry.Path), 0o755); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", entry.Path, err))
			continue
		}
		mode := os.FileMode(entry.Mode) & 0o777
		if mode == 0 {
			mode = 0o644
		}
		if err := writeFileAtomic(entry.Path, snapshot, mode); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", entry.Path, err))
			continue
		}
		report.Restored = append(report.Restored, entry.Path)
	}

	if len(report.Errors) == 0 {
		_ = os.RemoveAll(dir)
		// Succeeds only when no other turn's snapshots remain.
		_ = os.Remove(r.sessionDir())
	}
	return report, nil
}

// ---------------------------------------------------------------------------
// internals
// ---------------------------------------------------------------------------

func (r *CheckpointRecorder) sessionDir() string {
	return filepath.Join(r.home, checkpointDirName, r.sessionID)
}

func (r *CheckpointRecorder) turnDir(turn string) string {
	return filepath.Join(r.sessionDir(), turn)
}

// manifest loads (or initializes) the manifest for one turn. Callers hold r.mu.
func (r *CheckpointRecorder) manifest(turn string) (*checkpointManifest, error) {
	if m, ok := r.turns[turn]; ok {
		return m, nil
	}
	dir := r.turnDir(turn)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("checkpoint: create %s: %w", dir, err)
	}
	manifest := &checkpointManifest{SessionID: r.sessionID, TurnID: turn, CreatedAt: time.Now().UTC()}
	path := filepath.Join(dir, "manifest.json")
	if data, err := os.ReadFile(path); err == nil {
		var existing checkpointManifest
		if err := json.Unmarshal(data, &existing); err != nil {
			return nil, fmt.Errorf("checkpoint: parse manifest for turn %s: %w", turn, err)
		}
		existing.SessionID, existing.TurnID = r.sessionID, turn
		manifest = &existing
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("checkpoint: read manifest: %w", err)
	}
	r.turns[turn] = manifest
	return manifest, nil
}

// capture snapshots abs into the turn directory. Callers hold r.mu.
func (r *CheckpointRecorder) capture(manifest *checkpointManifest, abs string) (checkpointEntry, error) {
	entry := checkpointEntry{Path: abs}
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return entry, nil // did not exist; rollback removes it
	}
	if err != nil {
		return entry, fmt.Errorf("checkpoint: stat %s: %w", abs, err)
	}
	entry.Existed = true
	entry.Mode = uint32(info.Mode().Perm()) & 0o777
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(abs)
		if err != nil {
			return entry, fmt.Errorf("checkpoint: read link %s: %w", abs, err)
		}
		entry.Link = target
		return entry, nil
	}
	if !info.Mode().IsRegular() {
		entry.Skipped = "not a regular file"
		return entry, nil
	}
	if info.Size() > MaxCheckpointFileBytes {
		entry.Skipped = fmt.Sprintf("larger than %d bytes", MaxCheckpointFileBytes)
		return entry, nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return entry, fmt.Errorf("checkpoint: read %s: %w", abs, err)
	}
	name := fmt.Sprintf("file-%04d.snap", len(manifest.Files)+1)
	if err := os.WriteFile(filepath.Join(r.turnDir(manifest.TurnID), name), data, 0o600); err != nil {
		return entry, fmt.Errorf("checkpoint: write snapshot: %w", err)
	}
	entry.Snapshot = name
	return entry, nil
}

// saveManifest atomically rewrites manifest.json.
func (r *CheckpointRecorder) saveManifest(manifest *checkpointManifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("checkpoint: encode manifest: %w", err)
	}
	dir := r.turnDir(manifest.TurnID)
	tmp := filepath.Join(dir, "manifest.json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("checkpoint: write manifest: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "manifest.json")); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("checkpoint: commit manifest: %w", err)
	}
	return nil
}

func restoreCheckpointSymlink(path, target string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.IsDir() {
			return fmt.Errorf("refusing to replace directory %s with a symlink", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(target, path)
}

// checkpointComponent validates an id used as a directory name.
func checkpointComponent(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." || len(value) > 128 {
		return "", fmt.Errorf("checkpoint: invalid turn id %q", value)
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
		default:
			return "", fmt.Errorf("checkpoint: invalid turn id %q", value)
		}
	}
	return value, nil
}

// sanitizeCheckpointComponent maps arbitrary session ids onto a safe directory
// name.
func sanitizeCheckpointComponent(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 128 {
			break
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "session"
	}
	return out
}

// pathInside reports whether path is dir itself or below it.
func pathInside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ---------------------------------------------------------------------------
// retention helpers
// ---------------------------------------------------------------------------

// CheckpointUsage reports how many snapshot files and bytes one session's
// checkpoint directory holds. It never follows symlinks and refuses a
// symlinked checkpoint root or session directory, so a planted link cannot
// redirect a measurement (or a later removal) outside <home>/checkpoints.
func CheckpointUsage(home, sessionID string) (files int, size int64, err error) {
	dir, err := checkpointSessionDir(home, sessionID)
	if err != nil || dir == "" {
		return 0, 0, err
	}
	return measureCheckpointDir(dir)
}

// RemoveSessionCheckpoints deletes every snapshot of one session and reports
// how many files and bytes were removed. The session directory is removed
// only when it is a real directory under <home>/checkpoints (never a symlink).
func RemoveSessionCheckpoints(home, sessionID string) (files int, size int64, err error) {
	dir, err := checkpointSessionDir(home, sessionID)
	if err != nil || dir == "" {
		return 0, 0, err
	}
	files, size, err = measureCheckpointDir(dir)
	if err != nil {
		return files, size, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return files, size, fmt.Errorf("checkpoint: remove %s: %w", dir, err)
	}
	return files, size, nil
}

// PruneCheckpoints removes checkpointed turns older than before across every
// session directory and then removes empty session directories. A turn's age
// comes from its manifest's CreatedAt (falling back to the directory mtime).
// Per-turn failures are collected and joined; other turns are still pruned.
// The checkpoint root must be a real directory (a symlink is refused).
func PruneCheckpoints(home string, before time.Time) (turns, files int, size int64, err error) {
	if before.IsZero() || strings.TrimSpace(home) == "" {
		return 0, 0, 0, nil
	}
	root := filepath.Join(home, checkpointDirName)
	ok, err := realDir(root)
	if err != nil || !ok {
		return 0, 0, 0, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("checkpoint: list %s: %w", root, err)
	}
	var errs []error
	for _, session := range entries {
		if !session.IsDir() {
			continue // symlinks are not directories here, so they are skipped
		}
		sessionDir := filepath.Join(root, session.Name())
		turnEntries, readErr := os.ReadDir(sessionDir)
		if readErr != nil {
			errs = append(errs, readErr)
			continue
		}
		for _, turn := range turnEntries {
			if !turn.IsDir() {
				continue
			}
			turnDir := filepath.Join(sessionDir, turn.Name())
			created, dated := checkpointTurnCreated(turnDir)
			if !dated || !created.Before(before) {
				continue
			}
			nf, nsize, measureErr := measureCheckpointDir(turnDir)
			if measureErr != nil {
				errs = append(errs, measureErr)
				continue
			}
			if removeErr := os.RemoveAll(turnDir); removeErr != nil {
				errs = append(errs, removeErr)
				continue
			}
			turns++
			files += nf
			size += nsize
		}
		_ = os.Remove(sessionDir) // succeeds only when the dir is empty
	}
	return turns, files, size, errors.Join(errs...)
}

// checkpointSessionDir resolves and validates one session's checkpoint
// directory. It returns "" when the directory (or the whole checkpoint root)
// does not exist.
func checkpointSessionDir(home, sessionID string) (string, error) {
	home = strings.TrimSpace(home)
	sessionID = strings.TrimSpace(sessionID)
	if home == "" || sessionID == "" {
		return "", nil
	}
	root := filepath.Join(home, checkpointDirName)
	ok, err := realDir(root)
	if err != nil || !ok {
		return "", err
	}
	dir := filepath.Join(root, sanitizeCheckpointComponent(sessionID))
	ok, err = realDir(dir)
	if err != nil || !ok {
		return "", err
	}
	return dir, nil
}

// realDir reports whether path exists as a real directory. A missing path
// reports (false, nil); a symlink or a non-directory is an error.
func realDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("checkpoint: refusing symlinked path %s", path)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("checkpoint: %s is not a directory", path)
	}
	return true, nil
}

// measureCheckpointDir counts regular files and bytes below dir without
// following symlinks.
func measureCheckpointDir(dir string) (files int, size int64, err error) {
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if info.Mode().IsRegular() {
			files++
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("checkpoint: measure %s: %w", dir, err)
	}
	return files, size, nil
}

// checkpointTurnCreated reads a turn's manifest creation time, falling back to
// the directory mtime. It reports false when the turn cannot be dated.
func checkpointTurnCreated(dir string) (time.Time, bool) {
	if data, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err == nil {
		var manifest checkpointManifest
		if json.Unmarshal(data, &manifest) == nil && !manifest.CreatedAt.IsZero() {
			return manifest.CreatedAt, true
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return time.Time{}, false
	}
	return info.ModTime(), true
}
