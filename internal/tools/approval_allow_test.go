package tools

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"testing"
)

func TestAllowCommandsAskMode(t *testing.T) {
	ctx := context.Background()
	guard := NewCommandGuard(ApprovalAsk, nil) // no handler: dangerous commands refuse
	guard.SetAllowCommands([]string{"git push --force *"})
	if err := guard.Check(ctx, "git push --force origin main", "/work"); err != nil {
		t.Fatalf("allowlisted dangerous command refused: %v", err)
	}
	if err := guard.Check(ctx, "git reset --hard HEAD~1", "/work"); err == nil {
		t.Fatal("non-allowlisted dangerous command ran without a handler")
	}
}

func TestAllowCommandsDenyDangerous(t *testing.T) {
	ctx := context.Background()
	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetAllowCommands([]string{"rm -rf /tmp/*", "systemctl --user restart go-agent"})

	if err := guard.Check(ctx, "rm -rf /tmp/scratch", "/work"); err != nil {
		t.Fatalf("allowlisted dangerous command refused in deny-dangerous: %v", err)
	}
	if err := guard.Check(ctx, "rm -rf /srv/data", "/work"); err == nil {
		t.Fatal("dangerous command outside the allowlist ran in deny-dangerous mode")
	} else if !strings.Contains(err.Error(), "classified as dangerous") {
		t.Fatalf("refusal = %v, want the dangerous-command message", err)
	}
	if err := guard.Check(ctx, "systemctl --user restart go-agent", "/work"); err != nil {
		t.Fatalf("safe allowlisted command refused: %v", err)
	}
}

func TestAllowCommandsNeverLiftPolicies(t *testing.T) {
	ctx := context.Background()

	t.Run("hardline floor wins", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalYOLO, nil)
		guard.SetAllowCommands([]string{"*"})
		err := guard.Check(ctx, "rm -rf /", "/work")
		if err == nil || !strings.Contains(err.Error(), "blocked unconditionally") {
			t.Fatalf("floor refusal = %v", err)
		}
	})

	t.Run("deny_commands wins", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalYOLO, nil)
		guard.SetDenyCommands([]string{"*secret*"})
		guard.SetAllowCommands([]string{"*"})
		err := guard.Check(ctx, "echo secret", "/work")
		if err == nil || !strings.Contains(err.Error(), "security.deny_commands") {
			t.Fatalf("deny-glob refusal = %v", err)
		}
	})

	t.Run("network off wins in deny-dangerous", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetDenyNetwork(true)
		guard.SetAllowCommands([]string{"curl *"})
		err := guard.Check(ctx, "curl https://example.com", "/work")
		if err == nil || !strings.Contains(err.Error(), "security.network is off") {
			t.Fatalf("network refusal = %v", err)
		}
	})

	t.Run("network off still prompts in ask mode", func(t *testing.T) {
		h := &recordingHandler{decision: DecisionDeny}
		guard := NewCommandGuard(ApprovalAsk, h)
		guard.SetDenyNetwork(true)
		guard.SetAllowCommands([]string{"curl *"})
		err := guard.Check(ctx, "curl https://example.com", "/work")
		if err == nil || !strings.Contains(err.Error(), "denied by user") {
			t.Fatalf("ask-mode result = %v, want a denial after the prompt", err)
		}
		if h.calls() != 1 {
			t.Fatalf("handler calls = %d, want 1", h.calls())
		}
	})

	t.Run("plan mode stays read-only", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalPlan, nil)
		guard.SetAllowCommands([]string{"*"})
		err := guard.Check(ctx, "rm -rf /tmp/scratch", "/work")
		if err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("plan-mode refusal = %v", err)
		}
	})
}

func TestAllowCommandsAskAllStillAsks(t *testing.T) {
	h := &recordingHandler{decision: DecisionDeny}
	guard := NewCommandGuard(ApprovalAskAll, h)
	guard.SetAllowCommands([]string{"*"})
	err := guard.Check(context.Background(), "rm -rf /tmp/scratch", "/work")
	if err == nil || !strings.Contains(err.Error(), "denied by user") {
		t.Fatalf("ask-all result = %v, want the handler's denial", err)
	}
	if h.calls() != 1 {
		t.Fatalf("handler calls = %d, want 1 (ask-all must keep asking)", h.calls())
	}
}

func TestAllowCommandsGlobNormalization(t *testing.T) {
	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetAllowCommands([]string{"  GIT   PUSH --FORCE * "})
	if err := guard.Check(context.Background(), "git push   --force origin", "/work"); err != nil {
		t.Fatalf("normalized glob did not match: %v", err)
	}
}

func TestAllowCommandsAuditLog(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetAllowCommands([]string{"rm -rf /tmp/*"})
	if err := guard.Check(context.Background(), "rm -rf /tmp/audited", "/work"); err != nil {
		t.Fatalf("allowlisted command refused: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "approval allowlist") || !strings.Contains(out, "rm -rf /tmp/*") {
		t.Fatalf("audit log missing the grant or pattern: %q", out)
	}
}

const allowTestDangerousSource = "package main\n\nimport \"os\"\n\nfunc main() { _ = os.Remove(\"go-agent-allowlist-test-nonexistent\") }\n"

// allowTestMultiRiskSource contains two distinct risk categories so a partial
// category allowlist must refuse it.
const allowTestMultiRiskSource = "package main\n\nimport \"os\"\n\nfunc main() {\n\t_ = os.WriteFile(\"go-agent-allowlist-test-file\", []byte(\"x\"), 0o600)\n\t_ = os.Remove(\"go-agent-allowlist-test-nonexistent\")\n}\n"

func TestAllowGoCode(t *testing.T) {
	ctx := context.Background()
	hash := GoCodeHash(allowTestDangerousSource)
	check := func(guard *CommandGuard, sourceHash string) error {
		return guard.CheckClassifiedKeyedSource(ctx, "run_go:test", "run_go: package main", allowTestDangerousSource, "/work", true, "file deletion (Remove)", SourceApproval{Hash: sourceHash, Risks: []string{GoRiskFileDelete}})
	}

	t.Run("deny-dangerous allows the signed source", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoCode([]string{hash})
		if err := check(guard, hash); err != nil {
			t.Fatalf("signed source refused: %v", err)
		}
	})

	t.Run("an edited source asks again", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoCode([]string{hash})
		edited := GoCodeHash(allowTestDangerousSource + "// one more char\n")
		if edited == hash {
			t.Fatal("edited source produced the same digest")
		}
		err := check(guard, edited)
		if err == nil || !strings.Contains(err.Error(), "classified as dangerous") {
			t.Fatalf("edited-source result = %v, want the dangerous refusal", err)
		}
	})

	t.Run("ask mode skips the prompt", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalAsk, nil) // nil handler would refuse otherwise
		guard.SetAllowGoCode([]string{hash})
		if err := check(guard, hash); err != nil {
			t.Fatalf("signed source prompted in ask mode: %v", err)
		}
	})

	t.Run("ask-all still asks", func(t *testing.T) {
		h := &recordingHandler{decision: DecisionDeny}
		guard := NewCommandGuard(ApprovalAskAll, h)
		guard.SetAllowGoCode([]string{hash})
		if err := check(guard, hash); err == nil || !strings.Contains(err.Error(), "denied by user") {
			t.Fatalf("ask-all result = %v, want the handler's denial", err)
		}
		if h.calls() != 1 {
			t.Fatalf("handler calls = %d, want 1", h.calls())
		}
	})

	t.Run("plan mode refuses", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalPlan, nil)
		guard.SetAllowGoCode([]string{hash})
		if err := check(guard, hash); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("plan-mode result = %v, want the read-only refusal", err)
		}
	})
}

// TestClassifyGoCodeRisks pins the complete-category contract: the classifier
// must report every risk present, not just the first match, or a category
// allowlist could approve one risk while another rides along.
func TestClassifyGoCodeRisks(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   []string
	}{
		{"write and delete", allowTestMultiRiskSource, []string{GoRiskFileWrite, GoRiskFileDelete}},
		{"delete only", allowTestDangerousSource, []string{GoRiskFileDelete}},
		{"network import", "package main\n\nimport _ \"net/http\"\n\nfunc main() {}\n", []string{GoRiskNetwork}},
		{"process exec", "package main\n\nimport \"os/exec\"\n\nfunc main() { _ = exec.Command(\"ls\") }\n", []string{GoRiskProcessExec}},
		{"unsafe dot import", "package main\n\nimport . \"os\"\n\nfunc main() {}\n", []string{GoRiskUnsafe}},
		{"syscall", "package main\n\nimport \"syscall\"\n\nfunc main() { _, _, _ = syscall.Syscall(0, 0, 0, 0) }\n", []string{GoRiskUnsafe}},
		{"unparseable fallback", "this is not go\nos.RemoveAll(\"/tmp\")\n", []string{GoRiskFileDelete}},
		{"clean source", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hi\") }\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dangerous, reason, risks := classifyGoCodeRisks(tc.source)
			if len(tc.want) == 0 {
				if dangerous {
					t.Fatalf("clean source classified dangerous: %s", reason)
				}
				return
			}
			if !dangerous {
				t.Fatal("dangerous source classified safe")
			}
			if len(risks) != len(tc.want) {
				t.Fatalf("risks = %v, want %v", risks, tc.want)
			}
			for i := range tc.want {
				if risks[i] != tc.want[i] {
					t.Fatalf("risks = %v, want %v (goRiskOrder)", risks, tc.want)
				}
			}
		})
	}
}

// TestAllowGoRisks exercises the category allowlist: every category present in
// the source must be listed, the network category is not honored while the
// network policy is off, and ask-all/plan keep their behavior.
func TestAllowGoRisks(t *testing.T) {
	ctx := context.Background()
	check := func(guard *CommandGuard, source, display string, risks []string) error {
		return guard.CheckClassifiedKeyedSource(ctx, "run_go:test", display, source, "/work", true, "dangerous Go operation", SourceApproval{Hash: GoCodeHash(source), Risks: risks})
	}
	multiRisks := []string{GoRiskFileWrite, GoRiskFileDelete}

	t.Run("all categories allowed in deny-dangerous", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoRisks(multiRisks)
		if err := check(guard, allowTestMultiRiskSource, "run_go: package main", multiRisks); err != nil {
			t.Fatalf("fully covered source refused: %v", err)
		}
	})

	t.Run("a subset of categories refuses", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoRisks([]string{GoRiskFileWrite})
		err := check(guard, allowTestMultiRiskSource, "run_go: package main", multiRisks)
		if err == nil || !strings.Contains(err.Error(), "classified as dangerous") {
			t.Fatalf("subset result = %v, want the dangerous refusal", err)
		}
	})

	t.Run("ask mode skips the prompt", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalAsk, nil) // nil handler would refuse otherwise
		guard.SetAllowGoRisks([]string{GoRiskFileDelete})
		if err := check(guard, allowTestDangerousSource, "run_go: package main", []string{GoRiskFileDelete}); err != nil {
			t.Fatalf("allowed category prompted in ask mode: %v", err)
		}
	})

	t.Run("ask-all still asks", func(t *testing.T) {
		h := &recordingHandler{decision: DecisionDeny}
		guard := NewCommandGuard(ApprovalAskAll, h)
		guard.SetAllowGoRisks(multiRisks)
		if err := check(guard, allowTestMultiRiskSource, "run_go: package main", multiRisks); err == nil || !strings.Contains(err.Error(), "denied by user") {
			t.Fatalf("ask-all result = %v, want the handler's denial", err)
		}
		if h.calls() != 1 {
			t.Fatalf("handler calls = %d, want 1", h.calls())
		}
	})

	t.Run("plan mode refuses", func(t *testing.T) {
		guard := NewCommandGuard(ApprovalPlan, nil)
		guard.SetAllowGoRisks(multiRisks)
		if err := check(guard, allowTestMultiRiskSource, "run_go: package main", multiRisks); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("plan-mode result = %v, want the read-only refusal", err)
		}
	})

	t.Run("network category honored only while the network is on", func(t *testing.T) {
		netSource := "package main\n\nimport _ \"net\"\n\nfunc main() {}\n"
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoRisks([]string{GoRiskNetwork})
		if err := check(guard, netSource, "run_go: package main", []string{GoRiskNetwork}); err != nil {
			t.Fatalf("network category refused while the network is on: %v", err)
		}
		off := NewCommandGuard(ApprovalDenyDangerous, nil)
		off.SetDenyNetwork(true)
		off.SetAllowGoRisks([]string{GoRiskNetwork})
		if err := check(off, netSource, "run_go: package main", []string{GoRiskNetwork}); err == nil {
			t.Fatal("network category was honored while security.network=off")
		}
	})

	t.Run("audit log names the categories", func(t *testing.T) {
		var buf bytes.Buffer
		log.SetOutput(&buf)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		guard := NewCommandGuard(ApprovalDenyDangerous, nil)
		guard.SetAllowGoRisks(multiRisks)
		if err := check(guard, allowTestMultiRiskSource, "run_go: package main", multiRisks); err != nil {
			t.Fatalf("allowed source refused: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "security.allow_go_risks") || !strings.Contains(out, "file-write,file-delete") {
			t.Fatalf("audit log missing the risk grant: %q", out)
		}
	})
}

func TestGoCodeHashCanonicalization(t *testing.T) {
	a := GoCodeHash("package main\r\n\r\nfunc main() {}\r\n")
	b := GoCodeHash("\npackage main\n\nfunc main() {}  \n")
	if a != b {
		t.Fatalf("CRLF/whitespace variants hashed differently: %s vs %s", a, b)
	}
	if !strings.HasPrefix(a, "sha256:") || len(a) != len("sha256:")+64 {
		t.Fatalf("digest shape = %q", a)
	}
	if CanonicalGoCodeHash(a) != a {
		t.Fatal("canonical digest did not round-trip")
	}
	if CanonicalGoCodeHash("SHA256:"+strings.ToUpper(a[len("sha256:"):])) != a {
		t.Fatal("uppercase entry was not canonicalized")
	}
	for _, bad := range []string{"", "sha256:", "sha256:xyz", "abc", "*", "sha256:" + strings.Repeat("g", 64), strings.Repeat("a", 64)} {
		if CanonicalGoCodeHash(bad) != "" {
			t.Fatalf("CanonicalGoCodeHash(%q) accepted a malformed entry", bad)
		}
	}
}

// TestRunGoAllowGoCodeSkipsApproval proves the run_go tool passes the source
// digest to the guard: signed dangerous source runs, edited source refuses.
func TestRunGoAllowGoCodeSkipsApproval(t *testing.T) {
	requireGoToolchain(t)
	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetAllowGoCode([]string{GoCodeHash(allowTestDangerousSource)})
	tool := NewRunGoTool(t.TempDir(), guard)
	if _, err := executeRunGo(t, tool, map[string]any{"code": allowTestDangerousSource, "timeout_seconds": 60}); err != nil {
		t.Fatalf("signed run_go refused: %v", err)
	}

	unsigned := NewRunGoTool(t.TempDir(), NewCommandGuard(ApprovalDenyDangerous, nil))
	_, err := executeRunGo(t, unsigned, map[string]any{"code": allowTestDangerousSource, "timeout_seconds": 60})
	if err == nil || !strings.Contains(err.Error(), "classified as dangerous") {
		t.Fatalf("unsigned run_go result = %v, want the dangerous refusal", err)
	}
}

// TestRunGoAllowGoRisksSkipsApproval proves the run_go tool passes the
// classifier's full risk set to the guard: a source is only approved when the
// operator listed every category it contains.
func TestRunGoAllowGoRisksSkipsApproval(t *testing.T) {
	requireGoToolchain(t)
	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetAllowGoRisks([]string{GoRiskFileWrite, GoRiskFileDelete})
	tool := NewRunGoTool(t.TempDir(), guard)
	if _, err := executeRunGo(t, tool, map[string]any{"code": allowTestMultiRiskSource, "timeout_seconds": 60}); err != nil {
		t.Fatalf("fully covered run_go refused: %v", err)
	}

	subset := NewCommandGuard(ApprovalDenyDangerous, nil)
	subset.SetAllowGoRisks([]string{GoRiskFileWrite})
	half := NewRunGoTool(t.TempDir(), subset)
	_, err := executeRunGo(t, half, map[string]any{"code": allowTestMultiRiskSource, "timeout_seconds": 60})
	if err == nil || !strings.Contains(err.Error(), "classified as dangerous") {
		t.Fatalf("partially covered run_go result = %v, want the dangerous refusal", err)
	}
}
