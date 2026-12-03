package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// UsageEntry is one API call recorded in usage_ledger.
type UsageEntry struct {
	Profile   string
	Source    string
	SessionID string
	Provider  string
	Model     string
	// Credential is the pool entry label (an environment variable name, never
	// the secret) that served the call; empty for single-key setups.
	Credential       string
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
	// PromptTokens is the normalized prompt total (see promptTokensSQL), the
	// denominator for a cache hit rate. It differs from InputTokens for
	// Anthropic, which reports cache tokens outside input_tokens.
	PromptTokens int
	EstimatedUSD float64
}

// SessionUsageTotals aggregates one session's usage rows.
type SessionUsageTotals struct {
	SessionID        string
	Title            string
	Calls            int
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	PromptTokens     int
	EstimatedUSD     float64
	LastUsed         time.Time
}

// promptTokensSQL normalizes one ledger row's prompt total across providers.
// OpenAI- and Gemini-compatible adapters report a prompt_tokens total that
// already includes cached tokens, so it doubles as the denominator; the
// Anthropic adapter reports cache reads and cache creations outside
// input_tokens, so they have to be added back. Using the raw input_tokens
// for everyone inflates the denominator of OpenAI-style rows and reports a
// cache hit rate roughly half of the real value.
func promptTokensSQL(alias string) string {
	return fmt.Sprintf("%[1]sinput_tokens + CASE WHEN lower(trim(%[1]sprovider)) IN ('anthropic','claude')"+
		" THEN %[1]scache_read_tokens + %[1]scache_write_tokens ELSE 0 END", alias)
}

// RecordUsage appends one API call to the usage ledger.
func (s *Store) RecordUsage(ctx context.Context, e UsageEntry) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: record usage: nil store")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO usage_ledger
		 (profile, source, session_id, provider, model, credential,
		  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, estimated_usd)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Profile, e.Source, nullString(e.SessionID), e.Provider, e.Model, e.Credential,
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
		        COALESCE(SUM(`+promptTokensSQL("")+`),0),
		        COALESCE(SUM(estimated_usd),0)
		 FROM usage_ledger WHERE ts >= ?`,
		formatDBTime(since)).Scan(
		&t.Calls, &t.InputTokens, &t.OutputTokens, &t.CacheReadTokens, &t.CacheWriteTokens,
		&t.PromptTokens, &t.EstimatedUSD)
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
		        COALESCE(SUM(`+promptTokensSQL("")+`),0),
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
		if err := rows.Scan(&t.Source, &t.Calls, &t.InputTokens, &t.OutputTokens, &t.CacheReadTokens,
			&t.CacheWriteTokens, &t.PromptTokens, &t.EstimatedUSD); err != nil {
			return nil, fmt.Errorf("store: usage by source: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UsageTotalsBySessionSince aggregates usage rows at or after since grouped by
// session, most recently used first. Rows recorded without a session id are
// grouped under the empty id so they stay visible (as unattributed usage).
func (s *Store) UsageTotalsBySessionSince(ctx context.Context, since time.Time) ([]SessionUsageTotals, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT COALESCE(u.session_id,''),
		        COALESCE(s.title,''),
		        COALESCE(COUNT(*),0),
		        COALESCE(SUM(u.input_tokens),0),
		        COALESCE(SUM(u.output_tokens),0),
		        COALESCE(SUM(u.cache_read_tokens),0),
		        COALESCE(SUM(u.cache_write_tokens),0),
		        COALESCE(SUM(`+promptTokensSQL("u.")+`),0),
		        COALESCE(SUM(u.estimated_usd),0),
		        COALESCE(MAX(u.ts),'')
		 FROM usage_ledger u
		 LEFT JOIN sessions s ON s.id = u.session_id
		 WHERE u.ts >= ?
		 GROUP BY u.session_id
		 ORDER BY MAX(u.ts) DESC`,
		formatDBTime(since))
	if err != nil {
		return nil, fmt.Errorf("store: usage by session: %w", err)
	}
	defer rows.Close()
	var out []SessionUsageTotals
	for rows.Next() {
		var t SessionUsageTotals
		var last string
		if err := rows.Scan(&t.SessionID, &t.Title, &t.Calls, &t.InputTokens, &t.OutputTokens,
			&t.CacheReadTokens, &t.CacheWriteTokens, &t.PromptTokens, &t.EstimatedUSD, &last); err != nil {
			return nil, fmt.Errorf("store: usage by session: %w", err)
		}
		t.LastUsed = parseStoredTime(last)
		out = append(out, t)
	}
	return out, rows.Err()
}

// parseStoredTime reads a ledger timestamp. CURRENT_TIMESTAMP defaults carry
// second precision; explicit writes use the microsecond dbTimeLayout.
func parseStoredTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{dbTimeLayout, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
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
