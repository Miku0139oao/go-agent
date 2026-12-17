//go:build tos

// Discord 👍/👎 feedback prompts for final answers (spec §5.8, Q19; M2).
//
// A successful turn's answer is followed by a small rating message carrying
// two buttons. The click is checked against the prompt's stored row (only the
// asker, only in the original chat), recorded in state.db (gateway_feedback)
// and forwarded best-effort to tos-mcpd's /internal/feedback, where the admin
// console aggregates it together with the website's feedback.
//
// The prompt is a separate message rather than components on the answer
// itself: final answers are delivered through the delivery outbox, whose rows
// carry text only, and a rating row under the answer reads the same to users.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"

	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/store"
)

const feedbackCustomIDPrefix = "feedback:"

const (
	feedbackActionUp   = "up"
	feedbackActionDown = "down"

	// feedbackPromptText is deliberately terse: it follows every answer in a
	// channel that already carries a process record line.
	feedbackPromptText       = "這則回答有幫助嗎？"
	feedbackQuestionMaxRunes = 200
	feedbackForwardTimeout   = 10 * time.Second
	// gatewayFeedbackRetention bounds how long prompt rows (and the question
	// excerpts they carry) stay in state.db when a chat never rates or clears
	// them. The maintenance tick prunes older rows.
	gatewayFeedbackRetention = 30 * 24 * time.Hour
)

// feedbackCustomID builds "feedback:<shortID>:<action>". Well below Discord's
// 100-character custom_id limit.
func feedbackCustomID(shortID, action string) string {
	return feedbackCustomIDPrefix + shortID + ":" + action
}

// parseFeedbackCustomID splits "feedback:<shortID>:<action>" and validates the
// action.
func parseFeedbackCustomID(customID string) (shortID, action string, ok bool) {
	rest, found := strings.CutPrefix(customID, feedbackCustomIDPrefix)
	if !found {
		return "", "", false
	}
	shortID, action, found = strings.Cut(rest, ":")
	if !found || shortID == "" {
		return "", "", false
	}
	if action != feedbackActionUp && action != feedbackActionDown {
		return "", "", false
	}
	return shortID, action, true
}

// newFeedbackShortID mints a 16-hex-character id (64 bits): unguessable next
// to the asker/channel checks, and short enough for a readable custom_id.
func newFeedbackShortID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// feedbackInsertAttempts bounds the short-id collision retry loop. With 64-bit
// ids a single collision is already vanishingly unlikely.
const feedbackInsertAttempts = 3

// feedbackButtons builds the rating row. 👍 is Success (green), 👎 Danger
// (red); the asker's identity is enforced on click, not by visibility.
func feedbackButtons(shortID string) []discord.InteractiveComponent {
	return []discord.InteractiveComponent{
		discord.NewSuccessButton("👍", feedbackCustomID(shortID, feedbackActionUp)),
		discord.NewDangerButton("👎", feedbackCustomID(shortID, feedbackActionDown)),
	}
}

// feedbackRowFor builds the row a prompt stores. The question excerpt is
// redacted and clipped here so nothing sensitive reaches state.db.
func feedbackRowFor(shortID, platform string, target Target, turn FeedbackTurn) store.GatewayFeedback {
	turnMS := turn.TurnMS
	if turnMS < 0 {
		turnMS = 0
	}
	return store.GatewayFeedback{
		ShortID:   shortID,
		Platform:  platform,
		ChatID:    target.ChatID,
		UserID:    target.UserID,
		SessionID: turn.SessionID,
		Question:  clipRunes(redact.Redact(strings.TrimSpace(turn.Question)), feedbackQuestionMaxRunes),
		Tools:     feedbackToolsJSON(turn.Tools),
		TurnMS:    turnMS,
		CreatedAt: time.Now().UTC(),
	}
}

// feedbackToolsJSON renders the turn's tool names for storage. Names are
// deduplicated, clipped to the /internal/feedback contract (at most 20 names
// of at most 64 characters), and nothing is stored when the list is empty.
func feedbackToolsJSON(tools []string) string {
	out := make([]string, 0, len(tools))
	seen := make(map[string]bool, len(tools))
	for _, name := range tools {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if runes := []rune(name); len(runes) > 64 {
			name = string(runes[:64])
		}
		out = append(out, name)
		if len(out) == 20 {
			break
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return "[]"
	}
	return string(body)
}

// SendFeedbackPrompt implements FeedbackPromptAdapter. A nil store (feedback
// not configured) is a silent no-op so the turn is never affected.
func (a *DiscordAdapter) SendFeedbackPrompt(ctx context.Context, target Target, turn FeedbackTurn) error {
	if a == nil || a.quotaStore == nil {
		return nil
	}
	client := a.client()
	if client == nil {
		return errors.New("discord: not started")
	}
	channelID, err := parseChannelID(target.ChatID)
	if err != nil {
		return err
	}
	// Mint a short id and persist the row before sending, minting again on
	// the (astronomically rare) collision so the posted buttons always bind to
	// this turn's row.
	var (
		shortID string
		row     store.GatewayFeedback
	)
	for attempt := 0; attempt < feedbackInsertAttempts; attempt++ {
		shortID, err = newFeedbackShortID()
		if err != nil {
			return fmt.Errorf("discord: feedback id: %w", err)
		}
		row = feedbackRowFor(shortID, a.Name(), target, turn)
		inserted := false
		inserted, err = a.quotaStore.InsertGatewayFeedback(ctx, row)
		if err != nil {
			return fmt.Errorf("discord: store feedback prompt: %w", err)
		}
		if inserted {
			break
		}
		row = store.GatewayFeedback{}
		if attempt == feedbackInsertAttempts-1 {
			return errors.New("discord: could not allocate a feedback id")
		}
	}
	if row.ShortID == "" {
		return errors.New("discord: could not allocate a feedback id")
	}
	msg := newAgentMessage(feedbackPromptText).AddActionRow(feedbackButtons(shortID)...)
	if _, err := client.Rest.CreateMessage(channelID, msg, rest.WithCtx(nonNilCtx(ctx))); err != nil {
		// Keep the unrated row. A failed CreateMessage is ambiguous — Discord
		// may have created the message before the timeout/reset — so deleting
		// could leave a visible prompt whose buttons always answer "已失效";
		// keeping it is harmless when no message exists (unrated rows never
		// count in stats and /clear removes them) and correct when one does.
		return fmt.Errorf("discord: send feedback prompt: %w", err)
	}
	return nil
}

// handleTOSComponent handles the component interactions owned by the TOS
// integration — the 👍/👎 feedback buttons. Approval buttons stay in the
// core handler. Reports whether the interaction was consumed.
func (a *DiscordAdapter) handleTOSComponent(e *events.ComponentInteractionCreate) bool {
	if e == nil {
		return false
	}
	if strings.HasPrefix(e.Data.CustomID(), feedbackCustomIDPrefix) {
		a.handleFeedbackInteraction(e)
		return true
	}
	return false
}

// handleFeedbackInteraction serves one button click off disgo's event loop.
// The acknowledgement is sent before the (possibly slow) forward.
func (a *DiscordAdapter) handleFeedbackInteraction(e *events.ComponentInteractionCreate) {
	ctx := context.Background()
	ack, row, err := a.applyFeedbackInteraction(ctx, e.User().ID.String(), e.Channel().ID().String(), e.Data.CustomID())
	if err != nil {
		a.logf("discord: feedback: %v", err)
	}
	if ack != "" {
		_ = e.CreateMessage(discord.NewMessageCreate().
			WithContent(ack).
			WithEphemeral(true))
	}
	if row != nil {
		a.forwardFeedback(ctx, row.ShortID)
	}
}

// applyFeedbackInteraction validates one click and records the rating. It
// returns the ephemeral acknowledgement ("" means the click is ignored) and,
// on success, the updated row for forwarding.
func (a *DiscordAdapter) applyFeedbackInteraction(ctx context.Context, actorID, channelID, customID string) (string, *store.GatewayFeedback, error) {
	shortID, action, ok := parseFeedbackCustomID(customID)
	if !ok {
		return "", nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if a.quotaStore == nil {
		return "回饋功能暫時不可用。", nil, nil
	}
	row, err := a.quotaStore.GatewayFeedbackByID(ctx, shortID)
	if errors.Is(err, store.ErrGatewayFeedbackNotFound) {
		return "這則評分已失效。", nil, nil
	}
	if err != nil {
		return "回饋暫時無法儲存，請稍後再試。", nil, err
	}
	if row.Platform != a.Name() || row.ChatID != channelID {
		// A copied custom_id from another conversation: ignore silently.
		return "", nil, nil
	}
	if row.UserID != actorID {
		return "只有提問者可以評分這則回答。", nil, nil
	}
	rating := int64(1)
	if action == feedbackActionDown {
		rating = -1
	}
	rated, err := a.quotaStore.RateGatewayFeedback(ctx, shortID, row.Platform, row.ChatID, row.UserID, rating, "")
	if errors.Is(err, store.ErrGatewayFeedbackNotFound) {
		return "這則評分已失效。", nil, nil
	}
	if err != nil {
		return "回饋暫時無法儲存，請稍後再試。", nil, err
	}
	if rating == 1 {
		return "感謝回饋 👍", &rated, nil
	}
	return "感謝回饋。若方便，歡迎用 /ask 告訴我們哪裡可以更好。", &rated, nil
}

// feedbackHTTPClient is the forward's dedicated client. Redirects are refused
// so the X-Internal-Token header (and a 307/308 body) can never be replayed
// to a Location host: Go strips only Authorization and Cookie across hosts,
// not custom headers. Mirrors mcpserve's internal forwarder.
var feedbackHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// feedbackForwardLocks serializes forwards per prompt: once a forward owns
// its prompt's lock it re-reads the row, so two clicks on the same prompt can
// never post out of order, and an outcome can only be stamped for the rating
// it actually sent (MarkGatewayFeedbackForwarded is generation-guarded).
// Entries are reference-counted so the map does not grow with every rated
// turn, and a slow forward for one prompt never stalls other users' ratings.
var (
	feedbackForwardLocksMu sync.Mutex
	feedbackForwardLocks   = make(map[string]*feedbackForwardLock)
)

type feedbackForwardLock struct {
	mu   sync.Mutex
	refs int
}

// lockFeedbackForward blocks until the prompt's forward slot is free and
// returns the release function.
func lockFeedbackForward(shortID string) func() {
	feedbackForwardLocksMu.Lock()
	l := feedbackForwardLocks[shortID]
	if l == nil {
		l = &feedbackForwardLock{}
		feedbackForwardLocks[shortID] = l
	}
	l.refs++
	feedbackForwardLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		feedbackForwardLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(feedbackForwardLocks, shortID)
		}
		feedbackForwardLocksMu.Unlock()
	}
}

// forwardFeedback mirrors one prompt's current rating to tos-mcpd
// /internal/feedback. The row is re-read under the prompt's lock so the
// latest click wins no matter how the click goroutines interleave; the local
// row stays authoritative, and a failed forward is recorded (forward_error,
// surfaced by /admin status) without surfacing to the rater beyond the ack.
// There is deliberately no automatic retry.
func (a *DiscordAdapter) forwardFeedback(ctx context.Context, shortID string) {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.TOSBaseURL), "/")
	token := a.tosInternalToken()
	if base == "" || token == "" || a.quotaStore == nil {
		return
	}
	release := lockFeedbackForward(shortID)
	defer release()
	row, err := a.quotaStore.GatewayFeedbackByID(ctx, shortID)
	if errors.Is(err, store.ErrGatewayFeedbackNotFound) {
		return // /clear removed it between the click and the forward
	}
	if err != nil {
		a.logf("discord: feedback forward: %v", err)
		return
	}
	if row.Rating != 1 && row.Rating != -1 {
		return
	}
	// Identity enrichment only, and deliberately uncached: with no roles list
	// the bridge call is a read-only lookup (tos-mcpd never touches role plans
	// when the roles field is absent), but its role-blind answer must also
	// never land in the shared 60s cache, where the next turn would read a
	// chat quota computed without the user's roles.
	id, err := a.tosIdentityLookup(ctx, row.UserID, nil, false)
	if err != nil {
		// Identity is enrichment only; the rating still forwards.
		a.logf("discord: feedback identity: %v", err)
		id = tosIdentity{}
	}
	body, err := json.Marshal(feedbackForwardPayload(row, id))
	if err != nil {
		a.recordForward(ctx, row.ShortID, row.RatingSeq, err.Error())
		return
	}
	reqCtx, cancel := context.WithTimeout(nonNilCtx(ctx), feedbackForwardTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/internal/feedback", bytes.NewReader(body))
	if err != nil {
		a.recordForward(ctx, row.ShortID, row.RatingSeq, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", token)
	resp, err := feedbackHTTPClient.Do(req)
	if err != nil {
		a.logf("discord: forward feedback: %v", err)
		a.recordForward(ctx, row.ShortID, row.RatingSeq, err.Error())
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		msg := "tos-mcpd returned " + resp.Status
		a.logf("discord: forward feedback: %s", msg)
		a.recordForward(ctx, row.ShortID, row.RatingSeq, msg)
		return
	}
	a.recordForward(ctx, row.ShortID, row.RatingSeq, "")
}

// recordForward persists the forward outcome for the rating generation the
// forward actually sent (empty error means success).
func (a *DiscordAdapter) recordForward(ctx context.Context, shortID string, ratingSeq int64, forwardErr string) {
	if a.quotaStore == nil {
		return
	}
	updated, err := a.quotaStore.MarkGatewayFeedbackForwarded(ctx, shortID, ratingSeq, forwardErr)
	if err != nil {
		a.logf("discord: record feedback forward: %v", err)
		return
	}
	if !updated {
		// A re-rate (or /clear) superseded this generation; its own click
		// carries the bookkeeping now.
		return
	}
}

// feedbackForwardPayload shapes one rated row for POST /internal/feedback.
func feedbackForwardPayload(row store.GatewayFeedback, id tosIdentity) map[string]any {
	tools := []string{}
	if strings.TrimSpace(row.Tools) != "" {
		_ = json.Unmarshal([]byte(row.Tools), &tools)
	}
	return map[string]any{
		"user_id":          id.UserID, // 0 while unlinked
		"conversation_id":  feedbackConversationID(row),
		"rating":           row.Rating,
		"reason":           "",
		"note":             "",
		"question_excerpt": row.Question,
		"tools":            tools,
		"turn_ms":          row.TurnMS,
		"logged_in":        id.Linked,
	}
}

// feedbackConversationID scopes one prompt to its own conversation key:
// re-rating the same turn overwrites that row in tos-mcpd, while ratings of
// other turns stack instead of replacing each other.
func feedbackConversationID(row store.GatewayFeedback) string {
	return clipRunes("discord:"+row.ChatID+":"+row.ShortID, 128)
}

// shouldPromptFeedback reports whether a finished turn may carry a rating
// prompt: the turn must have succeeded and its answer must be in the channel
// now — an outbox row waiting on a retry (or a failed direct send) would make
// the prompt point at an answer the user cannot see yet.
func shouldPromptFeedback(runErr error, goneSession, delivered bool) bool {
	return runErr == nil && !goneSession && delivered
}

// promptFeedback asks an optional adapter to post its rating prompt after a
// successful turn. Prompt problems are logged; they never fail the turn.
func (r *Router) promptFeedback(ctx context.Context, adapter Adapter, target Target, turn FeedbackTurn) {
	fb, ok := adapter.(FeedbackPromptAdapter)
	if !ok {
		return
	}
	if err := fb.SendFeedbackPrompt(ctx, target, turn); err != nil {
		r.logf("gateway: feedback prompt: %v", err)
	}
}
