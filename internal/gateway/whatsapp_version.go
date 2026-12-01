package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waStore "go.mau.fi/whatsmeow/store"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// whatsAppOutdatedLoginHint is shown when a QR login is rejected with 405.
const whatsAppOutdatedLoginHint = "whatsapp: the server rejected this client version (405); " +
	"run `go-agent whatsapp version --latest` to check the latest version, then retry"

// WhatsAppVersionFileName is the per-home client-version override, stored next
// to whatsapp.db so it survives binary upgrades.
const WhatsAppVersionFileName = "version-override.json"

// whatsAppVersionSourceManual marks overrides written by `go-agent whatsapp
// version --set`; "auto" marks versions learned from a 405 rejection.
const (
	whatsAppVersionSourceManual = "manual"
	whatsAppVersionSourceAuto   = "auto"
)

// whatsAppVersionOverride is the on-disk format.
type whatsAppVersionOverride struct {
	Version   string    `json:"version"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WhatsAppVersionPath returns the override file for a session database path.
// file: DSNs are reduced to their plain path first.
func WhatsAppVersionPath(dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		dbPath = "whatsapp.db"
	}
	if strings.HasPrefix(dbPath, "file:") {
		dbPath = strings.TrimPrefix(dbPath, "file:")
		if idx := strings.IndexByte(dbPath, '?'); idx >= 0 {
			dbPath = dbPath[:idx]
		}
	}
	return filepath.Join(filepath.Dir(dbPath), WhatsAppVersionFileName)
}

// CurrentWhatsAppVersion reports the client version this process will send.
func CurrentWhatsAppVersion() string { return waStore.GetWAVersion().String() }

// LoadWhatsAppVersionOverride reads the override version, returning "" when no
// override file exists.
func LoadWhatsAppVersionOverride(dbPath string) (string, error) {
	path := WhatsAppVersionPath(dbPath)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("whatsapp: read version override: %w", err)
	}
	var ov whatsAppVersionOverride
	if err := json.Unmarshal(data, &ov); err != nil {
		return "", fmt.Errorf("whatsapp: parse %s: %w", path, err)
	}
	version := strings.TrimSpace(ov.Version)
	if version == "" {
		return "", fmt.Errorf("whatsapp: %s has no version", path)
	}
	return version, nil
}

// ApplyWhatsAppVersionOverride installs the override (when present) as the
// process-wide client version. A malformed override is reported and ignored so
// a bad file can never stop the gateway from starting.
func ApplyWhatsAppVersionOverride(dbPath string, log waLog.Logger) {
	version, err := LoadWhatsAppVersionOverride(dbPath)
	if err != nil {
		if log != nil {
			log.Errorf("%v", err)
		}
		return
	}
	if version == "" {
		return
	}
	parsed, err := waStore.ParseVersion(version)
	if err != nil || parsed.IsZero() {
		if log != nil {
			log.Errorf("whatsapp: invalid version override %q: %v", version, err)
		}
		return
	}
	waStore.SetWAVersion(parsed)
	if log != nil {
		log.Infof("whatsapp: using client version %s from %s", parsed.String(), WhatsAppVersionPath(dbPath))
	}
}

// SaveWhatsAppVersionOverride validates version and atomically writes the
// override file, returning the normalized three-part version.
func SaveWhatsAppVersionOverride(dbPath, version, source string) (string, error) {
	normalized := strings.TrimSpace(version)
	parsed, err := waStore.ParseVersion(normalized)
	if err != nil {
		return "", fmt.Errorf("whatsapp: invalid version %q (want three dot-separated numbers, e.g. 2.3000.1023): %w", version, err)
	}
	if parsed.IsZero() {
		return "", fmt.Errorf("whatsapp: invalid version %q", version)
	}
	normalized = parsed.String()

	path := WhatsAppVersionPath(dbPath)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("whatsapp: create %s: %w", dir, err)
	}
	payload, err := json.MarshalIndent(whatsAppVersionOverride{
		Version:   normalized,
		Source:    strings.TrimSpace(source),
		UpdatedAt: time.Now().UTC(),
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("whatsapp: encode version override: %w", err)
	}
	payload = append(payload, '\n')
	tmp, err := os.CreateTemp(dir, ".version-*.tmp")
	if err != nil {
		return "", fmt.Errorf("whatsapp: create temp override: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("whatsapp: write version override: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("whatsapp: sync version override: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("whatsapp: close version override: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", fmt.Errorf("whatsapp: replace %s: %w", path, err)
	}
	committed = true
	return normalized, nil
}

// ClearWhatsAppVersionOverride removes the override file. A missing file is
// not an error.
func ClearWhatsAppVersionOverride(dbPath string) error {
	path := WhatsAppVersionPath(dbPath)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("whatsapp: remove %s: %w", path, err)
	}
	return nil
}

// FetchLatestWhatsAppVersion queries web.whatsapp.com for the current web
// client version.
func FetchLatestWhatsAppVersion(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client := &http.Client{Timeout: 20 * time.Second}
	latest, err := whatsmeow.GetLatestVersion(ctx, client)
	if err != nil {
		return "", fmt.Errorf("whatsapp: fetch latest version: %w", err)
	}
	if latest == nil || latest.IsZero() {
		return "", errors.New("whatsapp: latest version response was empty")
	}
	return latest.String(), nil
}

// refreshWhatsAppVersion fetches the latest web version, persists it as an
// auto override and installs it in this process.
func refreshWhatsAppVersion(ctx context.Context, dbPath string) error {
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	version, err := FetchLatestWhatsAppVersion(fetchCtx)
	if err != nil {
		return err
	}
	if version == CurrentWhatsAppVersion() {
		return fmt.Errorf("whatsapp: the server still rejects client version %s", version)
	}
	if _, err := SaveWhatsAppVersionOverride(dbPath, version, whatsAppVersionSourceAuto); err != nil {
		return err
	}
	ApplyWhatsAppVersionOverride(dbPath, nil)
	return nil
}

// updateWhatsAppVersion performs the single 405 auto-update attempt allowed per
// Start. It reports whether the process version changed.
func (a *WhatsAppAdapter) updateWhatsAppVersion(ctx context.Context) bool {
	if a.versionRecovery.Swap(true) {
		return false
	}
	if err := refreshWhatsAppVersion(ctx, a.dbPath); err != nil {
		a.warnf("%v", err)
		return false
	}
	a.warnf("whatsapp: switched client version to %s (%s)", CurrentWhatsAppVersion(), WhatsAppVersionPath(a.dbPath))
	return true
}

// recoverOutdatedClient handles events.ClientOutdated: update the client
// version, then reconnect once. If recovery fails the adapter stops so the
// service manager can retry later.
func (a *WhatsAppAdapter) recoverOutdatedClient(ctx context.Context) {
	a.mu.Lock()
	client := a.client
	stop := a.stop
	a.mu.Unlock()
	if client == nil {
		return
	}
	if !a.updateWhatsAppVersion(ctx) {
		if stop != nil {
			stop.close()
		}
		return
	}
	client.Disconnect()
	if err := client.Connect(); err != nil {
		a.warnf("whatsapp: reconnect after version update failed: %v", err)
		if stop != nil {
			stop.close()
		}
		return
	}
	a.warnf("whatsapp: reconnected with client version %s", CurrentWhatsAppVersion())
}

// isWhatsAppClientOutdatedError reports whether a connect error looks like the
// server's 405 rejection that can arrive before the ClientOutdated event.
func isWhatsAppClientOutdatedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "405") || strings.Contains(msg, "outdated")
}
