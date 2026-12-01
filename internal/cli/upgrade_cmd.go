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
	// upgradeMaxAssetSize bounds the downloaded archive (and therefore the
	// extracted binary); a release asset should be a few megabytes.
	upgradeMaxAssetSize = 256 << 20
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
		Use:   "upgrade",
		Short: "Upgrade go-agent to the latest GitHub release",
		Long: `Download the latest release for this platform, verify it against the
release's checksums.txt, and atomically replace the running binary.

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
			fmt.Fprintf(out, "current build is %q (source build); re-run with --force to install %s\n", opts.CurrentVersion, latestLabel)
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
	name := "go-agent"
	if goos == "windows" {
		name = "go-agent.exe"
	}
	if goos == "windows" {
		return extractZipBinary(archivePath, name, dest)
	}
	return extractTarGzBinary(archivePath, name, dest)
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

func extractTarGzBinary(archivePath, name, dest string) error {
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
		if _, err := io.Copy(out, tr); err != nil {
			_ = out.Close()
			return fmt.Errorf("upgrade: extract binary: %w", err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("upgrade: write binary: %w", err)
		}
		return nil
	}
	return fmt.Errorf("upgrade: archive does not contain %s", name)
}

func extractZipBinary(archivePath, name, dest string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("upgrade: open archive: %w", err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || path.Base(zf.Name) != name {
			continue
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
		_, copyErr := io.Copy(out, rc)
		_ = rc.Close()
		if copyErr != nil {
			_ = out.Close()
			return fmt.Errorf("upgrade: extract binary: %w", copyErr)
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
	staged := filepath.Join(dir, "."+filepath.Base(target)+".upgrade."+strconv.Itoa(os.Getpid()))
	if err := copyFile(newBinary, staged); err != nil {
		return fmt.Errorf("upgrade: stage new binary next to %s: %w", target, err)
	}
	defer os.Remove(staged)

	if goos == "windows" {
		old := target + ".old"
		_ = os.Remove(old)
		if err := os.Rename(target, old); err != nil {
			return fmt.Errorf("upgrade: rename the running binary aside: %w", err)
		}
		if err := os.Rename(staged, target); err != nil {
			// Roll back so the installation keeps working.
			if rollbackErr := os.Rename(old, target); rollbackErr != nil {
				return fmt.Errorf("upgrade: install new binary (%v) and rollback failed (%v); restore %s manually from %s", err, rollbackErr, target, old)
			}
			return fmt.Errorf("upgrade: install new binary: %w", err)
		}
		return nil
	}
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("upgrade: replace %s: %w", target, err)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, 0o755)
}

// cleanupOldBinary removes the ".old" file left behind by a Windows
// self-upgrade. It is best effort and safe on every platform.
func cleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, resolveErr := filepath.EvalSymlinks(exe); resolveErr == nil {
		exe = resolved
	}
	cleanupOldBinaryAt(exe)
}

func cleanupOldBinaryAt(exe string) {
	_ = os.Remove(exe + ".old")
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
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	case a.pre < b.pre:
		return -1
	default:
		return 1
	}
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
