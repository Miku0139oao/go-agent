package config

import (
	"strings"
	"testing"
)

func TestSessionResetSecondsValidation(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Gateway.SessionResetSeconds != 0 {
		t.Fatalf("default session_reset_seconds = %d, want 0 (feature off)", cfg.Gateway.SessionResetSeconds)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(default): %v", err)
	}

	cfg.Gateway.SessionResetSeconds = 3600
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(3600): %v", err)
	}

	cfg.Gateway.SessionResetSeconds = -1
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "session_reset_seconds") {
		t.Fatalf("Validate(-1) error = %v, want a session_reset_seconds complaint", err)
	}
}

func TestSessionResetSecondsDecodes(t *testing.T) {
	var decoded Config
	src := "gateway:\n  session_reset_seconds: 7200\n"
	if err := decodeConfigYAML([]byte(src), &decoded); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if decoded.Gateway.SessionResetSeconds != 7200 {
		t.Fatalf("decoded session_reset_seconds = %d, want 7200", decoded.Gateway.SessionResetSeconds)
	}
}
