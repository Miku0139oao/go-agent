package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestPatchFuzzyCRLFTrailingWhitespace pins the only automatic normalization:
// a CRLF file with trailing whitespace matches an LF old_string without it.
func TestPatchFuzzyCRLFTrailingWhitespace(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "crlf.txt")
	mustWrite(t, path, "alpha\r\nbeta  \r\ngamma\r\n")
	tool := NewPatchFileTool(work)

	out, err := tool.Execute(context.Background(), patchArgsJSON(t, "crlf.txt", "beta\ngamma\n", "BETA\nGAMMA\n", false))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if !strings.Contains(out, "fuzzy match: line-ending/trailing-whitespace") {
		t.Fatalf("output = %q, want the fuzzy marker", out)
	}
	if !strings.Contains(out, "(1 replacement(s)") {
		t.Fatalf("output = %q, want one replacement", out)
	}
	// new_string is inserted verbatim; the file's own terminators outside the
	// matched span are untouched.
	if got, want := mustRead(t, path), "alpha\r\nBETA\nGAMMA\n"; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

// TestPatchFuzzyIndentationNotApplied pins the deliberate limit: leading
// indentation differences are NOT normalized, because applying such a patch
// would silently rewrite the block's indentation.
func TestPatchFuzzyIndentationNotApplied(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "indent.go")
	mustWrite(t, path, "package p\n\nfunc f() {\n\treturn x\n}\n")
	tool := NewPatchFileTool(work)

	_, err := tool.Execute(context.Background(), patchArgsJSON(t, "indent.go", "    return x\n", "    return y\n", false))
	if err == nil {
		t.Fatal("indentation-only difference was fuzzy matched")
	}
	if !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "line-ending/trailing-whitespace normalization") {
		t.Fatalf("error = %q, want the not-found text naming the attempted normalization", err)
	}
	if got := mustRead(t, path); !strings.Contains(got, "\treturn x") {
		t.Fatalf("file changed despite the failed patch: %q", got)
	}
}

func TestPatchFuzzyAmbiguousRefused(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "dup.txt")
	original := "x  \r\ny\r\n---\r\nx\r\ny\r\n"
	mustWrite(t, path, original)
	tool := NewPatchFileTool(work)

	_, err := tool.Execute(context.Background(), patchArgsJSON(t, "dup.txt", "x\ny", "z", false))
	if err == nil || !strings.Contains(err.Error(), "matched 2 times") || !strings.Contains(err.Error(), "line-ending/trailing-whitespace") {
		t.Fatalf("error = %v, want the ambiguity refusal", err)
	}
	if got := mustRead(t, path); got != original {
		t.Fatalf("file changed despite ambiguity: %q", got)
	}
}

func TestPatchFuzzyReplaceAllRefusedWhenAmbiguous(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "dup.txt")
	original := "x  \r\ny\r\n---\r\nx\r\ny\r\n"
	mustWrite(t, path, original)
	tool := NewPatchFileTool(work)

	// replace_all never widens fuzzy matching: several candidates stay refused.
	if _, err := tool.Execute(context.Background(), patchArgsJSON(t, "dup.txt", "x\ny", "z", true)); err == nil || !strings.Contains(err.Error(), "matched 2 times") {
		t.Fatalf("error = %v, want the ambiguity refusal", err)
	}
	if got := mustRead(t, path); got != original {
		t.Fatalf("file changed despite ambiguity: %q", got)
	}
}

func TestPatchFuzzySingleCandidateAppliesOnceEvenWithReplaceAll(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "one.txt")
	mustWrite(t, path, "one   \r\ntwo\r\n")
	tool := NewPatchFileTool(work)

	out, err := tool.Execute(context.Background(), patchArgsJSON(t, "one.txt", "one\ntwo", "1\n2", true))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if !strings.Contains(out, "fuzzy match") {
		t.Fatalf("output = %q, want the fuzzy marker", out)
	}
	if got, want := mustRead(t, path), "1\n2\r\n"; got != want {
		t.Fatalf("content = %q, want %q (single fuzzy application)", got, want)
	}
}

func TestPatchFuzzyNotFoundMentionsAttempt(t *testing.T) {
	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "a.txt"), "hello\n")
	tool := NewPatchFileTool(work)
	_, err := tool.Execute(context.Background(), patchArgsJSON(t, "a.txt", "goodbye", "hi", false))
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "line-ending/trailing-whitespace normalization") {
		t.Fatalf("error = %v, want the not-found text naming the attempted normalization", err)
	}
}

func TestPatchExactMatchStillWins(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "exact.txt")
	mustWrite(t, path, "abc\n")
	tool := NewPatchFileTool(work)

	out, err := tool.Execute(context.Background(), patchArgsJSON(t, "exact.txt", "abc", "xyz", false))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if strings.Contains(out, "fuzzy match") || !strings.Contains(out, "(1 replacement(s))") {
		t.Fatalf("exact match output = %q, want the unchanged format", out)
	}
	// The pre-existing exact-match ambiguity error text is unchanged.
	mustWrite(t, filepath.Join(work, "dup.txt"), "ab ab\n")
	if _, err := tool.Execute(context.Background(), patchArgsJSON(t, "dup.txt", "ab", "cd", false)); err == nil || !strings.Contains(err.Error(), "matched 2 times") || !strings.Contains(err.Error(), "replace_all") {
		t.Fatalf("error = %v, want the unchanged exact ambiguity error", err)
	}
}

func TestPatchFuzzyStillCheckpointsAndConfined(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()
	path := filepath.Join(work, "f.txt")
	mustWrite(t, path, "value  \r\n")
	checkpointed := false
	ctx := WithCheckpointHook(context.Background(), func(p string) error {
		checkpointed = true
		if p != path {
			t.Fatalf("checkpoint path = %q, want %q", p, path)
		}
		return nil
	})
	tool := NewPatchFileTool(work)
	if _, err := tool.Execute(ctx, patchArgsJSON(t, "f.txt", "value", "new", false)); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if !checkpointed {
		t.Fatal("fuzzy patch skipped the checkpoint hook")
	}

	// The confined tool still rejects absolute and escaping paths, fuzzy
	// old_string or not.
	confined := NewPatchFileTool(work).WithConfinedWorkDir(work)
	abs := filepath.Join(other, "outside.txt")
	mustWrite(t, abs, "value  \r\n")
	if _, err := confined.Execute(context.Background(), patchArgsJSON(t, abs, "value", "new", false)); err == nil {
		t.Fatal("confined fuzzy patch accepted an absolute path")
	}
}
