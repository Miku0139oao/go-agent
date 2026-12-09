package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/stt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// WhatsAppDialect is the database/sql driver name registered by the pure-Go
// modernc.org/sqlite package.
const WhatsAppDialect = "sqlite"

// whatsappChunkRunes bounds one WhatsApp text message.
const whatsappChunkRunes = 4000

// sentIDCacheSize bounds the recently-sent message IDs remembered for
// self-echo suppression.
const sentIDCacheSize = 512

// WhatsAppDSN builds the modernc.org/sqlite DSN for dbPath. Parent directories
// are created by openWhatsAppStore, not here.
func WhatsAppDSN(dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		dbPath = "whatsapp.db"
	}
	const pragmas = "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	if strings.HasPrefix(dbPath, "file:") {
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + pragmas
		}
		return dbPath + "?" + pragmas
	}
	dbPath = filepath.ToSlash(dbPath)
	return "file:" + dbPath + "?" + pragmas
}

// openWhatsAppStore opens the SQLite session store and upgrades it. A path
// without a scheme gets its parent directory created.
func openWhatsAppStore(ctx context.Context, dbPath string, log waLog.Logger) (*sqlstore.Container, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dbPath = strings.TrimSpace(dbPath)
	if dbPath != "" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("whatsapp: create %s: %w", dir, err)
			}
		}
	}
	container, err := sqlstore.New(ctx, WhatsAppDialect, WhatsAppDSN(dbPath), log)
	if err != nil {
		return nil, fmt.Errorf("whatsapp: open session store %q: %w", dbPath, err)
	}
	return container, nil
}

// whatsappDebugLogger returns waLog.Noop unless GO_AGENT_WHATSAPP_DEBUG is
// set, in which case whatsmeow's own DEBUG stream goes to stdout. Connection
// failures (a server logout, a rejected session) are otherwise invisible.
func whatsappDebugLogger() waLog.Logger {
	if strings.TrimSpace(os.Getenv("GO_AGENT_WHATSAPP_DEBUG")) != "" {
		return waLog.Stdout("wa", "DEBUG", true)
	}
	return waLog.Noop
}

// LoginWhatsAppQR pairs a new device via the terminal. It opens the session
// store at dbPath, prints the pairing QR code through qrterminal to out, and
// keeps offering fresh codes — reconnecting when WhatsApp expires the current
// batch — until the phone scans one or ctx is cancelled. When the database
// already holds a paired device it prints the connected JID and returns
// immediately.
func LoginWhatsAppQR(ctx context.Context, dbPath string, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if out == nil {
		out = os.Stdout
	}
	// A pinned version from a previous 405 recovery applies to logins too.
	logger := whatsappDebugLogger()
	ApplyWhatsAppVersionOverride(dbPath, logger)
	container, err := openWhatsAppStore(ctx, dbPath, logger)
	if err != nil {
		return err
	}
	defer func() { _ = container.Close() }()

	fmt.Fprintln(out, "Scan with WhatsApp > Linked devices > Link a device:")
	for attempt := 1; ; attempt++ {
		device, err := container.GetFirstDevice(ctx)
		if err != nil {
			return fmt.Errorf("whatsapp: load device: %w", err)
		}
		if device.ID != nil && !device.ID.IsEmpty() {
			fmt.Fprintf(out, "WhatsApp already paired as %s\n", device.ID.String())
			return nil
		}
		if attempt > 1 {
			fmt.Fprintln(out, "Previous QR codes expired; requesting a new one...")
		}
		result, err := whatsAppQRRound(ctx, dbPath, device, logger, out)
		if err != nil {
			return err
		}
		if result == qrRoundPaired {
			return nil
		}
		// Brief pause so a server that keeps dropping the socket does not turn
		// the login into a hot reconnect loop.
		select {
		case <-ctx.Done():
			return fmt.Errorf("whatsapp: QR login: %w", ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// qrRoundResult reports how one QR session ended.
type qrRoundResult int

const (
	// qrRoundRetry means the codes expired or the socket dropped before a
	// scan; a fresh QR session should be requested.
	qrRoundRetry qrRoundResult = iota
	// qrRoundPaired means the phone completed pairing and the session came
	// online.
	qrRoundPaired
)

// whatsappConnectedWait bounds the wait for events.Connected after the phone
// accepts the code; a variable so tests can shorten it.
var whatsappConnectedWait = 30 * time.Second

// whatsAppQRRound runs one QR session: connect, print codes until one is
// scanned, and report whether pairing finished, fresh codes should be
// requested, or the login should fail (405, pairing errors).
func whatsAppQRRound(ctx context.Context, dbPath string, device *waStore.Device, logger waLog.Logger, out io.Writer) (qrRoundResult, error) {
	client := whatsmeow.NewClient(device, logger)
	// Surface a 405 rejection immediately instead of waiting for the QR timeout.
	outdated := make(chan struct{}, 1)
	// PairSuccess only means the phone accepted the code; the session is not
	// registered server-side until the post-pair handshake completes
	// (events.Connected). Disconnecting at PairSuccess leaves a half-linked
	// device that the server removes shortly after it starts being used.
	connected := make(chan struct{}, 1)
	client.AddEventHandler(func(evt any) {
		switch evt.(type) {
		case *events.ClientOutdated:
			select {
			case outdated <- struct{}{}:
			default:
			}
		case *events.Connected:
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	// GetQRChannel must be subscribed before Connect.
	qrChan, err := client.GetQRChannel(ctx)
	if err != nil {
		return qrRoundRetry, fmt.Errorf("whatsapp: subscribe QR channel: %w", err)
	}
	if err := client.Connect(); err != nil {
		if isWhatsAppClientOutdatedError(err) {
			if verr := refreshWhatsAppVersion(ctx, dbPath); verr == nil {
				err = client.Connect()
			}
		}
		if err != nil {
			return qrRoundRetry, fmt.Errorf("whatsapp: connect: %w", err)
		}
	}
	defer client.Disconnect()

	return consumeWhatsAppQR(ctx, qrChan, outdated, connected, out)
}

// consumeWhatsAppQR drives one QR channel until pairing succeeds, the channel
// ends, or a terminal error arrives. A closed channel or a "timeout" event
// means the server dropped the socket or the code batch ran out; the caller
// requests a new batch instead of exiting.
func consumeWhatsAppQR(ctx context.Context, qrChan <-chan whatsmeow.QRChannelItem, outdated, connected <-chan struct{}, out io.Writer) (qrRoundResult, error) {
	for {
		select {
		case <-ctx.Done():
			return qrRoundRetry, fmt.Errorf("whatsapp: QR login: %w", ctx.Err())
		case <-outdated:
			return qrRoundRetry, errors.New(whatsAppOutdatedLoginHint)
		case item, ok := <-qrChan:
			if !ok {
				return qrRoundRetry, nil
			}
			switch {
			case item == whatsmeow.QRChannelClientOutdated:
				return qrRoundRetry, errors.New(whatsAppOutdatedLoginHint)
			case item == whatsmeow.QRChannelErrUnexpectedEvent:
				// Pairing may have completed before the channel was ready; the
				// caller reloads the device and reports the outcome.
				return qrRoundRetry, nil
			case item == whatsmeow.QRChannelScannedWithoutMultidevice:
				return qrRoundRetry, errors.New("whatsapp: the phone scanned the code but linked devices are not enabled on it; enable multi-device in WhatsApp and try again")
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, out)
				if item.Timeout > 0 {
					fmt.Fprintf(out, "Code expires in %s\n", item.Timeout.Round(time.Second))
				}
			case "success":
				fmt.Fprintln(out, "WhatsApp pairing accepted; waiting for the session to come online...")
				select {
				case <-connected:
				case <-time.After(whatsappConnectedWait):
					return qrRoundRetry, errors.New("whatsapp: pairing accepted but the session did not come online; run the login again")
				case <-ctx.Done():
					return qrRoundRetry, fmt.Errorf("whatsapp: QR login: %w", ctx.Err())
				}
				fmt.Fprintln(out, "WhatsApp pairing complete.")
				return qrRoundPaired, nil
			case whatsmeow.QRChannelEventError:
				return qrRoundRetry, fmt.Errorf("whatsapp: pairing failed: %w", item.Error)
			case "timeout":
				return qrRoundRetry, nil
			default:
				// Passkey events and future informational events: keep waiting.
			}
		}
	}
}

// WhatsAppAdapter is the WhatsApp Multi-Device gateway adapter. It enforces a
// deny-by-default allowlist and never re-processes its own outbound replies.
type WhatsAppAdapter struct {
	cfg     config.WhatsAppConfig
	dbPath  string
	broker  *ApprovalBroker
	allowed []allowedJID
	logger  waLog.Logger

	mu          sync.Mutex
	client      *whatsmeow.Client
	ownJID      types.JID
	ownLID      types.JID
	onMessage   func(context.Context, IncomingMessage)
	stop        *stopSignal
	stopRun     context.CancelFunc
	started     bool
	transcriber stt.Transcriber
	// versionRecovery guards the single 405 auto-update attempt per Start.
	versionRecovery atomic.Bool
	// audioDownload overrides client.Download for tests.
	audioDownload func(ctx context.Context, msg *waE2E.AudioMessage) ([]byte, error)
	// documentDownload overrides client.DownloadToFile for tests.
	documentDownload whatsAppFileDownloader
	// lidAliases overrides client.Store.LIDs for tests.
	lidAliases lidAliasStore
	// contactDisplayName overrides the device contact-store lookup quoted
	// authors are resolved through, for tests. It returns the saved
	// (address-book) name and the remote (push) name.
	contactDisplayName func(ctx context.Context, jid types.JID) (saved, remote string)

	sentMu   sync.Mutex
	sentIDs  map[string]struct{}
	sentQ    []string
	sentPos  int
	lastSent map[string]string // chat JID -> newest message ID the bot sent

	// promptMu guards promptRefs: the message ID of a sent approval prompt
	// mapped to the pending approval it belongs to, so an emoji reaction on
	// that message can answer it (WhatsApp cannot render buttons).
	promptMu   sync.Mutex
	promptRefs map[string]approvalPromptRef

	// quoteMu guards quotes: a bounded FIFO of recent inbound messages, kept
	// so an outbound reply can embed the quoted message content WhatsApp
	// renders its quote preview from.
	quoteMu sync.Mutex
	quotes  map[string]cachedQuote
	quoteQ  []string
	quoteAt int
}

// cachedQuote is one inbound message remembered for outbound quoting.
type cachedQuote struct {
	chat    types.JID
	sender  types.JID
	message *waE2E.Message
}

// maxCachedQuotes bounds the inbound-message quote cache.
const maxCachedQuotes = 24

// rememberQuote stores one inbound message for later quoting.
func (a *WhatsAppAdapter) rememberQuote(id string, info types.MessageInfo, msg *waE2E.Message) {
	if id == "" || msg == nil {
		return
	}
	a.quoteMu.Lock()
	defer a.quoteMu.Unlock()
	if a.quotes == nil {
		a.quotes = make(map[string]cachedQuote)
		a.quoteQ = make([]string, maxCachedQuotes)
	}
	if _, exists := a.quotes[id]; exists {
		return
	}
	if old := a.quoteQ[a.quoteAt]; old != "" {
		delete(a.quotes, old)
	}
	a.quoteQ[a.quoteAt] = id
	a.quoteAt = (a.quoteAt + 1) % maxCachedQuotes
	a.quotes[id] = cachedQuote{chat: info.Chat, sender: info.Sender, message: msg}
}

// quoteFor returns the remembered inbound message with that ID, when it is
// still cached and belongs to chat.
func (a *WhatsAppAdapter) quoteFor(chat types.JID, id string) (cachedQuote, bool) {
	a.quoteMu.Lock()
	defer a.quoteMu.Unlock()
	quote, ok := a.quotes[id]
	if !ok || !sameJID(quote.chat, chat) {
		return cachedQuote{}, false
	}
	return quote, true
}

// approvalPromptRef ties a sent approval prompt message to its pending
// approval.
type approvalPromptRef struct {
	scope   ApprovalScope
	shortID string
}

// setPromptRef records the approval prompt message ID.
func (a *WhatsAppAdapter) setPromptRef(msgID string, ref approvalPromptRef) {
	if msgID == "" {
		return
	}
	a.promptMu.Lock()
	defer a.promptMu.Unlock()
	if a.promptRefs == nil {
		a.promptRefs = make(map[string]approvalPromptRef)
	}
	a.promptRefs[msgID] = ref
}

// promptRef looks up the approval a prompt message ID belongs to.
func (a *WhatsAppAdapter) promptRef(msgID string) (approvalPromptRef, bool) {
	a.promptMu.Lock()
	defer a.promptMu.Unlock()
	ref, ok := a.promptRefs[msgID]
	return ref, ok
}

// deletePromptRef drops the mapping once the approval is settled.
func (a *WhatsAppAdapter) deletePromptRef(msgID string) {
	a.promptMu.Lock()
	defer a.promptMu.Unlock()
	delete(a.promptRefs, msgID)
}

// whatsAppReactionDecision maps a reaction emoji to an approval decision.
// Variation selectors (U+FE0F) are stripped so both emoji presentations
// (e.g. ✔ and ✔️) match.
func whatsAppReactionDecision(text string) (tools.ApprovalDecision, bool) {
	normalized := strings.TrimSpace(strings.ReplaceAll(text, "️", ""))
	switch normalized {
	case "✅", "✔", "☑", "👍":
		return tools.DecisionAllowOnce, true
	case "❌", "✖", "🚫", "👎":
		return tools.DecisionDeny, true
	}
	return "", false
}

// handleApprovalReaction resolves a pending approval when its requester reacts
// to the prompt message: ✅/👍 approve once, ❌/👎 deny. Only the requester's
// reaction counts; the broker enforces the actor match. Reactions on anything
// else, removals and unrelated emoji are ignored silently.
func (a *WhatsAppAdapter) handleApprovalReaction(ctx context.Context, info types.MessageInfo, reaction *waE2E.ReactionMessage, alt, ownJID types.JID) {
	broker := a.broker
	if broker == nil {
		return
	}
	targetID := reaction.GetKey().GetID()
	if targetID == "" {
		return
	}
	ref, ok := a.promptRef(targetID)
	if !ok {
		return
	}
	decision, ok := whatsAppReactionDecision(reaction.GetText())
	if !ok {
		return
	}
	userID := a.targetUserID(info.Sender, alt, ownJID, info.IsFromMe)
	actor := ApprovalScope{Platform: a.Name(), ChatID: info.Chat.String(), UserID: userID}
	matched, err := broker.Resolve(ref.shortID, actor, decision)
	if err != nil || !matched {
		return
	}
	a.deletePromptRef(targetID)
	target := Target{Platform: a.Name(), ChatID: info.Chat.String(), UserID: userID}
	_ = a.SendText(ctx, target, approvalDecisionReply(decision))
}

// allowedJID is one parsed entry of WhatsAppConfig.AllowedJIDs.
type allowedJID struct {
	user   string
	server string
}

// NewWhatsAppAdapter creates the adapter. It does not connect; Start does.
func NewWhatsAppAdapter(cfg config.WhatsAppConfig, dbPath string) *WhatsAppAdapter {
	return &WhatsAppAdapter{
		cfg:      cfg,
		dbPath:   strings.TrimSpace(dbPath),
		broker:   NewApprovalBroker(DefaultApprovalTimeout),
		allowed:  parseAllowedJIDs(cfg.AllowedJIDs),
		logger:   waLog.Noop,
		sentIDs:  make(map[string]struct{}, sentIDCacheSize),
		sentQ:    make([]string, 0, sentIDCacheSize),
		lastSent: make(map[string]string, 4),
	}
}

// SetApprovalBroker replaces the broker RequestApproval uses, so a router can
// share one broker with the terminal command guard.
func (a *WhatsAppAdapter) SetApprovalBroker(b *ApprovalBroker) {
	if b != nil {
		a.broker = b
	}
}

// SetTranscriber enables voice-message transcription. A nil transcriber leaves
// audio messages ignored.
func (a *WhatsAppAdapter) SetTranscriber(t stt.Transcriber) {
	a.mu.Lock()
	a.transcriber = t
	a.mu.Unlock()
}

// Broker exposes the approval broker.
func (a *WhatsAppAdapter) Broker() *ApprovalBroker { return a.broker }

// OwnJID reports the paired account JID, or an empty JID before Start.
func (a *WhatsAppAdapter) OwnJID() types.JID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ownJID
}

// Name implements Adapter.
func (a *WhatsAppAdapter) Name() string { return "whatsapp" }

// Start connects, dispatches authorized messages, and blocks until Stop is
// called or ctx is cancelled.
func (a *WhatsAppAdapter) Start(ctx context.Context, onMessage func(context.Context, IncomingMessage)) error {
	if onMessage == nil {
		return errNilFunc("whatsapp")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// A version pinned by a previous 405 recovery (or by the operator) is
	// process-wide and must be installed before the client is created.
	logger := whatsappDebugLogger()
	ApplyWhatsAppVersionOverride(a.dbPath, logger)

	container, err := openWhatsAppStore(ctx, a.dbPath, logger)
	if err != nil {
		return err
	}
	defer func() { _ = container.Close() }()

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("whatsapp: load device: %w", err)
	}
	if device.ID == nil || device.ID.IsEmpty() {
		return errors.New("whatsapp: not paired; run LoginWhatsAppQR first")
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		cancelRun()
		return errors.New("whatsapp: already started")
	}
	client := whatsmeow.NewClient(device, logger)
	client.EnableAutoReconnect = true
	client.AutoTrustIdentity = true
	stop := newStopSignal()
	a.versionRecovery.Store(false)
	a.client = client
	a.ownJID = *device.ID
	a.ownLID = device.GetLID()
	a.stop = stop
	a.stopRun = cancelRun
	a.started = true
	a.onMessage = onMessage
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.started = false
		a.client = nil
		a.onMessage = nil
		a.stop = nil
		a.stopRun = nil
		a.mu.Unlock()
		cancelRun()
		client.Disconnect()
	}()

	client.AddEventHandler(func(evt any) { a.handleEvent(runCtx, evt) })

	if err := client.Connect(); err != nil {
		if isWhatsAppClientOutdatedError(err) && a.updateWhatsAppVersion(runCtx) {
			err = client.Connect()
		}
		if err != nil {
			return fmt.Errorf("whatsapp: connect: %w", err)
		}
	}
	// whatsmeow may only learn (or replace) the account LID during connect;
	// refresh the pre-connect snapshot so LID self-chat works on sessions
	// paired by older builds.
	a.refreshOwnIdentity()
	// Announce availability so contacts see the configured pushname.
	_ = client.SendPresence(runCtx, types.PresenceAvailable)

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-runCtx.Done():
		return nil
	case <-stop.done():
		return nil
	}
}

// Stop disconnects and releases Start. It is safe to call more than once.
func (a *WhatsAppAdapter) Stop(ctx context.Context) error {
	a.mu.Lock()
	client := a.client
	stop := a.stop
	cancelRun := a.stopRun
	a.mu.Unlock()

	if cancelRun != nil {
		cancelRun()
	}
	if client != nil {
		client.Disconnect()
	}
	stop.close()
	return nil
}

// handleEvent dispatches the whatsmeow events the adapter cares about.
func (a *WhatsAppAdapter) handleEvent(ctx context.Context, evt any) {
	switch v := evt.(type) {
	case *events.Message:
		a.handleMessage(ctx, v)
	case *events.Connected:
		// Connectivity (re)established: pick up the account identity
		// whatsmeow updated during the handshake.
		a.refreshOwnIdentity()
	case *events.ClientOutdated:
		// The server rejected this client version (405). whatsmeow disables
		// its own reconnect for this case, so recover explicitly.
		go a.recoverOutdatedClient(ctx)
	case *events.LoggedOut:
		// The device was unlinked from the phone: let Start return. Log the
		// server's reason so a surprise logout is diagnosable.
		log.Printf("whatsapp: logged out by server: %s", v.Reason)
		a.mu.Lock()
		stop := a.stop
		a.mu.Unlock()
		stop.close()
	}
}

// refreshOwnIdentity re-reads the account identity whatsmeow maintains on the
// device store. The account LID is only known after a successful connect: a
// session paired by an older build starts without one, and the server can
// invalidate a stored LID that does not match (whatsmeow then clears it). The
// pre-connect snapshot in Start would otherwise stay empty or stale for the
// whole run, silently rejecting self-chat messages addressed to the account's
// own LID.
func (a *WhatsAppAdapter) refreshOwnIdentity() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client == nil || a.client.Store == nil {
		return
	}
	if jid := a.client.Store.GetJID(); !jid.IsEmpty() {
		a.ownJID = jid
	}
	a.ownLID = a.client.Store.GetLID()
}

// handleMessage applies the echo filter and allowlist, then dispatches.
func (a *WhatsAppAdapter) handleMessage(ctx context.Context, evt *events.Message) {
	if evt == nil || evt.Message == nil {
		return
	}
	info := evt.Info
	msgID := string(info.ID)
	if msgID != "" && a.isSentID(msgID) {
		return // our own outbound reply echoing back into the self-chat
	}

	a.mu.Lock()
	ownJID := a.ownJID
	ownLID := a.ownLID
	cb := a.onMessage
	a.mu.Unlock()

	if !a.IsAllowed(ctx, info.Sender, info.SenderAlt, info.Chat, ownJID, ownLID, info.IsFromMe) {
		// Deny-by-default is silent on the wire; record the refused identity
		// so a missing reply can be traced to the allowlist.
		log.Printf("whatsapp: ignored message %s from %s (alt %q) in %s (from_me=%v)",
			msgID, info.Sender, info.SenderAlt.String(), info.Chat, info.IsFromMe)
		return
	}
	// SenderAlt is a stanza claim; it only stands in for the sender's
	// phone-number identity when the LID store records the same pair. (The
	// store is whatsmeow's, which also persists the stanza's own claim before
	// dispatch — see verifiedAlt for the trust model.)
	alt := a.verifiedAlt(ctx, info.Sender, info.SenderAlt)
	isSelfChat := info.IsFromMe && (sameJID(info.Chat, ownJID) || sameJID(info.Chat, ownLID))

	// An emoji reaction on one of our approval prompts answers it: WhatsApp
	// cannot render buttons, and on a phone long-press → react beats typing
	// a verb and a six-character id.
	if reaction := evt.Message.GetReactionMessage(); reaction != nil {
		a.handleApprovalReaction(ctx, info, reaction, alt, ownJID)
		return
	}
	// Keep the raw message briefly so an outbound quote can embed the exact
	// content the reply references (WhatsApp renders the preview from it).
	// RawMessage, not Message: whatsmeow unwrapped view-once/spoiler
	// envelopes out of Message, and re-sharing their inner content through a
	// quote would defeat the one-time/spoiler protection.
	rawQuote := evt.RawMessage
	if rawQuote == nil {
		rawQuote = evt.Message
	}
	a.rememberQuote(msgID, info, rawQuote)

	text := extractWhatsAppText(evt.Message)
	caption, mimeType, imageEligible := eligibleWhatsAppImage(evt.Message)
	if strings.TrimSpace(text) == "" {
		// The caption is the message text even when the image itself is
		// rejected (unsupported type, too large): dropping both silently
		// loses what the sender wrote.
		text = caption
	}
	var images []ImageAttachment
	if imageEligible {
		images = a.downloadWhatsAppImage(ctx, evt.Message.GetImageMessage(), mimeType)
	}
	if sticker := evt.Message.GetStickerMessage(); sticker != nil {
		// A sticker carries no text of its own; without the note the message
		// would be dropped as non-text. Its declared emojis (or the
		// accessibility label AI stickers carry) give the model something to
		// read. Static webp stickers ride along as images; animated ones
		// cannot be decoded by the model APIs here.
		label := strings.Join(strings.Fields(sticker.GetEmojis()), " ")
		if label == "" {
			label = strings.Join(strings.Fields(sticker.GetAccessibilityLabel()), " ")
		}
		if r := []rune(label); len(r) > 80 {
			label = string(r[:80]) + "…"
		}
		kind := "sticker"
		if sticker.GetIsAnimated() {
			kind = "animated sticker"
		}
		note := "[" + kind + "]"
		if label != "" {
			note = "[" + kind + ": " + label + "]"
		}
		if strings.TrimSpace(text) == "" {
			text = note
		} else {
			text = strings.TrimSpace(text) + "\n\n" + note
		}
		if stickerMIME, ok := eligibleWhatsAppSticker(sticker); ok {
			images = append(images, a.downloadWhatsAppSticker(ctx, sticker, stickerMIME)...)
		}
	}
	if audioMIME, ok := eligibleWhatsAppAudio(evt.Message); ok {
		if note := a.transcribeWhatsAppAudio(ctx, evt.Message.GetAudioMessage(), audioMIME); note != "" {
			if strings.TrimSpace(text) == "" {
				text = note
			} else {
				text = strings.TrimSpace(text) + "\n\n" + note
			}
		}
	}
	if kindText, kindImages := a.whatsAppKindContent(ctx, evt.Message); kindText != "" || len(kindImages) > 0 {
		if kindText != "" {
			if strings.TrimSpace(text) == "" {
				text = kindText
			} else {
				text = strings.TrimSpace(text) + "\n\n" + kindText
			}
		}
		images = append(images, kindImages...)
	}
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		log.Printf("whatsapp: ignored non-text message %s from %s in %s", msgID, info.Sender, info.Chat)
		return
	}
	if cb == nil {
		return
	}

	userID := a.targetUserID(info.Sender, alt, ownJID, info.IsFromMe)
	target := Target{Platform: "whatsapp", ChatID: info.Chat.String(), UserID: userID, DisplayName: info.PushName}

	// For messages the account sent itself the recipient is the chat, so a
	// verified RecipientAlt is one more alias of the chat identity.
	var chatAlias types.JID
	if info.IsFromMe {
		chatAlias = a.verifiedAlt(ctx, info.Chat, info.RecipientAlt)
	}

	if broker := a.broker; broker != nil {
		scope := ApprovalScope{Platform: a.Name(), ChatID: target.ChatID, UserID: userID}
		if handled, reply := broker.TryParseTextReply(text, scope); handled {
			if strings.TrimSpace(reply) != "" {
				_ = a.SendText(ctx, target, reply)
			}
			return
		}
	}

	log.Printf("whatsapp: message %s from %s in %s", msgID, info.Sender, info.Chat)
	timestamp := info.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	// Quote-reply context: the router frames the quoted message into the turn
	// (author, body, "[my reply]") so "what about this?" has a referent even
	// in a fresh session. Built after the approval check above, so a quoted
	// "approve" still resolves instead of starting a turn.
	quoted := a.whatsAppQuotedMessage(ctx, evt.Message, ownJID, ownLID)
	cb(ctx, IncomingMessage{
		ID:             msgID,
		Target:         target,
		ParticipantJID: info.Sender.ToNonAD().String(),
		Text:           text,
		IsDM:           !info.IsGroup,
		IsSelfChat:     isSelfChat,
		IsMentioned:    whatsAppMentioned(evt.Message, text, ownJID, ownLID),
		Timestamp:      timestamp,
		Images:         images,
		Quoted:         quoted,
		RouteChatIDs:   a.routeCandidates(ctx, info.Chat, chatAlias),
		RouteUserIDs:   a.routeCandidates(ctx, info.Sender, alt),
	})
}

// whatsAppMentioned reports whether the message @mentions the account, either
// through the message's mention metadata or directly in its text. Both the
// account's phone-number and LID identities count.
func whatsAppMentioned(msg *waE2E.Message, text string, ownPN, ownLID types.JID) bool {
	users := make([]string, 0, 2)
	if ownPN.User != "" {
		users = append(users, ownPN.User)
	}
	if ownLID.User != "" && ownLID.User != ownPN.User {
		users = append(users, ownLID.User)
	}
	if len(users) == 0 {
		return false
	}
	// Mention metadata rides on the context info of whatever message kind
	// carries the caption — an image or document caption mentions the account
	// exactly like plain text does.
	if ci := whatsAppContextInfo(msg); ci != nil {
		for _, raw := range ci.GetMentionedJID() {
			jid, ok := normalizeWhatsAppJID(raw)
			if !ok {
				continue
			}
			for _, user := range users {
				if jid.User == user {
					return true
				}
			}
		}
	}
	for _, user := range users {
		if strings.Contains(text, "@"+user) {
			return true
		}
	}
	return false
}

// targetUserID is the stable identity approvals and routes are scoped to. It
// is always a full JID string, canonicalized to the phone-number (PN)
// namespace when the store can prove the mapping, so the same person keeps
// one identity whichever addressing mode their message used. Self-chat
// messages are attributed to the account's own PN.
func (a *WhatsAppAdapter) targetUserID(sender, verifiedAlt, ownPN types.JID, isFromMe bool) string {
	if isFromMe && ownPN.User != "" {
		return ownPN.ToNonAD().String()
	}
	sender = sender.ToNonAD()
	if isPhoneJID(sender) {
		return sender.String()
	}
	if alt := verifiedAlt.ToNonAD(); isPhoneJID(alt) {
		return alt.String()
	}
	if sender.User == "" {
		return ""
	}
	return sender.String()
}

// IsAllowed applies the deny-by-default allowlist:
//
//   - messages from other people require a matching AllowedPhones entry
//     (digits only, punctuation-insensitive, phone-number JIDs only — LID
//     numbers are never compared with phone numbers) or an AllowedJIDs entry
//     matching the user and server of any candidate address;
//   - the sender's alternate address (SenderAlt) is a candidate only when the
//     LID store confirms the LID↔PN mapping; an unverified claim never grants
//     access;
//   - messages the account sent itself are allowed only when AllowSelfChat is
//     on and the chat is one of the account's own JIDs (PN or LID), so the
//     bot never reacts to messages it sends to other people;
//   - status broadcasts and newsletters are always refused, by sender or chat.
//
// Device suffixes (:N) never affect the comparison.
func (a *WhatsAppAdapter) IsAllowed(ctx context.Context, sender, senderAlt, chat, ownPN, ownLID types.JID, isFromMe bool) bool {
	if a == nil {
		return false
	}
	if isFromMe {
		if !a.cfg.AllowSelfChat {
			return false
		}
		return sameJID(chat, ownPN) || sameJID(chat, ownLID)
	}
	if isBlockedServer(sender.Server) || isBlockedServer(chat.Server) {
		return false
	}
	candidates := []types.JID{sender.ToNonAD()}
	if alt := a.verifiedAlt(ctx, sender, senderAlt); alt.User != "" {
		candidates = append(candidates, alt)
	}
	for _, cand := range candidates {
		if cand.User == "" || isBlockedServer(cand.Server) {
			continue
		}
		if isPhoneJID(cand) && containsNormalizedPhone(a.cfg.AllowedPhones, cand.User) {
			return true
		}
		for _, j := range a.allowed {
			if !strings.EqualFold(j.user, cand.User) {
				continue
			}
			if j.server == "" || strings.EqualFold(j.server, cand.Server) {
				return true
			}
		}
	}
	return false
}

// isSentID reports whether id was recorded by SendText.
func (a *WhatsAppAdapter) isSentID(id string) bool {
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	_, ok := a.sentIDs[id]
	return ok
}

// recordSentID remembers a message we sent, so the self-chat echo is
// dropped; evicts the oldest once the cache is full.
func (a *WhatsAppAdapter) recordSentID(id string) {
	if id == "" {
		return
	}
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	if _, exists := a.sentIDs[id]; exists {
		return
	}
	if len(a.sentQ) < sentIDCacheSize {
		a.sentQ = append(a.sentQ, id)
	} else {
		delete(a.sentIDs, a.sentQ[a.sentPos])
		a.sentQ[a.sentPos] = id
		a.sentPos = (a.sentPos + 1) % sentIDCacheSize
	}
	a.sentIDs[id] = struct{}{}
}

// recordLastSent notes the newest message the chat actually received from the
// bot after a successful send; edit and revoke default to it. It must only be
// called once the send succeeded — a failed send never reached the chat.
func (a *WhatsAppAdapter) recordLastSent(chat types.JID, id string) {
	if id == "" || chat.IsEmpty() {
		return
	}
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	if a.lastSent == nil {
		a.lastSent = make(map[string]string, 4)
	}
	a.lastSent[chat.ToNonAD().String()] = id
}

// lastSentMessage returns the newest message the bot sent to chat.
func (a *WhatsAppAdapter) lastSentMessage(chat types.JID) (string, bool) {
	a.sentMu.Lock()
	defer a.sentMu.Unlock()
	id := a.lastSent[chat.ToNonAD().String()]
	return id, id != ""
}

// WhatsAppLastSentMessage implements WhatsAppManager: the newest message the
// bot sent to the chat, so edit and revoke can default to the bot's own
// message.
func (a *WhatsAppAdapter) WhatsAppLastSentMessage(chatJID string) (string, bool) {
	chat, err := parseChatJID(chatJID)
	if err != nil {
		return "", false
	}
	return a.lastSentMessage(chat)
}

// SendText chunks text and sends each part, remembering returned message IDs
// so the self-chat echo is dropped.
func (a *WhatsAppAdapter) SendText(ctx context.Context, target Target, text string) error {
	_, err := a.sendTextReturnID(ctx, target, text)
	return err
}

// sendTextReturnID sends text like SendText and returns the message ID of the
// last message sent (empty when nothing was sent). Approval prompts use it to
// remember which message a reaction must target.
func (a *WhatsAppAdapter) sendTextReturnID(ctx context.Context, target Target, text string) (string, error) {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return "", errors.New("whatsapp: not started")
	}
	jid, err := parseChatJID(target.ChatID)
	if err != nil {
		return "", fmt.Errorf("whatsapp: %w", err)
	}
	last := ""
	for _, chunk := range ChunkText(text, whatsappChunkRunes) {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		// Pre-generate and record the message ID before sending so a fast
		// self-chat echo arriving concurrently cannot race ahead of recordSentID.
		msgID := client.GenerateMessageID()
		a.recordSentID(string(msgID))
		resp, err := client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(chunk)}, whatsmeow.SendRequestExtra{ID: msgID})
		if err != nil {
			return last, fmt.Errorf("whatsapp: send to %s: %w", jid.String(), err)
		}
		last = string(msgID)
		if resp.ID != "" {
			last = string(resp.ID)
			if resp.ID != msgID {
				a.recordSentID(string(resp.ID))
			}
		}
		a.recordLastSent(jid, last)
	}
	return last, nil
}

// SendTextWithOptions implements OptionsTextAdapter: text with a quoted reply
// and/or WhatsApp mention metadata. Decorated messages are sent as one
// ExtendedTextMessage (a reply quote and mentions cannot be split across
// chunks); plain text keeps the usual chunking through SendText.
func (a *WhatsAppAdapter) SendTextWithOptions(ctx context.Context, target Target, text string, opts TextOptions) error {
	if len(opts.Mentions) == 0 && strings.TrimSpace(opts.ReplyTo) == "" {
		return a.SendText(ctx, target, text)
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return errors.New("whatsapp: not started")
	}
	jid, err := parseChatJID(target.ChatID)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	if utf8.RuneCountInString(text) > whatsappChunkRunes {
		return fmt.Errorf("whatsapp: a message with reply or mention metadata must fit one WhatsApp message (%d characters)", whatsappChunkRunes)
	}
	contextInfo := &waE2E.ContextInfo{}
	if len(opts.Mentions) > 0 {
		mentions := make([]string, 0, len(opts.Mentions))
		for _, raw := range opts.Mentions {
			mention, err := parseUserJID("mention", raw)
			if err != nil {
				return fmt.Errorf("whatsapp: %w", err)
			}
			mentions = append(mentions, mention.String())
		}
		contextInfo.MentionedJID = mentions
	}
	if replyTo := strings.TrimSpace(opts.ReplyTo); replyTo != "" {
		contextInfo.StanzaID = proto.String(replyTo)
		// The quote is keyed by the replied message's author; without it the
		// client would attribute the quote to the sender's own message.
		if strings.TrimSpace(opts.ReplyAuthor) == "" {
			return errors.New("whatsapp: a quoted reply needs the replied message's author JID")
		}
		author, err := parseUserJID("reply author", opts.ReplyAuthor)
		if err != nil {
			return fmt.Errorf("whatsapp: %w", err)
		}
		contextInfo.Participant = proto.String(author.ToNonAD().String())
		// When the replied message is still in the quote cache, embed its
		// content: WhatsApp renders the quote preview from QuotedMessage, and
		// the cached sender is the authoritative participant.
		if quote, ok := a.quoteFor(jid, replyTo); ok {
			contextInfo.QuotedMessage = quote.message
			contextInfo.Participant = proto.String(quote.sender.ToNonAD().String())
		}
	}
	message := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(text),
		ContextInfo: contextInfo,
	}}
	// Pre-generate and record the message ID before sending so a fast
	// self-chat echo cannot race ahead of recordSentID.
	msgID := client.GenerateMessageID()
	a.recordSentID(string(msgID))
	resp, err := client.SendMessage(ctx, jid, message, whatsmeow.SendRequestExtra{ID: msgID})
	if err != nil {
		return fmt.Errorf("whatsapp: send to %s: %w", jid.String(), err)
	}
	sent := string(msgID)
	if resp.ID != "" {
		sent = string(resp.ID)
		if resp.ID != msgID {
			a.recordSentID(string(resp.ID))
		}
	}
	a.recordLastSent(jid, sent)
	return nil
}

// SendTyping reports the composing chat state, best effort.
func (a *WhatsAppAdapter) SendTyping(ctx context.Context, target Target) error {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return errors.New("whatsapp: not started")
	}
	jid, err := parseChatJID(target.ChatID)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	return client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
}

// WhatsApp outbound attachment limits.
const (
	// maxWhatsAppImageBytes is WhatsApp's image upload limit.
	maxWhatsAppImageBytes = 5 * 1024 * 1024
	// maxWhatsAppFileBytes is WhatsApp's document upload limit.
	maxWhatsAppFileBytes = 16 * 1024 * 1024
)

var (
	_ MediaAdapter      = (*WhatsAppAdapter)(nil)
	_ MediaLimitAdapter = (*WhatsAppAdapter)(nil)
)

// MaxMediaBytes implements MediaLimitAdapter.
func (a *WhatsAppAdapter) MaxMediaBytes(kind MediaKind) int64 {
	if kind == MediaKindImage {
		return maxWhatsAppImageBytes
	}
	return maxWhatsAppFileBytes
}

// SendMedia implements MediaAdapter: it uploads the file to WhatsApp's media
// servers and sends it as an image or document message, remembering the
// message IDs so the self-chat echo is dropped.
func (a *WhatsAppAdapter) SendMedia(ctx context.Context, target Target, media OutboundMedia) error {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return errors.New("whatsapp: not started")
	}
	jid, err := parseChatJID(target.ChatID)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	if media.Kind == MediaKindImage && len(media.Data) > maxWhatsAppImageBytes {
		return fmt.Errorf("whatsapp: image is %s, over the %s image limit; send it with as=file",
			humanBytes(int64(len(media.Data))), humanBytes(maxWhatsAppImageBytes))
	}

	appInfo := whatsmeow.MediaDocument
	if media.Kind == MediaKindImage {
		appInfo = whatsmeow.MediaImage
	}
	up, err := client.Upload(ctx, media.Data, appInfo)
	if err != nil {
		return fmt.Errorf("whatsapp: upload media: %w", err)
	}

	msg := buildWhatsAppMediaMessage(media, up)
	// Pre-generate and record the message ID before sending so a fast
	// self-chat echo cannot race ahead of recordSentID (see SendText).
	msgID := client.GenerateMessageID()
	a.recordSentID(string(msgID))
	sendResp, err := client.SendMessage(ctx, jid, msg, whatsmeow.SendRequestExtra{ID: msgID})
	if err != nil {
		return fmt.Errorf("whatsapp: send media to %s: %w", jid.String(), err)
	}
	sent := string(msgID)
	if sendResp.ID != "" {
		sent = string(sendResp.ID)
		if sendResp.ID != msgID {
			a.recordSentID(string(sendResp.ID))
		}
	}
	a.recordLastSent(jid, sent)
	return nil
}

// buildWhatsAppMediaMessage converts an upload response into the protobuf
// message sent to the chat.
func buildWhatsAppMediaMessage(media OutboundMedia, up whatsmeow.UploadResponse) *waE2E.Message {
	if media.Kind == MediaKindImage {
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileSHA256:    up.FileSHA256,
			FileEncSHA256: up.FileEncSHA256,
			FileLength:    proto.Uint64(up.FileLength),
			Mimetype:      proto.String(media.MIMEType),
			Caption:       optionalString(media.Caption),
		}}
	}
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileSHA256:    up.FileSHA256,
		FileEncSHA256: up.FileEncSHA256,
		FileLength:    proto.Uint64(up.FileLength),
		Mimetype:      proto.String(media.MIMEType),
		FileName:      proto.String(media.Filename),
		Title:         proto.String(media.Filename),
		Caption:       optionalString(media.Caption),
	}}
}

// RequestApproval sends an approval prompt and waits for a typed reply.
func (a *WhatsAppAdapter) RequestApproval(ctx context.Context, target Target, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	broker := a.broker
	if broker == nil {
		return tools.DecisionDeny, errors.New("whatsapp: no approval broker")
	}
	scope := ApprovalScope{Platform: a.Name(), ChatID: target.ChatID, UserID: target.UserID}
	if scope.UserID == "" || scope.ChatID == "" {
		// Fail closed: an approval nobody can be verified to answer must not
		// fall back to "anyone in the chat" or to the account itself.
		a.warnf("whatsapp: refusing approval for chat %q: the request has no requester identity", target.ChatID)
		return tools.DecisionDeny, errors.New("whatsapp: approval target has no requester identity")
	}
	shortID, ch, cancel := broker.Register(scope)
	defer cancel()

	promptID, err := a.sendTextReturnID(ctx, target, formatApprovalPrompt(req, shortID, true))
	if err != nil {
		return tools.DecisionDeny, err
	}
	a.setPromptRef(promptID, approvalPromptRef{scope: scope, shortID: shortID})
	defer a.deletePromptRef(promptID)
	return broker.Wait(ctx, shortID, ch)
}

// parseChatJID converts a Target.ChatID back to a JID.
func parseChatJID(chatID string) (types.JID, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return types.JID{}, errors.New("empty chat id")
	}
	jid, err := types.ParseJID(chatID)
	if err != nil {
		return types.JID{}, fmt.Errorf("parse chat id %q: %w", chatID, err)
	}
	if jid.Server == "" {
		return types.JID{}, fmt.Errorf("chat id %q has no server", chatID)
	}
	return jid.ToNonAD(), nil
}

// extractWhatsAppText returns the plain text of a message, if any.
func extractWhatsAppText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if conv := msg.GetConversation(); conv != "" {
		return conv
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText()
	}
	return ""
}

// whatsAppContextInfo returns the message's quote-reply context, if any.
func whatsAppContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	if msg == nil {
		return nil
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetContextInfo()
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetContextInfo()
	}
	if sticker := msg.GetStickerMessage(); sticker != nil {
		return sticker.GetContextInfo()
	}
	if audio := msg.GetAudioMessage(); audio != nil {
		return audio.GetContextInfo()
	}
	if video := msg.GetVideoMessage(); video != nil {
		return video.GetContextInfo()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetContextInfo()
	}
	// The remaining kinds render into the prompt too (whatsAppKindContent),
	// so a reply quoting one of them must keep its quoted context: location,
	// live location, contact, contacts, video note and every poll encoding.
	// V4 wraps the poll in a future-proof envelope without its own
	// ContextInfo accessor, so it is unwrapped explicitly.
	if future := msg.GetPollCreationMessageV4(); future != nil {
		if info := whatsAppContextInfo(future.GetMessage()); info != nil {
			return info
		}
	}
	remainders := []*waE2E.ContextInfo{
		msg.GetPtvMessage().GetContextInfo(),
		msg.GetLocationMessage().GetContextInfo(),
		msg.GetLiveLocationMessage().GetContextInfo(),
		msg.GetContactMessage().GetContextInfo(),
		msg.GetContactsArrayMessage().GetContextInfo(),
		msg.GetPollCreationMessage().GetContextInfo(),
		msg.GetPollCreationMessageV2().GetContextInfo(),
		msg.GetPollCreationMessageV3().GetContextInfo(),
		msg.GetPollCreationMessageV5().GetContextInfo(),
		msg.GetPollCreationMessageV6().GetContextInfo(),
		msg.GetEventMessage().GetContextInfo(),
	}
	for _, info := range remainders {
		if info != nil {
			return info
		}
	}
	return nil
}

// whatsappQuotedRunes bounds the quoted body carried into the prompt. A quote
// only has to resolve the reply's "this", so the block stays short.
const whatsappQuotedRunes = 400

// unwrapWhatsAppQuotedMessage strips the FutureProofMessage envelopes
// (disappearing-chat, view-once, document-with-caption, edited, ...) around a
// quoted message. whatsmeow unwraps the top-level event but not the quoted
// copy nested in the context info, and envelopes can nest, so unwrap until
// nothing changes.
func unwrapWhatsAppQuotedMessage(msg *waE2E.Message) *waE2E.Message {
	for i := 0; msg != nil && i < 8; i++ {
		next := events.UnwrapMessage(msg)
		if next == nil {
			return nil
		}
		if next == msg {
			break
		}
		msg = next
	}
	return msg
}

// whatsAppQuotedBody renders a quoted message: body is its text or caption,
// marker a bracketed note naming the kind ("[image]", "[document: name]", ...)
// so the agent knows the quote was not plain text. Both are empty when the
// kind is not one this adapter renders; the caller distinguishes that from a
// genuinely absent quoted message via the context info itself.
func whatsAppQuotedBody(msg *waE2E.Message) (body, marker string) {
	if msg == nil {
		return "", ""
	}
	switch {
	case strings.TrimSpace(msg.GetConversation()) != "":
		return msg.GetConversation(), ""
	case msg.GetExtendedTextMessage() != nil:
		return msg.GetExtendedTextMessage().GetText(), ""
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetCaption(), "[image]"
	case msg.GetStickerMessage() != nil:
		return "", "[sticker]"
	case msg.GetAudioMessage() != nil:
		return "", "[audio]"
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetCaption(), "[video]"
	case msg.GetPtvMessage() != nil:
		return msg.GetPtvMessage().GetCaption(), "[video note]"
	case msg.GetDocumentMessage() != nil:
		doc := msg.GetDocumentMessage()
		marker = "[document]"
		if name := collapseQuoteLine(doc.GetFileName()); name != "" {
			marker = "[document: " + clipRunes(name, 80) + "]"
		}
		return doc.GetCaption(), marker
	case msg.GetLocationMessage() != nil:
		return msg.GetLocationMessage().GetName(), "[location]"
	case msg.GetLiveLocationMessage() != nil:
		return msg.GetLiveLocationMessage().GetCaption(), "[live location]"
	case msg.GetContactMessage() != nil:
		return msg.GetContactMessage().GetDisplayName(), "[contact]"
	case msg.GetContactsArrayMessage() != nil:
		return "", "[contacts]"
	case msg.GetPollCreationMessage() != nil || msg.GetPollCreationMessageV2() != nil ||
		msg.GetPollCreationMessageV3() != nil || msg.GetPollCreationMessageV4() != nil ||
		msg.GetPollCreationMessageV5() != nil || msg.GetPollCreationMessageV6() != nil:
		name, _ := whatsAppPoll(msg)
		return name, "[poll]"
	case msg.GetEventMessage() != nil:
		return msg.GetEventMessage().GetName(), "[event]"
	case msg.GetProtocolMessage() != nil:
		return "", "[deleted message]"
	}
	return "", ""
}

// whatsAppQuotedText composes a quoted message into the one-line text the
// prompt carries. The kind marker is appended after the body is clipped, so a
// long caption can never truncate the media note away.
func whatsAppQuotedText(msg *waE2E.Message) string {
	body, marker := whatsAppQuotedBody(msg)
	body = collapseQuoteLine(body)
	if marker == "" {
		return clipRunes(body, whatsappQuotedRunes)
	}
	body = clipRunes(body, whatsappQuotedRunes-len([]rune(marker))-2)
	if body == "" {
		return marker
	}
	return body + " " + marker
}

// whatsAppQuotedMessage extracts the message a quote-reply answers. WhatsApp
// embeds the quoted message (or at least its author and stanza ID) in the
// message's context info; when only the stanza ID survives — the body was
// elided for an old or forwarded message — the block still records that this
// is a reply, because WhatsApp offers no history API to fetch the original.
// The author is resolved from the device's contact store, falling back to the
// phone number (or LID number) so a group reply still says whom it answers.
func (a *WhatsAppAdapter) whatsAppQuotedMessage(ctx context.Context, msg *waE2E.Message, ownPN, ownLID types.JID) *QuotedMessage {
	info := whatsAppContextInfo(msg)
	if info == nil {
		return nil
	}
	raw := info.GetQuotedMessage()
	body := whatsAppQuotedText(unwrapWhatsAppQuotedMessage(raw))
	switch {
	case body != "":
	case raw != nil:
		// Embedded, but of a kind this adapter does not render (an album, a
		// future message type): say a message was quoted rather than claiming
		// the quote did not arrive.
		body = "[message]"
	case strings.TrimSpace(info.GetStanzaID()) != "":
		body = "(the quoted message was not included)"
	default:
		return nil
	}
	quoted := &QuotedMessage{Text: body}
	if p, err := types.ParseJID(strings.TrimSpace(info.GetParticipant())); err == nil && p.User != "" {
		if sameJID(p, ownPN) || sameJID(p, ownLID) {
			// The account's own messages: the agent's earlier answers, or the
			// owner's messages from another linked device — WhatsApp cannot
			// tell those apart, and the account's push name is the owner's,
			// not the bot's, so the router renders the role phrase instead.
			quoted.Bot = true
			return quoted
		}
		quoted.AuthorID, quoted.Author = a.whatsAppParticipant(ctx, p)
	}
	return quoted
}

// whatsAppParticipant resolves a quoted author to its canonical JID string and
// the most recognizable name. A name the owner saved in their address book
// wins over any push name and is looked up across the LID/PN mapping (the
// saved name lives on the phone-number entry while group quotes often name the
// LID). Without a saved name the push name is used; without any name, the
// phone number — never the opaque LID number when the mapping is known.
func (a *WhatsAppAdapter) whatsAppParticipant(ctx context.Context, p types.JID) (authorID, author string) {
	p = p.ToNonAD()
	authorID = p.String()
	candidates := []types.JID{p}
	if store := a.lidStoreNow(); store != nil {
		switch p.Server {
		case types.HiddenUserServer:
			if pn, err := store.GetPNForLID(ctx, p); err == nil && pn.User != "" {
				candidates = append(candidates, pn.ToNonAD())
			}
		case types.DefaultUserServer:
			if lid, err := store.GetLIDForPN(ctx, p); err == nil && lid.User != "" {
				candidates = append(candidates, lid.ToNonAD())
			}
		}
	}
	var remote string
	for _, cand := range candidates {
		saved, push := a.whatsAppContactNames(ctx, cand)
		if saved != "" {
			return authorID, saved
		}
		if remote == "" {
			remote = push
		}
	}
	if remote != "" {
		return authorID, remote
	}
	for _, cand := range candidates {
		if isPhoneJID(cand) {
			return authorID, cand.User
		}
	}
	return authorID, p.User
}

// whatsAppContactNames resolves one JID to the names the device store knows:
// saved is the owner's address-book name (FullName, then FirstName), remote
// the name the account presents to everyone (PushName, then BusinessName).
// contactDisplayName overrides the lookup in tests.
func (a *WhatsAppAdapter) whatsAppContactNames(ctx context.Context, jid types.JID) (saved, remote string) {
	a.mu.Lock()
	lookup := a.contactDisplayName
	client := a.client
	a.mu.Unlock()
	if lookup != nil {
		return lookup(ctx, jid)
	}
	if client == nil || client.Store == nil || client.Store.Contacts == nil {
		return "", ""
	}
	info, err := client.Store.Contacts.GetContact(ctx, jid)
	if err != nil || !info.Found {
		return "", ""
	}
	saved = strings.TrimSpace(info.FullName)
	if saved == "" {
		saved = strings.TrimSpace(info.FirstName)
	}
	remote = strings.TrimSpace(info.PushName)
	if remote == "" {
		remote = strings.TrimSpace(info.BusinessName)
	}
	return saved, remote
}

// eligibleWhatsAppImage reports whether msg carries an image worth downloading:
// a supported MIME type no larger than MaxImageBytesPerFile. The caption is
// returned so it can serve as the message text.
func eligibleWhatsAppImage(msg *waE2E.Message) (caption, mimeType string, ok bool) {
	img := msg.GetImageMessage()
	if img == nil {
		return "", "", false
	}
	caption = img.GetCaption()
	mimeType = NormalizeImageMIME(img.GetMimetype())
	if !IsSupportedImageMIME(mimeType) {
		return caption, "", false
	}
	if img.GetFileLength() > MaxImageBytesPerFile {
		return caption, "", false
	}
	return caption, mimeType, true
}

// downloadWhatsAppImage fetches one image message. Failures are non-fatal: the
// message still flows with whatever caption it carries.
func (a *WhatsAppAdapter) downloadWhatsAppImage(ctx context.Context, img *waE2E.ImageMessage, mimeType string) []ImageAttachment {
	if img == nil {
		return nil
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return nil
	}
	data, err := client.Download(ctx, img)
	if err != nil {
		a.warnf("whatsapp: download image: %v", err)
		return nil
	}
	if len(data) == 0 {
		return nil
	}
	if len(data) > MaxImageBytesPerFile {
		a.warnf("whatsapp: image exceeds %d bytes; skipped", MaxImageBytesPerFile)
		return nil
	}
	return []ImageAttachment{{MIMEType: mimeType, Data: data}}
}

// eligibleWhatsAppSticker reports whether a sticker can be handed to the model
// as a still image: a non-animated, supported image type within the image size
// cap. Animated stickers (and anything too large) only contribute a text note.
func eligibleWhatsAppSticker(sticker *waE2E.StickerMessage) (string, bool) {
	if sticker == nil || sticker.GetIsAnimated() {
		return "", false
	}
	mimeType := NormalizeImageMIME(sticker.GetMimetype())
	if mimeType == "" {
		mimeType = "image/webp"
	}
	if !IsSupportedImageMIME(mimeType) {
		return "", false
	}
	if sticker.GetFileLength() > MaxImageBytesPerFile {
		return "", false
	}
	return mimeType, true
}

// downloadWhatsAppSticker fetches one sticker. Failures are non-fatal: the
// "[sticker]" note already keeps the message visible to the agent.
func (a *WhatsAppAdapter) downloadWhatsAppSticker(ctx context.Context, sticker *waE2E.StickerMessage, mimeType string) []ImageAttachment {
	if sticker == nil {
		return nil
	}
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return nil
	}
	data, err := client.Download(ctx, sticker)
	if err != nil {
		a.warnf("whatsapp: download sticker: %v", err)
		return nil
	}
	if len(data) == 0 {
		return nil
	}
	if len(data) > MaxImageBytesPerFile {
		a.warnf("whatsapp: sticker exceeds %d bytes; skipped", MaxImageBytesPerFile)
		return nil
	}
	return []ImageAttachment{{MIMEType: mimeType, Data: data}}
}

// Inbound document/video limits for what the adapter renders into the prompt.
const (
	// maxInboundDocumentTextBytes caps a text-like document read into the
	// prompt.
	maxInboundDocumentTextBytes = 256 * 1024
	// maxInboundDocumentTextRunes caps the extracted document text.
	maxInboundDocumentTextRunes = 12000
)

// errWhatsAppDocumentTooLarge aborts a document download whose payload
// outgrows the text bound while it is still being written.
var errWhatsAppDocumentTooLarge = errors.New("document exceeds the text download bound")

// whatsAppFileDownloader is the one client capability the document reader
// needs; the connected *whatsmeow.Client implements it, and tests substitute
// it through WhatsAppAdapter.documentDownload.
type whatsAppFileDownloader interface {
	DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error
}

// boundedFile caps what DownloadToFile may write. whatsmeow streams the
// encrypted payload into the file and decrypts it in place, so failing the
// write past the bound aborts the transfer — without this, a document whose
// sender-declared length lies small would still be downloaded in full before
// the finished file's size could reject it. The slack absorbs the MAC and
// padding of the encrypted envelope; the exact plaintext bound is enforced
// on the finished file.
type boundedFile struct {
	*os.File
	limit int64
}

func (f *boundedFile) Write(p []byte) (int, error) {
	if cur, err := f.File.Seek(0, io.SeekCurrent); err == nil && cur+int64(len(p)) > f.limit {
		return 0, errWhatsAppDocumentTooLarge
	}
	return f.File.Write(p)
}

func (f *boundedFile) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.limit {
		return 0, errWhatsAppDocumentTooLarge
	}
	return f.File.WriteAt(p, off)
}

// fileDownloader returns the downloader for inbound documents, or nil when
// the adapter is not connected.
func (a *WhatsAppAdapter) fileDownloader() whatsAppFileDownloader {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.documentDownload != nil {
		return a.documentDownload
	}
	if a.client == nil {
		return nil
	}
	return a.client
}

// whatsAppDocumentText downloads a small text-like document and returns its
// content for the prompt. Binary or oversized documents return "" (their
// metadata note still tells the agent what arrived).
func (a *WhatsAppAdapter) whatsAppDocumentText(ctx context.Context, doc *waE2E.DocumentMessage) string {
	if doc == nil || !whatsAppTextDocument(doc.GetMimetype(), doc.GetFileName()) {
		return ""
	}
	// The declared length is sender-controlled: skip obviously oversized text
	// documents before downloading. whatsmeow's Download buffers the whole
	// payload in memory, so the payload is streamed to a temp file instead
	// through a write cap that aborts an over-limit transfer, and the
	// finished file's real size is checked again before anything is read.
	if length := doc.GetFileLength(); length > maxInboundDocumentTextBytes {
		return ""
	}
	downloader := a.fileDownloader()
	if downloader == nil {
		return ""
	}
	tmp, err := os.CreateTemp("", "go-agent-wa-doc-*")
	if err != nil {
		a.warnf("whatsapp: download document: %v", err)
		return ""
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()
	// Allow a little room over the text bound for the MAC and padding of the
	// encrypted envelope; the finished file's plaintext size is checked below.
	bounded := &boundedFile{File: tmp, limit: maxInboundDocumentTextBytes + 1024}
	if err := downloader.DownloadToFile(ctx, doc, bounded); err != nil {
		if !errors.Is(err, errWhatsAppDocumentTooLarge) {
			a.warnf("whatsapp: download document: %v", err)
		}
		return ""
	}
	info, err := tmp.Stat()
	if err != nil {
		a.warnf("whatsapp: stat document: %v", err)
		return ""
	}
	if info.Size() == 0 || info.Size() > maxInboundDocumentTextBytes {
		return ""
	}
	data, err := io.ReadAll(io.NewSectionReader(tmp, 0, maxInboundDocumentTextBytes))
	if err != nil {
		a.warnf("whatsapp: read document: %v", err)
		return ""
	}
	if len(data) == 0 || len(data) > maxInboundDocumentTextBytes {
		return ""
	}
	body := strings.ToValidUTF8(string(data), "")
	if r := []rune(body); len(r) > maxInboundDocumentTextRunes {
		body = string(r[:maxInboundDocumentTextRunes]) + "\n… (truncated)"
	}
	return "--- document text ---\n" + strings.TrimSpace(body) + "\n--- end of document text ---"
}

// whatsAppTextDocument reports whether a document's MIME type or filename
// extension marks it as text the prompt can carry.
func whatsAppTextDocument(mime, name string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.HasPrefix(mime, "text/"):
		return true
	case mime == "application/json", mime == "application/xml", mime == "application/x-yaml",
		mime == "application/yaml", mime == "application/csv", mime == "application/x-ndjson":
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, ext := range []string{".txt", ".md", ".markdown", ".csv", ".tsv", ".json", ".jsonl", ".log", ".yaml", ".yml", ".xml", ".html", ".htm"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// whatsAppInlineThumbnail turns the small preview image WhatsApp embeds in a
// media message into an attachment. Only the inline preview (JPEGThumbnail)
// is used: whatsmeow's DownloadThumbnail supports link previews only, and
// downloading the full video to make a still is not what the note is for.
func whatsAppInlineThumbnail(data []byte) *ImageAttachment {
	if len(data) == 0 || len(data) > MaxImageBytesPerFile {
		return nil
	}
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return &ImageAttachment{MIMEType: "image/jpeg", Data: data}
	case len(data) >= 4 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G':
		return &ImageAttachment{MIMEType: "image/png", Data: data}
	}
	return nil
}

// whatsAppHumanBytes renders a sender-declared size. The declared length is
// a uint64 the sender controls; clamp it before the int64 conversion so a
// crafted value cannot wrap negative in the prompt note.
func whatsAppHumanBytes(size uint64) string {
	if size > math.MaxInt64 {
		size = math.MaxInt64
	}
	return humanBytes(int64(size))
}

// whatsAppKindContent renders the non-text message kinds the prompt used to
// drop (video, document, location, contact, poll, video note, event) into
// text, and attaches a video thumbnail as an image. Captions ride along as
// the leading text.
func (a *WhatsAppAdapter) whatsAppKindContent(ctx context.Context, msg *waE2E.Message) (string, []ImageAttachment) {
	if msg == nil {
		return "", nil
	}
	var parts []string
	var images []ImageAttachment
	addCaption := func(caption string) {
		if caption = strings.TrimSpace(caption); caption != "" {
			parts = append(parts, caption)
		}
	}
	if video := msg.GetVideoMessage(); video != nil {
		addCaption(video.GetCaption())
		mime := strings.ToLower(strings.TrimSpace(video.GetMimetype()))
		if mime == "" {
			mime = "video"
		}
		size := whatsAppHumanBytes(video.GetFileLength())
		parts = append(parts, fmt.Sprintf("[video: %s, %ds, %s; the video file itself is not downloaded]", mime, video.GetSeconds(), size))
		if thumb := whatsAppInlineThumbnail(video.GetJPEGThumbnail()); thumb != nil {
			images = append(images, *thumb)
		}
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		addCaption(doc.GetCaption())
		name := strings.TrimSpace(doc.GetFileName())
		if name == "" {
			name = "unnamed"
		}
		mime := strings.TrimSpace(doc.GetMimetype())
		if mime == "" {
			mime = "unknown type"
		}
		note := fmt.Sprintf("[document: %s (%s, %s)]", name, mime, whatsAppHumanBytes(doc.GetFileLength()))
		if body := a.whatsAppDocumentText(ctx, doc); body != "" {
			note += "\n" + body
		}
		parts = append(parts, note)
	}
	if location := msg.GetLocationMessage(); location != nil {
		line := fmt.Sprintf("[location: %.6f, %.6f", location.GetDegreesLatitude(), location.GetDegreesLongitude())
		if name := strings.TrimSpace(location.GetName()); name != "" {
			line += ", " + name
		}
		if address := strings.TrimSpace(location.GetAddress()); address != "" {
			line += " — " + address
		}
		parts = append(parts, line+"]")
	}
	if live := msg.GetLiveLocationMessage(); live != nil {
		addCaption(live.GetCaption())
		parts = append(parts, fmt.Sprintf("[live location: %.6f, %.6f]", live.GetDegreesLatitude(), live.GetDegreesLongitude()))
	}
	if contact := msg.GetContactMessage(); contact != nil {
		name := strings.TrimSpace(contact.GetDisplayName())
		phone := whatsAppVCardPhone(contact.GetVcard())
		line := "[contact"
		if name != "" || phone != "" {
			line += ": "
			if name != "" {
				line += name
			}
			if phone != "" {
				if name != "" {
					line += ", "
				}
				line += phone
			}
		}
		parts = append(parts, line+"]")
	}
	if contacts := msg.GetContactsArrayMessage(); contacts != nil {
		var names []string
		for _, contact := range contacts.GetContacts() {
			if name := strings.TrimSpace(contact.GetDisplayName()); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 10 {
			names = append(names[:10], "…")
		}
		parts = append(parts, fmt.Sprintf("[contacts: %s]", strings.Join(names, ", ")))
	}
	if pollName, options := whatsAppPoll(msg); pollName != "" {
		line := "[poll: " + pollName
		if len(options) > 0 {
			line += " — options: " + strings.Join(options, " | ")
		}
		parts = append(parts, line+"]")
	}
	if ptv := msg.GetPtvMessage(); ptv != nil {
		addCaption(ptv.GetCaption())
		parts = append(parts, "[video note]")
		if thumb := whatsAppInlineThumbnail(ptv.GetJPEGThumbnail()); thumb != nil {
			images = append(images, *thumb)
		}
	}
	if event := msg.GetEventMessage(); event != nil {
		line := "[event: " + strings.TrimSpace(event.GetName()) + "]"
		parts = append(parts, line)
	}
	return strings.Join(parts, "\n\n"), images
}

// whatsAppPoll returns a poll's question and option texts across the poll
// message versions (V4 wraps the poll one level deep in a future-proof
// envelope).
func whatsAppPoll(msg *waE2E.Message) (string, []string) {
	if poll := msg.GetPollCreationMessage(); poll != nil {
		return strings.TrimSpace(poll.GetName()), pollOptionTexts(poll.GetOptions())
	}
	if poll := msg.GetPollCreationMessageV2(); poll != nil {
		return strings.TrimSpace(poll.GetName()), pollOptionTexts(poll.GetOptions())
	}
	if poll := msg.GetPollCreationMessageV3(); poll != nil {
		return strings.TrimSpace(poll.GetName()), pollOptionTexts(poll.GetOptions())
	}
	if poll := msg.GetPollCreationMessageV5(); poll != nil {
		return strings.TrimSpace(poll.GetName()), pollOptionTexts(poll.GetOptions())
	}
	if poll := msg.GetPollCreationMessageV6(); poll != nil {
		return strings.TrimSpace(poll.GetName()), pollOptionTexts(poll.GetOptions())
	}
	if future := msg.GetPollCreationMessageV4(); future != nil {
		return whatsAppPoll(future.GetMessage())
	}
	return "", nil
}

// pollOptionTexts extracts the option labels of one poll message version.
func pollOptionTexts[T interface{ GetOptionName() string }](options []T) []string {
	var out []string
	for _, option := range options {
		if text := strings.TrimSpace(option.GetOptionName()); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// whatsAppVCardPhone extracts the first TEL value of a vCard.
func whatsAppVCardPhone(vcard string) string {
	for _, line := range strings.Split(vcard, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		// vCard 3.0 may group properties ("item1.TEL;type=CELL:+852…"), so
		// the property name is the segment after the last group dot and
		// before any parameters.
		prop := name
		if before, _, ok := strings.Cut(prop, ";"); ok {
			prop = before
		}
		if dot := strings.LastIndex(prop, "."); dot >= 0 {
			prop = prop[dot+1:]
		}
		if !strings.EqualFold(strings.TrimSpace(prop), "TEL") {
			continue
		}
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// eligibleWhatsAppAudio reports whether msg carries a transcribable audio
// attachment (voice notes arrive as audio/ogg; codecs=opus).
func eligibleWhatsAppAudio(msg *waE2E.Message) (mimeType string, ok bool) {
	audio := msg.GetAudioMessage()
	if audio == nil {
		return "", false
	}
	mimeType = NormalizeAudioMIME(audio.GetMimetype())
	if mimeType == "" {
		mimeType = "audio/ogg"
	}
	if !IsSupportedAudioMIME(mimeType) {
		return "", false
	}
	if audio.GetFileLength() > MaxAudioBytesPerFile {
		return "", false
	}
	return mimeType, true
}

// transcribeWhatsAppAudio downloads and transcribes one voice message. It
// returns "" when transcription is unavailable or fails.
func (a *WhatsAppAdapter) transcribeWhatsAppAudio(ctx context.Context, audio *waE2E.AudioMessage, mimeType string) string {
	if audio == nil {
		return ""
	}
	a.mu.Lock()
	transcriber := a.transcriber
	download := a.audioDownload
	client := a.client
	a.mu.Unlock()
	if transcriber == nil {
		return ""
	}
	var (
		data []byte
		err  error
	)
	switch {
	case download != nil:
		data, err = download(ctx, audio)
	case client != nil:
		data, err = client.Download(ctx, audio)
	default:
		return ""
	}
	if err != nil {
		a.warnf("whatsapp: download audio: %v", err)
		return ""
	}
	if len(data) == 0 {
		return ""
	}
	if len(data) > MaxAudioBytesPerFile {
		a.warnf("whatsapp: audio exceeds %d bytes; skipped", MaxAudioBytesPerFile)
		return ""
	}
	return TranscribeAudioNote(ctx, transcriber, AudioAttachment{MIMEType: mimeType, Data: data}, a.warnf)
}

// warnf logs a non-fatal diagnostic when a logger is configured.
func (a *WhatsAppAdapter) warnf(format string, args ...any) {
	if a.logger != nil {
		a.logger.Warnf(format, args...)
	}
}

// parseAllowedJIDs parses config entries like "1234567890@s.whatsapp.net" or
// bare phone numbers, ignoring malformed entries.
func parseAllowedJIDs(entries []string) []allowedJID {
	out := make([]allowedJID, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "@") {
			if digits := phoneDigits(entry); digits != "" {
				out = append(out, allowedJID{user: digits, server: types.DefaultUserServer})
			}
			continue
		}
		j, err := types.ParseJID(entry)
		if err != nil || j.User == "" {
			continue
		}
		out = append(out, allowedJID{user: j.User, server: j.Server})
	}
	return out
}

// normalizePhone strips formatting characters, keeping digits and a leading
// '+'. It returns "" when the result holds no digits.
func normalizePhone(phone string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(phone) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && b.Len() == 0:
			b.WriteRune(r)
		}
	}
	out := b.String()
	if strings.Trim(out, "+") == "" {
		return ""
	}
	return out
}

// phoneDigits returns the digits of phone without any '+' prefix, for
// comparison with WhatsApp JID users (which never include '+').
func phoneDigits(phone string) string {
	return strings.TrimPrefix(normalizePhone(phone), "+")
}

// containsNormalizedPhone reports whether list holds phone, comparing digits
// only so "+886-912-345-678" matches "886912345678".
func containsNormalizedPhone(list []string, phone string) bool {
	digits := phoneDigits(phone)
	if digits == "" {
		return false
	}
	for _, candidate := range list {
		if cd := phoneDigits(candidate); cd != "" && cd == digits {
			return true
		}
	}
	return false
}
