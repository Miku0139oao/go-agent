package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MCPQuotaReservation reports the outcome of ReserveMCPQuota.
type MCPQuotaReservation struct {
	// Allowed is false when a daily limit is already reached; nothing was
	// counted in that case.
	Allowed bool
	// Requests is this guest's request count for the day, including the
	// reserved request when Allowed.
	Requests int
	// GlobalRequests is the day's total across all clients and guests,
	// including the reserved request when Allowed.
	GlobalRequests int
}

// ReserveMCPQuota atomically checks the guest MCP server's daily limits and,
// when both allow it, counts one request for (client, guestID, day) before
// returning. The transaction runs with _txlock=immediate, so two gateway
// processes cannot both pass the check and exceed a limit.
func (s *Store) ReserveMCPQuota(ctx context.Context, client, guestID, day string, guestLimit, globalLimit int) (MCPQuotaReservation, error) {
	var res MCPQuotaReservation
	if s == nil || s.db == nil {
		return res, errors.New("store: mcp quota: database is not open")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var guest int
		err := tx.QueryRowContext(ctx,
			`SELECT requests FROM mcp_quota WHERE client = ? AND guest_id = ? AND day = ?`,
			client, guestID, day).Scan(&guest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var global int
		// The webui's per-address rows (client "webui-ip-*") mirror requests
		// that the per-guest rows already count; summing them here would make
		// every web request consume two units of the global daily budget.
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(requests), 0) FROM mcp_quota WHERE day = ? AND client NOT LIKE 'webui-ip-%'`, day).Scan(&global); err != nil {
			return err
		}
		res.Requests = guest
		res.GlobalRequests = global
		if guestLimit > 0 && guest >= guestLimit {
			return nil
		}
		if globalLimit > 0 && global >= globalLimit {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO mcp_quota (client, guest_id, day, requests, updated_at)
			 VALUES (?, ?, ?, 1, ?)
			 ON CONFLICT(client, guest_id, day)
			 DO UPDATE SET requests = requests + 1, updated_at = excluded.updated_at`,
			client, guestID, day, formatDBTime(nowUTC())); err != nil {
			return err
		}
		res.Allowed = true
		res.Requests = guest + 1
		res.GlobalRequests = global + 1
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("store: mcp quota: %w", err)
	}
	return res, nil
}

// AddMCPQuotaTokens adds one request's token usage to the day's row. It is
// accounting only (the daily request count already reserved the call), so
// callers may treat an error as non-fatal.
func (s *Store) AddMCPQuotaTokens(ctx context.Context, client, guestID, day string, tokens int) error {
	if s == nil || s.db == nil {
		return errors.New("store: mcp quota: database is not open")
	}
	if tokens <= 0 {
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE mcp_quota SET tokens = tokens + ?, updated_at = ? WHERE client = ? AND guest_id = ? AND day = ?`,
		tokens, formatDBTime(nowUTC()), client, guestID, day); err != nil {
		return fmt.Errorf("store: mcp quota tokens: %w", err)
	}
	return nil
}

// MCPQuotaFor returns the recorded counts for one guest-day.
func (s *Store) MCPQuotaFor(ctx context.Context, client, guestID, day string) (requests, tokens int, err error) {
	if s == nil || s.db == nil {
		return 0, 0, errors.New("store: mcp quota: database is not open")
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT requests, tokens FROM mcp_quota WHERE client = ? AND guest_id = ? AND day = ?`,
		client, guestID, day).Scan(&requests, &tokens)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("store: mcp quota: %w", err)
	}
	return requests, tokens, nil
}
