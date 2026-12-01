package memory

import (
	"fmt"
	"os"
	"path/filepath"
)

// lockFileName is the advisory lock file inside the memory directory. It is
// never removed: deleting a lock file while another process holds it breaks
// mutual exclusion, so the file simply stays.
const lockFileName = ".memory.lock"

// mutate runs fn while holding the cross-process lock for this memory
// directory. The in-process mutex already serializes goroutines sharing one
// Store; this lock covers separate processes (for example a gateway and a CLI
// session) doing read-modify-write cycles on the same files. Lock failures are
// returned rather than ignored: silently proceeding would allow a concurrent
// writer's entries to be lost.
func (s *Store) mutate(fn func() (Stats, error)) (Stats, error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Stats{}, fmt.Errorf("memory: create %s: %w", s.dir, err)
	}
	f, err := os.OpenFile(filepath.Join(s.dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Stats{}, fmt.Errorf("memory: open lock file: %w", err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return Stats{}, fmt.Errorf("memory: acquire lock: %w", err)
	}
	stats, opErr := fn()
	if unlockErr := unlockFile(f); unlockErr != nil && opErr == nil {
		opErr = fmt.Errorf("memory: release lock: %w", unlockErr)
	}
	if err := f.Close(); err != nil && opErr == nil {
		opErr = fmt.Errorf("memory: close lock file: %w", err)
	}
	return stats, opErr
}
