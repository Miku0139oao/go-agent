package cron

import (
	"strings"
	"testing"
)

func TestExtractMediaDirectivesTable(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantFiles []string
		wantKept  []string // substrings that must survive in cleaned
	}{
		{
			name:      "single",
			in:        "report ready\nMEDIA:/work/a.png",
			wantFiles: []string{"/work/a.png"},
			wantKept:  []string{"report ready"},
		},
		{
			name:      "multiple and dedupe",
			in:        "MEDIA:/work/a.png\nMEDIA:/work/b.pdf\nMEDIA:/work/a.png",
			wantFiles: []string{"/work/a.png", "/work/b.pdf"},
		},
		{
			name:      "quotes and backticks",
			in:        "MEDIA:`/work/a b.png`\nMEDIA:\"/work/c d.pdf\"\nMEDIA:'/work/e f.gif'",
			wantFiles: []string{"/work/a b.png", "/work/c d.pdf", "/work/e f.gif"},
		},
		{
			name:      "windows path",
			in:        "MEDIA:C:\\work\\chart.png",
			wantFiles: []string{"C:\\work\\chart.png"},
		},
		{
			name:      "relative rejected",
			in:        "MEDIA:relative/path.png\nstill here",
			wantFiles: nil,
			wantKept:  []string{"MEDIA:relative/path.png", "still here"},
		},
		{
			name:      "prose untouched",
			in:        "The file MEDIA:/work/a.png was saved inline.",
			wantFiles: nil,
			wantKept:  []string{"MEDIA:/work/a.png", "inline"},
		},
		{
			name:      "fenced code skipped",
			in:        "```\nMEDIA:/work/a.png\n```\nMEDIA:/work/real.png",
			wantFiles: []string{"/work/real.png"},
			wantKept:  []string{"MEDIA:/work/a.png"},
		},
		{
			name:      "cap at four",
			in:        "MEDIA:/w/1\nMEDIA:/w/2\nMEDIA:/w/3\nMEDIA:/w/4\nMEDIA:/w/5",
			wantFiles: []string{"/w/1", "/w/2", "/w/3", "/w/4"},
		},
		{
			name:      "empty value kept",
			in:        "MEDIA:   \nnext",
			wantFiles: nil,
			wantKept:  []string{"MEDIA:", "next"},
		},
		{
			name:      "no directives short-circuits",
			in:        "plain output",
			wantFiles: nil,
			wantKept:  []string{"plain output"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, cleaned := ExtractMediaDirectives(tc.in)
			if len(files) != len(tc.wantFiles) {
				t.Fatalf("files = %v, want %v", files, tc.wantFiles)
			}
			for i, want := range tc.wantFiles {
				if files[i] != want {
					t.Fatalf("files[%d] = %q, want %q (all: %v)", i, files[i], want, files)
				}
			}
			for _, want := range tc.wantKept {
				if !strings.Contains(cleaned, want) {
					t.Fatalf("cleaned = %q, missing %q", cleaned, want)
				}
			}
			if len(tc.wantFiles) > 0 {
				for _, f := range tc.wantFiles {
					if strings.Contains(cleaned, "MEDIA:"+f) {
						t.Fatalf("directive line for %q survived in cleaned text: %q", f, cleaned)
					}
				}
			}
		})
	}
}

func TestExtractMediaDirectivesRejectsNULAndNewline(t *testing.T) {
	if files, _ := ExtractMediaDirectives("MEDIA:/work/a\x00b.png"); len(files) != 0 {
		t.Fatalf("NUL byte accepted: %v", files)
	}
	if files, _ := ExtractMediaDirectives("MEDIA:/work/a\r.png"); len(files) != 0 {
		t.Fatalf("carriage return accepted: %v", files)
	}
}

// TestMediaDirectivesDoNotConsumeSummaryBudget pins that directive lines are
// removed before truncation, so the delivered summary is not crowded out.
func TestMediaDirectivesDoNotConsumeSummaryBudget(t *testing.T) {
	text := strings.Repeat("line of the report\n", 300) + "MEDIA:/work/final.png"
	files, cleaned := ExtractMediaDirectives(text)
	if len(files) != 1 || files[0] != "/work/final.png" {
		t.Fatalf("files = %v", files)
	}
	if summary := truncateSummary(cleaned, 4000); strings.Contains(summary, "MEDIA:") {
		t.Fatal("summary still carries the directive line")
	}
}
