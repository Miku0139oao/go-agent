package llm

import (
	"strings"
	"testing"
)

// TestHTTPStatusErrorRedactsBody pins the transcript guarantee: provider
// error bodies can echo request credentials back, so they are redacted at the
// single construction site before anyone can display or persist them.
func TestHTTPStatusErrorRedactsBody(t *testing.T) {
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789"
	err := newHTTPStatusError(401, "401 Unauthorized",
		[]byte(`{"error":{"message":"Incorrect API key provided: `+secret+`"}}`))
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error text leaks the credential: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("error text = %v, want the redaction placeholder", err)
	}
	// The structured fields stay intact for retry classification.
	if err.StatusCode != 401 || err.Status != "401 Unauthorized" {
		t.Fatalf("status fields = %d %q", err.StatusCode, err.Status)
	}
}
