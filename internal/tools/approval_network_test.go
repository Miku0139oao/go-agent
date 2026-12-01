package tools

import (
	"context"
	"strings"
	"testing"
)

// TestGuardDenyNetworkPolicy covers the security.network=off guard behavior.
func TestGuardDenyNetworkPolicy(t *testing.T) {
	// By default network commands are ordinary.
	if dangerous, _ := ClassifyCommand("curl https://example.com/data.json"); dangerous {
		t.Fatal("curl must not be dangerous by default")
	}
	if !IsNetworkCommand("iwr https://example.com") || !IsNetworkCommand("ssh host") {
		t.Fatal("IsNetworkCommand missed network commands")
	}
	if IsNetworkCommand("go build ./...") || IsNetworkCommand("git status") {
		t.Fatal("IsNetworkCommand misclassified a local command")
	}

	guard := NewCommandGuard(ApprovalDenyDangerous, nil)
	guard.SetDenyNetwork(true)
	err := guard.Check(context.Background(), "curl https://example.com/data.json", "/tmp")
	if err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("deny-dangerous + network off must refuse curl, got %v", err)
	}
	if err := guard.Check(context.Background(), "go build ./...", "/tmp"); err != nil {
		t.Fatalf("local build refused under network-off: %v", err)
	}

	// ask mode turns the same command into an approval prompt.
	var asked []ApprovalRequest
	askGuard := NewCommandGuard(ApprovalAsk, ApprovalFunc(func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		asked = append(asked, req)
		return DecisionDeny, nil
	}))
	askGuard.SetDenyNetwork(true)
	if err := askGuard.Check(context.Background(), "wget https://example.com", "/tmp"); err == nil {
		t.Fatal("denied network command returned nil")
	}
	if len(asked) != 1 || !strings.Contains(asked[0].Reason, "network") {
		t.Fatalf("approval requests = %+v", asked)
	}

	// The classification override path (run_go-style display commands) also
	// escalates.
	over := NewCommandGuard(ApprovalDenyDangerous, nil)
	over.SetDenyNetwork(true)
	if err := over.CheckClassified(context.Background(), "curl -s https://x.example", "/tmp", false, ""); err == nil {
		t.Fatal("CheckClassified ignored the network policy")
	}

	// Turning the policy back off restores normal behavior.
	guard.SetDenyNetwork(false)
	if err := guard.Check(context.Background(), "curl https://example.com/data.json", "/tmp"); err != nil {
		t.Fatalf("policy off still refused curl: %v", err)
	}
}
