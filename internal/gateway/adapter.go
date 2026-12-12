// Package gateway connects the agent to messaging platforms. Each platform
// implements Adapter, while ApprovalBroker and ChunkText provide the shared
// approval and message-splitting machinery.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/stt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Target identifies one destination on a messaging platform.
type Target struct {
	// Platform is the adapter name, e.g. "whatsapp" or "discord".
	Platform string
	// ChatID addresses the conversation: a WhatsApp JID or a Discord channel ID.
	ChatID string
	// UserID identifies the human on the platform. Approvals are scoped to it.
	UserID string
	// DisplayName is a human-friendly name used in logs and prompts.
	DisplayName string
}

// Image limits shared by every adapter. They bound what a single platform
// message may pull into memory before the agent sees it.
const (
	// MaxImageBytesPerFile rejects one image bigger than 5 MiB.
	MaxImageBytesPerFile = 5 * 1024 * 1024
	// MaxImagesPerMessage caps how many images one message may carry.
	MaxImagesPerMessage = 4
	// MaxAudioBytesPerFile rejects one audio attachment bigger than 16 MiB.
	MaxAudioBytesPerFile = 16 * 1024 * 1024
	// MaxAudioPerMessage caps how many audio attachments are transcribed.
	MaxAudioPerMessage = 2
)

// ImageAttachment is one downloaded image from an incoming message.
// MIMEType is always normalized by NormalizeImageMIME.
type ImageAttachment struct {
	MIMEType string
	Data     []byte
	Filename string
}

// AudioAttachment is one downloaded voice/audio attachment awaiting
// transcription.
type AudioAttachment struct {
	MIMEType string
	Data     []byte
	Filename string
}

// QuotedMessage is the message an incoming reply references (Discord's
// message_reference, WhatsApp's quote-reply context), reduced to what the
// agent needs to understand what "this" or "it" points at.
type QuotedMessage struct {
	// Author is the quoted message's display name; AuthorID its user ID. The
	// author may be empty when the platform cannot name it (an unresolvable
	// WhatsApp participant, the account itself); the router then renders a
	// role phrase instead of the name.
	Author   string
	AuthorID string
	// Bot reports whether the quoted message was written by a bot (usually
	// the gateway's own earlier answer).
	Bot bool
	// Text is the quoted content, already truncated for the prompt, plus an
	// attachment summary when the message carried only or extra attachments.
	Text string
	// Timestamp is when the quoted message was sent, when known. WhatsApp
	// carries no timestamp for quoted messages, so it stays zero there.
	Timestamp time.Time
}

// IncomingMessage is one message that passed the adapter's allowlist.
type IncomingMessage struct {
	ID     string
	Target Target
	// ParticipantJID is the platform-native author identity when it differs
	// from Target.UserID (WhatsApp: the raw sender JID, a LID in LID-addressed
	// groups, where UserID is canonicalized to the phone number).
	ParticipantJID string
	Text           string
	IsDM           bool
	IsSelfChat     bool
	IsMentioned    bool
	Timestamp      time.Time
	// Images holds the downloaded image attachments of the message, at most
	// MaxImagesPerMessage, each at most MaxImageBytesPerFile.
	Images []ImageAttachment

	// Quoted carries the message this one directly replies to, when the
	// platform provides it. The router prepends it to the turn text so even
	// a fresh session sees what the user was referring to.
	Quoted *QuotedMessage

	// sourceID keeps the adapter's dedupe/cursor identity when ID was
	// deliberately cleared (a threaded reply must not message-reference a
	// message from another channel). See ackID.
	sourceID string
	// thread, when set, asks the dispatch closure to open a message thread
	// after the parent channel's queue and duplicate check, and to rewrite
	// the message to live in it. See prepareThread.
	thread *threadRequest

	// TOSMCPBearer, when set, is the sender's own tos-ai MCP token. The
	// router scopes it to this turn's context so MCP servers configured with
	// an Authorization header act on the sender's account (personal backpack,
	// memories, quotas) instead of the shared service token.
	TOSMCPBearer string

	// RouteChatIDs and RouteUserIDs are the normalized profile-route
	// candidates the adapter collected at event time: the actual chat and
	// sender first, followed by aliases the adapter could verify (WhatsApp
	// LID↔PN mappings; Discord carries no aliases). The router falls back to
	// Target.ChatID/Target.UserID when a list is empty.
	RouteChatIDs []string
	RouteUserIDs []string

	// arrival is the message's position in its chat's arrival order, stamped
	// synchronously by the router's adapter callback before the per-message
	// goroutine starts; hasArrival reports whether it is set. Without it,
	// goroutine scheduling decides which of two quickly sent messages runs
	// first.
	arrival    uint64
	hasArrival bool
}

// ackID is the message ID the adapter uses for dedupe and cursor bookkeeping:
// sourceID when the router-facing ID was deliberately cleared, ID otherwise.
func (m IncomingMessage) ackID() string {
	if m.sourceID != "" {
		return m.sourceID
	}
	return m.ID
}

// EditableAdapter is an optional adapter capability: sending a message that can
// later be edited in place. The router uses a type assertion on Adapter to
// stream live progress into platforms that support it (Discord does).
type EditableAdapter interface {
	// SendTextReturningID sends a single message and returns its platform ID.
	SendTextReturningID(ctx context.Context, target Target, text string) (messageID string, err error)
	// EditText replaces the body of a previously sent message.
	EditText(ctx context.Context, target Target, messageID, text string) error
}

// FeedbackPromptAdapter is an optional adapter capability: posting the
// 👍/👎 rating prompt that follows a successful turn's final answer. Discord
// implements it; adapters without it simply never show feedback buttons.
//
// The adapter owns the whole prompt: it mints the short id, persists the row
// in its state store and sends the message, so the router only supplies the
// turn facts.
type FeedbackPromptAdapter interface {
	SendFeedbackPrompt(ctx context.Context, target Target, turn FeedbackTurn) error
}

// FeedbackTurn carries the facts a feedback prompt stores about its turn.
type FeedbackTurn struct {
	// Question is the user's incoming text. Implementations must redact and
	// clip it before storing.
	Question string
	// SessionID is the agent session the turn ran in.
	SessionID string
	// Tools lists the distinct tool names the turn's recent calls used (the
	// live view's window), in first-use order; may be empty.
	Tools []string
	// TurnMS is the wall-clock duration of the turn.
	TurnMS int64
}

// ReplyAdapter is an optional adapter capability: sending a single message as
// a reply to a specific incoming message (Discord's message_reference). The
// router chunks long answers itself, so implementations send exactly one
// message and do not split the text.
type ReplyAdapter interface {
	SendTextReply(ctx context.Context, target Target, replyTo, text string) error
}

// AckAdapter is an optional adapter capability: marking a visitor's own
// message with the gateway bot's reaction. The router uses it to acknowledge a
// mid-turn steer immediately — the live progress message may be throttled,
// hidden by a minimal live style, or never created at all, but the reaction
// lands on the message the visitor just sent.
type AckAdapter interface {
	AckMessage(ctx context.Context, target Target, messageID, emoji string) error
}

// TextOptions carries the optional outbound decorations of one send_message
// entry: a quoted reply and WhatsApp mention metadata.
type TextOptions struct {
	// ReplyTo is the platform message id to reply to. ReplyAuthor is the
	// replied message's author JID, needed by WhatsApp to key the quote;
	// Discord ignores it.
	ReplyTo     string
	ReplyAuthor string
	// Mentions lists the WhatsApp user JIDs whose "@number" tokens in the text
	// should render as real mentions. Discord ignores the list (it pings
	// through inline <@id> tokens under the gateway mention policy).
	Mentions []string
}

// OptionsTextAdapter is an optional adapter capability: sending text with a
// quoted reply and/or mention metadata. Adapters without it only support plain
// SendText; send_message rejects the decorated options there.
type OptionsTextAdapter interface {
	SendTextWithOptions(ctx context.Context, target Target, text string, opts TextOptions) error
}

// OutboundEmbedField is one field of an outbound rich embed.
type OutboundEmbedField struct {
	Name   string
	Value  string
	Inline bool
}

// OutboundEmbed is a platform-neutral rich embed. Discord renders it as an
// embed card; the send_message tool validates the Discord size limits before
// handing it to an EmbedAdapter.
type OutboundEmbed struct {
	Title       string
	Description string
	URL         string
	Color       int
	Footer      string
	Fields      []OutboundEmbedField
}

// EmbedAdapter is an optional adapter capability: sending one rich embed card.
type EmbedAdapter interface {
	SendEmbed(ctx context.Context, target Target, embed OutboundEmbed) error
}

// DeleteAdapter is an optional adapter capability: removing a message the bot
// previously sent. The router uses it to clean up a stuck progress message
// when the final edit fails.
type DeleteAdapter interface {
	DeleteText(ctx context.Context, target Target, messageID string) error
}

// HistoryPurger is an optional adapter capability: deleting recent messages in
// a chat. The router uses it for /clear; adapters without it clear stored
// history only.
type HistoryPurger interface {
	// PurgeHistory deletes up to limit of the chat's recent messages and
	// reports how many were removed. beforeID, when set, is the platform ID
	// of the message that triggered the clear: that message and anything
	// newer are left alone, so a turn that starts during the purge is never
	// touched. capped reports that the limit stopped the purge while older
	// recent messages may remain.
	PurgeHistory(ctx context.Context, target Target, beforeID string, limit int) (deleted int, capped bool, err error)
}

// InboundCursorStore persists, per gateway chat, the newest inbound platform
// message the adapter has examined. Adapters that can fetch message history
// (Discord) use it to replay what a user sent while the bot was offline, so
// the chat's session continues instead of silently ignoring those messages.
// The store keeps writes monotonic; adapters may rely on that.
type InboundCursorStore interface {
	// InboundCursor returns the stored cursor for a chat, or "" when the chat
	// has none yet.
	InboundCursor(ctx context.Context, platform, chatID string) (string, error)
	// SetInboundCursor records messageID as the chat's newest examined
	// message.
	SetInboundCursor(ctx context.Context, platform, chatID, messageID string) error
	// ListInboundCursors returns every stored cursor for platform, keyed by
	// chat ID.
	ListInboundCursors(ctx context.Context, platform string) (map[string]string, error)
}

// NormalizeImageMIME lowercases a MIME type, strips parameters such as
// "; charset=binary", and maps the legacy image/jpg spelling to image/jpeg.
func NormalizeImageMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	return mime
}

// IsSupportedImageMIME reports whether mime is an image type the model accepts.
func IsSupportedImageMIME(mime string) bool {
	switch NormalizeImageMIME(mime) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}
	return false
}

// NormalizeAudioMIME lowercases an audio MIME type and strips parameters such
// as "; codecs=opus".
func NormalizeAudioMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	return mime
}

// IsSupportedAudioMIME reports whether mime is an audio type voice
// transcription should attempt.
func IsSupportedAudioMIME(mime string) bool {
	switch NormalizeAudioMIME(mime) {
	case "audio/ogg", "audio/opus", "audio/mpeg", "audio/mp3", "audio/mp4",
		"audio/m4a", "audio/x-m4a", "audio/wav", "audio/x-wav", "audio/wave",
		"audio/webm", "audio/flac", "audio/x-flac", "audio/amr":
		return true
	}
	return false
}

// TranscribeAudioNote transcribes one audio attachment and returns it as a
// "[語音轉錄] ..." block. It returns "" when no transcriber is configured or
// transcription fails; warnf (optional) receives the failure.
func TranscribeAudioNote(ctx context.Context, transcriber stt.Transcriber, audio AudioAttachment, warnf func(string, ...any)) string {
	if transcriber == nil || len(audio.Data) == 0 {
		return ""
	}
	text, err := transcriber.Transcribe(ctx, audio.Data, audio.MIMEType)
	if err != nil {
		if warnf != nil {
			warnf("stt: transcribe: %v", err)
		}
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "[語音轉錄] " + text
}

// Adapter is one messaging platform integration.
type Adapter interface {
	// Name returns the platform name, e.g. "whatsapp".
	Name() string
	// Start connects to the platform and dispatches authorized messages to
	// onMessage. It blocks until Stop is called or ctx is cancelled.
	Start(ctx context.Context, onMessage func(context.Context, IncomingMessage)) error
	// SendText sends text, splitting it into platform-sized chunks.
	SendText(ctx context.Context, target Target, text string) error
	// SendTyping reports that the bot is typing in the target chat.
	SendTyping(ctx context.Context, target Target) error
	// RequestApproval asks the human behind target to approve req and blocks
	// until they answer, the broker times out, or ctx is cancelled.
	RequestApproval(ctx context.Context, target Target, req tools.ApprovalRequest) (tools.ApprovalDecision, error)
	// Stop shuts the adapter down.
	Stop(ctx context.Context) error
}

// DefaultApprovalTimeout bounds how long a remote approval may take before it
// is treated as denied.
const DefaultApprovalTimeout = 60 * time.Second

// ApprovalScope identifies the one conversation a pending approval belongs to.
// A reply only resolves a request registered for the same platform, chat and
// user; every field is required, so a request without a full identity fails
// closed (nothing can resolve it and it times out as a denial).
type ApprovalScope struct {
	Platform string
	ChatID   string
	UserID   string
}

// normalized trims the scope's fields and lowercases the platform.
func (s ApprovalScope) normalized() ApprovalScope {
	s.Platform = strings.ToLower(strings.TrimSpace(s.Platform))
	s.ChatID = strings.TrimSpace(s.ChatID)
	s.UserID = strings.TrimSpace(s.UserID)
	return s
}

// approvalEntry is one pending approval.
type approvalEntry struct {
	scope     ApprovalScope
	ch        chan tools.ApprovalDecision
	createdAt time.Time
}

// matches reports whether actor may answer this request. Entries registered
// without a complete scope match nobody (fail closed).
func (e *approvalEntry) matches(actor ApprovalScope) bool {
	if e.scope.Platform == "" || e.scope.ChatID == "" || e.scope.UserID == "" {
		return false
	}
	return e.scope == actor
}

// ApprovalBroker coordinates pending approvals between the command guard and
// an adapter. It is safe for concurrent use. A short, human-typable ID maps
// every request to the one person — in the one chat and on the one platform —
// who is allowed to answer it.
type ApprovalBroker struct {
	mu      sync.Mutex
	timeout time.Duration
	next    uint64
	pending map[string]*approvalEntry
}

// NewApprovalBroker creates a broker. A non-positive timeout means
// DefaultApprovalTimeout.
func NewApprovalBroker(timeout time.Duration) *ApprovalBroker {
	if timeout <= 0 {
		timeout = DefaultApprovalTimeout
	}
	return &ApprovalBroker{
		timeout: timeout,
		pending: make(map[string]*approvalEntry),
	}
}

// Timeout reports how long Wait waits for an answer.
func (b *ApprovalBroker) Timeout() time.Duration {
	if b == nil {
		return DefaultApprovalTimeout
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.timeout
}

// Register adds a pending approval and returns its short ID, a channel that
// receives the decision, and a cancel func. scope pins the request to one
// platform, chat and user: only that exact scope may resolve it. A scope with
// an empty field registers a request nobody can answer. cancel is idempotent
// and resolves any waiter with DecisionDeny.
func (b *ApprovalBroker) Register(scope ApprovalScope) (string, <-chan tools.ApprovalDecision, func()) {
	scope = scope.normalized()
	b.mu.Lock()
	id := b.generateID()
	ch := make(chan tools.ApprovalDecision, 1)
	b.pending[id] = &approvalEntry{
		scope:     scope,
		ch:        ch,
		createdAt: time.Now(),
	}
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() { b.cancel(id) })
	}
	return id, ch, cancel
}

// Wait blocks until the approval is resolved, the broker times out, or ctx is
// cancelled. A timeout resolves as DecisionDeny; cancellation returns ctx.Err().
func (b *ApprovalBroker) Wait(ctx context.Context, shortID string, ch <-chan tools.ApprovalDecision) (tools.ApprovalDecision, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(b.Timeout())
	defer timer.Stop()

	select {
	case decision := <-ch:
		if decision == "" {
			return tools.DecisionDeny, nil
		}
		return decision, nil
	case <-timer.C:
		b.removePending(shortID)
		return tools.DecisionDeny, nil
	case <-ctx.Done():
		b.removePending(shortID)
		return tools.DecisionDeny, ctx.Err()
	}
}

// Resolve answers the pending approval shortID on behalf of the actor
// identified by scope (platform, chat and user). matched reports whether a
// request was actually resolved; err is set when the actor is not the
// requester or the decision is invalid.
func (b *ApprovalBroker) Resolve(shortID string, actor ApprovalScope, decision tools.ApprovalDecision) (matched bool, err error) {
	if !validDecision(decision) {
		return false, fmt.Errorf("approval: invalid decision %q", decision)
	}
	shortID = strings.TrimSpace(shortID)
	actor = actor.normalized()

	b.mu.Lock()
	entry, ok := b.pending[shortID]
	if ok && !entry.matches(actor) {
		b.mu.Unlock()
		return false, fmt.Errorf("approval %s: only the requester may respond", shortID)
	}
	if ok {
		delete(b.pending, shortID)
	}
	b.mu.Unlock()

	if !ok {
		// Already resolved, cancelled or unknown: nothing to do.
		return false, nil
	}
	deliverDecision(entry.ch, decision)
	return true, nil
}

// TryParseTextReply recognizes a typed approval answer such as "approve ab12"
// or "always ab12". It resolves the pending request when it recognizes one.
// handled reports whether the text was an approval answer (and must therefore
// not be forwarded to the agent); replyMsg is a short confirmation to send
// back, possibly empty.
//
// Only requests registered for the actor's exact platform, chat and user are
// visible here; bare answers ("approve", "yes", "deny", ...) are recognized
// only when exactly one such request is pending.
//
// A command-style reply ("/yolo ab12", the form people copy from the prompt
// with a leading slash) only counts as an approval when it carries an id that
// actually resolves: text such as "/yolo off" is a documented chat command and
// must keep reaching the router untouched.
func (b *ApprovalBroker) TryParseTextReply(text string, actor ApprovalScope) (handled bool, replyMsg string) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 || len(fields) > 2 {
		return false, ""
	}
	slashed := strings.HasPrefix(fields[0], "/") || strings.HasPrefix(fields[0], "／")
	decision, ok := approvalReplyVerbs[strings.ToLower(trimReplyToken(fields[0]))]
	if !ok {
		return false, ""
	}
	actor = actor.normalized()

	// With nothing awaiting approval, "yes" or "no thanks" is ordinary chat
	// for the agent; parsing it as an approval answer would swallow it.
	if len(b.pendingIDsFor(actor)) == 0 {
		return false, ""
	}

	if slashed {
		// "/yolo ab12" approves; "/yolo", "/yolo off" and anything else with
		// an id that does not resolve belong to the chat-command router.
		if len(fields) != 2 {
			return false, ""
		}
		id := strings.ToLower(trimReplyToken(fields[1]))
		matched, err := b.Resolve(id, actor, decision)
		if err != nil || !matched {
			return false, ""
		}
		return true, approvalDecisionReply(decision)
	}

	if len(fields) == 1 {
		ids := b.pendingIDsFor(actor)
		if len(ids) != 1 {
			return false, ""
		}
		matched, err := b.Resolve(ids[0], actor, decision)
		if err != nil {
			return true, err.Error()
		}
		if !matched {
			return false, ""
		}
		return true, approvalDecisionReply(decision)
	}

	id := strings.ToLower(trimReplyToken(fields[1]))
	matched, err := b.Resolve(id, actor, decision)
	if err != nil {
		return true, err.Error()
	}
	if !matched {
		return true, fmt.Sprintf("No pending approval %q.", id)
	}
	return true, approvalDecisionReply(decision)
}

// pendingIDsFor lists the pending approval IDs actor may answer.
func (b *ApprovalBroker) pendingIDsFor(actor ApprovalScope) []string {
	actor = actor.normalized()
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]string, 0, len(b.pending))
	for id, entry := range b.pending {
		if entry.matches(actor) {
			ids = append(ids, id)
		}
	}
	return ids
}

// cancel removes id and resolves any waiter with DecisionDeny.
func (b *ApprovalBroker) cancel(id string) {
	b.mu.Lock()
	entry, ok := b.pending[id]
	if ok {
		delete(b.pending, id)
	}
	b.mu.Unlock()
	if ok {
		deliverDecision(entry.ch, tools.DecisionDeny)
	}
}

// removePending drops id without delivering a decision.
func (b *ApprovalBroker) removePending(id string) {
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
}

// generateID returns an unused short ID. b.mu must be held.
func (b *ApprovalBroker) generateID() string {
	// Unambiguous lowercase alphabet: no i, l, o or 0/1.
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	var buf [4]byte
	for attempt := 0; attempt < 8; attempt++ {
		if _, err := rand.Read(buf[:]); err != nil {
			break
		}
		n := binary.BigEndian.Uint32(buf[:])
		id := make([]byte, 6)
		for i := len(id) - 1; i >= 0; i-- {
			id[i] = alphabet[int(n%uint32(len(alphabet)))]
			n /= uint32(len(alphabet))
		}
		if _, exists := b.pending[string(id)]; !exists {
			return string(id)
		}
	}
	for {
		b.next++
		id := fmt.Sprintf("a%04d", b.next)
		if _, exists := b.pending[id]; !exists {
			return id
		}
	}
}

// approvalReplyVerbs maps the first word of a typed reply to its decision.
// "always" keeps its historical meaning (this command for the session);
// "yolo" is the button form of /yolo and disables future prompts.
var approvalReplyVerbs = map[string]tools.ApprovalDecision{
	"approve": tools.DecisionAllowOnce,
	"yes":     tools.DecisionAllowOnce,
	"allow":   tools.DecisionAllowOnce,
	"always":  tools.DecisionAllowSession,
	"session": tools.DecisionAllowSession,
	"yolo":    tools.DecisionAllowAlways,
	"deny":    tools.DecisionDeny,
	"no":      tools.DecisionDeny,
}

// trimReplyToken strips punctuation and emphasis that people wrap IDs in,
// including the leading slash of command-style replies ("/yolo ab12").
func trimReplyToken(token string) string {
	return strings.Trim(token, "/／`*_.,!?:;\"'()[]<>")
}

// validDecision reports whether d is a decision the broker understands.
func validDecision(d tools.ApprovalDecision) bool {
	switch d {
	case tools.DecisionAllowOnce, tools.DecisionAllowSession, tools.DecisionAllowAlways, tools.DecisionDeny:
		return true
	}
	return false
}

// deliverDecision hands d to a waiter without ever blocking.
func deliverDecision(ch chan tools.ApprovalDecision, d tools.ApprovalDecision) {
	select {
	case ch <- d:
	default:
	}
}

// approvalDecisionReply renders a confirmation for TryParseTextReply.
func approvalDecisionReply(d tools.ApprovalDecision) string {
	switch d {
	case tools.DecisionAllowOnce:
		return "Approved."
	case tools.DecisionAllowSession:
		return "Approved for this session."
	case tools.DecisionAllowAlways:
		return "Approval mode set to yolo — future commands run without asking."
	default:
		return "Denied."
	}
}

// formatApprovalPrompt renders the text shown next to a pending approval.
// Command/reason/dir/detail values are redacted and bounded so the reply
// footer is never truncated away on platforms with message-length caps (such
// as Discord). Detail carries the full script behind a short summary.
// reactions adds the emoji-reaction hint used where the platform cannot show
// buttons (WhatsApp).
func formatApprovalPrompt(req tools.ApprovalRequest, shortID string, reactions bool) string {
	clip := func(s string, maxRunes int) string {
		s = redact.Redact(strings.TrimSpace(s))
		r := []rune(s)
		if len(r) > maxRunes {
			return string(r[:maxRunes]) + "…"
		}
		return s
	}
	const maxPromptRunes = 1900 // Discord caps a message at 2000 units
	detail := strings.TrimSpace(req.Detail)
	cmdLimit := 1200
	if detail != "" {
		// The detail is what the reviewer needs; keep the summary short.
		cmdLimit = 200
	}

	var b strings.Builder
	b.WriteString("Approval required [")
	b.WriteString(shortID)
	b.WriteString("]\n")
	if cmd := clip(req.Command, cmdLimit); cmd != "" {
		b.WriteString("Command: ")
		b.WriteString(cmd)
		b.WriteString("\n")
	}
	if reason := clip(req.Reason, 250); reason != "" {
		b.WriteString("Reason: ")
		b.WriteString(reason)
		b.WriteString("\n")
	}
	if dir := clip(req.WorkingDir, 200); dir != "" {
		b.WriteString("Dir: ")
		b.WriteString(dir)
		b.WriteString("\n")
	}
	if detail != "" {
		budget := maxPromptRunes - utf8.RuneCountInString(b.String()) - len("Detail:\n")
		if budget > 1100 {
			budget = 1100
		}
		if budget < 200 {
			budget = 200
		}
		b.WriteString("Detail:\n")
		b.WriteString(clip(detail, budget))
		b.WriteString("\n")
	}
	// Short footer: a bare verb answers the only pending request, so the id
	// is only needed when several prompts compete. Without this, answering on
	// a phone meant retyping a six-character id every time.
	b.WriteString("Reply: approve | always | yolo | deny")
	if reactions {
		b.WriteString(" — or react ✅ / ❌")
	}
	b.WriteString("\nMore than one pending? Include the id: deny ")
	b.WriteString(shortID)
	return b.String()
}

// containsString reports whether list contains item, ignoring surrounding
// whitespace and case.
func containsString(list []string, item string) bool {
	item = strings.TrimSpace(item)
	if item == "" {
		return false
	}
	for _, candidate := range list {
		if strings.EqualFold(strings.TrimSpace(candidate), item) {
			return true
		}
	}
	return false
}

// stopSignal is a shutdown channel that tolerates repeated Stop calls.
type stopSignal struct {
	ch   chan struct{}
	once sync.Once
}

func newStopSignal() *stopSignal {
	return &stopSignal{ch: make(chan struct{})}
}

// close shuts the signal down. Safe to call any number of times, including on
// a nil signal.
func (s *stopSignal) close() {
	if s == nil {
		return
	}
	s.once.Do(func() { close(s.ch) })
}

// done returns the channel to select on. A nil signal yields a nil channel,
// which blocks forever.
func (s *stopSignal) done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.ch
}

// errNilFunc guards against nil callbacks.
func errNilFunc(kind string) error {
	return fmt.Errorf("%s: nil message handler", kind)
}

// MediaKind classifies an outbound attachment. Images render inline on the
// platforms that support them; files arrive as documents.
type MediaKind string

const (
	// MediaKindImage sends the attachment as a platform image message.
	MediaKindImage MediaKind = "image"
	// MediaKindFile sends the attachment as a document.
	MediaKindFile MediaKind = "file"
)

// OutboundMedia is one file the agent sends back to the chat that asked for
// it. Data is capped by MaxOutboundMediaBytes before it is read.
type OutboundMedia struct {
	Filename string
	MIMEType string
	Caption  string
	Data     []byte
	Kind     MediaKind
}

const (
	// MaxOutboundMediaBytes is the hard cap for one outbound attachment. No
	// adapter may accept more.
	MaxOutboundMediaBytes = 16 * 1024 * 1024
	// DefaultMediaSendTimeout bounds one send_media upload when the turn
	// context carries no deadline.
	DefaultMediaSendTimeout = 90 * time.Second
	// maxMediaCaptionRunes bounds the caption attached to one attachment.
	maxMediaCaptionRunes = 1000
	// maxMediaFilenameRunes bounds the sanitized attachment filename.
	maxMediaFilenameRunes = 100
)

// MediaAdapter is an optional adapter capability: sending one local file to a
// chat. The router registers the send_media tool only for adapters that
// implement it.
type MediaAdapter interface {
	// SendMedia delivers one attachment to target.
	SendMedia(ctx context.Context, target Target, media OutboundMedia) error
}

// MediaLimitAdapter is an optional adapter capability: per-kind attachment
// size limits. A non-positive limit falls back to MaxOutboundMediaBytes.
type MediaLimitAdapter interface {
	// MaxMediaBytes reports the platform's byte limit for kind.
	MaxMediaBytes(kind MediaKind) int64
}
