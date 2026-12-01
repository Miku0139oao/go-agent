package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// sendMediaArgs is the JSON payload of one send_media call.
type sendMediaArgs struct {
	Path    string `json:"path"`
	Caption string `json:"caption"`
	As      string `json:"as"`
}

// sendMediaConfig wires a chat-bound send_media tool.
type sendMediaConfig struct {
	// workDir is the workspace root files may be read from.
	workDir string
	// limit reports the platform's per-kind byte limit; nil or a non-positive
	// result falls back to MaxOutboundMediaBytes.
	limit func(kind MediaKind) int64
	// send delivers the media to the chat the tool is bound to.
	send func(ctx context.Context, media OutboundMedia) error
}

// sendMediaTool sends one local file from the workspace to the chat that
// created it. It is deliberately bound to that chat: the model cannot retarget
// it elsewhere. Sensitive names are refused, and the size is checked against
// the adapter's limit before the bytes are read into memory.
type sendMediaTool struct {
	workDir string
	limit   func(kind MediaKind) int64
	send    func(ctx context.Context, media OutboundMedia) error
}

// newSendMediaTool creates the chat-bound send_media tool.
func newSendMediaTool(cfg sendMediaConfig) *sendMediaTool {
	return &sendMediaTool{workDir: cfg.workDir, limit: cfg.limit, send: cfg.send}
}

// Name implements tools.Tool.
func (t *sendMediaTool) Name() string { return tools.SendMediaToolName }

// Description implements tools.Tool.
func (t *sendMediaTool) Description() string {
	return "Send a local file from the working directory to the current chat, as an image or as a document. " +
		"Use this when the user asks for a file: a generated chart, a CSV report, an archive or a patch. " +
		"Only paths inside the working directory are allowed, one file per call, up to the platform's size limit. " +
		"PNG/JPEG/WebP files are sent as images automatically; use as=file for anything else."
}

// ParametersSchema implements tools.Tool.
func (t *sendMediaTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "File path inside the working directory (absolute, or relative to it).",
			},
			"caption": map[string]any{
				"type":        "string",
				"description": "Optional message to send with the file (up to 1000 characters).",
			},
			"as": map[string]any{
				"type":        "string",
				"enum":        []string{string(MediaKindImage), string(MediaKindFile)},
				"description": "Send the file as an image or as a document. Defaults to detecting it from the content.",
			},
		},
		"required":             []string{"path"},
		"additionalProperties": false,
	}
}

// Execute implements tools.Tool.
func (t *sendMediaTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var in sendMediaArgs
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("send_media: decode arguments: %w", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", errors.New("send_media: path is required")
	}
	if t.send == nil {
		return "", errors.New("send_media: no chat is bound to this tool")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	resolved, rel, err := tools.ResolveWithinWorkspace(t.workDir, in.Path)
	if err != nil {
		return "", fmt.Errorf("send_media: %w", err)
	}
	if err := deniedMediaPath(rel); err != nil {
		return "", fmt.Errorf("send_media: %w", err)
	}
	name := filepath.Base(resolved)

	f, err := os.Open(resolved)
	if err != nil {
		return "", fmt.Errorf("send_media: open %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("send_media: stat %s: %w", name, err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("send_media: %s is not a regular file", name)
	}
	if st.Size() == 0 {
		return "", fmt.Errorf("send_media: %s is empty", name)
	}
	// Reject oversized files at stat time so they are never read into memory.
	if st.Size() > MaxOutboundMediaBytes {
		return "", fmt.Errorf("send_media: %s is %s, over the %s limit",
			name, humanBytes(st.Size()), humanBytes(MaxOutboundMediaBytes))
	}

	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", fmt.Errorf("send_media: read %s: %w", name, err)
	}
	kind, mimeType, err := classifyOutboundMedia(head[:n], in.As)
	if err != nil {
		return "", fmt.Errorf("send_media: %s: %w", name, err)
	}

	limit := t.limitFor(kind)
	if st.Size() > limit {
		return "", fmt.Errorf("send_media: %s is %s, over the %s %s limit; %s",
			name, humanBytes(st.Size()), humanBytes(limit), kind, sizeHint(kind, t.limitFor(MediaKindFile), limit))
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("send_media: rewind %s: %w", name, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", fmt.Errorf("send_media: read %s: %w", name, err)
	}
	// A length mismatch means the file changed between stat and read; sending
	// a partial or grown payload would misrepresent it.
	if int64(len(data)) != st.Size() {
		return "", fmt.Errorf("send_media: %s changed while reading; not sent", name)
	}

	filename, err := sanitizeMediaFilename(resolved)
	if err != nil {
		return "", fmt.Errorf("send_media: %w", err)
	}
	media := OutboundMedia{
		Filename: filename,
		MIMEType: mimeType,
		Caption:  redact.Redact(clipMediaCaption(in.Caption, maxMediaCaptionRunes)),
		Data:     data,
		Kind:     kind,
	}

	sendCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithTimeout(ctx, DefaultMediaSendTimeout)
		defer cancel()
	}
	if err := t.send(sendCtx, media); err != nil {
		return "", fmt.Errorf("send_media: %w", err)
	}
	return fmt.Sprintf("Sent %s (%s, %s) to this chat.", filename, mimeType, humanBytes(int64(len(data)))), nil
}

// limitFor returns the byte cap for kind.
func (t *sendMediaTool) limitFor(kind MediaKind) int64 {
	if t.limit != nil {
		if n := t.limit(kind); n > 0 {
			return n
		}
	}
	return MaxOutboundMediaBytes
}

// sizeHint phrases the actionable part of a size-limit error. Only suggest
// as=file when the platform's document limit is actually larger.
func sizeHint(kind MediaKind, fileLimit, limit int64) string {
	if kind == MediaKindImage && fileLimit > limit {
		return "send it with as=file instead"
	}
	return "compress the file or reduce its size"
}

// classifyOutboundMedia decides whether data is sent as an image or a
// document. Detection uses http.DetectContentType on the first 512 bytes.
// Auto-detection sends PNG, JPEG and WebP as images and everything else
// (including GIF, which platforms handle inconsistently) as a document.
// requested "" auto-detects, "image" requires supported image content, and
// "file" always sends a document.
func classifyOutboundMedia(data []byte, requested string) (MediaKind, string, error) {
	if len(data) == 0 {
		return "", "", errors.New("file is empty")
	}
	mimeType := strings.TrimSpace(http.DetectContentType(data))
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "":
		if autoImageMIME(NormalizeImageMIME(mimeType)) {
			return MediaKindImage, NormalizeImageMIME(mimeType), nil
		}
		return MediaKindFile, mimeType, nil
	case string(MediaKindImage):
		normalized := NormalizeImageMIME(mimeType)
		if !IsSupportedImageMIME(normalized) {
			return "", "", fmt.Errorf("content type %s is not an image; omit as or use as=file", mimeType)
		}
		return MediaKindImage, normalized, nil
	case string(MediaKindFile):
		return MediaKindFile, mimeType, nil
	default:
		return "", "", fmt.Errorf("invalid as value %q (valid: image, file)", requested)
	}
}

// autoImageMIME reports whether auto-detection sends mime as an image.
func autoImageMIME(mime string) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/webp":
		return true
	}
	return false
}

// sanitizeMediaFilename turns a path into a safe attachment filename: the
// basename, with control characters and path separators replaced by '_' and
// truncated to maxMediaFilenameRunes without losing the extension.
func sanitizeMediaFilename(path string) (string, error) {
	name := filepath.Base(strings.TrimSpace(path))
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return "", errors.New("file has no usable name")
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	name = b.String()

	if runes := []rune(name); len(runes) > maxMediaFilenameRunes {
		ext := filepath.Ext(name)
		extRunes := []rune(ext)
		keep := maxMediaFilenameRunes - len(extRunes)
		if keep > 0 {
			stem := []rune(strings.TrimSuffix(name, ext))
			if keep < len(stem) {
				stem = stem[:keep]
			}
			name = string(stem) + ext
		} else {
			name = string(runes[:maxMediaFilenameRunes])
		}
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", errors.New("file has no usable name")
	}
	return name, nil
}

// clipMediaCaption trims s and clips it to maxRunes runes.
func clipMediaCaption(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return s
}

// deniedMediaDirectories are path segments that never leave the machine.
var deniedMediaDirectories = []string{".git", ".ssh", ".aws", ".gnupg"}

// deniedMediaNames are basenames that never leave the machine.
var deniedMediaNames = []string{
	"credentials.json", "mcp_tokens.json", "whatsapp.db",
	".netrc", ".git-credentials", ".envrc", ".npmrc",
}

// deniedMediaExtensions are extensions that never leave the machine.
var deniedMediaExtensions = []string{".pem", ".key", ".p12", ".pfx", ".kdbx"}

// deniedSSHKeyNames are the OpenSSH key basenames (with or without ".pub").
var deniedSSHKeyNames = []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"}

// deniedMediaPath reports an error when rel names a sensitive file. rel is
// workspace-relative; both separators are understood and comparison is
// case-insensitive because Windows paths are. This is a best-effort denylist:
// copying or renaming a secret first still bypasses it, which is a documented
// residual risk of sending files from an agent workspace at all.
func deniedMediaPath(rel string) error {
	segments := strings.Split(strings.ReplaceAll(rel, "\\", "/"), "/")
	for _, segment := range segments {
		for _, denied := range deniedMediaDirectories {
			if strings.EqualFold(segment, denied) {
				return fmt.Errorf("refusing to send a file inside %s/", denied)
			}
		}
	}

	name := ""
	for i := len(segments) - 1; i >= 0; i-- {
		if segments[i] != "" && segments[i] != "." {
			name = segments[i]
			break
		}
	}
	if name == "" {
		name = filepath.Base(rel)
	}
	if strings.HasPrefix(strings.ToLower(name), ".env") {
		return fmt.Errorf("refusing to send sensitive file %q", name)
	}
	for _, denied := range deniedMediaNames {
		if strings.EqualFold(name, denied) {
			return fmt.Errorf("refusing to send sensitive file %q", name)
		}
	}
	for _, key := range deniedSSHKeyNames {
		if strings.EqualFold(name, key) || strings.EqualFold(name, key+".pub") {
			return fmt.Errorf("refusing to send sensitive file %q", name)
		}
	}
	ext := strings.ToLower(filepath.Ext(name))
	for _, denied := range deniedMediaExtensions {
		if ext == denied {
			return fmt.Errorf("refusing to send sensitive file %q", name)
		}
	}
	return nil
}

// optionalString converts s to a protobuf string pointer, nil when empty.
// WhatsApp omits unset optional fields.
func optionalString(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return proto.String(s)
}

// humanBytes renders a byte count with binary units, e.g. "48.2 KiB".
func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	units := []string{"KiB", "MiB", "GiB"}
	for _, unit := range units {
		value /= 1024
		if value < 1024 {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return fmt.Sprintf("%.1f TiB", value/1024)
}
