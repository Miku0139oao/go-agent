package tui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// ---------------------------------------------------------------------------
// parser
// ---------------------------------------------------------------------------

func TestParseContextRefs(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		want   []contextRef
		absent bool
	}{
		{
			name:  "single file",
			input: "explain @internal/agent/loop.go please",
			want:  []contextRef{{Raw: "@internal/agent/loop.go", Path: "internal/agent/loop.go", Kind: refFile, Start: 8, End: 31}},
		},
		{
			name:  "multiple refs",
			input: "@a.go and @b.go",
			want: []contextRef{
				{Raw: "@a.go", Path: "a.go", Kind: refFile, Start: 0, End: 5},
				{Raw: "@b.go", Path: "b.go", Kind: refFile, Start: 10, End: 15},
			},
		},
		{
			name:  "trailing slash dir",
			input: "@docs/ then",
			want:  []contextRef{{Raw: "@docs/", Path: "docs/", Kind: refDir, Start: 0, End: 6}},
		},
		{
			name:  "dir without slash is provisional file",
			input: "@docs here",
			want:  []contextRef{{Raw: "@docs", Path: "docs", Kind: refFile, Start: 0, End: 5}},
		},
		{
			name:  "diff lowercase",
			input: "@diff what changed",
			want:  []contextRef{{Raw: "@diff", Path: "diff", Kind: refDiff, Start: 0, End: 5}},
		},
		{
			name:  "diff uppercase",
			input: "@DIFF",
			want:  []contextRef{{Raw: "@DIFF", Path: "diff", Kind: refDiff, Start: 0, End: 5}},
		},
		{
			name:  "quoted with space",
			input: `read @"my file.txt" now`,
			want:  []contextRef{{Raw: `@"my file.txt"`, Path: "my file.txt", Kind: refFile, Start: 5, End: 19, Quoted: true}},
		},
		{
			name:  "quoted escape",
			input: `@"a\"b.txt"`,
			want:  []contextRef{{Raw: `@"a\"b.txt"`, Path: `a"b.txt`, Kind: refFile, Start: 0, End: 11, Quoted: true}},
		},
		{
			name:   "email is not a ref",
			input:  "mail me at foo@bar.com",
			absent: true,
		},
		{
			name:   "bare at",
			input:  "@ please",
			absent: true,
		},
		{
			name:   "unclosed quote",
			input:  `@"never closed`,
			absent: true,
		},
		{
			name:  "only whitespace before at",
			input: "hi\n@x.go\tthere",
			want:  []contextRef{{Raw: "@x.go", Path: "x.go", Kind: refFile, Start: 3, End: 8}},
		},
		{
			name:  "unicode path",
			input: "@文件/說明.md ok",
			want:  []contextRef{{Raw: "@文件/說明.md", Path: "文件/說明.md", Kind: refFile, Start: 0, End: len("@文件/說明.md")}},
		},
		{
			name:  "duplicate refs both reported",
			input: "@a.go @a.go",
			want: []contextRef{
				{Raw: "@a.go", Path: "a.go", Kind: refFile, Start: 0, End: 5},
				{Raw: "@a.go", Path: "a.go", Kind: refFile, Start: 6, End: 11},
			},
		},
		{
			name:  "at inside token is path text",
			input: "@nope@x",
			want:  []contextRef{{Raw: "@nope@x", Path: "nope@x", Kind: refFile, Start: 0, End: 7}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseContextRefs(tc.input)
			if tc.absent {
				if len(got) != 0 {
					t.Fatalf("expected no refs, got %+v", got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("refs = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("ref[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
			// Offsets must slice back to Raw.
			for _, ref := range got {
				if tc.input[ref.Start:ref.End] != ref.Raw {
					t.Fatalf("offsets [%d:%d] = %q, want %q", ref.Start, ref.End, tc.input[ref.Start:ref.End], ref.Raw)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// expander helpers
// ---------------------------------------------------------------------------

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func newTestExpander(t *testing.T, dir string) *refExpander {
	t.Helper()
	e := newRefExpander(dir)
	e.diff = func(context.Context, string) (string, error) { return "", nil }
	return e
}

func hasNotice(notices []string, substr string) bool {
	for _, n := range notices {
		if strings.Contains(n, substr) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// expander: files
// ---------------------------------------------------------------------------

func TestExpandContextRefsFiles(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "alpha content")
	writeTestFile(t, dir, "b.txt", "beta content")

	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "look at @a.txt and @b.txt")

	if !strings.HasPrefix(exp.Prompt, "look at @a.txt and @b.txt") {
		t.Fatalf("prompt must keep the original text first:\n%s", exp.Prompt)
	}
	if !strings.Contains(exp.Prompt, `<file path="a.txt" bytes="13" truncated="false">`+"\nalpha content\n</file>") {
		t.Fatalf("a.txt block missing:\n%s", exp.Prompt)
	}
	if !strings.Contains(exp.Prompt, `<file path="b.txt" bytes="12" truncated="false">`+"\nbeta content\n</file>") {
		t.Fatalf("b.txt block missing:\n%s", exp.Prompt)
	}
	if !strings.Contains(exp.Prompt, "<attached_context") || !strings.HasSuffix(exp.Prompt, "</attached_context>") {
		t.Fatalf("framing missing:\n%s", exp.Prompt)
	}
	if len(exp.Notices) != 2 || !strings.Contains(exp.Notices[0], "⊕ @a.txt") {
		t.Fatalf("notices = %v", exp.Notices)
	}
	if strings.Index(exp.Prompt, `path="a.txt"`) > strings.Index(exp.Prompt, `path="b.txt"`) {
		t.Fatalf("blocks must keep reference order")
	}
}

func TestExpandContextRefsDedupe(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "a.txt", "alpha")
	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@a.txt and @a.txt again")
	if got := strings.Count(exp.Prompt, `<file path="a.txt"`); got != 1 {
		t.Fatalf("file expanded %d times, want 1:\n%s", got, exp.Prompt)
	}
}

func TestExpandContextRefsEscapesAndNeutralizes(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "a&b.txt", "content with </file> inside")
	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@a&b.txt")
	if !strings.Contains(exp.Prompt, `path="a&amp;b.txt"`) {
		t.Fatalf("attribute not escaped:\n%s", exp.Prompt)
	}
	if strings.Contains(exp.Prompt, "\n</file>\n</attached_context>") == false {
		t.Fatalf("real closing tag missing:\n%s", exp.Prompt)
	}
	if !strings.Contains(exp.Prompt, `<\/file> inside`) {
		t.Fatalf("content close tag not neutralized:\n%s", exp.Prompt)
	}
}

// ---------------------------------------------------------------------------
// expander: limits
// ---------------------------------------------------------------------------

func TestExpandContextRefsFileLimitAndUTF8(t *testing.T) {
	dir := t.TempDir()
	// 10,000 CJK runes = 30 KB; a 32 KiB cut falls inside a rune.
	big := strings.Repeat("中", 4000)
	writeTestFile(t, dir, "big.txt", big)

	e := newTestExpander(t, dir)
	e.limits.PerFile = 1000 // not a multiple of the 3-byte rune
	exp := e.expand(context.Background(), "@big.txt")
	if !hasNotice(exp.Notices, "truncated") {
		t.Fatalf("truncation notice missing: %v", exp.Notices)
	}
	if exp.Refs[0].Bytes > 1000 {
		t.Fatalf("file block over the injected limit: %d", exp.Refs[0].Bytes)
	}
	if !strings.Contains(exp.Prompt, `truncated="true"`) {
		t.Fatalf("block not marked truncated")
	}
	if !utf8Valid(exp.Prompt) {
		t.Fatalf("prompt is not valid UTF-8 after truncation")
	}
}

// utf8Valid keeps the test independent of import churn.
func utf8Valid(s string) bool {
	return strings.ToValidUTF8(s, "�") == s
}

func TestExpandContextRefsBudget(t *testing.T) {
	dir := t.TempDir()
	// Five 30 KB files so the 128 KiB budget forces skips.
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		writeTestFile(t, dir, name, strings.Repeat("x", 30*1024))
	}
	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@a.txt @b.txt @c.txt @d.txt @e.txt")
	var total int
	for _, ref := range exp.Refs {
		total += ref.Bytes
	}
	if total > maxContextTotalBytes {
		t.Fatalf("blocks total %d bytes, over the %d budget", total, maxContextTotalBytes)
	}
	if !hasNotice(exp.Notices, "budget") && !hasNotice(exp.Notices, "truncated") {
		t.Fatalf("budget/truncation notice missing: %v", exp.Notices)
	}
}

func TestExpandContextRefsRedactorThenTruncate(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "secret.txt", strings.Repeat("sk-abc ", 6000)) // ~42 KB
	e := newTestExpander(t, dir)
	// A redactor that lengthens content must not break the cap.
	e.redact = func(s string) string {
		return strings.ReplaceAll(s, "sk-abc", "[REDACTED-SECRET]")
	}
	exp := e.expand(context.Background(), "@secret.txt")
	if len(exp.Refs) != 1 {
		t.Fatalf("refs = %+v", exp.Refs)
	}
	if exp.Refs[0].Bytes > maxContextFileBytes {
		t.Fatalf("redaction-then-truncate violated the per-file cap: %d", exp.Refs[0].Bytes)
	}
	if len(exp.Prompt) > maxContextTotalBytes+len("@secret.txt")+512 {
		t.Fatalf("prompt over the total budget: %d", len(exp.Prompt))
	}
}

// ---------------------------------------------------------------------------
// expander: rejections
// ---------------------------------------------------------------------------

func TestExpandContextRefsRejections(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "bin.dat", "abc\x00def")
	writeTestFile(t, dir, "plain.txt", "hi")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	e := newTestExpander(t, dir)
	ctx := context.Background()

	cases := []struct {
		name   string
		msg    string
		notice string
	}{
		{"missing", "@nope.txt", "no such file"},
		{"binary", "@bin.dat", "binary file skipped"},
		{"escape", "@../outside.txt", "outside the workspace"},
		{"absolute", "@" + filepath.ToSlash(filepath.Join(dir, "plain.txt")), "outside the workspace"},
		{"dir as file", "@sub/", ""}, // trailing slash means dir, so this succeeds
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp := e.expand(ctx, tc.msg+" please")
			if tc.notice == "" {
				if len(exp.Notices) == 0 || !strings.Contains(exp.Notices[0], "⊕") {
					t.Fatalf("expected success notice, got %v", exp.Notices)
				}
				return
			}
			if !hasNotice(exp.Notices, tc.notice) {
				t.Fatalf("notices = %v, want %q", exp.Notices, tc.notice)
			}
			if !strings.HasPrefix(exp.Prompt, tc.msg+" please") {
				t.Fatalf("original text must be preserved: %q", exp.Prompt)
			}
		})
	}

	// A directory referenced as a file is reported, not read.
	exp := e.expand(ctx, "@sub file")
	if !hasNotice(exp.Notices, "not a directory") && !hasNotice(exp.Notices, "⊕") {
		t.Fatalf("unexpected notices for bare dir: %v", exp.Notices)
	}
}

func TestExpandContextRefsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on Windows")
	}
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@link.txt")
	if strings.Contains(exp.Prompt, "top secret") {
		t.Fatalf("symlink escaped the workspace:\n%s", exp.Prompt)
	}
	if !hasNotice(exp.Notices, "outside the workspace") && !hasNotice(exp.Notices, "no such file") {
		t.Fatalf("notices = %v", exp.Notices)
	}
}

// ---------------------------------------------------------------------------
// expander: directories
// ---------------------------------------------------------------------------

func TestExpandContextRefsDirectory(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "docs/b.md", "b")
	writeTestFile(t, dir, "docs/A.md", "a")
	writeTestFile(t, dir, "docs/.git/config", "ignored")
	writeTestFile(t, dir, "docs/sub/c.txt", "c")

	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@docs/")
	if !strings.Contains(exp.Prompt, `<dir path="docs" entries="4" truncated="false">`) && !strings.Contains(exp.Prompt, `<dir path="docs" entries="3" truncated="false">`) {
		t.Fatalf("dir block header missing:\n%s", exp.Prompt)
	}
	idxA := strings.Index(exp.Prompt, "- A.md")
	idxB := strings.Index(exp.Prompt, "- b.md")
	idxSub := strings.Index(exp.Prompt, "- sub/")
	if idxA < 0 || idxB < 0 || idxSub < 0 {
		t.Fatalf("dir listing missing entries:\n%s", exp.Prompt)
	}
	if !(idxA < idxB && idxB < idxSub) {
		t.Fatalf("entries not sorted case-insensitively:\n%s", exp.Prompt)
	}
	if strings.Contains(exp.Prompt, ".git") {
		t.Fatalf(".git must be skipped:\n%s", exp.Prompt)
	}
}

func TestExpandContextRefsDirectoryCaps(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "many")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxContextDirEntries+5; i++ {
		name := filepath.Join(sub, strings.Repeat("f", 1)+string(rune('a'+i%26))+strings.Repeat("0", 3)+string(rune('0'+i/26)))
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := newTestExpander(t, dir)
	exp := e.expand(context.Background(), "@many/")
	if !hasNotice(exp.Notices, "truncated") {
		t.Fatalf("expected a truncation notice: %v", exp.Notices)
	}
	if strings.Count(exp.Prompt, "- ") > maxContextDirEntries+1 {
		t.Fatalf("listing exceeded the entry cap")
	}
}

// ---------------------------------------------------------------------------
// expander: diff
// ---------------------------------------------------------------------------

func TestExpandContextRefsDiff(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	t.Run("content", func(t *testing.T) {
		e := newTestExpander(t, dir)
		e.diff = func(_ context.Context, wd string) (string, error) {
			if wd != dir {
				t.Fatalf("diff workdir = %q", wd)
			}
			return "diff --git a/x b/x\n+hello", nil
		}
		exp := e.expand(ctx, "@diff explain")
		if !strings.Contains(exp.Prompt, `<diff command="git diff HEAD"`) || !strings.Contains(exp.Prompt, "+hello") {
			t.Fatalf("diff block missing:\n%s", exp.Prompt)
		}
	})

	t.Run("empty", func(t *testing.T) {
		e := newTestExpander(t, dir)
		e.diff = func(context.Context, string) (string, error) { return "  \n", nil }
		exp := e.expand(ctx, "@diff")
		if strings.Contains(exp.Prompt, "<diff") {
			t.Fatalf("empty diff must not add a block:\n%s", exp.Prompt)
		}
		if exp.Prompt != "@diff" {
			t.Fatalf("prompt changed with no block: %q", exp.Prompt)
		}
	})

	t.Run("error", func(t *testing.T) {
		e := newTestExpander(t, dir)
		e.diff = func(context.Context, string) (string, error) { return "", errors.New("not a git repository") }
		exp := e.expand(ctx, "@diff")
		if !hasNotice(exp.Notices, "git diff unavailable") {
			t.Fatalf("notices = %v", exp.Notices)
		}
		if exp.Prompt != "@diff" {
			t.Fatalf("prompt changed on error: %q", exp.Prompt)
		}
	})

	t.Run("oversized", func(t *testing.T) {
		e := newTestExpander(t, dir)
		e.diff = func(context.Context, string) (string, error) {
			return strings.Repeat("y", maxContextFileBytes*2), nil
		}
		exp := e.expand(ctx, "@diff")
		if !hasNotice(exp.Notices, "truncated") {
			t.Fatalf("notices = %v", exp.Notices)
		}
		if exp.Refs[0].Bytes > maxContextFileBytes {
			t.Fatalf("diff block over cap: %d", exp.Refs[0].Bytes)
		}
	})

	t.Run("invalid utf8", func(t *testing.T) {
		e := newTestExpander(t, dir)
		e.diff = func(context.Context, string) (string, error) { return "ok\xff\xfe", nil }
		exp := e.expand(ctx, "@diff")
		if !utf8Valid(exp.Prompt) {
			t.Fatalf("prompt not valid UTF-8")
		}
	})
}

func TestExpandContextRefsNoRefs(t *testing.T) {
	e := newTestExpander(t, t.TempDir())
	exp := e.expand(context.Background(), "nothing to expand here")
	if exp.Prompt != "nothing to expand here" || exp.Notices != nil {
		t.Fatalf("expansion = %+v", exp)
	}
}

func TestExpandContextRefsNoWorkDir(t *testing.T) {
	e := newTestExpander(t, "")
	exp := e.expand(context.Background(), "@a.txt")
	if !hasNotice(exp.Notices, "no workspace directory") {
		t.Fatalf("notices = %v", exp.Notices)
	}
	if exp.Prompt != "@a.txt" {
		t.Fatalf("prompt changed: %q", exp.Prompt)
	}
}

// ---------------------------------------------------------------------------
// completion
// ---------------------------------------------------------------------------

func TestBuildRefIndexAndMatch(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "src/main.go", "package main")
	writeTestFile(t, dir, "src/util/helper.go", "package util")
	writeTestFile(t, dir, "README.md", "# hi")
	writeTestFile(t, dir, "node_modules/pkg/index.js", "ignored")
	writeTestFile(t, dir, ".git/config", "ignored")
	if runtime.GOOS != "windows" {
		writeTestFile(t, dir, `bad"name.txt`, "ignored")
	}

	idx := buildRefIndex(dir, 0)
	if idx.truncated {
		t.Fatal("index unexpectedly truncated")
	}
	paths := make(map[string]bool)
	for _, c := range idx.candidates {
		paths[c.Path] = true
		if strings.Contains(c.Path, "node_modules") || strings.Contains(c.Path, ".git") || strings.Contains(c.Path, `"`) {
			t.Fatalf("ignored candidate leaked: %q", c.Path)
		}
	}
	for _, want := range []string{"src/", "src/main.go", "src/util/", "src/util/helper.go", "README.md"} {
		if !paths[want] {
			t.Fatalf("candidate %q missing from %v", want, paths)
		}
	}

	diffFirst := idx.match("diff", 10)
	if len(diffFirst) == 0 || diffFirst[0].Path != "diff" {
		t.Fatalf("diff candidate must rank first: %+v", diffFirst)
	}

	prefix := idx.match("src/ma", 10)
	if len(prefix) == 0 || prefix[0].Path != "src/main.go" {
		t.Fatalf("prefix match = %+v", prefix)
	}

	base := idx.match("helper", 10)
	if len(base) == 0 || base[0].Path != "src/util/helper.go" {
		t.Fatalf("basename match = %+v", base)
	}

	sub := idx.match("util", 10)
	if len(sub) == 0 || sub[0].Path != "src/util/" {
		t.Fatalf("segment match = %+v", sub)
	}

	if got := idx.match("", 200); len(got) == 0 || len(got) > maxRefCandidates {
		t.Fatalf("empty query returned %d candidates", len(got))
	}
	limited := idx.match("", 3)
	if len(limited) != 3 {
		t.Fatalf("limit ignored: %d", len(limited))
	}
}

func TestBuildRefIndexTruncated(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 8; i++ {
		writeTestFile(t, dir, "f"+string(rune('a'+i))+".txt", "x")
	}
	idx := buildRefIndex(dir, 4)
	if !idx.truncated {
		t.Fatal("expected truncated index")
	}
	if len(idx.candidates) > 4 {
		t.Fatalf("walk produced %d candidates, cap 4", len(idx.candidates))
	}
}

func TestCompletionToken(t *testing.T) {
	cases := []struct {
		value  string
		start  int
		query  string
		quoted bool
		ok     bool
	}{
		{"@", 0, "", false, true},
		{"hello @sr", 6, "sr", false, true},
		{"hello @src/ma", 6, "src/ma", false, true},
		{`@"my fi`, 0, "my fi", true, true},
		{`@"my file.txt"`, 0, "my file.txt", true, true},
		{"@a @b", 3, "b", false, true},
		{"hello ", 0, "", false, false},
		{"hi", 0, "", false, false},
		{"foo@bar.com", 0, "", false, false},
		{"@a b", 0, "", false, false},
		{`@"closed" junk`, 0, "", false, false},
	}
	for _, tc := range cases {
		start, query, quoted, ok := completionToken(tc.value)
		if ok != tc.ok || (ok && (start != tc.start || query != tc.query || quoted != tc.quoted)) {
			t.Errorf("completionToken(%q) = (%d, %q, %v, %v), want (%d, %q, %v, %v)",
				tc.value, start, query, quoted, ok, tc.start, tc.query, tc.quoted, tc.ok)
		}
	}
}

func TestRefInsertion(t *testing.T) {
	if got := formatRefToken(refCandidate{Path: "src/main.go"}); got != "@src/main.go" {
		t.Fatalf("file token = %q", got)
	}
	if got := formatRefToken(refCandidate{Path: "docs/", IsDir: true}); got != "@docs/" {
		t.Fatalf("dir token = %q", got)
	}
	if got := formatRefToken(refCandidate{Path: "my file.txt"}); got != `@"my file.txt"` {
		t.Fatalf("quoted token = %q", got)
	}
	if got := formatRefToken(refCandidate{Path: `a"b.txt`}); got != `@"a\"b.txt"` {
		t.Fatalf("escaped token = %q", got)
	}
}

// ---------------------------------------------------------------------------
// TUI integration
// ---------------------------------------------------------------------------

// runRefIndexCmd executes a command and feeds any refIndexMsg it produces back
// into Update, following tea.BatchMsg fan-out.
func runRefIndexCmd(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	deadline := time.Now().Add(3 * time.Second)
	var pump func(tea.Cmd)
	pump = func(c tea.Cmd) {
		if c == nil || time.Now().After(deadline) {
			return
		}
		msg := c()
		switch v := msg.(type) {
		case tea.BatchMsg:
			for _, sub := range v {
				pump(sub)
			}
		case refIndexMsg:
			m.Update(v)
		}
	}
	pump(cmd)
}

func TestModelContextRefCompletion(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	writeTestFile(t, env.workDir, "notes/one.txt", "1")
	writeTestFile(t, env.workDir, "notes/two.txt", "2")

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	for _, r := range "read @notes" {
		_, cmd := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		runRefIndexCmd(t, m, cmd)
	}

	hints := m.refHints
	if len(hints) == 0 || hints[0].Path != "notes/" {
		t.Fatalf("hints = %+v", hints)
	}
	if hint := viewContent(m); !strings.Contains(hint, "@notes/") || !strings.Contains(hint, "Enter:select") {
		t.Fatalf("completion popup missing candidates:\n%s", hint)
	}

	_, _ = m.Update(keyPress("tab"))
	if got := m.input.Value(); got != "read @notes/ " {
		t.Fatalf("after first tab = %q", got)
	}
	if m.menu != nil {
		t.Fatalf("accepting a directory outside dir mode must dismiss the menu")
	}

	// Drill down: a query ending with '/' keeps the menu open on the children.
	m.input.SetValue("read @notes/")
	runRefIndexCmd(t, m, m.refreshContextCompletion())
	m.refreshMenu()
	if m.menu == nil || m.menu.kind != menuAt {
		t.Fatalf("dir-mode query did not open the reference menu")
	}
	_, _ = m.Update(keyPress("tab"))
	got := strings.TrimSpace(m.input.Value())
	if got != "read @notes/one.txt" && got != "read @notes/two.txt" {
		t.Fatalf("after drill-down tab = %q", got)
	}
}

func TestModelSubmitExpandsContextRefs(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("summarised"),
	}})
	writeTestFile(t, env.workDir, "notes.txt", "remember the milk")

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.SetValue("explain @notes.txt")
	if cmd := m.submit(); cmd == nil {
		t.Fatal("submit returned no command")
	}
	drainTurn(t, m)

	msgs, err := env.store.GetActiveMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var user string
	for _, msg := range msgs {
		if msg.Role == "user" {
			user = msg.Content
			break
		}
	}
	if !strings.Contains(user, `<file path="notes.txt"`) || !strings.Contains(user, "remember the milk") {
		t.Fatalf("persisted message lacks the expansion:\n%s", user)
	}

	// The transcript keeps showing the original text, plus the ⊕ notice.
	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "explain @notes.txt") {
		t.Fatalf("transcript lost the original prompt:\n%s", content)
	}
	if !strings.Contains(content, "⊕ @notes.txt") {
		t.Fatalf("transcript missing the expansion notice:\n%s", content)
	}
}

func TestModelSubmitReportsMissingRef(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("ok"),
	}})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.SetValue("@missing.txt hi")
	m.submit()
	drainTurn(t, m)

	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "no such file") {
		t.Fatalf("missing-ref notice absent:\n%s", content)
	}
	msgs, err := env.store.GetActiveMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var user string
	for _, msg := range msgs {
		if msg.Role == "user" {
			user = msg.Content
			break
		}
	}
	if !strings.Contains(user, "@missing.txt") || strings.Contains(user, "<attached_context") {
		t.Fatalf("persisted message should keep the raw token and add no block:\n%s", user)
	}
}

func TestModelSteerExpandsContextRefs(t *testing.T) {
	provider := newSlowProvider()
	env := newTestEnv(t, provider)
	writeTestFile(t, env.workDir, "notes.txt", "steer context")

	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.input.SetValue("first turn")
	if cmd := m.submit(); cmd == nil {
		t.Fatal("submit returned no command")
	}
	select {
	case <-provider.started:
	case <-time.After(3 * time.Second):
		t.Fatal("turn never started")
	}

	m.input.SetValue("@notes.txt focus on the budget")
	if cmd := m.submit(); cmd != nil {
		// Redirect returns nil by contract; a command would mean the message
		// was treated as a new turn.
		t.Fatal("redirect path returned a command")
	}
	// The redirect cancels the in-flight model request and the running turn
	// delivers the guidance immediately, so the queue drains.
	waitPendingSteer(t, m.sess.Runner, 0)
	content := stripANSI(m.viewport.GetContent())
	if !strings.Contains(content, "⊕ @notes.txt") {
		t.Fatalf("redirect expansion notice absent:\n%s", content)
	}

	m.interrupt()
	drainTurn(t, m)
}

// ---------------------------------------------------------------------------
// plain REPL
// ---------------------------------------------------------------------------

func TestRunPlainREPLExpandsContextRefs(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("done"),
	}})
	writeTestFile(t, env.workDir, "notes.txt", "remember the milk")

	var out, errOut bytes.Buffer
	script := "@notes.txt summarise\n/quit\n"
	if err := RunPlainREPL(context.Background(), env.opts, strings.NewReader(script), &out, &errOut); err != nil {
		t.Fatalf("RunPlainREPL: %v", err)
	}
	if !strings.Contains(errOut.String(), "⊕ @notes.txt") {
		t.Fatalf("stderr missing the expansion notice: %q", errOut.String())
	}

	msgs, err := env.store.GetActiveMessages(context.Background(), env.opts.Runner.SessionID())
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	var user string
	for _, msg := range msgs {
		if msg.Role == "user" {
			user = msg.Content
			break
		}
	}
	if !strings.Contains(user, `<file path="notes.txt"`) || !strings.Contains(user, "remember the milk") {
		t.Fatalf("persisted user message lacks the expansion:\n%s", user)
	}
	if !strings.HasPrefix(user, "@notes.txt summarise") {
		t.Fatalf("persisted message must keep the original text first:\n%s", user)
	}
}
