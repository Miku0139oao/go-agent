package cron

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A background child that inherits stdout/stderr must not extend a timed-out
// script past its deadline: the process group is killed and WaitDelay bounds
// the pipe copy.
func TestRunShellCommandTimeoutIsHardBound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group kill is POSIX-only")
	}
	start := time.Now()
	_, code, err := runShellCommand(context.Background(), "sleep 30 & sleep 30", 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if code != -1 {
		t.Fatalf("code = %d, want -1", code)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("timeout took %s, the deadline was not a hard bound", elapsed)
	}
}

// A command that exits 0 while an orphan keeps the pipe open is still a
// success: WaitDelay closes the pipe and the real exit code is reported.
func TestRunShellCommandOrphanPipeStillSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group semantics")
	}
	out, code, err := runShellCommand(context.Background(), "sleep 5 & echo done", 10*time.Second)
	if err != nil {
		t.Fatalf("err = %v, want success", err)
	}
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if !strings.Contains(out, "done") {
		t.Fatalf("output = %q, want the command's output", out)
	}
}
