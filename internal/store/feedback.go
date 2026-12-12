package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// GatewayFeedback is one 👍/👎 rating prompt bound to a gateway turn. The
// gateway inserts a row when it posts the prompt under a final answer and
// fills in Rating when the asker clicks a button; the admin status command
// reads aggregates, and the gateway forwards rated rows to tos-mcpd
// (/internal/feedback) best-effort.
//
// The table lives outside schemaStatements (like the delivery outbox) because
// only the gateway needs it; every method applies the DDL lazily.
type GatewayFeedback struct {
	ShortID   string
	Platform  string
	ChatID    string
	UserID    string
	SessionID string
	Question  string
	// Tools is a JSON array of tool names the turn used (may be empty).
	Tools  string
	TurnMS int64
	// Rating is 0 while unrated, 1 for 👍 and -1 for 👎.
	Rating int64
	// RatingSeq increments on every rating (re-grades included) and is the
	// generation guard for forwards: an outcome can only stamp the rating it
	// was actually sent for.
	RatingSeq int64
	Reason    string

	CreatedAt    time.Time
	RatedAt      time.Time
	ForwardedAt  time.Time
	ForwardError string
}

// ErrGatewayFeedbackNotFound reports a missing row — or, on the scoped
// methods, a row that exists but belongs to another platform/chat/user.
var ErrGatewayFeedbackNotFound = errors.New("store: gateway feedback not found")

var gatewayFeedbackSchema = []string{
	`CREATE TABLE IF NOT EXISTS gateway_feedback (
		short_id      TEXT PRIMARY KEY,
		platform      TEXT NOT NULL,
		chat_id       TEXT NOT NULL,
		user_id       TEXT NOT NULL,
		session_id    TEXT NOT NULL DEFAULT '',
		question      TEXT NOT NULL DEFAULT '',
		tools         TEXT NOT NULL DEFAULT '[]',
		turn_ms       INTEGER NOT NULL DEFAULT 0,
		rating        INTEGER NOT NULL DEFAULT 0,
		rating_seq    INTEGER NOT NULL DEFAULT 0,
		reason        TEXT NOT NULL DEFAULT '',
		created_at    DATETIME NOT NULL,
		rated_at      DATETIME,
		forwarded_at  DATETIME,
		forward_error TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_gateway_feedback_created ON gateway_feedback(created_at)`,
}

const gatewayFeedbackColumns = `short_id, platform, chat_id, user_id, session_id, question,
	tools, turn_ms, rating, rating_seq, reason, created_at, rated_at, forwarded_at, forward_error`

// ensureFeedback applies the feedback DDL. Like ensureOutbox it must run
// before any transaction is opened (single pooled connection).
func (s *Store) ensureFeedback(ctx context.Context) error {
	s.feedbackOnce.Do(func() {
		var err error
		for _, stmt := range gatewayFeedbackSchema {
			if _, err = s.db.ExecContext(ctx, stmt); err != nil {
				err = fmt.Errorf("store: feedback schema: %w", err)
				break
			}
		}
		if err == nil {
			// rating_seq was added after the first development databases
			// existed; add it lazily, mirroring the outbox columns.
			exists, cerr := columnExists(ctx, s.db, "gateway_feedback", "rating_seq")
			if cerr != nil {
				err = fmt.Errorf("store: feedback schema rating_seq: %w", cerr)
			} else if !exists {
				if _, err = s.db.ExecContext(ctx,
					`ALTER TABLE gateway_feedback ADD COLUMN rating_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
					err = fmt.Errorf("store: feedback schema rating_seq: %w", err)
				}
			}
		}
		s.feedbackErr = err
	})
	return s.feedbackErr
}

func scanGatewayFeedback(scan func(dest ...any) error) (GatewayFeedback, error) {
	var f GatewayFeedback
	var created, rated, forwarded sql.NullTime
	if err := scan(
		&f.ShortID, &f.Platform, &f.ChatID, &f.UserID, &f.SessionID, &f.Question,
		&f.Tools, &f.TurnMS, &f.Rating, &f.RatingSeq, &f.Reason, &created, &rated, &forwarded,
		&f.ForwardError,
	); err != nil {
		return GatewayFeedback{}, err
	}
	if created.Valid {
		f.CreatedAt = created.Time.UTC()
	}
	if rated.Valid {
		f.RatedAt = rated.Time.UTC()
	}
	if forwarded.Valid {
		f.ForwardedAt = forwarded.Time.UTC()
	}
	return f, nil
}

// InsertGatewayFeedback stores one prompt row and reports whether it was
// actually inserted: a duplicate short id is a no-op (inserted=false) so the
// caller can mint a fresh id instead of posting buttons bound to an older
// turn. An empty CreatedAt defaults to now.
func (s *Store) InsertGatewayFeedback(ctx context.Context, f GatewayFeedback) (inserted bool, err error) {
	shortID := strings.TrimSpace(f.ShortID)
	if shortID == "" {
		return false, errors.New("store: feedback short id is required")
	}
	if strings.TrimSpace(f.Platform) == "" || strings.TrimSpace(f.ChatID) == "" ||
		strings.TrimSpace(f.UserID) == "" {
		return false, errors.New("store: feedback platform, chat and user are required")
	}
	if err := s.ensureFeedback(ctx); err != nil {
		return false, err
	}
	created := f.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	if f.Tools == "" {
		f.Tools = "[]"
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO gateway_feedback (`+gatewayFeedbackColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, '', ?, NULL, NULL, '')
		ON CONFLICT(short_id) DO NOTHING`,
		shortID, f.Platform, f.ChatID, f.UserID, f.SessionID, f.Question,
		f.Tools, f.TurnMS, created.UTC())
	if err != nil {
		return false, fmt.Errorf("store: insert gateway feedback: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: insert gateway feedback: %w", err)
	}
	return n > 0, nil
}

// GatewayFeedbackByID loads one row by short id regardless of scope. The
// caller enforces platform/chat/user itself so it can distinguish "expired"
// from "not yours".
func (s *Store) GatewayFeedbackByID(ctx context.Context, shortID string) (GatewayFeedback, error) {
	if err := s.ensureFeedback(ctx); err != nil {
		return GatewayFeedback{}, err
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+gatewayFeedbackColumns+` FROM gateway_feedback WHERE short_id = ?`,
		strings.TrimSpace(shortID))
	f, err := scanGatewayFeedback(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayFeedback{}, ErrGatewayFeedbackNotFound
	}
	if err != nil {
		return GatewayFeedback{}, fmt.Errorf("store: load gateway feedback: %w", err)
	}
	return f, nil
}

// RateGatewayFeedback records a rating, scoped to the row's platform, chat
// and user so a short id from one conversation can never rate another's turn.
// Re-rating overwrites (users may change their mind) and resets the forward
// bookkeeping: the new rating is a new forward candidate, so a stale
// forwarded_at/forward_error from the previous rating must not survive. The
// updated row is returned for forwarding.
func (s *Store) RateGatewayFeedback(ctx context.Context, shortID, platform, chatID, userID string, rating int64, reason string) (GatewayFeedback, error) {
	if rating != 1 && rating != -1 {
		return GatewayFeedback{}, errors.New("store: feedback rating must be 1 or -1")
	}
	if err := s.ensureFeedback(ctx); err != nil {
		return GatewayFeedback{}, err
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		`UPDATE gateway_feedback SET rating = ?, reason = ?, rated_at = ?, rating_seq = rating_seq + 1,
			forwarded_at = NULL, forward_error = ''
		 WHERE short_id = ? AND platform = ? AND chat_id = ? AND user_id = ?`,
		rating, reason, now, strings.TrimSpace(shortID), platform, chatID, userID)
	if err != nil {
		return GatewayFeedback{}, fmt.Errorf("store: rate gateway feedback: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return GatewayFeedback{}, ErrGatewayFeedbackNotFound
	}
	return s.GatewayFeedbackByID(ctx, shortID)
}

// MarkGatewayFeedbackForwarded records the outcome of the tos-mcpd forward
// for one rating generation (RatingSeq). A re-rate bumps the sequence, so an
// outcome from a superseded rating updates nothing (updated=false) and cannot
// overwrite the bookkeeping of a rating that is still current. forwardErr
// empty means success (forwarded_at set, error cleared); otherwise
// forwarded_at is cleared and the error is kept for the admin/status view.
func (s *Store) MarkGatewayFeedbackForwarded(ctx context.Context, shortID string, ratingSeq int64, forwardErr string) (updated bool, err error) {
	if err := s.ensureFeedback(ctx); err != nil {
		return false, err
	}
	if ratingSeq <= 0 {
		// Unrated rows have no forward outcome.
		return false, nil
	}
	var res sql.Result
	if strings.TrimSpace(forwardErr) == "" {
		res, err = s.db.ExecContext(ctx,
			`UPDATE gateway_feedback SET forwarded_at = ?, forward_error = ''
			 WHERE short_id = ? AND rating_seq = ?`,
			time.Now().UTC(), strings.TrimSpace(shortID), ratingSeq)
	} else {
		res, err = s.db.ExecContext(ctx,
			`UPDATE gateway_feedback SET forwarded_at = NULL, forward_error = ?
			 WHERE short_id = ? AND rating_seq = ?`,
			trimToRunes(forwardErr, 300), strings.TrimSpace(shortID), ratingSeq)
	}
	if err != nil {
		return false, fmt.Errorf("store: mark gateway feedback forwarded: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: mark gateway feedback forwarded: %w", err)
	}
	return n > 0, nil
}

// DeleteGatewayFeedbackForChat removes every feedback row of one chat and
// reports how many were deleted. /clear uses it so stored question excerpts
// do not outlive a command that scrubs the rest of the chat's artifacts.
func (s *Store) DeleteGatewayFeedbackForChat(ctx context.Context, platform, chatID string) (int64, error) {
	if strings.TrimSpace(platform) == "" || strings.TrimSpace(chatID) == "" {
		return 0, nil
	}
	if err := s.ensureFeedback(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM gateway_feedback WHERE platform = ? AND chat_id = ?`,
		platform, chatID)
	if err != nil {
		return 0, fmt.Errorf("store: delete gateway feedback for chat: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete gateway feedback for chat: %w", err)
	}
	return n, nil
}

// GatewayFeedbackStats counts rated rows at or after since: up (rating 1) and
// down (rating -1).
func (s *Store) GatewayFeedbackStats(ctx context.Context, since time.Time) (up, down int64, err error) {
	if err := s.ensureFeedback(ctx); err != nil {
		return 0, 0, err
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN rating = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN rating = -1 THEN 1 ELSE 0 END), 0)
		 FROM gateway_feedback WHERE rated_at IS NOT NULL AND rated_at >= ?`,
		since.UTC())
	if err := row.Scan(&up, &down); err != nil {
		return 0, 0, fmt.Errorf("store: gateway feedback stats: %w", err)
	}
	return up, down, nil
}

// GatewayFeedbackForwardFailures counts rated rows at or after since whose
// latest forward attempt failed, so the admin status command can show that a
// rating never reached tos-mcpd.
func (s *Store) GatewayFeedbackForwardFailures(ctx context.Context, since time.Time) (int64, error) {
	if err := s.ensureFeedback(ctx); err != nil {
		return 0, err
	}
	var n int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM gateway_feedback
		 WHERE rated_at IS NOT NULL AND rated_at >= ? AND forward_error <> ''`,
		since.UTC()).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: gateway feedback forward failures: %w", err)
	}
	return n, nil
}

// PruneGatewayFeedback deletes rows created before cutoff and reports how many
// were removed. The gateway's maintenance tick calls it so prompts a chat
// never rates — and the question excerpts they carry — do not accumulate in
// state.db forever.
func (s *Store) PruneGatewayFeedback(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := s.ensureFeedback(ctx); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM gateway_feedback WHERE created_at < ?`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("store: prune gateway feedback: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: prune gateway feedback: %w", err)
	}
	return n, nil
}

// trimToRunes clips s to at most max runes.
func trimToRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return ""
	}
	return string(runes[:max-1]) + "…"
}
