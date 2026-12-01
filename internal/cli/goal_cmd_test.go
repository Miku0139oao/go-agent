package cli

import (
	"strings"
	"testing"
)

func TestGoalCommandValidation(t *testing.T) {
	home := t.TempDir()

	if _, _, err := runCLI(t, home, "", "goal", "do something"); err == nil ||
		!strings.Contains(err.Error(), "--verify") {
		t.Fatalf("missing --verify error = %v", err)
	}
	if _, _, err := runCLI(t, home, "", "goal"); err == nil {
		t.Fatal("goal without a description was accepted")
	}
}

func TestGoalCommandHelp(t *testing.T) {
	home := t.TempDir()
	out := mustRun(t, home, "", "goal", "--help")
	for _, want := range []string{"--verify", "--max-cycles", "exit 0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help missing %q:\n%s", want, out)
		}
	}
}
