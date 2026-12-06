package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// Offline catch-up: Discord never redelivers messages that were sent while a
// bot was offline (beyond the gateway's short resume window), so a restarted
// gateway would otherwise silently ignore them. The adapter records, per chat,
// the newest inbound message it has examined as a cursor in the store; after
// Ready (and after a resume) it fetches the messages after that cursor and
// replays them through the same path as live messages, in send order and ahead
// of any new arrivals, so the chat's session simply continues.
const (
	// catchUpMaxMessages is the newest page of missed messages one catch-up
	// considers per chat. A longer absence only replays the most recent page;
	// anything older is skipped so weeks of downtime cannot turn into a flood
	// of turns.
	catchUpMaxMessages = 50
	// catchUpMaxAge bounds how old a missed message may be and still be
	// answered. It tracks catchUpMaxMessages: both exist so a long outage
	// surfaces recent context, never the whole backlog.
	catchUpMaxAge = 7 * 24 * time.Hour
	// catchUpGuildMaxAge bounds how old a missed guild-channel message may be
	// and still be answered. In a shared channel the conversation has usually
	// moved on by the time a restarted gateway replays the backlog, and
	// answering a stale message reads as an unprompted reply; DMs keep the
	// wider window because a late answer there is still useful.
	catchUpGuildMaxAge = 10 * time.Minute
	// catchUpCursorWriteTimeout bounds one cursor write. The write outlives
	// the dispatch context so a shutdown does not lose a cursor and replay
	// the message on the next start.
	catchUpCursorWriteTimeout = 5 * time.Second
)

// SetInboundCursorStore enables offline catch-up: the adapter records the
// newest examined inbound message per chat and, after a reconnect or restart,
// fetches the messages after it so what a user sent while the bot was down is
// answered in the same session. A nil store (the default) disables catch-up.
// Call before Start.
func (a *DiscordAdapter) SetInboundCursorStore(s InboundCursorStore) {
	a.mu.Lock()
	a.cursorStore = s
	a.mu.Unlock()
}

// SetLogger sets a diagnostics logger for non-fatal catch-up problems.
// Optional; nil is silent.
func (a *DiscordAdapter) SetLogger(l *slog.Logger) {
	a.mu.Lock()
	a.logger = l
	a.mu.Unlock()
}

// logf writes one diagnostics line when a logger is configured.
func (a *DiscordAdapter) logf(format string, args ...any) {
	a.mu.Lock()
	logger := a.logger
	a.mu.Unlock()
	if logger == nil {
		return
	}
	logger.Info(fmt.Sprintf(format, args...))
}

// loadCursors seeds the in-memory cursors from the store. It runs in Start
// before the gateway opens so Ready can reserve the right chats' queues.
func (a *DiscordAdapter) loadCursors(ctx context.Context) error {
	a.mu.Lock()
	st := a.cursorStore
	a.mu.Unlock()
	if st == nil || !a.cfg.CatchUpEnabled() {
		return nil
	}
	stored, err := st.ListInboundCursors(ctx, a.Name())
	if err != nil {
		return err
	}
	a.cursorsMu.Lock()
	defer a.cursorsMu.Unlock()
	if a.cursors == nil {
		a.cursors = make(map[string]uint64, len(stored))
	}
	for chat, raw := range stored {
		id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
		if err != nil || id == 0 {
			continue
		}
		if id > a.cursors[chat] {
			a.cursors[chat] = id
		}
	}
	return nil
}

// trackedChats lists the chats with a cursor, sorted for deterministic
// start-up order.
func (a *DiscordAdapter) trackedChats() []string {
	a.cursorsMu.Lock()
	defer a.cursorsMu.Unlock()
	chats := make([]string, 0, len(a.cursors))
	for chat, id := range a.cursors {
		if id > 0 {
			chats = append(chats, chat)
		}
	}
	sort.Strings(chats)
	return chats
}

// cursorFor returns the chat's newest examined message ID (0 when untracked).
func (a *DiscordAdapter) cursorFor(chat string) uint64 {
	a.cursorsMu.Lock()
	defer a.cursorsMu.Unlock()
	return a.cursors[chat]
}

// alreadyProcessed reports whether messageID is at or below the chat's cursor,
// i.e. the message was already dispatched (live or by a catch-up replay).
func (a *DiscordAdapter) alreadyProcessed(chat, messageID string) bool {
	id, err := strconv.ParseUint(strings.TrimSpace(messageID), 10, 64)
	if err != nil || id == 0 {
		return false
	}
	return id <= a.cursorFor(chat)
}

// advanceCursor records messageID as the chat's newest examined message: in
// memory (for dedupe) and, when a cursor store is configured, on disk (for the
// next start's catch-up). Cursor writes are best effort; losing one can only
// replay one message, never drop one.
func (a *DiscordAdapter) advanceCursor(ctx context.Context, chat, messageID string) {
	a.mu.Lock()
	st := a.cursorStore
	a.mu.Unlock()
	if st == nil || !a.cfg.CatchUpEnabled() {
		return
	}
	id, err := strconv.ParseUint(strings.TrimSpace(messageID), 10, 64)
	if err != nil || id == 0 {
		return
	}
	a.cursorsMu.Lock()
	if a.cursors == nil {
		a.cursors = make(map[string]uint64)
	}
	if id <= a.cursors[chat] {
		a.cursorsMu.Unlock()
		return
	}
	a.cursors[chat] = id
	a.cursorsMu.Unlock()

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), catchUpCursorWriteTimeout)
	defer cancel()
	if err := st.SetInboundCursor(writeCtx, a.Name(), chat, strconv.FormatUint(id, 10)); err != nil {
		a.logf("discord: persist inbound cursor %s/%s: %v", chat, messageID, err)
	}
}

// beginCatchUp reserves each tracked chat's arrival queue and starts one
// catch-up worker per chat. It is called synchronously from the Ready/Resumed
// handlers on disgo's gateway read loop: taking the queue ticket here, before
// any live message of the new gateway session can take one, makes the replay
// of older messages run strictly before live arrivals, which is also what lets
// the cursor recognize a message that shows up both in the fetch and as a live
// event.
func (a *DiscordAdapter) beginCatchUp(ctx context.Context) {
	a.mu.Lock()
	started := a.started
	st := a.cursorStore
	a.mu.Unlock()
	if !started || st == nil || !a.cfg.CatchUpEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, chat := range a.trackedChats() {
		order := a.channelOrder(chat)
		gate := order.take()
		a.mu.Lock()
		if !a.started {
			a.mu.Unlock()
			order.skip(gate)
			return
		}
		a.wg.Add(1)
		a.mu.Unlock()
		go func(chat string, order *chatFIFO, gate uint64) {
			defer a.wg.Done()
			defer order.done(gate)
			order.wait(gate)
			a.catchUpChat(ctx, chat)
		}(chat, order, gate)
	}
}

// catchUpChat fetches the newest page of a chat's messages and replays the ones
// the cursor has not covered. It must run while holding the chat's queue gate,
// so live messages cannot interleave with the replay.
func (a *DiscordAdapter) catchUpChat(ctx context.Context, chat string) {
	client := a.client()
	if client == nil {
		return
	}
	channelID, err := parseChannelID(chat)
	if err != nil {
		return
	}
	if a.cursorFor(chat) == 0 {
		return
	}
	// REST message lists carry no guild_id on the messages themselves (the
	// field only exists inside message_reference), so the message objects
	// cannot tell a DM from a guild channel. The channel object can: treating
	// a guild backlog as a DM would skip the address check and answer every
	// missed message.
	isDM := a.catchUpChannelIsDM(ctx, client, channelID)
	msgs, err := client.Rest.GetMessages(channelID, 0, 0, 0, catchUpMaxMessages, rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		a.logf("discord: catch-up fetch %s: %v", chat, err)
		return
	}
	if len(msgs) == 0 {
		return
	}
	// Discord returns the newest page first; replay oldest-first so the
	// session sees the conversation in the order it happened.
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })
	now := time.Now()
	cutoff := now.Add(-catchUpMaxAge)
	guildCutoff := now.Add(-catchUpGuildMaxAge)
	dispatch := func(cb func(context.Context, IncomingMessage), in IncomingMessage) {
		if a.alreadyProcessed(chat, in.ackID()) {
			return
		}
		a.prepareThread(ctx, &in)
		cb(ctx, in)
		a.advanceCursor(ctx, chat, in.ackID())
		if in.Target.ChatID != "" && in.Target.ChatID != chat {
			a.advanceCursor(ctx, in.Target.ChatID, in.ackID())
		}
	}
	for i := range msgs {
		m := &msgs[i]
		if a.alreadyProcessed(chat, m.ID.String()) {
			continue
		}
		if !m.CreatedAt.IsZero() {
			if m.CreatedAt.Before(cutoff) {
				continue
			}
			// A guild-channel backlog older than a few minutes is stale; in a
			// live channel the conversation has moved on, so answering it now
			// reads as an unprompted reply.
			if !isDM && m.CreatedAt.Before(guildCutoff) {
				continue
			}
		}
		a.processMessage(ctx, *m, isDM, a.isBotMentioned(m.Content), chat, false, dispatch)
	}
	// Move the cursor past everything just fetched — other users' messages,
	// the bot's own replies and anything skipped as too old included — so the
	// next catch-up starts after this page instead of rescanning it.
	a.advanceCursor(ctx, chat, msgs[len(msgs)-1].ID.String())
}

// catchUpChannelIsDM reports whether chat is a DM or group DM channel. It is
// one REST lookup per tracked chat per catch-up; when the lookup fails the
// chat is treated as a guild channel, because requiring an address is the safe
// side.
func (a *DiscordAdapter) catchUpChannelIsDM(ctx context.Context, client *bot.Client, channelID snowflake.ID) bool {
	channel, err := client.Rest.GetChannel(channelID, rest.WithCtx(nonNilCtx(ctx)))
	if err != nil {
		a.logf("discord: catch-up channel lookup %s: %v", channelID, err)
		return false
	}
	return channel.Type() == discord.ChannelTypeDM || channel.Type() == discord.ChannelTypeGroupDM
}
