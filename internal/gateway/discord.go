package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"

	"go-agent/internal/config"
	"go-agent/internal/tools"
)

// discordChunkRunes bounds one Discord text message (the hard API limit is
// 2000; 1950 leaves room for fence-closing overhead).
const discordChunkRunes = 1950

// Approval button custom IDs look like "approval:<shortID>:once".
const (
	approvalCustomIDPrefix = "approval:"
	approvalActionOnce     = "once"
	approvalActionSession  = "session"
	approvalActionDeny     = "deny"
)

// discordIntents are the gateway bits the adapter needs.
const discordIntents = discordgo.IntentsGuildMessages |
	discordgo.IntentsDirectMessages |
	discordgo.IntentsMessageContent

// DiscordAdapter is the Discord gateway adapter. It requires an explicit user
// allowlist; empty means nobody may talk to the bot.
type DiscordAdapter struct {
	cfg   config.DiscordConfig
	token string

	broker *ApprovalBroker

	mu        sync.Mutex
	session   *discordgo.Session
	botUserID string
	onMessage func(context.Context, IncomingMessage)
	stop      *stopSignal
	started   bool
}

// NewDiscordAdapter creates the adapter. It does not connect; Start does. The
// token is usually resolved from cfg.TokenEnv by the caller.
func NewDiscordAdapter(cfg config.DiscordConfig, token string) *DiscordAdapter {
	return &DiscordAdapter{
		cfg:    cfg,
		token:  strings.TrimSpace(token),
		broker: NewApprovalBroker(DefaultApprovalTimeout),
	}
}

// SetApprovalBroker replaces the broker RequestApproval uses.
func (a *DiscordAdapter) SetApprovalBroker(b *ApprovalBroker) {
	if b != nil {
		a.broker = b
	}
}

// Broker exposes the approval broker.
func (a *DiscordAdapter) Broker() *ApprovalBroker { return a.broker }

// Name implements Adapter.
func (a *DiscordAdapter) Name() string { return "discord" }

// BotUserID reports the bot's own user ID, known after Start connects.
func (a *DiscordAdapter) BotUserID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.botUserID
}

// Start connects to the Discord gateway and dispatches authorized messages. It
// blocks until Stop is called or ctx is cancelled.
func (a *DiscordAdapter) Start(ctx context.Context, onMessage func(context.Context, IncomingMessage)) error {
	if onMessage == nil {
		return errNilFunc("discord")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if a.token == "" {
		return errors.New("discord: empty bot token")
	}

	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("discord: already started")
	}
	session, err := discordgo.New("Bot " + a.token)
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("discord: create session: %w", err)
	}
	session.Identify.Intents = discordIntents
	stop := newStopSignal()
	a.session = session
	a.stop = stop
	a.started = true
	a.onMessage = onMessage
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.started = false
		a.session = nil
		a.onMessage = nil
		a.botUserID = ""
		a.stop = nil
		a.mu.Unlock()
		_ = session.Close()
	}()

	session.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		if r == nil || r.User == nil {
			return
		}
		a.mu.Lock()
		if a.session == session {
			a.botUserID = r.User.ID
		}
		a.mu.Unlock()
	})
	session.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		a.handleMessage(ctx, s, m)
	})
	session.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		a.handleInteraction(ctx, s, i)
	})

	if err := session.Open(); err != nil {
		return fmt.Errorf("discord: open gateway: %w", err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-stop.done():
		return nil
	}
}

// Stop closes the gateway connection and releases Start. It is safe to call
// more than once.
func (a *DiscordAdapter) Stop(ctx context.Context) error {
	a.mu.Lock()
	session := a.session
	stop := a.stop
	a.mu.Unlock()

	if session != nil {
		_ = session.Close()
	}
	stop.close()
	return nil
}

// handleMessage applies the allowlist and dispatches one message.
func (a *DiscordAdapter) handleMessage(ctx context.Context, s *discordgo.Session, m *discordgo.MessageCreate) {
	if m == nil || m.Message == nil {
		return
	}
	author := m.Author
	if author == nil {
		return
	}
	isDM := m.GuildID == "" || (s.State != nil && isDirectChannel(s, m.ChannelID))
	isMentioned := a.isBotMentioned(m.Message)
	if !a.IsAllowed(author, m.ChannelID, isDM, isMentioned) {
		return
	}
	text := a.stripMention(m.Content)
	if strings.TrimSpace(text) == "" {
		return
	}

	a.mu.Lock()
	cb := a.onMessage
	a.mu.Unlock()
	if cb == nil {
		return
	}

	userID := author.ID
	target := Target{Platform: "discord", ChatID: m.ChannelID, UserID: userID, DisplayName: displayName(author)}

	if broker := a.broker; broker != nil {
		if handled, reply := broker.TryParseTextReply(text, userID); handled {
			if strings.TrimSpace(reply) != "" {
				_ = a.SendText(ctx, target, reply)
			}
			return
		}
	}

	cb(ctx, IncomingMessage{
		ID:          m.ID,
		Target:      target,
		Text:        text,
		IsDM:        isDM,
		IsSelfChat:  false,
		IsMentioned: isMentioned,
		Timestamp:   m.Timestamp,
	})
}

// handleInteraction answers approval button clicks.
func (a *DiscordAdapter) handleInteraction(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil || i.Type != discordgo.InteractionMessageComponent {
		return
	}
	data := i.MessageComponentData()
	if !strings.HasPrefix(data.CustomID, approvalCustomIDPrefix) {
		return
	}
	shortID, action, ok := parseApprovalCustomID(data.CustomID)
	if !ok {
		return
	}
	decision, ok := approvalActionDecision(action)
	if !ok {
		return
	}

	actor := interactionUserID(i.Interaction)
	var matched bool
	if broker := a.broker; broker != nil {
		resolved, err := broker.Resolve(shortID, actor, decision)
		if err != nil {
			// Wrong user: refuse without touching the pending request.
			respondEphemeral(s, i.Interaction, "Only the requester can respond to this approval.")
			return
		}
		matched = resolved
	}

	// Acknowledge immediately, then update the original message: drop the
	// buttons and show the outcome.
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	})
	content := fmt.Sprintf("Approval `%s`: %s", shortID, approvalOutcomeText(decision, matched))
	if i.Message != nil {
		edit := discordgo.NewMessageEdit(i.ChannelID, i.Message.ID)
		edit.SetContent(content)
		edit.Components = &[]discordgo.MessageComponent{}
		_, _ = s.ChannelMessageEditComplex(edit)
	}
}

// IsAllowed applies the deny-by-default allowlist:
//
//   - bots and the bot itself are always refused;
//   - userID must be listed in AllowedUserIDs (empty rejects everyone);
//   - DMs from allowed users are accepted;
//   - guild messages need an allowed channel or an @mention of the bot.
func (a *DiscordAdapter) IsAllowed(author *discordgo.User, channelID string, isDM, isMentioned bool) bool {
	if a == nil || author == nil {
		return false
	}
	if author.Bot {
		return false
	}
	if botID := a.BotUserID(); botID != "" && author.ID == botID {
		return false
	}
	if !containsString(a.cfg.AllowedUserIDs, author.ID) {
		return false
	}
	if isDM {
		return true
	}
	if containsString(a.cfg.AllowedChannelIDs, channelID) {
		return true
	}
	return isMentioned
}

// isBotMentioned reports whether msg mentions the bot. Until the bot's own
// user ID is known it reports false: accepting any leading mention would make
// the guild-channel rule too permissive.
func (a *DiscordAdapter) isBotMentioned(msg *discordgo.Message) bool {
	if msg == nil {
		return false
	}
	botID := a.BotUserID()
	if botID == "" {
		return false
	}
	return strings.Contains(msg.Content, "<@"+botID+">") ||
		strings.Contains(msg.Content, "<@!"+botID+">")
}

// stripMention removes a leading mention of the bot, keeping the rest intact.
func (a *DiscordAdapter) stripMention(content string) string {
	botID := a.BotUserID()
	if botID == "" {
		return strings.TrimSpace(content)
	}
	trimmed := strings.TrimLeft(content, " \t")
	for _, prefix := range []string{"<@" + botID + ">", "<@!" + botID + ">"} {
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return strings.TrimSpace(content)
}

// SendText chunks text and sends each part.
func (a *DiscordAdapter) SendText(ctx context.Context, target Target, text string) error {
	s := a.client()
	if s == nil {
		return errors.New("discord: not started")
	}
	channelID := strings.TrimSpace(target.ChatID)
	if channelID == "" {
		return errors.New("discord: empty channel id")
	}
	for _, chunk := range ChunkText(text, discordChunkRunes) {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		if _, err := s.ChannelMessageSend(channelID, chunk); err != nil {
			return fmt.Errorf("discord: send to %s: %w", channelID, err)
		}
	}
	return nil
}

// SendTyping reports the typing indicator, best effort.
func (a *DiscordAdapter) SendTyping(ctx context.Context, target Target) error {
	s := a.client()
	if s == nil {
		return errors.New("discord: not started")
	}
	return s.ChannelTyping(strings.TrimSpace(target.ChatID))
}

// RequestApproval sends an approval prompt with native buttons and waits for a
// click. Text replies ("approve <id>") also resolve it via the broker.
func (a *DiscordAdapter) RequestApproval(ctx context.Context, target Target, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	broker := a.broker
	if broker == nil {
		return tools.DecisionDeny, errors.New("discord: no approval broker")
	}
	s := a.client()
	if s == nil {
		return tools.DecisionDeny, errors.New("discord: not started")
	}
	shortID, ch, cancel := broker.Register(target.UserID)
	defer cancel()

	msg := &discordgo.MessageSend{
		Content:    formatApprovalPrompt(req, shortID),
		Components: []discordgo.MessageComponent{approvalButtons(shortID)},
	}
	if _, err := s.ChannelMessageSendComplex(target.ChatID, msg); err != nil {
		return tools.DecisionDeny, fmt.Errorf("discord: send approval prompt: %w", err)
	}
	return broker.Wait(ctx, shortID, ch)
}

// client returns the live session, if any.
func (a *DiscordAdapter) client() *discordgo.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

// approvalButtons builds the interactive approval row.
func approvalButtons(shortID string) discordgo.MessageComponent {
	button := func(label string, style discordgo.ButtonStyle, action string) discordgo.MessageComponent {
		return discordgo.Button{
			Label:    label,
			Style:    style,
			CustomID: approvalCustomIDPrefix + shortID + ":" + action,
		}
	}
	return discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		button("Approve Once", discordgo.SuccessButton, approvalActionOnce),
		button("Allow Session", discordgo.PrimaryButton, approvalActionSession),
		button("Deny", discordgo.DangerButton, approvalActionDeny),
	}}
}

// parseApprovalCustomID splits "approval:<shortID>:<action>".
func parseApprovalCustomID(customID string) (shortID, action string, ok bool) {
	rest, found := strings.CutPrefix(customID, approvalCustomIDPrefix)
	if !found {
		return "", "", false
	}
	shortID, action, found = strings.Cut(rest, ":")
	if !found || shortID == "" || action == "" {
		return "", "", false
	}
	return shortID, action, true
}

// approvalActionDecision maps a button action to its decision.
func approvalActionDecision(action string) (tools.ApprovalDecision, bool) {
	switch action {
	case approvalActionOnce:
		return tools.DecisionAllowOnce, true
	case approvalActionSession:
		return tools.DecisionAllowSession, true
	case approvalActionDeny:
		return tools.DecisionDeny, true
	}
	return tools.DecisionDeny, false
}

// approvalOutcomeText renders the message left behind after a click.
func approvalOutcomeText(d tools.ApprovalDecision, matched bool) string {
	if !matched {
		return "this request is no longer pending."
	}
	switch d {
	case tools.DecisionAllowOnce:
		return "approved once."
	case tools.DecisionAllowSession:
		return "allowed for this session."
	default:
		return "denied."
	}
}

// interactionUserID extracts the member or user ID of an interaction.
func interactionUserID(i *discordgo.Interaction) string {
	if i == nil {
		return ""
	}
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

// respondEphemeral answers an interaction so Discord dismisses the spinner.
func respondEphemeral(s *discordgo.Session, i *discordgo.Interaction, content string) {
	_ = s.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

// isDirectChannel reports whether channelID is a DM channel in session state.
func isDirectChannel(s *discordgo.Session, channelID string) bool {
	if s.State == nil || channelID == "" {
		return false
	}
	if ch, err := s.State.Channel(channelID); err == nil && ch != nil {
		return ch.Type == discordgo.ChannelTypeDM || ch.Type == discordgo.ChannelTypeGroupDM
	}
	return false
}

// displayName renders a user's name for prompts.
func displayName(u *discordgo.User) string {
	if u == nil {
		return ""
	}
	if name := strings.TrimSpace(u.GlobalName); name != "" {
		return name
	}
	return strings.TrimSpace(u.Username)
}
