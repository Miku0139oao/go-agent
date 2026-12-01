package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

func markdownStyles() MarkdownStyles { return DefaultMarkdownStyles(newPalette(true)) }

// renderPlain renders markdown at width and strips ANSI for readable
// assertions.
func renderPlain(text string, width int) string {
	return stripANSI(RenderMarkdown(text, width, markdownStyles()))
}

func plainLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// hasStyleCode reports whether s contains an SGR sequence whose first
// parameter is code ("1" bold, "3" italic, ...). Lipgloss emits attributes
// first, then colors, e.g. "\x1b[1;38;2;…m" for bold text with a foreground.
func hasStyleCode(s, code string) bool {
	for i := 0; i < len(s); {
		rel := strings.Index(s[i:], "\x1b[")
		if rel < 0 {
			return false
		}
		start := i + rel + 2
		end := strings.IndexByte(s[start:], 'm')
		if end < 0 {
			return false
		}
		if first, _, _ := strings.Cut(s[start:start+end], ";"); first == code {
			return true
		}
		i = start + end + 1
	}
	return false
}

func TestRenderMarkdownEmpty(t *testing.T) {
	styles := markdownStyles()
	for _, input := range []string{"", "   ", "\n\n", " \t\n \n"} {
		if got := RenderMarkdown(input, 40, styles); got != "" {
			t.Errorf("RenderMarkdown(%q) = %q, want empty", input, got)
		}
	}
}

func TestRenderMarkdownHeadings(t *testing.T) {
	out := RenderMarkdown("# Title\n\n## Sub\n\n### Deep\n\n#### Detail", 60, markdownStyles())
	plain := stripANSI(out)
	for _, want := range []string{"Title", "Sub", "Deep", "Detail"} {
		if !strings.Contains(plain, want) {
			t.Errorf("heading text %q missing:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "#") {
		t.Errorf("raw heading markers leaked:\n%s", plain)
	}
	if !hasStyleCode(out, "1") {
		t.Errorf("headings should render bold:\n%q", out)
	}
	// Headings are separated from following blocks by a blank line.
	if !strings.Contains(plain, "Title\n\nSub") {
		t.Errorf("headings not separated by a blank line:\n%q", plain)
	}
}

func TestRenderMarkdownParagraphWrapping(t *testing.T) {
	got := renderPlain("one two three four", 10)
	if want := "one two\nthree four"; got != want {
		t.Errorf("wrap = %q, want %q", got, want)
	}

	// Soft line breaks inside a paragraph join with spaces (CommonMark).
	got = renderPlain("line one\nline two", 40)
	if want := "line one line two"; got != want {
		t.Errorf("paragraph join = %q, want %q", got, want)
	}

	// Blocks are separated by exactly one blank line.
	got = renderPlain("alpha\n\nbeta", 40)
	if want := "alpha\n\nbeta"; got != want {
		t.Errorf("block gap = %q, want %q", got, want)
	}
}

func TestRenderMarkdownFencedCode(t *testing.T) {
	md := "```go\nfunc main() {\n\tprintln(\"hi\")\n}\n```"
	plain := renderPlain(md, 40)

	if !strings.Contains(plain, " go ") {
		t.Errorf("language pill missing:\n%s", plain)
	}
	if !strings.Contains(plain, "func main() {") {
		t.Errorf("code missing:\n%s", plain)
	}
	if !strings.Contains(plain, `    println("hi")`) {
		t.Errorf("tab indentation not preserved:\n%q", plain)
	}
	if strings.Contains(plain, "```") {
		t.Errorf("fence markers leaked:\n%s", plain)
	}
	if strings.Contains(plain, "\nfunc") {
		t.Errorf("code lines must be bar-prefixed:\n%q", plain)
	}

	// Inline markup is literal inside fenced code.
	out := RenderMarkdown("```\n**not bold** and `code`\n```", 40, markdownStyles())
	plain = stripANSI(out)
	if !strings.Contains(plain, "**not bold** and `code`") {
		t.Errorf("code content altered:\n%q", plain)
	}
	if hasStyleCode(out, "1") {
		t.Errorf("bold must not apply inside code blocks:\n%q", out)
	}
}

func TestRenderMarkdownUnclosedFenceStreaming(t *testing.T) {
	md := "Here is code:\n\n```python\nprint(1)\nprint(2)"
	plain := renderPlain(md, 40)
	for _, want := range []string{"Here is code:", " python ", "print(1)", "print(2)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("unclosed fence dropped %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "```") {
		t.Errorf("fence marker leaked while streaming:\n%s", plain)
	}

	// Lines present before the closing fence arrives survive once it does.
	open := renderPlain("```go\na := 1\n", 40)
	closed := renderPlain("```go\na := 1\n```\n", 40)
	for _, got := range []string{open, closed} {
		if !strings.Contains(got, "a := 1") {
			t.Errorf("streaming frame lost a code line: %q", got)
		}
	}
}

func TestRenderMarkdownInlineCodeIsLiteral(t *testing.T) {
	out := RenderMarkdown("Use `**not bold**` here", 40, markdownStyles())
	plain := stripANSI(out)
	if want := "Use **not bold** here"; plain != want {
		t.Errorf("inline code = %q, want %q", plain, want)
	}
	if hasStyleCode(out, "1") {
		t.Errorf("markup inside inline code must stay literal:\n%q", out)
	}
	if strings.Contains(out, "`") {
		t.Errorf("backticks leaked:\n%q", plain)
	}
}

func TestRenderMarkdownEmphasis(t *testing.T) {
	out := RenderMarkdown("**bold** and *italic* and _also italic_", 60, markdownStyles())
	plain := stripANSI(out)
	if want := "bold and italic and also italic"; plain != want {
		t.Errorf("emphasis text = %q, want %q", plain, want)
	}
	if !hasStyleCode(out, "1") {
		t.Errorf("bold span not styled:\n%q", out)
	}
	if !hasStyleCode(out, "3") {
		t.Errorf("italic span not styled:\n%q", out)
	}
}

func TestRenderMarkdownSnakeCaseNotItalic(t *testing.T) {
	out := RenderMarkdown("snake_case_var and foo_bar_baz", 60, markdownStyles())
	if plain := stripANSI(out); plain != "snake_case_var and foo_bar_baz" {
		t.Errorf("underscores altered: %q", plain)
	}
	if hasStyleCode(out, "3") {
		t.Errorf("intraword underscores must not italicize:\n%q", out)
	}

	// Standalone underscore emphasis still works.
	out = RenderMarkdown("_yes_", 20, markdownStyles())
	if !hasStyleCode(out, "3") {
		t.Errorf("_yes_ should be italic:\n%q", out)
	}
}

func TestRenderMarkdownLists(t *testing.T) {
	md := "- alpha\n- beta with **bold**\n\n1. one\n2. two"
	plain := renderPlain(md, 60)
	for _, want := range []string{"• alpha", "• beta with bold", "1. one", "2. two"} {
		if !strings.Contains(plain, want) {
			t.Errorf("list output missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "- alpha") {
		t.Errorf("raw bullet marker leaked:\n%s", plain)
	}
	if !strings.Contains(plain, "\n\n1. one") {
		t.Errorf("ordered list should start a new block:\n%q", plain)
	}

	// Nested bullets get an indented glyph.
	plain = renderPlain("- outer\n  - inner", 40)
	if !strings.Contains(plain, "  ◦ inner") {
		t.Errorf("nested bullet missing:\n%q", plain)
	}
}

func TestRenderMarkdownListHangingIndent(t *testing.T) {
	item := "- " + strings.Repeat("word ", 12) + "end"
	plain := renderPlain(item, 20)
	lines := plainLines(plain)
	if len(lines) < 3 {
		t.Fatalf("expected the item to wrap:\n%q", plain)
	}
	if !strings.HasPrefix(lines[0], "• ") {
		t.Errorf("first line = %q, want bullet prefix", lines[0])
	}
	for i, ln := range lines {
		if w := lipgloss.Width(ln); w > 20 {
			t.Errorf("line %d wider than 20 (%d): %q", i, w, ln)
		}
		if i > 0 && !strings.HasPrefix(ln, "  ") {
			t.Errorf("continuation line %d lacks hanging indent: %q", i, ln)
		}
		if i > 0 && strings.HasPrefix(ln, "•") {
			t.Errorf("continuation line %d repeated the bullet: %q", i, ln)
		}
	}
}

func TestRenderMarkdownBlockquote(t *testing.T) {
	out := RenderMarkdown("> quoted **text**\n> second line", 40, markdownStyles())
	plain := stripANSI(out)
	for _, want := range []string{"│ quoted text", "│ second line"} {
		if !strings.Contains(plain, want) {
			t.Errorf("blockquote missing %q:\n%s", want, plain)
		}
	}
	if !hasStyleCode(out, "1") {
		t.Errorf("inline emphasis should apply inside quotes:\n%q", out)
	}

	// Long quotes wrap behind the bar.
	plain = renderPlain("> "+strings.Repeat("zz ", 30), 20)
	for i, ln := range plainLines(plain) {
		if !strings.HasPrefix(ln, "│ ") {
			t.Errorf("quote line %d missing bar: %q", i, ln)
		}
		if w := lipgloss.Width(ln); w > 20 {
			t.Errorf("quote line %d wider than 20 (%d): %q", i, w, ln)
		}
	}
}

func TestRenderMarkdownHorizontalRule(t *testing.T) {
	plain := renderPlain("above\n\n---\n\nbelow", 20)
	rule := strings.Repeat("─", 20)
	if !strings.Contains(plain, rule) {
		t.Errorf("horizontal rule missing:\n%q", plain)
	}
	// *** and ___ are rules too, and not bullet or paragraph text.
	for _, marker := range []string{"***", "___", "- - -"} {
		got := renderPlain(marker, 20)
		if got != rule {
			t.Errorf("%q rendered as %q, want a rule", marker, got)
		}
	}
}

func TestRenderMarkdownLinks(t *testing.T) {
	got := renderPlain("See [docs](https://example.com) now", 80)
	if want := "See docs (https://example.com) now"; got != want {
		t.Errorf("link = %q, want %q", got, want)
	}

	// A link whose label equals its URL renders once.
	got = renderPlain("[https://example.com](https://example.com)", 80)
	if want := "https://example.com"; got != want {
		t.Errorf("self link = %q, want %q", got, want)
	}

	// Links inside emphasis still render their label.
	got = renderPlain("**[api](https://api.dev)**", 80)
	if want := "api (https://api.dev)"; got != want {
		t.Errorf("bold link = %q, want %q", got, want)
	}
}

func TestRenderMarkdownWideRuneWrapping(t *testing.T) {
	text := strings.Repeat("日本語テキスト", 12)
	plain := renderPlain(text, 20)
	lines := plainLines(plain)
	if len(lines) < 2 {
		t.Fatalf("wide text should wrap:\n%q", plain)
	}
	var joined strings.Builder
	for i, ln := range lines {
		if w := lipgloss.Width(ln); w > 20 {
			t.Errorf("line %d wider than 20 (%d): %q", i, w, ln)
		}
		joined.WriteString(ln)
	}
	if joined.String() != text {
		t.Errorf("wide runes lost or reordered during wrap:\n got %q\nwant %q", joined.String(), text)
	}

	// Mixed CJK and ASCII respects the column budget too.
	plain = renderPlain("前缀 "+strings.Repeat("值 ", 20)+"suffix", 16)
	for i, ln := range plainLines(plain) {
		if w := lipgloss.Width(ln); w > 16 {
			t.Errorf("mixed line %d wider than 16 (%d): %q", i, w, ln)
		}
	}
}

func TestRenderMarkdownEdgeWidths(t *testing.T) {
	md := "# Head\n\n```go\nx := 1\n```\n\n- item\n\n> quote\n\n---"
	for _, width := range []int{-5, 0, 1, 4, 7, 8} {
		out := RenderMarkdown(md, width, markdownStyles())
		if out == "" {
			t.Errorf("width %d produced no output", width)
			continue
		}
		for i, ln := range plainLines(stripANSI(out)) {
			if w := lipgloss.Width(ln); w > 8 {
				t.Errorf("width %d: line %d is %d wide: %q", width, i, w, ln)
			}
		}
	}
}

func TestModelAssistantRendersMarkdown(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("hi")}})
	m := NewModel(context.Background(), env.opts)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.Update(agentEventMsg{ev: agent.Event{
		Type: agent.EventTextDelta,
		Text: "## Title\n\n- **item** one\n\n```go\nx := 1\n```",
	}})

	content := stripANSI(m.viewport.GetContent())
	for _, want := range []string{"▎ Title", "• item one", "x := 1", "go"} {
		if !strings.Contains(content, want) {
			t.Errorf("assistant markdown missing %q:\n%s", want, content)
		}
	}
	for _, unwanted := range []string{"##", "**", "```"} {
		if strings.Contains(content, unwanted) {
			t.Errorf("raw markdown %q leaked into the transcript:\n%s", unwanted, content)
		}
	}
}
