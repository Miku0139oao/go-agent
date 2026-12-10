package cli

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	upgradeRepoOwner = "Miku0139oao"
	upgradeRepoName  = "go-agent"
	upgradeAPIBase   = "https://api.github.com"
	// UpgradeWatchdogArg is the hidden argv[1] used to re-exec this binary as
	// the Windows swap watchdog; cmd/agent intercepts it before Cobra.
	UpgradeWatchdogArg = "__upgrade_watchdog"
	// upgradeMaxAssetSize bounds the downloaded archive only; the extracted
	// executable is bounded separately by upgradeMaxBinarySize.
	upgradeMaxAssetSize = 256 << 20
	// upgradeMaxBinarySize caps the extracted executable so a decompression
	// bomb cannot fill the disk.
	upgradeMaxBinarySize = 256 << 20
)

// upgradeOptions carries the injectable pieces of `go-agent upgrade` so tests
// can drive it against httptest servers and temporary executables.
type upgradeOptions struct {
	APIBaseURL     string
	CurrentVersion string
	GOOS           string
	GOARCH         string
	ExecutablePath string
	HTTPClient     *http.Client
	Check          bool
	Force          bool
	Out            io.Writer
}

func newUpgradeCmd() *cobra.Command {
	var (
		check bool
		force bool
	)
	cmd := &cobra.Command{
		Use:     "upgrade",
		Aliases: []string{"update"},
		Short:   "Upgrade go-agent to the latest GitHub release (alias: update)",
		Long: `Download the latest release for this platform, verify it against the
release's checksums.txt, and atomically replace the running binary.
"go-agent update" is an alias of this command.

Source builds report their version as "dev" and refuse to upgrade unless
--force is passed. On Windows the running executable is first renamed to
".old", the new binary is written in its place, and any leftover ".old" file
is removed on the next start. Use --check to only report whether a newer
release exists.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUpgrade(cmd.Context(), upgradeOptions{
				CurrentVersion: BuildVersion,
				Check:          check,
				Force:          force,
				Out:            cmd.OutOrStdout(),
			})
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report whether a newer release exists")
	cmd.Flags().BoolVar(&force, "force", false, "upgrade even from a dev build or when already up to date")
	return cmd
}

// upgradeHTTPClient is the client used for the API query and the asset
// download. Downloads of a release archive can be slow on a poor connection.
func upgradeHTTPClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Minute}
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// runUpgrade implements the upgrade command.
func runUpgrade(ctx context.Context, opts upgradeOptions) error {
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	if opts.APIBaseURL == "" {
		opts.APIBaseURL = upgradeAPIBase
	}
	if opts.CurrentVersion == "" {
		opts.CurrentVersion = BuildVersion
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	client := opts.HTTPClient
	if client == nil {
		client = upgradeHTTPClient()
	}

	release, err := fetchLatestRelease(ctx, client, opts.APIBaseURL)
	if err != nil {
		return err
	}
	latest, ok := parseSemver(release.TagName)
	if !ok {
		return fmt.Errorf("upgrade: release tag %q is not a semantic version", release.TagName)
	}
	latestLabel := "v" + latest.String()

	current, currentOK := parseSemver(opts.CurrentVersion)
	devBuild := !currentOK

	if opts.Check {
		fmt.Fprintf(out, "latest release: %s\n", latestLabel)
		if devBuild {
			if opts.Force {
				fmt.Fprintf(out, "current build is %q (source build); --check only reports, so nothing was installed; re-run without --check to install %s\n", opts.CurrentVersion, latestLabel)
			} else {
				fmt.Fprintf(out, "current build is %q (source build); re-run with --force to install %s\n", opts.CurrentVersion, latestLabel)
			}
			return nil
		}
		fmt.Fprintf(out, "current version: v%s\n", current.String())
		if compareSemver(latest, current) <= 0 {
			fmt.Fprintln(out, "go-agent is up to date")
			return nil
		}
		fmt.Fprintf(out, "upgrade available: v%s -> %s\n", current.String(), latestLabel)
		return nil
	}

	if devBuild {
		if !opts.Force {
			return fmt.Errorf("upgrade: current build is %q (source build); re-run with --force to install %s", opts.CurrentVersion, latestLabel)
		}
	} else if compareSemver(latest, current) <= 0 && !opts.Force {
		fmt.Fprintf(out, "go-agent v%s is already up to date (latest %s)\n", current.String(), latestLabel)
		return nil
	}

	version := strings.TrimPrefix(release.TagName, "v")
	assetName, err := upgradeAssetName(goos, goarch, version)
	if err != nil {
		return err
	}
	asset, ok := findReleaseAsset(release, assetName)
	if !ok {
		return fmt.Errorf("upgrade: release %s has no asset %s", release.TagName, assetName)
	}
	checksums, ok := findReleaseAsset(release, "checksums.txt")
	if !ok {
		return fmt.Errorf("upgrade: release %s has no checksums.txt", release.TagName)
	}

	execPath := opts.ExecutablePath
	if execPath == "" {
		execPath, err = os.Executable()
		if err != nil {
			return fmt.Errorf("upgrade: locate the running executable: %w", err)
		}
	}
	if resolved, resolveErr := filepath.EvalSymlinks(execPath); resolveErr == nil {
		execPath = resolved
	}

	tmp, err := os.MkdirTemp("", "go-agent-upgrade-*")
	if err != nil {
		return fmt.Errorf("upgrade: create temp directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	archivePath := filepath.Join(tmp, assetName)
	if err := downloadFile(ctx, client, asset.BrowserDownloadURL, archivePath, upgradeMaxAssetSize); err != nil {
		return fmt.Errorf("upgrade: download %s: %w", assetName, err)
	}
	checksumsBody, err := downloadBytes(ctx, client, checksums.BrowserDownloadURL, 1<<20)
	if err != nil {
		return fmt.Errorf("upgrade: download checksums.txt: %w", err)
	}
	if err := verifyChecksum(archivePath, checksumsBody, assetName); err != nil {
		return err
	}

	extracted := filepath.Join(tmp, "go-agent")
	if goos == "windows" {
		extracted += ".exe"
	}
	if err := extractBinary(archivePath, goos, extracted); err != nil {
		return err
	}
	if err := replaceExecutable(execPath, extracted, goos); err != nil {
		return err
	}

	if devBuild {
		fmt.Fprintf(out, "Installed %s at %s (replacing the dev build). Restart go-agent to use it.\n", latestLabel, execPath)
	} else {
		fmt.Fprintf(out, "Upgraded go-agent v%s -> %s at %s. Restart go-agent to use the new binary.\n",
			current.String(), latestLabel, execPath)
	}
	return nil
}

// fetchLatestRelease queries the GitHub releases API.
func fetchLatestRelease(ctx context.Context, client *http.Client, apiBase string) (githubRelease, error) {
	url := strings.TrimRight(apiBase, "/") + "/repos/" + upgradeRepoOwner + "/" + upgradeRepoName + "/releases/latest"
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return githubRelease{}, fmt.Errorf("upgrade: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "go-agent-upgrade")
	resp, err := client.Do(req)
	if err != nil {
		return githubRelease{}, fmt.Errorf("upgrade: query latest release: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return githubRelease{}, fmt.Errorf("upgrade: read release response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return githubRelease{}, fmt.Errorf("upgrade: latest release query returned %s: %s",
			resp.Status, strings.TrimSpace(firstLine(string(body))))
	}
	var release githubRelease
	if err := json.Unmarshal(body, &release); err != nil {
		return githubRelease{}, fmt.Errorf("upgrade: decode release response: %w", err)
	}
	if strings.TrimSpace(release.TagName) == "" {
		return githubRelease{}, errors.New("upgrade: release response has no tag name")
	}
	return release, nil
}

// findReleaseAsset returns the named asset.
func findReleaseAsset(release githubRelease, name string) (githubAsset, bool) {
	for _, a := range release.Assets {
		if a.Name == name && strings.TrimSpace(a.BrowserDownloadURL) != "" {
			return a, true
		}
	}
	return githubAsset{}, false
}

// upgradeAssetName maps the platform to the GoReleaser archive name.
func upgradeAssetName(goos, goarch, version string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64", "linux/arm64", "darwin/arm64", "windows/amd64":
	default:
		return "", fmt.Errorf("upgrade: no published builds for %s/%s", goos, goarch)
	}
	if goos == "windows" {
		return fmt.Sprintf("go-agent_%s_windows_amd64.zip", version), nil
	}
	return fmt.Sprintf("go-agent_%s_%s_%s.tar.gz", version, goos, goarch), nil
}

// downloadFile streams url into dest, refusing bodies over limit bytes.
func downloadFile(ctx context.Context, client *http.Client, url, dest string, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "go-agent-upgrade")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	written, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if written > limit {
		return fmt.Errorf("response exceeds %d bytes", limit)
	}
	return nil
}

// downloadBytes fetches a small document.
func downloadBytes(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "go-agent-upgrade")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}

// verifyChecksum compares the file's SHA-256 with its checksums.txt entry.
func verifyChecksum(file string, checksums []byte, name string) error {
	expected := ""
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("upgrade: checksums.txt has no entry for %s", name)
	}
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("upgrade: open downloaded archive: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("upgrade: hash downloaded archive: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("upgrade: checksum mismatch for %s (expected %s, got %s)", name, expected, actual)
	}
	return nil
}

// extractBinary writes the go-agent executable from the release archive to
// dest. Only an entry whose base name matches is read; nothing else from the
// archive touches the filesystem.
func extractBinary(archivePath, goos, dest string) error {
	return extractBinaryLimited(archivePath, goos, dest, upgradeMaxBinarySize)
}

// extractBinaryLimited is extractBinary with an explicit decompressed-size
// cap; tests use a small limit to exercise bomb rejection.
func extractBinaryLimited(archivePath, goos, dest string, limit int64) error {
	name := "go-agent"
	if goos == "windows" {
		name = "go-agent.exe"
		return extractZipBinary(archivePath, name, dest, limit)
	}
	return extractTarGzBinary(archivePath, name, dest, limit)
}

func createExecutable(dest string) (*os.File, error) {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o755); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func extractTarGzBinary(archivePath, name, dest string, limit int64) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("upgrade: open archive: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("upgrade: read archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("upgrade: read archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || path.Base(hdr.Name) != name {
			continue
		}
		out, err := createExecutable(dest)
		if err != nil {
			return fmt.Errorf("upgrade: create binary: %w", err)
		}
		written, copyErr := io.Copy(out, io.LimitReader(tr, limit+1))
		if copyErr != nil {
			_ = out.Close()
			return fmt.Errorf("upgrade: extract binary: %w", copyErr)
		}
		if written > limit {
			_ = out.Close()
			return fmt.Errorf("upgrade: archive entry %s exceeds %d bytes", name, limit)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("upgrade: write binary: %w", err)
		}
		return nil
	}
	return fmt.Errorf("upgrade: archive does not contain %s", name)
}

func extractZipBinary(archivePath, name, dest string, limit int64) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("upgrade: open archive: %w", err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || path.Base(zf.Name) != name {
			continue
		}
		if limit >= 0 && zf.UncompressedSize64 > uint64(limit) {
			return fmt.Errorf("upgrade: archive entry %s exceeds %d bytes", name, limit)
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("upgrade: read archive: %w", err)
		}
		out, err := createExecutable(dest)
		if err != nil {
			_ = rc.Close()
			return fmt.Errorf("upgrade: create binary: %w", err)
		}
		written, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
		_ = rc.Close()
		if copyErr != nil {
			_ = out.Close()
			return fmt.Errorf("upgrade: extract binary: %w", copyErr)
		}
		if written > limit {
			_ = out.Close()
			return fmt.Errorf("upgrade: archive entry %s exceeds %d bytes", name, limit)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("upgrade: write binary: %w", err)
		}
		return nil
	}
	return fmt.Errorf("upgrade: archive does not contain %s", name)
}

// replaceExecutable atomically swaps the binary at target with newBinary.
// Windows cannot overwrite a running executable, so the old file is renamed
// aside first; the caller removes the leftover .old on the next start.
func replaceExecutable(target, newBinary, goos string) error {
	dir := filepath.Dir(target)
	staged, err := stageBinary(dir, filepath.Base(target), newBinary)
	if err != nil {
		return fmt.Errorf("upgrade: stage new binary next to %s: %w", target, err)
	}
	defer os.Remove(staged)

	if goos == "windows" {
		old, err := asideName(target)
		if err != nil {
			return err
		}
		// Keep a watchdog alive across the two-rename window: if this
		// process dies after moving the target aside but before the new
		// binary lands, the watchdog restores the old executable.
		watchdog := startWatchdog(target, old)
		if err := os.Rename(target, old); err != nil {
			stopUpgradeWatchdog(watchdog)
			return fmt.Errorf("upgrade: rename the running binary aside: %w", err)
		}
		if err := os.Rename(staged, target); err != nil {
			// Roll back so the installation keeps working.
			if rollbackErr := os.Rename(old, target); rollbackErr != nil {
				stopUpgradeWatchdog(watchdog)
				return rollbackFailureError(err, rollbackErr, target, old, watchdog != nil)
			}
			stopUpgradeWatchdog(watchdog)
			return fmt.Errorf("upgrade: install new binary: %w", err)
		}
		stopUpgradeWatchdog(watchdog)
		return nil
	}
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("upgrade: replace %s: %w", target, err)
	}
	return nil
}

// rollbackFailureError reports an install whose rollback also failed. Only a
// started watchdog is mentioned, and only as having attempted the restore:
// its own error is discarded, so the operator may still need to act.
func rollbackFailureError(installErr, rollbackErr error, target, old string, watchdogStarted bool) error {
	if watchdogStarted {
		return fmt.Errorf("upgrade: install new binary (%v) and rollback failed (%v); a watchdog attempted to restore %s from %s and its own error is not checked, so restore it manually if it is still missing", installErr, rollbackErr, target, old)
	}
	return fmt.Errorf("upgrade: install new binary (%v) and rollback failed (%v); restore %s to %s manually", installErr, rollbackErr, old, target)
}

// asideName picks the name the running binary is renamed to. The fixed
// ".old" name is reused when possible; when a previous upgrade's .old is
// still mapped by another running go-agent, it falls back to a unique name.
func asideName(target string) (string, error) {
	old := target + ".old"
	err := os.Remove(old)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return old, nil
	}
	return target + ".old." + strconv.Itoa(os.Getpid()), nil
}

// stageBinary writes src into an exclusively-created temporary file in dir.
// os.CreateTemp uses O_EXCL, so a pre-planted symlink or hard link at the
// chosen path can never be followed, and the file is synced before the
// rename so a crash cannot publish an empty binary.
func stageBinary(dir, base, src string) (string, error) {
	out, err := os.CreateTemp(dir, "."+base+".upgrade-*")
	if err != nil {
		return "", err
	}
	staged := out.Name()
	fail := func(err error) (string, error) {
		_ = out.Close()
		_ = os.Remove(staged)
		return "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return fail(err)
	}
	defer in.Close()
	if _, err := io.Copy(out, in); err != nil {
		return fail(err)
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Chmod(0o755); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	return staged, nil
}

// cleanupOldBinary removes the artifacts of a previous Windows self-upgrade
// (the renamed-aside binary) and always sweeps staged files left by an
// interrupted upgrade. It runs before Cobra dispatches any command.
func cleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, resolveErr := filepath.EvalSymlinks(exe); resolveErr == nil {
		exe = resolved
	}
	sweepStagedUpgrades(exe)
	if runtime.GOOS == "windows" {
		cleanupOldBinaryAt(exe)
	}
}

// sweepStagedUpgrades removes staging files older than an hour, so a
// concurrent upgrade's in-flight file is never touched.
func sweepStagedUpgrades(exe string) {
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(exe), "."+filepath.Base(exe)+".upgrade-*"))
	if err != nil {
		return
	}
	for _, p := range matches {
		info, statErr := os.Stat(p)
		if statErr != nil || info.IsDir() || time.Since(info.ModTime()) < time.Hour {
			continue
		}
		_ = os.Remove(p)
	}
}

func cleanupOldBinaryAt(exe string) {
	_ = os.Remove(exe + ".old")
	// A previous upgrade may have used a unique aside name (when the fixed
	// .old was still mapped by a running process); sweep those too. asideName
	// only ever appends a numeric PID, so require the whole suffix to be
	// digits instead of deleting unrelated user files such as
	// "<exe>.old.backup" or a rotated "<exe>.old.20240101.bak" (the glob's
	// trailing * alone would accept those).
	matches, err := filepath.Glob(exe + ".old.[0-9]*")
	if err != nil {
		return
	}
	prefix := exe + ".old."
	for _, p := range matches {
		if !isNumericIdentifier(strings.TrimPrefix(p, prefix)) {
			continue
		}
		info, statErr := os.Stat(p)
		if statErr != nil || info.IsDir() {
			continue
		}
		_ = os.Remove(p)
	}
}

// semver is a minimal semantic version: numeric major.minor.patch plus an
// optional prerelease string (a prerelease sorts before the release).
type semver struct {
	major, minor, patch int
	pre                 string
}

func (v semver) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	if v.pre != "" {
		s += "-" + v.pre
	}
	return s
}

// parseSemver accepts "1", "1.2", "1.2.3", each with an optional leading "v"
// and an optional prerelease suffix.
func parseSemver(s string) (semver, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}
	if i := strings.IndexAny(s, "+"); i >= 0 {
		s = s[:i]
	}
	pre := ""
	if i := strings.Index(s, "-"); i >= 0 {
		pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return semver{}, false
	}
	nums := [3]int{}
	for i, p := range parts {
		if p == "" {
			return semver{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, true
}

// compareSemver returns -1, 0 or 1 for a<b, a==b, a>b.
func compareSemver(a, b semver) int {
	if c := compareInt(a.major, b.major); c != 0 {
		return c
	}
	if c := compareInt(a.minor, b.minor); c != 0 {
		return c
	}
	if c := compareInt(a.patch, b.patch); c != 0 {
		return c
	}
	return comparePrerelease(a.pre, b.pre)
}

// comparePrerelease orders prerelease strings per SemVer 2.0.0 section 11:
// dot-separated identifiers, numeric identifiers numerically and before
// alphanumeric ones, and a shorter identifier list sorts before a longer one
// when all shared identifiers are equal.
func comparePrerelease(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if c := comparePrereleaseIdentifier(as[i], bs[i]); c != 0 {
			return c
		}
	}
	return compareInt(len(as), len(bs))
}

func comparePrereleaseIdentifier(a, b string) int {
	aNumeric := isNumericIdentifier(a)
	bNumeric := isNumericIdentifier(b)
	switch {
	case aNumeric && bNumeric:
		// Compare arbitrary-length digit strings as numbers: strip leading
		// zeros, then the longer number is larger and equal lengths compare
		// lexically (exact well beyond strconv.Atoi's int range).
		an := strings.TrimLeft(a, "0")
		bn := strings.TrimLeft(b, "0")
		if c := compareInt(len(an), len(bn)); c != 0 {
			return c
		}
		switch {
		case an < bn:
			return -1
		case an > bn:
			return 1
		default:
			return 0
		}
	case aNumeric:
		return -1 // numeric identifiers sort before alphanumeric ones
	case bNumeric:
		return 1
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// isNumericIdentifier reports whether s consists only of ASCII digits, the
// SemVer 2.0.0 definition of a numeric prerelease identifier.
func isNumericIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
