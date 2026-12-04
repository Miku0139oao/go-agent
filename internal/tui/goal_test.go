package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

func TestSplitGoalArgs(t *testing.T) {
	args, err := splitGoalArgs(`/goal "fix the failing tests" --verify "go test ./..." --max-cycles 3`)
	if err != nil {
		t.Fatalf("splitGoalArgs: %v", err)
	}
	want := []string{"/goal", "fix the failing tests", "--verify", "go test ./...", "--max-cycles", "3"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %#v, want %#v", args, want)
	}

	// Unquoted words and Windows-style paths keep their backslashes.
	args, err = splitGoalArgs(`/goal fix it --verify C:\tools\check.cmd`)
	if err != nil {
		t.Fatalf("splitGoalArgs windows path: %v", err)
	}
	if args[len(args)-1] != `C:\tools\check.cmd` {
		t.Fatalf("path arg = %q", args[len(args)-1])
	}

	if _, err := splitGoalArgs(`/goal "unterminated`); err == nil {
		t.Fatal("unclosed quote accepted")
	}
}

func TestParseGoalSlashArgs(t *testing.T) {
	opts, err := parseGoalSlashArgs([]string{"fix", "the", "tests", "--verify", "go test ./...", "--max-cycles", "5"})
	if err != nil {
		t.Fatalf("parseGoalSlashArgs: %v", err)
	}
	if opts.Goal != "fix the tests" || opts.Verify != "go test ./..." || opts.MaxCycles != 5 {
		t.Fatalf("opts = %+v", opts)
	}

	opts, err = parseGoalSlashArgs([]string{"do", "it", "--verify=go build ./...", "--max-cycles=2"})
	if err != nil {
		t.Fatalf("inline flags: %v", err)
	}
	if opts.Goal != "do it" || opts.Verify != "go build ./..." || opts.MaxCycles != 2 {
		t.Fatalf("inline opts = %+v", opts)
	}

	// Without --verify the goal runs autonomously; that is a valid form now.
	opts, err = parseGoalSlashArgs([]string{"do", "it"})
	if err != nil {
		t.Fatalf("autonomous goal rejected: %v", err)
	}
	if opts.Goal != "do it" || strings.TrimSpace(opts.Verify) != "" {
		t.Fatalf("autonomous opts = %+v", opts)
	}

	cases := [][]string{
		{"do", "--verify"}, // missing value
		{"do", "--verify", "true", "--bogus"},
		{"do", "--verify", "true", "--max-cycles", "zero"},
		{"do", "--verify", "true", "--max-cycles", "0"},
		{},
	}
	for _, args := range cases {
		if _, err := parseGoalSlashArgs(args); err == nil {
			t.Fatalf("args %v accepted", args)
		}
	}
}

func TestGoalSlashCommandRunsVerificationLoop(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("checked"),
	}})
	session := NewSession(env.opts)

	handled, output, quit, err := HandleSlashCommand(context.Background(), session, `/goal "check the Go toolchain" --verify "go version"`)
	if !handled || quit {
		t.Fatalf("handled=%v quit=%v", handled, quit)
	}
	if err != nil {
		t.Fatalf("HandleSlashCommand: %v", err)
	}
	for _, want := range []string{"goal achieved after 1 cycle(s)", "verify: go version"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q:\n%s", want, output)
		}
	}
}

func TestGoalSlashCommandRunsAutonomousLoop(t *testing.T) {
	env := newTestEnv(t, &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{
		textReply("Everything is implemented and verified. [DONE]"),
	}})
	session := NewSession(env.opts)

	handled, output, quit, err := HandleSlashCommand(context.Background(), session, `/goal "finish the remaining work"`)
	if !handled || quit {
		t.Fatalf("handled=%v quit=%v", handled, quit)
	}
	if err != nil {
		t.Fatalf("HandleSlashCommand: %v", err)
	}
	if !strings.Contains(output, "goal achieved after 1 cycle(s)") {
		t.Fatalf("output missing achieved line:\n%s", output)
	}
	if strings.Contains(output, "verify:") {
		t.Fatalf("autonomous summary should not print a verify line:\n%s", output)
	}
}

func TestGoalSlashCommandUsageErrors(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	session := NewSession(env.opts)

	for _, line := range []string{
		"/goal",
		`/goal "unterminated --verify "true"`,
	} {
		if _, _, _, err := HandleSlashCommand(context.Background(), session, line); err == nil {
			t.Fatalf("%s: expected an error", line)
		}
	}
}
