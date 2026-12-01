package toolfmt

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestSanitizeStripsEscapesAndControls(t *testing.T) {
	cases := map[string]string{
		"plain":                      "plain",
		"a\tb\nc":                    "a b c",
		"\x1b[31mred\x1b[0m":         "red",
		"bell\x07here":               "bell here",
		"c1\u009b31m x":              "c1 31m x",
		"  collapse   me  ":          "collapse me",
		"quote \" stays":             "quote \" stays",
		"multi\r\nline\rprogress":    "multi line progress",
		"unicode 中文 ok":              "unicode 中文 ok",
		"ansi \x1b]8;;http://x\x07y": "ansi y",
	}
	for in, want := range cases {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if strings.ContainsRune(Sanitize("\x1b[0m\x07"), '\x1b') {
		t.Fatal("escape survived sanitization")
	}
}

func TestCanonicalArgs(t *testing.T) {
	got := CanonicalArgs("{\n  \"query\": \"<b>&\",\n  \"n\": 1\n}")
	if want := `{"query":"<b>&","n":1}`; got != want {
		t.Fatalf("CanonicalArgs = %q, want %q", got, want)
	}
	if strings.Contains(got, "\\u003c") || strings.Contains(got, "\\u0026") {
		t.Fatalf("CanonicalArgs HTML-escaped the payload: %q", got)
	}
	if got := CanonicalArgs("  "); got != "{}" {
		t.Fatalf("empty args = %q, want {}", got)
	}
	broken := `{"command": "go test ./..."`
	if got := CanonicalArgs(broken); got != broken {
		t.Fatalf("invalid args changed: %q", got)
	}
}

func TestSummariesPerTool(t *testing.T) {
	cases := []struct {
		name string
		args string
		want string
		kind Kind
	}{
		{"terminal", `{"command":"echo hi"}`, "$ echo hi", Text},
		{"terminal", `{"command":"line1\nline2\nline3"}`, "$ line1 (+2 more lines)", Text},
		{"run_go", `{"code":"package main\n\n// comment\nimport (\n\t\"fmt\"\n)\n\nfunc main(){fmt.Println(1)}","args":["-x","y"]}`, "func main(){fmt.Println(1)} -x y", Text},
		{"read_file", `{"path":"a/b.go"}`, "a/b.go", Path},
		{"read_file", `{"path":"a/b.go","start_line":3,"end_line":9}`, "a/b.go:3-9", Path},
		{"read_file", `{"path":"a/b.go","start_line":3}`, "a/b.go:3-", Path},
		{"read_file", `{"path":"a/b.go","end_line":9}`, "a/b.go:-9", Path},
		{"write_file", `{"path":"x.txt","content":"hi"}`, "x.txt", Path},
		{"patch", `{"path":"x.go","old_string":"a","new_string":"b","replace_all":true}`, "x.go (all)", Path},
		{"search_files", `{"pattern":"ClassifyGoCode","path":"internal"}`, `"ClassifyGoCode" in internal`, Text},
		{"search_files", `{"glob":"*.go"}`, "glob *.go", Text},
		{"search_files", `{"path":"internal/tools"}`, "internal/tools", Text},
		{"web_search", `{"query":"go generics"}`, `"go generics"`, Text},
		{"web_extract", `{"url":"https://example.com/x"}`, "https://example.com/x", Text},
		{"vision_analyze", `{"image":"shot.png"}`, "shot.png", Text},
		{"memory", `{"action":"add","target":"user","content":"x"}`, "add user", Text},
		{"session_search", `{"query":"deploy"}`, `"deploy"`, Text},
		{"skill_view", `{"name":"pdf","file":"SKILL.md"}`, "pdf/SKILL.md", Text},
		{"skill_manage", `{"action":"create","name":"pdf"}`, "create pdf", Text},
		{"skill_manage", `{"action":"install","source":"github.com/x/y"}`, "install github.com/x/y", Text},
		{"delegate_task", `{"tasks":[{"goal":"fix the parser"},{"goal":"second"}]}`, "fix the parser (+1 more)", Text},
		{"agent_manage", `{"action":"status","id":"job-1"}`, "status job-1", Text},
		{"process_manage", `{"action":"start","command":"go build ./..."}`, "start go build ./...", Text},
		{"process_manage", `{"action":"stop","process_id":"p-9"}`, "stop p-9", Text},
		{"cronjob_manage", `{"action":"remove","name":"nightly"}`, "remove nightly", Text},
		{"send_media", `{"path":"out/chart.png","caption":"Q4 results"}`, "out/chart.png — Q4 results", Path},
		{"mcp_search", `{"query":"create issue"}`, `"create issue"`, Text},
		{"mcp_describe", `{"name":"mcp_github_create_issue"}`, "mcp_github_create_issue", Text},
		{"mcp_call", `{"name":"mcp_github_create_issue","arguments":{"repo":"a/b","title":"bug"}}`, "mcp_github_create_issue repo=a/b title=bug", Text},
		{"skills_list", `{}`, "", Text},
		{"mystery_tool", `{"zeta":"z","path":"/tmp/x y","obj":{"a":1},"arr":[1,2],"alpha":"a=b"}`, `path="/tmp/x y" alpha="a=b" arr=(2 items) obj=(object) zeta=z`, Text},
	}
	for _, tc := range cases {
		got := Analyze(tc.name, tc.args)
		if got.Summary != tc.want {
			t.Errorf("Analyze(%q, %s).Summary = %q, want %q", tc.name, tc.args, got.Summary, tc.want)
		}
		if tc.kind == Path && got.Kind != Path {
			t.Errorf("Analyze(%q).Kind = %v, want Path", tc.name, got.Kind)
		}
		if !got.Valid {
			t.Errorf("Analyze(%q).Valid = false", tc.name)
		}
	}
}

func TestAnalyzeMalformedJSONKeepsRaw(t *testing.T) {
	got := Analyze("terminal", `{"command": "go test ./..."`)
	if !strings.Contains(got.Summary, "go test ./...") {
		t.Fatalf("best-effort summary = %q", got.Summary)
	}
	if got.Valid {
		t.Fatal("truncated JSON reported as valid")
	}

	raw := Analyze("terminal", `not json at all`)
	if raw.Valid {
		t.Fatal("plain text reported as valid")
	}
	if len(raw.Fields) != 1 || raw.Fields[0].Label != "raw" {
		t.Fatalf("raw payload not kept for expansion: %+v", raw.Fields)
	}
}

func TestFieldsBlobsAndUnknowns(t *testing.T) {
	res := Analyze("write_file", `{"path":"a.txt","content":"one\r\ntwo\rthree\nfour","mystery":"value"}`)
	byLabel := map[string]Field{}
	for _, f := range res.Fields {
		byLabel[f.Label] = f
	}
	content := byLabel["content"]
	if !content.Blob {
		t.Fatal("content not treated as a blob")
	}
	if content.Lines != 4 || content.Bytes == 0 {
		t.Fatalf("content blob = %+v, want 4 lines", content)
	}
	if byLabel["mystery"].Value != "value" {
		t.Fatalf("unknown field dropped or mangled: %+v", byLabel["mystery"])
	}
	if byLabel["path"].Kind != Path {
		t.Fatal("path field lost its Kind")
	}
}

func TestFitNeverExceedsWidth(t *testing.T) {
	samples := []struct {
		s    string
		kind Kind
	}{
		{"internal/tui/components.go", Text},
		{"internal/tui/components.go", Path},
		{"超長的中文檔名測試/元件.go", Path},
		{"a very long search pattern with spaces", Text},
		{strings.Repeat("x", 200), Text},
	}
	for _, sample := range samples {
		for width := 1; width <= 40; width++ {
			got := Fit(sample.s, width, sample.kind)
			if w := ansi.StringWidth(got); w > width {
				t.Fatalf("Fit(%q, %d, %v) = %q (%d cells)", sample.s, width, sample.kind, got, w)
			}
		}
	}
}

func TestFitPathKeepsBasename(t *testing.T) {
	path := "internal/agent/subagent/components.go"
	for _, width := range []int{18, 24, 30} {
		got := Fit(path, width, Path)
		if !strings.HasSuffix(got, "components.go") {
			t.Fatalf("Fit path width %d = %q, want the basename preserved", width, got)
		}
		if ansi.StringWidth(got) > width {
			t.Fatalf("Fit path width %d = %q too wide", width, got)
		}
	}
}

func TestEndStatusWhitelist(t *testing.T) {
	cases := []struct {
		name   string
		output string
		err    error
		want   Status
	}{
		{"terminal", "status: exited with code 0\nok", nil, OK},
		{"terminal", "status: exited with code 1\nboom", nil, Failed},
		{"terminal", "status: timed out after 30s", nil, Failed},
		{"terminal", "status: canceled (process tree killed)", nil, Cancelled},
		{"terminal", "status: failed: exec not found", nil, Failed},
		{"run_go", "status: exited with code 3", nil, Failed},
		{"delegate_task", "status: failed after 2s (1 iteration(s))", nil, Failed},
		{"agent_manage", "status: started in background (job j-1)", nil, OK},
		{"web_extract", "status: exited with code 1", nil, OK}, // content, not a status line
		{"mcp_call", "status: failed", nil, OK},
		{"terminal", "status: exited with code 0", errors.New("killed"), Failed},
	}
	for _, tc := range cases {
		if got := EndStatus(tc.name, tc.output, tc.err); got != tc.want {
			t.Errorf("EndStatus(%q, %q, %v) = %v, want %v", tc.name, tc.output, tc.err, got, tc.want)
		}
	}
}

func TestDurationBuckets(t *testing.T) {
	cases := map[time.Duration]string{
		4 * time.Millisecond:                  "4ms",
		1234 * time.Millisecond:               "1.2s",
		59*time.Second + 600*time.Millisecond: "59.6s",
		90 * time.Second:                      "1m30s",
		61*time.Minute + 29*time.Second:       "1h1m0s",
	}
	for d, want := range cases {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestLiveDurationIsCoarse(t *testing.T) {
	cases := map[time.Duration]string{
		400 * time.Millisecond:                "0s",
		1400 * time.Millisecond:               "1s",
		59*time.Second + 600*time.Millisecond: "1m0s",
		61*time.Minute + 29*time.Second:       "1h1m0s",
	}
	for d, want := range cases {
		if got := LiveDuration(d); got != want {
			t.Errorf("LiveDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRunGoSummarySkipsPreamble(t *testing.T) {
	code := "// comment\npackage main\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc main() { fmt.Println(strings.ToUpper(\"x\")) }"
	if got := RunGoSummary(code); !strings.HasPrefix(got, "func main()") {
		t.Fatalf("RunGoSummary = %q", got)
	}
	if got := RunGoSummary("package main\n\nimport \"fmt\""); got != "" {
		// A program that is only package and imports has no meaningful line;
		// the card header alone is the honest summary.
		t.Fatalf("RunGoSummary import-only = %q, want empty", got)
	}
	if got := RunGoSummary("   \n\t"); got != "" {
		t.Fatalf("empty program summary = %q", got)
	}
}
