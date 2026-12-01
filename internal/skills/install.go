package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Defaults for InstallOptions.
const (
	defaultArchiveBaseURL     = "https://codeload.github.com"
	defaultMaxArchiveBytes    = int64(10 << 20) // 10 MiB
	defaultMaxFiles           = 200
	defaultArchiveHTTPTimeout = 30 * time.Second
	archiveUserAgent          = "go-agent-skills-installer"
)

// Sentinel errors for GitHub installation.
var (
	// ErrInvalidSource reports a malformed or unsupported GitHub source string.
	ErrInvalidSource = errors.New("skills: invalid GitHub source")
	// ErrUnsafeArchive reports an archive entry that could escape the target
	// directory (absolute paths, "..", symlinks, device nodes, ...).
	ErrUnsafeArchive = errors.New("skills: unsafe archive entry")
	// ErrArchiveTooLarge reports a download or extraction that exceeds the
	// configured byte or file-count limits.
	ErrArchiveTooLarge = errors.New("skills: archive exceeds limits")
	// ErrNoSkills reports an archive (or sub-path) without any SKILL.md.
	ErrNoSkills = errors.New("skills: no SKILL.md found in source")
	// ErrLintWarnings reports a refused install because lint flagged content
	// and AllowWarnings was false.
	ErrLintWarnings = errors.New("skills: lint warnings present")

	errArchiveNotFound = errors.New("skills: archive not found")
)

var (
	githubOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	githubRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	githubRefRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,254}$`)
	subpathSegRE  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// GitHubSpec identifies a GitHub repository (and optionally a git ref and a
// sub-path inside it) that holds one or more skills.
type GitHubSpec struct {
	Owner   string
	Repo    string
	Ref     string
	Subpath string
}

// ParseGitHubSource parses the supported GitHub source forms:
//
//	owner/repo
//	owner/repo/sub/path
//	https://github.com/owner/repo[.git][/]
//	https://github.com/owner/repo/tree/<ref>[/<subpath>]
//	https://github.com/owner/repo/blob/<ref>/<subpath>/SKILL.md
//
// The blob form strips the trailing SKILL.md so the parent skill directory is
// installed. Owner, repository, ref and sub-path components are validated
// strictly; "..", whitespace, queries and fragments are rejected.
func ParseGitHubSource(source string) (GitHubSpec, error) {
	src := strings.TrimSpace(source)
	if src == "" {
		return GitHubSpec{}, fmt.Errorf("%w: empty source", ErrInvalidSource)
	}
	if strings.ContainsRune(src, '\x00') {
		return GitHubSpec{}, fmt.Errorf("%w: %q contains a NUL byte", ErrInvalidSource, source)
	}
	if strings.IndexFunc(src, unicode.IsSpace) >= 0 {
		return GitHubSpec{}, fmt.Errorf("%w: %q must not contain whitespace", ErrInvalidSource, source)
	}

	if hasURLPrefix(src) {
		return parseGitHubURL(source, src)
	}
	return parseGitHubShorthand(source, src)
}

func hasURLPrefix(src string) bool {
	lower := strings.ToLower(src)
	switch {
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		return true
	case strings.HasPrefix(lower, "github.com/"), strings.HasPrefix(lower, "www.github.com/"):
		return true
	}
	return false
}

func parseGitHubURL(raw, src string) (GitHubSpec, error) {
	candidate := src
	lower := strings.ToLower(src)
	if strings.HasPrefix(lower, "github.com/") || strings.HasPrefix(lower, "www.github.com/") {
		candidate = "https://" + src
	}

	u, err := url.Parse(candidate)
	if err != nil {
		return GitHubSpec{}, fmt.Errorf("%w: %q: %v", ErrInvalidSource, raw, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return GitHubSpec{}, fmt.Errorf("%w: %q must use https", ErrInvalidSource, raw)
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return GitHubSpec{}, fmt.Errorf("%w: %q must point at github.com", ErrInvalidSource, raw)
	}
	if u.User != nil {
		return GitHubSpec{}, fmt.Errorf("%w: %q must not contain credentials", ErrInvalidSource, raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return GitHubSpec{}, fmt.Errorf("%w: %q must not contain a query or fragment", ErrInvalidSource, raw)
	}

	segments, err := splitPathSegments(u.Path)
	if err != nil {
		return GitHubSpec{}, fmt.Errorf("%w: %q: %v", ErrInvalidSource, raw, err)
	}
	if len(segments) < 2 {
		return GitHubSpec{}, fmt.Errorf("%w: %q must include an owner and repository", ErrInvalidSource, raw)
	}

	spec := GitHubSpec{
		Owner: segments[0],
		Repo:  strings.TrimSuffix(segments[1], ".git"),
	}
	rest := segments[2:]
	if len(rest) > 0 {
		switch rest[0] {
		case "tree":
			if len(rest) < 2 {
				return GitHubSpec{}, fmt.Errorf("%w: %q is missing a ref after /tree/", ErrInvalidSource, raw)
			}
			spec.Ref = rest[1]
			spec.Subpath = strings.Join(rest[2:], "/")
		case "blob":
			if len(rest) < 3 {
				return GitHubSpec{}, fmt.Errorf("%w: %q must point at a %s file", ErrInvalidSource, raw, SkillFileName)
			}
			spec.Ref = rest[1]
			blob := strings.Join(rest[2:], "/")
			switch {
			case blob == SkillFileName:
				blob = ""
			case strings.HasSuffix(blob, "/"+SkillFileName):
				blob = strings.TrimSuffix(blob, "/"+SkillFileName)
			default:
				return GitHubSpec{}, fmt.Errorf("%w: %q must point at a %s file", ErrInvalidSource, raw, SkillFileName)
			}
			spec.Subpath = blob
		default:
			return GitHubSpec{}, fmt.Errorf("%w: %q: unsupported GitHub URL path (expected /tree/ or /blob/)", ErrInvalidSource, raw)
		}
	}
	return finalizeSpec(raw, spec)
}

func parseGitHubShorthand(raw, src string) (GitHubSpec, error) {
	src = strings.TrimRight(src, "/")
	segments := strings.Split(src, "/")
	if len(segments) < 2 {
		return GitHubSpec{}, fmt.Errorf("%w: %q must be owner/repo[/sub/path]", ErrInvalidSource, raw)
	}
	for _, seg := range segments {
		if err := validateSegment(seg); err != nil {
			return GitHubSpec{}, fmt.Errorf("%w: %q: %v", ErrInvalidSource, raw, err)
		}
	}
	spec := GitHubSpec{
		Owner: segments[0],
		Repo:  strings.TrimSuffix(segments[1], ".git"),
	}
	if len(segments) > 2 {
		spec.Subpath = strings.Join(segments[2:], "/")
	}
	return finalizeSpec(raw, spec)
}

func finalizeSpec(raw string, spec GitHubSpec) (GitHubSpec, error) {
	if !githubOwnerRE.MatchString(spec.Owner) {
		return GitHubSpec{}, fmt.Errorf("%w: %q has an invalid owner %q", ErrInvalidSource, raw, spec.Owner)
	}
	if !githubRepoRE.MatchString(spec.Repo) || spec.Repo == "." || spec.Repo == ".." || strings.Contains(spec.Repo, "..") {
		return GitHubSpec{}, fmt.Errorf("%w: %q has an invalid repository %q", ErrInvalidSource, raw, spec.Repo)
	}
	if spec.Ref != "" {
		if !githubRefRE.MatchString(spec.Ref) || strings.Contains(spec.Ref, "..") {
			return GitHubSpec{}, fmt.Errorf("%w: %q has an invalid ref %q", ErrInvalidSource, raw, spec.Ref)
		}
	}
	subpath, err := normalizeSubpath(spec.Subpath)
	if err != nil {
		return GitHubSpec{}, fmt.Errorf("%w: %q: %v", ErrInvalidSource, raw, err)
	}
	spec.Subpath = subpath
	return spec, nil
}

func splitPathSegments(p string) ([]string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil, nil
	}
	segments := strings.Split(p, "/")
	for _, seg := range segments {
		if err := validateSegment(seg); err != nil {
			return nil, err
		}
	}
	return segments, nil
}

func validateSegment(seg string) error {
	switch seg {
	case "", ".", "..":
		return fmt.Errorf("illegal path segment %q", seg)
	}
	if strings.Contains(seg, "..") {
		return fmt.Errorf("illegal path segment %q", seg)
	}
	if strings.ContainsAny(seg, "\\:?#%") {
		return fmt.Errorf("illegal path segment %q", seg)
	}
	if strings.IndexFunc(seg, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("illegal path segment %q", seg)
	}
	return nil
}

func normalizeSubpath(subpath string) (string, error) {
	subpath = strings.Trim(strings.TrimSpace(subpath), "/")
	if subpath == "" {
		return "", nil
	}
	if strings.Contains(subpath, "\\") {
		return "", fmt.Errorf("sub-path %q must use forward slashes", subpath)
	}
	for _, seg := range strings.Split(subpath, "/") {
		if !subpathSegRE.MatchString(seg) || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return "", fmt.Errorf("sub-path segment %q is not a valid slug", seg)
		}
	}
	return subpath, nil
}

// InstallOptions configures InstallFromGitHub. Zero values select the
// documented defaults.
type InstallOptions struct {
	// Category places every installed skill under this category folder inside
	// primaryDir. Leave empty to install directly under primaryDir.
	Category string
	// Overwrite replaces an existing skill directory with the same name.
	Overwrite bool
	// AllowWarnings installs content that LintContent flags and returns the
	// warnings instead of refusing the install.
	AllowWarnings bool
	// HTTPClient downloads the archive. Defaults to a client with a 30s timeout.
	HTTPClient *http.Client
	// ArchiveBaseURL is the tarball host. Defaults to codeload.github.com and
	// is injectable for tests.
	ArchiveBaseURL string
	// MaxArchiveBytes caps the compressed download and the total uncompressed
	// content. Defaults to 10 MiB.
	MaxArchiveBytes int64
	// MaxFiles caps the number of regular files read from the archive.
	// Defaults to 200.
	MaxFiles int
}

// InstalledSkill describes one skill written by InstallFromGitHub.
type InstalledSkill struct {
	Name        string   `json:"name"`
	Category    string   `json:"category,omitempty"`
	Description string   `json:"description"`
	Dir         string   `json:"dir"`
	Files       int      `json:"files"`
	Warnings    []string `json:"warnings,omitempty"`
}

func (o InstallOptions) normalized() InstallOptions {
	if o.MaxArchiveBytes <= 0 {
		o.MaxArchiveBytes = defaultMaxArchiveBytes
	}
	if o.MaxFiles <= 0 {
		o.MaxFiles = defaultMaxFiles
	}
	if o.ArchiveBaseURL == "" {
		o.ArchiveBaseURL = defaultArchiveBaseURL
	}
	o.ArchiveBaseURL = strings.TrimRight(o.ArchiveBaseURL, "/")
	return o
}

// InstallFromGitHub downloads a repository tarball and installs every
// discovered skill (SKILL.md plus support files under references/, scripts/,
// templates/ and assets/) into primaryDir.
//
// The archive is parsed entirely in memory under MaxArchiveBytes/MaxFiles and
// is rejected if it contains symlinks, device nodes, absolute paths or ".."
// traversal. When any content fails LintContent and AllowWarnings is false no
// files are written at all.
func InstallFromGitHub(ctx context.Context, primaryDir, source string, opts InstallOptions) ([]InstalledSkill, error) {
	spec, err := ParseGitHubSource(source)
	if err != nil {
		return nil, err
	}
	opts = opts.normalized()
	if err := ValidateCategory(opts.Category); err != nil {
		return nil, err
	}
	if strings.TrimSpace(primaryDir) == "" {
		return nil, errors.New("skills: primary directory is required")
	}

	client := opts.HTTPClient
	if client == nil {
		allowedBase, _ := url.Parse(opts.ArchiveBaseURL)
		client = &http.Client{
			Timeout: defaultArchiveHTTPTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if !strings.EqualFold(req.URL.Scheme, "https") {
					if allowedBase == nil || !strings.EqualFold(req.URL.Host, allowedBase.Host) {
						return fmt.Errorf("redirect to non-https URL %q refused", req.URL.Redacted())
					}
				}
				host := strings.ToLower(req.URL.Hostname())
				if allowedBase != nil && host == strings.ToLower(allowedBase.Hostname()) {
					return nil
				}
				if host == "codeload.github.com" || host == "github.com" || strings.HasSuffix(host, ".githubusercontent.com") {
					return nil
				}
				return fmt.Errorf("redirect to untrusted host %q refused", host)
			},
		}
	}

	archive, err := downloadArchive(ctx, client, opts, spec)
	if err != nil {
		return nil, err
	}

	entries, err := extractArchive(ctx, archive, spec, opts)
	if err != nil {
		return nil, err
	}

	fallbackName := ""
	if spec.Subpath != "" {
		fallbackName = path.Base(spec.Subpath)
	}
	plans, err := buildInstallPlans(entries, fallbackName)
	if err != nil {
		return nil, err
	}
	if len(plans) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoSkills, source)
	}

	if !opts.AllowWarnings {
		var warnings []string
		for _, plan := range plans {
			for _, warning := range plan.warnings {
				warnings = append(warnings, plan.name+": "+warning)
			}
		}
		if len(warnings) > 0 {
			return nil, fmt.Errorf("%w: refusing to install from %q; pass AllowWarnings to proceed anyway:%s",
				ErrLintWarnings, source, formatWarningList(warnings))
		}
	}

	primaryAbs, err := filepath.Abs(primaryDir)
	if err != nil {
		return nil, fmt.Errorf("skills: resolve %q: %w", primaryDir, err)
	}
	if err := os.MkdirAll(primaryAbs, 0o755); err != nil {
		return nil, fmt.Errorf("skills: create %q: %w", primaryAbs, err)
	}

	return commitPlans(primaryAbs, opts, plans)
}

func formatWarningList(warnings []string) string {
	var b strings.Builder
	for _, warning := range warnings {
		b.WriteString("\n  - ")
		b.WriteString(warning)
	}
	return b.String()
}

func downloadArchive(ctx context.Context, client *http.Client, opts InstallOptions, spec GitHubSpec) ([]byte, error) {
	refs := []string{spec.Ref}
	if spec.Ref == "" {
		refs = []string{"HEAD", "main", "master"}
	}

	var lastErr error
	for _, ref := range refs {
		data, err := fetchArchive(ctx, client, opts, spec, ref)
		if err == nil {
			return data, nil
		}
		if errors.Is(err, errArchiveNotFound) {
			lastErr = err
			continue
		}
		return nil, err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w: no archive ref available for %s/%s", ErrInvalidSource, spec.Owner, spec.Repo)
	}
	return nil, lastErr
}

func fetchArchive(ctx context.Context, client *http.Client, opts InstallOptions, spec GitHubSpec, ref string) ([]byte, error) {
	archiveURL := fmt.Sprintf("%s/%s/%s/tar.gz/%s",
		opts.ArchiveBaseURL,
		url.PathEscape(spec.Owner),
		url.PathEscape(spec.Repo),
		url.PathEscape(ref),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return nil, fmt.Errorf("skills: build request for %s: %w", archiveURL, err)
	}
	req.Header.Set("User-Agent", archiveUserAgent)
	req.Header.Set("Accept", "application/x-gzip")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("skills: download %s: %w", archiveURL, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, fmt.Errorf("%w: %s (HTTP %d)", errArchiveNotFound, archiveURL, resp.StatusCode)
	default:
		return nil, fmt.Errorf("skills: download %s: unexpected HTTP status %d", archiveURL, resp.StatusCode)
	}

	if resp.ContentLength > opts.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrArchiveTooLarge, archiveURL, resp.ContentLength, opts.MaxArchiveBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, opts.MaxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("skills: read archive from %s: %w", archiveURL, err)
	}
	if int64(len(data)) > opts.MaxArchiveBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrArchiveTooLarge, archiveURL, opts.MaxArchiveBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty archive from %s", ErrUnsafeArchive, archiveURL)
	}
	return data, nil
}

// archiveFile is one validated tar entry. Directories carry no data and are
// kept only to detect and strip the top-level archive directory.
type archiveFile struct {
	path string
	data []byte
	mode fs.FileMode
	dir  bool
}

func extractArchive(ctx context.Context, data []byte, spec GitHubSpec, opts InstallOptions) ([]archiveFile, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip archive: %v", ErrUnsafeArchive, err)
	}
	defer gz.Close()
	// Bound total decompressed tar stream to defeat gzip/header bombs.
	streamLimit := opts.MaxArchiveBytes*4 + 64*1024
	if streamLimit < opts.MaxArchiveBytes {
		streamLimit = opts.MaxArchiveBytes
	}
	tr := tar.NewReader(io.LimitReader(gz, streamLimit))

	maxEntries := opts.MaxFiles * 20
	if maxEntries < 4000 {
		maxEntries = 4000
	}

	var entries []archiveFile
	seen := make(map[string]struct{})
	var total int64
	entryCount := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: read archive: %v", ErrUnsafeArchive, err)
		}
		entryCount++
		if entryCount > maxEntries {
			return nil, fmt.Errorf("%w: archive contains too many entries (limit %d)", ErrArchiveTooLarge, maxEntries)
		}

		var isDir bool
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			// git archive (GitHub codeload tarballs) emits pax_global_header ('g').
			continue
		case tar.TypeReg, tar.TypeRegA:
			isDir = false
		case tar.TypeDir:
			isDir = true
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("%w: %q is a link", ErrUnsafeArchive, hdr.Name)
		case tar.TypeChar, tar.TypeBlock:
			return nil, fmt.Errorf("%w: %q is a device node", ErrUnsafeArchive, hdr.Name)
		case tar.TypeFifo:
			return nil, fmt.Errorf("%w: %q is a fifo", ErrUnsafeArchive, hdr.Name)
		default:
			return nil, fmt.Errorf("%w: %q has unsupported tar type %q", ErrUnsafeArchive, hdr.Name, hdr.Typeflag)
		}

		clean, err := cleanArchivePath(hdr.Name, isDir)
		if err != nil {
			return nil, err
		}
		if !isDir && hdr.Linkname != "" {
			return nil, fmt.Errorf("%w: %q carries a link target", ErrUnsafeArchive, clean)
		}
		lowerKey := strings.ToLower(clean)
		if _, dup := seen[lowerKey]; dup {
			return nil, fmt.Errorf("%w: duplicate archive entry %q", ErrUnsafeArchive, clean)
		}
		seen[lowerKey] = struct{}{}

		if isDir {
			entries = append(entries, archiveFile{path: clean, dir: true})
			continue
		}

		remaining := opts.MaxArchiveBytes - total
		if remaining <= 0 {
			return nil, fmt.Errorf("%w: uncompressed content exceeds %d bytes", ErrArchiveTooLarge, opts.MaxArchiveBytes)
		}
		body, err := io.ReadAll(io.LimitReader(tr, remaining+1))
		if err != nil {
			return nil, fmt.Errorf("%w: read %q: %v", ErrUnsafeArchive, clean, err)
		}
		if int64(len(body)) > remaining {
			return nil, fmt.Errorf("%w: uncompressed content exceeds %d bytes", ErrArchiveTooLarge, opts.MaxArchiveBytes)
		}
		total += int64(len(body))

		mode := fs.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		entries = append(entries, archiveFile{path: clean, data: body, mode: mode})
	}

	entries = stripTopLevelDir(entries)
	entries, err = filterSubpath(entries, spec.Subpath)
	if err != nil {
		return nil, err
	}

	files := 0
	for _, entry := range entries {
		if !entry.dir {
			files++
		}
	}
	if files > opts.MaxFiles {
		return nil, fmt.Errorf("%w: archive contains %d files (limit %d)", ErrArchiveTooLarge, files, opts.MaxFiles)
	}
	return entries, nil
}

// cleanArchivePath validates one tar entry name and returns its normalized
// slash-separated form. Absolute paths, Windows volumes, backslashes, NULs and
// "." or ".." segments are rejected.
func cleanArchivePath(name string, isDir bool) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%w: empty path", ErrUnsafeArchive)
	}
	if strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("%w: %q contains a NUL byte", ErrUnsafeArchive, name)
	}
	if strings.Contains(name, "\\") {
		return "", fmt.Errorf("%w: %q contains a backslash", ErrUnsafeArchive, name)
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafeArchive, name)
	}
	if strings.ContainsRune(name, ':') {
		return "", fmt.Errorf("%w: %q contains a volume or stream separator", ErrUnsafeArchive, name)
	}
	if isDir {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" {
		return "", fmt.Errorf("%w: empty path", ErrUnsafeArchive)
	}
	segments := strings.Split(name, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: illegal path %q", ErrUnsafeArchive, name)
		}
		if strings.IndexFunc(seg, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("%w: control character in %q", ErrUnsafeArchive, name)
		}
		if isWindowsReservedName(seg) {
			return "", fmt.Errorf("%w: reserved filename %q", ErrUnsafeArchive, seg)
		}
	}
	return strings.Join(segments, "/"), nil
}

func isWindowsReservedName(seg string) bool {
	base := seg
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(strings.TrimRight(base, " ")) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// stripTopLevelDir removes the single wrapper directory GitHub archives are
// named after (for example "repo-main/"). Flat archives are left untouched.
func stripTopLevelDir(entries []archiveFile) []archiveFile {
	if len(entries) == 0 {
		return entries
	}
	top := firstSegment(entries[0].path)
	for _, entry := range entries[1:] {
		if firstSegment(entry.path) != top {
			return entries
		}
	}
	nested := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.path, top+"/") {
			nested = true
			break
		}
	}
	if !nested {
		return entries
	}

	prefix := top + "/"
	out := make([]archiveFile, 0, len(entries))
	for _, entry := range entries {
		if entry.path == top {
			continue
		}
		rel := strings.TrimPrefix(entry.path, prefix)
		if rel == "" {
			continue
		}
		entry.path = rel
		out = append(out, entry)
	}
	return out
}

func firstSegment(p string) string {
	if idx := strings.IndexByte(p, '/'); idx >= 0 {
		return p[:idx]
	}
	return p
}

func filterSubpath(entries []archiveFile, subpath string) ([]archiveFile, error) {
	if subpath == "" {
		return entries, nil
	}
	prefix := subpath + "/"
	out := make([]archiveFile, 0, len(entries))
	for _, entry := range entries {
		if entry.path == subpath || !strings.HasPrefix(entry.path, prefix) {
			continue
		}
		entry.path = strings.TrimPrefix(entry.path, prefix)
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: sub-path %q was not found in the archive", ErrNoSkills, subpath)
	}
	return out, nil
}

type plannedFile struct {
	rel  string
	data []byte
	mode fs.FileMode
}

type installPlan struct {
	name        string
	description string
	root        string
	files       []plannedFile
	warnings    []string
}

func buildInstallPlans(entries []archiveFile, fallbackName string) ([]*installPlan, error) {
	rootSet := make(map[string]struct{})
	for _, entry := range entries {
		if entry.dir {
			continue
		}
		switch {
		case entry.path == SkillFileName:
			rootSet[""] = struct{}{}
		case strings.HasSuffix(entry.path, "/"+SkillFileName):
			rootSet[strings.TrimSuffix(entry.path, "/"+SkillFileName)] = struct{}{}
		}
	}
	if len(rootSet) == 0 {
		return nil, nil
	}

	roots := make([]string, 0, len(rootSet))
	for root := range rootSet {
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool {
		di, dj := strings.Count(roots[i], "/"), strings.Count(roots[j], "/")
		if di != dj {
			return di < dj
		}
		return roots[i] < roots[j]
	})

	// A skill directory is not searched for nested skills; ignore any root
	// that lives inside an already selected one.
	selected := make([]string, 0, len(roots))
	for _, root := range roots {
		nested := false
		for _, parent := range selected {
			if parent == "" || strings.HasPrefix(root, parent+"/") {
				nested = true
				break
			}
		}
		if !nested {
			selected = append(selected, root)
		}
	}

	byRoot := make(map[string][]archiveFile, len(selected))
	for _, root := range selected {
		for _, entry := range entries {
			if entry.dir {
				continue
			}
			rel := entry.path
			if root != "" {
				if !strings.HasPrefix(entry.path, root+"/") {
					continue
				}
				rel = strings.TrimPrefix(entry.path, root+"/")
			}
			if rel == SkillFileName || isSupportRelPath(rel) {
				byRoot[root] = append(byRoot[root], archiveFile{path: rel, data: entry.data, mode: entry.mode})
			}
		}
	}

	plans := make([]*installPlan, 0, len(selected))
	seen := make(map[string]string, len(selected))
	for _, root := range selected {
		plan, err := buildInstallPlan(root, byRoot[root], fallbackName)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[plan.name]; dup {
			return nil, fmt.Errorf("skills: duplicate skill name %q in archive (%s and %s)", plan.name, prev, rootLabel(root))
		}
		seen[plan.name] = rootLabel(root)
		plans = append(plans, plan)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].name < plans[j].name })
	return plans, nil
}

func rootLabel(root string) string {
	if root == "" {
		return "(repository root)"
	}
	return root
}

func buildInstallPlan(root string, files []archiveFile, fallbackName string) (*installPlan, error) {
	var skillData []byte
	found := false
	support := make([]archiveFile, 0, len(files))
	for _, file := range files {
		if file.path == SkillFileName {
			skillData = file.data
			found = true
			continue
		}
		support = append(support, file)
	}
	if !found {
		return nil, fmt.Errorf("%w: missing %s under %s", ErrNoSkills, SkillFileName, rootLabel(root))
	}

	fm, _, err := ParseFrontmatter(string(skillData))
	if err != nil {
		return nil, fmt.Errorf("skills: %s: %w", skillFileLabel(root), err)
	}

	name := strings.TrimSpace(fm.Name)
	if name == "" {
		if root != "" {
			name = path.Base(root)
		} else {
			name = fallbackName
		}
	}
	if name == "" {
		return nil, fmt.Errorf("skills: %s: SKILL.md must declare a name in its frontmatter or live in a named directory", skillFileLabel(root))
	}
	if err := ValidateSkillName(name); err != nil {
		return nil, fmt.Errorf("skills: %s: %w (use a lowercase slug in the frontmatter name or directory)", skillFileLabel(root), err)
	}

	if !looksLikeText(skillData) {
		return nil, fmt.Errorf("%w: %s must be valid UTF-8 text without NUL bytes", ErrUnsafeArchive, skillFileLabel(root))
	}
	plan := &installPlan{
		name:        name,
		description: strings.TrimSpace(fm.Description),
		root:        root,
	}
	plan.files = append(plan.files, plannedFile{rel: SkillFileName, data: skillData, mode: 0o644})
	plan.warnings = append(plan.warnings, lintFileContent(SkillFileName, skillData)...)

	sort.Slice(support, func(i, j int) bool { return support[i].path < support[j].path })
	for _, file := range support {
		mode := file.mode
		if mode == 0 {
			mode = 0o644
		}
		plan.files = append(plan.files, plannedFile{rel: file.path, data: file.data, mode: mode})
		plan.warnings = append(plan.warnings, lintFileContent(file.path, file.data)...)
	}
	return plan, nil
}

func skillFileLabel(root string) string {
	if root == "" {
		return SkillFileName
	}
	return root + "/" + SkillFileName
}

func isSupportRelPath(rel string) bool {
	for _, dir := range supportDirNames {
		if strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

// lintFileContent lints SKILL.md and support files, sanitizing invalid UTF-8
// rather than skipping linting (preventing single-byte UTF-8 lint bypasses).
func lintFileContent(rel string, data []byte) []string {
	isAsset := strings.HasPrefix(rel, "assets/")
	isText := looksLikeText(data)
	if !isText && isAsset {
		return nil
	}
	var out []string
	if !isText && strings.HasPrefix(rel, "scripts/") {
		out = append(out, rel+": contains non-UTF-8 or binary bytes in scripts/")
	}
	sanitized := strings.ToValidUTF8(strings.ReplaceAll(string(data), "\x00", " "), " ")
	for _, warning := range LintContent(sanitized) {
		out = append(out, rel+": "+warning)
	}
	return out
}

func looksLikeText(data []byte) bool {
	return bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
}

func commitPlans(primaryAbs string, opts InstallOptions, plans []*installPlan) ([]InstalledSkill, error) {
	// Canonicalize the root before scanning so the loader's SkillMeta.Dir
	// values and the targets built below share one spelling. On Windows this
	// expands 8.3 short names (RUNNER~1) that os.MkdirTemp/TempDir can yield.
	primaryAbs = resolvePath(primaryAbs)
	loader := NewLoader(primaryAbs, nil, nil)
	existingList, err := loader.List()
	if err != nil {
		return nil, err
	}
	existingByName := make(map[string]SkillMeta, len(existingList))
	for _, meta := range existingList {
		existingByName[meta.Name] = meta
	}

	targets := make([]string, len(plans))
	superseded := make([]string, len(plans))
	for i, plan := range plans {
		target := filepath.Join(primaryAbs, filepath.FromSlash(opts.Category), plan.name)
		if opts.Category == "" {
			target = filepath.Join(primaryAbs, plan.name)
		}
		if sameDir(target, primaryAbs) || !isWithin(primaryAbs, target) {
			return nil, fmt.Errorf("%w: refusing to install %q to %q", ErrOutsideRoot, plan.name, target)
		}
		if err := ensureAncestorsWithin(primaryAbs, target); err != nil {
			return nil, err
		}
		targets[i] = target

		if meta, ok := existingByName[plan.name]; ok {
			if !opts.Overwrite {
				return nil, fmt.Errorf("%w: %q already exists in %s", ErrSkillExists, plan.name, meta.Dir)
			}
			if !sameDir(meta.Dir, target) {
				if sameDir(meta.Dir, primaryAbs) || !isWithin(primaryAbs, meta.Dir) {
					return nil, fmt.Errorf("%w: existing skill directory %q", ErrOutsideRoot, meta.Dir)
				}
				superseded[i] = meta.Dir
			}
		}
		if _, statErr := os.Lstat(target); statErr == nil {
			if !opts.Overwrite {
				return nil, fmt.Errorf("%w: %q already exists at %s", ErrSkillExists, plan.name, target)
			}
		} else if !os.IsNotExist(statErr) {
			return nil, fmt.Errorf("skills: stat %q: %w", target, statErr)
		}
	}

	stagingRoot, err := os.MkdirTemp(primaryAbs, ".skill-install-*")
	if err != nil {
		return nil, fmt.Errorf("skills: create staging directory: %w", err)
	}
	defer os.RemoveAll(stagingRoot)

	staged := make([]string, len(plans))
	for i, plan := range plans {
		dir := filepath.Join(stagingRoot, plan.name)
		if err := writePlanFiles(dir, plan); err != nil {
			return nil, err
		}
		staged[i] = dir
	}

	backupRoot := filepath.Join(stagingRoot, ".backups")
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		return nil, fmt.Errorf("skills: create backup directory: %w", err)
	}

	type movedBackup struct {
		orig   string
		backup string
	}
	type committed struct {
		target  string
		backups []movedBackup
	}
	var done []committed
	restoreBackups := func(backups []movedBackup) {
		for j := len(backups) - 1; j >= 0; j-- {
			_ = os.Rename(backups[j].backup, backups[j].orig)
		}
	}
	rollback := func() {
		for i := len(done) - 1; i >= 0; i-- {
			_ = os.RemoveAll(done[i].target)
			restoreBackups(done[i].backups)
		}
	}

	for i, plan := range plans {
		target := targets[i]
		var stepBackups []movedBackup
		if superseded[i] != "" {
			bk := filepath.Join(backupRoot, fmt.Sprintf("superseded-%d", i))
			if err := os.Rename(superseded[i], bk); err != nil {
				rollback()
				return nil, fmt.Errorf("skills: replace existing skill %q: %w", plan.name, err)
			}
			stepBackups = append(stepBackups, movedBackup{orig: superseded[i], backup: bk})
		}
		if _, statErr := os.Lstat(target); statErr == nil {
			bk := filepath.Join(backupRoot, fmt.Sprintf("target-%d", i))
			if err := os.Rename(target, bk); err != nil {
				restoreBackups(stepBackups)
				rollback()
				return nil, fmt.Errorf("skills: replace %q: %w", target, err)
			}
			stepBackups = append(stepBackups, movedBackup{orig: target, backup: bk})
		} else if !os.IsNotExist(statErr) {
			restoreBackups(stepBackups)
			rollback()
			return nil, fmt.Errorf("skills: stat %q: %w", target, statErr)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			restoreBackups(stepBackups)
			rollback()
			return nil, fmt.Errorf("skills: create %q: %w", filepath.Dir(target), err)
		}
		if err := os.Rename(staged[i], target); err != nil {
			restoreBackups(stepBackups)
			rollback()
			return nil, fmt.Errorf("skills: install %q: %w", plan.name, err)
		}
		done = append(done, committed{target: target, backups: stepBackups})
	}

	results := make([]InstalledSkill, 0, len(plans))
	for i, plan := range plans {
		results = append(results, InstalledSkill{
			Name:        plan.name,
			Category:    opts.Category,
			Description: plan.description,
			Dir:         targets[i],
			Files:       len(plan.files),
			Warnings:    plan.warnings,
		})
	}
	return results, nil
}

// ensureAncestorsWithin verifies that every existing ancestor between root and
// target (plus target itself, if it exists) resolves within root after symlink
// evaluation, preventing symlinked category directories from escaping root.
func ensureAncestorsWithin(root, target string) error {
	root = resolvePath(root)
	cur := target
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if !isWithin(root, real) {
				return fmt.Errorf("%w: symlinked ancestor %q resolves outside %q", ErrOutsideRoot, cur, root)
			}
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("skills: inspect %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if sameDir(parent, cur) || sameDir(parent, root) {
			return nil
		}
		cur = parent
	}
}

func writePlanFiles(dir string, plan *installPlan) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("skills: create %q: %w", dir, err)
	}
	for _, file := range plan.files {
		full := filepath.Join(dir, filepath.FromSlash(file.rel))
		if full == dir || !isWithin(dir, full) {
			return fmt.Errorf("%w: %q", ErrPathTraversal, file.rel)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("skills: create %q: %w", filepath.Dir(full), err)
		}
		mode := file.mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(full, file.data, mode); err != nil {
			return fmt.Errorf("skills: write %q: %w", full, err)
		}
	}
	return nil
}
