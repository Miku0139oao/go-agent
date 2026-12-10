//go:build windows

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// errLockHeld is the platform-independent signal that another holder owns the
// lock; lockFileExclusive maps the OS error onto it.
var errLockHeld = errors.New("lock is held")

// lockFileExclusive tries to take an exclusive byte-range lock without
// blocking. The first byte covers the whole lock file for our purposes: every
// holder locks the same range.
func lockFileExclusive(f *os.File) error {
	overlapped := new(windows.Overlapped)
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLockHeld
	}
	return err
}

// unlockFile releases the byte-range lock.
func unlockFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
}

// lockFileShared tries to take a shared byte-range lock without blocking.
// Omitting LOCKFILE_EXCLUSIVE_LOCK allows other shared holders while still
// conflicting with an exclusive holder.
func lockFileShared(f *os.File) error {
	overlapped := new(windows.Overlapped)
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLockHeld
	}
	return err
}

// isLockHeld reports whether err means the lock is held elsewhere.
func isLockHeld(err error) bool {
	return errors.Is(err, errLockHeld)
}
