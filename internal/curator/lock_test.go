package curator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeSentinel(t *testing.T, dir string, pid int, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, lockFileName)
	content := strconv.Itoa(pid) + " " + strconv.FormatInt(mtime.Unix(), 10) + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatalf("chtimes sentinel: %v", err)
	}
	return path
}

func TestRunBusyWhenInProcessLockHeld(t *testing.T) {
	c, _, _ := openCurator(t)
	c.mu.Lock()
	_, err := c.Run(context.Background(), RunOptions{})
	c.mu.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}

func TestRunBusyWithFreshSentinel(t *testing.T) {
	c, _, dir := openCurator(t)
	writeSentinel(t, dir, 99999, curatorTestNow)
	if _, err := c.Run(context.Background(), RunOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}

func TestRunTakesOverStaleSentinel(t *testing.T) {
	c, _, dir := openCurator(t)
	lockPath := writeSentinel(t, dir, 99999, curatorTestNow.Add(-20*time.Minute))

	if _, err := c.Run(context.Background(), RunOptions{}); err != nil {
		t.Fatalf("Run with stale sentinel: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sentinel left behind after pass: %v", err)
	}
	if _, err := os.Stat(lockPath + ".stale." + strconv.Itoa(os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale takeover file left behind: %v", err)
	}
}

func TestReleaseSentinelKeepsForeignPID(t *testing.T) {
	c, _, dir := openCurator(t)
	release, err := c.acquireSentinel()
	if err != nil {
		t.Fatalf("acquireSentinel: %v", err)
	}
	lockPath := filepath.Join(dir, lockFileName)
	// Simulate another process taking over: the file now carries its pid.
	if err := os.WriteFile(lockPath, []byte("4242 1\n"), 0o600); err != nil {
		t.Fatalf("overwrite sentinel: %v", err)
	}
	release()
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("release removed a foreign sentinel: %v", err)
	}
}

func TestConcurrentRunsExactlyOneBusy(t *testing.T) {
	c, _, _ := openCurator(t)
	entered := make(chan struct{})
	releaseRun := make(chan struct{})
	c.testRunHook = func(context.Context) {
		close(entered)
		<-releaseRun
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), RunOptions{})
		firstDone <- err
	}()
	<-entered
	if _, err := c.Run(context.Background(), RunOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Run err = %v, want ErrBusy", err)
	}
	close(releaseRun)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Run: %v", err)
	}
}

func TestCloseWaitsForInflightRun(t *testing.T) {
	c, _, _ := openCurator(t)
	entered := make(chan struct{})
	releaseRun := make(chan struct{})
	c.testRunHook = func(context.Context) {
		close(entered)
		<-releaseRun
	}

	runDone := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), RunOptions{})
		runDone <- err
	}()
	<-entered

	closeDone := make(chan error, 1)
	go func() { closeDone <- c.Close(context.Background()) }()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the pass finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseRun)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after the pass finished")
	}
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return")
	}
	if _, err := c.Run(context.Background(), RunOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Run after Close err = %v, want ErrClosed", err)
	}
	lockPath := filepath.Join(c.skillsDir, lockFileName)
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sentinel left after Close: %v", err)
	}
}

func TestCloseTimesOutButPassStillExits(t *testing.T) {
	c, _, _ := openCurator(t)
	entered := make(chan struct{})
	releaseRun := make(chan struct{})
	c.testRunHook = func(context.Context) {
		close(entered)
		<-releaseRun
	}
	runDone := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), RunOptions{})
		runDone <- err
	}()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close err = %v, want deadline exceeded", err)
	}
	close(releaseRun)
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit")
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestRunAfterCloseReturnsErrClosed(t *testing.T) {
	c, _, _ := openCurator(t)
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Run(context.Background(), RunOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
}
