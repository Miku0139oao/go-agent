package config

import (
	"strings"
	"testing"
)

// TestPrepareAheadConfig pins the compression.prepare_ahead key: off by
// default, settable through SetField, documented in DefaultYAML, and accepted
// by the strict YAML decoder.
func TestPrepareAheadConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Compression.PrepareAhead {
		t.Fatal("compression.prepare_ahead must default to false")
	}

	if err := SetField(cfg, "compression.prepare_ahead", "true"); err != nil {
		t.Fatalf("SetField: %v", err)
	}
	if !cfg.Compression.PrepareAhead {
		t.Fatal("SetField did not enable prepare_ahead")
	}
	if got, err := GetField(cfg, "compression.prepare_ahead"); err != nil || got != "true" {
		t.Fatalf("GetField = %q, %v", got, err)
	}

	if !strings.Contains(DefaultYAML(), "compression.prepare_ahead") {
		t.Fatal("DefaultYAML does not document compression.prepare_ahead")
	}

	var decoded Config
	if err := decodeConfigYAML([]byte("compression:\n  prepare_ahead: true\n"), &decoded); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if !decoded.Compression.PrepareAhead {
		t.Fatal("strict decoder dropped prepare_ahead")
	}
}
