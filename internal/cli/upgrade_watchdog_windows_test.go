//go:build windows

package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestLongPathName pins the \\?\ prefixing used by the watchdog restore, so
// MoveFileW keeps working beyond MAX_PATH on Windows versions where the Go
// runtime does not opt into long paths.
func TestLongPathName(t *testing.T) {
	short := filepath.Join(`C:\Users\example`, "go-agent.exe")
	if got := longPathName(short); got != short {
		t.Fatalf("short path changed: %q", got)
	}

	long := `C:\` + strings.Repeat("a", 300) + `\go-agent.exe`
	if got, want := longPathName(long), `\\?\`+long; got != want {
		t.Fatalf("long path = %q, want %q", got, want)
	}

	unc := `\\server\share\` + strings.Repeat("b", 300) + `\go-agent.exe`
	if got, want := longPathName(unc), `\\?\UNC\server\share\`+strings.Repeat("b", 300)+`\go-agent.exe`; got != want {
		t.Fatalf("UNC long path = %q, want %q", got, want)
	}

	prefixed := `\\?\C:\` + strings.Repeat("c", 300) + `\go-agent.exe`
	if got := longPathName(prefixed); got != prefixed {
		t.Fatalf("already-prefixed path changed: %q", got)
	}

	relative := strings.Repeat("d", 300) + `\go-agent.exe`
	if got := longPathName(relative); got != relative {
		t.Fatalf("relative path changed: %q", got)
	}
}

// TestRestoreOldBinaryAppliesLongPathPrefix pins the wiring the pure
// longPathName test leaves unguarded: restoreOldBinary must convert both
// paths before calling MoveFileW, or the crash-recovery restore regresses on
// pre-Windows-10-1703 hosts for a long install path.
func TestRestoreOldBinaryAppliesLongPathPrefix(t *testing.T) {
	orig := moveFileNoReplace
	t.Cleanup(func() { moveFileNoReplace = orig })

	longDir := `C:\` + strings.Repeat("x", 300)
	target := longDir + `\go-agent.exe`
	old := target + ".old"
	var gotFrom, gotTo string
	moveFileNoReplace = func(from, to string) error {
		gotFrom, gotTo = from, to
		return nil
	}
	if err := restoreOldBinary(target, old); err != nil {
		t.Fatalf("restoreOldBinary: %v", err)
	}
	if gotFrom != `\\?\`+old {
		t.Fatalf("from passed to MoveFileW = %q, want the long-path form", gotFrom)
	}
	if gotTo != `\\?\`+target {
		t.Fatalf("to passed to MoveFileW = %q, want the long-path form", gotTo)
	}
}
