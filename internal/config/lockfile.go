package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RuntimeLockFileName is the single-instance lock every go-agent process takes
// on a profile home before opening its state database. The primary home is
// deliberately not locked: CLI/TUI and the gateway share it by design.
const RuntimeLockFileName = ".gateway-runtime.lock"

// ErrHomeLocked reports that another go-agent process already holds a profile
// home's runtime lock. Routed profile loads fail closed on it; they never fall
// back to the primary home.
var ErrHomeLocked = errors.New("profile home is locked by another go-agent process")

// HomeLock is an exclusive, non-blocking lock on one profile home. The OS lock
// itself is authoritative: a crashed process's lock is released by the OS, so
// there is no stale-lock recovery logic (and none is wanted — an existence
// check would be a fake lock).
type HomeLock struct {
	path string
	f    *os.File
}

// LockHome takes the exclusive runtime lock of a profile home, creating the
// home directory and lock file when missing. It never blocks: a held lock
// returns an error wrapping ErrHomeLocked that names the holder when the lock
// file carries holder info.
func LockHome(home string) (*HomeLock, error) {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil, errors.New("config: LockHome: empty home")
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, fmt.Errorf("config: create home %s: %w", home, err)
	}
	path := filepath.Join(home, RuntimeLockFileName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("config: open runtime lock %s: %w", path, err)
	}
	if err := lockFileExclusive(f); err != nil {
		if !isLockHeld(err) {
			_ = f.Close()
			return nil, fmt.Errorf("config: lock %s: %w", path, err)
		}
		holder := readLockHolder(f)
		_ = f.Close()
		if holder != "" {
			return nil, fmt.Errorf("%w: %s (%s)", ErrHomeLocked, path, holder)
		}
		return nil, fmt.Errorf("%w: %s", ErrHomeLocked, path)
	}
	lock := &HomeLock{path: path, f: f}
	writeLockHolder(f) // best effort diagnostics only
	return lock, nil
}

// Path returns the lock file path ("" for a nil lock).
func (l *HomeLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release unlocks and closes the lock file. It is safe to call on a nil lock
// and safe to call twice.
func (l *HomeLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return errors.Join(unlockFile(f), f.Close())
}

// writeLockHolder writes the holder's pid and start time into the lock file so
// a conflicting process can report who holds it. The OS lock is the authority;
// this content is diagnostics only.
func writeLockHolder(f *os.File) {
	info := fmt.Sprintf("pid=%d started=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := f.Truncate(0); err != nil {
		return
	}
	_, _ = f.WriteAt([]byte(info), 0)
	_ = f.Sync()
}

// readLockHolder reads the holder info another process left in the lock file.
func readLockHolder(f *os.File) string {
	buf := make([]byte, 256)
	n, err := f.ReadAt(buf, 0)
	if n == 0 {
		if err != nil {
			return ""
		}
		return ""
	}
	return strings.TrimSpace(string(buf[:n]))
}
