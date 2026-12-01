// Package backup builds portable archives of a go-agent home directory.
//
// The archive deliberately includes only durable, portable home files:
// config.yaml, SOUL.md, an optional version-override.json, memories/, skills/
// and a consistent snapshot of state.db. Secrets and device state are excluded
// by construction: .env, auth/ (subscription OAuth tokens), whatsapp.db (the
// WhatsApp device identity) and tmp/ never enter the archive.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// ExcludedEntries documents what never enters an archive, for callers that
// print a summary.
var ExcludedEntries = []string{".env", "auth/", "whatsapp.db", "whatsapp.db-wal", "whatsapp.db-shm", "tmp/"}

// rootFiles are home-level files included when present.
var rootFiles = []string{"config.yaml", "SOUL.md", "version-override.json"}

// includedDirs are home directories walked recursively.
var includedDirs = []string{"memories", "skills"}

// Options configures Create.
type Options struct {
	Paths config.Paths
	// OutPath is the .tar.gz file to create. It must not exist.
	OutPath string
	// SnapshotDB writes a consistent copy of the state database to dst. It is
	// called only when the database file exists.
	SnapshotDB func(ctx context.Context, dst string) error
}

// Result reports what the archive contains.
type Result struct {
	Path    string
	Entries int
	Bytes   int64
}

// archiveEntry is one collected home file.
type archiveEntry struct {
	relPath  string // slash-separated path inside the archive
	diskPath string
	info     os.FileInfo
}

// Create builds the archive described by opts. Entries are collected (and the
// database snapshot taken) before the archive file is created, so a failure
// never leaves a partial archive behind.
func Create(ctx context.Context, opts Options) (Result, error) {
	home := strings.TrimSpace(opts.Paths.Home)
	outPath := strings.TrimSpace(opts.OutPath)
	if home == "" || outPath == "" {
		return Result{}, errors.New("backup: home and output path are required")
	}
	if info, err := os.Stat(home); err != nil {
		return Result{}, fmt.Errorf("backup: home directory: %w", err)
	} else if !info.IsDir() {
		return Result{}, fmt.Errorf("backup: home %s is not a directory", home)
	}

	var entries []archiveEntry
	add := func(rel, disk string, info os.FileInfo) {
		entries = append(entries, archiveEntry{
			relPath:  filepath.ToSlash(rel),
			diskPath: disk,
			info:     info,
		})
	}

	for _, name := range rootFiles {
		disk := filepath.Join(home, name)
		info, err := os.Lstat(disk)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Result{}, fmt.Errorf("backup: stat %s: %w", disk, err)
		}
		if info.Mode().IsRegular() {
			add(name, disk, info)
		}
	}

	for _, name := range includedDirs {
		root := filepath.Join(home, name)
		if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				// Symlinks and special files are skipped: an archive must not
				// pull in targets outside the home directory.
				return nil
			}
			rel, err := filepath.Rel(home, path)
			if err != nil {
				return err
			}
			add(rel, path, info)
			return nil
		})
		if err != nil {
			return Result{}, fmt.Errorf("backup: walk %s: %w", root, err)
		}
	}

	// Snapshot the database into a private temp directory; the archive stores
	// it as plain state.db.
	stateDB := strings.TrimSpace(opts.Paths.StateDB)
	if stateDB != "" {
		if _, err := os.Stat(stateDB); err == nil {
			if opts.SnapshotDB == nil {
				return Result{}, errors.New("backup: a state database exists but no snapshot function was supplied")
			}
			tmpDir, err := os.MkdirTemp("", "go-agent-backup-*")
			if err != nil {
				return Result{}, fmt.Errorf("backup: create snapshot directory: %w", err)
			}
			defer os.RemoveAll(tmpDir)
			snapshot := filepath.Join(tmpDir, "state.db")
			if err := opts.SnapshotDB(ctx, snapshot); err != nil {
				return Result{}, fmt.Errorf("backup: snapshot state.db: %w", err)
			}
			info, err := os.Stat(snapshot)
			if err != nil {
				return Result{}, fmt.Errorf("backup: snapshot state.db: %w", err)
			}
			add("state.db", snapshot, info)
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, fmt.Errorf("backup: stat %s: %w", stateDB, err)
		}
	}

	// Parents sort before their children, so directory entries come first.
	sort.Slice(entries, func(i, j int) bool { return entries[i].relPath < entries[j].relPath })

	if err := writeArchive(ctx, outPath, entries); err != nil {
		return Result{}, err
	}
	info, err := os.Stat(outPath)
	if err != nil {
		return Result{}, fmt.Errorf("backup: stat archive: %w", err)
	}
	return Result{Path: outPath, Entries: len(entries), Bytes: info.Size()}, nil
}

// writeArchive creates outPath exclusively and writes the entries as a gzip
// compressed tar. A failure removes the partial file.
func writeArchive(ctx context.Context, outPath string, entries []archiveEntry) error {
	if _, err := os.Stat(outPath); err == nil {
		return fmt.Errorf("backup: destination %s already exists", outPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("backup: stat %s: %w", outPath, err)
	}
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("backup: create archive: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(outPath)
		}
	}()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeEntry(tw, entry); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("backup: finish tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("backup: finish gzip: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("backup: close archive: %w", err)
	}
	committed = true
	return nil
}

// writeEntry appends one file or directory. Archives are private: files are
// stored 0600 and directories 0700 regardless of how the home is mounted.
func writeEntry(tw *tar.Writer, entry archiveEntry) error {
	name := entry.relPath
	mode := int64(0o600)
	header := &tar.Header{
		Name:     name,
		Mode:     mode,
		ModTime:  entry.info.ModTime(),
		Typeflag: tar.TypeReg,
	}
	if entry.info.IsDir() {
		if !strings.HasSuffix(name, "/") {
			header.Name = name + "/"
		}
		header.Mode = 0o700
		header.Typeflag = tar.TypeDir
	} else {
		header.Size = entry.info.Size()
	}
	if err := tw.WriteHeader(header); err != nil {
		return fmt.Errorf("backup: write header %s: %w", name, err)
	}
	if entry.info.IsDir() {
		return nil
	}
	src, err := os.Open(entry.diskPath)
	if err != nil {
		return fmt.Errorf("backup: open %s: %w", entry.diskPath, err)
	}
	defer src.Close()
	if _, err := io.Copy(tw, src); err != nil {
		return fmt.Errorf("backup: copy %s: %w", entry.diskPath, err)
	}
	return nil
}
