package store

import (
	"context"
	"fmt"
	"time"
)

// UsageEntry is one API call recorded in usage_ledger.
type UsageEntry struct {
	Profile          string
	Source           string
	SessionID        string
	Provider         string
	Model            string
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	EstimatedUSD     float64
}

// UsageTotals aggregates usage rows.
type UsageTotals struct {
	Source           string
	Calls            int
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	EstimatedUSD     float64
}

// RecordUsage appends one API call to the usage ledger.
func (s *Store) RecordUsage(ctx context.Context, e UsageEntry) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: record usage: nil store")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_ledger
		 (profile, source, session_id, provider, model,
		  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, estimated_usd)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Profile, e.Source, nullString(e.SessionID), e.Provider, e.Model,
		e.InputTokens, e.OutputTokens, e.CacheReadTokens, e.CacheWriteTokens, e.EstimatedUSD)
	if err != nil {
		return fmt.Errorf("store: record usage: %w", err)
	}
	return nil
}

// nullString stores an empty string as NULL.
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// UsageTotalsSince aggregates every usage row at or after since.
func (s *Store) UsageTotalsSince(ctx context.Context, since time.Time) (UsageTotals, error) {
	var t UsageTotals
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(COUNT(*),0),
		        COALESCE(SUM(input_tokens),0),
		        COALESCE(SUM(output_tokens),0),
		        COALESCE(SUM(cache_read_tokens),0),
		        COALESCE(SUM(cache_write_tokens),0),
		        COALESCE(SUM(estimated_usd),0)
		 FROM usage_ledger WHERE ts >= ?`,
		formatDBTime(since)).Scan(
		&t.Calls, &t.InputTokens, &t.OutputTokens, &t.CacheReadTokens, &t.CacheWriteTokens, &t.EstimatedUSD)
	if err != nil {
		return UsageTotals{}, fmt.Errorf("store: usage totals: %w", err)
	}
	return t, nil
}

// UsageTotalsBySourceSince aggregates usage rows at or after since grouped by
// source, biggest spend first.
func (s *Store) UsageTotalsBySourceSince(ctx context.Context, since time.Time) ([]UsageTotals, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT COALESCE(source,''),
		        COALESCE(COUNT(*),0),
		        COALESCE(SUM(input_tokens),0),
		        COALESCE(SUM(output_tokens),0),
		        COALESCE(SUM(cache_read_tokens),0),
		        COALESCE(SUM(cache_write_tokens),0),
		        COALESCE(SUM(estimated_usd),0)
		 FROM usage_ledger WHERE ts >= ?
		 GROUP BY source
		 ORDER BY SUM(estimated_usd) DESC, source`,
		formatDBTime(since))
	if err != nil {
		return nil, fmt.Errorf("store: usage by source: %w", err)
	}
	defer rows.Close()
	var out []UsageTotals
	for rows.Next() {
		var t UsageTotals
		if err := rows.Scan(&t.Source, &t.Calls, &t.InputTokens, &t.OutputTokens, &t.CacheReadTokens, &t.CacheWriteTokens, &t.EstimatedUSD); err != nil {
			return nil, fmt.Errorf("store: usage by source: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UsageUSDSince sums the estimated USD cost at or after since.
func (s *Store) UsageUSDSince(ctx context.Context, since time.Time) (float64, error) {
	var total float64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(estimated_usd),0) FROM usage_ledger WHERE ts >= ?`,
		formatDBTime(since)).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("store: usage usd: %w", err)
	}
	return total, nil
}

// SessionUsageUSD sums the estimated USD cost recorded for one session.
func (s *Store) SessionUsageUSD(ctx context.Context, sessionID string) (float64, error) {
	if sessionID == "" {
		return 0, nil
	}
	var total float64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(estimated_usd),0) FROM usage_ledger WHERE session_id = ?`,
		sessionID).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("store: session usage usd: %w", err)
	}
	return total, nil
}
