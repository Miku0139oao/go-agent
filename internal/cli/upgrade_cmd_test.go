package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newUpgradeTestServer serves a GitHub releases/latest response plus the
// release assets, so runUpgrade can run end to end without the network.
func newUpgradeTestServer(t *testing.T, tag string, assets map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/repos/"+upgradeRepoOwner+"/"+upgradeRepoName+"/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			type asset struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			}
			var list []asset
			for name := range assets {
				list = append(list, asset{Name: name, URL: srv.URL + "/dl/" + name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": tag,
				"assets":   list,
			})
		})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		data, ok := assets[strings.TrimPrefix(r.URL.Path, "/dl/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func tarGzBytes(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipBytes(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func checksumLine(data []byte, name string) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) + "  " + name
}

func TestParseSemver(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"1.2.3", "1.2.3", true},
		{"v1.2.3", "1.2.3", true},
		{"1.2", "1.2.0", true},
		{"1", "1.0.0", true},
		{"  v0.1.0  ", "0.1.0", true},
		{"1.2.3-rc.1", "1.2.3-rc.1", true},
		{"1.2.3+build5", "1.2.3", true},
		{"", "", false},
		{"v", "", false},
		{"dev", "", false},
		{"1.2.3.4", "", false},
		{"1..3", "", false},
		{"1.2.x", "", false},
		{"-1.2.3", "", false},
	}
	for _, c := range cases {
		got, ok := parseSemver(c.in)
		if ok != c.wantOK {
			t.Fatalf("parseSemver(%q) ok = %v, want %v", c.in, ok, c.wantOK)
		}
		if ok && got.String() != c.want {
			t.Fatalf("parseSemver(%q) = %q, want %q", c.in, got.String(), c.want)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.2.0", -1},
		{"0.2.0", "0.1.0", 1},
		{"0.1.0", "v0.1.0", 0},
		{"1.0.0", "0.9.9", 1},
		{"0.1.0-rc.1", "0.1.0", -1},
		{"0.1.0", "0.1.0-rc.1", 1},
		{"0.1.0-rc.1", "0.1.0-rc.2", -1},
		{"0.1.0-rc.2", "0.1.0-rc.10", -1},
		{"0.1.0-2", "0.1.0-10", -1},
		{"0.1.0-alpha", "0.1.0-alpha.1", -1},
		{"0.1.0-alpha.1", "0.1.0-alpha.beta", -1},
		// Numeric identifiers beyond int64 still compare numerically.
		{"0.1.0-999999999999999999999999", "0.1.0-1000000000000000000000000", -1},
		{"0.1.0-1000000000000000000000000", "0.1.0-999999999999999999999999", 1},
		{"0.1.0-123456789012345678901234567890", "0.1.0-123456789012345678901234567891", -1},
	}
	for _, c := range cases {
		av, ok := parseSemver(c.a)
		if !ok {
			t.Fatalf("parseSemver(%q) failed", c.a)
		}
		bv, ok := parseSemver(c.b)
		if !ok {
			t.Fatalf("parseSemver(%q) failed", c.b)
		}
		if got := compareSemver(av, bv); got != c.want {
			t.Fatalf("compareSemver(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestUpgradeAssetName(t *testing.T) {
	cases := []struct {
		goos, goarch, want string
		wantErr            bool
	}{
		{"linux", "amd64", "go-agent_0.2.0_linux_amd64.tar.gz", false},
		{"linux", "arm64", "go-agent_0.2.0_linux_arm64.tar.gz", false},
		{"darwin", "arm64", "go-agent_0.2.0_darwin_arm64.tar.gz", false},
		{"windows", "amd64", "go-agent_0.2.0_windows_amd64.zip", false},
		{"darwin", "amd64", "", true},
		{"windows", "arm64", "", true},
		{"freebsd", "amd64", "", true},
	}
	for _, c := range cases {
		got, err := upgradeAssetName(c.goos, c.goarch, "0.2.0")
		if c.wantErr {
			if err == nil {
				t.Fatalf("upgradeAssetName(%s/%s) succeeded, want error", c.goos, c.goarch)
			}
			continue
		}
		if err != nil {
			t.Fatalf("upgradeAssetName(%s/%s): %v", c.goos, c.goarch, err)
		}
		if got != c.want {
			t.Fatalf("upgradeAssetName(%s/%s) = %q, want %q", c.goos, c.goarch, got, c.want)
		}
	}
}

func TestUpgradeCheckReportsNewerRelease(t *testing.T) {
	srv := newUpgradeTestServer(t, "v0.2.0", nil)
	var out bytes.Buffer
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "0.1.0",
		Check:          true,
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	text := out.String()
	for _, want := range []string{"latest release: v0.2.0", "current version: v0.1.0", "upgrade available: v0.1.0 -> v0.2.0"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestUpgradeCheckDevBuildMentionsForce(t *testing.T) {
	srv := newUpgradeTestServer(t, "v0.2.0", nil)
	var out bytes.Buffer
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "dev",
		Check:          true,
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	if !strings.Contains(out.String(), "--force") {
		t.Fatalf("dev check should mention --force:\n%s", out.String())
	}
}

func TestUpgradeDevBuildRefusesWithoutForce(t *testing.T) {
	srv := newUpgradeTestServer(t, "v0.2.0", nil)
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "dev",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: filepath.Join(t.TempDir(), "go-agent"),
		Out:            new(bytes.Buffer),
	})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("dev build without --force: err = %v, want a --force error", err)
	}
}

func TestUpgradeAlreadyCurrentIsNoop(t *testing.T) {
	srv := newUpgradeTestServer(t, "v0.1.0", nil)
	var out bytes.Buffer
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "0.1.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: filepath.Join(t.TempDir(), "go-agent"),
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	if !strings.Contains(out.String(), "already up to date") {
		t.Fatalf("output missing up-to-date message:\n%s", out.String())
	}
}

func TestUpgradeRejectsChecksumMismatch(t *testing.T) {
	const assetName = "go-agent_0.2.0_linux_amd64.tar.gz"
	archive := tarGzBytes(t, "go-agent", []byte("new-binary"))
	assets := map[string][]byte{
		assetName:       archive,
		"checksums.txt": []byte("deadbeef00  " + assetName + "\n"),
	}
	srv := newUpgradeTestServer(t, "v0.2.0", assets)

	target := filepath.Join(t.TempDir(), "go-agent")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "0.1.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: target,
		Out:            new(bytes.Buffer),
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v, want checksum mismatch", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "old-binary" {
		t.Fatalf("target rewritten after checksum failure: %q", got)
	}
}

func TestUpgradeReplacesBinary(t *testing.T) {
	const assetName = "go-agent_0.2.0_linux_amd64.tar.gz"
	archive := tarGzBytes(t, "go-agent", []byte("new-binary"))
	checksums := checksumLine(archive, assetName) + "\n"
	assets := map[string][]byte{
		assetName:       archive,
		"checksums.txt": []byte(checksums),
	}
	srv := newUpgradeTestServer(t, "v0.2.0", assets)

	target := filepath.Join(t.TempDir(), "go-agent")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "0.1.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		ExecutablePath: target,
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Fatalf("target = %q, want new-binary", got)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("target is not executable: %v", info.Mode())
	}
	if !strings.Contains(out.String(), "Upgraded go-agent v0.1.0 -> v0.2.0") {
		t.Fatalf("output missing upgrade line:\n%s", out.String())
	}
}

// TestReplaceExecutableWindowsPath exercises the rename-aside flow with a
// temp file; it does not need to run on Windows to cover the code path.
func TestReplaceExecutableWindowsPath(t *testing.T) {
	oldStart := startWatchdog
	var (
		startedTarget, startedOld string
		targetAtStart             string
		stops                     []string // target content at every stop call
	)
	startWatchdog = func(target, old string) *upgradeWatchdog {
		startedTarget, startedOld = target, old
		if content, err := os.ReadFile(target); err == nil {
			targetAtStart = string(content)
		}
		return &upgradeWatchdog{stop: func() {
			content := "<unreadable>"
			if raw, err := os.ReadFile(target); err == nil {
				content = string(raw)
			}
			stops = append(stops, content)
		}}
	}
	t.Cleanup(func() { startWatchdog = oldStart })

	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBinary := filepath.Join(dir, "new.exe")
	if err := os.WriteFile(newBinary, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceExecutable(target, newBinary, "windows"); err != nil {
		t.Fatalf("replaceExecutable: %v", err)
	}
	if startedTarget != target {
		t.Fatalf("watchdog target = %q, want %q", startedTarget, target)
	}
	if want := target + ".old"; startedOld != want {
		t.Fatalf("watchdog aside name = %q, want %q", startedOld, want)
	}
	// The watchdog must be live from before the rename-aside until after the
	// new binary lands; otherwise a crash inside that window leaves no target
	// and nothing to restore it. It is stopped exactly once, and that stop
	// happens only after the new binary is in place — an early stop followed
	// by the normal one would leave targetAtStop "new" but len(stops) 2.
	if targetAtStart != "old" {
		t.Fatalf("watchdog started while target held %q, want the old binary", targetAtStart)
	}
	if len(stops) != 1 {
		t.Fatalf("watchdog stopped %d times (%v), want exactly once", len(stops), stops)
	}
	if stops[0] != "new" {
		t.Fatalf("watchdog stopped while target held %q, want the new binary", stops[0])
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Fatalf("target = %q, want new", got)
	}
	old, err := os.ReadFile(target + ".old")
	if err != nil {
		t.Fatalf("old binary not preserved: %v", err)
	}
	if string(old) != "old" {
		t.Fatalf("old = %q, want old", old)
	}
}

func TestCleanupOldBinaryAt(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "go-agent.exe")
	if err := os.WriteFile(exe, []byte("exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe+".old", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe+".old.12345", []byte("unique"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Files that merely start with .old are user files, not aside binaries,
	// even when the suffix begins with a digit. They must survive the sweep:
	// asideName only ever produces ".old.<all-digits>".
	survivors := []string{
		exe + ".old.backup",
		exe + ".old.20240101.bak",
		exe + ".old.2-backup",
		exe + ".old.1.2",
	}
	for _, p := range survivors {
		if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupOldBinaryAt(exe)
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatalf(".old still present: %v", err)
	}
	if _, err := os.Stat(exe + ".old.12345"); !os.IsNotExist(err) {
		t.Fatalf("unique .old.* still present: %v", err)
	}
	for _, p := range survivors {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("cleanup removed a non-aside file %s: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("current executable removed: %v", err)
	}
}

func TestAsideNameFallsBackWhenOldCannotBeRemoved(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	if err := os.WriteFile(target, []byte("exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory cannot be removed by os.Remove, so the fixed
	// .old name is unavailable and asideName must pick a unique one.
	if err := os.MkdirAll(filepath.Join(target+".old", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := asideName(target)
	if err != nil {
		t.Fatalf("asideName: %v", err)
	}
	if old == target+".old" {
		t.Fatalf("asideName reused a blocked .old name")
	}
	if err := os.Rename(target, old); err != nil {
		t.Fatalf("rename to unique aside name: %v", err)
	}
}

func TestWatchdogRestoresMissingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	old := target + ".old"
	if err := os.WriteFile(old, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	runUpgradeWatchdog(target, old, strings.NewReader(""))
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target was not restored: %v", err)
	}
	if string(got) != "old-binary" {
		t.Fatalf("restored content = %q", got)
	}
}

func TestWatchdogLeavesInstalledTargetAlone(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	old := target + ".old"
	if err := os.WriteFile(target, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	runUpgradeWatchdog(target, old, strings.NewReader(""))
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new-binary" {
		t.Fatalf("target changed: %q, %v", got, err)
	}
	oldContent, err := os.ReadFile(old)
	if err != nil || string(oldContent) != "old-binary" {
		t.Fatalf("old changed or removed while target exists: %q, %v", oldContent, err)
	}
}

// TestRestoreOldBinaryRefusesExistingTarget pins the atomic no-replace
// restore: it must report an error and change neither file, so a binary that
// a concurrent installer just put in place is never clobbered. The previous
// Stat-then-Rename implementation returned nil here and overwrote the target.
func TestRestoreOldBinaryRefusesExistingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	old := target + ".old"
	if err := os.WriteFile(target, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := restoreOldBinary(target, old); err == nil {
		t.Fatal("restoreOldBinary overwrote an existing target")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new-binary" {
		t.Fatalf("target changed: %q, %v", got, err)
	}
	oldContent, err := os.ReadFile(old)
	if err != nil || string(oldContent) != "old-binary" {
		t.Fatalf("old changed: %q, %v", oldContent, err)
	}
}

// TestRollbackFailureErrorMentionsWatchdogOnlyWhenStarted pins fix (4): the
// error must only mention a watchdog when one was started, and must always
// leave manual restore guidance.
func TestRollbackFailureErrorMentionsWatchdogOnlyWhenStarted(t *testing.T) {
	installErr := errors.New("install failed")
	rollbackErr := errors.New("rollback failed")
	withWatchdog := rollbackFailureError(installErr, rollbackErr, "target.exe", "target.exe.old", true).Error()
	if !strings.Contains(withWatchdog, "watchdog") || !strings.Contains(withWatchdog, "manually") {
		t.Fatalf("watchdog message lacks watchdog/manual guidance: %s", withWatchdog)
	}
	without := rollbackFailureError(installErr, rollbackErr, "target.exe", "target.exe.old", false).Error()
	if strings.Contains(without, "watchdog") {
		t.Fatalf("no-watchdog message mentions a watchdog: %s", without)
	}
	if !strings.Contains(without, "manually") {
		t.Fatalf("no-watchdog message lacks manual guidance: %s", without)
	}
}

// TestWatchdogWaitsForStdinEOF pins the protocol: the watchdog must not
// restore anything while the parent still holds its stdin open, and must
// restore once the pipe closes.
func TestWatchdogWaitsForStdinEOF(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-agent.exe")
	old := target + ".old"
	if err := os.WriteFile(old, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		runUpgradeWatchdog(target, old, pr)
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("watchdog returned before its stdin reached EOF")
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target restored while the parent still held stdin open: %v", err)
	}

	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watchdog did not finish after stdin closed")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target was not restored after stdin closed: %v", err)
	}
	if string(got) != "old-binary" {
		t.Fatalf("restored content = %q", got)
	}
}

// TestCreateExecutableRefusesExistingPath pins O_EXCL staging in the archive
// extractors: switching back to O_CREATE|O_TRUNC would overwrite the planted
// file and fail this test.
func TestCreateExecutableRefusesExistingPath(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "go-agent")
	if err := os.WriteFile(dest, []byte("pre-existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := createExecutable(dest)
	if err == nil {
		_ = f.Close()
		t.Fatal("createExecutable replaced an existing file; extraction must use O_EXCL")
	}
	got, readErr := os.ReadFile(dest)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "pre-existing" {
		t.Fatalf("existing file was modified: %q", got)
	}
}

func TestExtractRejectsOversizedEntry(t *testing.T) {
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("x"), 2048)
	tarPath := filepath.Join(dir, "go-agent.tar.gz")
	if err := os.WriteFile(tarPath, tarGzBytes(t, "go-agent", payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractBinaryLimited(tarPath, "linux", filepath.Join(dir, "out"), 1024); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("tar limit err = %v, want an exceeds error", err)
	}
	zipPath := filepath.Join(dir, "go-agent.zip")
	if err := os.WriteFile(zipPath, zipBytes(t, "go-agent.exe", payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractBinaryLimited(zipPath, "windows", filepath.Join(dir, "out.exe"), 1024); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("zip limit err = %v, want an exceeds error", err)
	}
}

func TestUpgradeCheckDevWithForceExplainsNoOp(t *testing.T) {
	srv := newUpgradeTestServer(t, "v0.2.0", nil)
	var out bytes.Buffer
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "dev",
		Check:          true,
		Force:          true,
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	if !strings.Contains(out.String(), "nothing was installed") {
		t.Fatalf("check --force should explain the no-op:\n%s", out.String())
	}
}

func TestExtractZipBinary(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "go-agent.zip")
	if err := os.WriteFile(archive, zipBytes(t, "go-agent.exe", []byte("zip-binary")), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "go-agent.exe")
	if err := extractBinary(archive, "windows", dest); err != nil {
		t.Fatalf("extractBinary: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "zip-binary" {
		t.Fatalf("extracted = %q", got)
	}
}

func TestExtractBinaryMissingEntry(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "go-agent.tar.gz")
	if err := os.WriteFile(archive, tarGzBytes(t, "README.md", []byte("docs")), 0o600); err != nil {
		t.Fatal(err)
	}
	err := extractBinary(archive, "linux", filepath.Join(dir, "go-agent"))
	if err == nil || !strings.Contains(err.Error(), "does not contain") {
		t.Fatalf("err = %v, want missing-entry error", err)
	}
}

func TestUpgradeSurfacesAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	err := runUpgrade(context.Background(), upgradeOptions{
		APIBaseURL:     srv.URL,
		CurrentVersion: "0.1.0",
		Check:          true,
		Out:            new(bytes.Buffer),
	})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want an HTTP 403 error", err)
	}
}
