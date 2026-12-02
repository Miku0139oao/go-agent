package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// VisionRequest is one image passed to a vision-capable model.
type VisionRequest struct {
	MIMEType string
	Data     []byte
	Filename string
	Prompt   string
}

// VisionFunc sends an image plus prompt to a vision-capable model and returns
// its text answer. The runtime injects one backed by the session's provider
// and model.
type VisionFunc func(ctx context.Context, req VisionRequest) (string, error)

// maxVisionImageBytes caps local and downloaded images at 5 MiB, matching the
// attachment limits used by the CLI and gateways.
const maxVisionImageBytes = 5 << 20

// VisionTool lets the model analyze a local image file or a remote image URL.
// The analysis itself runs through VisionFunc, so the tool stays independent
// of any specific provider.
type VisionTool struct {
	workDir string
	analyze VisionFunc
	// HTTPClient overrides the download client in tests.
	HTTPClient *http.Client
	// AllowPrivateForTest disables the SSRF guard, mirroring WebExtractTool.
	AllowPrivateForTest bool
	// DenyNetwork enforces security.network=off: remote URL fetches are
	// refused. Local files still work (the analysis itself is a model call,
	// which uses the session provider the operator configured).
	DenyNetwork bool
	// confineToWorkDir rejects local paths that resolve outside workDir or any
	// extra allowed root. The runtime sets it when the execution backend does
	// not see the host workspace (SSH): the file tools are path-confined
	// there, so this reader is too, and absolute paths outside the workspace
	// must not slip through.
	confineToWorkDir bool
	// allowedRoots are additional directories local paths may resolve into
	// while confined (for example the MCP media directory, where tool results
	// save images).
	allowedRoots []string
}

// SetConfined mirrors the file tools' sandbox confinement: local image paths
// must resolve inside workDir (or one of the allowed roots).
func (t *VisionTool) SetConfined(confined bool) {
	t.confineToWorkDir = confined
}

// SetAllowedRoots adds directories that stay readable while confined. Each
// root is resolved and deduplicated; the work directory always stays allowed.
func (t *VisionTool) SetAllowedRoots(roots []string) {
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		abs := root
		if resolved, err := filepath.Abs(root); err == nil {
			abs = resolved
		}
		dup := false
		for _, existing := range out {
			if existing == abs {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, abs)
		}
	}
	t.allowedRoots = out
}

// NewVisionTool creates a vision_analyze tool rooted at workDir.
func NewVisionTool(workDir string, analyze VisionFunc) *VisionTool {
	return &VisionTool{workDir: workDir, analyze: analyze}
}

// Name implements Tool.
func (t *VisionTool) Name() string { return "vision_analyze" }

// Description implements Tool.
func (t *VisionTool) Description() string {
	return "Analyze an image (PNG, JPEG, WebP or GIF, up to 5 MiB) with a vision-capable model. " +
		"Pass a local file path or an http/https URL plus a question or instruction. " +
		"Use this to read screenshots, diagrams, charts or photos when the user points at an image file."
}

// ParametersSchema implements Tool.
func (t *VisionTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"image": map[string]any{
				"type":        "string",
				"description": "Local image path (absolute, or relative to the working directory) or http/https URL.",
			},
			"prompt": map[string]any{
				"type":        "string",
				"description": "What to answer about the image. Defaults to a detailed description.",
			},
		},
		"required":             []string{"image"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *VisionTool) IsReadOnly() bool { return true }

type visionArgs struct {
	Image  string `json:"image"`
	Prompt string `json:"prompt"`
}

// Execute implements Tool.
func (t *VisionTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args visionArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("vision_analyze: invalid arguments: %w", err)
	}
	image := strings.TrimSpace(args.Image)
	if image == "" {
		return "", errors.New("vision_analyze: image is required")
	}
	if t.analyze == nil {
		return "", errors.New("vision_analyze: no vision-capable model is configured for this session")
	}
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		prompt = "Describe this image in detail."
	}
	req, err := t.loadImage(ctx, image)
	if err != nil {
		return "", err
	}
	req.Prompt = prompt
	answer, err := t.analyze(ctx, req)
	if err != nil {
		return "", fmt.Errorf("vision_analyze: %w", err)
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return "", errors.New("vision_analyze: the model returned no analysis")
	}
	return answer, nil
}

// loadImage reads a local path or downloads an http(s) URL.
func (t *VisionTool) loadImage(ctx context.Context, image string) (VisionRequest, error) {
	if u, err := url.Parse(image); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		if t.DenyNetwork {
			return VisionRequest{}, fmt.Errorf("vision_analyze: fetching %s is refused because security.network is off", u.Redacted())
		}
		return t.fetchImage(ctx, u)
	}
	path := resolvePath(image, t.workDir)
	if t.confineToWorkDir {
		if err := t.checkConfined(path); err != nil {
			return VisionRequest{}, fmt.Errorf("vision_analyze: %w", err)
		}
	}
	if reason := credentialDenyReason(path); reason != "" {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s", reason)
	}
	info, err := os.Stat(path)
	if err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %w", err)
	}
	if info.IsDir() {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s is a directory", path)
	}
	if info.Size() > maxVisionImageBytes {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s is %d bytes, over the 5 MiB limit", path, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %w", err)
	}
	mimeType := visionImageMIME(path, data)
	if mimeType == "" {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s is not a supported image (want PNG, JPEG, WebP or GIF)", path)
	}
	return VisionRequest{MIMEType: mimeType, Data: data, Filename: filepath.Base(path)}, nil
}

// checkConfined rejects path when it resolves outside workDir and every
// allowed root.
func (t *VisionTool) checkConfined(path string) error {
	if err := ensureDirWithinWorkspace(t.workDir, path); err == nil {
		return nil
	}
	var lastErr error
	for _, root := range t.allowedRoots {
		if err := ensureDirWithinWorkspace(root, path); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return ensureDirWithinWorkspace(t.workDir, path)
}

// fetchImage downloads a remote image with the same SSRF guards as
// web_extract.
func (t *VisionTool) fetchImage(ctx context.Context, u *url.URL) (VisionRequest, error) {
	if err := validateFetchURL(ctx, u, t.AllowPrivateForTest); err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: build request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; go-agent/1.0)")
	req.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif,*/*;q=0.5")
	resp, err := t.client().Do(req)
	if err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s returned HTTP %d: %s",
			u.String(), resp.StatusCode, readErrBody(resp.Body))
	}
	if resp.ContentLength > maxVisionImageBytes {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s is %d bytes, over the 5 MiB limit",
			u.String(), resp.ContentLength)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxVisionImageBytes+1))
	if err != nil {
		return VisionRequest{}, fmt.Errorf("vision_analyze: read response: %w", err)
	}
	if len(data) > maxVisionImageBytes {
		return VisionRequest{}, fmt.Errorf("vision_analyze: image from %s exceeds the 5 MiB limit", u.String())
	}
	mimeType := visionImageMIME(u.Path, data)
	if mimeType == "" {
		return VisionRequest{}, fmt.Errorf("vision_analyze: %s is not a supported image (want PNG, JPEG, WebP or GIF)", u.String())
	}
	return VisionRequest{MIMEType: mimeType, Data: data, Filename: filepath.Base(u.Path)}, nil
}

// client builds the download client with the SSRF-aware dialer and redirect
// checks.
func (t *VisionTool) client() *http.Client {
	base := t.HTTPClient
	if base == nil {
		base = &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				DialContext:           safeDialContext(t.AllowPrivateForTest),
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				MaxIdleConns:          4,
			},
		}
	}
	c := *base
	originalCheck := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("vision_analyze: too many redirects")
		}
		if err := validateFetchURL(req.Context(), req.URL, t.AllowPrivateForTest); err != nil {
			return err
		}
		if originalCheck != nil {
			return originalCheck(req, via)
		}
		return nil
	}
	return &c
}

// visionImageMIME sniffs a supported image type from content, falling back to
// the file extension.
func visionImageMIME(name string, data []byte) string {
	if len(data) > 0 {
		mime := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(data), ";", 2)[0]))
		switch mime {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			return mime
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return ""
}
