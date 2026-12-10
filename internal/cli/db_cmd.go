package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// newDBCmd builds `go-agent db`: the supported way to inspect, compact and
// restore the state database. It exists because file-level database surgery
// (cp/mv/sqlite3 on a live state.db) is what corrupted a production database
// on 2026-12-11: SQLite serializes SQL access, but nothing protects the files
// themselves from being swapped under a running process.
func newDBCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Inspect, compact and restore the state database",
		Long: "Maintenance for go-agent's state database (state.db).\n\n" +
			"These commands are the supported way to touch the database files: never\n" +
			"cp, mv or restore state.db, state.db-wal or state.db-shm by hand while a\n" +
			"go-agent process is running — file-level surgery on a live SQLite database\n" +
			"corrupts it. Every go-agent process holds a shared advisory lock\n" +
			"(state.db.lock) while the database is open, so `db restore` can prove\n" +
			"that nothing else is using it before it swaps files.\n\n" +
			"  go-agent db check [snapshot]   quick_check (or --full integrity_check)\n" +
			"  go-agent db vacuum             VACUUM + WAL truncate\n" +
			"  go-agent db restore <snapshot> verified, refuse-if-running restore",
	}

	var full bool
	checkCmd := &cobra.Command{
		Use:   "check [snapshot]",
		Short: "Run SQLite's integrity check on the live database or a snapshot file",
		Long: "Without an argument, check the live state database (safe while the\n" +
			"gateway runs: the pragma reads a consistent snapshot). With a path, the\n" +
			"file is checked through a temporary copy so the snapshot itself is never\n" +
			"modified — use this to verify a backup before `db restore`. A path that\n" +
			"names the live database itself (symlinks and hardlinks included) is\n" +
			"checked in place, like the no-argument form.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDBCheck(cmd, args, full)
		},
	}
	checkCmd.Flags().BoolVar(&full, "full", false,
		"run the slower full integrity_check instead of quick_check")

	vacuumCmd := &cobra.Command{
		Use:   "vacuum",
		Short: "Compact the state database and truncate its WAL",
		Long: "Runs SQLite's VACUUM through the store's own connection pragmas.\n" +
			"Safe while the gateway runs (SQLite serializes the write lock), but on a\n" +
			"large database its turns may briefly wait; a note is printed when another\n" +
			"go-agent process has the database open.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDBVacuum(cmd)
		},
	}

	restoreCmd := &cobra.Command{
		Use:   "restore <snapshot>",
		Short: "Replace state.db with a verified snapshot (refuses while go-agent runs)",
		Long: "The only supported way to restore a state database.\n\n" +
			"The snapshot must be one self-contained file (no -wal or -journal next to\n" +
			"it that still holds data — make backups with `go-agent backup` or sqlite3\n" +
			"`.backup`). It is verified through the staged copy that later becomes the\n" +
			"live file; the current database and every companion (-wal/-shm/-journal)\n" +
			"are moved aside as state.db.pre-restore-<time>* before the snapshot is\n" +
			"installed. A marker (state.db.restore-pending) is written during the swap\n" +
			"so a crash mid-restore is detected on the next start instead of silently\n" +
			"booting an empty database.\n\n" +
			"Restore takes the exclusive state.db.lock, so it refuses while any\n" +
			"go-agent process has the database open: stop the gateway first\n" +
			"(systemctl --user stop go-agent, or close the TUI), then rerun.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDBRestore(cmd, args[0])
		},
	}

	cmd.AddCommand(checkCmd, vacuumCmd, restoreCmd)
	return cmd
}

// runDBCheck checks the live database (no argument) or a snapshot file.
func runDBCheck(cmd *cobra.Command, args []string, full bool) error {
	out := cmd.OutOrStdout()
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)

	if len(args) == 1 {
		path := strings.TrimSpace(args[0])
		if path == "" {
			return errors.New("db check: empty snapshot path")
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("db check: %w", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("db check: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("db check: %s is not a regular file", path)
		}
		// A path that resolves to the live database itself — symlink or hardlink
		// aliases included — is checked in place under the shared lock, like the
		// no-argument form. Copying it would race the live gateway's checkpoints
		// and could report a healthy database as malformed.
		if liveInfo, lErr := os.Stat(paths.StateDB); lErr == nil && os.SameFile(info, liveInfo) {
			return checkLiveDB(cmd, out, paths, full)
		}
		problems, err := verifySnapshotCopy(cmd.Context(), path, full)
		reportIntegrity(out, path, problems, err)
		return integrityError(path, problems, err)
	}
	return checkLiveDB(cmd, out, paths, full)
}

// checkLiveDB checks the live database in place. The shared lock is taken
// before the file is stat'd, so a concurrent restore cannot swap the file
// between the existence check and the check itself.
func checkLiveDB(cmd *cobra.Command, out io.Writer, paths config.Paths, full bool) error {
	lock, err := config.LockStateDB(paths.StateDB)
	if err != nil {
		// A missing home directory surfaces here as ENOENT when the lock file
		// cannot be created; that means there is no database to check either.
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("db check: no state database at %s", paths.StateDB)
		}
		return fmt.Errorf("db check: %w", err)
	}
	defer func() { _ = lock.Release() }()
	if _, err := os.Stat(paths.StateDB); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("db check: no state database at %s", paths.StateDB)
		}
		return fmt.Errorf("db check: %w", err)
	}
	problems, err := store.CheckFile(cmd.Context(), paths.StateDB, full)
	reportIntegrity(out, paths.StateDB, problems, err)
	return integrityError(paths.StateDB, problems, err)
}

// verifySnapshotCopy checks a snapshot through a temporary sibling copy, so
// opening the database (which may recover or checkpoint a WAL, or roll back a
// hot journal) never modifies the original files.
func verifySnapshotCopy(ctx context.Context, path string, full bool) ([]string, error) {
	tmp, cleanup, err := stageSnapshotCopy(path)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return store.CheckFile(ctx, tmp, full)
}

// stageSnapshotCopy copies a snapshot — plus any non-empty -wal and -journal
// companions — into a temporary sibling, and returns the temp path with a
// cleanup func. The companions must travel with the copy: a snapshot taken by
// copying the files of a live database carries committed transactions in its
// -wal, and a -journal is the rollback that produced a consistent main file.
// Checking only the main file would validate or condemn the wrong state.
func stageSnapshotCopy(path string) (string, func(), error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".db-check-*")
	if err != nil {
		return "", nil, fmt.Errorf("db check: stage copy: %w", err)
	}
	tmp := f.Name()
	_ = f.Close()
	_ = os.Remove(tmp) // free the name for copyFileSynced's O_EXCL
	if err := copyFileSynced(path, tmp); err != nil {
		_ = os.Remove(tmp)
		return "", nil, fmt.Errorf("db check: stage copy: %w", err)
	}
	cleanup := func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(tmp + suffix)
		}
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		info, sErr := os.Stat(path + suffix)
		if sErr != nil || info.Size() == 0 {
			continue
		}
		if err := copyFileSynced(path+suffix, tmp+suffix); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("db check: stage %s copy: %w", suffix, err)
		}
	}
	return tmp, cleanup, nil
}

// snapshotCompanionWithData returns the suffix ("-wal" or "-journal") of a
// companion file beside snapshot that still holds data, or "" when the
// snapshot is one standalone file. A non-empty -wal means committed
// transactions live outside the main file; a non-empty -journal is a rollback
// journal that SQLite would replay into whatever database it ends up beside.
func snapshotCompanionWithData(snapshot string) string {
	for _, suffix := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(snapshot + suffix); err == nil && info.Size() > 0 {
			return suffix
		}
	}
	return ""
}

// reportIntegrity prints the check result rows.
func reportIntegrity(w io.Writer, path string, problems []string, err error) {
	if err != nil {
		fmt.Fprintf(w, "%s: check failed: %v\n", path, err)
		return
	}
	if store.IntegrityOK(problems) {
		fmt.Fprintf(w, "%s: ok\n", path)
		return
	}
	fmt.Fprintf(w, "%s: %d problem row(s)\n", path, len(problems))
	for _, p := range problems {
		fmt.Fprintf(w, "  %s\n", p)
	}
}

// integrityError turns a failed check into a non-zero exit with the recovery
// line an operator (or agent) needs. A malformed-image error counts as
// corruption too: quick_check usually reports structural damage as result
// rows, but SQLite sometimes fails the pragma outright with error 11, and
// that must point at the restore command as well.
func integrityError(path string, problems []string, err error) error {
	const hint = "restore a verified snapshot with `go-agent db restore <snapshot>` while every go-agent process is stopped"
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "malformed") || strings.Contains(msg, "not a database") || strings.Contains(msg, "corrupt") {
			return fmt.Errorf("db check: %s is corrupt: %w\n  %s", path, err, hint)
		}
		return fmt.Errorf("db check: %s: %w", path, err)
	}
	if store.IntegrityOK(problems) {
		return nil
	}
	return fmt.Errorf("db check: %s is corrupt (%d problem row(s)); %s", path, len(problems), hint)
}

// runDBVacuum compacts the live database. The exclusive-lock probe only
// reports contention — VACUUM itself is SQL-level and safe to run while the
// gateway is up.
func runDBVacuum(cmd *cobra.Command) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	// Require an existing database: creating a fresh home from a typo'd --home
	// and "successfully" vacuuming an empty file hides the mistake.
	if _, err := os.Stat(paths.StateDB); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("db vacuum: no state database at %s (nothing to vacuum)", paths.StateDB)
		}
		return fmt.Errorf("db vacuum: %w", err)
	}
	out := cmd.OutOrStdout()
	if probe, probeErr := config.LockStateDBExclusive(paths.StateDB); probeErr == nil {
		_ = probe.Release()
	} else if errors.Is(probeErr, config.ErrStateDBLocked) {
		fmt.Fprintf(out, "note: another go-agent process has %s open; VACUUM may briefly stall its turns\n", paths.StateDB)
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	before, after, err := st.Vacuum(cmd.Context())
	if err != nil {
		return fmt.Errorf("db vacuum: %w", err)
	}
	freed := before - after
	if freed < 0 {
		freed = 0
	}
	fmt.Fprintf(out, "vacuumed %s: %s -> %s (%s freed)\n",
		paths.StateDB, formatByteSize(before), formatByteSize(after), formatByteSize(freed))
	return nil
}

// restoreMarker is the JSON content of state.db.restore-pending. It records
// what the in-progress restore moved where, so a crash mid-swap is recoverable
// by reading one file.
type restoreMarker struct {
	Previous string `json:"previous,omitempty"`
	Staged   string `json:"staged,omitempty"`
	Phase    string `json:"phase"`
	Started  string `json:"started"`
}

// runDBRestore replaces state.db with a snapshot after proving that nothing
// else has the database open. Order matters: the exclusive lock is taken
// before any file is touched; the snapshot is verified through the staged copy
// that later becomes the live file; the current database's companions
// (-wal/-shm/-journal) are moved aside before the main file, so no old journal
// can ever be replayed into the newly installed database; and every failure
// rolls the previous files back. A marker file makes a crash in the swap
// window detectable instead of booting an empty database.
func runDBRestore(cmd *cobra.Command, snapshot string) error {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return err
	}
	paths := config.NewPaths(home)
	target := paths.StateDB
	out := cmd.OutOrStdout()
	src := strings.TrimSpace(snapshot)
	if src == "" {
		return errors.New("db restore: snapshot path is required")
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return fmt.Errorf("db restore: %w", err)
	}
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("db restore: snapshot: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("db restore: snapshot %s is not a regular file", src)
	}
	// A zero-byte file passes quick_check (an empty database is "healthy"), so
	// it must be rejected explicitly — installing one would silently wipe the
	// bot's state.
	if info.Size() == 0 {
		return fmt.Errorf("db restore: snapshot %s is empty (0 bytes); pick a real backup", src)
	}
	// Same-file guard by identity, not spelling: symlink and hardlink aliases of
	// the live database must not be "restored" onto themselves.
	if targetInfo, tErr := os.Stat(target); tErr == nil && os.SameFile(info, targetInfo) {
		return errors.New("db restore: the snapshot is the live database; pick a backup file")
	}
	// A snapshot with data still in a companion file is not self-contained:
	// installing the main file alone would silently drop a -wal's transactions,
	// and a -journal would be replayed into the freshly installed database.
	// Refuse instead of guessing — the supported backups (go-agent backup,
	// sqlite3 .backup) never produce this.
	if suffix := snapshotCompanionWithData(src); suffix != "" {
		var fix string
		if suffix == "-wal" {
			fix = fmt.Sprintf("  Convert it first (every go-agent process stopped): sqlite3 \"%s\" \"PRAGMA wal_checkpoint(TRUNCATE);\"\n"+
				"  — afterwards the -wal is empty and this command accepts the file.", src)
		} else {
			fix = fmt.Sprintf("  Convert it first (every go-agent process stopped): sqlite3 \"%s\" \"PRAGMA quick_check;\"\n"+
				"  — opening the pair rolls the journal back, leaving one standalone file.", src)
		}
		return fmt.Errorf(
			"db restore: snapshot %s is not self-contained: its %s companion still holds data\n"+
				"%s\n"+
				"  Or use a backup made with `go-agent backup` / sqlite3 `.backup`, which always emit one file.",
			src, suffix, fix)
	}
	if err := paths.EnsureDirs(); err != nil {
		return err
	}

	lock, err := config.LockStateDBExclusive(target)
	if err != nil {
		if errors.Is(err, config.ErrStateDBLocked) {
			return fmt.Errorf(
				"db restore: another go-agent process is using %s\n  (%v)\n"+
					"  Stop it first (for the user service: `systemctl --user stop go-agent`), then rerun.\n"+
					"  Restoring the database files under a live process is how databases get corrupted.",
				target, err)
		}
		return fmt.Errorf("db restore: %w", err)
	}
	defer func() { _ = lock.Release() }()

	marker := store.RestorePendingPath(target)
	if err := store.CheckRestorePending(target); err != nil {
		return fmt.Errorf("db restore: %w\n  Resolve that before starting a new restore.", err)
	}

	stamp := time.Now().Format("20060102-150405.000")
	staged, err := uniquePath(target + ".restore-" + stamp + ".tmp")
	if err != nil {
		return fmt.Errorf("db restore: %w", err)
	}
	// Stage the snapshot next to the target, then verify the staged copy. The
	// verified copy becomes the live file, so the bytes that were checked are
	// exactly the bytes that get installed.
	if err := copyFileSynced(src, staged); err != nil {
		return fmt.Errorf("db restore: stage snapshot: %w", err)
	}
	defer func() { _ = os.Remove(staged) }()
	problems, err := store.CheckFile(cmd.Context(), staged, false)
	if err != nil || !store.IntegrityOK(problems) {
		detail := strings.Join(problems, "; ")
		if err != nil {
			detail = err.Error()
		}
		return fmt.Errorf("db restore: snapshot %s failed its integrity check (%s); the live database is untouched", src, detail)
	}
	// quick_check cannot tell a go-agent database from any other valid SQLite
	// file; restoring the wrong application's file would "succeed" and wipe the
	// bot's state. Every go-agent schema has carried these tables since day one.
	missing, err := store.MissingCoreTables(cmd.Context(), staged)
	if err != nil {
		return fmt.Errorf("db restore: inspect snapshot %s: %w; the live database is untouched", src, err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("db restore: snapshot %s is a valid SQLite database but not a go-agent database (missing table(s): %s); the live database is untouched",
			src, strings.Join(missing, ", "))
	}

	previous, err := uniquePath(target + ".pre-restore-" + stamp)
	if err != nil {
		return fmt.Errorf("db restore: %w", err)
	}
	mark := restoreMarker{
		Previous: previous,
		Staged:   staged,
		Phase:    "moving",
		Started:  time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeRestoreMarker(marker, mark); err != nil {
		return fmt.Errorf("db restore: write restore marker: %w", err)
	}
	dir := filepath.Dir(target)

	// Move every companion of the current database aside before the main file.
	// A companion that exists but cannot be moved aborts the restore with the
	// current database untouched: installing the snapshot beside an old -wal or
	// hot -journal would replay the old database's changes into the new file.
	companions := []string{"-wal", "-shm", "-journal"}
	var moved []string
	abortMoves := func(cause error) error {
		var rbErrs []error
		for i := len(moved) - 1; i >= 0; i-- {
			suffix := moved[i]
			if err := os.Rename(previous+suffix, target+suffix); err != nil {
				rbErrs = append(rbErrs, fmt.Errorf("move %s back to %s: %w", previous+suffix, target+suffix, err))
			}
		}
		if rbErr := errors.Join(rbErrs...); rbErr != nil {
			return fmt.Errorf("%w\n  rollback also failed: %v\n  the current database's files may be partly at %s* — %s records what to move back",
				cause, rbErr, previous, marker)
		}
		_ = os.Remove(marker)
		syncDir(dir)
		return fmt.Errorf("%w; the current database is untouched", cause)
	}
	for _, suffix := range companions {
		from := target + suffix
		if _, err := os.Stat(from); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return abortMoves(fmt.Errorf("db restore: inspect %s: %w", from, err))
		}
		if err := os.Rename(from, previous+suffix); err != nil {
			return abortMoves(fmt.Errorf("db restore: move %s aside: %w", from, err))
		}
		moved = append(moved, suffix)
	}
	hadPrevious := false
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, previous); err != nil {
			return abortMoves(fmt.Errorf("db restore: move current database aside: %w", err))
		}
		hadPrevious = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return abortMoves(fmt.Errorf("db restore: %w", err))
	}
	// The phase label is diagnostics for a crash: losing this update is fine,
	// the marker on disk already names previous and staged.
	mark.Phase = "installing"
	_ = writeRestoreMarker(marker, mark)

	if err := os.Rename(staged, target); err != nil {
		rbErr := rollbackRestore(target, previous, hadPrevious, moved)
		if rbErr != nil {
			return fmt.Errorf(
				"db restore: install snapshot: %w\n  rollback also failed: %v\n"+
					"  the previous database is preserved at %s; %s records it — move it back manually with every go-agent process stopped",
				err, rbErr, previous, marker)
		}
		_ = os.Remove(marker)
		syncDir(dir)
		return fmt.Errorf("db restore: install snapshot: %w; the previous database is back in place", err)
	}
	syncDir(dir)

	// Final verification of the installed file (the staged bytes were already
	// checked; this catches an interrupted or damaged install, not a bad
	// snapshot). The marker is removed either way — the swap itself is done.
	problems, verr := store.CheckFile(cmd.Context(), target, false)
	_ = os.Remove(marker)
	syncDir(dir)
	if verr != nil || !store.IntegrityOK(problems) {
		detail := strings.Join(problems, "; ")
		if verr != nil {
			detail = verr.Error()
		}
		if hadPrevious {
			return fmt.Errorf("db restore: installed database failed verification (%s); the previous database is kept at %s — move it back with every go-agent process stopped", detail, previous)
		}
		return fmt.Errorf("db restore: installed database failed verification (%s)", detail)
	}

	fmt.Fprintf(out, "Restored %s from %s.\n", target, src)
	fmt.Fprintf(out, "Integrity check: ok\n")
	if hadPrevious {
		fmt.Fprintf(out, "Previous database kept at %s (companions moved with it).\n", previous)
	}
	fmt.Fprintf(out, "Start the gateway again when ready (e.g. `systemctl --user start go-agent`).\n")
	return nil
}

// rollbackRestore undoes a failed install: reinstall the previous database,
// then move its companions back. It returns nil only when the database file is
// back at target; companion failures are joined in.
func rollbackRestore(target, previous string, hadPrevious bool, moved []string) error {
	var errs []error
	if hadPrevious {
		if err := os.Rename(previous, target); err != nil {
			errs = append(errs, fmt.Errorf("move %s back to %s: %w", previous, target, err))
		}
	}
	for i := len(moved) - 1; i >= 0; i-- {
		suffix := moved[i]
		if err := os.Rename(previous+suffix, target+suffix); err != nil {
			errs = append(errs, fmt.Errorf("move %s back to %s: %w", previous+suffix, target+suffix, err))
		}
	}
	return errors.Join(errs...)
}

// uniquePath returns base when nothing exists there yet, else base with a
// numeric suffix. The restore timestamp has millisecond precision; the retry
// loop removes the remaining collision hazard (two restores in the same
// millisecond, or a leftover file from an earlier run) instead of silently
// overwriting the previous preserved copy.
func uniquePath(base string) (string, error) {
	for i := 0; i < 1000; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free path for %s", base)
}

// writeRestoreMarker writes the restore marker atomically (temp + fsync +
// rename), so a crash never leaves a half-written marker.
func writeRestoreMarker(path string, m restoreMarker) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		// A leftover temp file from a crashed write is stale by definition.
		_ = os.Remove(tmp)
		f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Make the rename durable before the caller touches any database file: the
	// marker's whole job is to survive a crash that lands between the moves.
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir flushes a directory entry change (rename/remove) to disk where the
// platform supports it. Windows cannot open directories for fsync; NTFS's
// metadata journal covers the rename there.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// copyFileSynced copies src to dst (which must not exist), fsyncs the bytes
// and closes dst, so a crash after the copy cannot leave a half-written file
// that looks complete.
func copyFileSynced(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}
