package filelock

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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

// TestStateDBLockSharedAndExclusive pins the db restore contract inside one
// process: shared holders coexist (refcounted), the exclusive lock fails while
// any shared holder lives, and while the exclusive lock is held a new shared
// open is refused.
func TestStateDBLockSharedAndExclusive(t *testing.T) {
	db := filepath.Join(t.TempDir(), "state.db")

	first, err := LockStateDB(db)
	if err != nil {
		t.Fatalf("LockStateDB: %v", err)
	}
	second, err := LockStateDB(db)
	if err != nil {
		t.Fatalf("second shared LockStateDB: %v", err)
	}
	if got, want := first.Path(), StateDBLockPath(db); got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}

	if lock, err := LockStateDBExclusive(db); err == nil {
		_ = lock.Release()
		t.Fatal("exclusive lock succeeded while shared holders existed")
	} else if !errors.Is(err, ErrStateDBLocked) {
		t.Fatalf("exclusive error = %v, want ErrStateDBLocked", err)
	}

	// Release is idempotent per handle: releasing first twice must not consume
	// second's reference and drop the OS lock while second is still open.
	if err := first.Release(); err != nil {
		t.Fatalf("first Release: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("first double Release: %v", err)
	}
	// One shared holder still lives: exclusive must still fail.
	if lock, err := LockStateDBExclusive(db); err == nil {
		_ = lock.Release()
		t.Fatal("exclusive lock succeeded after a double release of one handle consumed the sibling's reference")
	}
	if err := second.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}

	exclusive, err := LockStateDBExclusive(db)
	if err != nil {
		t.Fatalf("exclusive LockStateDB after release: %v", err)
	}
	if _, err := LockStateDB(db); !errors.Is(err, ErrStateDBLocked) {
		t.Fatalf("shared lock while exclusive held: err = %v, want ErrStateDBLocked", err)
	}
	if err := exclusive.Release(); err != nil {
		t.Fatalf("exclusive Release: %v", err)
	}
	again, err := LockStateDB(db)
	if err != nil {
		t.Fatalf("shared LockStateDB after exclusive release: %v", err)
	}
	if err := again.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Release is idempotent for state locks, like HomeLock.Release.
	if err := again.Release(); err != nil {
		t.Fatalf("double Release: %v", err)
	}
}

// TestStateDBLockCrossProcess proves the restore guard against a real second
// process, in both directions: shared+shared must coexist across processes
// (the everyday gateway + CLI contract), and while a helper process holds the
// shared lock the exclusive lock fails; once it exits, the exclusive lock
// succeeds. Without this the in-process registry could mask a broken OS lock
// implementation (for example lockFileShared taking an exclusive lock).
func TestStateDBLockCrossProcess(t *testing.T) {
	db := filepath.Join(t.TempDir(), "state.db")
	helper := exec.Command(os.Args[0], "-test.run=^TestStateDBLockHelperProcess$")
	helper.Env = append(os.Environ(), "GO_AGENT_LOCK_HELPER=1", "GO_AGENT_LOCK_DB="+db)
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	helper.Stderr = os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || !strings.Contains(line, "locked") {
		_ = stdin.Close()
		_ = helper.Wait()
		t.Fatalf("helper did not report holding the lock (line=%q err=%v)", line, err)
	}

	// OS-level exclusive check first, with no local shared hold: the registry is
	// empty here, so this attempt reaches lockFileExclusive and proves the real
	// cross-process exclusion db restore relies on. (If the parent took its
	// shared lock first, the registry would answer all later attempts and a
	// broken exclusive implementation would ship green.)
	if lock, err := LockStateDBExclusive(db); err == nil {
		_ = lock.Release()
		_ = stdin.Close()
		_ = helper.Wait()
		t.Fatal("exclusive lock succeeded while another process held the shared lock")
	} else if !errors.Is(err, ErrStateDBLocked) {
		_ = stdin.Close()
		_ = helper.Wait()
		t.Fatalf("exclusive error = %v, want ErrStateDBLocked", err)
	}

	// Cross-process shared+shared: while the helper holds the shared lock, this
	// process must be able to take the shared lock too — that is what every
	// CLI command running beside the gateway depends on.
	parent, err := LockStateDB(db)
	if err != nil {
		_ = stdin.Close()
		_ = helper.Wait()
		t.Fatalf("shared LockStateDB beside another process's shared lock: %v", err)
	}
	// With the local shared hold in place, only the registry guards the
	// exclusive attempt — still must refuse.
	if lock, err := LockStateDBExclusive(db); err == nil {
		_ = lock.Release()
		_ = parent.Release()
		_ = stdin.Close()
		_ = helper.Wait()
		t.Fatal("exclusive lock succeeded while this process held the shared lock")
	}

	// Closing stdin tells the helper to exit, which releases its lock. This
	// process's shared lock is still held, so exclusive must keep failing.
	if err := stdin.Close(); err != nil {
		t.Fatalf("close helper stdin: %v", err)
	}
	if err := helper.Wait(); err != nil {
		t.Fatalf("helper exit: %v", err)
	}
	if lock, err := LockStateDBExclusive(db); err == nil {
		_ = lock.Release()
		_ = parent.Release()
		t.Fatal("exclusive lock succeeded while this process still held the shared lock")
	}
	if err := parent.Release(); err != nil {
		t.Fatalf("parent Release: %v", err)
	}
	lock, err := LockStateDBExclusive(db)
	if err != nil {
		t.Fatalf("exclusive lock after helper exit: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestStateDBLockHelperProcess is the child half of
// TestStateDBLockCrossProcess; it only runs when the parent sets the env vars.
func TestStateDBLockHelperProcess(t *testing.T) {
	if os.Getenv("GO_AGENT_LOCK_HELPER") != "1" {
		t.Skip("helper process only")
	}
	lock, err := LockStateDB(os.Getenv("GO_AGENT_LOCK_DB"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper: LockStateDB: %v\n", err)
		os.Exit(2)
	}
	fmt.Println("locked")
	_, _ = io.Copy(io.Discard, os.Stdin) // block until the parent closes stdin
	_ = lock.Release()
	os.Exit(0)
}
