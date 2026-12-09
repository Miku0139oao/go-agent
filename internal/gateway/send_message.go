package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Batch bounds for one send_message call. They mirror the cron delivery
// budget: a single call cannot flood a chat or pull more than one run's worth
// of attachments into memory.
const (
	// maxSendMessages caps the messages one call may carry.
	maxSendMessages = 10
	// maxSendFilesPerMessage caps the attachments of one message.
	maxSendFilesPerMessage = 4
	// maxSendFilesTotal caps the attachments of the whole call.
	maxSendFilesTotal = 8
	// maxSendBytesTotal caps the attachment bytes of the whole call.
	maxSendBytesTotal = 32 * 1024 * 1024
)

// sendMessageFile is one attachment of a batch message. In JSON it is either
// a plain path string or an object {"path", "as"}; "as" (image|file) overrides
// content-based classification, matching the send_media argument of the same
// name so an image over the platform's image cap can still be sent as a
// document.
type sendMessageFile struct {
	Path string
	As   string
}

// UnmarshalJSON accepts both the string and the object form. The object form
// decodes strictly so a misspelled key cannot silently change the file's kind.
func (f *sendMessageFile) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var path string
		if err := json.Unmarshal(trimmed, &path); err != nil {
			return err
		}
		f.Path, f.As = path, ""
		return nil
	}
	var obj struct {
		Path string `json:"path"`
		As   string `json:"as"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("file entry must be a path string or an object with path/as: %w", err)
	}
	f.Path, f.As = obj.Path, obj.As
	return nil
}

// sendMessageEntry is one message of a batch: its text and the files to send
// with it.
type sendMessageEntry struct {
	Text  string            `json:"text"`
	Files []sendMessageFile `json:"files"`
}

// sendMessageArgs is the JSON payload of one send_message call.
type sendMessageArgs struct {
	// To names a configured destination by its label.
	To       string             `json:"to"`
	Platform string             `json:"platform"`
	ChatID   string             `json:"chat_id"`
	Messages []sendMessageEntry `json:"messages"`
}

// sendMessageConfig wires one send_message tool.
type sendMessageConfig struct {
	// workDir roots attachment paths; only files inside it may be sent.
	workDir string
	// current is the chat the session is bound to: the default target and
	// always permitted. nil outside chat sessions (cron), where every target
	// must be named and allow-listed.
	current *Target
	// allowed lists the operator's gateway.send_targets destinations the
	// model may address (by label, or by platform and chat id).
	allowed []config.SendTargetConfig
	// adapter resolves a platform name to its live adapter.
	adapter func(platform string) (Adapter, bool)
	// limit reports the platform's per-kind attachment byte limit.
	limit func(platform string, kind MediaKind) int64
	logf  func(format string, args ...any)
}

// sendMessageTool sends messages and attachments on demand: to the chat the
// tool is bound to, or to a destination the operator configured in
// gateway.send_targets. Unlike send_media it is not limited to one file or to
// the current chat, so the agent can notify the user proactively, deliver a
// burst of results, or forward the same output to a second platform.
type sendMessageTool struct {
	cfg sendMessageConfig
}

// newSendMessageTool creates the send_message tool.
func newSendMessageTool(cfg sendMessageConfig) *sendMessageTool {
	return &sendMessageTool{cfg: cfg}
}

// Name implements tools.Tool.
func (t *sendMessageTool) Name() string { return tools.SendMessageToolName }

// Description implements tools.Tool.
func (t *sendMessageTool) Description() string {
	var b strings.Builder
	b.WriteString("Send one or more messages on Discord or WhatsApp, each optionally with file attachments from the working directory. " +
		"Use this to reach the user proactively (progress notes, results, alerts) or to deliver several messages and files in one call.")
	if t.cfg.current != nil {
		b.WriteString(" Omit the destination to send to the current chat.")
	}
	if len(t.cfg.allowed) > 0 {
		b.WriteString(" Configured destinations (pick by meaning, or pass to=\"<label>\"): ")
		for i, target := range t.cfg.allowed {
			if i > 0 {
				b.WriteString("; ")
			}
			label := strings.TrimSpace(target.Label)
			address := strings.TrimSpace(target.Platform) + ":" + strings.TrimSpace(target.ChatID)
			if label != "" {
				fmt.Fprintf(&b, "%q (%s)", label, address)
			} else {
				b.WriteString(address)
			}
			if use := strings.TrimSpace(target.UseFor); use != "" {
				fmt.Fprintf(&b, " — %s", use)
			}
		}
		b.WriteString(".")
	} else if t.cfg.current == nil {
		b.WriteString(" No destinations are configured; the operator must add gateway.send_targets.")
	}
	b.WriteString(" Choose the destination that fits what the user asked for, and format the text for that platform: " +
		"Discord renders Markdown (chunked at 1950 runes) and turns <@user-id> into a real ping (user mentions only; @everyone and role mentions never ping); " +
		"WhatsApp renders plain text (chunked at 4000 runes). ")
	fmt.Fprintf(&b, "Limits: %d messages per call, %d files per message, %d files and %s in total. ",
		maxSendMessages, maxSendFilesPerMessage, maxSendFilesTotal, humanBytes(maxSendBytesTotal))
	b.WriteString("A message with a single file and a short text sends the text as that file's caption; longer text is sent as its own message first. " +
		"PNG/JPEG/WebP files are sent as images automatically; pass a file as {\"path\":…,\"as\":\"file\"} to send an image as a document.")
	return b.String()
}

// ParametersSchema implements tools.Tool.
func (t *sendMessageTool) ParametersSchema() map[string]any {
	platformDesc := `Messaging platform: "discord" or "whatsapp".`
	chatDesc := "Destination chat: a Discord channel ID or a WhatsApp JID."
	if t.cfg.current != nil {
		platformDesc += " Defaults to the current chat's platform."
		chatDesc += " Defaults to the current chat; other chats must be listed in gateway.send_targets."
	} else {
		platformDesc += " Required: this session has no current chat."
		chatDesc += " Required: name an allow-listed destination (with platform, or use to)."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"to": map[string]any{
				"type":        "string",
				"description": "Configured destination by label (see the destination list in this tool's description). Use either to or platform/chat_id, not both.",
			},
			"platform": map[string]any{
				"type":        "string",
				"description": platformDesc,
			},
			"chat_id": map[string]any{
				"type":        "string",
				"description": chatDesc,
			},
			"messages": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": maxSendMessages,
				"description": "Messages to send, in order. Each needs text, files, or both. " +
					"Attachments are sent after their message's text.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"text": map[string]any{
							"type":        "string",
							"description": "Message text. Long text is split into platform-sized chunks.",
						},
						"files": map[string]any{
							"type":        "array",
							"maxItems":    maxSendFilesPerMessage,
							"description": "Attachments inside the working directory. A plain path string is classified by content; an object sets path and as (image|file).",
							"items": map[string]any{
								"anyOf": []any{
									map[string]any{"type": "string"},
									map[string]any{
										"type": "object",
										"properties": map[string]any{
											"path": map[string]any{"type": "string"},
											"as": map[string]any{
												"type": "string",
												"enum": []string{string(MediaKindImage), string(MediaKindFile)},
											},
										},
										"required":             []string{"path"},
										"additionalProperties": false,
									},
								},
							},
						},
					},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"messages"},
		"additionalProperties": false,
	}
}

// Execute implements tools.Tool.
func (t *sendMessageTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var in sendMessageArgs
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", fmt.Errorf("send_message: decode arguments: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", errors.New("send_message: unexpected trailing data after the arguments object")
	}
	if len(in.Messages) == 0 {
		return "", errors.New("send_message: messages is required")
	}
	if len(in.Messages) > maxSendMessages {
		return "", fmt.Errorf("send_message: %d messages in one call; the limit is %d", len(in.Messages), maxSendMessages)
	}
	platform, chatID, err := t.resolveTarget(in)
	if err != nil {
		return "", err
	}
	if t.cfg.adapter == nil {
		return "", errors.New("send_message: no messaging adapters are running")
	}
	adapter, ok := t.cfg.adapter(platform)
	if !ok {
		return "", fmt.Errorf("send_message: no adapter registered for platform %q", platform)
	}
	if err := t.checkPermitted(platform, chatID); err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Validate and load the whole batch before sending anything: a bad path
	// or an oversized attachment must fail the call without leaving half of
	// it delivered.
	type plannedMessage struct {
		text  string
		files []OutboundMedia
	}
	plans := make([]plannedMessage, 0, len(in.Messages))
	filesTotal := 0
	var bytesTotal int64
	for i, entry := range in.Messages {
		text := strings.TrimSpace(entry.Text)
		if text == "" && len(entry.Files) == 0 {
			return "", fmt.Errorf("send_message: message %d has neither text nor files", i+1)
		}
		if len(entry.Files) > maxSendFilesPerMessage {
			return "", fmt.Errorf("send_message: message %d carries %d files; the limit is %d",
				i+1, len(entry.Files), maxSendFilesPerMessage)
		}
		filesTotal += len(entry.Files)
		if filesTotal > maxSendFilesTotal {
			return "", fmt.Errorf("send_message: %d files in one call; the limit is %d", filesTotal, maxSendFilesTotal)
		}
		plan := plannedMessage{text: redact.Redact(text)}
		for _, file := range entry.Files {
			media, err := loadOutboundMedia(t.cfg.workDir, file.Path, file.As, t.limitFor(platform))
			if err != nil {
				return "", fmt.Errorf("send_message: message %d: %w", i+1, err)
			}
			bytesTotal += int64(len(media.Data))
			if bytesTotal > maxSendBytesTotal {
				return "", fmt.Errorf("send_message: attachments exceed the %s per-call limit", humanBytes(maxSendBytesTotal))
			}
			plan.files = append(plan.files, media)
		}
		plans = append(plans, plan)
	}
	mediaAdapter, mediaOK := adapter.(MediaAdapter)
	if filesTotal > 0 && !mediaOK {
		return "", fmt.Errorf("send_message: platform %q cannot send files", platform)
	}

	target := Target{Platform: platform, ChatID: chatID}
	delivered := 0
	fail := func(index int, err error) (string, error) {
		return "", fmt.Errorf("send_message: delivered %d message(s) to %s/%s before batch item %d of %d failed: %w",
			delivered, platform, chatID, index+1, len(plans), err)
	}
	for i, plan := range plans {
		// One attachment with a short text: a single platform message with
		// the text as the caption, which is how chat users expect a captioned
		// photo or document to arrive.
		if plan.text != "" && len(plan.files) == 1 && utf8.RuneCountInString(plan.text) <= maxMediaCaptionRunes {
			media := plan.files[0]
			media.Caption = clipMediaCaption(plan.text, maxMediaCaptionRunes)
			if err := t.sendMedia(ctx, mediaAdapter, target, media); err != nil {
				return fail(i, err)
			}
			delivered++
			continue
		}
		if plan.text != "" {
			if err := adapter.SendText(ctx, target, plan.text); err != nil {
				return fail(i, err)
			}
			delivered++
		}
		for _, media := range plan.files {
			if err := t.sendMedia(ctx, mediaAdapter, target, media); err != nil {
				return fail(i, err)
			}
			delivered++
		}
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: send_message: delivered %d message(s) with %d file(s) to %s/%s",
			delivered, filesTotal, platform, chatID)
	}
	if filesTotal == 0 {
		return fmt.Sprintf("Sent %d message(s) to %s/%s.", delivered, platform, chatID), nil
	}
	return fmt.Sprintf("Sent %d message(s) with %d file attachment(s) to %s/%s.", delivered, filesTotal, platform, chatID), nil
}

// resolveTarget applies the destination defaults and the label lookup: "to"
// addresses a configured destination by name; otherwise the platform and chat
// both default to the bound chat, and a named chat on the bound platform also
// defaults its platform.
func (t *sendMessageTool) resolveTarget(in sendMessageArgs) (platform, chatID string, err error) {
	to := strings.TrimSpace(in.To)
	rawPlatform := strings.TrimSpace(in.Platform)
	rawChatID := strings.TrimSpace(in.ChatID)
	if to != "" {
		if rawPlatform != "" || rawChatID != "" {
			return "", "", errors.New("send_message: use either to or platform/chat_id, not both")
		}
		target, err := t.targetByLabel(to)
		if err != nil {
			return "", "", err
		}
		return strings.ToLower(strings.TrimSpace(target.Platform)), strings.TrimSpace(target.ChatID), nil
	}
	platform = strings.ToLower(rawPlatform)
	chatID = rawChatID
	current := t.cfg.current
	if platform == "" && current != nil {
		platform = current.Platform
	}
	if chatID == "" && current != nil && platform == current.Platform {
		chatID = current.ChatID
	}
	if platform == "" {
		return "", "", errors.New("send_message: platform is required: this session has no current chat, so name a destination with to, or platform and chat_id")
	}
	if chatID == "" {
		return "", "", fmt.Errorf("send_message: chat_id is required for platform %q: only the current chat may be omitted", platform)
	}
	return platform, chatID, nil
}

// targetByLabel resolves a configured destination label. Labels are matched
// case-insensitively and must be unique (config validation enforces that); an
// ambiguous match still fails here for configs built without validation.
func (t *sendMessageTool) targetByLabel(label string) (config.SendTargetConfig, error) {
	var matches []config.SendTargetConfig
	for _, target := range t.cfg.allowed {
		if strings.EqualFold(strings.TrimSpace(target.Label), label) {
			matches = append(matches, target)
		}
	}
	switch len(matches) {
	case 0:
		return config.SendTargetConfig{}, fmt.Errorf("send_message: no configured destination is labeled %q; pass platform and chat_id, or a label from this tool's description", label)
	case 1:
		return matches[0], nil
	default:
		return config.SendTargetConfig{}, fmt.Errorf("send_message: label %q matches %d destinations; pass platform and chat_id instead", label, len(matches))
	}
}

// checkPermitted enforces the target policy: the bound chat is always
// permitted, anything else must be a gateway.send_targets entry.
func (t *sendMessageTool) checkPermitted(platform, chatID string) error {
	current := t.cfg.current
	if current != nil && platform == current.Platform && chatID == current.ChatID {
		return nil
	}
	if !sendTargetAllowed(t.cfg.allowed, platform, chatID) {
		return fmt.Errorf("send_message: target %s/%s is not permitted; add \"%s:%s\" to gateway.send_targets to allow it",
			platform, chatID, platform, chatID)
	}
	return nil
}

// sendTargetAllowed reports whether the configured allow-list contains the
// platform/chat pair. The platform matches case-insensitively and the chat id
// exactly (JIDs and channel IDs are case-sensitive identifiers).
func sendTargetAllowed(entries []config.SendTargetConfig, platform, chatID string) bool {
	for _, entry := range entries {
		if strings.EqualFold(strings.TrimSpace(entry.Platform), platform) && strings.TrimSpace(entry.ChatID) == chatID {
			return true
		}
	}
	return false
}

// limitFor returns the loader limit function for platform, falling back to the
// hard cap when the adapter declares none.
func (t *sendMessageTool) limitFor(platform string) func(kind MediaKind) int64 {
	return func(kind MediaKind) int64 {
		if t.cfg.limit != nil {
			if n := t.cfg.limit(platform, kind); n > 0 {
				return n
			}
		}
		return MaxOutboundMediaBytes
	}
}

// sendMedia uploads one attachment under the shared send timeout.
func (t *sendMessageTool) sendMedia(ctx context.Context, media MediaAdapter, target Target, m OutboundMedia) error {
	sendCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithTimeout(ctx, DefaultMediaSendTimeout)
		defer cancel()
	}
	if err := media.SendMedia(sendCtx, target, m); err != nil {
		return err
	}
	if t.cfg.logf != nil {
		t.cfg.logf("gateway: send_message: sent %q (%d bytes, %s) to %s/%s",
			m.Filename, len(m.Data), m.MIMEType, target.Platform, target.ChatID)
	}
	return nil
}
