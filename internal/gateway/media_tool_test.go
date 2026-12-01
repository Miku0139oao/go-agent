package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Magic-byte samples that http.DetectContentType recognizes.
var (
	mediaPNG  = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0}, 64)...)
	mediaJPEG = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0}, 64)...)
	mediaWebP = append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{0}, 64)...)
	mediaGIF  = append([]byte("GIF89a"), bytes.Repeat([]byte{0}, 64)...)
)

func TestClassifyOutboundMedia(t *testing.T) {
	cases := []struct {
		name     string
		data     []byte
		as       string
		wantKind MediaKind
		wantMIME string
		wantErr  bool
	}{
		{"png auto is an image", mediaPNG, "", MediaKindImage, "image/png", false},
		{"jpeg auto is an image", mediaJPEG, "", MediaKindImage, "image/jpeg", false},
		{"webp auto is an image", mediaWebP, "", MediaKindImage, "image/webp", false},
		{"gif auto is a file", mediaGIF, "", MediaKindFile, "image/gif", false},
		{"csv auto is a file", []byte("name,qty\nalice,3\n"), "", MediaKindFile, "text/plain; charset=utf-8", false},
		{"empty data", nil, "", "", "", true},
		{"as=image rejects text", []byte("name,qty\n"), "image", "", "", true},
		{"as=file forces a document", mediaPNG, "file", MediaKindFile, "image/png", false},
		{"as=image accepts gif", mediaGIF, "image", MediaKindImage, "image/gif", false},
		{"as=bogus", mediaPNG, "bogus", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, mime, err := classifyOutboundMedia(tc.data, tc.as)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got kind=%q mime=%q", kind, mime)
				}
				return
			}
			if err != nil {
				t.Fatalf("classify: %v", err)
			}
			if kind != tc.wantKind || mime != tc.wantMIME {
				t.Fatalf("got (%q, %q), want (%q, %q)", kind, mime, tc.wantKind, tc.wantMIME)
			}
		})
	}
}

func TestSanitizeMediaFilename(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		want    string
		wantErr bool
	}{
		{"plain name", "chart.png", "chart.png", false},
		{"directory stripped", filepath.Join("dir", "sub", "chart.png"), "chart.png", false},
		{"control characters replaced", "a\x00b\x01c.txt", "a_b_c.txt", false},
		{"empty", "", "", true},
		{"dot", ".", "", true},
		{"dot dot", "..", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sanitizeMediaFilename(tc.path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("sanitize: %v", err)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if strings.ContainsAny(got, "/\\\x00") {
				t.Fatalf("sanitized name still contains a separator or NUL: %q", got)
			}
			if len([]rune(got)) > maxMediaFilenameRunes {
				t.Fatalf("sanitized name is %d runes, over the cap", len([]rune(got)))
			}
		})
	}

	long := strings.Repeat("a", 200) + ".png"
	got, err := sanitizeMediaFilename(long)
	if err != nil {
		t.Fatalf("long name: %v", err)
	}
	if !strings.HasSuffix(got, ".png") {
		t.Fatalf("long name lost its extension: %q", got)
	}
	if n := len([]rune(got)); n != maxMediaFilenameRunes {
		t.Fatalf("long name length = %d runes, want %d", n, maxMediaFilenameRunes)
	}
}

func TestClipMediaCaption(t *testing.T) {
	if got := clipMediaCaption("  hi  ", maxMediaCaptionRunes); got != "hi" {
		t.Fatalf("trim = %q", got)
	}
	// 500 handled Chinese runes plus 700 emoji = 1200 runes.
	caption := strings.Repeat("中", 500) + strings.Repeat("🙂", 700)
	got := clipMediaCaption(caption, maxMediaCaptionRunes)
	if n := len([]rune(got)); n != maxMediaCaptionRunes+1 { // clipped content plus the ellipsis
		t.Fatalf("clipped length = %d runes, want %d", n, maxMediaCaptionRunes+1)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatal("clipped caption lacks the ellipsis")
	}
	if !strings.HasPrefix(got, strings.Repeat("中", 500)) {
		t.Fatal("clipped caption lost the prefix")
	}
}

func TestDeniedMediaPath(t *testing.T) {
	denied := []string{
		".env.local", ".git/config", "id_rsa", "keys/id_ed25519.pub",
		"a.pem", ".ENV", "ID_RSA", ".ssh/config", ".aws/credentials",
		".gnupg/secring.gpg", "credentials.json", "mcp_tokens.json",
		"whatsapp.db", ".netrc", ".npmrc", "cert.p12", "a.key",
	}
	for _, rel := range denied {
		for _, variant := range []string{rel, filepath.FromSlash(rel)} {
			if err := deniedMediaPath(variant); err == nil {
				t.Fatalf("deniedMediaPath(%q) = nil, want a refusal", variant)
			}
		}
	}
	allowed := []string{"report.csv", "chart.png", ".github/workflows/ci.yml", "env.txt", "my.env"}
	for _, rel := range allowed {
		for _, variant := range []string{rel, filepath.FromSlash(rel)} {
			if err := deniedMediaPath(variant); err != nil {
				t.Fatalf("deniedMediaPath(%q) = %v, want allowed", variant, err)
			}
		}
	}

	// The refusal must never leak the directory part of the path.
	err := deniedMediaPath(filepath.Join("secrets", "id_rsa"))
	if err == nil || strings.Contains(err.Error(), "secrets") {
		t.Fatalf("denial leaks the path: %v", err)
	}
}

// sendMediaRecorder captures what the tool attempts to send.
type sendMediaRecorder struct {
	mu   sync.Mutex
	sent []OutboundMedia
	err  error
}

func (r *sendMediaRecorder) send(_ context.Context, m OutboundMedia) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.sent = append(r.sent, m)
	return nil
}

func (r *sendMediaRecorder) calls() []OutboundMedia {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]OutboundMedia(nil), r.sent...)
}

func mustJSONArgs(t *testing.T, args map[string]string) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSendMediaExecuteSuccess(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chart.png"), mediaPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &sendMediaRecorder{}
	tool := newSendMediaTool(sendMediaConfig{workDir: dir, send: rec.send})

	out, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{
		"path": "chart.png", "caption": "daily report",
	}))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	sent := rec.calls()
	if len(sent) != 1 {
		t.Fatalf("send calls = %d, want 1", len(sent))
	}
	m := sent[0]
	if m.Filename != "chart.png" || m.Kind != MediaKindImage || m.MIMEType != "image/png" || m.Caption != "daily report" {
		t.Fatalf("media = %+v", m)
	}
	if !bytes.Equal(m.Data, mediaPNG) {
		t.Fatal("sent data does not match the file")
	}
	if !strings.Contains(out, "Sent chart.png") || strings.Contains(out, dir) {
		t.Fatalf("result = %q", out)
	}
}

func TestSendMediaExecuteRejectsEscapedPath(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &sendMediaRecorder{}
	tool := newSendMediaTool(sendMediaConfig{workDir: workDir, send: rec.send})

	_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{
		"path": filepath.Join("..", "outside.txt"),
	}))
	if err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Fatalf("err = %v, want an escape rejection", err)
	}
	if len(rec.calls()) != 0 {
		t.Fatal("send must not be called for an escaped path")
	}
}

func TestSendMediaExecuteRejectsMissingAndEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	rec := &sendMediaRecorder{}
	tool := newSendMediaTool(sendMediaConfig{workDir: dir, send: rec.send})

	_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "missing.png"}))
	if err == nil {
		t.Fatal("missing file must be rejected")
	}

	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "empty.txt"}))
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err = %v, want an empty-file rejection", err)
	}
	if len(rec.calls()) != 0 {
		t.Fatal("send must not be called for invalid files")
	}
}

func TestSendMediaExecuteRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Sparse file: no real content is written.
	if err := os.Truncate(path, MaxOutboundMediaBytes+1); err != nil {
		t.Fatal(err)
	}
	rec := &sendMediaRecorder{}
	tool := newSendMediaTool(sendMediaConfig{workDir: dir, send: rec.send})

	_, err = tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "big.bin"}))
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("err = %v, want a size-limit rejection", err)
	}
	if len(rec.calls()) != 0 {
		t.Fatal("send must not be called for an oversized file")
	}
}

func TestSendMediaExecuteRejectsImageTypeMismatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.csv"), []byte("name,qty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &sendMediaRecorder{}
	tool := newSendMediaTool(sendMediaConfig{workDir: dir, send: rec.send})

	_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{
		"path": "report.csv", "as": "image",
	}))
	if err == nil || !strings.Contains(err.Error(), "not an image") {
		t.Fatalf("err = %v, want an image-type rejection", err)
	}
	if len(rec.calls()) != 0 {
		t.Fatal("send must not be called for a type mismatch")
	}
}

func TestSendMediaExecutePlatformLimitHints(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chart.png"), mediaPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("image limit below file limit suggests as=file", func(t *testing.T) {
		rec := &sendMediaRecorder{}
		tool := newSendMediaTool(sendMediaConfig{
			workDir: dir,
			limit: func(kind MediaKind) int64 {
				if kind == MediaKindImage {
					return 10
				}
				return 1000
			},
			send: rec.send,
		})
		_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "chart.png"}))
		if err == nil || !strings.Contains(err.Error(), "as=file") {
			t.Fatalf("err = %v, want an as=file suggestion", err)
		}
	})

	t.Run("equal limits suggest shrinking instead", func(t *testing.T) {
		rec := &sendMediaRecorder{}
		tool := newSendMediaTool(sendMediaConfig{
			workDir: dir,
			limit:   func(MediaKind) int64 { return 10 },
			send:    rec.send,
		})
		_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "chart.png"}))
		if err == nil || strings.Contains(err.Error(), "as=file") || !strings.Contains(err.Error(), "compress") {
			t.Fatalf("err = %v, want a compress suggestion without as=file", err)
		}
	})
}

func TestSendMediaExecutePropagatesSendError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chart.png"), mediaPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	tool := newSendMediaTool(sendMediaConfig{
		workDir: dir,
		send:    func(context.Context, OutboundMedia) error { return boom },
	})
	_, err := tool.Execute(context.Background(), mustJSONArgs(t, map[string]string{"path": "chart.png"}))
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the send error", err)
	}
}
