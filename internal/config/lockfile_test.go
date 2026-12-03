package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestLockHomeExclusive pins the single-instance contract: a second lock on
// the same home fails with ErrHomeLocked while the first is held, and the
// lock is re-acquirable after Release. The OS lock is authoritative, so this
// also proves the Windows path (LockFileEx) and the Unix flock path.
func TestLockHomeExclusive(t *testing.T) {
	home := t.TempDir()
	first, err := LockHome(home)
	if err != nil {
		t.Fatalf("LockHome: %v", err)
	}
	if got, want := first.Path(), filepath.Join(home, RuntimeLockFileName); got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
	info, err := os.Stat(first.Path())
	if err != nil {
		t.Fatalf("stat lock file: %v", err)
	}
	if runtime.GOOS != "windows" {
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("lock file mode = %v, want 0600", mode)
		}
	}

	second, err := LockHome(home)
	if err == nil {
		_ = second.Release()
		t.Fatal("second LockHome succeeded while the lock was held")
	}
	if !errors.Is(err, ErrHomeLocked) {
		t.Fatalf("second LockHome error = %v, want ErrHomeLocked", err)
	}
	// The holder diagnostics are advisory and unavailable where the OS makes
	// locked regions unreadable (Windows), so only assert them where it works.
	if runtime.GOOS != "windows" && !strings.Contains(err.Error(), "pid=") {
		t.Fatalf("lock error %q does not name the holder", err)
	}

	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	third, err := LockHome(home)
	if err != nil {
		t.Fatalf("LockHome after Release: %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatalf("third Release: %v", err)
	}
	// Releasing twice is a no-op.
	var nilLock *HomeLock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
}
