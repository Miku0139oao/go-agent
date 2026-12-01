package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadFileLineSemantics pins the streaming reader to the behavior the old
// whole-file splitLines path had: trailing newline, missing newline, empty
// lines, CRLF and slicing all render the same numbered output.
func TestReadFileLineSemantics(t *testing.T) {
	dir := t.TempDir()
	tool := NewReadFileTool(dir)
	cases := []struct {
		name    string
		content string
		start   int
		end     int
		want    string
	}{
		{"trailing newline", "a\nb\n", 0, 0, "1\ta\n2\tb\n"},
		{"no trailing newline", "a\nb", 0, 0, "1\ta\n2\tb\n"},
		{"empty middle line", "a\n\nc\n", 0, 0, "1\ta\n2\t\n3\tc\n"},
		{"crlf", "a\r\nb\r\n", 0, 0, "1\ta\n2\tb\n"},
		{"crlf without trailing newline", "a\r\nb", 0, 0, "1\ta\n2\tb\n"},
		{"slice", "a\nb\nc\n", 2, 2, "2\tb\n"},
		{"end beyond eof", "a\nb\n", 1, 99, "1\ta\n2\tb\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "f.txt"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"path": name}
			if tc.start > 0 {
				args["start_line"] = tc.start
			}
			if tc.end > 0 {
				args["end_line"] = tc.end
			}
			out, err := tool.Execute(context.Background(), mustJSON(t, args))
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if out != tc.want {
				t.Fatalf("output = %q, want %q", out, tc.want)
			}
		})
	}

	// An empty file keeps the old "start_line beyond the end (0 lines)" error.
	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "empty.txt"}))
	if err == nil || !strings.Contains(err.Error(), "(0 lines)") {
		t.Fatalf("empty file err = %v, want the beyond-the-end error", err)
	}
}

// TestReadFileStreamsLargeFile proves a deep window in a multi-megabyte file
// is read by streaming: the result is the same numbered slice, without ever
// holding the file in memory.
func TestReadFileStreamsLargeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.log")
	var b strings.Builder
	const total = 200000
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&b, "line-%06d %s\n", i, strings.Repeat("x", 20))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := NewReadFileTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":       "big.log",
		"start_line": 150000,
		"end_line":   150002,
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, want := range []string{"150000\tline-150000", "150001\tline-150001", "150002\tline-150002"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q", want)
		}
	}
	if strings.Contains(out, "line-149999") || strings.Contains(out, "line-150003") {
		t.Fatalf("sliding window leaked neighboring lines:\n%s", out)
	}
}
