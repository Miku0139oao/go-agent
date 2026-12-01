package tools

import (
	"context"
	"strings"
	"testing"
)

func TestRunShellCommandExitCodes(t *testing.T) {
	ctx := context.Background()
	code, out, err := RunShellCommand(ctx, "", "echo hello-verify")
	if err != nil {
		t.Fatalf("success command: %v", err)
	}
	if code != 0 || !strings.Contains(out, "hello-verify") {
		t.Fatalf("success = code %d out %q", code, out)
	}

	code, out, err = RunShellCommand(ctx, "", "echo failing; exit 3")
	if err != nil {
		t.Fatalf("failing command returned error instead of exit code: %v", err)
	}
	if code != 3 {
		t.Fatalf("exit code = %d, want 3 (output %q)", code, out)
	}
	if !strings.Contains(out, "failing") {
		t.Fatalf("combined output missing stdout: %q", out)
	}
}

func TestRunShellCommandEmpty(t *testing.T) {
	if _, _, err := RunShellCommand(context.Background(), "", "   "); err == nil {
		t.Fatal("empty command accepted")
	}
}

func TestTailWriterKeepsTail(t *testing.T) {
	w := &tailWriter{limit: 8}
	for _, s := range []string{"aaaa", "bbbb", "cccc"} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(w.buf); got != "bbbbcccc" {
		t.Fatalf("tail = %q", got)
	}
	if _, err := w.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if got := string(w.buf); got != "23456789" {
		t.Fatalf("oversized tail = %q", got)
	}
}
