package toolfmt

import (
	"context"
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
		{"send_message", `{"messages":[{"text":"a"},{"text":"b"}]}`, "2 message(s) → current chat", Text},
		{"send_message", `{"platform":"whatsapp","chat_id":"886912345678@s.whatsapp.net","messages":[{"text":"a"}]}`, "1 message(s) → whatsapp", Text},
		{"send_message", `{"to":"ops","messages":[{"text":"a"}]}`, "1 message(s) → ops", Text},
		{"discord_manage", `{"action":"avatar","path":"icons/bot.png"}`, "avatar", Text},
		{"discord_manage", `{"action":"username","name":"Mikubot04"}`, "username Mikubot04", Text},
		{"discord_manage", `{"action":"status","status":"idle","activity_type":"playing","activity":"with logs"}`, "status with logs", Text},
		{"discord_manage", `{"action":"react","emoji":"👍","channel":"1","message":"2"}`, "react 👍", Text},
		{"discord_manage", `{"action":"thread","name":"Daily report","message":"2"}`, "thread Daily report", Text},
		{"discord_manage", `{"action":"recent","channel":"1492581116220018951","limit":5}`, "recent", Text},
		{"discord_manage", `{"action":"banner","path":"icons/banner.png"}`, "banner", Text},
		{"discord_manage", `{"action":"unreact","emoji":"👍","channel":"1","message":"2"}`, "unreact 👍", Text},
		{"discord_manage", `{"action":"thread_update","channel":"3","archived":true}`, "thread_update", Text},
		{"discord_manage", `{"action":"search","query":"daily report","guild":"7"}`, `search "daily report"`, Text},
		{"discord_manage", `{"action":"member_nick","user":"42","name":"老大"}`, "member_nick 老大", Text},
		{"whatsapp_manage", `{"action":"presence","presence":"available"}`, "presence available", Text},
		{"whatsapp_manage", `{"action":"group_info","group":"120363000000000000@g.us"}`, "group_info", Text},
		{"whatsapp_manage", `{"action":"group_create","name":"家人","participants":["85257309830"]}`, "group_create 家人", Text},
		{"whatsapp_manage", `{"action":"edit","to":"886912345678@s.whatsapp.net","message":"M1","text":"hi"}`, "edit", Text},
		{"whatsapp_manage", `{"action":"group_members","group":"1@g.us","add":["222@s.whatsapp.net"]}`, "group_members", Text},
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

// TestFitPathBasenameBudgets pins MUST-4 with fixed expected strings for every
// budget from 8 to 25: the basename survives whenever it can, the remaining
// budget goes to the directory tail behind one leading ellipsis, and a full
// path that fits is returned untouched. Wide runes never straddle the
// boundary (the CJK case at 9/10 gives back a cell).
func TestFitPathBasenameBudgets(t *testing.T) {
	cases := []struct {
		path   string
		budget int
		want   string
	}{
		{"pkg/dir/sub/file.go", 8, "…file.go"},
		{"pkg/dir/sub/file.go", 9, "…/file.go"},
		{"pkg/dir/sub/file.go", 10, "…b/file.go"},
		{"pkg/dir/sub/file.go", 11, "…ub/file.go"},
		{"pkg/dir/sub/file.go", 12, "…sub/file.go"},
		{"pkg/dir/sub/file.go", 13, "…/sub/file.go"},
		{"pkg/dir/sub/file.go", 14, "…r/sub/file.go"},
		{"pkg/dir/sub/file.go", 15, "…ir/sub/file.go"},
		{"pkg/dir/sub/file.go", 16, "…dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 17, "…/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 18, "…g/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 19, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 20, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 21, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 22, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 23, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 24, "pkg/dir/sub/file.go"},
		{"pkg/dir/sub/file.go", 25, "pkg/dir/sub/file.go"},
		{"src/深層/檔案.go", 8, "…檔案.go"},
		{"src/深層/檔案.go", 9, "…/檔案.go"},
		{"src/深層/檔案.go", 10, "…/檔案.go"},
		{"src/深層/檔案.go", 11, "…層/檔案.go"},
		{"src/深層/檔案.go", 12, "…層/檔案.go"},
		{"src/深層/檔案.go", 13, "…深層/檔案.go"},
		{"src/深層/檔案.go", 14, "…/深層/檔案.go"},
		{"src/深層/檔案.go", 15, "…c/深層/檔案.go"},
		{"src/深層/檔案.go", 16, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 17, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 18, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 19, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 20, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 21, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 22, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 23, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 24, "src/深層/檔案.go"},
		{"src/深層/檔案.go", 25, "src/深層/檔案.go"},
	}
	for _, tc := range cases {
		got := Fit(tc.path, tc.budget, Path)
		if got != tc.want {
			t.Errorf("Fit(%q, %d, Path) = %q, want %q", tc.path, tc.budget, got, tc.want)
		}
		if w := ansi.StringWidth(got); w > tc.budget {
			t.Errorf("Fit(%q, %d, Path) = %q is %d cells, over budget", tc.path, tc.budget, got, w)
		}
		base := tc.path[strings.LastIndexByte(tc.path, '/')+1:]
		if ansi.StringWidth(base) <= tc.budget && !strings.HasSuffix(got, base) {
			t.Errorf("Fit(%q, %d, Path) = %q lost the basename %q", tc.path, tc.budget, got, base)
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
		// A cancelled call returns both an error and status: canceled; the
		// status is authoritative so the card shows ⊘ rather than ✗.
		{"terminal", "status: canceled (process tree killed)\n", context.Canceled, Cancelled},
		{"run_go", "status: canceled (process tree killed)\noutput:\n", context.Canceled, Cancelled},
		// delegate_task emits "Delegated N task(s)." then an aggregate status
		// line before the per-task sections. The aggregate is authoritative:
		// a batch whose first task completed but a later one failed must not
		// read as OK just because the completed section comes first.
		{"delegate_task", "Delegated 1 task(s).\nstatus: failed (1 of 1 task(s) failed)\n\n## Task 1: goal\nstatus: failed after 2s (1 iteration(s))\nerror: boom", nil, Failed},
		{"delegate_task", "Delegated 1 task(s).\nstatus: canceled (1 of 1 task(s) canceled)\n\n## Task 1: goal\nstatus: canceled after 2s (1 iteration(s))", nil, Cancelled},
		{"delegate_task", "Delegated 2 task(s).\nstatus: failed (1 of 2 task(s) failed)\n\n## Task 1: a\nstatus: completed in 1s (1 iteration(s))\n\n## Task 2: b\nstatus: failed after 2s (1 iteration(s))", nil, Failed},
		{"delegate_task", "Delegated 2 task(s).\nstatus: completed (2 task(s))\n\n## Task 1: a\nstatus: completed in 1s (1 iteration(s))\n\n## Task 2: b\nstatus: completed in 1s (1 iteration(s))", nil, OK},
		// agent_manage prints "job:" before "status:".
		{"agent_manage", "job: j-1\nstatus: failed\ngoal: x", nil, Failed},
		{"agent_manage", "job: j-1\nstatus: running\ngoal: x", nil, OK},
		// A status line buried past the scan window is not interpreted.
		{"terminal", strings.Repeat("noise\n", 10) + "status: failed", nil, OK},
	}
	for _, tc := range cases {
		if got := EndStatus(tc.name, tc.output, tc.err); got != tc.want {
			t.Errorf("EndStatus(%q, %q, %v) = %v, want %v", tc.name, tc.output, tc.err, got, tc.want)
		}
	}
}

// TestAnalyzeSanitizesSummary pins the one-line invariant at the toolfmt
// boundary: model-controlled arguments must never carry ESC, BEL, newlines or
// tabs into a card header.
func TestAnalyzeSanitizesSummary(t *testing.T) {
	cases := []struct{ name, args string }{
		{"terminal", `{"command":"echo \u001b[31mred\u001b[0m\nrm -rf /\u0007"}`},
		{"search_files", `{"pattern":"a\nb\tc\u001b[2J"}`},
		{"write_file", "{\"path\":\"a\\u0000b\\u2028c\"}"},
		{"unknown_tool", `{"k":"v\u001b[1m\nx"}`},
		{"terminal", "not json \u001b[31m\nmore"}, // invalid payload path
		// run_go and web_extract return raw argument text from summarize (no
		// firstLine/Sanitize inside), so these cases pin Analyze's own
		// Sanitize(summary) rather than an inner helper's.
		{"run_go", `{"code":"func main() { println(\"hi\") }\u001b[0m\u0007"}`},
		{"web_extract", `{"url":"https://example.com/\u001b[2Jx"}`},
	}
	for _, tc := range cases {
		summary := Analyze(tc.name, tc.args).Summary
		if strings.ContainsAny(summary, "\x1b\x07\n\r\t") {
			t.Errorf("Analyze(%q).Summary = %q still contains control characters", tc.name, summary)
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
		// The duration cap: a huge (or corrupt) measurement must stay a
		// printable string, not wrap or overflow the meta column.
		time.Duration(1<<63 - 1): "2562047h47m0s",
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
		time.Duration(1<<63 - 1):              "2562047h47m0s",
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
