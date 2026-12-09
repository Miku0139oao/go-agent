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
	"github.com/disgoorg/snowflake/v2"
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
	// Discord embed size limits.
	maxEmbedTitleRunes       = 256
	maxEmbedDescriptionRunes = 4096
	maxEmbedFields           = 25
	maxEmbedFieldNameRunes   = 256
	maxEmbedFieldValueRunes  = 1024
	maxEmbedFooterRunes      = 2048
	// maxEmbedTotalRunes caps the sum of an embed's text parts.
	maxEmbedTotalRunes = 6000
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

// sendMessageEmbedField is one field of an outbound embed.
type sendMessageEmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// sendMessageEmbed is the rich embed of one batch message (Discord renders it
// as an embed card; other platforms refuse it).
type sendMessageEmbed struct {
	Title       string                  `json:"title"`
	Description string                  `json:"description"`
	URL         string                  `json:"url"`
	Color       int                     `json:"color"`
	Footer      string                  `json:"footer"`
	Fields      []sendMessageEmbedField `json:"fields"`
}

// toOutbound converts the argument form into the adapter form.
func (e *sendMessageEmbed) toOutbound() OutboundEmbed {
	out := OutboundEmbed{Title: e.Title, Description: e.Description, URL: e.URL, Color: e.Color, Footer: e.Footer}
	for _, field := range e.Fields {
		out.Fields = append(out.Fields, OutboundEmbedField{Name: field.Name, Value: field.Value, Inline: field.Inline})
	}
	return out
}

// sendMessageEntry is one message of a batch: its text, the files to send
// with it, and optional decorations (quoted reply, WhatsApp mention metadata,
// Discord embed).
type sendMessageEntry struct {
	Text     string            `json:"text"`
	Files    []sendMessageFile `json:"files"`
	ReplyTo  string            `json:"reply_to"`
	Mentions []string          `json:"mentions"`
	Embed    *sendMessageEmbed `json:"embed"`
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
	// lastInbound reports the last message the router admitted in the bound
	// chat. WhatsApp quotes must name that message (its author JID keys the
	// quote); nil outside chat sessions.
	lastInbound func() (InboundRef, bool)
	logf        func(format string, args ...any)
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
		"PNG/JPEG/WebP files are sent as images automatically; pass a file as {\"path\":…,\"as\":\"file\"} to send an image as a document. " +
		"Optional per-message decorations: reply_to quotes a message (Discord: any message id in the chat; WhatsApp: reply_to \"this\" quotes the message that triggered this turn, the only quotable one, because WhatsApp keys a quote by its author; a decorated WhatsApp message must fit one 4000-character message); " +
		"mentions lists WhatsApp user JIDs whose @number tokens in the text become real mentions (WhatsApp only); " +
		"embed sends a Discord embed card (title, description, url, color, footer, fields[] with name/value/inline).")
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
				"description": "Messages to send, in order. Each needs text, files, an embed, or a combination. " +
					"Attachments are sent after their message's text; an embed is sent after the text and before the files.",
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
						"reply_to": map[string]any{
							"type":        "string",
							"description": "Message ID to quote. Discord: any message id in the target chat. WhatsApp: \"this\" to quote the message that triggered this turn (the only quotable message; its author JID keys the quote).",
						},
						"mentions": map[string]any{
							"type":        "array",
							"items":       map[string]any{"type": "string"},
							"description": "WhatsApp only: user JIDs whose @number tokens in the text render as mentions.",
						},
						"embed": map[string]any{
							"type":        "object",
							"description": "Discord only: an embed card sent as its own message after the text.",
							"properties": map[string]any{
								"title":       map[string]any{"type": "string", "description": fmt.Sprintf("Embed title (≤%d characters).", maxEmbedTitleRunes)},
								"description": map[string]any{"type": "string", "description": fmt.Sprintf("Embed body (≤%d characters).", maxEmbedDescriptionRunes)},
								"url":         map[string]any{"type": "string", "description": "URL the title links to (http/https)."},
								"color":       map[string]any{"type": "integer", "minimum": 0, "maximum": 0xFFFFFF, "description": "Side-bar color as a decimal RGB value."},
								"footer":      map[string]any{"type": "string", "description": fmt.Sprintf("Footer text (≤%d characters).", maxEmbedFooterRunes)},
								"fields": map[string]any{
									"type":     "array",
									"maxItems": maxEmbedFields,
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"name":   map[string]any{"type": "string", "description": fmt.Sprintf("Field name (≤%d characters).", maxEmbedFieldNameRunes)},
											"value":  map[string]any{"type": "string", "description": fmt.Sprintf("Field value (≤%d characters).", maxEmbedFieldValueRunes)},
											"inline": map[string]any{"type": "boolean", "description": "Lay the field out inline beside its neighbors."},
										},
										"required":             []string{"name", "value"},
										"additionalProperties": false,
									},
								},
							},
							"additionalProperties": false,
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

	// Validate and load the whole batch before sending anything: a bad path,
	// an oversized attachment or an unsupported decoration must fail the call
	// without leaving half of it delivered.
	type plannedMessage struct {
		text        string
		files       []OutboundMedia
		replyTo     string
		replyAuthor string
		mentions    []string
		embed       *OutboundEmbed
	}
	plans := make([]plannedMessage, 0, len(in.Messages))
	filesTotal := 0
	var bytesTotal int64
	usesOptions, usesEmbed := false, false
	for i, entry := range in.Messages {
		text := strings.TrimSpace(entry.Text)
		if text == "" && len(entry.Files) == 0 && entry.Embed == nil {
			return "", fmt.Errorf("send_message: message %d has no text, files or embed", i+1)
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
		if replyTo := strings.TrimSpace(entry.ReplyTo); replyTo != "" {
			if plan.text == "" {
				return "", fmt.Errorf("send_message: message %d has reply_to but no text to reply with", i+1)
			}
			switch platform {
			case "whatsapp":
				ref, tracked := InboundRef{}, false
				if t.cfg.lastInbound != nil {
					ref, tracked = t.cfg.lastInbound()
				}
				trackedHere := tracked && ref.Platform == "whatsapp" && ref.ChatID == chatID && ref.MessageID != ""
				// "this"/"trigger" name the turn's triggering message without
				// requiring the model to know its platform ID (the prompt does
				// not carry it).
				switch strings.ToLower(replyTo) {
				case "this", "trigger":
					if !trackedHere {
						return "", fmt.Errorf("send_message: message %d quotes %q, but this turn has no tracked WhatsApp inbound message to quote", i+1, replyTo)
					}
					replyTo = ref.MessageID
				}
				if !trackedHere || replyTo != ref.MessageID {
					return "", fmt.Errorf("send_message: message %d quotes %s, but WhatsApp quotes must name the message that triggered this turn (reply_to \"this\") — its author JID keys the quote of %s",
						i+1, replyTo, chatID)
				}
				plan.replyAuthor = ref.ParticipantJID
				if plan.replyAuthor == "" {
					plan.replyAuthor = ref.UserID
				}
				if plan.replyAuthor == "" {
					return "", fmt.Errorf("send_message: message %d: the tracked inbound message has no author JID", i+1)
				}
				plan.replyTo = replyTo
			case "discord":
				// snowflake.Parse accepts "0" and "null" as the zero id; those
				// are not real messages and must not slip through.
				if id, err := snowflake.Parse(replyTo); err != nil || id == 0 {
					return "", fmt.Errorf("send_message: message %d has reply_to %q, which is not a Discord message id", i+1, replyTo)
				}
				plan.replyTo = replyTo
			default:
				return "", fmt.Errorf("send_message: platform %q does not support reply_to", platform)
			}
			usesOptions = true
		}
		if len(entry.Mentions) > 0 {
			if platform != "whatsapp" {
				return "", fmt.Errorf("send_message: message %d: mentions are a WhatsApp feature; on Discord put <@user-id> tokens in the text", i+1)
			}
			if plan.text == "" {
				return "", fmt.Errorf("send_message: message %d lists mentions but has no text", i+1)
			}
			for _, raw := range entry.Mentions {
				if mention := strings.TrimSpace(raw); mention != "" {
					// Validate now: a malformed mention must fail the call
					// before earlier batch items are delivered.
					if _, err := parseUserJID("mention", mention); err != nil {
						return "", fmt.Errorf("send_message: message %d: %w", i+1, err)
					}
					plan.mentions = append(plan.mentions, mention)
				}
			}
			if len(plan.mentions) > 0 {
				usesOptions = true
			}
		}
		if platform == "whatsapp" && (plan.replyTo != "" || len(plan.mentions) > 0) {
			// A decorated message is one ExtendedTextMessage and cannot be
			// chunked; enforce the single-message limit during planning, not
			// mid-batch in the adapter.
			if count := utf8.RuneCountInString(plan.text); count > whatsappChunkRunes {
				return "", fmt.Errorf("send_message: message %d is decorated (reply_to/mentions) and must fit one WhatsApp message of %d characters, got %d",
					i+1, whatsappChunkRunes, count)
			}
		}
		if entry.Embed != nil {
			if platform != "discord" {
				return "", fmt.Errorf("send_message: message %d: embed cards are a Discord feature", i+1)
			}
			embed, err := validateSendEmbed(entry.Embed)
			if err != nil {
				return "", fmt.Errorf("send_message: message %d: %w", i+1, err)
			}
			plan.embed = &embed
			usesEmbed = true
		}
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
	optionsAdapter, optionsOK := adapter.(OptionsTextAdapter)
	if usesOptions && !optionsOK {
		return "", fmt.Errorf("send_message: platform %q does not support reply_to or mentions", platform)
	}
	embedAdapter, embedOK := adapter.(EmbedAdapter)
	if usesEmbed && !embedOK {
		return "", fmt.Errorf("send_message: platform %q cannot send embed cards", platform)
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
		// photo or document to arrive. Decorated messages never fold the text
		// into a caption.
		if plan.replyTo == "" && len(plan.mentions) == 0 && plan.embed == nil &&
			plan.text != "" && len(plan.files) == 1 && utf8.RuneCountInString(plan.text) <= maxMediaCaptionRunes {
			media := plan.files[0]
			media.Caption = clipMediaCaption(plan.text, maxMediaCaptionRunes)
			if err := t.sendMedia(ctx, mediaAdapter, target, media); err != nil {
				return fail(i, err)
			}
			delivered++
			continue
		}
		if plan.text != "" {
			var err error
			if plan.replyTo != "" || len(plan.mentions) > 0 {
				err = optionsAdapter.SendTextWithOptions(ctx, target, plan.text, TextOptions{
					ReplyTo:     plan.replyTo,
					ReplyAuthor: plan.replyAuthor,
					Mentions:    plan.mentions,
				})
			} else {
				err = adapter.SendText(ctx, target, plan.text)
			}
			if err != nil {
				return fail(i, err)
			}
			delivered++
		}
		if plan.embed != nil {
			if err := embedAdapter.SendEmbed(ctx, target, *plan.embed); err != nil {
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

// validateSendEmbed applies Discord's embed limits and redacts the content,
// returning the adapter-neutral form.
func validateSendEmbed(e *sendMessageEmbed) (OutboundEmbed, error) {
	title := redact.Redact(strings.TrimSpace(e.Title))
	description := redact.Redact(strings.TrimSpace(e.Description))
	if title == "" && description == "" {
		return OutboundEmbed{}, errors.New("embed needs a title or a description")
	}
	if count := utf8.RuneCountInString(title); count > maxEmbedTitleRunes {
		return OutboundEmbed{}, fmt.Errorf("embed title is capped at %d characters, got %d", maxEmbedTitleRunes, count)
	}
	if count := utf8.RuneCountInString(description); count > maxEmbedDescriptionRunes {
		return OutboundEmbed{}, fmt.Errorf("embed description is capped at %d characters, got %d", maxEmbedDescriptionRunes, count)
	}
	out := OutboundEmbed{Title: title, Description: description}
	if url := strings.TrimSpace(e.URL); url != "" {
		// URLs are model output too: redact exactly like the text parts.
		url = redact.Redact(url)
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
			return OutboundEmbed{}, errors.New("embed url must start with http:// or https://")
		}
		out.URL = url
	}
	if e.Color < 0 || e.Color > 0xFFFFFF {
		return OutboundEmbed{}, fmt.Errorf("embed color must be 0-16777215, got %d", e.Color)
	}
	out.Color = e.Color
	if footer := redact.Redact(strings.TrimSpace(e.Footer)); footer != "" {
		if count := utf8.RuneCountInString(footer); count > maxEmbedFooterRunes {
			return OutboundEmbed{}, fmt.Errorf("embed footer is capped at %d characters, got %d", maxEmbedFooterRunes, count)
		}
		out.Footer = footer
	}
	if len(e.Fields) > maxEmbedFields {
		return OutboundEmbed{}, fmt.Errorf("embed carries %d fields; the limit is %d", len(e.Fields), maxEmbedFields)
	}
	for i, field := range e.Fields {
		name := redact.Redact(strings.TrimSpace(field.Name))
		value := redact.Redact(strings.TrimSpace(field.Value))
		if name == "" || value == "" {
			return OutboundEmbed{}, fmt.Errorf("embed field %d needs both name and value", i+1)
		}
		if count := utf8.RuneCountInString(name); count > maxEmbedFieldNameRunes {
			return OutboundEmbed{}, fmt.Errorf("embed field %d name is capped at %d characters, got %d", i+1, maxEmbedFieldNameRunes, count)
		}
		if count := utf8.RuneCountInString(value); count > maxEmbedFieldValueRunes {
			return OutboundEmbed{}, fmt.Errorf("embed field %d value is capped at %d characters, got %d", i+1, maxEmbedFieldValueRunes, count)
		}
		out.Fields = append(out.Fields, OutboundEmbedField{Name: name, Value: value, Inline: field.Inline})
	}
	// Discord rejects an embed whose title + description + footer + all field
	// names and values exceed 6000 characters; check it here so the batch
	// fails before anything is delivered.
	total := utf8.RuneCountInString(out.Title) + utf8.RuneCountInString(out.Description) + utf8.RuneCountInString(out.Footer)
	for _, field := range out.Fields {
		total += utf8.RuneCountInString(field.Name) + utf8.RuneCountInString(field.Value)
	}
	if total > maxEmbedTotalRunes {
		return OutboundEmbed{}, fmt.Errorf("embed text totals %d characters; Discord caps an embed's title, description, footer and fields at %d", total, maxEmbedTotalRunes)
	}
	return out, nil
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
