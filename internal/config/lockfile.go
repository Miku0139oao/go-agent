package config

import (
	"github.com/Miku0139oao/go-agent/internal/filelock"
)

// The lock primitives live in internal/filelock (a leaf package) because the
// store needs them too, and store must not import config. These aliases keep
// the historical config API working for the CLI and profile-routing callers.

// RuntimeLockFileName is the single-instance lock every go-agent process takes
// on a profile home before opening its state database. The primary home is
// deliberately not locked: CLI/TUI and the gateway share it by design.
const RuntimeLockFileName = filelock.RuntimeLockFileName

// ErrHomeLocked reports that another go-agent process already holds a profile
// home's runtime lock.
var ErrHomeLocked = filelock.ErrHomeLocked

// ErrStateDBLocked reports that the state database's advisory lock is held in
// a conflicting mode by another go-agent process.
var ErrStateDBLocked = filelock.ErrStateDBLocked

// HomeLock is an exclusive or shared, non-blocking OS lock on one lock file.
type HomeLock = filelock.HomeLock

// LockHome takes the exclusive runtime lock of a profile home.
func LockHome(home string) (*HomeLock, error) {
	return filelock.LockHome(home)
}

// LockStateDB takes the shared advisory lock of the state database at dbPath.
func LockStateDB(dbPath string) (*HomeLock, error) {
	return filelock.LockStateDB(dbPath)
}

// LockStateDBExclusive takes the exclusive advisory lock of the state database
// at dbPath without blocking.
func LockStateDBExclusive(dbPath string) (*HomeLock, error) {
	return filelock.LockStateDBExclusive(dbPath)
}

// StateDBLockPath reports the advisory lock file that guards the state
// database at dbPath.
func StateDBLockPath(dbPath string) string {
	return filelock.StateDBLockPath(dbPath)
}
