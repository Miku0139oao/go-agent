package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/stt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// discordChunkRunes bounds one Discord text message (the hard API limit is
// 2000; 1950 leaves room for fence-closing overhead).
const discordChunkRunes = 1950

// discordMaxRunes is the cap for live-edited messages. Edits replace the whole
// body, so they use the same budget as plain chunked sends.
const discordMaxRunes = discordChunkRunes

// discordImageTimeout bounds one attachment download performed while handling
// an incoming message.
const discordImageTimeout = 15 * time.Second

// Approval button custom IDs look like "approval:<shortID>:once".
const (
	approvalCustomIDPrefix = "approval:"
	approvalActionOnce     = "once"
	approvalActionSession  = "session"
	approvalActionAlways   = "always"
	approvalActionDeny     = "deny"
)

// DiscordAdapter is the Discord gateway adapter built on disgo. It requires an
// explicit user allowlist; empty means nobody may talk to the bot.
type DiscordAdapter struct {
	cfg   config.DiscordConfig
	token string

	broker *ApprovalBroker

	// httpClient fetches message attachments. Tests may replace it.
	httpClient *http.Client
	// registerRetryDelay is the pause before retrying one failed slash-command
	// registration call. Tests shorten it.
	registerRetryDelay time.Duration
	// allowAnyImageHostForTest disables the Discord CDN host allowlist so
	// httptest servers can serve attachments. Tests only; never set in
	// production.
	allowAnyImageHostForTest bool

	mu          sync.Mutex
	dc          *bot.Client
	botUserID   string
	onMessage   func(context.Context, IncomingMessage)
	runCtx      context.Context
	stopRun     context.CancelFunc
	stop        *stopSignal
	started     bool
	wg          sync.WaitGroup
	transcriber stt.Transcriber
	// skillLister supplies /skill autocomplete choices. Optional; nil leaves
	// the option free-form.
	skillLister SkillLister

	// orderMu guards orders, the per-channel arrival FIFO. Tickets are taken
	// synchronously on disgo's gateway read loop, before the per-message
	// goroutine exists, so attachment downloads finishing out of order cannot
	// reorder same-channel messages.
	orderMu sync.Mutex
	orders  map[string]*chatFIFO

	// cursorStore, when set, persists the newest inbound message the adapter
	// examined per chat so a restarted process can fetch what it missed while
	// it was offline. nil disables offline catch-up entirely.
	cursorStore InboundCursorStore
	// cursors is the in-memory copy of those per-chat cursors: chat ID ->
	// newest examined message ID. It is seeded from cursorStore before the
	// gateway opens and advanced as messages are dispatched. Guarded by
	// cursorsMu.
	cursorsMu sync.Mutex
	cursors   map[string]uint64
	// logger receives catch-up diagnostics. Optional; nil is silent.
	logger *slog.Logger
	// commandsRegistered guards one native slash-command registration per
	// adapter run: Ready can fire again across reconnects, and the command
	// set only changes when the process restarts. Guarded by mu.
	commandsRegistered bool

	// metaMu guards channelInfos, the channel-shape cache: thread parent and
	// owner lookups cost one REST call per channel, and every guild message
	// in a thread needs the parent for the allowlist check.
	metaMu       sync.Mutex
	channelInfos map[string]discordChannelMeta

	// quotaStore is the gateway store: it backs the turn feedback prompts and,
	// once the tos integration is configured (tos_base_url), the per-user
	// daily chat quota (client "discord"). The CLI attaches it; nil disables
	// both (local development, tests).
	quotaStore *store.Store
	// envLookup resolves bridge tokens. Nil reads the process environment;
	// tests replace it.
	envLookup func(string) string
	// identityMu guards identities, the 60s cache of the tos identity bridge.
	identityMu sync.Mutex
	identities map[string]tosIdentityEntry
	// memberMu guards guildMembers, the membership+roles cache used by guild
	// access mode and role→plan mapping.
	memberMu     sync.Mutex
	guildMembers map[string]guildMemberEntry
}

// NewDiscordAdapter creates the adapter. It does not connect; Start does. The
// token is usually resolved from cfg.TokenEnv by the caller.
func NewDiscordAdapter(cfg config.DiscordConfig, token string) *DiscordAdapter {
	a := &DiscordAdapter{
		cfg:                cfg,
		token:              strings.TrimSpace(token),
		broker:             NewApprovalBroker(DefaultApprovalTimeout),
		registerRetryDelay: time.Second,
		channelInfos:       make(map[string]discordChannelMeta),
		identities:         make(map[string]tosIdentityEntry),
		guildMembers:       make(map[string]guildMemberEntry),
	}
	a.httpClient = a.newImageHTTPClient()
	return a
}

// newImageHTTPClient creates an HTTP client that re-validates every redirect
// target against the Discord CDN host allowlist.
func (a *DiscordAdapter) newImageHTTPClient() *http.Client {
	return &http.Client{
		Timeout: discordImageTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("discord: too many image redirects")
			}
			if !a.imageURLAllowed(req.URL.String()) {
				return errors.New("discord: redirected to untrusted image URL")
			}
			return nil
		},
	}
}

// SetApprovalBroker replaces the broker RequestApproval uses.
func (a *DiscordAdapter) SetApprovalBroker(b *ApprovalBroker) {
	if b != nil {
		a.broker = b
	}
}

// SetTranscriber enables voice-message transcription. A nil transcriber leaves
// audio attachments ignored.
func (a *DiscordAdapter) SetTranscriber(t stt.Transcriber) {
	a.mu.Lock()
	a.transcriber = t
	a.mu.Unlock()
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
	// TOS-only startup checks live behind the tos build tag. With the
	// integration compiled in, a tos_base_url without the internal bridge
	// token refuses to start (the identity bridge is load-bearing: every chat
	// turn fails closed at gate time). In a default build the same config is
	// an error telling the operator to rebuild with -tags tos.
	if err := a.tosStartupCheck(); err != nil {
		return err
	}

	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return errors.New("discord: already started")
	}
	a.mu.Unlock()

	fatalErrCh := make(chan error, 1)
	client, err := disgo.New(a.token,
		bot.WithDefaultGateway(),
		// The manage tools (discord_manage) read the guild list, and the
		// guild check for their channel policy reads it too. disgo caches
		// nothing unless flags are enabled, so enable the guild cache and
		// subscribe GUILDS: without the intent no GUILD_CREATE arrives to
		// populate it.
		bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagGuilds)),
		bot.WithGatewayConfigOpts(
			gateway.WithIntents(
				gateway.IntentGuilds,
				gateway.IntentGuildMessages,
				gateway.IntentDirectMessages,
				gateway.IntentMessageContent,
			),
			// A bot that never sends presence keeps showing as offline in
			// Discord even while its gateway session is healthy; identify
			// with online so operators can see the bot is up.
			gateway.WithPresenceOpts(gateway.WithOnlineStatus(discord.OnlineStatusOnline)),
			gateway.WithCloseHandler(func(_ gateway.Gateway, closeErr error, reconnect bool) {
				if !reconnect && closeErr != nil {
					select {
					case fatalErrCh <- closeErr:
					default:
					}
				}
			}),
		),
		bot.WithEventListenerFunc(a.onReady),
		bot.WithEventListenerFunc(a.onResumed),
		bot.WithEventListenerFunc(a.onMessageCreate),
		bot.WithEventListenerFunc(a.onComponentInteractionCreate),
		bot.WithEventListenerFunc(a.onApplicationCommand),
		bot.WithEventListenerFunc(a.onAutocompleteInteraction),
		bot.WithEventListenerFunc(a.onModalSubmit),
	)
	if err != nil {
		return fmt.Errorf("discord: create client: %w", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	stop := newStopSignal()

	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		cancelRun()
		client.Close(context.Background())
		return errors.New("discord: already started")
	}
	a.dc = client
	a.stop = stop
	a.stopRun = cancelRun
	a.runCtx = runCtx
	a.started = true
	a.onMessage = onMessage
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.started = false
		dc := a.dc
		a.dc = nil
		a.onMessage = nil
		a.botUserID = ""
		a.stop = nil
		a.stopRun = nil
		a.runCtx = nil
		a.commandsRegistered = false
		a.mu.Unlock()

		cancelRun()
		if dc != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			dc.Close(closeCtx)
			closeCancel()
		}
		a.wg.Wait()
		// Every stamped ticket has been released by now; the next run starts
		// with a clean per-channel queue.
		a.orderMu.Lock()
		a.orders = nil
		a.orderMu.Unlock()
		// Drop the in-memory cursor copy; a later Start seeds it again from
		// the store, which another process may have advanced meanwhile.
		a.cursorsMu.Lock()
		a.cursors = nil
		a.cursorsMu.Unlock()
	}()

	// Seed the catch-up cursors before the gateway opens: onReady reserves each
	// tracked chat's arrival queue the moment Ready arrives, so it must already
	// know which chats to catch up on.
	if err := a.loadCursors(ctx); err != nil {
		a.logf("discord: load inbound cursors: %v", err)
	}

	if err := client.OpenGateway(runCtx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("discord: open gateway: %w", err)
	}

	// TOS-only background loops (the checkup expiry DM notifier). A no-op in a
	// default build; the goroutine stops when runCtx is canceled and the
	// deferred wg.Wait above waits for it.
	a.startTOSBackground(runCtx)

	select {
	case err := <-fatalErrCh:
		return fmt.Errorf("discord: gateway closed: %w", err)
	case <-ctx.Done():
		return ctx.Err()
	case <-runCtx.Done():
		return nil
	case <-stop.done():
		return nil
	}
}

// Stop closes the gateway connection and releases Start. It is safe to call
// more than once; atomic ownership transfer of a.dc ensures client.Close is
// called at most once (disgo's rate limiter does not allow double Close).
func (a *DiscordAdapter) Stop(ctx context.Context) error {
	a.mu.Lock()
	client := a.dc
	a.dc = nil
	stop := a.stop
	cancelRun := a.stopRun
	a.mu.Unlock()

	stop.close()
	if cancelRun != nil {
		cancelRun()
	}
	if client != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		client.Close(ctx)
	}
	return nil
}

// onReady records the bot's own user ID once the gateway session is up and
// starts the offline catch-up pass. It runs synchronously on disgo's gateway
// read loop, before any later MESSAGE_CREATE of this session, so the catch-up
// can reserve each chat's arrival queue ahead of live messages.
func (a *DiscordAdapter) onReady(e *events.Ready) {
	if e == nil {
		return
	}
	a.mu.Lock()
	a.botUserID = e.User.ID.String()
	ctx := a.runCtx
	started := a.started
	a.mu.Unlock()
	if started && ctx != nil {
		a.beginCatchUp(ctx)
		// Publish the command surface as native application commands so it
		// appears in Discord's "/" picker.
		a.startCommandRegistration(ctx, e.Application.ID, e.Guilds)
	}
}

// onResumed runs the catch-up pass again after a gateway resume. Discord
// usually replays the dispatches missed during a short disconnect itself; the
// cursor makes anything the replay already delivered a no-op, and anything
// Discord did not replay (a longer gap) is fetched the same way as after a
// restart.
func (a *DiscordAdapter) onResumed(_ *events.Resumed) {
	a.mu.Lock()
	ctx := a.runCtx
	started := a.started
	a.mu.Unlock()
	if started && ctx != nil {
		a.beginCatchUp(ctx)
	}
}

// onMessageCreate dispatches one authorized Discord message without blocking
// disgo's single gateway read loop (so heartbeats, approval clicks and /stop
// keep flowing while attachments download or turns execute).
func (a *DiscordAdapter) onMessageCreate(e *events.MessageCreate) {
	a.mu.Lock()
	ctx := a.runCtx
	started := a.started
	if started {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	// Stamp the message's position in its channel here, synchronously on
	// disgo's gateway read loop: the per-message goroutine below may finish an
	// attachment download after a later message's and must not overtake it.
	// handleMessageOrdered releases the ticket when it dispatches or drops the
	// message.
	var (
		order  *chatFIFO
		ticket uint64
	)
	if e != nil {
		channelID := e.ChannelID
		if channelID == 0 {
			channelID = e.Message.ChannelID
		}
		// Only /stop preempts queued work. Other slash commands may produce a
		// turn (/steer with no active turn, /retry), so bypassing the queue
		// would let them run ahead of an earlier message that is still
		// downloading; the router skips its own arrival slot for /stop for the
		// same reason.
		if channelID != 0 && !isDiscordStopCommand(a.stripMention(e.Message.Content)) {
			order = a.channelOrder(channelID.String())
			ticket = order.take()
		}
	}
	if !started {
		a.handleMessageOrdered(ctx, e, order, ticket)
		return
	}
	go func() {
		defer a.wg.Done()
		a.handleMessageOrdered(ctx, e, order, ticket)
	}()
}

// isDiscordStopCommand reports whether the stripped message text is the /stop
// command, the one command that must preempt queued work.
func isDiscordStopCommand(text string) bool {
	fields := strings.Fields(strings.TrimSpace(text))
	return len(fields) > 0 && strings.EqualFold(fields[0], "/stop")
}

// channelOrder returns the arrival FIFO for one Discord channel.
func (a *DiscordAdapter) channelOrder(channel string) *chatFIFO {
	a.orderMu.Lock()
	defer a.orderMu.Unlock()
	if a.orders == nil {
		a.orders = make(map[string]*chatFIFO)
	}
	order := a.orders[channel]
	if order == nil {
		order = &chatFIFO{}
		a.orders[channel] = order
	}
	return order
}

// handleMessage applies the allowlist and dispatches one message without
// arrival ordering. It exists for direct callers (tests); live messages go
// through handleMessageOrdered with a ticket from onMessageCreate.
func (a *DiscordAdapter) handleMessage(ctx context.Context, e *events.MessageCreate) {
	a.handleMessageOrdered(ctx, e, nil, 0)
}

// handleMessageOrdered dispatches one message holding its channel-FIFO ticket:
// the router callback runs only when the ticket is next in line, so
// same-channel messages dispatch in send order even though their attachment
// downloads finish out of order. Every early return skips the ticket, and a
// dispatched message releases it as soon as the callback returns.
func (a *DiscordAdapter) handleMessageOrdered(ctx context.Context, e *events.MessageCreate, order *chatFIFO, ticket uint64) {
	released := order == nil
	defer func() {
		if !released {
			order.skip(ticket)
		}
	}()
	if e == nil {
		return
	}
	msg := e.Message
	channelID := e.ChannelID
	if channelID == 0 {
		channelID = msg.ChannelID
	}
	channel := channelID.String()
	dispatch := func(cb func(context.Context, IncomingMessage), in IncomingMessage) {
		if order != nil {
			order.wait(ticket)
			released = true
			defer order.done(ticket)
		}
		// A message that a catch-up replay already delivered appears again as
		// a live event only when it was sent before the replay's fetch; the
		// cursor makes that duplicate a no-op. The reverse order cannot
		// happen: catch-up reserves the chat's queue before any live message
		// of this session can take a ticket.
		if a.alreadyProcessed(channel, in.ackID()) {
			return
		}
		// Side effects (opening a message thread) run only after the queue
		// and the duplicate check, so a dropped duplicate leaves no orphan
		// thread and thread follow-ups cannot outrun this message.
		a.prepareThread(ctx, &in)
		cb(ctx, in)
		a.advanceCursor(ctx, channel, in.ackID())
		if in.Target.ChatID != "" && in.Target.ChatID != channel {
			// The conversation moved into a fresh thread: track its own
			// cursor so catch-up replays replies sent there while offline.
			a.advanceCursor(ctx, in.Target.ChatID, in.ackID())
		}
	}
	// DMs and group DMs carry no guild ID; guild messages do.
	a.processMessage(ctx, msg, e.GuildID == nil, a.isBotMentioned(msg.Content), channel, true, dispatch)
}

// processMessage applies the allowlist to one message and, when it passes and
// carries content, hands it to dispatch. The live gateway path and the offline
// catch-up share it; they differ in where the message came from, how dispatch
// orders and deduplicates it, and whether side effects like opening a thread
// are allowed (live only).
func (a *DiscordAdapter) processMessage(ctx context.Context, msg discord.Message, isDM, isMentioned bool, channel string, live bool, dispatch func(func(context.Context, IncomingMessage), IncomingMessage)) {
	author := msg.Author
	if author.ID == 0 && author.Username == "" {
		return
	}
	// Cheap user gate before any channel-shape REST call: bots and users the
	// access gate refuses never earn a GetChannel lookup or a cache entry. In
	// guild mode the gate is a cached membership check; otherwise the
	// explicit allowlist.
	userID := author.ID.String()
	if author.Bot || userID == a.BotUserID() || !a.userAllowed(ctx, userID) {
		return
	}
	// A direct reply to one of the bot's messages is addressed to it even
	// though the reply ping leaves no <@id> token in the content.
	explicitlyAddressed := isMentioned || a.isReplyToBot(msg)
	isAddressed := explicitlyAddressed
	// Thread shape decides three things: whether a message in a thread the
	// bot opened counts as addressed without a mention, whether the parent
	// channel's allowlist covers the thread, and whether a live mention
	// should open a thread at all.
	var (
		meta   discordChannelMeta
		metaOK bool
	)
	if !isDM {
		if id, err := parseChannelID(channel); err == nil {
			meta, metaOK = a.channelMeta(ctx, id)
		}
	}
	if metaOK && meta.isThread() && meta.ownerID != 0 && meta.ownerID.String() == a.BotUserID() {
		isAddressed = true
	}
	if !a.isAllowedIn(ctx, author, channel, isDM, isAddressed, meta, metaOK) {
		return
	}
	text := a.stripMention(msg.Content)

	a.mu.Lock()
	cb := a.onMessage
	a.mu.Unlock()
	if cb == nil {
		return
	}

	target := Target{Platform: "discord", ChatID: channel, UserID: userID, DisplayName: displayName(author)}

	// Identity + quota gate (spec §5.4): resolve who the sender is on the
	// website, sync role→plan, and charge one turn against today's quota
	// before any attachment download. A refusal is answered once and ends the
	// message here.
	roles := a.tosRolesFor(ctx, msg.Member, userID)
	if ok, note := a.chatTurnGate(ctx, userID, roles); !ok {
		if note != "" {
			_ = a.SendText(ctx, target, note)
		}
		return
	}

	// Turn-scoped MCP credentials: when the bridge knows this sender, the
	// turn's MCP tool calls run under their own token (personal backpack,
	// memories, quota) instead of the shared service token. The lookup rides
	// the gate's 60s identity cache, so this costs no extra request.
	var mcpBearer string
	if strings.TrimSpace(a.cfg.TOSBaseURL) != "" {
		if id, err := a.tosIdentityFor(ctx, userID, roles); err == nil && id.MCPToken != "" &&
			(id.MCPTokenExp.IsZero() || time.Now().Before(id.MCPTokenExp)) {
			mcpBearer = id.MCPToken
		}
	}

	// Attachments are fetched before dispatch so the agent sees the image and
	// voice data with the message. A message carrying only an attachment (or
	// only a bare mention) is still delivered.
	images, imageSkips := a.extractImagesWithSkips(ctx, msg.Attachments)
	for _, skip := range imageSkips {
		// The extension and size help operators diagnose a missing screenshot;
		// the raw filename is user content and stays out of the log.
		a.logf("discord: attachment not usable (ext=%q size=%d): %v", skip.ext, skip.size, skip.reason)
	}
	audioNotes := a.transcribeAudio(ctx, msg.Attachments)
	if strings.TrimSpace(text) == "" && len(images) == 0 && len(audioNotes) == 0 {
		if len(msg.Attachments) > 0 {
			// An attachment-only message whose attachment could not be used
			// used to vanish without a trace; tell the sender why instead.
			_ = a.SendText(ctx, target, discordAttachmentNotice(imageSkips))
		}
		return
	}
	if len(audioNotes) > 0 {
		transcripts := strings.Join(audioNotes, "\n\n")
		if strings.TrimSpace(text) == "" {
			text = transcripts
		} else {
			text = strings.TrimSpace(text) + "\n\n" + transcripts
		}
	}

	if broker := a.broker; broker != nil && strings.TrimSpace(text) != "" {
		scope := ApprovalScope{Platform: a.Name(), ChatID: channel, UserID: userID}
		if handled, reply := broker.TryParseTextReply(text, scope); handled {
			if strings.TrimSpace(reply) != "" {
				_ = a.SendText(ctx, target, reply)
			}
			return
		}
	}

	// thread_mentions: answer an addressed guild message in a thread opened
	// on that message, so busy channels stay clean and the conversation (and
	// its session) lives in one place. The thread itself is opened by the
	// dispatch closure (prepareThread) after the parent channel's queue and
	// duplicate check; a dropped duplicate never leaves an orphan thread, and
	// follow-ups cannot start before this message is queued. Commands and
	// replays never open threads, and failures fall back to the channel.
	sourceID := msg.ID.String()
	var thread *threadRequest
	if live && explicitlyAddressed && a.cfg.ThreadMentions && !strings.HasPrefix(strings.TrimSpace(text), "/") &&
		metaOK && (meta.channelType == discord.ChannelTypeGuildText || meta.channelType == discord.ChannelTypeGuildNews) {
		thread = &threadRequest{open: func(ctx context.Context) string {
			return a.openThreadForMention(ctx, msg, channel, text)
		}}
	}

	timestamp := msg.CreatedAt
	if timestamp.IsZero() {
		timestamp = time.Now()
	}

	dispatch(cb, IncomingMessage{
		ID:           sourceID,
		Target:       target,
		Text:         text,
		IsDM:         isDM,
		IsSelfChat:   false,
		IsMentioned:  isMentioned,
		Timestamp:    timestamp,
		Images:       images,
		Quoted:       a.quotedMessage(ctx, msg),
		TOSMCPBearer: mcpBearer,
		RouteChatIDs: []string{channel},
		RouteUserIDs: []string{userID},
		sourceID:     sourceID,
		thread:       thread,
	})
}

// threadRequest defers opening a message thread until the dispatch closure
// holds the parent channel's queue and has ruled the message a duplicate.
type threadRequest struct {
	open func(context.Context) string
}

// prepareThread opens the requested thread, when any, and rewrites the
// message to live in it: the chat becomes the thread, RouteChatIDs gains the
// thread as its primary identity with the parent channel as an alias (chat-ID
// profile routes written against the parent keep matching), and ID is cleared
// because Discord cannot message-reference across channels — sourceID keeps
// the dedupe/cursor identity (see ackID).
func (a *DiscordAdapter) prepareThread(ctx context.Context, in *IncomingMessage) {
	if in.thread == nil {
		return
	}
	req := in.thread
	in.thread = nil
	threadID := req.open(ctx)
	if threadID == "" {
		return
	}
	in.Target.ChatID = threadID
	in.ID = ""
	in.RouteChatIDs = append([]string{threadID}, in.RouteChatIDs...)
}

// onComponentInteractionCreate answers approval button clicks without blocking
// disgo's gateway event loop.
func (a *DiscordAdapter) onComponentInteractionCreate(e *events.ComponentInteractionCreate) {
	if e == nil {
		return
	}
	a.mu.Lock()
	started := a.started
	if started {
		a.wg.Add(1)
	}
	a.mu.Unlock()
	if !started {
		a.handleComponentInteraction(e)
		return
	}
	go func() {
		defer a.wg.Done()
		a.handleComponentInteraction(e)
	}()
}

func (a *DiscordAdapter) handleComponentInteraction(e *events.ComponentInteractionCreate) {
	// TOS-only component interactions (feedback buttons) are handled behind
	// the tos build tag; approval buttons stay below in the core handler.
	if a.handleTOSComponent(e) {
		return
	}
	customID := e.Data.CustomID()
	if !strings.HasPrefix(customID, approvalCustomIDPrefix) {
		return
	}
	shortID, action, ok := parseApprovalCustomID(customID)
	if !ok {
		return
	}
	decision, ok := approvalActionDecision(action)
	if !ok {
		return
	}

	actor := e.User().ID.String()
	if !containsString(a.cfg.AllowedUserIDs, actor) {
		_ = e.CreateMessage(discord.NewMessageCreate().
			WithContent("Only authorized users can respond to this approval.").
			WithEphemeral(true))
		return
	}

	scope := a.interactionApprovalScope(e.Channel().ID().String(), actor)
	var matched bool
	if broker := a.broker; broker != nil {
		resolved, err := broker.Resolve(shortID, scope, decision)
		if err != nil {
			// Wrong user: refuse without touching the pending request.
			_ = e.CreateMessage(discord.NewMessageCreate().
				WithContent("Only the requester can respond to this approval.").
				WithEphemeral(true))
			return
		}
		matched = resolved
	}

	// Respond directly with UpdateMessage (type 7); calling DeferUpdateMessage
	// beforehand would acknowledge the interaction twice and trigger HTTP 400.
	content := fmt.Sprintf("Approval `%s`: %s", shortID, approvalOutcomeText(decision, matched))
	_ = e.UpdateMessage(discord.NewMessageUpdate().
		WithContent(content).
		ClearComponents())
}

// interactionApprovalScope is the §9.2 scope for one approval button click:
// the interaction's own channel — a thread message carries the thread's
// channel ID, the same value the prompt was registered under from
// Target.ChatID — plus the authorized clicking actor.
func (a *DiscordAdapter) interactionApprovalScope(channelID, actorID string) ApprovalScope {
	return ApprovalScope{Platform: a.Name(), ChatID: channelID, UserID: actorID}
}

// IsAllowed applies the deny-by-default allowlist:
//
//   - bots and the bot itself are always refused;
//   - userID must be listed in AllowedUserIDs (empty rejects everyone);
//   - DMs from allowed users are accepted;
//   - a guild message must be addressed to the bot — an @mention or a direct
//     reply to one of its messages — unless the channel is listed in
//     FreeResponseChannelIDs, where every allowed user's message is answered;
//   - when AllowedChannelIDs is non-empty it restricts guild messages to the
//     listed channels (plus any FreeResponseChannelIDs).
func (a *DiscordAdapter) IsAllowed(author discord.User, channelID string, isDM, isAddressed bool) bool {
	if a == nil {
		return false
	}
	if author.Bot {
		return false
	}
	userID := author.ID.String()
	if botID := a.BotUserID(); botID != "" && userID == botID {
		return false
	}
	if !containsString(a.cfg.AllowedUserIDs, userID) {
		return false
	}
	if isDM {
		return true
	}
	if containsString(a.cfg.FreeResponseChannelIDs, channelID) {
		return true
	}
	if len(a.cfg.AllowedChannelIDs) > 0 && !containsString(a.cfg.AllowedChannelIDs, channelID) {
		return false
	}
	return isAddressed
}

// isBotMentioned reports whether content mentions the bot. Until the bot's own
// user ID is known it reports false: accepting any leading mention would make
// the guild-channel rule too permissive.
func (a *DiscordAdapter) isBotMentioned(content string) bool {
	botID := a.BotUserID()
	if botID == "" {
		return false
	}
	return strings.Contains(content, "<@"+botID+">") ||
		strings.Contains(content, "<@!"+botID+">")
}

// isReplyToBot reports whether the message is a Discord reply to one of the
// bot's own messages, or otherwise pings it through the reply mechanism. A
// reply ping adds the bot to the message's mentions but leaves no <@id> token
// in the content, so mention-only detection would drop a reply that was
// clearly directed at the bot. Discord can also elide the embedded
// referenced_message on old replies; the mentions list still carries the bot.
func (a *DiscordAdapter) isReplyToBot(msg discord.Message) bool {
	botID := a.BotUserID()
	if botID == "" {
		return false
	}
	if msg.ReferencedMessage != nil && msg.ReferencedMessage.Author.ID.String() == botID {
		return true
	}
	for _, u := range msg.Mentions {
		if u.ID.String() == botID {
			return true
		}
	}
	return false
}

// isAllowedIn is IsAllowed plus thread inheritance: a thread under a
// free_response_channel_ids parent behaves like a free-response channel
// (every message answered), and a thread under an allowed_channel_ids parent
// is allowed — but still only when the message addresses the bot. The
// bot-owned-thread relaxation (messages in threads the bot opened count as
// addressed without a mention) already applied to isAddressed before this
// check, in processMessage.
func (a *DiscordAdapter) isAllowedIn(ctx context.Context, author discord.User, channelID string, isDM, isAddressed bool, meta discordChannelMeta, metaOK bool) bool {
	if a.isAllowedWithMode(ctx, author, channelID, isDM, isAddressed) {
		return true
	}
	if isDM || !metaOK || !meta.isThread() || meta.parentID == 0 {
		return false
	}
	if author.Bot || !a.userAllowed(ctx, author.ID.String()) {
		return false
	}
	parent := meta.parentID.String()
	if containsString(a.cfg.FreeResponseChannelIDs, parent) {
		return true
	}
	return containsString(a.cfg.AllowedChannelIDs, parent) && isAddressed
}

// isAllowedWithMode is IsAllowed with the configured user gate: guild
// membership in guild mode, the explicit allowlist otherwise. Channel and
// addressed rules match IsAllowed.
func (a *DiscordAdapter) isAllowedWithMode(ctx context.Context, author discord.User, channelID string, isDM, isAddressed bool) bool {
	if a == nil {
		return false
	}
	if author.Bot {
		return false
	}
	userID := author.ID.String()
	if botID := a.BotUserID(); botID != "" && userID == botID {
		return false
	}
	if !a.userAllowed(ctx, userID) {
		return false
	}
	if isDM {
		return true
	}
	if containsString(a.cfg.FreeResponseChannelIDs, channelID) {
		return true
	}
	if len(a.cfg.AllowedChannelIDs) > 0 && !containsString(a.cfg.AllowedChannelIDs, channelID) {
		return false
	}
	return isAddressed
}

// allowedForCommand is the interaction (slash command) version of the
// message allowlist: commands are always "addressed", and a command typed in
// a thread gets the same parent-channel inheritance as a message.
func (a *DiscordAdapter) allowedForCommand(ctx context.Context, user discord.User, channel string, isDM bool) bool {
	if a.isAllowedWithMode(ctx, user, channel, isDM, true) {
		return true
	}
	if isDM || strings.TrimSpace(channel) == "" {
		return false
	}
	id, err := parseChannelID(channel)
	if err != nil {
		return false
	}
	meta, ok := a.channelMeta(ctx, id)
	return a.isAllowedIn(ctx, user, channel, false, true, meta, ok)
}

// discordChannelMeta is the slice of a channel's shape the message path
// needs: its type, and for threads the parent channel and the owner (the
// user a thread was created for — the bot for threads it opened).
type discordChannelMeta struct {
	channelType discord.ChannelType
	parentID    snowflake.ID
	ownerID     snowflake.ID
}

// isThread reports whether the channel is any kind of thread.
func (m discordChannelMeta) isThread() bool {
	switch m.channelType {
	case discord.ChannelTypeGuildNewsThread, discord.ChannelTypeGuildPublicThread, discord.ChannelTypeGuildPrivateThread:
		return true
	}
	return false
}

// maxChannelMetaEntries bounds the channel-shape cache. Thread churn in busy
// guilds would otherwise grow it for the lifetime of the process; clearing
// (rather than an LRU) is fine because entries rebuild lazily with one REST
// lookup.
const maxChannelMetaEntries = 4096

// cacheChannelMeta stores one channel-shape entry, resetting the cache when
// it has grown past its bound.
func (a *DiscordAdapter) cacheChannelMeta(key string, meta discordChannelMeta) {
	a.metaMu.Lock()
	if len(a.channelInfos) >= maxChannelMetaEntries {
		a.channelInfos = make(map[string]discordChannelMeta, 64)
	}
	a.channelInfos[key] = meta
	a.metaMu.Unlock()
}

// channelMeta resolves a channel's shape, caching successful lookups: a
// channel's type, parent and owner never change for its lifetime, and every
// guild message in a thread needs its parent for the allowlist check.
func (a *DiscordAdapter) channelMeta(ctx context.Context, channelID snowflake.ID) (discordChannelMeta, bool) {
	key := channelID.String()
	a.metaMu.Lock()
	meta, cached := a.channelInfos[key]
	a.metaMu.Unlock()
	if cached {
		return meta, true
	}
	client := a.client()
	if client == nil {
		return discordChannelMeta{}, false
	}
	ch, err := client.Rest.GetChannel(channelID, rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		a.logf("discord: channel lookup %s: %v", channelID, err)
		return discordChannelMeta{}, false
	}
	meta = discordChannelMeta{channelType: ch.Type()}
	if thread, ok := ch.(discord.GuildThread); ok {
		if parent := thread.ParentID(); parent != nil {
			meta.parentID = *parent
		}
		meta.ownerID = thread.OwnerID
	}
	a.cacheChannelMeta(key, meta)
	return meta, true
}

// openThreadForMention creates a public thread on the message and returns the
// thread's channel ID, or "" when no thread was opened. Failures (missing
// Create Public Threads permission, channel cannot host threads) are logged
// and fall back to answering in the channel itself.
func (a *DiscordAdapter) openThreadForMention(ctx context.Context, msg discord.Message, channel string, text string) string {
	client := a.client()
	if client == nil || msg.ID == 0 || msg.ChannelID == 0 {
		return ""
	}
	thread, err := client.Rest.CreateThreadFromMessage(msg.ChannelID, msg.ID, discord.ThreadCreateFromMessage{
		Name:                threadName(text),
		AutoArchiveDuration: discord.AutoArchiveDuration24h,
	}, rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		a.logf("discord: open thread on message %s in %s: %v", msg.ID, channel, err)
		return ""
	}
	threadID := thread.ID().String()
	a.cacheChannelMeta(threadID, discordChannelMeta{
		channelType: thread.Type(),
		parentID:    msg.ChannelID,
		ownerID:     thread.OwnerID,
	})
	a.logf("discord: opened thread %s under %s", threadID, channel)
	return threadID
}

// threadName derives a thread name from the message text: the first line,
// at most 80 runes. Discord requires 1-100 characters.
func threadName(text string) string {
	name := strings.TrimSpace(text)
	if i := strings.IndexByte(name, '\n'); i >= 0 {
		name = strings.TrimSpace(name[:i])
	}
	if runes := []rune(name); len(runes) > 80 {
		name = strings.TrimSpace(string(runes[:80]))
	}
	if name == "" {
		return "go-agent"
	}
	return name
}

// quotedMessageLimit bounds the reply-context text added to one turn.
const quotedMessageLimit = 1200

// quotedMessage renders the message msg replies to, if any. Discord usually
// embeds the referenced message; when it does not (older messages, crosspost
// references), the reference ID is fetched over REST as a fallback. Quoting is
// cosmetic context: failures return nil and the turn proceeds without it.
func (a *DiscordAdapter) quotedMessage(ctx context.Context, msg discord.Message) *QuotedMessage {
	ref := msg.ReferencedMessage
	if ref == nil && msg.MessageReference != nil && msg.MessageReference.MessageID != nil {
		if client := a.client(); client != nil {
			if fetched, err := client.Rest.GetMessage(msg.ChannelID, *msg.MessageReference.MessageID, rest.WithCtx(nonNilCtx(ctx))); err == nil {
				ref = fetched
			}
		}
	}
	if ref == nil {
		return nil
	}
	author := ref.Author
	quoted := &QuotedMessage{
		AuthorID:  author.ID.String(),
		Author:    displayName(author),
		Bot:       author.Bot || (a.BotUserID() != "" && author.ID.String() == a.BotUserID()),
		Timestamp: ref.CreatedAt,
	}
	if quoted.Author == "" {
		quoted.Author = "unknown user"
	}
	text := strings.TrimSpace(ref.Content)
	if len(ref.Attachments) > 0 {
		names := make([]string, 0, len(ref.Attachments))
		for _, att := range ref.Attachments {
			if name := strings.TrimSpace(att.Filename); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			text = strings.TrimSpace(text + "\n[attachments: " + strings.Join(names, ", ") + "]")
		}
	}
	if text == "" {
		text = "(empty message)"
	}
	if runes := []rune(text); len(runes) > quotedMessageLimit {
		text = string(runes[:quotedMessageLimit]) + "…"
	}
	quoted.Text = text
	return quoted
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

// nonNilCtx returns ctx or context.Background when ctx is nil.
func nonNilCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// agentAllowedMentions is the mention policy of every message the gateway
// creates: <@id> user mentions notify (the model emits them only when someone
// must be pinged), while @everyone and role mentions are never parsed, so a
// stray token in generated text cannot mass-ping a server. RepliedUser keeps
// the reply ping that an absent policy would give.
var agentAllowedMentions = &discord.AllowedMentions{
	Parse:       []discord.AllowedMentionType{discord.AllowedMentionTypeUsers},
	RepliedUser: true,
}

// newAgentMessage starts a text message with the gateway's mention policy.
func newAgentMessage(content string) discord.MessageCreate {
	return discord.NewMessageCreate().WithContent(content).WithAllowedMentions(agentAllowedMentions)
}

// newAgentReply starts a reply with the gateway's mention policy.
func newAgentReply(content string, replyTo snowflake.ID) discord.MessageCreate {
	return newAgentMessage(content).WithMessageReferenceByID(replyTo)
}

// newAgentUpdate starts an edit with the gateway's mention policy.
func newAgentUpdate(content string) discord.MessageUpdate {
	return discord.NewMessageUpdate().WithContent(content).WithAllowedMentions(agentAllowedMentions)
}

// SendText chunks text and sends each part.
func (a *DiscordAdapter) SendText(ctx context.Context, target Target, text string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	ctxOpt := rest.WithCtx(nonNilCtx(ctx))
	for _, chunk := range ChunkText(text, discordChunkRunes) {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		if _, err := client.Rest.CreateMessage(channelID, newAgentMessage(chunk), ctxOpt); err != nil {
			return fmt.Errorf("discord: send to %s: %w", target.ChatID, err)
		}
	}
	return nil
}

// SendTyping reports the typing indicator, best effort.
func (a *DiscordAdapter) SendTyping(ctx context.Context, target Target) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	return client.Rest.SendTyping(channelID, rest.WithCtx(nonNilCtx(ctx)))
}

// discordMaxMediaBytes is Discord's per-attachment upload limit. Non-boosted
// guilds allow 8 MiB for every file type.
const discordMaxMediaBytes = 8 * 1024 * 1024

var (
	_ MediaAdapter      = (*DiscordAdapter)(nil)
	_ MediaLimitAdapter = (*DiscordAdapter)(nil)
)

// MaxMediaBytes implements MediaLimitAdapter. Discord uses the same limit for
// images and documents.
func (a *DiscordAdapter) MaxMediaBytes(kind MediaKind) int64 { return discordMaxMediaBytes }

// SendMedia implements MediaAdapter: it uploads one attachment to the channel
// as a multipart message.
func (a *DiscordAdapter) SendMedia(ctx context.Context, target Target, media OutboundMedia) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	if len(media.Data) > discordMaxMediaBytes {
		return fmt.Errorf("discord: file is %s, over the %s limit",
			humanBytes(int64(len(media.Data))), humanBytes(discordMaxMediaBytes))
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	if _, err := client.Rest.CreateMessage(channelID, buildDiscordMediaMessage(media), rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return fmt.Errorf("discord: send media to %s: %w", target.ChatID, err)
	}
	return nil
}

// buildDiscordMediaMessage builds the upload carrying one attachment. The
// caption is clipped to fit one Discord message; an empty caption is fine.
func buildDiscordMediaMessage(media OutboundMedia) discord.MessageCreate {
	return newAgentMessage(clipMediaCaption(media.Caption, 1900)).
		WithFiles(&discord.File{Name: media.Filename, Reader: bytes.NewReader(media.Data)})
}

// EditableAdapter is implemented by DiscordAdapter for live progress edits.
var _ EditableAdapter = (*DiscordAdapter)(nil)

// truncateDiscordText clips text to one editable Discord message. ChunkText
// closes any code fence the cut leaves open, so the result renders correctly.
func truncateDiscordText(text string) string {
	chunks := ChunkText(text, discordMaxRunes)
	if len(chunks) == 0 {
		return ""
	}
	return chunks[0]
}

// SendTextReturningID implements EditableAdapter: it sends one (clipped)
// message and returns its ID so callers can edit it later.
func (a *DiscordAdapter) SendTextReturningID(ctx context.Context, target Target, text string) (string, error) {
	client := a.client()
	if client == nil {
		return "", errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return "", err
	}
	if a.cfg.MinimalLive() {
		text = minimalLiveText(text)
	}
	content := truncateDiscordText(text)
	if strings.TrimSpace(content) == "" {
		return "", errors.New("discord: empty message")
	}
	msg, err := client.Rest.CreateMessage(channelID, newAgentMessage(content), rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		return "", fmt.Errorf("discord: send to %s: %w", target.ChatID, err)
	}
	if msg == nil {
		return "", errors.New("discord: send returned no message")
	}
	return msg.ID.String(), nil
}

// EditText implements EditableAdapter: it replaces a previously sent message.
func (a *DiscordAdapter) EditText(ctx context.Context, target Target, messageID, text string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	msgID, err := snowflake.Parse(strings.TrimSpace(messageID))
	if err != nil {
		return fmt.Errorf("discord: invalid message id %q: %w", messageID, err)
	}
	if a.cfg.MinimalLive() {
		text = minimalLiveText(text)
	}
	content := truncateDiscordText(text)
	if strings.TrimSpace(content) == "" {
		return errors.New("discord: empty message")
	}
	if _, err := client.Rest.UpdateMessage(channelID, msgID, newAgentUpdate(content), rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return fmt.Errorf("discord: edit %s in %s: %w", messageID, target.ChatID, err)
	}
	return nil
}

// AckMessage implements AckAdapter: it marks the visitor's message with the
// bot's own reaction. Used for steer receipts, where the live progress message
// may not update (or even exist) the moment the guidance is folded in.
func (a *DiscordAdapter) AckMessage(ctx context.Context, target Target, messageID, emoji string) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("discord: ack needs a message id")
	}
	return a.DiscordAddReaction(ctx, target.ChatID, messageID, emoji)
}

// ReplyAdapter and DeleteAdapter are implemented by DiscordAdapter.
var (
	_ ReplyAdapter       = (*DiscordAdapter)(nil)
	_ DeleteAdapter      = (*DiscordAdapter)(nil)
	_ OptionsTextAdapter = (*DiscordAdapter)(nil)
	_ EmbedAdapter       = (*DiscordAdapter)(nil)
	_ AckAdapter         = (*DiscordAdapter)(nil)
)

// SendTextWithOptions implements OptionsTextAdapter: chunked text with an
// optional reply reference on the first chunk. Mentions must ride inline as
// <@user-id> tokens on Discord, so a mentions list is refused.
func (a *DiscordAdapter) SendTextWithOptions(ctx context.Context, target Target, text string, opts TextOptions) error {
	if len(opts.Mentions) > 0 {
		return errors.New("discord: mentions use inline <@user-id> tokens, not a mentions list")
	}
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	var replyID snowflake.ID
	if strings.TrimSpace(opts.ReplyTo) != "" {
		replyID, err = snowflake.Parse(strings.TrimSpace(opts.ReplyTo))
		if err != nil {
			return fmt.Errorf("discord: invalid reply target %q: %w", opts.ReplyTo, err)
		}
	}
	ctxOpt := rest.WithCtx(nonNilCtx(ctx))
	replied := false
	for _, chunk := range ChunkText(text, discordChunkRunes) {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		create := newAgentMessage(chunk)
		if !replied && replyID != 0 {
			create = newAgentReply(chunk, replyID)
		}
		replied = true
		if _, err := client.Rest.CreateMessage(channelID, create, ctxOpt); err != nil {
			return fmt.Errorf("discord: send to %s: %w", target.ChatID, err)
		}
	}
	return nil
}

// SendEmbed implements EmbedAdapter: one embed card through the gateway's
// mention policy.
func (a *DiscordAdapter) SendEmbed(ctx context.Context, target Target, out OutboundEmbed) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	embed := discord.NewEmbed()
	embed.Title = out.Title
	embed.Description = out.Description
	embed.URL = out.URL
	embed.Color = out.Color
	if out.Footer != "" {
		embed.Footer = &discord.EmbedFooter{Text: out.Footer}
	}
	for _, field := range out.Fields {
		inline := field.Inline
		embed.Fields = append(embed.Fields, discord.EmbedField{Name: field.Name, Value: field.Value, Inline: &inline})
	}
	if _, err := client.Rest.CreateMessage(channelID, newAgentMessage("").WithEmbeds(embed), rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return fmt.Errorf("discord: send embed to %s: %w", target.ChatID, err)
	}
	return nil
}

// SendTextReply implements ReplyAdapter: it sends one message as a reply to
// replyTo using Discord's message_reference. The router chunks long answers
// itself, so this sends exactly one message.
func (a *DiscordAdapter) SendTextReply(ctx context.Context, target Target, replyTo, text string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	msgID, err := snowflake.Parse(strings.TrimSpace(replyTo))
	if err != nil {
		return fmt.Errorf("discord: invalid reply target %q: %w", replyTo, err)
	}
	content := truncateDiscordText(text)
	if strings.TrimSpace(content) == "" {
		return errors.New("discord: empty message")
	}
	create := newAgentReply(content, msgID)
	if _, err := client.Rest.CreateMessage(channelID, create, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return fmt.Errorf("discord: reply to %s in %s: %w", replyTo, target.ChatID, err)
	}
	return nil
}

// DeleteText implements DeleteAdapter: it removes a message the bot sent, used
// to clean up a progress message whose final edit failed.
func (a *DiscordAdapter) DeleteText(ctx context.Context, target Target, messageID string) error {
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	msgID, err := snowflake.Parse(strings.TrimSpace(messageID))
	if err != nil {
		return fmt.Errorf("discord: invalid message id %q: %w", messageID, err)
	}
	if err := client.Rest.DeleteMessage(channelID, msgID, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return fmt.Errorf("discord: delete %s in %s: %w", messageID, target.ChatID, err)
	}
	return nil
}

// parseChannelID converts a Target.ChatID into a Discord snowflake.
func parseChannelID(raw string) (snowflake.ID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("discord: empty channel id")
	}
	id, err := snowflake.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("discord: invalid channel id %q: %w", raw, err)
	}
	return id, nil
}

// HistoryPurger is implemented by DiscordAdapter for /clear.
var _ HistoryPurger = (*DiscordAdapter)(nil)

// discordBulkDeleteWindow is Discord's bulk-delete age limit: messages older
// than two weeks cannot be bulk deleted.
const discordBulkDeleteWindow = 14 * 24 * time.Hour

// discordPurgePage is the API's per-request message limit for both fetching
// and bulk deleting.
const discordPurgePage = 100

// PurgeHistory implements HistoryPurger: it deletes the channel's messages
// inside Discord's 14-day bulk-delete window, newest first, up to limit.
// Messages at or newer than beforeID (the /clear confirm message) and messages
// older than the window are left in place.
func (a *DiscordAdapter) PurgeHistory(ctx context.Context, target Target, beforeID string, limit int) (int, bool, error) {
	client := a.client()
	if client == nil {
		return 0, false, errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return 0, false, err
	}
	if limit <= 0 {
		return 0, false, nil
	}
	ctx = nonNilCtx(ctx)
	cutoff := time.Now().Add(-discordBulkDeleteWindow)
	capacity := limit
	if capacity > discordPurgePage {
		capacity = discordPurgePage
	}
	ids := make([]snowflake.ID, 0, capacity)
	var before snowflake.ID
	if raw := strings.TrimSpace(beforeID); raw != "" {
		if id, err := snowflake.Parse(raw); err == nil {
			before = id
		}
	}
	exhausted := false
	for len(ids) < limit {
		want := discordPurgePage
		if rem := limit - len(ids); rem < want {
			want = rem
		}
		msgs, err := client.Rest.GetMessages(channelID, 0, before, 0, want, rest.WithCtx(ctx))
		if err != nil {
			return 0, false, fmt.Errorf("discord: fetch messages in %s: %w", target.ChatID, err)
		}
		if len(msgs) == 0 {
			exhausted = true
			break
		}
		before = msgs[len(msgs)-1].ID
		for _, m := range msgs {
			if m.CreatedAt.Before(cutoff) {
				exhausted = true
				break
			}
			ids = append(ids, m.ID)
			if len(ids) == limit {
				break
			}
		}
		if exhausted || len(msgs) < want {
			exhausted = true
			break
		}
	}
	deleted, err := deleteDiscordMessages(ctx, client.Rest, channelID, ids)
	if err != nil {
		return deleted, false, err
	}
	return deleted, !exhausted, nil
}

// deleteDiscordMessages removes ids in bulk-delete-sized chunks and reports
// how many were actually deleted (including ids that were already gone). A
// failed bulk delete falls back to single deletes so one stubborn message (a
// pin, an id that vanished between the fetch and the delete) does not strand
// the rest of the chunk.
func deleteDiscordMessages(ctx context.Context, client rest.Rest, channelID snowflake.ID, ids []snowflake.ID) (int, error) {
	deleted, skipped := 0, 0
	var firstErr error
	// An undeletable message (a system pitch-in notice, a message the bot is
	// not allowed to touch) must not strand every message after it, so a
	// per-message failure is counted and the walk continues; the first error
	// is still reported at the end.
	fail := func(err error) {
		skipped++
		if firstErr == nil {
			firstErr = err
		}
	}
	finish := func() error {
		if firstErr == nil {
			return nil
		}
		return fmt.Errorf("discord: %d message(s) could not be deleted (first: %w)", skipped, firstErr)
	}
	for start := 0; start < len(ids); start += discordPurgePage {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		end := start + discordPurgePage
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		if len(chunk) == 1 {
			switch err := client.DeleteMessage(channelID, chunk[0], rest.WithCtx(ctx)); {
			case err == nil, discordMessageGone(err):
				deleted++
			case discordDeleteFutile(err):
				// No other id in the channel can fare better; stop here
				// instead of firing a doomed request per message.
				fail(err)
				return deleted, finish()
			default:
				fail(err)
			}
			continue
		}
		if err := client.BulkDeleteMessages(channelID, chunk, rest.WithCtx(ctx)); err == nil {
			deleted += len(chunk)
			continue
		} else if discordDeleteFutile(err) {
			fail(err)
			return deleted, finish()
		}
		for _, id := range chunk {
			if err := ctx.Err(); err != nil {
				return deleted, err
			}
			switch err := client.DeleteMessage(channelID, id, rest.WithCtx(ctx)); {
			case err == nil, discordMessageGone(err):
				deleted++
			case discordDeleteFutile(err):
				fail(err)
				return deleted, finish()
			default:
				fail(err)
			}
		}
	}
	return deleted, finish()
}

// discordDeleteFutile reports whether a delete failure dooms every other
// delete in the channel too — missing permission or access, or a 401/403
// response — so a purge should stop rather than retry each id.
func discordDeleteFutile(err error) bool {
	if rest.IsJSONErrorCode(err, rest.JSONErrorCodeMissingAccess, rest.JSONErrorCodeLackPermissionsToPerformAction) {
		return true
	}
	var restErr *rest.Error
	if errors.As(err, &restErr) && restErr.Response != nil {
		switch restErr.Response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return true
		}
	}
	return false
}

// discordMessageGone reports whether a delete error means the message no
// longer exists (someone else deleted it, or an earlier attempt did).
func discordMessageGone(err error) bool {
	return rest.IsJSONErrorCode(err, rest.JSONErrorCodeUnknownMessage)
}

// imageAttachmentMIME returns the normalized MIME type of att when it is a
// supported image, falling back to the filename extension. Empty means the
// attachment must be skipped.
func imageAttachmentMIME(att *discord.Attachment) string {
	if att == nil {
		return ""
	}
	contentType := ""
	if att.ContentType != nil {
		contentType = *att.ContentType
	}
	if mime := NormalizeImageMIME(contentType); IsSupportedImageMIME(mime) {
		return mime
	}
	switch strings.ToLower(path.Ext(att.Filename)) {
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

// imageURLAllowed reports whether raw may be fetched. Production trusts only
// the two Discord CDN hosts over HTTPS; tests may opt out through
// allowAnyImageHostForTest so httptest servers can serve attachments.
func (a *DiscordAdapter) imageURLAllowed(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if a.allowAnyImageHostForTest {
		return u.Scheme == "http" || u.Scheme == "https"
	}
	if u.Scheme != "https" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "cdn.discordapp.com", "media.discordapp.net":
		return true
	}
	return false
}

// downloadImage fetches one image attachment. The size cap is enforced on the
// declared size before the request and on the bytes actually read, so a lying
// Content-Length cannot exceed it.
func (a *DiscordAdapter) downloadImage(ctx context.Context, att *discord.Attachment) (*ImageAttachment, error) {
	mimeType := imageAttachmentMIME(att)
	if mimeType == "" {
		return nil, errors.New("discord: not a supported image")
	}
	data, err := a.downloadAttachment(ctx, att, MaxImageBytesPerFile)
	if err != nil {
		return nil, err
	}
	return &ImageAttachment{
		MIMEType: mimeType,
		Data:     data,
		Filename: strings.TrimSpace(att.Filename),
	}, nil
}

// downloadAttachment fetches one Discord CDN attachment within maxBytes.
func (a *DiscordAdapter) downloadAttachment(ctx context.Context, att *discord.Attachment, maxBytes int64) ([]byte, error) {
	if int64(att.Size) > maxBytes {
		return nil, errors.New("discord: attachment too large")
	}
	if !a.imageURLAllowed(att.URL) {
		return nil, errors.New("discord: untrusted attachment URL")
	}

	client := a.httpClient
	if client == nil {
		client = a.newImageHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(att.URL), nil)
	if err != nil {
		return nil, fmt.Errorf("discord: build attachment request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discord: fetch attachment: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discord: fetch attachment: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("discord: read attachment: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("discord: attachment too large")
	}
	if len(data) == 0 {
		return nil, errors.New("discord: empty attachment")
	}
	return data, nil
}

// extractImages downloads up to MaxImagesPerMessage supported image
// attachments. Failures are skipped so one broken attachment never blocks the
// message.
func (a *DiscordAdapter) extractImages(ctx context.Context, atts []discord.Attachment) []ImageAttachment {
	images, _ := a.extractImagesWithSkips(ctx, atts)
	return images
}

// discordAttachmentSkip records one attachment that was not turned into an
// image part: why, plus the extension and declared size (safe to log — no
// filename).
type discordAttachmentSkip struct {
	ext    string
	size   int64
	reason error
}

// extractImagesWithSkips is extractImages plus one skip entry per attachment
// that produced no image, so a missing screenshot can be explained to the
// sender and the operator instead of vanishing silently.
func (a *DiscordAdapter) extractImagesWithSkips(ctx context.Context, atts []discord.Attachment) ([]ImageAttachment, []discordAttachmentSkip) {
	if len(atts) == 0 {
		return nil, nil
	}
	images := make([]ImageAttachment, 0, MaxImagesPerMessage)
	skips := make([]discordAttachmentSkip, 0, len(atts))
	for i := range atts {
		att := &atts[i]
		if len(images) >= MaxImagesPerMessage {
			skips = append(skips, discordAttachmentSkip{
				ext:    strings.ToLower(path.Ext(att.Filename)),
				size:   int64(att.Size),
				reason: fmt.Errorf("more than %d images in one message", MaxImagesPerMessage),
			})
			continue
		}
		img, err := a.downloadImage(ctx, att)
		if err != nil {
			skips = append(skips, discordAttachmentSkip{
				ext:    strings.ToLower(path.Ext(att.Filename)),
				size:   int64(att.Size),
				reason: err,
			})
			continue
		}
		images = append(images, *img)
	}
	if len(images) == 0 {
		return nil, skips
	}
	return images, skips
}

// discordAttachmentNotice explains why an attachment-only message produced no
// deliverable content.
func discordAttachmentNotice(skips []discordAttachmentSkip) string {
	supported := fmt.Sprintf(
		"Supported attachments are images (png/jpeg/webp/gif, up to %d MiB each) and voice messages.",
		MaxImageBytesPerFile/(1<<20))
	if len(skips) == 0 {
		return "I couldn't read the attached file. " + supported
	}
	tooLarge, unsupported, failed := 0, 0, 0
	for _, skip := range skips {
		msg := skip.reason.Error()
		switch {
		case strings.Contains(msg, "too large"):
			tooLarge++
		case strings.Contains(msg, "not a supported image"):
			unsupported++
		default:
			failed++
		}
	}
	switch {
	case tooLarge == len(skips):
		return "I couldn't read the attached image: it is larger than the per-image size limit. " + supported
	case unsupported == len(skips):
		return "I couldn't read the attached file: that type is not supported. " + supported
	case failed == len(skips):
		return "I couldn't download the attached file, so it never reached me. Please try sending it again."
	default:
		return "I couldn't use the attachments in that message. " + supported
	}
}

// audioAttachmentMIME returns the normalized MIME type of att when it is a
// supported audio attachment, falling back to the filename extension.
func audioAttachmentMIME(att *discord.Attachment) string {
	if att == nil {
		return ""
	}
	contentType := ""
	if att.ContentType != nil {
		contentType = *att.ContentType
	}
	if mime := NormalizeAudioMIME(contentType); IsSupportedAudioMIME(mime) {
		return mime
	}
	switch strings.ToLower(path.Ext(att.Filename)) {
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	case ".webm":
		return "audio/webm"
	case ".flac":
		return "audio/flac"
	case ".amr":
		return "audio/amr"
	}
	return ""
}

// transcribeAudio downloads up to MaxAudioPerMessage audio attachments and
// returns their "[語音轉錄] ..." blocks. It is a no-op without a transcriber,
// and failures never block the message.
func (a *DiscordAdapter) transcribeAudio(ctx context.Context, atts []discord.Attachment) []string {
	a.mu.Lock()
	transcriber := a.transcriber
	a.mu.Unlock()
	if transcriber == nil {
		return nil
	}
	var notes []string
	for i := range atts {
		if len(notes) >= MaxAudioPerMessage {
			break
		}
		mimeType := audioAttachmentMIME(&atts[i])
		if mimeType == "" {
			continue
		}
		data, err := a.downloadAttachment(ctx, &atts[i], MaxAudioBytesPerFile)
		if err != nil {
			continue
		}
		note := TranscribeAudioNote(ctx, transcriber, AudioAttachment{
			MIMEType: mimeType,
			Data:     data,
			Filename: strings.TrimSpace(atts[i].Filename),
		}, nil)
		if note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

// RequestApproval sends an approval prompt with native buttons and waits for a
// click. Text replies ("approve <id>") also resolve it via the broker.
func (a *DiscordAdapter) RequestApproval(ctx context.Context, target Target, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	broker := a.broker
	if broker == nil {
		return tools.DecisionDeny, errors.New("discord: no approval broker")
	}
	scope := ApprovalScope{Platform: a.Name(), ChatID: target.ChatID, UserID: target.UserID}
	if scope.UserID == "" {
		// Fail closed: an approval nobody can be verified to answer must not
		// fall back to "anyone in the channel".
		if a.logger != nil {
			a.logger.Warn("discord: refusing approval without a requester identity", "chat", target.ChatID)
		}
		return tools.DecisionDeny, errors.New("discord: approval target has no requester identity")
	}
	client := a.client()
	if client == nil {
		return tools.DecisionDeny, errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return tools.DecisionDeny, err
	}
	shortID, ch, cancel := broker.Register(scope)
	defer cancel()

	if _, err := client.Rest.CreateMessage(channelID, approvalMessage(req, shortID), rest.WithCtx(nonNilCtx(ctx))); err != nil {
		return tools.DecisionDeny, fmt.Errorf("discord: send approval prompt: %w", err)
	}
	return broker.Wait(ctx, shortID, ch)
}

// client returns the live disgo client, if any.
func (a *DiscordAdapter) client() *bot.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dc
}

// approvalMessage builds the approval prompt with its interactive button row.
func approvalMessage(req tools.ApprovalRequest, shortID string) discord.MessageCreate {
	return newAgentMessage(formatApprovalPrompt(req, shortID, false)).
		AddActionRow(approvalButtons(shortID)...)
}

// approvalButtons builds the interactive approval row.
func approvalButtons(shortID string) []discord.InteractiveComponent {
	customID := func(action string) string {
		return approvalCustomIDPrefix + shortID + ":" + action
	}
	return []discord.InteractiveComponent{
		discord.NewSuccessButton("Approve Once", customID(approvalActionOnce)),
		discord.NewPrimaryButton("Allow Session", customID(approvalActionSession)),
		discord.NewSecondaryButton("Always Approve", customID(approvalActionAlways)),
		discord.NewDangerButton("Deny", customID(approvalActionDeny)),
	}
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
	case approvalActionAlways:
		return tools.DecisionAllowAlways, true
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
	case tools.DecisionAllowAlways:
		return "approval mode set to yolo — future commands run without asking."
	default:
		return "denied."
	}
}

// displayName renders a user's name for prompts.
func displayName(u discord.User) string {
	if name := strings.TrimSpace(u.EffectiveName()); name != "" {
		return name
	}
	return strings.TrimSpace(u.Username)
}
