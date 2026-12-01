package store

import (
	"context"
	"testing"
	"time"
)

func TestUsageLedgerRecordAndAggregate(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "cli")
	now := time.Now()

	record := func(e UsageEntry) {
		t.Helper()
		if err := s.RecordUsage(ctx, e); err != nil {
			t.Fatalf("RecordUsage: %v", err)
		}
	}
	record(UsageEntry{Profile: "default", Source: "cli", SessionID: sess.ID,
		Provider: "openai", Model: "gpt-4o", InputTokens: 100, OutputTokens: 10, EstimatedUSD: 0.5})
	record(UsageEntry{Profile: "default", Source: "cron",
		Provider: "openai", Model: "gpt-4o-mini", InputTokens: 50, OutputTokens: 5, EstimatedUSD: 0.1})

	totals, err := s.UsageTotalsSince(ctx, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if totals.Calls != 2 || totals.InputTokens != 150 || totals.OutputTokens != 15 {
		t.Fatalf("totals = %+v", totals)
	}
	if totals.EstimatedUSD < 0.599 || totals.EstimatedUSD > 0.601 {
		t.Fatalf("totals usd = %v", totals.EstimatedUSD)
	}

	bySource, err := s.UsageTotalsBySourceSince(ctx, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(bySource) != 2 || bySource[0].Source != "cli" || bySource[1].Source != "cron" {
		t.Fatalf("by source = %+v", bySource)
	}

	sessionUSD, err := s.SessionUsageUSD(ctx, sess.ID)
	if err != nil || sessionUSD < 0.499 || sessionUSD > 0.501 {
		t.Fatalf("session usd = %v (err=%v)", sessionUSD, err)
	}
	dayUSD, err := s.UsageUSDSince(ctx, now.Add(-time.Minute))
	if err != nil || dayUSD < 0.599 || dayUSD > 0.601 {
		t.Fatalf("day usd = %v (err=%v)", dayUSD, err)
	}

	none, err := s.UsageTotalsSince(ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if none.Calls != 0 || none.EstimatedUSD != 0 {
		t.Fatalf("future window totals = %+v", none)
	}
}
