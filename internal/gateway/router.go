package gateway

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcp"
	"github.com/Miku0139oao/go-agent/internal/memory"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/toolfmt"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

const (
	// DefaultTypingInterval is how often the typing indicator is refreshed
	// while a gateway turn is running.
	DefaultTypingInterval = 5 * time.Second

	// DefaultStreamEditInterval is the minimum spacing between edits of one
	// live progress message. Discord rate-limits message edits per channel
	// (roughly five per five seconds); 1.5s keeps a long turn comfortably under
	// that budget, and failed edits additionally trigger an exponential backoff.
	DefaultStreamEditInterval = 1500 * time.Millisecond

	// liveEditMaxRunes bounds one live-edited message. Edits replace the whole
	// body, so it matches the Discord chunk budget.
	liveEditMaxRunes = 1950

	// liveToolLines caps how many tool status lines the live view keeps.
	liveToolLines = 6

	// liveMaxSteerLines caps how many "↪ steer" lines the live view keeps.
	liveMaxSteerLines = 3
	// steerAckEmoji is the reaction the gateway adds to a visitor's steering
	// message the moment the running turn adopts it (👀 reads "seen": the
	// guidance is now part of the running turn).
	steerAckEmoji = "👀"

	// liveSummaryCells bounds one tool summary in the live view.
	liveSummaryCells = 80

	// stopTimeout bounds the graceful adapter shutdown performed by Start.
	stopTimeout = 15 * time.Second

	// typingStopGrace bounds how long a finished turn waits for a blocked
	// typing call to return. Adapters normally observe ctx cancellation, so
	// this is only a safety net.
	typingStopGrace = 2 * time.Second

	// shortSessionIDRunes is how much of a session UUID is shown to humans.
	shortSessionIDRunes = 8

	// clearConfirmTTL bounds how long an armed /clear waits for its confirm.
	clearConfirmTTL = 2 * time.Minute

	// clearHistoryCap bounds how many channel messages one /clear removes.
	clearHistoryCap = 1000
)

// helpText is the reply for /help.
const helpText = `Available commands:
/stop — cancel the active turn
/steer <guidance> — redirect the active turn without restarting it
/new or /reset — start a fresh session
/status — session, model, token, approval and effort info
/compress — compress conversation history now
/model [provider:]<model> — switch model (or show the current one)
/undo — remove the last turn from history
/retry — undo the last turn and run its prompt again
/export — send the session transcript as Markdown
/effort [off|low|medium|high|xhigh|max] — show or set reasoning effort
/skills — list available skills
/skill <name> [args] — load an installed skill into the conversation and start a turn
/memory — show MEMORY.md and USER.md snapshots with usage
/yolo [on|off|ask|ask-all|deny] — set the approval mode for this chat
/clear [confirm] — delete recent chat messages and this chat's stored history
/btw <question> — ask a read-only side question about this conversation
/bg <task> — start a background subagent job
/mcp [server] — list MCP servers and their tools
/help — this message`

// Router is the unified messaging gateway. It owns the registered adapters and
// one independent conversation state per platform chat. Different chats run
// concurrently; turns inside one chat are serialized.
type Router struct {
	// primary is the primary home's resources. Chats that are not routed to a
	// profile are bound to it; every per-chat read goes through
	// resourcesFor/ch.resources, never this field directly.
	primary Resources
	// deliveryStore persists outbox rows and inbound cursors. It is always the
	// primary store: routed profiles never hold delivery state.
	deliveryStore *store.Store
	logger        *slog.Logger
	factory       func(providerKind, model string) (llm.Provider, error)
	// profiles resolves each inbound message to the profile that serves its
	// chat. Nil means profile routing is off: every chat is served by the
	// primary resources, exactly as before routing existed.
	profiles ProfileResolver

	mu       sync.RWMutex
	adapters map[string]Adapter
	chats    map[string]*chatState

	runMu     sync.Mutex
	runCancel context.CancelFunc
	// workCancel cancels the router-owned context that message turns run
	// under. It is separate from runCancel so stopping adapters (no new
	// messages) does not abort turns that are already running during a
	// graceful drain.
	workCancel context.CancelFunc
	msgWG      sync.WaitGroup
	// msgMu guards msgClosed, which refuses new messages once shutdown began.
	msgMu     sync.Mutex
	msgClosed bool

	// instanceID identifies this process on outbox rows so a restart can tell
	// its own claims and live progress rows from a dead process's.
	instanceID string
	// now is the outbox clock; tests replace it to control retry scheduling.
	now func() time.Time
	// outboxRunning serializes the outbox worker (Start and StartOutbox may
	// both try to launch it); outboxWG lets Stop wait for it, bounded.
	outboxRunning atomic.Bool
	outboxWG      sync.WaitGroup
}

// chatState is one platform chat's conversation state.
type chatState struct {
	key      string
	platform string
	chatID   string

	// profileName is the name of the profile whose resources serve this chat
	// ("default" for the primary home). resources is the home itself: every
	// per-chat read of config, stores, workspace and tool plumbing goes
	// through it. Both are set when the chat is created and rebound when a
	// route resolves a different profile.
	profileName string
	resources   *Resources
	// profile mirrors profileName for lock-free reads outside ch.mu (profile
	// eviction selects chats without taking the turn mutex). Nil until
	// bindResources runs.
	profile atomic.Pointer[string]

	// noticeMu guards profileNoticeAt, the last time this chat was told its
	// routed profile is unavailable (at most once per 30 minutes).
	noticeMu        sync.Mutex
	profileNoticeAt time.Time

	// mu serializes turns (and stateful slash commands) for this chat. It is
	// held for the whole duration of a turn.
	mu             sync.Mutex
	runner         *agent.SessionRunner
	retiredRunners []*agent.SessionRunner
	guard          *tools.CommandGuard
	procMgr        *tools.ProcessManager
	// sessionNotice is a one-shot note prepended to the next turn's reply
	// after the cached runner's stored session was found deleted between
	// turns. Guarded by mu.
	sessionNotice string

	// targetMu guards the target of the in-flight request so approvals reach
	// the user who asked.
	targetMu sync.Mutex
	target   Target

	// cancelMu guards activeCancel and activeRunner. It is deliberately
	// separate from mu so /stop and /steer never block behind an in-flight
	// turn.
	cancelMu     sync.Mutex
	activeCancel context.CancelFunc
	activeRunner *agent.SessionRunner
	// activeLive is the live progress view of the in-flight turn, if the
	// adapter supports editable messages. Guarded by cancelMu so a steering
	// message can append to it without touching the chat's turn mutex.
	activeLive *liveTurn
	// delegate is the chat's current subagent delegate (nil when subagents
	// are disabled or the runner was retired). Guarded by cancelMu so /bg
	// never waits behind the turn mutex.
	delegate tools.DelegateFunc

	// arrival orders the chat's turns by message arrival. Tickets are stamped
	// where the adapter delivers a message, before its goroutine starts, so
	// two quickly sent messages run in send order instead of goroutine order.
	arrival chatFIFO

	// clearMu guards clearPending, the per-user /clear confirmations. It is
	// independent of mu so arming and confirming never wait behind a turn.
	clearMu      sync.Mutex
	clearPending map[string]time.Time

	// inboundMu guards inbound: the message pinned when this chat's current
	// turn started. It is deliberately independent of mu — manage tools run
	// inside a turn, which holds mu for the turn's whole duration, and must
	// still be able to read the triggering message.
	inboundMu sync.Mutex
	inbound   InboundRef
}

// pinInbound records the message that is starting a turn, so a manage tool
// can default the message of a reaction, quote, edit, revoke or thread to
// what triggered the turn. Only turn start calls this: a message that merely
// arrives mid-turn (a steer, a slash command, another user's queued message)
// must not displace the trigger.
func (ch *chatState) pinInbound(msg IncomingMessage) {
	if strings.TrimSpace(msg.ID) == "" {
		return
	}
	ch.inboundMu.Lock()
	ch.inbound = InboundRef{
		Platform:       ch.platform,
		ChatID:         ch.chatID,
		MessageID:      msg.ID,
		UserID:         msg.Target.UserID,
		ParticipantJID: msg.ParticipantJID,
		At:             time.Now(),
	}
	ch.inboundMu.Unlock()
}

// lastInbound returns the message that triggered the chat's current turn.
func (ch *chatState) lastInbound() (InboundRef, bool) {
	ch.inboundMu.Lock()
	defer ch.inboundMu.Unlock()
	if ch.inbound.MessageID == "" {
		return InboundRef{}, false
	}
	return ch.inbound, true
}

// chatFIFO hands out arrival-ordered tickets for one chat. A message that
// does not become a turn (a slash command such as /stop) releases its slot
// immediately with skip, so queued turns keep their order without waiting
// behind commands that already answered.
type chatFIFO struct {
	mu      sync.Mutex
	cond    *sync.Cond
	next    uint64
	serving uint64
	skipped map[uint64]struct{}
	// waiters counts goroutines parked in wait; tests use it to prove a
	// skip/done broadcast actually woke a blocked ticket.
	waiters int
}

// take issues the next arrival ticket.
func (f *chatFIFO) take() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cond == nil {
		f.cond = sync.NewCond(&f.mu)
	}
	t := f.next
	f.next++
	return t
}

// wait blocks until ticket t may proceed: every earlier ticket has finished
// or been skipped.
func (f *chatFIFO) wait(t uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t != f.serving {
		f.waiters++
		defer func() { f.waiters-- }()
	}
	for t != f.serving {
		f.cond.Wait()
	}
}

// skip releases ticket t without running; a skip for a slot that is not being
// served yet is remembered and passed over when the queue reaches it.
func (f *chatFIFO) skip(t uint64) {
	f.mu.Lock()
	if f.skipped == nil {
		f.skipped = make(map[uint64]struct{})
	}
	f.skipped[t] = struct{}{}
	f.advanceLocked()
	if f.cond != nil {
		f.cond.Broadcast()
	}
	f.mu.Unlock()
}

// done finishes the turn holding ticket t.
func (f *chatFIFO) done(t uint64) {
	f.mu.Lock()
	if t == f.serving {
		f.serving++
	}
	f.advanceLocked()
	if f.cond != nil {
		f.cond.Broadcast()
	}
	f.mu.Unlock()
}

// advanceLocked steps serving past skipped slots.
func (f *chatFIFO) advanceLocked() {
	for {
		if _, ok := f.skipped[f.serving]; !ok {
			return
		}
		delete(f.skipped, f.serving)
		f.serving++
	}
}

// position reports the 1-based place of ticket t in the queue. 0 means the
// ticket is already being served.
func (f *chatFIFO) position(t uint64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t <= f.serving {
		return 0
	}
	pos := int(t - f.serving)
	for skipped := range f.skipped {
		if skipped >= f.serving && skipped < t {
			pos--
		}
	}
	if pos < 1 {
		pos = 1
	}
	return pos
}

// NewRouter creates a router. A nil Config falls back to the defaults, a nil
// DeliveryStore falls back to the primary Store, and a nil ProviderFactory is
// replaced by one that builds providers from Config.
func NewRouter(cfg RouterConfig) *Router {
	if cfg.Name == "" {
		cfg.Name = primaryProfileName
	}
	if cfg.Config == nil {
		cfg.Config = config.DefaultConfig()
	}
	if cfg.DeliveryStore == nil {
		cfg.DeliveryStore = cfg.Store
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Router{
		primary:       cfg.Resources,
		deliveryStore: cfg.DeliveryStore,
		logger:        logger,
		profiles:      cfg.Profiles,
		adapters:      make(map[string]Adapter),
		chats:         make(map[string]*chatState),
		instanceID:    newInstanceID(),
		now:           time.Now,
	}
	r.factory = cfg.ProviderFactory
	if r.factory == nil {
		r.factory = r.defaultProviderFactory
	}
	return r
}

// RegisterAdapter registers a by its platform name, replacing any previous
// adapter with the same name.
func (r *Router) RegisterAdapter(a Adapter) {
	if a == nil {
		return
	}
	name := strings.TrimSpace(a.Name())
	if name == "" {
		r.logf("gateway: ignoring adapter with an empty name")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[name] = a
}

// Adapter returns the adapter registered for name.
func (r *Router) Adapter(name string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[strings.TrimSpace(name)]
	return a, ok
}

// supportsMedia reports whether platform's adapter can send attachments.
func (r *Router) supportsMedia(platform string) bool {
	adapter, ok := r.Adapter(platform)
	if !ok {
		return false
	}
	_, ok = adapter.(MediaAdapter)
	return ok
}

// mediaLimitFor reports platform's per-kind attachment byte limit, falling
// back to the hard cap when the adapter declares none.
func (r *Router) mediaLimitFor(platform string, kind MediaKind) int64 {
	if adapter, ok := r.Adapter(platform); ok {
		if lim, ok := adapter.(MediaLimitAdapter); ok {
			if n := lim.MaxMediaBytes(kind); n > 0 {
				return n
			}
		}
	}
	return MaxOutboundMediaBytes
}

// sendMessageToolFor returns the send_message tool for a chat session: it may
// send to the chat itself and to any gateway.send_targets destination.
func (r *Router) sendMessageToolFor(ch *chatState, res *Resources) tools.Tool {
	if len(r.adapterList()) == 0 {
		return nil
	}
	var allowed []config.SendTargetConfig
	if cfg := r.configFor(res); cfg != nil {
		allowed = cfg.Gateway.SendTargets
	}
	return newSendMessageTool(sendMessageConfig{
		workDir:     res.WorkingDir,
		current:     &Target{Platform: ch.platform, ChatID: ch.chatID},
		allowed:     allowed,
		adapter:     r.Adapter,
		limit:       r.mediaLimitFor,
		lastInbound: ch.lastInbound,
		logf:        r.logf,
	})
}

// discordManager resolves the live Discord management surface, or nil when
// this session's profile disables the Discord gateway or the adapter is not
// running.
func (r *Router) discordManager(res *Resources) (DiscordManager, bool) {
	if cfg := r.configFor(res); cfg == nil || !cfg.Gateway.Discord.Enabled {
		return nil, false
	}
	adapter, ok := r.Adapter("discord")
	if !ok {
		return nil, false
	}
	manager, ok := adapter.(DiscordManager)
	return manager, ok
}

// whatsappManager resolves the live WhatsApp management surface, or nil when
// this session's profile disables the WhatsApp gateway or the adapter is not
// running.
func (r *Router) whatsappManager(res *Resources) (WhatsAppManager, bool) {
	if cfg := r.configFor(res); cfg == nil || !cfg.Gateway.WhatsApp.Enabled {
		return nil, false
	}
	adapter, ok := r.Adapter("whatsapp")
	if !ok {
		return nil, false
	}
	manager, ok := adapter.(WhatsAppManager)
	return manager, ok
}

// discordManageToolFor returns the discord_manage tool for a chat session.
func (r *Router) discordManageToolFor(ch *chatState, res *Resources) tools.Tool {
	manager, ok := r.discordManager(res)
	if !ok {
		return nil
	}
	var allowedChats []config.SendTargetConfig
	var allowedUsers []string
	if cfg := r.configFor(res); cfg != nil {
		allowedChats = cfg.Gateway.SendTargets
		allowedUsers = cfg.Gateway.Discord.AllowedUserIDs
	}
	return newDiscordManageTool(discordManageConfig{
		manager:      manager,
		workDir:      res.WorkingDir,
		current:      &Target{Platform: ch.platform, ChatID: ch.chatID},
		allowedChats: allowedChats,
		allowedUsers: allowedUsers,
		lastInbound:  ch.lastInbound,
		logf:         r.logf,
	})
}

// whatsappManageToolFor returns the whatsapp_manage tool for a chat session.
func (r *Router) whatsappManageToolFor(ch *chatState, res *Resources) tools.Tool {
	manager, ok := r.whatsappManager(res)
	if !ok {
		return nil
	}
	var allowedChats []config.SendTargetConfig
	if cfg := r.configFor(res); cfg != nil {
		allowedChats = cfg.Gateway.SendTargets
	}
	return newWhatsAppManageTool(whatsappManageConfig{
		manager:      manager,
		workDir:      res.WorkingDir,
		current:      &Target{Platform: ch.platform, ChatID: ch.chatID},
		allowedChats: allowedChats,
		lastInbound:  ch.lastInbound,
		logf:         r.logf,
	})
}

// GatewaySendTools returns the gateway tools a session outside the chat
// router (cron agent turns in this process) may use: send_message when
// gateway.send_targets names destinations, plus the platform manage tools
// whenever their gateway is enabled. Such a session has no current chat, so
// every send target and reaction channel must be named explicitly.
func (r *Router) GatewaySendTools(workDir string) []tools.Tool {
	if len(r.adapterList()) == 0 {
		return nil
	}
	var allowed []config.SendTargetConfig
	var allowedUsers []string
	if cfg := r.configFor(&r.primary); cfg != nil {
		allowed = cfg.Gateway.SendTargets
		allowedUsers = cfg.Gateway.Discord.AllowedUserIDs
	}
	var out []tools.Tool
	if len(allowed) > 0 {
		out = append(out, newSendMessageTool(sendMessageConfig{
			workDir: workDir,
			allowed: allowed,
			adapter: r.Adapter,
			limit:   r.mediaLimitFor,
			logf:    r.logf,
		}))
	}
	if manager, ok := r.discordManager(&r.primary); ok {
		out = append(out, newDiscordManageTool(discordManageConfig{
			manager:      manager,
			workDir:      workDir,
			allowedChats: allowed,
			allowedUsers: allowedUsers,
			logf:         r.logf,
		}))
	}
	if manager, ok := r.whatsappManager(&r.primary); ok {
		out = append(out, newWhatsAppManageTool(whatsappManageConfig{
			manager:      manager,
			workDir:      workDir,
			allowedChats: allowed,
			logf:         r.logf,
		}))
	}
	return out
}

// mediaToolFor returns the chat-bound send_media tool, or nil when the
// adapter cannot send media.
func (r *Router) mediaToolFor(ch *chatState) tools.Tool {
	adapter, ok := r.Adapter(ch.platform)
	if !ok {
		return nil
	}
	media, ok := adapter.(MediaAdapter)
	if !ok {
		return nil
	}
	return newSendMediaTool(sendMediaConfig{
		workDir: r.resourcesFor(ch).WorkingDir,
		limit: func(kind MediaKind) int64 {
			return r.mediaLimitFor(ch.platform, kind)
		},
		send: func(ctx context.Context, m OutboundMedia) error {
			target := ch.currentTarget()
			if strings.TrimSpace(target.Platform) == "" {
				target.Platform = ch.platform
			}
			if strings.TrimSpace(target.ChatID) == "" {
				target.ChatID = ch.chatID
			}
			if target.Platform != ch.platform || target.ChatID != ch.chatID {
				return fmt.Errorf("send_media: bound to %s/%s, refusing %s/%s",
					ch.platform, ch.chatID, target.Platform, target.ChatID)
			}
			if err := media.SendMedia(ctx, target, m); err != nil {
				return err
			}
			r.logf("gateway: sent media %q (%d bytes, %s) to %s/%s",
				m.Filename, len(m.Data), m.MIMEType, target.Platform, target.ChatID)
			return nil
		},
	})
}

// Start starts every registered adapter concurrently and blocks until ctx is
// cancelled, Stop is called, or an adapter fails to start. It then stops all
// adapters gracefully. A normal shutdown returns nil; a fatal adapter error is
// returned after the other adapters have been stopped.
func (r *Router) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	adapters := r.adapterList()
	if len(adapters) == 0 {
		return errors.New("gateway: no adapters registered")
	}

	runCtx, cancel := context.WithCancel(ctx)
	// Turns run under a separate context so cancelling the adapters during a
	// shutdown stops new messages without aborting work already in flight.
	workCtx, workCancel := context.WithCancel(context.WithoutCancel(ctx))
	r.runMu.Lock()
	if r.runCancel != nil {
		r.runMu.Unlock()
		cancel()
		workCancel()
		return errors.New("gateway: router is already running")
	}
	r.runCancel = cancel
	r.workCancel = workCancel
	r.runMu.Unlock()
	r.msgMu.Lock()
	r.msgClosed = false
	r.msgMu.Unlock()
	// The delivery outbox worker retries failed final/deliver rows and sweeps
	// progress rows left behind by a previous process. It lives on workCtx so
	// the drain can still retry while adapters are stopping.
	r.startOutboxLoop(workCtx)
	defer func() {
		r.runMu.Lock()
		r.runCancel = nil
		r.workCancel = nil
		r.runMu.Unlock()
		cancel()
		workCancel()
	}()

	errCh := make(chan error, len(adapters))
	for _, a := range adapters {
		go func(a Adapter) {
			err := a.Start(runCtx, func(_ context.Context, msg IncomingMessage) {
				// Dispatch asynchronously so adapters with single-threaded
				// event loops (such as whatsmeow or disgo) never stall on
				// long-running agent turns, approval replies, or /stop.
				r.msgMu.Lock()
				if r.msgClosed {
					r.msgMu.Unlock()
					return
				}
				// Stamp the arrival order here, on the adapter's event loop,
				// before the goroutine exists: the goroutine may start after
				// the next message's and must not overtake it.
				if strings.TrimSpace(msg.Target.Platform) == "" {
					msg.Target.Platform = a.Name()
				}
				if strings.TrimSpace(msg.Target.ChatID) != "" {
					msg.arrival = r.chatFor(msg.Target).arrival.take()
					msg.hasArrival = true
				}
				r.msgWG.Add(1)
				r.msgMu.Unlock()
				go func() {
					defer r.msgWG.Done()
					r.HandleMessage(workCtx, a, msg)
				}()
			})
			// A nil return or a context error is the normal way Stop ends an
			// adapter; only a genuine failure is fatal. But an adapter that
			// returns while the router is still running has stopped on its
			// own (a logged-out WhatsApp session, an unrecoverable reconnect
			// failure): reporting nothing would leave the process alive with
			// that platform permanently dead, so surface it as a fatal error
			// unless a shutdown is already in progress.
			if runCtx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("stopped unexpectedly")
			}
			select {
			case errCh <- fmt.Errorf("gateway: adapter %s: %w", a.Name(), err):
			default:
			}
		}(a)
	}

	select {
	case err := <-errCh:
		r.stopWithin(stopTimeout)
		return err
	case <-runCtx.Done():
		r.drainAndStop(stopTimeout)
		return nil
	}
}

// drainAndStop refuses new messages and waits for in-flight turns to finish
// (bounded by timeout) before cancelling whatever remains and stopping the
// adapters. The 15-second budget covers tool calls and their DB writes.
func (r *Router) drainAndStop(timeout time.Duration) {
	if timeout <= 0 {
		timeout = stopTimeout
	}
	deadline := time.Now().Add(timeout)
	r.msgMu.Lock()
	r.msgClosed = true
	r.msgMu.Unlock()

	done := make(chan struct{})
	go func() {
		r.msgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		r.logf("gateway: in-flight messages did not finish within %s; cancelling them", timeout)
	}

	remaining := time.Until(deadline)
	if remaining < time.Second {
		remaining = time.Second
	}
	r.stopWithin(remaining)
}

// Stop cancels any active turns and stops every registered adapter. It is safe
// to call more than once, including before Start.
func (r *Router) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.msgMu.Lock()
	r.msgClosed = true
	r.msgMu.Unlock()
	r.runMu.Lock()
	cancel := r.runCancel
	workCancel := r.workCancel
	r.runCancel = nil
	r.workCancel = nil
	r.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if workCancel != nil {
		workCancel()
	}
	r.stopChatTurns(ctx)

	var errs []error
	for _, a := range r.adapterList() {
		if err := a.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("gateway: adapter %s: %w", a.Name(), err))
		}
	}
	waitDone := make(chan struct{})
	go func() {
		r.msgWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-ctx.Done():
	}
	outboxDone := make(chan struct{})
	go func() {
		r.outboxWG.Wait()
		close(outboxDone)
	}()
	select {
	case <-outboxDone:
	case <-ctx.Done():
	}
	return errors.Join(errs...)
}

// stopWithin runs Stop with a bounded background context, used by Start during
// shutdown so a hung adapter cannot block the caller forever.
func (r *Router) stopWithin(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = r.Stop(ctx)
}

// Deliver sends message to targetChatID on platform. Its signature matches
// cron.DeliveryFunc, so a Router can be handed straight to the cron Scheduler.
// With gateway.outbox enabled the message is persisted first and retried
// across restarts; without it (or when the store rejects the enqueue) this is
// the original fire-and-forget send.
func (r *Router) Deliver(ctx context.Context, platform, targetChatID, message string) error {
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return errors.New("gateway: deliver: platform is required")
	}
	targetChatID = strings.TrimSpace(targetChatID)
	if targetChatID == "" {
		return fmt.Errorf("gateway: deliver: target chat id is required for platform %q", platform)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	direct := func() error {
		adapter, ok := r.Adapter(platform)
		if !ok {
			return fmt.Errorf("gateway: no adapter registered for platform %q", platform)
		}
		return adapter.SendText(ctx, Target{Platform: platform, ChatID: targetChatID}, redact.Redact(message))
	}
	if !r.outboxEnabled() {
		return direct()
	}
	id, err := r.enqueueOutbox(ctx, store.OutboxEntry{
		IdemKey:  newOutboxKey(store.OutboxKindDeliver),
		Platform: platform,
		ChatID:   targetChatID,
		Kind:     store.OutboxKindDeliver,
		Body:     message,
	})
	if err != nil {
		// Durability unavailable: behave exactly as before rather than lose
		// the delivery.
		r.logf("gateway: outbox: enqueue deliver: %v", err)
		return direct()
	}
	return r.deliverNow(ctx, id)
}

// DeliverFiles is the cron scheduler's DeliverFilesFunc: it sends a job's
// MEDIA: attachments to a chat after the job's text delivery succeeded. The
// text message stays the scheduler's business (it was already delivered, with
// outbox retries); files are sent directly, never persisted: an outbox row
// cannot hold bytes, replaying an absolute path after a restart is unsafe, and
// the spill/media retention sweeps delete old files anyway. The files go out
// bare — the job text was already delivered as its own message, so carrying it
// as a caption would show the same text twice in the chat. Every validation
// failure skips one file and logs; the caller treats the whole call as
// best-effort.
func (r *Router) DeliverFiles(ctx context.Context, platform, targetChatID string, files []string) error {
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return errors.New("gateway: deliver files: platform is required")
	}
	targetChatID = strings.TrimSpace(targetChatID)
	if targetChatID == "" {
		return fmt.Errorf("gateway: deliver files: target chat id is required for platform %q", platform)
	}
	adapter, ok := r.Adapter(platform)
	if !ok {
		return fmt.Errorf("gateway: no adapter registered for platform %q", platform)
	}
	media, ok := adapter.(MediaAdapter)
	if !ok {
		return fmt.Errorf("gateway: adapter %q cannot send files", platform)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limit := func(kind MediaKind) int64 {
		if lim, ok := adapter.(MediaLimitAdapter); ok {
			if n := lim.MaxMediaBytes(kind); n > 0 {
				return n
			}
		}
		return MaxOutboundMediaBytes
	}
	target := Target{Platform: platform, ChatID: targetChatID}
	var errs []error
	sent := 0
	var total int64
	for _, path := range files {
		m, err := loadOutboundMedia(r.primary.WorkingDir, path, "", limit)
		if err != nil {
			r.logf("gateway: deliver files: %s skipped: %v", filepath.Base(path), err)
			continue
		}
		if sent >= maxCronDeliverFiles || total+int64(len(m.Data)) > maxCronDeliverBytes {
			r.logf("gateway: deliver files: %s skipped: per-run attachment budget", m.Filename)
			continue
		}
		// Bare attachment: the scheduler already delivered the job text as its
		// own message, and a caption repeating it would show it twice.
		sendCtx, cancel := context.WithTimeout(ctx, DefaultMediaSendTimeout)
		err = media.SendMedia(sendCtx, target, m)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", m.Filename, err))
			continue
		}
		sent++
		total += int64(len(m.Data))
	}
	if len(errs) > 0 {
		return fmt.Errorf("gateway: deliver files: %w", errors.Join(errs...))
	}
	return nil
}

// Cron delivery attachment budget: one run may attach at most four files
// totalling 32 MiB.
const (
	maxCronDeliverFiles = 4
	maxCronDeliverBytes = 32 * 1024 * 1024
)

// HandleMessage processes one authorized incoming message. It is exported so
// adapters and tests can drive the router directly. Slash commands are handled
// here; everything else becomes an agent turn.
func (r *Router) HandleMessage(ctx context.Context, adapter Adapter, msg IncomingMessage) {
	if adapter == nil {
		return
	}
	r.msgMu.Lock()
	closed := r.msgClosed
	r.msgMu.Unlock()
	if closed {
		// The message was accepted and stamped just before shutdown began;
		// release its slot so a restarted router's queue cannot stall behind it.
		if msg.hasArrival {
			r.chatFor(msg.Target).arrival.skip(msg.arrival)
		}
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(msg.Target.Platform) == "" {
		msg.Target.Platform = adapter.Name()
	}
	if strings.TrimSpace(msg.Target.ChatID) == "" {
		if msg.hasArrival {
			r.chatFor(msg.Target).arrival.skip(msg.arrival)
		}
		r.logf("gateway: dropping message without a chat id on %s", msg.Target.Platform)
		return
	}
	ch := r.chatFor(msg.Target)
	text := strings.TrimSpace(msg.Text)
	// Image-only messages are legitimate prompts: keep them.
	if text == "" && len(msg.Images) == 0 {
		if msg.hasArrival {
			ch.arrival.skip(msg.arrival)
		}
		return
	}
	// Remember the triggering message for manage-tool defaults (react/pin
	// without an explicit message target the message that asked for it). The
	// pin happens when this message's turn actually starts, not here: a
	// message admitted mid-turn (a steer, a slash command, another user's
	// queued message) must not displace the trigger of the running turn.
	ticket := msg.arrival
	if !msg.hasArrival {
		ticket = ch.arrival.take()
	}

	// Profile routing (§3.6): resolve before any command or turn needs the
	// chat's resources. Commands that do not touch resources (/stop, /steer,
	// /help, /yolo, ...) skip resolution and answer immediately; every other
	// message holds the profile lease for its whole handling, including the
	// turn. Without a resolver (no routes configured) this block is inert.
	if r.profiles != nil {
		needsProfile := true
		if strings.HasPrefix(text, "/") {
			needsProfile = commandNeedsProfileResources(strings.Fields(text)[0])
		}
		if needsProfile {
			release, ok := r.resolveChatProfile(ctx, adapter, msg, ch, ticket)
			if !ok {
				return
			}
			defer release()
		}
	}

	if strings.HasPrefix(text, "/") {
		// Commands answer immediately — a /stop must reach a running turn —
		// and release their arrival slot so queued turns proceed in order.
		// handleSlash decides per command: /skill starts a turn and keeps the
		// slot instead.
		r.handleSlash(ctx, adapter, msg, ch, text, ticket)
		return
	}
	r.runTurnAt(ctx, adapter, msg, ch, text, ticket)
}

// profileUnavailableNotice is the short reply a routed chat gets when its
// profile cannot be served (missing home, home lock, capacity, load failure,
// sandbox violation). It is rate-limited per chat; the detailed cause is
// only in the log.
const profileUnavailableNotice = "This chat's assistant profile is temporarily unavailable. Please contact the administrator."

// profileUnavailableNoticeInterval bounds how often one chat hears the
// unavailable notice.
const profileUnavailableNoticeInterval = 30 * time.Minute

// resolveChatProfile resolves the profile that serves this message, binds the
// chat to it and returns the lease release function. When ok is false the
// message has already been disposed of (ticket skipped, warning logged, and —
// for an unavailable profile — the rate-limited notice sent) and the caller
// must stop.
func (r *Router) resolveChatProfile(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, ticket uint64) (release func(), ok bool) {
	res, rel, err := r.profiles.ForChat(ctx, RouteIdentityFromMessage(msg.Target.Platform, msg))
	if err == nil && res == nil {
		err = fmt.Errorf("%w: resolver returned no resources", ErrProfileUnavailable)
	}
	if err != nil {
		ch.arrival.skip(ticket)
		if errors.Is(err, ErrRouteUnmatched) {
			// Unmatched chats are dropped silently (no reply, no session):
			// only the log notes them, without message content.
			r.logf("gateway: dropping message for unmatched %s chat %s: %v",
				msg.Target.Platform, chatIdentifierTag(msg.Target.ChatID), err)
			return nil, false
		}
		r.logf("gateway: profile unavailable for %s chat %s: %v",
			msg.Target.Platform, chatIdentifierTag(msg.Target.ChatID), err)
		if ch.profileNoticeDue(r.now()) {
			r.reply(ctx, adapter, msg.Target, profileUnavailableNotice)
		}
		return nil, false
	}
	if rel == nil {
		rel = func() {}
	}
	r.bindResolved(ch, res)
	return rel, true
}

// bindResolved points the chat at the profile the resolver returned. Chats are
// created bound to the primary resources; the first routed message rebinds
// them. Rebinding away from a different profile retires the old runner and
// process manager first (§3.6): a runner built against another home's store
// must never serve the new profile's turn.
func (r *Router) bindResolved(ch *chatState, res *Resources) {
	if ch == nil || res == nil {
		return
	}
	if r.resourcesFor(ch) == res {
		return
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.resources == res {
		return
	}
	if ch.runner != nil {
		ch.retireRunner(ch.runner)
		ch.runner = nil
		ch.setDelegate(nil)
	}
	if ch.procMgr != nil {
		ch.procMgr.CloseAll()
	}
	r.bindResources(ch, res)
}

// chatIdentifierTag renders a chat id for logs as a short non-reversible tag:
// operators can correlate messages for one chat without the log carrying the
// raw platform identifier (spec §3.5).
func chatIdentifierTag(chatID string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(chatID))
	return fmt.Sprintf("#%08x", h.Sum64()&0xffffffff)
}

// handleSlash dispatches a slash command. Every command consumes the message;
// unknown commands get a short pointer at /help instead of reaching the model.
// ticket is the message's arrival slot: everything but /skill releases it
// before answering, so a quick command cannot hold up queued turns.
func (r *Router) handleSlash(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, text string, ticket uint64) {
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	args := strings.TrimSpace(text[len(fields[0]):])

	// /skill starts a turn, so it keeps its arrival slot and holds it for the
	// whole turn: releasing it would let a message sent right after the
	// command start its turn first.
	if cmd == "/skill" {
		r.commandSkill(ctx, adapter, msg, ch, args, ticket)
		return
	}
	ch.arrival.skip(ticket)

	switch cmd {
	case "/stop":
		if ch.stopActive() {
			r.reply(ctx, adapter, msg.Target, "Stopping the active turn.")
		} else {
			r.reply(ctx, adapter, msg.Target, "No active turn to stop.")
		}
	case "/steer":
		r.commandSteer(ctx, adapter, msg, ch, args)
	case "/new", "/reset":
		r.reply(ctx, adapter, msg.Target, r.commandNew(ctx, ch, msg.Target))
	case "/status":
		r.reply(ctx, adapter, msg.Target, r.commandStatus(ctx, ch))
	case "/compress":
		r.reply(ctx, adapter, msg.Target, r.commandCompress(ctx, ch))
	case "/model":
		r.reply(ctx, adapter, msg.Target, r.commandModel(ctx, ch, msg.Target, args))
	case "/skills":
		r.reply(ctx, adapter, msg.Target, r.skillsSummary(ch))
	case "/memory":
		r.reply(ctx, adapter, msg.Target, r.memorySummary(ch))
	case "/undo":
		r.reply(ctx, adapter, msg.Target, r.commandUndo(ctx, ch, msg.Target))
	case "/retry":
		r.commandRetry(ctx, adapter, msg, ch)
	case "/export":
		r.reply(ctx, adapter, msg.Target, r.commandExport(ctx, ch, msg.Target))
	case "/effort":
		r.reply(ctx, adapter, msg.Target, r.commandEffort(ctx, ch, msg.Target, args))
	case "/yolo":
		r.reply(ctx, adapter, msg.Target, r.commandYolo(ch, args))
	case "/clear":
		r.commandClear(ctx, adapter, msg, ch, args)
	case "/btw":
		r.commandBTW(ctx, adapter, msg, ch, args)
	case "/bg":
		r.commandBG(ctx, adapter, msg, ch, args)
	case "/mcp":
		r.reply(ctx, adapter, msg.Target, r.mcpSummary(ch, args))
	case "/help", "/?":
		r.reply(ctx, adapter, msg.Target, helpText)
	default:
		r.reply(ctx, adapter, msg.Target, fmt.Sprintf("Unknown command %s. Send /help for the command list.", cmd))
	}
}

// commandSteer injects guidance into the active turn, cancelling only the
// in-flight model request so it applies immediately. When no turn is running,
// the text becomes an ordinary prompt, so guidance is never silently dropped.
func (r *Router) commandSteer(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, args string) {
	text := strings.TrimSpace(args)
	if text == "" {
		r.reply(ctx, adapter, msg.Target, "Usage: /steer <guidance for the active turn>")
		return
	}
	if ch.turnActive() {
		// Only the user who started the active turn may steer it (the same
		// guard the plain-message steer path applies); in a multi-user channel
		// anyone else must send a normal message instead.
		active := ch.currentTarget()
		if active.UserID == "" || msg.Target.UserID == "" || active.UserID != msg.Target.UserID {
			r.reply(ctx, adapter, msg.Target, "only the user who started the active turn can steer it — send a normal message to queue")
			return
		}
		if steerWindowClosed(ch) {
			// The active turn has already produced its answer; the guidance
			// would be deferred to the next turn while that answer ignores
			// it. Same rule as the no-active-turn case: run it as a prompt.
			r.runTurn(ctx, adapter, msg, ch, text)
			return
		}
	}
	if ch.steerActive(text) {
		r.ackSteerMessage(ctx, adapter, msg)
		r.reply(ctx, adapter, msg.Target, "Steering the active turn.")
		return
	}
	r.runTurn(ctx, adapter, msg, ch, text)
}

// runTurn executes one agent turn for a chat, taking a fresh arrival ticket.
// It serves callers that decide mid-message to run a turn (a /steer or /retry
// with no active turn).
func (r *Router) runTurn(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, text string) {
	r.runTurnAt(ctx, adapter, msg, ch, text, ch.arrival.take())
}

// runTurnAt executes a turn holding the message's arrival ticket: it waits
// until every earlier message in the chat has finished its turn, then holds
// both the ticket and the chat's turn lock for the whole turn.
func (r *Router) runTurnAt(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, text string, ticket uint64) {
	// A message that arrives while the chat is busy steers the active turn
	// instead of waiting behind it, matching the TUI. Steering is text-only
	// and restricted to the user who started the turn (a multi-user channel
	// must not let someone else hijack it); everyone else queues in arrival
	// order. In queue mode the sender gets their position instead.
	if len(msg.Images) == 0 && r.midTurnSteers(ch) && r.trySteerActiveTurn(ctx, adapter, msg, ch, text) {
		ch.arrival.skip(ticket)
		return
	}
	if !r.midTurnSteers(ch) && ch.turnActive() {
		if pos := ch.arrival.position(ticket); pos > 0 {
			r.reply(ctx, adapter, msg.Target, fmt.Sprintf("Queued (#%d) — the current turn is still running.", pos))
		}
	}
	ch.arrival.wait(ticket)
	defer ch.arrival.done(ticket)
	ch.mu.Lock()
	defer ch.mu.Unlock()
	r.runTurnLocked(ctx, adapter, msg, ch, text)
}

// midTurnSteers reports whether a message sent during a turn steers it (the
// default) rather than waiting for the next turn.
func (r *Router) midTurnSteers(ch *chatState) bool {
	return strings.ToLower(strings.TrimSpace(r.configFor(r.resourcesFor(ch)).Gateway.MidTurn)) != "queue"
}

// trySteerActiveTurn injects text into the chat's active turn when the sender
// is the user who started it. It reports whether the message was consumed.
func (r *Router) trySteerActiveTurn(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || !ch.turnActive() {
		return false
	}
	if steerWindowClosed(ch) {
		// The turn's answer is already being delivered: its live view was
		// closed by finish, and guidance injected now would sit in the
		// runner's pending queue until the *next* turn while the answer the
		// user is about to read ignores it. Treat this like "no active turn":
		// the message becomes its own turn instead.
		return false
	}
	active := ch.currentTarget()
	if active.UserID == "" || msg.Target.UserID == "" || active.UserID != msg.Target.UserID {
		return false
	}
	if !ch.steerActive(turnTextWithQuote(text, msg.Quoted)) {
		return false
	}
	if live := ch.currentLive(); live != nil {
		live.noteSteer(text)
	} else {
		// Non-editable platforms have no live view; acknowledge so the user
		// can see the message was injected.
		r.reply(ctx, adapter, msg.Target, "↪ steer · "+steerHead(text))
	}
	r.ackSteerMessage(ctx, adapter, msg)
	return true
}

// ackSteerMessage marks the visitor's steering message with a reaction when
// the adapter supports it (Discord). Best effort: the guidance is already in
// the running turn, so a failed reaction only costs the receipt.
func (r *Router) ackSteerMessage(ctx context.Context, adapter Adapter, msg IncomingMessage) {
	ack, ok := adapter.(AckAdapter)
	if !ok {
		return
	}
	id := msg.ackID()
	if id == "" {
		return
	}
	if err := ack.AckMessage(ctx, msg.Target, id, steerAckEmoji); err != nil {
		r.logf("gateway: steer ack reaction on %s failed: %v", msg.Target.Platform, err)
	}
}

// steerWindowClosed reports whether the chat's active turn has already
// produced its answer: liveTurn.finish closes the live view, and the runner
// consumes a steer injected after its model loop only at the start of the
// next turn. A message arriving in that window must not be swallowed as a
// steer for an answer that can no longer include it. Adapters without a live
// view cannot be checked here and keep the existing text-acknowledgement
// behaviour.
func steerWindowClosed(ch *chatState) bool {
	live := ch.currentLive()
	return live != nil && live.isClosed()
}

// isClosed reports whether the live view is finished, without l.mu.
func (l *liveTurn) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// runTurnLocked executes a turn with ch.mu already held.
func (r *Router) runTurnLocked(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, text string) {
	if ctx.Err() != nil {
		return
	}
	// A turn sent by a linked tos-ai user runs its MCP tool calls under that
	// user's own bearer token (personal data), not the shared service token.
	if msg.TOSMCPBearer != "" {
		ctx = mcp.WithBearer(ctx, msg.TOSMCPBearer)
	}
	// This message is the turn's trigger from here on: manage-tool message
	// defaults resolve to it, immune to messages arriving mid-turn.
	ch.pinInbound(msg)
	text = turnTextWithQuote(text, msg.Quoted)

	runner, err := r.ensureRunner(ctx, ch, msg.Target, true)
	if err != nil {
		r.reply(ctx, adapter, msg.Target, "Sorry — I could not start a session: "+err.Error())
		return
	}
	res := r.resourcesFor(ch)
	ch.setTarget(msg.Target)
	// A pre-turn reset leaves a one-shot note (the stored session was deleted
	// between turns); the reply below carries it.
	notice := ch.sessionNotice
	ch.sessionNotice = ""

	turnCtx, cancel := context.WithCancel(ctx)
	ch.beginTurn(runner, cancel)
	defer func() {
		cancel()
		ch.endTurn()
	}()

	typingDone := make(chan struct{})
	go r.typingLoop(turnCtx, adapter, msg.Target, r.typingInterval(res), typingDone)

	// Platforms with editable messages get a live progress message that is
	// throttled-edit while the turn runs and finalized with the answer.
	var (
		live         *liveTurn
		liveFinished bool
		sink         agent.EventSink
	)
	if editable, ok := adapter.(EditableAdapter); ok {
		live = newLiveTurn(adapter, editable, msg.Target, r.streamEditInterval(res))
		// The ledger persists the progress message id and (when enabled)
		// routes the final answer through the outbox.
		live.ledger = r
		ch.setLive(live)
		live.begin(turnCtx)
		defer func() {
			if !liveFinished {
				live.stopWorker()
			}
		}()
		sink = live.handle
	}

	turnStarted := r.now()
	result, runErr := r.runTurnWithRecovery(turnCtx, runner, text, imageParts(msg.Images), sink)

	cancel() // stop the typing loop before replying
	select {
	case <-typingDone:
	case <-time.After(typingStopGrace):
	}

	replyText := turnReply(result, runErr)
	failure := failureHead(runErr)
	// A session deleted mid-turn can surface as ErrSessionMissing (message
	// writes) or ErrNotFound (usage recording also requires the parent row).
	// Verify the row itself so both shapes reset the chat instead of leaving a
	// runner that can never persist again.
	goneSession := errors.Is(runErr, store.ErrSessionMissing)
	if !goneSession && runErr != nil {
		if missing, err := r.runnerSessionGone(ctx, ch, runner); err == nil && missing {
			goneSession = true
		}
	}
	if goneSession {
		// The chat's stored session was deleted while this process still held
		// it (typically `go-agent sessions delete` against the same database).
		// The cached runner can never persist again — messages.session_id
		// references sessions(id) — so reset the chat now and say so, instead
		// of failing every later message with FK 787.
		r.resetDeletedSession(ch, runner)
		replyText = deletedSessionReply(runner.SessionID())
		failure = "stored session deleted; chat reset"
	} else {
		replyText = notice + replyText
	}
	if live != nil {
		liveFinished = true
		// A gone-session reset is a recovered outcome, not a failure: the
		// reply explains what happened, so the progress record must not stay
		// in its failed style.
		delivered := live.finish(ctx, replyText, msg.ID, runErr != nil && !goneSession, failure)
		// A successful answer gets the optional 👍/👎 prompt (Discord). The
		// prompt is a separate message because the answer itself travels
		// through the text-only delivery outbox; it waits until the answer is
		// actually in the channel (a pending outbox retry is not).
		if shouldPromptFeedback(runErr, goneSession, delivered) {
			r.promptFeedback(ctx, adapter, msg.Target, FeedbackTurn{
				Question:  text,
				SessionID: runner.SessionID(),
				Tools:     live.toolNames(),
				TurnMS:    r.now().Sub(turnStarted).Milliseconds(),
			})
		}
		return
	}
	r.replyFinal(ctx, adapter, msg.Target, replyText, msg.ID)
}

// collapseQuoteLine collapses every whitespace run (newlines included) to one
// space, so sender-controlled quote text — captions, filenames, names — cannot
// introduce line structure into the prompt.
func collapseQuoteLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// quoteAuthorLabel renders the author part of the "[replying to ...]" line.
// Named authors are wrapped in quotes so a display name can never be read as
// one of the unquoted role phrases ("the bot", "someone") — a group member
// whose WhatsApp push name is literally "the bot" still renders as a quoted
// name. Brackets and quotes are stripped and the name is collapsed to one
// line and clipped, so a remote-controlled name cannot inject prompt
// structure into the block.
func quoteAuthorLabel(quoted *QuotedMessage) string {
	name := strings.Map(func(r rune) rune {
		switch r {
		case '[', ']', '"':
			return -1
		}
		return r
	}, quoted.Author)
	name = clipRunes(collapseQuoteLine(name), 80)
	if name == "" {
		if quoted.Bot {
			return "the bot"
		}
		return "someone"
	}
	label := `"` + name + `"`
	if quoted.Bot {
		label += " (bot)"
	}
	return label
}

// turnTextWithQuote prepends the message being replied to, so the agent can
// resolve what the user's "this" or "it" points at even in a fresh session
// with no conversation history. The adapter already truncated the quote.
func turnTextWithQuote(text string, quoted *QuotedMessage) string {
	if quoted == nil {
		return text
	}
	var b strings.Builder
	b.WriteString("[replying to ")
	b.WriteString(quoteAuthorLabel(quoted))
	if !quoted.Timestamp.IsZero() {
		b.WriteString(" at ")
		b.WriteString(quoted.Timestamp.UTC().Format("2006-01-02 15:04 UTC"))
	}
	b.WriteString("]\n")
	b.WriteString(quoted.Text)
	b.WriteString("\n\n[my reply]\n")
	b.WriteString(text)
	return b.String()
}

// runTurnWithRecovery runs one turn, converting a panic in the agent loop
// into an ordinary turn error. Without it a panic would crash the process and
// leave the chat's live progress message stuck at "working" forever; as an
// error the normal failure path finalizes that message, reports the failure
// to the user, and the bot keeps serving other chats.
func (r *Router) runTurnWithRecovery(ctx context.Context, runner *agent.SessionRunner, text string, images []llm.ImagePart, sink agent.EventSink) (result *agent.TurnResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			r.logf("gateway: turn panic: %v\n%s", p, debug.Stack())
			result = nil
			err = fmt.Errorf("internal error: %v", p)
		}
	}()
	return runner.RunTurnWithMedia(ctx, text, images, sink)
}

// imageParts converts adapter attachments into provider-neutral image parts.
func imageParts(images []ImageAttachment) []llm.ImagePart {
	if len(images) == 0 {
		return nil
	}
	out := make([]llm.ImagePart, 0, len(images))
	for _, img := range images {
		out = append(out, llm.ImagePart{
			MIMEType: img.MIMEType,
			Data:     img.Data,
			Filename: img.Filename,
		})
	}
	return out
}

// typingLoop reports typing immediately and then every interval until ctx
// ends.
func (r *Router) typingLoop(ctx context.Context, adapter Adapter, target Target, interval time.Duration, done chan<- struct{}) {
	defer close(done)
	if ctx.Err() != nil {
		return
	}
	_ = adapter.SendTyping(ctx, target)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = adapter.SendTyping(ctx, target)
		}
	}
}

// turnReply renders the message sent back to the chat for one turn.
func turnReply(result *agent.TurnResult, err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "Turn stopped."
	case err != nil:
		if result != nil {
			if text := strings.TrimSpace(result.FinalText); text != "" {
				return text + "\n\n(turn ended with an error: " + err.Error() + ")"
			}
		}
		return "Sorry — that turn failed: " + err.Error()
	case result != nil && strings.TrimSpace(result.FinalText) != "":
		return result.FinalText
	case result != nil && result.ToolCallsExecuted > 0:
		return fmt.Sprintf("Done — %d tool call(s) completed.", result.ToolCallsExecuted)
	default:
		return "Done."
	}
}

// failureHead is the short reason shown in a failed process record.
func failureHead(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "stopped"
	}
	return toolfmt.Fit(toolfmt.Sanitize(err.Error()), liveSummaryCells, toolfmt.Text)
}

// deletedSessionReply explains the reset after the chat's stored session was
// deleted underneath the running gateway process.
func deletedSessionReply(sessionID string) string {
	return fmt.Sprintf("This chat's stored session (%s) was deleted while the chat was active "+
		"(for example by `go-agent sessions delete`), so this turn could not be saved. "+
		"The chat has been reset — your next message starts a fresh session.",
		shortSessionID(sessionID))
}

// resetDeletedSession retires a chat's cached runner after its stored session
// row vanished. The runner cannot persist messages any more, so keeping it
// would fail every later turn on the foreign key. ch.mu must be held.
func (r *Router) resetDeletedSession(ch *chatState, runner *agent.SessionRunner) {
	if runner == nil || ch.runner != runner {
		return
	}
	r.logf("gateway: chat %s: stored session %s was deleted; resetting the chat",
		ch.key, shortSessionID(runner.SessionID()))
	ch.retireRunner(runner)
	ch.runner = nil
	ch.setDelegate(nil)
}

// runnerSessionGone reports whether the runner's stored session row has been
// deleted by another process. A nil store or runner counts as alive.
func (r *Router) runnerSessionGone(ctx context.Context, ch *chatState, runner *agent.SessionRunner) (bool, error) {
	st := r.resourcesFor(ch).Store
	if st == nil || runner == nil {
		return false, nil
	}
	exists, err := st.SessionExists(ctx, runner.SessionID())
	if err != nil {
		return false, err
	}
	return !exists, nil
}

// noteDeletedSession retires a cached runner whose stored session was found
// deleted between turns and records a one-shot notice for the next reply, so
// the turn runs in a fresh session without wasting a message on the foreign
// key. ch.mu must be held.
func (r *Router) noteDeletedSession(ch *chatState, runner *agent.SessionRunner) {
	if runner == nil || ch.runner != runner {
		return
	}
	r.logf("gateway: chat %s: stored session %s is gone; starting a fresh session",
		ch.key, shortSessionID(runner.SessionID()))
	ch.retireRunner(runner)
	ch.runner = nil
	ch.setDelegate(nil)
	ch.sessionNotice = fmt.Sprintf(
		"(This chat's previous stored session (%s) was deleted; this reply runs in a fresh session.)\n\n",
		shortSessionID(runner.SessionID()))
}

// ---------------------------------------------------------------------------
// live turn progress
// ---------------------------------------------------------------------------

// liveToolStatus is one tool line in the live progress view.
type liveToolStatus struct {
	id      string
	name    string
	summary string
	kind    toolfmt.Kind
	done    bool
	status  toolfmt.Status
	elapsed time.Duration
	// note is the short failure reason shown after "—" (exit 1, timed out, …).
	note string
}

// liveLedger persists a live turn's progress message id and delivers its
// final answer. *Router implements it; a nil ledger (direct liveTurn
// constructions in tests) keeps the pre-outbox behavior exactly.
type liveLedger interface {
	recordLive(ctx context.Context, target Target, messageID string) int64
	closeLive(ctx context.Context, rowID int64, cleaned bool)
	deliverFinal(ctx context.Context, adapter Adapter, target Target, text, replyTo string) (enqueued, deliveredNow bool)
}

// liveTurn keeps one editable "working" message up to date while a turn runs.
// Updates are coalesced and throttled to at most one edit per interval so a
// fast token stream cannot exhaust a platform's message-edit rate limit.
type liveTurn struct {
	adapter  Adapter
	editable EditableAdapter
	target   Target
	started  time.Time
	interval time.Duration
	ctx      context.Context

	mu        sync.Mutex
	messageID string
	createErr error
	tools     []liveToolStatus
	// toolSeen/toolSeenSet record every distinct tool name of the turn in
	// first-use order, independent of the capped display window, for the
	// feedback row. toolTotal counts every tool call in the turn, including
	// the ones the capped window no longer shows.
	toolSeen    []string
	toolSeenSet map[string]bool
	toolTotal   int
	// seen records the ToolCallIDs observed in this turn. An end event for a
	// call whose start already fell out of the capped window must not count
	// (and display) the call a second time.
	seen   map[string]bool
	steers []string
	// forceEdit asks the next publish to skip the edit interval once: a
	// steering receipt must be visible right away, not on a later throttled
	// tick. Guarded by mu.
	forceEdit bool
	streamed  strings.Builder
	lastBody  string
	lastEdit  time.Time
	// backoff grows after a failed edit (typically a platform rate limit) and
	// decays on the next success, so a throttled adapter is retried less and
	// less aggressively instead of hammering the same bucket.
	backoff time.Duration
	closed  bool

	kick     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	now      func() time.Time

	// ledger, when non-nil, persists the live progress row and routes the
	// final answer through the outbox. liveRowID is 0 when persistence
	// failed; the turn then behaves as before.
	ledger    liveLedger
	liveRowID int64
}

// newLiveTurn prepares a live view. begin must be called before the turn runs.
func newLiveTurn(adapter Adapter, editable EditableAdapter, target Target, interval time.Duration) *liveTurn {
	if interval <= 0 {
		interval = DefaultStreamEditInterval
	}
	now := time.Now
	return &liveTurn{
		adapter:  adapter,
		editable: editable,
		target:   target,
		started:  now(),
		interval: interval,
		seen:     make(map[string]bool),
		kick:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		now:      now,
	}
}

// begin sends the initial placeholder message synchronously and starts the
// edit worker. When the send fails the turn falls back to a plain SendText at
// finish.
func (l *liveTurn) begin(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	l.ctx = ctx
	placeholder := l.thinkingLine(l.now())
	id, err := l.editable.SendTextReturningID(ctx, l.target, placeholder)
	l.mu.Lock()
	if err != nil {
		l.createErr = err
	} else {
		l.messageID = id
		l.lastBody = placeholder
		l.lastEdit = l.now()
	}
	l.mu.Unlock()
	if l.ledger != nil && err == nil && id != "" {
		// Persist the progress message so a restart can remove a message this
		// process never finished. Detached from turn cancellation (M3).
		l.liveRowID = l.ledger.recordLive(ctx, l.target, id)
	}
	l.wg.Add(1)
	go l.run()
}

// handle consumes one agent event. It never blocks the turn on the network.
func (l *liveTurn) handle(ev agent.Event) {
	l.mu.Lock()
	// Remember tool usage for the feedback row even when the live view never
	// came up (createErr): the answer can still reach the channel later.
	if ev.Type == agent.EventToolStart || ev.Type == agent.EventToolEnd {
		l.noteToolNameLocked(ev.ToolName)
	}
	if l.closed || l.createErr != nil {
		l.mu.Unlock()
		return
	}
	switch ev.Type {
	case agent.EventToolStart:
		analysis := toolfmt.Analyze(ev.ToolName, ev.ToolArgs)
		l.seen[toolKey(ev.ToolCallID, ev.ToolName)] = true
		l.appendToolLocked(liveToolStatus{
			id:      ev.ToolCallID,
			name:    ev.ToolName,
			summary: analysis.Summary,
			kind:    analysis.Kind,
			status:  toolfmt.Running,
		})
	case agent.EventToolEnd:
		status := liveToolStatus{
			id:      ev.ToolCallID,
			name:    ev.ToolName,
			done:    true,
			status:  toolfmt.EndStatus(ev.ToolName, ev.ToolOutput, ev.ToolErr),
			elapsed: ev.ToolDuration,
		}
		if status.status == toolfmt.Failed || status.status == toolfmt.Cancelled {
			status.note = toolFailureNote(ev)
		}
		replaced := false
		for i := len(l.tools) - 1; i >= 0; i-- {
			if l.tools[i].done {
				continue
			}
			// The call id is authoritative; some providers end without one,
			// so fall back to the newest unfinished line for the same tool.
			if ev.ToolCallID != "" && l.tools[i].id != ev.ToolCallID {
				continue
			}
			if ev.ToolCallID == "" && l.tools[i].name != ev.ToolName {
				continue
			}
			status.summary = l.tools[i].summary
			status.kind = l.tools[i].kind
			l.tools[i] = status
			replaced = true
			break
		}
		if !replaced {
			key := toolKey(ev.ToolCallID, ev.ToolName)
			if !l.seen[key] {
				// No start was ever observed for this call; count and show it.
				l.seen[key] = true
				analysis := toolfmt.Analyze(ev.ToolName, ev.ToolArgs)
				status.summary = analysis.Summary
				status.kind = analysis.Kind
				l.appendToolLocked(status)
			}
			// Otherwise the start already counted this call and its line has
			// scrolled out of the capped window; counting it again would
			// double the reported tool total.
		}
	case agent.EventTextDelta:
		if ev.Text != "" {
			l.streamed.WriteString(ev.Text)
		}
	default:
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()

	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// toolKey identifies one tool call for the live view's duplicate suppression.
// The call id is authoritative; providers that omit it fall back to the tool
// name, matching how start and end events pair in that case.
func toolKey(callID, name string) string {
	if callID != "" {
		return "id:" + callID
	}
	return "name:" + name
}

// appendToolLocked adds a status line and caps the visible window. l.mu must
// be held.
func (l *liveTurn) appendToolLocked(status liveToolStatus) {
	l.toolTotal++
	l.tools = append(l.tools, status)
	if len(l.tools) > liveToolLines {
		l.tools = append([]liveToolStatus(nil), l.tools[len(l.tools)-liveToolLines:]...)
	}
}

// noteToolNameLocked records one tool name in first-use order for the
// feedback row, independent of the capped display window. l.mu must be held.
func (l *liveTurn) noteToolNameLocked(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	if l.toolSeenSet == nil {
		l.toolSeenSet = make(map[string]bool)
	}
	if l.toolSeenSet[name] || len(l.toolSeen) >= 20 {
		return
	}
	l.toolSeenSet[name] = true
	l.toolSeen = append(l.toolSeen, name)
}

// toolNames returns every distinct tool name the turn used, in first-use
// order, capped at the feedback contract's 20-name limit. Post-turn
// decoration uses it; safe after finish.
func (l *liveTurn) toolNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.toolSeen...)
}

// noteSteer records one steering message for the live view. The caller has
// already injected the text into the runner.
func (l *liveTurn) noteSteer(text string) {
	head := steerHead(text)
	if head == "" {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.steers = append(l.steers, head)
	if len(l.steers) > liveMaxSteerLines {
		l.steers = append([]string(nil), l.steers[len(l.steers)-liveMaxSteerLines:]...)
	}
	l.forceEdit = true
	l.mu.Unlock()
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// run publishes throttled edits until the turn finishes.
func (l *liveTurn) run() {
	defer l.wg.Done()
	// The thinking header's elapsed label advances without any agent event,
	// so the worker also wakes on a coarse one-second tick. publish() edits
	// only when the rendered body actually changed.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-l.kick:
		case <-ticker.C:
		}

		// An edit may be due now, or only after the throttle interval. The
		// wait is interruptible: a steer arriving mid-wait sets forceEdit and
		// kicks, and its receipt must not sit out the rest of the interval.
	due:
		for {
			l.mu.Lock()
			force := l.forceEdit
			l.forceEdit = false
			wait := l.interval + l.backoff - l.now().Sub(l.lastEdit)
			if force && l.backoff == 0 {
				// A steer receipt bypasses the throttle once. While backing
				// off (the platform is rate-limiting us) the normal wait
				// still holds.
				wait = 0
			}
			closed := l.closed
			l.mu.Unlock()
			if closed {
				return
			}
			if wait <= 0 {
				break due
			}
			timer := time.NewTimer(wait)
			select {
			case <-l.done:
				timer.Stop()
				return
			case <-l.kick:
				timer.Stop()
				continue due
			case <-timer.C:
				break due
			}
		}
		l.publish()
	}
}

// publish edits the live message with the newest view if it changed.
func (l *liveTurn) publish() {
	l.mu.Lock()
	if l.closed || l.createErr != nil || l.messageID == "" {
		l.mu.Unlock()
		return
	}
	body := l.renderLocked()
	last := l.lastBody
	messageID := l.messageID
	if body == "" || body == last {
		l.mu.Unlock()
		return
	}
	l.lastEdit = l.now()
	editCtx := l.ctx
	l.mu.Unlock()
	if editCtx == nil {
		editCtx = context.Background()
	}
	if err := l.editable.EditText(editCtx, l.target, messageID, body); err == nil {
		l.mu.Lock()
		l.lastBody = body
		l.backoff = 0
		l.mu.Unlock()
		return
	}
	l.mu.Lock()
	// Exponential backoff on failure: start at 3s and cap at 30s. Resetting
	// lastEdit makes the next attempt wait at least interval+backoff even when
	// events keep arriving.
	l.lastEdit = l.now()
	switch {
	case l.backoff == 0:
		l.backoff = 3 * time.Second
	case l.backoff < 30*time.Second:
		l.backoff *= 2
		if l.backoff > 30*time.Second {
			l.backoff = 30 * time.Second
		}
	}
	l.mu.Unlock()
}

// thinkingLine is the "no events yet" header shown while the model thinks.
// It deliberately carries no model name: the chat already chose one, and the
// placeholder is transient chrome, not a status report.
func (l *liveTurn) thinkingLine(now time.Time) string {
	line := fmt.Sprintf("🧠 thinking · %s", toolfmt.LiveDuration(now.Sub(l.started)))
	return limitLiveRunes(line, liveEditMaxRunes)
}

// renderLocked builds the current live view, redacted and clipped to one
// editable message while keeping the header and tool lines visible. l.mu must
// be held.
func (l *liveTurn) renderLocked() string {
	now := l.now()
	if len(l.tools) == 0 && len(l.steers) == 0 && l.streamed.Len() == 0 {
		return l.thinkingLine(now)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "⚙️ working · %s · %d %s",
		toolfmt.LiveDuration(now.Sub(l.started)), l.toolTotal, pluralCount(l.toolTotal, "tool", "tools"))
	for _, steer := range l.steers {
		b.WriteString("\n↪ steer · ")
		b.WriteString(steer)
	}
	if earlier := l.toolTotal - len(l.tools); earlier > 0 {
		fmt.Fprintf(&b, "\n… +%d earlier", earlier)
	}
	for _, status := range l.tools {
		b.WriteString("\n")
		b.WriteString(renderLiveTool(status))
	}
	body := b.String()
	if text := strings.TrimSpace(l.streamed.String()); text != "" {
		const sep = "\n\n──────────────\n"
		budget := liveEditMaxRunes - len([]rune(body)) - len([]rune(sep))
		if budget > 16 {
			body += sep + tailRunes(text, budget)
		}
	}
	return limitLiveRunes(redact.Redact(body), liveEditMaxRunes)
}

// renderLiveTool renders one tool line:
//
//	✓ terminal · `go test ./...` (1.2s)
//	🔧 search_files · `"ClassifyGoCode" in internal/tools` …
//	✗ terminal · `go test ./...` — exit 1
func renderLiveTool(st liveToolStatus) string {
	name := toolfmt.Sanitize(st.name)
	if name == "" {
		name = "tool"
	}
	glyph := "✓"
	switch st.status {
	case toolfmt.Running:
		glyph = "🔧"
	case toolfmt.Failed, toolfmt.Cancelled:
		glyph = "✗"
	}
	line := glyph + " " + name
	summary := strings.ReplaceAll(toolfmt.Sanitize(st.summary), "`", "")
	summary = toolfmt.Fit(summary, liveSummaryCells, st.kind)
	if summary != "" {
		line += " · `" + summary + "`"
	}
	if !st.done {
		return line + " …"
	}
	if st.status == toolfmt.Failed || st.status == toolfmt.Cancelled {
		if st.note != "" {
			line += " — " + st.note
		}
		return line
	}
	if st.elapsed > 0 {
		line += " (" + toolfmt.Duration(st.elapsed) + ")"
	}
	return line
}

// toolFailureNote extracts a short failure reason from the event: the tool
// error, or the authoritative status line of a whitelisted execution tool.
// The status may not be the first line (delegate_task prints its aggregate
// status on the second line, agent_manage after "job:"), so a short scan
// mirrors toolfmt's sniffing before falling back to the first line.
func toolFailureNote(ev agent.Event) string {
	if ev.ToolErr != nil {
		return toolfmt.Fit(toolfmt.Sanitize(ev.ToolErr.Error()), liveSummaryCells, toolfmt.Text)
	}
	scanned, firstLine := 0, ""
	for _, raw := range strings.Split(ev.ToolOutput, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		scanned++
		if scanned > 8 {
			break
		}
		if rest, ok := strings.CutPrefix(line, "status:"); ok {
			rest = strings.TrimSpace(rest)
			switch {
			case strings.HasPrefix(rest, "exited with code"):
				return "exit " + strings.TrimSpace(strings.TrimPrefix(rest, "exited with code"))
			case strings.HasPrefix(rest, "timed out"):
				return "timed out"
			case strings.HasPrefix(rest, "canceled"), strings.HasPrefix(rest, "cancelled"):
				return "cancelled"
			case strings.HasPrefix(rest, "failed"):
				return "failed"
			}
			return toolfmt.Fit(toolfmt.Sanitize(line), liveSummaryCells, toolfmt.Text)
		}
		if firstLine == "" {
			firstLine = line
		}
	}
	if firstLine != "" {
		return toolfmt.Fit(toolfmt.Sanitize(firstLine), liveSummaryCells, toolfmt.Text)
	}
	return "failed"
}

// steerHead clips a steering message for one line of the live view.
func steerHead(text string) string {
	text = strings.TrimSpace(toolfmt.Sanitize(text))
	if text == "" {
		return ""
	}
	return toolfmt.Fit(text, liveSummaryCells, toolfmt.Text)
}

func pluralCount(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// tailRunes returns the last max runes of s, prefixed with an ellipsis line
// when text was dropped.
func tailRunes(s string, max int) string {
	runes := []rune(s)
	if max <= 0 {
		return ""
	}
	if len(runes) <= max {
		return s
	}
	const prefix = "…\n"
	keep := max - len([]rune(prefix))
	if keep <= 0 {
		return string(runes[len(runes)-max:])
	}
	return prefix + string(runes[len(runes)-keep:])
}

// limitLiveRunes keeps the head of s within max runes.
func limitLiveRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return ""
	}
	return string(runes[:max-1]) + "…"
}

// stopWorker stops the background edit worker idempotently.
func (l *liveTurn) stopWorker() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.stopOnce.Do(func() { close(l.done) })
	l.wg.Wait()
}

// finish stops the worker, turns the live message into a process record (no
// answer preview left behind), and sends the answer as a new message — as a
// reply to the triggering message when the adapter supports message
// references. On a failed final edit the progress message is deleted or
// replaced with a warning so no "working…" residue survives.
//
// The return value reports whether the answer is in the channel now: a final
// answer queued through the outbox whose first attempt failed only arrives on
// a retry, and decorations (the feedback prompt) must wait for it.
func (l *liveTurn) finish(ctx context.Context, finalText, replyTo string, failed bool, reason string) bool {
	l.stopWorker()
	l.mu.Lock()
	messageID := l.messageID
	createErr := l.createErr
	record := l.processRecordLocked(failed, reason)
	l.mu.Unlock()

	finalText = redact.Redact(finalText)
	if strings.TrimSpace(finalText) == "" {
		finalText = "Done."
	}

	if createErr == nil && messageID != "" {
		if err := l.editable.EditText(ctx, l.target, messageID, record); err != nil {
			// The in-place edit failed. Only a successful cleanup closes the
			// ledger row; when both delete and the warning edit fail, the row
			// stays live so the restart sweep retries it.
			if l.cleanupProgress(ctx, messageID) {
				l.closeLive(ctx, true)
			}
		} else {
			l.closeLive(ctx, false)
		}
	}
	return l.sendFinal(ctx, finalText, replyTo)
}

// closeLive marks the ledger's progress row done (cleaned=false) or cleaned
// (cleaned=true). Row id 0 (persistence failed) is a no-op.
func (l *liveTurn) closeLive(ctx context.Context, cleaned bool) {
	if l.ledger == nil || l.liveRowID == 0 {
		return
	}
	l.ledger.closeLive(ctx, l.liveRowID, cleaned)
}

// processRecordLocked builds the finished process record. l.mu must be held.
func (l *liveTurn) processRecordLocked(failed bool, reason string) string {
	var b strings.Builder
	if failed {
		reason = strings.TrimSpace(toolfmt.Sanitize(reason))
		if reason == "" {
			reason = "the turn ended with an error"
		}
		fmt.Fprintf(&b, "✗ failed · %s", reason)
	} else {
		elapsed := toolfmt.Duration(l.now().Sub(l.started))
		if l.toolTotal > 0 {
			fmt.Fprintf(&b, "✅ done · %d %s · %s", l.toolTotal, pluralCount(l.toolTotal, "tool", "tools"), elapsed)
		} else {
			fmt.Fprintf(&b, "✅ done · %s", elapsed)
		}
	}
	for _, steer := range l.steers {
		b.WriteString("\n↪ steer · ")
		b.WriteString(steer)
	}
	if earlier := l.toolTotal - len(l.tools); earlier > 0 {
		fmt.Fprintf(&b, "\n… +%d earlier", earlier)
	}
	for _, status := range l.tools {
		b.WriteString("\n")
		b.WriteString(renderLiveTool(status))
	}
	return limitLiveRunes(redact.Redact(b.String()), liveEditMaxRunes)
}

// cleanupProgress removes or neutralizes a progress message whose final edit
// failed. It reports whether the message is now gone or neutralized.
func (l *liveTurn) cleanupProgress(ctx context.Context, messageID string) bool {
	if deleter, ok := l.adapter.(DeleteAdapter); ok {
		if err := deleter.DeleteText(ctx, l.target, messageID); err == nil {
			return true
		}
	}
	return l.editable.EditText(ctx, l.target, messageID, liveRestartNotice) == nil
}

// sendFinal delivers the answer as a new message. The first chunk carries the
// reply reference; the rest are plain follow-ups. Adapters without reply
// support (or messages without an ID, such as cron pushes) fall back to a
// normal SendText. With a ledger the answer goes through the outbox, which
// retries when the platform send fails and never sends twice from here.
//
// It reports whether the answer is in the channel after this call: false when
// the outbox owns a pending retry (or the direct send failed).
func (l *liveTurn) sendFinal(ctx context.Context, text, replyTo string) bool {
	if l.ledger != nil {
		if enqueued, deliveredNow := l.ledger.deliverFinal(ctx, l.adapter, l.target, text, replyTo); enqueued {
			return deliveredNow
		}
	}
	chunks := ChunkText(text, liveEditMaxRunes)
	if len(chunks) == 0 {
		chunks = []string{text}
	}
	if replyTo != "" {
		if reply, ok := l.adapter.(ReplyAdapter); ok {
			if err := reply.SendTextReply(ctx, l.target, replyTo, chunks[0]); err == nil {
				for _, chunk := range chunks[1:] {
					if strings.TrimSpace(chunk) == "" {
						continue
					}
					if err := l.adapter.SendText(ctx, l.target, chunk); err != nil {
						// The head of the answer is already in the channel.
						return true
					}
				}
				return true
			}
		}
	}
	return l.adapter.SendText(ctx, l.target, text) == nil
}

// ensureRunner returns the chat's runner for a turn. On first use it resumes
// the chat's most recent persisted session. resetIdle enables the
// gateway.session_reset_seconds policy: when the chat's stored session has
// been inactive longer than the window, the conversation starts a fresh
// session instead of resuming the old one (read-only commands pass false so
// they keep acting on the existing session). ch.mu must be held.
func (r *Router) ensureRunner(ctx context.Context, ch *chatState, target Target, resetIdle bool) (*agent.SessionRunner, error) {
	// resetFresh marks a chat whose cached runner's stored session was
	// deleted: the recovery starts a new session instead of resuming whatever
	// older session the chat still has. FindLatestSessionByExternalChat would
	// happily return an earlier session (for example the one a previous /new
	// left behind, or an archived one), silently resurrecting a conversation
	// the user already moved on from while the one-shot notice promises a
	// fresh session.
	resetFresh := false
	window := time.Duration(0)
	res := r.resourcesFor(ch)
	if resetIdle {
		window = r.sessionResetWindow(res)
	}
	if ch.runner != nil {
		gone, err := r.runnerSessionGone(ctx, ch, ch.runner)
		if err != nil {
			return nil, fmt.Errorf("check session: %w", err)
		}
		if gone {
			// The stored session was deleted while the chat was idle: reset
			// before the turn so the user does not lose a message to the
			// foreign key.
			r.noteDeletedSession(ch, ch.runner)
			resetFresh = true
		} else {
			if window > 0 {
				if idle, expired := r.sessionIdleFor(ctx, res, ch.runner.SessionID(), window); expired {
					if hasLiveBackgroundJobs(ch.runner) {
						// A background job is still working in this session.
						// Retiring the runner would strand the job where
						// agent_manage can no longer list, steer or cancel it;
						// the reset waits until the jobs finish.
						return ch.runner, nil
					}
					r.noteIdleReset(ch, ch.runner.SessionID(), idle)
					resetFresh = true
				}
			}
			if !resetFresh {
				return ch.runner, nil
			}
		}
	}
	if res.Store == nil {
		return nil, errors.New("router has no store")
	}

	resumeID := ""
	if !resetFresh {
		sess, err := res.Store.FindLatestSessionByExternalChat(ctx, ch.platform, ch.chatID)
		switch {
		case err == nil && sess != nil:
			if window > 0 {
				if idle := r.now().Sub(sess.UpdatedAt); idle >= window {
					r.noteIdleReset(ch, sess.ID, idle)
				} else {
					resumeID = sess.ID
				}
			} else {
				resumeID = sess.ID
			}
		case errors.Is(err, store.ErrNotFound):
			// Fresh chat: start a new session.
		case err != nil:
			return nil, fmt.Errorf("find session: %w", err)
		}
	}

	runner, err := r.createRunner(ctx, ch, resumeID)
	if err != nil && resumeID != "" && errors.Is(err, store.ErrNotFound) {
		// The session was deleted between the lookup and the load: start a
		// fresh one instead of failing the message.
		runner, err = r.createRunner(ctx, ch, "")
	}
	if err != nil {
		return nil, err
	}
	ch.runner = runner
	return runner, nil
}

// sessionResetWindow returns the resolved home's configured idle-reset window,
// or 0 when the feature is off (the default).
func (r *Router) sessionResetWindow(res *Resources) time.Duration {
	seconds := r.configFor(res).Gateway.SessionResetSeconds
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// sessionIdleFor reports how long the stored session has been inactive and
// whether that reaches the idle-reset window. A session row that cannot be
// read (deleted concurrently) is not treated as idle-expired; the
// gone-session path handles those.
func (r *Router) sessionIdleFor(ctx context.Context, res *Resources, sessionID string, window time.Duration) (time.Duration, bool) {
	if res.Store == nil {
		return 0, false
	}
	sess, err := res.Store.GetSession(ctx, sessionID)
	if err != nil {
		return 0, false
	}
	idle := r.now().Sub(sess.UpdatedAt)
	return idle, idle >= window
}

// hasLiveBackgroundJobs reports whether the runner still has background
// subagent jobs in flight. An idle reset retires the runner and rebinds the
// chat's delegate, which would strand those jobs where agent_manage can no
// longer list, steer or cancel them; the reset waits until they finish.
func hasLiveBackgroundJobs(runner *agent.SessionRunner) bool {
	if runner == nil {
		return false
	}
	jobs := runner.AgentJobs()
	return jobs != nil && jobs.LiveCount() > 0
}

// noteIdleReset retires the chat's cached runner (when one is live) and
// records a one-shot notice: the conversation was inactive long enough that
// this turn starts a fresh session. ch.mu must be held.
func (r *Router) noteIdleReset(ch *chatState, sessionID string, idle time.Duration) {
	r.logf("gateway: chat %s: session %s idle for %s; starting a fresh session",
		ch.key, shortSessionID(sessionID), idle.Round(time.Second))
	if ch.runner != nil {
		ch.retireRunner(ch.runner)
		ch.runner = nil
		ch.setDelegate(nil)
	}
	ch.sessionNotice = fmt.Sprintf(
		"(This chat was idle for %s; this message starts a new session.)\n\n",
		idle.Round(time.Second))
}

// ensureExistingRunner returns the chat's runner, resuming a persisted session
// if one exists, or (nil, nil) if the chat has never had a session. ch.mu must be held.
func (r *Router) ensureExistingRunner(ctx context.Context, ch *chatState) (*agent.SessionRunner, error) {
	if ch.runner != nil {
		gone, err := r.runnerSessionGone(ctx, ch, ch.runner)
		if err != nil {
			return nil, fmt.Errorf("check session: %w", err)
		}
		if !gone {
			return ch.runner, nil
		}
		r.noteDeletedSession(ch, ch.runner)
		// Do not fall back to an older session of this chat: the chat has no
		// live session until the next message creates a fresh one (see
		// ensureRunner for why resuming an older one is wrong).
		return nil, nil
	}
	res := r.resourcesFor(ch)
	if res.Store == nil {
		return nil, nil
	}
	sess, err := res.Store.FindLatestSessionByExternalChat(ctx, ch.platform, ch.chatID)
	if errors.Is(err, store.ErrNotFound) || sess == nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find session: %w", err)
	}
	runner, err := r.createRunner(ctx, ch, sess.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Deleted between the lookup and the load.
			return nil, nil
		}
		return nil, err
	}
	ch.runner = runner
	return runner, nil
}

// createRunner builds a session runner for the chat from the chat's bound
// resources, optionally resuming resumeID. ch.mu must be held.
func (r *Router) createRunner(ctx context.Context, ch *chatState, resumeID string) (*agent.SessionRunner, error) {
	res := r.resourcesFor(ch)
	cfg := r.configFor(res)
	if res.Store == nil {
		return nil, errors.New("router has no store")
	}

	providerKind := cfg.Provider
	model := cfg.Model
	if resumeID != "" {
		sess, err := res.Store.GetSession(ctx, resumeID)
		if err != nil {
			return nil, fmt.Errorf("load session %s: %w", resumeID, err)
		}
		if p := strings.TrimSpace(sess.Provider); p != "" {
			providerKind = p
		}
		if m := strings.TrimSpace(sess.Model); m != "" {
			model = m
		}
	}

	provider, err := r.factoryFor(res)(providerKind, model)
	if err != nil {
		return nil, fmt.Errorf("create provider %s/%s: %w", providerKind, model, err)
	}

	var holderMu sync.Mutex
	var holder *agent.SessionRunner
	runnerCfg := agent.RunnerConfig{
		Config:              cfg,
		Paths:               res.Paths,
		Store:               res.Store,
		Memory:              res.Memory,
		SkillsLoader:        res.SkillsLoader,
		SkillsManager:       res.SkillsManager,
		ReviewMemory:        res.ReviewMemory,
		ReviewSkillsManager: res.ReviewSkills,
		Provider:            provider,
		Hooks:               res.Hooks,
		Guard:               ch.guard,
		ProcessManager:      ch.procMgr,
		Backend:             res.Backend,
		Env:                 res.Env,
		WorkingDir:          res.WorkingDir,
		Source:              ch.platform,
		ExternalChatID:      ch.chatID,
		// turnReply sends only the turn's last assistant text to the chat:
		// a closing follow-up question is the reply, not a check-in to
		// auto-answer (auto-continuing would replace the answer with the
		// continuation).
		DisableAutoContinue: true,
	}
	var agentJobs *agent.AsyncAgentManager
	if len(res.ExtraTools) > 0 || r.supportsMedia(ch.platform) {
		var delegate tools.DelegateFunc
		runnerCfg.Registry, agentJobs, delegate, err = r.buildRegistry(ch, res, provider, model, func() string {
			holderMu.Lock()
			defer holderMu.Unlock()
			if holder == nil {
				return ""
			}
			return holder.SessionID()
		})
		if err != nil {
			return nil, err
		}
		runnerCfg.AgentJobs = agentJobs
		ch.setDelegate(delegate)
	} else {
		ch.setDelegate(nil)
	}

	runner, err := agent.NewSessionRunner(ctx, runnerCfg, resumeID)
	if err != nil {
		return nil, err
	}
	holderMu.Lock()
	holder = runner
	holderMu.Unlock()
	return runner, nil
}

// buildRegistry mirrors the runner's default tool set while adding ExtraTools.
// It also wires delegate_task and agent_manage so gateway sessions keep
// subagent support (including background jobs), and returns the async job
// manager plus the delegate entry point so /bg can start jobs without
// touching the turn mutex.
func (r *Router) buildRegistry(ch *chatState, res *Resources, provider llm.Provider, model string, sessionID func() string) (*tools.Registry, *agent.AsyncAgentManager, tools.DelegateFunc, error) {
	cfg := r.configFor(res)
	// tools.enabled/disabled is the global allow-list for every session: apply
	// it here as well as in mcp serve, so a gateway chat restricted to e.g. its
	// MCP tools does not silently keep terminal/file/web tools registered.
	allowed := cfg.Tools.AllowList()
	allow := cfg.Tools.Allows
	registry := agent.BuildStandardRegistry(agent.StandardRegistryOpts{
		WorkDir:        res.WorkingDir,
		Guard:          ch.guard,
		ProcessManager: ch.procMgr,
		Memory:         res.Memory,
		SkillsLoader:   res.SkillsLoader,
		SkillsManager:  res.SkillsManager,
		Store:          res.Store,
		OnSkillUse: func(name string) {
			if res.Store != nil {
				_ = res.Store.RecordSkillUse(context.Background(), name)
			}
		},
		ExcludeSessionID:    sessionID,
		SessionSearcher:     res.SessionSearcher,
		EnableWeb:           cfg.Web.IsEnabled() && !cfg.Security.NetworkOff(),
		DenyNetwork:         cfg.Security.NetworkOff(),
		WebSearchBackend:    cfg.Web.SearchProvider,
		WebMaxExtractChars:  cfg.Web.MaxExtractChars,
		EnableRunGo:         true,
		ScriptBridgeNetwork: cfg.Tools.ScriptBridge.Network,
		DisableSyntaxCheck:  !cfg.Tools.SyntaxCheckEnabled(),
		Backend:             res.Backend,
		Env:                 res.Env,
		// SSH does not see the host workspace; file tools stay only with the
		// explicit local-tools opt-in (they are not the remote files).
		AllowUnconfinedFileTools: cfg.Sandbox.SSH.AllowUnconfinedFileTools,
		Extra:                    res.ExtraTools,
		MaxConcurrent:            cfg.Subagent.MaxConcurrent,
		AllowedTools:             allowed,
		DisallowedTools:          cfg.Tools.Disabled,
	})
	// The chat-bound media tool must be present even when subagents are
	// disabled (MaxDepth <= 0 returns early below), so register it first.
	if tool := r.mediaToolFor(ch); tool != nil && allow(tool.Name()) {
		registry.Register(tool)
	}
	// send_message widens that to multi-message, multi-attachment batches
	// and to the operator-configured gateway.send_targets destinations.
	if tool := r.sendMessageToolFor(ch, res); tool != nil && allow(tool.Name()) {
		registry.Register(tool)
	}
	// The manage tools change the bot's public platform state (identity,
	// presence, channels, groups). They are gated on the session profile
	// enabling the platform gateway, so guest profiles never get them.
	if tool := r.discordManageToolFor(ch, res); tool != nil && allow(tool.Name()) {
		registry.Register(tool)
	}
	if tool := r.whatsappManageToolFor(ch, res); tool != nil && allow(tool.Name()) {
		registry.Register(tool)
	}
	// vision_analyze: analyze image files or URLs with this session's model.
	// Registered here so the tool gets a one-shot call bound to the chat's
	// provider and model. Local image reads follow the same file-surface gate
	// as the file tools: a backend that cannot see the host workspace gets
	// the tool only with the explicit local-tools opt-in, confined to the
	// workspace. MCP tool results save images under the home's MCP media
	// directory, so a confined tool allows that directory as a root too.
	if vision := r.visionToolFor(ch, res, provider, model, sessionID); vision != nil && allow(vision.Name()) {
		registry.Register(vision)
	}
	if cfg.Subagent.MaxDepth <= 0 {
		return registry, nil, nil, nil
	}

	prompt, err := agent.BuildSystemPrompt(agent.PromptInputs{
		SoulPath:        res.Paths.SoulFile,
		WorkingDir:      res.WorkingDir,
		Memory:          res.Memory,
		Skills:          res.SkillsLoader,
		NetworkOff:      cfg.Security.NetworkOff(),
		LoadCursorRules: cfg.Context.LoadCursorRules,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("build system prompt: %w", err)
	}
	sub := agent.NewSubagentRunner(agent.SubagentConfig{
		Provider:         provider,
		Model:            model,
		MaxTokens:        cfg.MaxTokens,
		MaxConcurrent:    cfg.Subagent.MaxConcurrent,
		MaxDepth:         cfg.Subagent.MaxDepth,
		MaxIterations:    cfg.Subagent.MaxIterations,
		AllowedTools:     cfg.Subagent.AllowedTools,
		BaseSystemPrompt: prompt,
		BaseRegistry:     registry,
		DefaultWorkDir:   res.WorkingDir,
		Store:            res.Store,
		SessionID:        sessionID,
		Budget:           cfg.Budget,
		Hooks:            res.Hooks,
		Guardrails:       cfg.Guardrails,
		OnUsage: func(sessionID, providerName, usedModel string, usage llm.Usage) {
			r.recordUsage(res, "subagent", sessionID, providerName, usedModel, usage)
		},
	}, 0)
	if allow("delegate_task") {
		registry.Register(tools.NewDelegateTool(sub.RunTasks, cfg.Subagent.MaxConcurrent))
	}
	jobs := sub.AgentJobs()
	if jobs != nil && allow("agent_manage") {
		registry.Register(tools.NewAgentManageTool(jobs))
	}
	return registry, jobs, tools.DelegateFunc(sub.RunTasks), nil
}

// visionToolFor builds the chat's vision_analyze tool, or nil when the
// file-surface gate keeps it out (a backend that cannot see the host
// workspace and no explicit local-tools opt-in).
func (r *Router) visionToolFor(ch *chatState, res *Resources, provider llm.Provider, model string, sessionID func() string) tools.Tool {
	cfg := r.configFor(res)
	if provider == nil {
		return nil
	}
	hostFS := tools.BackendSeesHostWorkspace(res.Backend)
	if !hostFS && !cfg.Sandbox.SSH.AllowUnconfinedFileTools {
		return nil
	}
	mediaDir := ""
	if res.Paths.TmpDir != "" {
		mediaDir = filepath.Join(res.Paths.TmpDir, "mcp_media")
	}
	vision := tools.NewVisionTool(res.WorkingDir, func(ctx context.Context, req tools.VisionRequest) (string, error) {
		// Vision is a model call outside the main loop; enforce the same
		// budget gate so pause mode stops it too.
		budgetSession := ""
		if sessionID != nil {
			budgetSession = sessionID()
		}
		if exceeded, msg := agent.CheckSpendBudget(ctx, res.Store, cfg.Budget, budgetSession, time.Now()); exceeded &&
			!strings.EqualFold(strings.TrimSpace(cfg.Budget.OnExceed), config.BudgetWarn) {
			return "", fmt.Errorf("vision_analyze: %w: %s", agent.ErrBudgetExceeded, msg)
		}
		visionCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		resp, err := llm.Collect(visionCtx, provider, llm.ChatRequest{
			Model:        model,
			SystemPrompt: llm.VisionToolSystemPrompt,
			Messages: []llm.Message{{
				Role:    llm.RoleUser,
				Content: req.Prompt,
				Images:  []llm.ImagePart{{MIMEType: req.MIMEType, Data: req.Data, Filename: req.Filename}},
			}},
			MaxTokens: 1500,
			CacheTTL:  "off", // one-shot
		}, nil)
		if err != nil {
			return "", err
		}
		r.recordUsage(res, "vision", budgetSession, provider.Name(), model, resp.Usage)
		return resp.Content, nil
	})
	vision.DenyNetwork = cfg.Security.NetworkOff()
	vision.SetConfined(!hostFS)
	if mediaDir != "" {
		vision.SetAllowedRoots([]string{mediaDir})
	}
	return vision
}

// recordUsage appends one auxiliary API call (delegated child work) to the
// usage ledger of the home that incurred it, attributed to the session so the
// configured session USD limit counts it and to the profile so per-profile
// spend stays separable. Failures are ignored: accounting never breaks
// delivery.
func (r *Router) recordUsage(res *Resources, source, sessionID, provider, model string, usage llm.Usage) {
	if res == nil {
		res = &r.primary
	}
	if res.Store == nil {
		return
	}
	var prices map[string]llm.ModelPrice
	if res.Config != nil {
		prices = agent.PriceOverrides(res.Config.Budget.Prices)
	}
	_ = res.Store.RecordUsage(context.Background(), store.UsageEntry{
		Profile:          res.ProfileName(),
		Source:           source,
		SessionID:        sessionID,
		Provider:         provider,
		Model:            model,
		Credential:       usage.Credential,
		InputTokens:      usage.InputTokens,
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheCreationTokens,
		EstimatedUSD:     llm.EstimateCostUSD(provider, model, usage, prices),
	})
}

// chatFor returns the persistent state for a chat, creating it on first use.
func (r *Router) chatFor(target Target) *chatState {
	key := chatKey(target.Platform, target.ChatID)
	r.mu.RLock()
	ch := r.chats[key]
	r.mu.RUnlock()
	if ch != nil {
		return ch
	}

	fresh := r.newChat(target.Platform, target.ChatID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing := r.chats[key]; existing != nil {
		return existing
	}
	r.chats[key] = fresh
	return fresh
}

// newChat builds a chatState bound to the primary home's resources. The
// guard's handler resolves the adapter lazily so every approval reaches the
// platform and user that triggered it.
func (r *Router) newChat(platform, chatID string) *chatState {
	ch := &chatState{
		key:      chatKey(platform, chatID),
		platform: platform,
		chatID:   chatID,
	}
	r.bindResources(ch, &r.primary)
	return ch
}

// adapterList snapshots the registered adapters.
func (r *Router) adapterList() []Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Adapter, 0, len(r.adapters))
	for _, a := range r.adapters {
		out = append(out, a)
	}
	return out
}

// RetireProfileChats detaches every chat bound to profileName from its
// profile: it retires the chat's runner and process manager, drains their
// background work and rebinds the chat to the primary resources. The
// chatState itself, its arrival FIFO and its session history in the profile's
// store are untouched, so the next message re-resolves and rebinds. It is the
// profile cache's eviction hook; it never closes a store.
//
// It reports false when a chat is busy (running turn or live background job);
// the caller must then keep the profile resident and retry later. force (only
// used while shutting down) also cancels live background subagent jobs.
func (r *Router) RetireProfileChats(ctx context.Context, profileName string, force bool) bool {
	name := strings.TrimSpace(profileName)
	if name == "" {
		return true
	}
	r.mu.RLock()
	chats := make([]*chatState, 0, len(r.chats))
	for _, ch := range r.chats {
		chats = append(chats, ch)
	}
	r.mu.RUnlock()
	if ctx == nil {
		ctx = context.Background()
	}
	ok := true
	for _, ch := range chats {
		if ch.boundProfile() != name {
			continue
		}
		if !ch.mu.TryLock() {
			// The turn mutex is held although the cache sees no lease: treat
			// it as busy rather than blocking eviction on a live turn.
			ok = false
			continue
		}
		if r.resourcesFor(ch).ProfileName() != name {
			ch.mu.Unlock()
			continue
		}
		if ch.turnActive() || hasLiveBackgroundJobs(ch.runner) {
			ch.mu.Unlock()
			ok = false
			continue
		}
		if force {
			r.cancelChatJobs(ch)
		}
		if ch.procMgr != nil {
			ch.procMgr.CloseAll()
		}
		if ch.runner != nil {
			_ = ch.runner.ShutdownBackground(ctx)
			ch.retireRunner(ch.runner)
			ch.runner = nil
		}
		ch.setDelegate(nil)
		r.bindResources(ch, &r.primary)
		ch.mu.Unlock()
	}
	return ok
}

// stopChatTurns cancels every active turn and drains background work.
func (r *Router) stopChatTurns(ctx context.Context) {
	r.mu.RLock()
	chats := make([]*chatState, 0, len(r.chats))
	for _, ch := range r.chats {
		chats = append(chats, ch)
	}
	r.mu.RUnlock()
	for _, ch := range chats {
		ch.stopActive()
		if ch.procMgr != nil {
			ch.procMgr.CloseAll()
		}
		ch.drainBackground(ctx)
	}
}

// commandNew starts a fresh session for the chat while keeping its guard (and
// therefore its approval mode).
func (r *Router) commandNew(ctx context.Context, ch *chatState, target Target) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	runner, err := r.createRunner(ctx, ch, "")
	if err != nil {
		return "Could not start a new session: " + err.Error()
	}
	if ch.runner != nil {
		ch.retireRunner(ch.runner)
	}
	ch.runner = runner
	ch.setTarget(target)
	return "Started a new session " + shortSessionID(runner.SessionID()) + "."
}

// commandClear handles /clear [confirm]. The first message arms a destructive
// clear; only the user who armed it may confirm, within clearConfirmTTL. A
// confirmed clear deletes the chat's recent channel messages (where the
// adapter supports it) and every stored session tied to the chat.
func (r *Router) commandClear(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState, args string) {
	arg := ""
	if fields := strings.Fields(args); len(fields) > 0 {
		arg = strings.ToLower(fields[0])
	}
	if arg != "confirm" {
		ch.armClear(msg.Target.UserID)
		target := "this chat's stored agent history"
		if _, ok := adapter.(HistoryPurger); ok {
			target = fmt.Sprintf("up to %d of the newest messages from the last 14 days in this channel and this chat's stored agent history", clearHistoryCap)
		} else {
			target += " (this platform cannot delete channel messages)"
		}
		r.reply(ctx, adapter, msg.Target, fmt.Sprintf(
			"This deletes %s.\nSend /clear confirm within %s to proceed.", target, clearConfirmTTL))
		return
	}
	// TryLock instead of Lock: a confirm must answer immediately, not park
	// behind a running turn.
	if !ch.mu.TryLock() {
		if ch.turnActive() {
			r.reply(ctx, adapter, msg.Target, "A turn is still running — send /stop first, then /clear confirm.")
		} else {
			r.reply(ctx, adapter, msg.Target, "The chat is busy — try /clear confirm again in a moment.")
		}
		return
	}
	switch ch.takeClear(msg.Target.UserID) {
	case clearNone:
		ch.mu.Unlock()
		r.reply(ctx, adapter, msg.Target, "Nothing to clear — send /clear first.")
		return
	case clearExpired:
		ch.mu.Unlock()
		r.reply(ctx, adapter, msg.Target, "That /clear request expired — send /clear again.")
		return
	}
	// The stored history is deleted under the lock so a queued turn cannot
	// create a session between the retire and the delete. The network-bound
	// channel purge runs after the unlock so the chat stays responsive; it
	// leaves the confirm message and anything newer untouched, so a turn
	// that starts meanwhile is never purged.
	// Stop work that could outlive the history it refers to, then delete the
	// stored history, all under the turn lock: running /bg children (their
	// contexts are detached for up to 30 minutes), the chat's persisted
	// deliveries, and its live progress messages.
	jobsCanceled := r.cancelChatJobs(ch)
	ch.setDelegate(nil)
	canceled, progressIDs := r.clearChatOutbox(ctx, ch)
	feedbackCleared := r.clearChatFeedback(ctx, ch)
	storeLine, cleared := r.clearStoredHistory(ctx, ch)
	ch.mu.Unlock()
	var b strings.Builder
	b.WriteString(r.deleteOutboxProgressMessages(ctx, adapter, msg.Target, progressIDs))
	b.WriteString(r.purgeChannelHistory(ctx, adapter, msg.Target, msg.ID))
	b.WriteString(storeLine)
	if jobsCanceled > 0 {
		fmt.Fprintf(&b, "Background jobs canceled: %d\n", jobsCanceled)
	}
	if canceled > 0 {
		fmt.Fprintf(&b, "Pending deliveries canceled: %d (stored content deleted)\n", canceled)
	}
	if feedbackCleared > 0 {
		fmt.Fprintf(&b, "Feedback ratings deleted: %d\n", feedbackCleared)
	}
	if cleared {
		b.WriteString("A fresh session starts with your next message.")
	} else {
		b.WriteString("Stored history was NOT cleared; your next message resumes the existing session.")
	}
	r.reply(ctx, adapter, msg.Target, b.String())
}

// cancelChatJobs cancels the chat's live background subagent jobs across the
// active and retired runners. Their contexts are detached from the turn, so
// without this a /bg child would keep acting (up to 30 minutes) on sessions a
// /clear just deleted. AgentJobs is nil when subagents are disabled. ch.mu
// must be held.
func (r *Router) cancelChatJobs(ch *chatState) int {
	runners := make([]*agent.SessionRunner, 0, len(ch.retiredRunners)+1)
	if ch.runner != nil {
		runners = append(runners, ch.runner)
	}
	runners = append(runners, ch.retiredRunners...)
	canceled := 0
	seen := make(map[string]bool)
	for _, runner := range runners {
		if runner == nil {
			continue
		}
		jobs := runner.AgentJobs()
		if jobs == nil {
			continue
		}
		list, err := jobs.List(200)
		if err != nil {
			r.logf("gateway: clear: list background jobs: %v", err)
			continue
		}
		for _, job := range list {
			if job.Status != store.SubagentRunning || seen[job.ID] {
				continue
			}
			seen[job.ID] = true
			if jobs.Cancel(job.ID) {
				canceled++
			}
		}
	}
	return canceled
}

// clearChatOutbox cancels the chat's pending/sending deliveries and live
// progress rows (scrubbing their content, H4) and returns the canceled count
// plus the live progress message ids for the caller to delete from the
// platform. ch.mu must be held.
func (r *Router) clearChatOutbox(ctx context.Context, ch *chatState) (int, []string) {
	if r.deliveryStore == nil {
		return 0, nil
	}
	ids, err := r.deliveryStore.ChatOutboxProgressIDs(ctx, ch.platform, ch.chatID)
	if err != nil {
		r.logf("gateway: clear: list progress messages: %v", err)
	}
	n, err := r.deliveryStore.CancelChatOutbox(ctx, ch.platform, ch.chatID)
	if err != nil {
		r.logf("gateway: clear: cancel outbox rows: %v", err)
		return 0, ids
	}
	return n, ids
}

// clearChatFeedback deletes the chat's stored rating prompts — including
// their redacted question excerpts — so /clear scrubs them with the rest of
// the chat's artifacts. It uses the delivery store, which in the standard
// wiring (gateway_cmd) is the same state.db the adapter records feedback rows
// in. ch.mu must be held.
func (r *Router) clearChatFeedback(ctx context.Context, ch *chatState) int64 {
	if r.deliveryStore == nil {
		return 0
	}
	n, err := r.deliveryStore.DeleteGatewayFeedbackForChat(ctx, ch.platform, ch.chatID)
	if err != nil {
		r.logf("gateway: clear: delete feedback rows: %v", err)
		return 0
	}
	return n
}

// deleteOutboxProgressMessages best-effort deletes the progress messages of
// the live rows /clear canceled. The rows are already scrubbed; platforms
// without delete support simply leave the (now harmless) messages visible.
func (r *Router) deleteOutboxProgressMessages(ctx context.Context, adapter Adapter, target Target, ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	deleter, ok := adapter.(DeleteAdapter)
	if !ok {
		return fmt.Sprintf("Progress messages: deleted 0 of %d (platform cannot delete)\n", len(ids))
	}
	deleted := 0
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if err := deleter.DeleteText(ctx, target, id); err == nil {
			deleted++
		}
	}
	return fmt.Sprintf("Progress messages: deleted %d of %d\n", deleted, len(ids))
}

// clearStoredHistory deletes the chat's stored sessions and retires the runner
// so the next turn starts fresh. ch.mu must be held. It returns the reply line
// and whether the stored history is really gone; a failed delete restores the
// runner so the reply and the next turn agree that the history still exists.
func (r *Router) clearStoredHistory(ctx context.Context, ch *chatState) (string, bool) {
	prev := ch.runner
	if prev != nil {
		ch.retireRunner(prev)
		ch.runner = nil
	}
	res := r.resourcesFor(ch)
	if res.Store == nil {
		return "Stored history: no store configured\n", true
	}
	n, err := res.Store.DeleteSessionsByExternalChat(ctx, ch.platform, ch.chatID)
	if err != nil {
		if prev != nil {
			if last := len(ch.retiredRunners) - 1; last >= 0 && ch.retiredRunners[last] == prev {
				ch.retiredRunners = ch.retiredRunners[:last]
			}
			ch.runner = prev
		}
		return fmt.Sprintf("Stored history: delete failed: %v\n", err), false
	}
	return fmt.Sprintf("Stored history: deleted %d session(s)\n", n), true
}

// purgeChannelHistory deletes the chat's recent platform messages when the
// adapter supports it. Messages at or newer than beforeID are left alone.
func (r *Router) purgeChannelHistory(ctx context.Context, adapter Adapter, target Target, beforeID string) string {
	purger, ok := adapter.(HistoryPurger)
	if !ok {
		return "Channel messages: this platform cannot delete messages\n"
	}
	deleted, capped, err := purger.PurgeHistory(ctx, target, beforeID, clearHistoryCap)
	switch {
	case err != nil && deleted > 0:
		return fmt.Sprintf("Channel messages: deleted %d before failing: %v\n", deleted, err)
	case err != nil:
		return fmt.Sprintf("Channel messages: purge failed: %v\n", err)
	case capped:
		return fmt.Sprintf("Channel messages: deleted %d (stopped at the %d-message safety cap; older recent messages may remain)\n", deleted, clearHistoryCap)
	default:
		return fmt.Sprintf("Channel messages: deleted %d\n", deleted)
	}
}

// commandStatus renders /status.
func (r *Router) commandStatus(ctx context.Context, ch *chatState) string {
	ch.mu.Lock()
	runner := ch.runner
	ch.mu.Unlock()

	mode := tools.ApprovalMode("unknown")
	if ch.guard != nil {
		mode = ch.guard.Mode()
	}
	res := r.resourcesFor(ch)
	effort := strings.ToLower(strings.TrimSpace(r.configFor(res).ReasoningEffort))
	if runner == nil {
		cfg := r.configFor(res)
		return fmt.Sprintf("No active session yet.\nProfile: %s\nProvider: %s / %s\nApproval mode: %s\nReasoning effort: %s",
			res.ProfileName(), cfg.Provider, cfg.Model, mode, effortLabel(effort))
	}
	stats, err := runner.Stats(ctx)
	if err != nil {
		return "Could not read session stats: " + err.Error()
	}
	return formatStatus(stats, res.ProfileName(), mode, runner.ReasoningEffort())
}

// formatStatus renders an agent.SessionStats block.
func formatStatus(stats agent.SessionStats, profile string, mode tools.ApprovalMode, effort string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session: %s (%s)\n", shortSessionID(stats.SessionID), stats.Source)
	fmt.Fprintf(&b, "Profile: %s\n", profile)
	fmt.Fprintf(&b, "Provider: %s / %s\n", stats.Provider, stats.Model)
	fmt.Fprintf(&b, "Tokens: in %d, out %d, cache read %d (%.0f%% cached)\n",
		stats.InputTokens, stats.OutputTokens, stats.CacheReadTokens, stats.CacheHitRate*100)
	fmt.Fprintf(&b, "Active messages: %d\n", stats.ActiveMessages)
	fmt.Fprintf(&b, "Approval mode: %s\n", mode)
	fmt.Fprintf(&b, "Reasoning effort: %s", effortLabel(effort))
	return b.String()
}

// effortLabel renders an empty reasoning effort as its default.
func effortLabel(effort string) string {
	if e := strings.ToLower(strings.TrimSpace(effort)); e != "" {
		return e
	}
	return "default"
}

// commandCompress runs a forced compression pass.
func (r *Router) commandCompress(ctx context.Context, ch *chatState) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	runner, err := r.ensureExistingRunner(ctx, ch)
	if err != nil {
		return "Compression failed: " + err.Error()
	}
	if runner == nil {
		return "No active session to compress."
	}
	res, err := runner.Compress(ctx, nil)
	if err != nil {
		return "Compression failed: " + err.Error()
	}
	if res == nil || res.CompressedCount == 0 {
		return "Nothing to compress in the active history."
	}
	return fmt.Sprintf("Compressed %d message(s) into a summary; %d message(s) remain active.",
		res.CompressedCount, res.KeptCount)
}

// commandModel shows or switches the chat's provider/model.
func (r *Router) commandModel(ctx context.Context, ch *chatState, target Target, args string) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()

	runner, err := r.ensureRunner(ctx, ch, target, false)
	if err != nil {
		return "Could not start a session: " + err.Error()
	}
	ch.setTarget(target)

	arg := strings.TrimSpace(args)
	if arg == "" {
		return "Current model: " + runner.ProviderName() + " / " + runner.ModelName()
	}

	providerKind := runner.ProviderName()
	modelName := arg
	if k, m, ok := strings.Cut(arg, ":"); ok {
		if k = strings.TrimSpace(k); k != "" {
			providerKind = strings.ToLower(k)
		}
		modelName = strings.TrimSpace(m)
	}
	if providerKind == "" || modelName == "" {
		return "Usage: /model [provider:]<model>"
	}

	provider, err := r.factoryFor(r.resourcesFor(ch))(providerKind, modelName)
	if err != nil {
		return fmt.Sprintf("Could not create provider %s/%s: %v", providerKind, modelName, err)
	}
	if err := runner.SetModel(ctx, providerKind, modelName, provider); err != nil {
		return "Could not switch model: " + err.Error()
	}
	return fmt.Sprintf("Switched to %s / %s.", providerKind, modelName)
}

// commandYolo sets the chat-local approval guard.
func (r *Router) commandYolo(ch *chatState, args string) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()

	guard := ch.guard
	if guard == nil {
		return "Approval guard is not configured for this chat."
	}
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "":
		if guard.Mode() == tools.ApprovalYOLO {
			guard.SetMode(tools.ApprovalAsk)
		} else {
			guard.SetMode(tools.ApprovalYOLO)
		}
	case "on", "true", "yes", "1", "yolo":
		guard.SetMode(tools.ApprovalYOLO)
	case "off", "false", "no", "0", "ask":
		guard.SetMode(tools.ApprovalAsk)
	case "ask-all", "all":
		guard.SetMode(tools.ApprovalAskAll)
	case "deny", "deny-dangerous":
		guard.SetMode(tools.ApprovalDenyDangerous)
	default:
		return "Usage: /yolo [on|off|ask|ask-all|deny]"
	}
	switch guard.Mode() {
	case tools.ApprovalYOLO:
		return "Approval mode for this chat: yolo (commands run without asking)."
	case tools.ApprovalAskAll:
		return "Approval mode for this chat: ask-all (every command requires approval)."
	case tools.ApprovalDenyDangerous:
		return "Approval mode for this chat: deny (dangerous commands are refused without asking)."
	default:
		return "Approval mode for this chat: ask (dangerous commands require approval)."
	}
}

// commandUndo removes the newest turn from the chat's session.
func (r *Router) commandUndo(ctx context.Context, ch *chatState, target Target) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()

	runner, err := r.ensureExistingRunner(ctx, ch)
	if err != nil {
		return "Could not undo: " + err.Error()
	}
	if runner == nil {
		return "Nothing to undo."
	}
	ch.setTarget(target)
	_, removed, err := runner.UndoLastTurn(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "Nothing to undo."
	case err != nil:
		return "Could not undo: " + err.Error()
	}
	return fmt.Sprintf("Undid the last turn: removed %d message(s).", removed)
}

// commandRetry undoes the newest turn and runs its prompt again as a live turn,
// holding ch.mu across undo and re-run so no concurrent message can interleave.
// It also takes a fresh arrival ticket: the slash path skips the message's own
// ticket, and without this wait the retried turn could run before an earlier
// message that was sent first but whose turn is still queued.
func (r *Router) commandRetry(ctx context.Context, adapter Adapter, msg IncomingMessage, ch *chatState) {
	ticket := ch.arrival.take()
	ch.arrival.wait(ticket)
	defer ch.arrival.done(ticket)

	ch.mu.Lock()
	defer ch.mu.Unlock()

	runner, err := r.ensureExistingRunner(ctx, ch)
	if err != nil {
		r.reply(ctx, adapter, msg.Target, "Could not retry: "+err.Error())
		return
	}
	var prompt string
	if runner != nil {
		prompt, _, err = runner.UndoLastTurn(ctx)
	}

	switch {
	case runner == nil, errors.Is(err, store.ErrNotFound), strings.TrimSpace(prompt) == "":
		r.reply(ctx, adapter, msg.Target, "Nothing to retry.")
		return
	case err != nil:
		r.reply(ctx, adapter, msg.Target, "Could not retry: "+err.Error())
		return
	}

	// Re-run the restored prompt without carrying over any attachments sent on /retry.
	retry := msg
	retry.Text = prompt
	retry.Images = nil
	r.runTurnLocked(ctx, adapter, retry, ch, prompt)
}

// commandExport renders the session transcript as redacted Markdown.
func (r *Router) commandExport(ctx context.Context, ch *chatState, target Target) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	runner, err := r.ensureRunner(ctx, ch, target, false)
	if err != nil {
		return "Could not start a session: " + err.Error()
	}
	md, err := runner.ExportMarkdown(ctx)
	if err != nil {
		return "Export failed: " + err.Error()
	}
	if strings.TrimSpace(md) == "" {
		return "Nothing to export yet."
	}
	return md
}

// commandEffort shows or updates the chat's reasoning effort.
func (r *Router) commandEffort(ctx context.Context, ch *chatState, target Target, args string) string {
	ch.mu.Lock()
	defer ch.mu.Unlock()

	runner, err := r.ensureRunner(ctx, ch, target, false)
	if err != nil {
		return "Could not start a session: " + err.Error()
	}
	ch.setTarget(target)

	arg := strings.ToLower(strings.TrimSpace(args))
	if arg == "" {
		return "Reasoning effort: " + effortLabel(runner.ReasoningEffort())
	}
	if arg == "default" {
		arg = ""
	}
	if err := runner.SetReasoningEffort(arg); err != nil {
		return "Usage: /effort [off|low|medium|high|xhigh|max|default]"
	}
	// Setting the level is an act on this session, like /model: refresh the
	// stored activity so the automatic idle reset does not retire this runner
	// on the very next message and silently drop the level the user just set.
	r.touchSessionActivity(ctx, ch, runner)
	return "Reasoning effort set to " + effortLabel(runner.ReasoningEffort()) + "."
}

// touchSessionActivity bumps the stored session's updated_at without changing
// any field, marking explicit user interaction for the idle-reset policy. A
// failure is logged, never surfaced: the command itself already succeeded and
// the worst case is an idle reset later forgetting the in-memory change.
func (r *Router) touchSessionActivity(ctx context.Context, ch *chatState, runner *agent.SessionRunner) {
	st := r.resourcesFor(ch).Store
	if st == nil || runner == nil {
		return
	}
	if err := st.UpdateSession(ctx, runner.SessionID(), "", "", ""); err != nil {
		r.logf("gateway: touch session %s: %v", shortSessionID(runner.SessionID()), err)
	}
}

// skillsSummary renders /skills from the chat's bound home.
func (r *Router) skillsSummary(ch *chatState) string {
	res := r.resourcesFor(ch)
	if res.SkillsLoader == nil {
		return "Skills are not configured."
	}
	cmds, err := r.gatewaySkillCommands(res)
	if err != nil {
		return "Could not list skills: " + err.Error()
	}
	if len(cmds) == 0 {
		return "No skills are installed."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Available skills (%d):", len(cmds))
	for _, cmd := range cmds {
		meta := cmd.Skill
		b.WriteString("\n- ")
		b.WriteString(meta.Name)
		if meta.Category != "" {
			b.WriteString(" [")
			b.WriteString(meta.Category)
			b.WriteString("]")
		}
		if desc := skills.OneLine(meta.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		if cmd.Renamed {
			b.WriteString(" (use /skill ")
			b.WriteString(cmd.Name)
			b.WriteString(": /")
			b.WriteString(skills.CommandSlug(meta.Name))
			b.WriteString(" is taken)")
		}
	}
	b.WriteString("\nSend /skill <name> [args] to load one into the conversation.")
	return b.String()
}

// memorySummary renders /memory from the chat's bound home.
func (r *Router) memorySummary(ch *chatState) string {
	res := r.resourcesFor(ch)
	if res.Memory == nil {
		return "Memory is not configured."
	}
	memContent, memStats, err := res.Memory.Read(memory.TargetMemory)
	if err != nil {
		return "Could not read memory: " + err.Error()
	}
	userContent, userStats, err := res.Memory.Read(memory.TargetUser)
	if err != nil {
		return "Could not read memory: " + err.Error()
	}

	var b strings.Builder
	writeMemorySection(&b, "MEMORY.md", memContent, memStats)
	b.WriteString("\n\n")
	writeMemorySection(&b, "USER.md", userContent, userStats)
	return b.String()
}

func writeMemorySection(b *strings.Builder, name, content string, stats memory.Stats) {
	fmt.Fprintf(b, "%s: %d/%d chars (%d%%), %d entries\n",
		name, stats.Chars, stats.Limit, stats.Percent, stats.EntryCount)
	if content = strings.TrimSpace(content); content == "" {
		b.WriteString("(empty)")
	} else {
		b.WriteString(content)
	}
}

// reply sends text to the chat, logging failures.
func (r *Router) reply(ctx context.Context, adapter Adapter, target Target, text string) {
	if adapter == nil || strings.TrimSpace(text) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := adapter.SendText(ctx, target, redact.Redact(text)); err != nil {
		r.logf("gateway: send reply to %s/%s: %v", target.Platform, target.ChatID, err)
	}
}

// typingInterval returns the resolved home's effective typing refresh interval.
func (r *Router) typingInterval(res *Resources) time.Duration {
	if res != nil && res.TypingInterval > 0 {
		return res.TypingInterval
	}
	return DefaultTypingInterval
}

// streamEditInterval returns the resolved home's effective live-edit throttle
// interval.
func (r *Router) streamEditInterval(res *Resources) time.Duration {
	if res != nil && res.StreamEditInterval > 0 {
		return res.StreamEditInterval
	}
	return DefaultStreamEditInterval
}

// defaultProviderFactory builds providers from the primary Config when no
// factory was supplied.
func (r *Router) defaultProviderFactory(providerKind, _ string) (llm.Provider, error) {
	return r.buildProvider(&r.primary, providerKind)
}

// buildProvider builds a provider for res's home from its Config. BaseURL is
// only reused when providerKind matches cfg.Provider so switching to another
// provider (for example /model anthropic:claude-...) uses that provider's own
// default endpoint instead of sending incompatible traffic.
func (r *Router) buildProvider(res *Resources, providerKind string) (llm.Provider, error) {
	cfg := r.configFor(res)
	kind := strings.ToLower(strings.TrimSpace(providerKind))
	if kind == "" {
		kind = cfg.Provider
	}
	probe := *cfg
	probe.Provider = kind
	baseURL := ""
	if strings.EqualFold(kind, cfg.Provider) {
		baseURL = cfg.BaseURL
	} else {
		// Keep the primary provider's named key out of other providers'
		// requests; each kind resolves its own conventional variable.
		probe.APIKeyEnv = ""
	}
	return llm.NewProvider(llm.ProviderConfig{
		Kind:    kind,
		BaseURL: baseURL,
		APIKey:  probe.ResolveAPIKey(),
	})
}

// logf writes a diagnostic line.
func (r *Router) logf(format string, args ...any) {
	if r.logger == nil {
		return
	}
	r.logger.Info(fmt.Sprintf(format, args...))
}

// chatKey identifies a conversation: adapter name plus platform chat ID.
func chatKey(platform, chatID string) string {
	return platform + ":" + chatID
}

// shortSessionID trims a session UUID for display.
func shortSessionID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > shortSessionIDRunes {
		return id[:shortSessionIDRunes]
	}
	return id
}

// approvalModeFromConfig maps a config approval mode to the guard's mode.
func approvalModeFromConfig(mode string) tools.ApprovalMode {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.ApprovalYOLO:
		return tools.ApprovalYOLO
	case config.ApprovalAskAll:
		return tools.ApprovalAskAll
	case config.ApprovalDenyDangerous:
		return tools.ApprovalDenyDangerous
	case config.ApprovalPlan:
		return tools.ApprovalPlan
	default:
		return tools.ApprovalAsk
	}
}

// setTarget records the target of the current turn.
func (c *chatState) setTarget(t Target) {
	c.targetMu.Lock()
	defer c.targetMu.Unlock()
	c.target = t
}

// currentTarget returns the target of the current turn.
func (c *chatState) currentTarget() Target {
	c.targetMu.Lock()
	defer c.targetMu.Unlock()
	return c.target
}

// beginTurn records the runner and cancel func of an in-flight turn.
func (c *chatState) beginTurn(runner *agent.SessionRunner, cancel context.CancelFunc) {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	c.activeRunner = runner
	c.activeCancel = cancel
}

// endTurn clears the in-flight turn state.
func (c *chatState) endTurn() {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	c.activeRunner = nil
	c.activeCancel = nil
	c.activeLive = nil
}

// setLive records the live progress view of the in-flight turn.
func (c *chatState) setLive(live *liveTurn) {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	c.activeLive = live
}

// currentLive returns the live progress view of the in-flight turn, if any.
func (c *chatState) currentLive() *liveTurn {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	return c.activeLive
}

// setDelegate records the chat's subagent delegate.
func (c *chatState) setDelegate(d tools.DelegateFunc) {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	c.delegate = d
}

// currentDelegate returns the chat's subagent delegate, or nil.
func (c *chatState) currentDelegate() tools.DelegateFunc {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	return c.delegate
}

// turnActive reports whether a turn currently holds the chat.
func (c *chatState) turnActive() bool {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	return c.activeRunner != nil
}

// boundProfile returns the chat's profile name without taking ch.mu (the
// atomically mirrored copy). It is for lock-free selection only; anything
// acting on the chat must re-read under ch.mu.
func (c *chatState) boundProfile() string {
	if p := c.profile.Load(); p != nil {
		return *p
	}
	return primaryProfileName
}

// profileNoticeDue reports whether the chat may hear the profile-unavailable
// notice now, recording the send when it may.
func (c *chatState) profileNoticeDue(now time.Time) bool {
	c.noticeMu.Lock()
	defer c.noticeMu.Unlock()
	if !c.profileNoticeAt.IsZero() && now.Sub(c.profileNoticeAt) < profileUnavailableNoticeInterval {
		return false
	}
	c.profileNoticeAt = now
	return true
}

// steerActive injects guidance into the in-flight turn. A model request that
// is streaming right now is cancelled so the guidance is applied immediately;
// at tool/compression boundaries it queues like a plain steer. It reports
// false when no turn is running (or the runner rejected the text).
func (c *chatState) steerActive(text string) bool {
	c.cancelMu.Lock()
	runner := c.activeRunner
	c.cancelMu.Unlock()
	if runner == nil {
		return false
	}
	return runner.Redirect(text)
}

// stopActive cancels the in-flight turn, reporting whether one was active.
func (c *chatState) stopActive() bool {
	c.cancelMu.Lock()
	cancel := c.activeCancel
	c.cancelMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// clearState is the outcome of takeClear.
type clearState int

const (
	// clearNone means no /clear is pending for the user.
	clearNone clearState = iota
	// clearExpired means the user's pending /clear timed out.
	clearExpired
	// clearReady means the caller may execute the clear.
	clearReady
)

// armClear records that user asked to clear the chat, for clearConfirmTTL.
// Requests are tracked per user, so one member arming /clear never cancels
// another member's pending confirmation.
func (c *chatState) armClear(user string) {
	now := time.Now()
	c.clearMu.Lock()
	defer c.clearMu.Unlock()
	if c.clearPending == nil {
		c.clearPending = make(map[string]time.Time)
	}
	for u, until := range c.clearPending {
		if now.After(until) {
			delete(c.clearPending, u)
		}
	}
	c.clearPending[user] = now.Add(clearConfirmTTL)
}

// takeClear consumes user's pending /clear when it is still valid.
func (c *chatState) takeClear(user string) clearState {
	c.clearMu.Lock()
	defer c.clearMu.Unlock()
	until, ok := c.clearPending[user]
	if !ok {
		return clearNone
	}
	delete(c.clearPending, user)
	if time.Now().After(until) {
		return clearExpired
	}
	return clearReady
}

// maxRetiredRunners bounds how many retired runners a chat keeps for
// background-job cancellation and shutdown draining. Each retired runner holds
// its registry, provider client and reviewer alive; without a bound, a
// long-running gateway whose chat uses /new or /clear often would accumulate
// them forever. Dropping the oldest entry only means its (usually long
// finished) background jobs are no longer awaited at shutdown.
const maxRetiredRunners = 8

// retireRunner appends a retired runner, dropping the oldest entries beyond
// maxRetiredRunners. ch.mu must be held.
func (c *chatState) retireRunner(runner *agent.SessionRunner) {
	if runner == nil {
		return
	}
	c.retiredRunners = append(c.retiredRunners, runner)
	if extra := len(c.retiredRunners) - maxRetiredRunners; extra > 0 {
		c.retiredRunners = append([]*agent.SessionRunner(nil), c.retiredRunners[extra:]...)
	}
}

// drainBackground cancels and waits for the chat's active and retired runners
// to finish any background review passes within ctx.
func (c *chatState) drainBackground(ctx context.Context) {
	c.mu.Lock()
	var runners []*agent.SessionRunner
	if c.runner != nil {
		runners = append(runners, c.runner)
	}
	if len(c.retiredRunners) > 0 {
		runners = append(runners, c.retiredRunners...)
		c.retiredRunners = nil
	}
	c.mu.Unlock()
	for _, runner := range runners {
		_ = runner.ShutdownBackground(ctx)
	}
}
