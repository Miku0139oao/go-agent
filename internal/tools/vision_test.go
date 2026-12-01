package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testPNG is the smallest content that sniffs as image/png.
func testPNG() []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), []byte("fake-image-body")...)
}

func TestVisionToolMetadata(t *testing.T) {
	tool := NewVisionTool("", nil)
	if tool.Name() != "vision_analyze" {
		t.Fatalf("name = %q", tool.Name())
	}
	if !IsReadOnly(tool) {
		t.Fatal("vision_analyze must be read-only")
	}
	schema := tool.ParametersSchema()
	required, _ := schema["required"].([]string)
	if len(required) != 1 || required[0] != "image" {
		t.Fatalf("required = %v", schema["required"])
	}
}

func TestVisionToolLocalImage(t *testing.T) {
	dir := t.TempDir()
	png := testPNG()
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	var got VisionRequest
	tool := NewVisionTool(dir, func(_ context.Context, req VisionRequest) (string, error) {
		got = req
		return "  A terminal screenshot.  ", nil
	})
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"shot.png","prompt":"what is this?"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "A terminal screenshot." {
		t.Fatalf("output = %q", out)
	}
	if got.MIMEType != "image/png" || got.Filename != "shot.png" {
		t.Fatalf("request = %+v", got)
	}
	if string(got.Data) != string(png) {
		t.Fatal("image bytes were not passed through")
	}
	if got.Prompt != "what is this?" {
		t.Fatalf("prompt = %q", got.Prompt)
	}

	// Without a prompt the tool asks for a description.
	got = VisionRequest{}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"shot.png"}`)); err != nil {
		t.Fatalf("Execute default prompt: %v", err)
	}
	if got.Prompt != "Describe this image in detail." {
		t.Fatalf("default prompt = %q", got.Prompt)
	}
}

func TestVisionToolRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("plain text"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewVisionTool(dir, func(context.Context, VisionRequest) (string, error) {
		t.Fatal("analyze must not be called")
		return "", nil
	})
	cases := []struct {
		args string
		want string
	}{
		{`{}`, "image is required"},
		{`{"image":"notes.txt"}`, "not a supported image"},
	}
	for _, tc := range cases {
		_, err := tool.Execute(context.Background(), json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s = %v, want %q", tc.args, err, tc.want)
		}
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"missing.png"}`)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file = %v, want os.ErrNotExist", err)
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`not json`)); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
}

func TestVisionToolSizeLimit(t *testing.T) {
	dir := t.TempDir()
	big := make([]byte, maxVisionImageBytes+1)
	copy(big, testPNG())
	if err := os.WriteFile(filepath.Join(dir, "big.png"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewVisionTool(dir, func(context.Context, VisionRequest) (string, error) {
		t.Fatal("analyze must not be called")
		return "", nil
	})
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"big.png"}`))
	if err == nil || !strings.Contains(err.Error(), "5 MiB") {
		t.Fatalf("oversized image = %v, want a 5 MiB error", err)
	}
}

func TestVisionToolDownloadsURL(t *testing.T) {
	png := testPNG()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pic.png" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	var got VisionRequest
	tool := &VisionTool{AllowPrivateForTest: true}
	tool.analyze = func(_ context.Context, req VisionRequest) (string, error) {
		got = req
		return "remote image", nil
	}
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"`+srv.URL+`/pic.png"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "remote image" || got.MIMEType != "image/png" || got.Filename != "pic.png" {
		t.Fatalf("out=%q req=%+v", out, got)
	}
	if string(got.Data) != string(png) {
		t.Fatal("downloaded bytes differ")
	}
}

func TestVisionToolBlocksPrivateURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tool := NewVisionTool("", func(context.Context, VisionRequest) (string, error) {
		t.Fatal("analyze must not be called")
		return "", nil
	})
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"`+srv.URL+`/pic.png"}`))
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("private URL = %v, want a refusal", err)
	}
}

func TestVisionToolAnalyzeErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), testPNG(), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewVisionTool(dir, func(context.Context, VisionRequest) (string, error) {
		return "", errors.New("model offline")
	})
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"image":"shot.png"}`)); err == nil ||
		!strings.Contains(err.Error(), "model offline") {
		t.Fatalf("analyze error = %v", err)
	}

	empty := NewVisionTool(dir, func(context.Context, VisionRequest) (string, error) {
		return "   ", nil
	})
	if _, err := empty.Execute(context.Background(), json.RawMessage(`{"image":"shot.png"}`)); err == nil ||
		!strings.Contains(err.Error(), "no analysis") {
		t.Fatalf("empty answer = %v", err)
	}

	unconfigured := NewVisionTool(dir, nil)
	if _, err := unconfigured.Execute(context.Background(), json.RawMessage(`{"image":"shot.png"}`)); err == nil ||
		!strings.Contains(err.Error(), "no vision-capable model") {
		t.Fatalf("nil analyze = %v", err)
	}
}

// TestVisionToolDenyNetwork pins security.network=off for vision: remote
// URLs are refused before any request is made, while local files still work.
func TestVisionToolDenyNetwork(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), testPNG(), 0o600); err != nil {
		t.Fatal(err)
	}
	requested := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNG())
	}))
	defer srv.Close()

	tool := NewVisionTool(dir, func(context.Context, VisionRequest) (string, error) { return "ok", nil })
	tool.AllowPrivateForTest = true
	tool.DenyNetwork = true

	raw, _ := json.Marshal(map[string]string{"image": srv.URL + "/img.png", "prompt": "describe"})
	if _, err := tool.Execute(context.Background(), raw); err == nil {
		t.Fatal("vision fetched a URL with security.network off")
	} else if !strings.Contains(err.Error(), "security.network") {
		t.Fatalf("refusal does not name the policy: %v", err)
	}
	if requested {
		t.Fatal("a request reached the network despite the policy")
	}

	raw, _ = json.Marshal(map[string]string{"image": "shot.png", "prompt": "describe"})
	if _, err := tool.Execute(context.Background(), raw); err != nil {
		t.Fatalf("local image refused under network off: %v", err)
	}

	// Policy off: the same URL works.
	tool.DenyNetwork = false
	raw, _ = json.Marshal(map[string]string{"image": srv.URL + "/img.png", "prompt": "describe"})
	if _, err := tool.Execute(context.Background(), raw); err != nil {
		t.Fatalf("URL refused with the policy off: %v", err)
	}
}
