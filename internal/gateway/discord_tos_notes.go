//go:build tos

// Shared-note review DM notifier.
//
// After a tos-ai.app user submits a private note to the shared knowledge layer
// (tos_remember(propose=true) / tos_propose_note or the account page), tos-mcpd
// queues the proposal and exposes it at /internal/discord/note-review-pending
// together with the linked reviewers (active admins and certified experts with
// a Discord account). This loop polls that endpoint, DMs every reviewer except
// the submitter, and acknowledges the proposals once at least one DM went out
// (or every recipient failed permanently). Proposals nobody could be notified
// about stay queued for the next tick.
package gateway

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	// tosNoteReviewPollInterval is how often the notifier asks tos-mcpd for
	// pending shared-note proposals.
	tosNoteReviewPollInterval = 2 * time.Minute
	// tosNoteReviewMaxText bounds the note excerpt inside a DM.
	tosNoteReviewMaxText = 1200
)

type tosNoteReviewItem struct {
	ID         int    `json:"id"`
	UserID     int64  `json:"user_id"`
	Username   string `json:"username"`
	Kind       string `json:"kind"`
	Key        string `json:"key"`
	Text       string `json:"text"`
	Status     string `json:"status"`
	ProposedAt string `json:"proposed_at"`
}

type tosNoteReviewer struct {
	UserID    int64  `json:"user_id"`
	Username  string `json:"username"`
	DiscordID string `json:"discord_id"`
	Role      string `json:"role"`
	IsExpert  bool   `json:"is_expert"`
}

type tosNoteReviewPendingWire struct {
	Items     []tosNoteReviewItem `json:"items"`
	Reviewers []tosNoteReviewer   `json:"reviewers"`
}

// noteReviewNotifierState is the notifier's in-memory bookkeeping; only the
// noteReviewNotifyLoop goroutine touches it.
type noteReviewNotifierState struct {
	// ackPending holds proposal IDs already handled (DM delivered or no
	// reachable reviewer left) whose /note-review-notified report has not
	// succeeded yet, so a failed report never sends duplicate DMs.
	ackPending map[int64]bool
}

func newNoteReviewNotifierState() *noteReviewNotifierState {
	return &noteReviewNotifierState{ackPending: make(map[int64]bool)}
}

// noteReviewNotifyLoop polls pending proposals and DMs reviewers.
func (a *DiscordAdapter) noteReviewNotifyLoop(ctx context.Context) {
	st := newNoteReviewNotifierState()
	ticker := time.NewTicker(tosNoteReviewPollInterval)
	defer ticker.Stop()
	for {
		a.noteReviewNotifyOnce(ctx, st)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// noteReviewNotifyOnce runs one poll → DM reviewers → acknowledge pass.
func (a *DiscordAdapter) noteReviewNotifyOnce(ctx context.Context, st *noteReviewNotifierState) {
	if ctx.Err() != nil || st == nil {
		return
	}
	wire, err := a.tosNoteReviewPending(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logf("discord: note review notify: pending: %v", err)
		}
		return
	}
	if len(wire.Items) == 0 {
		a.flushNoteReviewAcks(ctx, st)
		return
	}
	if len(wire.Reviewers) == 0 {
		// No linked reviewer can receive a DM yet; keep the proposals queued.
		return
	}
	link := tosNoteReviewLink(a.cfg.LoginURL)
	deliveredItems := 0
	for _, item := range wire.Items {
		if ctx.Err() != nil {
			break
		}
		if st.ackPending[int64(item.ID)] {
			continue
		}
		delivered, transient, attempted := 0, 0, 0
		for _, rv := range wire.Reviewers {
			if strings.TrimSpace(rv.DiscordID) == "" || rv.UserID == item.UserID {
				continue
			}
			attempted++
			if _, err := a.DiscordSendDM(ctx, rv.DiscordID, tosNoteReviewDM(item, link)); err != nil {
				if checkupDMPermanentFailure(err) {
					a.logf("discord: note review notify: 無法私訊審核者 %s（筆記 #%d），略過：%v", rv.DiscordID, item.ID, err)
					continue
				}
				transient++
				a.logf("discord: note review notify: DM to reviewer %s failed (note #%d): %v", rv.DiscordID, item.ID, err)
				continue
			}
			delivered++
		}
		// Acknowledge when at least one reviewer received the DM (so the
		// others are not spammed again), when no reviewer needed a DM, or
		// when every failure was permanent. Only a transient failure with
		// zero deliveries keeps the proposal queued for a retry.
		if delivered > 0 || transient == 0 || attempted == 0 {
			st.ackPending[int64(item.ID)] = true
			if delivered > 0 {
				deliveredItems++
			}
		}
	}
	a.flushNoteReviewAcks(ctx, st)
	if deliveredItems > 0 {
		a.logf("discord: note review notify: 已私訊通知 %d 則共用筆記投稿的審核者", deliveredItems)
	}
}

// flushNoteReviewAcks reports handled proposal IDs to tos-mcpd. The report
// uses a detached context so a shutdown mid-batch still records the DMs that
// went out; failed reports keep the IDs in ackPending (skipping their DMs
// next tick) until the report succeeds.
func (a *DiscordAdapter) flushNoteReviewAcks(ctx context.Context, st *noteReviewNotifierState) {
	if len(st.ackPending) == 0 {
		return
	}
	ids := make([]int64, 0, len(st.ackPending))
	for id := range st.ackPending {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(nonNilCtx(ctx)), tosCheckupStatusTimeout)
	defer cancel()
	if err := a.tosNoteReviewNotified(ackCtx, ids); err != nil {
		a.logf("discord: note review notify: mark notified: %v（將在下次輪詢重試，不重複私訊）", err)
		return
	}
	for _, id := range ids {
		delete(st.ackPending, id)
	}
}

func (a *DiscordAdapter) tosNoteReviewPending(ctx context.Context) (*tosNoteReviewPendingWire, error) {
	var out tosNoteReviewPendingWire
	if err := a.tosInternalPost(ctx, "/internal/discord/note-review-pending", map[string]any{}, &out, tosCheckupStatusTimeout); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *DiscordAdapter) tosNoteReviewNotified(ctx context.Context, noteIDs []int64) error {
	return a.tosInternalPost(ctx, "/internal/discord/note-review-notified", map[string]any{"note_ids": noteIDs}, nil, tosCheckupStatusTimeout)
}

// tosNoteReviewLink derives the public review page origin from the configured
// login URL (the TOS base URL itself is the loopback internal origin).
func tosNoteReviewLink(loginURL string) string {
	raw := strings.TrimSpace(loginURL)
	if raw == "" {
		return "/admin/notes"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimRight(raw, "/") + "/admin/notes"
	}
	return u.Scheme + "://" + u.Host + "/admin/notes"
}

// tosNoteReviewDM renders one private review request for a reviewer.
func tosNoteReviewDM(item tosNoteReviewItem, link string) string {
	who := strings.TrimSpace(item.Username)
	if who == "" {
		who = "使用者"
	}
	topic := strings.TrimSpace(item.Kind)
	if k := strings.TrimSpace(item.Key); k != "" {
		if topic != "" {
			topic += "／" + k
		} else {
			topic = k
		}
	}
	if topic == "" {
		topic = "其他"
	}
	text := strings.TrimSpace(item.Text)
	if r := []rune(text); len(r) > tosNoteReviewMaxText {
		text = string(r[:tosNoteReviewMaxText]) + "…"
	}
	return fmt.Sprintf("📝 共用筆記投稿待審核\n%s 投稿了筆記 #%d（%s）：\n%s\n\n請到 %s 審核（達人／管理員）。",
		who, item.ID, topic, text, link)
}
