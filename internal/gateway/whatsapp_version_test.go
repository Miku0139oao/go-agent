package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	waStore "go.mau.fi/whatsmeow/store"
)

func TestWhatsAppVersionOverrideRoundTrip(t *testing.T) {
	original := waStore.GetWAVersion()
	t.Cleanup(func() { waStore.SetWAVersion(original) })

	dbPath := filepath.Join(t.TempDir(), "whatsapp.db")
	version, err := SaveWhatsAppVersionOverride(dbPath, "2.3000.1023123456", "manual")
	if err != nil {
		t.Fatalf("SaveWhatsAppVersionOverride: %v", err)
	}
	if version != "2.3000.1023123456" {
		t.Fatalf("normalized version = %q", version)
	}
	path := WhatsAppVersionPath(dbPath)
	if path != filepath.Join(filepath.Dir(dbPath), WhatsAppVersionFileName) {
		t.Fatalf("override path = %q", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat override: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("override mode = %o, want 0600", info.Mode().Perm())
	}

	loaded, err := LoadWhatsAppVersionOverride(dbPath)
	if err != nil || loaded != version {
		t.Fatalf("LoadWhatsAppVersionOverride = %q, %v", loaded, err)
	}

	waStore.SetWAVersion(original)
	ApplyWhatsAppVersionOverride(dbPath, nil)
	if got := CurrentWhatsAppVersion(); got != version {
		t.Fatalf("effective version = %q, want %q", got, version)
	}

	if err := ClearWhatsAppVersionOverride(dbPath); err != nil {
		t.Fatalf("ClearWhatsAppVersionOverride: %v", err)
	}
	if loaded, err := LoadWhatsAppVersionOverride(dbPath); err != nil || loaded != "" {
		t.Fatalf("after clear: %q, %v", loaded, err)
	}
	if err := ClearWhatsAppVersionOverride(dbPath); err != nil {
		t.Fatalf("second clear must be a no-op: %v", err)
	}
}

func TestWhatsAppVersionPathHandlesDSN(t *testing.T) {
	if got, want := WhatsAppVersionPath("data/whatsapp.db"), filepath.Join("data", WhatsAppVersionFileName); got != want {
		t.Fatalf("plain path = %q, want %q", got, want)
	}
	got := WhatsAppVersionPath("file:data/whatsapp.db?_pragma=foreign_keys(1)")
	if want := filepath.Join("data", WhatsAppVersionFileName); got != want {
		t.Fatalf("DSN path = %q, want %q", got, want)
	}
}

func TestSaveWhatsAppVersionOverrideRejectsInvalid(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "whatsapp.db")
	for _, version := range []string{"", "2.3000", "two.three.four", "2.3000.0.1", "0.0.0"} {
		if _, err := SaveWhatsAppVersionOverride(dbPath, version, "manual"); err == nil {
			t.Fatalf("%q was accepted", version)
		}
	}
	if _, err := os.Stat(WhatsAppVersionPath(dbPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an invalid version left an override file behind: %v", err)
	}
}

func TestIsWhatsAppClientOutdatedError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("dial tcp: timeout"), false},
		{errors.New("unexpected stream error 405"), true},
		{errors.New("Client Outdated"), true},
	}
	for _, tc := range cases {
		if got := isWhatsAppClientOutdatedError(tc.err); got != tc.want {
			t.Errorf("isWhatsAppClientOutdatedError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestLoadWhatsAppVersionOverrideRejectsMalformed(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "whatsapp.db")
	if err := os.WriteFile(filepath.Join(dir, WhatsAppVersionFileName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWhatsAppVersionOverride(dbPath); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("error = %v, want a parse error", err)
	}
	if err := os.WriteFile(filepath.Join(dir, WhatsAppVersionFileName), []byte(`{"version":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWhatsAppVersionOverride(dbPath); err == nil || !strings.Contains(err.Error(), "no version") {
		t.Fatalf("error = %v, want an empty-version error", err)
	}
}
