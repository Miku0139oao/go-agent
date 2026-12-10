//go:build !windows

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// errLockHeld is the platform-independent signal that another holder owns the
// lock; lockFileExclusive maps the OS error onto it.
var errLockHeld = errors.New("lock is held")

// lockFileExclusive tries to take an exclusive flock without blocking.
func lockFileExclusive(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return errLockHeld
	}
	return err
}

// unlockFile releases the flock.
func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

// lockFileShared tries to take a shared flock without blocking. Shared holders
// coexist; an exclusive holder excludes them all.
func lockFileShared(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return errLockHeld
	}
	return err
}

// isLockHeld reports whether err means the lock is held elsewhere.
func isLockHeld(err error) bool {
	return errors.Is(err, errLockHeld)
}
