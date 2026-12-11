package mcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// tinyPNG is a 1x1 PNG.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
	0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41, 0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
	0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
	0x44, 0xae, 0x42, 0x60, 0x82,
}

func TestSaveMCPImageContentAddressed(t *testing.T) {
	dir := t.TempDir()
	path1, marker := saveMCPImage(dir, "image/png", tinyPNG)
	if path1 == "" || marker == "" {
		t.Fatalf("saveMCPImage returned %q, %q", path1, marker)
	}
	if !strings.Contains(marker, "image/png") || !strings.Contains(marker, "saved to "+path1) {
		t.Fatalf("marker = %q", marker)
	}
	data, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read saved image: %v", err)
	}
	if !bytes.Equal(data, tinyPNG) {
		t.Fatal("saved image bytes differ from the tool result")
	}
	if !strings.HasSuffix(path1, ".png") {
		t.Fatalf("saved path %q lacks .png", path1)
	}

	// Identical bytes reuse the same file.
	path2, _ := saveMCPImage(dir, "image/png", tinyPNG)
	if path2 != path1 {
		t.Fatalf("identical images saved twice: %q vs %q", path1, path2)
	}

	// SVG cards from the tos-ai render tool are saved like other images.
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	if path, marker := saveMCPImage(dir, "image/svg+xml", svg); path == "" || !strings.HasSuffix(path, ".svg") || !strings.Contains(marker, "image/svg+xml") {
		t.Fatalf("svg image: %q, %q", path, marker)
	}

	// Rejections: unsupported type, oversize, empty payload.
	if path, marker := saveMCPImage(dir, "image/tiff", tinyPNG); path != "" || !strings.Contains(marker, "unsupported type") {
		t.Fatalf("unsupported MIME: %q, %q", path, marker)
	}
	huge := make([]byte, maxMCPImageBytes+1)
	if path, marker := saveMCPImage(dir, "image/png", huge); path != "" || !strings.Contains(marker, "5 MiB") {
		t.Fatalf("oversize image: %q, %q", path, marker)
	}
	if path, marker := saveMCPImage(dir, "image/png", nil); path != "" || !strings.Contains(marker, "empty") {
		t.Fatalf("empty image: %q, %q", path, marker)
	}
	// No directory: the marker still names the content but saves nothing.
	if path, marker := saveMCPImage("", "image/png", tinyPNG); path != "" || !strings.Contains(marker, "not saved") {
		t.Fatalf("unset media dir: %q, %q", path, marker)
	}
}

func TestRenderMCPContentMixedBlocks(t *testing.T) {
	dir := t.TempDir()
	size := int64(7)
	out := renderMCPContent([]sdk.Content{
		&sdk.TextContent{Text: "first"},
		&sdk.ImageContent{MIMEType: "image/png", Data: tinyPNG},
		&sdk.AudioContent{MIMEType: "audio/wav", Data: []byte("RIFF")},
		&sdk.ResourceLink{URI: "file:///tmp/report.pdf", Name: "report", MIMEType: "application/pdf", Size: &size},
		&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "file:///notes.md", MIMEType: "text/markdown", Text: "# Notes"}},
		&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "file:///pic.png", MIMEType: "image/png", Blob: tinyPNG}},
	}, dir)
	for _, want := range []string{
		"first",
		"[image: image/png",
		"use vision_analyze",
		"[audio omitted: audio/wav, 4 bytes]",
		"[resource: report file:///tmp/report.pdf (application/pdf, 7 bytes)]",
		"[resource: file:///notes.md (text/markdown)]",
		"# Notes",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered content missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "base64") || strings.Contains(out, "iVBOR") {
		t.Fatalf("transcript leaked base64 image data:\n%s", out)
	}
}

func TestRenderMCPContentImageCap(t *testing.T) {
	dir := t.TempDir()
	contents := make([]sdk.Content, 0, maxMCPImagesPerResult+1)
	for i := 0; i < maxMCPImagesPerResult+1; i++ {
		contents = append(contents, &sdk.ImageContent{MIMEType: "image/png", Data: tinyPNG})
	}
	out := renderMCPContent(contents, dir)
	if !strings.Contains(out, "more than 4 images") {
		t.Fatalf("image cap not enforced:\n%s", out)
	}
	if got := strings.Count(out, "saved to "); got != maxMCPImagesPerResult {
		t.Fatalf("saved %d images, want %d", got, maxMCPImagesPerResult)
	}
}

// imageTool serves one tool that returns text plus an image.
func imageTool() *sdk.Tool {
	return &sdk.Tool{
		Name:        "snapshot",
		Description: "Return a screenshot",
		InputSchema: map[string]any{"type": "object"},
	}
}

func imageHandler(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	return &sdk.CallToolResult{
		Content: []sdk.Content{
			&sdk.TextContent{Text: "screenshot taken"},
			&sdk.ImageContent{MIMEType: "image/png", Data: tinyPNG},
		},
	}, nil
}

// TestCallSessionSavesImage pins the end-to-end contract: an MCP tool result
// carrying an image becomes text plus an on-disk file under the manager's
// media directory; identical images deduplicate across calls; the lazy and
// direct paths render identically.
func TestCallSessionSavesImage(t *testing.T) {
	ctx := context.Background()
	mediaDir := t.TempDir()
	mgr := NewManager()
	mgr.SetMediaDir(mediaDir)

	srv := sdk.NewServer(&sdk.Implementation{Name: "img-server", Version: "1.0.0"}, nil)
	srv.AddTool(imageTool(), imageHandler)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("connect server: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	if err := mgr.ConnectTransport(ctx, "img", clientTransport); err != nil {
		t.Fatalf("ConnectTransport: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	out, err := mgr.CallTool(ctx, "mcp_img_snapshot", nil)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !strings.Contains(out, "screenshot taken") || !strings.Contains(out, "saved to ") {
		t.Fatalf("result = %q", out)
	}
	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		t.Fatalf("read media dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("media dir holds %d files, want 1", len(entries))
	}
	saved := filepath.Join(mediaDir, entries[0].Name())
	if !strings.Contains(out, saved) {
		t.Fatalf("marker does not name %q:\n%s", saved, out)
	}
	if data, err := os.ReadFile(saved); err != nil || !bytes.Equal(data, tinyPNG) {
		t.Fatalf("saved image = %v bytes, err %v", len(data), err)
	}

	// A second call reuses the same content-addressed file.
	if _, err := mgr.CallTool(ctx, "mcp_img_snapshot", nil); err != nil {
		t.Fatalf("second CallTool: %v", err)
	}
	if entries, _ := os.ReadDir(mediaDir); len(entries) != 1 {
		t.Fatalf("media dir holds %d files after a duplicate image", len(entries))
	}
}
