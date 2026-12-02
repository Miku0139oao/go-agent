package gateway

import "testing"

func TestPreemptsArrivalQueue(t *testing.T) {
	for _, name := range []string{"stop", "help", "skills", "memory", "mcp", " HELP ", "Stop"} {
		if !preemptsArrivalQueue(name) {
			t.Fatalf("preemptsArrivalQueue(%q) = false, want true", name)
		}
	}
	// /steer must keep message order: with no active turn it becomes an
	// ordinary prompt and may not overtake an earlier message still
	// downloading.
	for _, name := range []string{"steer", "status", "new", "reset", "compress", "model", "undo", "retry", "export", "effort", "yolo", "clear", "btw", "bg", "skill", "", "nope"} {
		if preemptsArrivalQueue(name) {
			t.Fatalf("preemptsArrivalQueue(%q) = true, want false", name)
		}
	}
}
