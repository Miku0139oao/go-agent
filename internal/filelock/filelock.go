package filelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// HomeLock is an exclusive or shared, non-blocking OS lock on one lock file:
// a profile home's runtime lock (exclusive) or a state database's advisory
// lock (shared holders coexist, an exclusive holder excludes them all). The OS
// lock itself is authoritative: a crashed process's lock is released by the
// OS, so there is no stale-lock recovery logic (and none is wanted — an
// existence check would be a fake lock).
type HomeLock struct {
	path string
	f    *os.File
	// state is set for state-database locks, which are refcounted per process.
	// The registry keeps one OS handle per lock file and refcounts it, so
	// several Store opens in one process share a single shared hold instead of
	// fighting each other. (Windows byte-range locks are handle-scoped, not
	// process-scoped: a second handle held by the same process conflicts
	// exactly like another process would, which is why reopens must go through
	// the registry rather than straight to the OS.)
	state *stateLockEntry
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
// and safe to call twice per handle: a state-database handle clears its entry
// reference on release, so a second call cannot consume a sibling handle's
// reference. A state lock held by several handles in this process is released
// for real only when the last handle is released.
func (l *HomeLock) Release() error {
	if l == nil {
		return nil
	}
	if l.state != nil {
		entry := l.state
		l.state = nil
		return releaseStateLock(entry)
	}
	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return errors.Join(unlockFile(f), f.Close())
}

// writeLockHolder writes the holder's pid, start time and command line into the
// lock file so a conflicting process can report who holds it. The OS lock is
// the authority; this content is diagnostics only.
func writeLockHolder(f *os.File) {
	cmd := strings.Join(os.Args, " ")
	if len(cmd) > 160 {
		cmd = cmd[:160]
	}
	info := fmt.Sprintf("pid=%d started=%s cmd=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339), cmd)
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

// StateDBLockPath reports the advisory lock file that guards the state
// database at dbPath. Every go-agent process that opens the database holds the
// lock shared for as long as the database is open; file-level maintenance
// (`go-agent db restore`) takes it exclusively, so it can prove that no process
// still has the database open before it swaps files. Like HomeLock the OS lock
// is the authority: a crashed process's lock is released by the kernel, so
// there is no stale-lock recovery.
func StateDBLockPath(dbPath string) string {
	return strings.TrimSpace(dbPath) + ".lock"
}

// ErrStateDBLocked reports that the state database's advisory lock is held in a
// conflicting mode by another go-agent process: an exclusive holder (db
// restore) blocks new opens, and any shared holder blocks an exclusive lock.
var ErrStateDBLocked = errors.New("state database is locked by another go-agent process")

// LockStateDB takes the shared advisory lock of the state database at dbPath.
// Shared holders coexist (the gateway, CLI commands, TUI and backups can all
// have the database open); an exclusive holder excludes everyone.
func LockStateDB(dbPath string) (*HomeLock, error) {
	return lockStateDB(dbPath, false)
}

// LockStateDBExclusive takes the exclusive advisory lock of the state database
// at dbPath without blocking. It fails while any process holds the lock
// shared, which is how `db restore` refuses to touch the files under a live
// process.
func LockStateDBExclusive(dbPath string) (*HomeLock, error) {
	return lockStateDB(dbPath, true)
}

// stateLockEntry refcounts one state database's advisory lock inside this
// process. The registry exists because Windows byte-range locks are
// handle-scoped: a second handle opened by the same process (or goroutine)
// conflicts with the first exactly as a foreign process would. Same-process
// reopens are therefore satisfied from the registry — one OS handle, refcounted
// — and only released when the last reference goes away.
type stateLockEntry struct {
	count int
	mode  string // "shared" or "exclusive"
	f     *os.File
}

var (
	stateLocksMu sync.Mutex
	stateLocks   = map[string]*stateLockEntry{}
)

// lockStateDB opens and locks dbPath's lock file. Holder info is written on
// every acquisition (shared holders race on it, but it is diagnostics only);
// a conflicting holder therefore names the pid and command to stop. The
// registry mutex is held across the non-blocking OS lock so two goroutines in
// this process cannot bypass the refcount and self-conflict on Windows.
func lockStateDB(dbPath string, exclusive bool) (*HomeLock, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" || dbPath == ":memory:" {
		return nil, errors.New("config: LockStateDB: a file-backed database path is required")
	}
	path := StateDBLockPath(dbPath)
	mode := "shared"
	if exclusive {
		mode = "exclusive"
	}

	stateLocksMu.Lock()
	defer stateLocksMu.Unlock()
	if e := stateLocks[path]; e != nil {
		// This process already holds the lock. A shared request can share a
		// shared hold; anything else conflicts with ourselves.
		if exclusive || e.mode != "shared" {
			return nil, fmt.Errorf("%w: %s (already held by this process, %s)", ErrStateDBLocked, path, e.mode)
		}
		e.count++
		return &HomeLock{path: path, state: e}, nil
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("config: open state-db lock %s: %w", path, err)
	}
	// Exactly one lock request per handle: taking the shared lock first and
	// then upgrading on the same handle would conflict with ourselves on
	// Windows, where byte-range locks are mandatory.
	var lockErr error
	if exclusive {
		lockErr = lockFileExclusive(f)
	} else {
		lockErr = lockFileShared(f)
	}
	if lockErr != nil {
		if !isLockHeld(lockErr) {
			_ = f.Close()
			return nil, fmt.Errorf("config: %s-lock state database lock %s: %w", mode, path, lockErr)
		}
		holder := readLockHolder(f)
		_ = f.Close()
		if holder != "" {
			return nil, fmt.Errorf("%w: %s (%s)", ErrStateDBLocked, path, holder)
		}
		return nil, fmt.Errorf("%w: %s", ErrStateDBLocked, path)
	}
	writeLockHolder(f) // best effort diagnostics only

	entry := &stateLockEntry{count: 1, mode: mode, f: f}
	stateLocks[path] = entry
	return &HomeLock{path: path, state: entry}, nil
}

// releaseStateLock drops one reference; the OS lock is released when the last
// reference in this process goes away. HomeLock.Release clears the handle's
// entry reference before calling this, so a double Release is a per-handle
// no-op and cannot consume a sibling handle's reference; the count==0 guard
// below is only a backstop.
func releaseStateLock(e *stateLockEntry) error {
	stateLocksMu.Lock()
	defer stateLocksMu.Unlock()
	if e.count == 0 {
		return nil
	}
	e.count--
	if e.count > 0 {
		return nil
	}
	for k, v := range stateLocks {
		if v == e {
			delete(stateLocks, k)
			break
		}
	}
	return errors.Join(unlockFile(e.f), e.f.Close())
}
