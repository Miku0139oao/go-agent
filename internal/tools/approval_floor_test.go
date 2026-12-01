package tools

import (
	"context"
	"strings"
	"testing"
)

// TestHardlineFloorReason pins the unconditional floor matcher: root-wipe
// operations are hardlined, while ordinary dangerous commands are not.
func TestHardlineFloorReason(t *testing.T) {
	hardlined := []string{
		"rm -rf /",
		"rm -fr /",
		"rm -Rf /",
		"rm --recursive --force /",
		"rm -rf /*",
		"rm -rf /.",
		"rm -rf /../..",
		"rm -rf /etc",
		"rm -rf /etc/",
		"rm -rf /usr", // the top system dir; /usr/local is a literal path below
		"rm -rf /home",
		"rm -rf /root",
		"rm -rf ~",
		"rm -rf ~/",
		"rm -rf $HOME",
		"rm -rf ${HOME}/*",
		`rm -rf "C:/"`,
		"rm -rf C:\\",
		"rm -rf c:/windows",
		"sudo rm -rf /",
		"sudo -n rm -rf /etc",
		"doas rm -rf /",
		"env FOO=bar rm -rf /",
		"command rm -rf /",
		"echo hi && rm -rf /",
		"echo hi; rm -rf /",
		"mkfs.ext4 /dev/sda1",
		"sudo mkfs /dev/sdb",
		"dd if=/dev/zero of=/dev/sda bs=1M",
		"cat x > /dev/nvme0n1",
		":(){ :|:& };:",
		"kill -1",
		"kill -9 -1",
		"shutdown -h now",
		"sudo reboot",
		"init 6",
		"systemctl poweroff",
		"clear-disk 0",
		"format C:",
	}
	for _, cmd := range hardlined {
		if reason := hardlineCommandReason(normalizeForFloor(cmd)); reason == "" {
			t.Errorf("hardline missed %q", cmd)
		}
	}

	allowed := []string{
		"rm -rf /tmp/build",
		"rm -rf ./dist",
		"rm -rf build",
		"rm -rf /tmp/x/../y",
		"rm -rf $HOME/projects/x",
		"rm -rf /usr/local",
		"git reset --hard HEAD",
		"sudo apt-get install jq",
		"sudo -s", // handled as hardline below? see note
		"echo hi",
		`git commit -m "never rm -rf / or mkfs"`,
		"go test ./...",
		"rm /etc/hostname", // a plain, non-recursive delete is refused elsewhere only by class rules
		"rm -r /tmp/cache",
	}
	for _, cmd := range allowed {
		if cmd == "sudo -s" {
			// sudo -s opens a root shell and is hardlined by the segment
			// scanner; skip it here and assert it positively below.
			continue
		}
		if reason := hardlineCommandReason(normalizeForFloor(cmd)); reason != "" {
			t.Errorf("hardline false positive %q: %s", cmd, reason)
		}
	}

	// sudo -s is the stdin/root-shell floor.
	if reason := hardlineCommandReason(normalizeForFloor("sudo -s")); reason == "" {
		t.Error("sudo -s not hardlined")
	}
	if reason := hardlineCommandReason(normalizeForFloor("sudo -S rm -rf /tmp/x")); reason == "" {
		t.Error("sudo -S not hardlined")
	}

	// Shell-carrier payloads are scanned as commands, so quoting a hardlined
	// command behind sh -c does not bypass the floor.
	for _, cmd := range []string{
		`sh -c "rm -rf /"`,
		`bash -lc 'mkfs.ext4 /dev/sda'`,
		`eval "shutdown -h now"`,
	} {
		if reason := hardlineCommandReason(normalizeForFloor(cmd)); reason == "" {
			t.Errorf("hardline missed carrier form %q", cmd)
		}
	}
}

// normalizeForFloor mirrors what the guard does before matching.
func normalizeForFloor(cmd string) string {
	return strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(cmd), " "))
}

// TestFloorHoldsInEveryMode pins that yolo, always-approve and session
// approvals cannot lift the floor.
func TestFloorHoldsInEveryMode(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []ApprovalMode{ApprovalAsk, ApprovalAskAll, ApprovalYOLO, ApprovalDenyDangerous} {
		h := &recordingHandler{decision: DecisionAllowOnce}
		g := NewCommandGuard(mode, h)
		if err := g.Check(ctx, "rm -rf /", "/"); err == nil {
			t.Fatalf("mode %q ran a hardlined command", mode)
		}
		if h.calls() != 0 {
			t.Fatalf("mode %q prompted for a hardlined command", mode)
		}
	}

	// A stale session approval does not lift the floor either.
	g := NewCommandGuard(ApprovalYOLO, nil)
	g.AllowSession("rm -rf /")
	if err := g.Check(ctx, "rm -rf /", "/"); err == nil {
		t.Fatal("session approval lifted the hardline floor")
	}

	// CheckClassified paths share the floor.
	if err := g.CheckClassified(ctx, "mkfs.ext4 /dev/sda", "/", false, ""); err == nil {
		t.Fatal("CheckClassified skipped the hardline floor")
	}
}

// TestAllowAlwaysKeepsFloor pins that a user choosing "always allow" switches
// the guard to yolo but the floor still refuses the hardline set.
func TestAllowAlwaysKeepsFloor(t *testing.T) {
	ctx := context.Background()
	h := &recordingHandler{decision: DecisionAllowAlways}
	g := NewCommandGuard(ApprovalAsk, h)
	if err := g.Check(ctx, "git reset --hard HEAD", "/repo"); err != nil {
		t.Fatalf("allow-always prompt failed: %v", err)
	}
	if g.Mode() != ApprovalYOLO {
		t.Fatalf("mode = %q, want yolo after allow-always", g.Mode())
	}
	// Ordinary dangerous commands now pass silently…
	if err := g.Check(ctx, "rm -rf /tmp/x", "/workspace"); err != nil {
		t.Fatalf("yolo refused a non-hardlined command: %v", err)
	}
	// …but the floor is still there.
	if err := g.Check(ctx, "rm -rf /", "/"); err == nil {
		t.Fatal("always-approve lifted the hardline floor")
	}
}

// TestDenyCommandGlobs pins the operator deny list: glob matching, mode
// independence, and that an empty pattern is ignored.
func TestDenyCommandGlobs(t *testing.T) {
	ctx := context.Background()
	g := NewCommandGuard(ApprovalYOLO, nil)
	g.SetDenyCommands([]string{"git push*", "npm publish*", ""})

	for _, cmd := range []string{"git push origin master", "GIT PUSH --force", "npm publish --access public"} {
		if err := g.Check(ctx, cmd, "/repo"); err == nil {
			t.Fatalf("deny glob did not refuse %q", cmd)
		}
	}
	if reason := g.floorRefusal("git push origin main"); !strings.Contains(reason.Error(), "deny_commands") {
		t.Fatalf("deny refusal does not name the rule: %v", reason)
	}
	for _, cmd := range []string{"git status", "npm test"} {
		if err := g.Check(ctx, cmd, "/repo"); err != nil {
			t.Fatalf("deny glob refused an unrelated command %q: %v", cmd, err)
		}
	}
	// A single-character wildcard.
	g.SetDenyCommands([]string{"curl ?x? http://example.com"})
	if err := g.Check(ctx, "curl -x1 http://example.com", "/"); err == nil {
		t.Fatal("? wildcard did not match")
	}
	if err := g.Check(ctx, "curl extra http://example.com", "/"); err != nil {
		t.Fatalf("? matched too much: %v", err)
	}
	// Clearing works.
	g.SetDenyCommands(nil)
	if err := g.Check(ctx, "git push origin main", "/repo"); err != nil {
		t.Fatalf("cleared deny list still refused: %v", err)
	}
}
