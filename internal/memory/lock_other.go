//go:build !windows && !unix

package memory

import "os"

// Platforms without an advisory locking primitive get no cross-process lock;
// the in-process mutex still applies.
func lockFile(*os.File) error   { return nil }
func unlockFile(*os.File) error { return nil }
