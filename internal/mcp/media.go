package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP tool results may carry binary content: images, audio, embedded
// resources. The tool interface between the agent and the model only speaks
// text, and transcripts (SQLite and JSONL alike) persist tool results as
// strings, so binary content is written to the MCP media directory and the
// transcript carries a short marker pointing at the file. Base64 payloads
// never enter the transcript.
//
// The limits mirror the gateway attachment limits
// (gateway.MaxImageBytesPerFile / MaxImagesPerMessage). They are duplicated
// here as local constants because internal/gateway imports internal/mcp; the
// reverse import would be a cycle.
const (
	// maxMCPImageBytes rejects one image result bigger than 5 MiB.
	maxMCPImageBytes = 5 * 1024 * 1024
	// maxMCPImagesPerResult caps how many images one tool result may save.
	maxMCPImagesPerResult = 4
	// maxMCPTextResourceRunes truncates an embedded text resource.
	maxMCPTextResourceRunes = 4000
	// mcpMediaFilePrefix names every file the renderer writes.
	mcpMediaFilePrefix = "mcp_"
)

// mcpImageExtensions maps an accepted image MIME type to its file extension.
func mcpImageExtension(mime string) (string, bool) {
	switch normalizeMCPMIME(mime) {
	case "image/png":
		return ".png", true
	case "image/jpeg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	case "image/gif":
		return ".gif", true
	case "image/svg+xml":
		// Render tools on the tos-ai server cannot rasterize (no rsvg/Chrome),
		// so they return the SVG card itself; the chat page displays it in an
		// <img>, where scripts never run.
		return ".svg", true
	}
	return "", false
}

// normalizeMCPMIME lowercases a MIME type and strips parameters.
func normalizeMCPMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	return mime
}

// kibibytes renders a byte count as whole KiB for markers.
func kibibytes(n int) int64 {
	return int64(n) / 1024
}

// saveMCPImage writes one image to mediaDir as a content-addressed file and
// returns its absolute path. Identical bytes reuse the same file. It returns
// "" and a reason when the image is rejected (unsupported type, too large,
// no media dir).
func saveMCPImage(mediaDir string, mime string, data []byte) (path, marker string) {
	ext, ok := mcpImageExtension(mime)
	if !ok {
		return "", fmt.Sprintf("[image omitted: %s, %d bytes (unsupported type)]", normalizeMCPMIME(mime), len(data))
	}
	if len(data) > maxMCPImageBytes {
		return "", fmt.Sprintf("[image omitted: %s, %d bytes (over the 5 MiB limit)]", normalizeMCPMIME(mime), len(data))
	}
	if len(data) == 0 {
		return "", "[image omitted: empty payload]"
	}
	mediaDir = strings.TrimSpace(mediaDir)
	if mediaDir == "" {
		return "", fmt.Sprintf("[image: %s, %d KiB (not saved: no MCP media directory is configured)]",
			normalizeMCPMIME(mime), kibibytes(len(data)))
	}
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		return "", fmt.Sprintf("[image: %s, %d KiB (not saved: %v)]", normalizeMCPMIME(mime), kibibytes(len(data)), err)
	}
	sum := sha256.Sum256(data)
	name := mcpMediaFilePrefix + hex.EncodeToString(sum[:8]) + ext
	abs, err := filepath.Abs(mediaDir)
	if err != nil {
		abs = mediaDir
	}
	full := filepath.Join(abs, name)
	if info, err := os.Stat(full); err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		full = writeMCPMediaFile(full, data)
		if full == "" {
			return "", fmt.Sprintf("[image: %s, %d KiB (not saved: write failed)]", normalizeMCPMIME(mime), kibibytes(len(data)))
		}
	}
	marker = fmt.Sprintf("[image: %s, %d KiB, saved to %s — use vision_analyze to inspect it]",
		normalizeMCPMIME(mime), kibibytes(len(data)), full)
	return full, marker
}

// writeMCPMediaFile writes data to path via a temp file + rename, returning
// the final path or "" on failure.
func writeMCPMediaFile(path string, data []byte) string {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mcp_media_*")
	if err != nil {
		return ""
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return ""
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ""
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows refuses a rename onto an existing file; another writer
		// produced identical content-addressed bytes, so reuse theirs.
		_ = os.Remove(tmpName)
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().IsRegular() {
			return path
		}
		return ""
	}
	return path
}

// renderMCPSessionContent renders every content block of one tool result into
// text, saving binary media under mediaDir. images counts saved images so the
// per-result cap holds across blocks.
func renderMCPContent(contents []sdk.Content, mediaDir string) string {
	var b strings.Builder
	images := 0
	for _, content := range contents {
		switch v := content.(type) {
		case *sdk.TextContent:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			b.WriteString(v.Text)
		case *sdk.ImageContent:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			if images >= maxMCPImagesPerResult {
				fmt.Fprintf(&b, "[image omitted: %s, %d bytes (more than %d images in one result)]",
					normalizeMCPMIME(v.MIMEType), len(v.Data), maxMCPImagesPerResult)
				continue
			}
			images++
			_, marker := saveMCPImage(mediaDir, v.MIMEType, v.Data)
			b.WriteString(marker)
		case *sdk.AudioContent:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "[audio omitted: %s, %d bytes]", normalizeMCPMIME(v.MIMEType), len(v.Data))
		case *sdk.EmbeddedResource:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			b.WriteString(renderEmbeddedResource(v.Resource, mediaDir, &images))
		case *sdk.ResourceLink:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			name := strings.TrimSpace(v.Name)
			if name == "" {
				name = strings.TrimSpace(v.Title)
			}
			if name == "" {
				name = v.URI
			}
			size := ""
			if v.Size != nil {
				size = fmt.Sprintf(", %d bytes", *v.Size)
			}
			fmt.Fprintf(&b, "[resource: %s %s (%s%s)]", name, v.URI, normalizeMCPMIME(v.MIMEType), size)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "[non-text content omitted: %T]", content)
		}
	}
	return b.String()
}

// renderEmbeddedResource renders one embedded resource: text inline
// (truncated), image blobs saved like image content, anything else as a
// marker.
func renderEmbeddedResource(res *sdk.ResourceContents, mediaDir string, images *int) string {
	if res == nil {
		return "[resource omitted: empty]"
	}
	mime := normalizeMCPMIME(res.MIMEType)
	if len(res.Blob) > 0 {
		if _, ok := mcpImageExtension(mime); ok {
			if *images >= maxMCPImagesPerResult {
				return fmt.Sprintf("[resource image omitted: %s, %d bytes (more than %d images in one result)]",
					mime, len(res.Blob), maxMCPImagesPerResult)
			}
			*images++
			_, marker := saveMCPImage(mediaDir, mime, res.Blob)
			return marker
		}
		return fmt.Sprintf("[resource: %s (%s, %d bytes)]", res.URI, mime, len(res.Blob))
	}
	text := res.Text
	runes := []rune(text)
	if len(runes) > maxMCPTextResourceRunes {
		text = string(runes[:maxMCPTextResourceRunes]) + "…[truncated]"
	}
	if strings.TrimSpace(mime) == "" {
		mime = "text/plain"
	}
	return fmt.Sprintf("[resource: %s (%s)]\n%s", res.URI, mime, text)
}
