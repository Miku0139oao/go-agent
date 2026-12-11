package store

import (
	"context"
	"testing"
)

func TestReserveMCPQuotaEnforcesGuestAndGlobalLimits(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const day = "2026-12-11"

	res, err := s.ReserveMCPQuota(ctx, "web", "alice", day, 2, 3)
	if err != nil {
		t.Fatalf("reserve 1: %v", err)
	}
	if !res.Allowed || res.Requests != 1 || res.GlobalRequests != 1 {
		t.Fatalf("reserve 1 = %+v, want allowed with 1/1", res)
	}
	res, err = s.ReserveMCPQuota(ctx, "web", "alice", day, 2, 3)
	if err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	if !res.Allowed || res.Requests != 2 || res.GlobalRequests != 2 {
		t.Fatalf("reserve 2 = %+v, want allowed with 2/2", res)
	}
	// Guest limit reached; the refused call must not be counted.
	res, err = s.ReserveMCPQuota(ctx, "web", "alice", day, 2, 3)
	if err != nil {
		t.Fatalf("reserve 3: %v", err)
	}
	if res.Allowed || res.Requests != 2 || res.GlobalRequests != 2 {
		t.Fatalf("reserve 3 = %+v, want refused at 2/2", res)
	}

	// Another guest still fits inside the global limit.
	res, err = s.ReserveMCPQuota(ctx, "web", "bob", day, 2, 3)
	if err != nil {
		t.Fatalf("reserve bob: %v", err)
	}
	if !res.Allowed || res.Requests != 1 || res.GlobalRequests != 3 {
		t.Fatalf("reserve bob = %+v, want allowed with 1/3", res)
	}
	// Global limit reached.
	res, err = s.ReserveMCPQuota(ctx, "web", "carol", day, 2, 3)
	if err != nil {
		t.Fatalf("reserve carol: %v", err)
	}
	if res.Allowed || res.GlobalRequests != 3 {
		t.Fatalf("reserve carol = %+v, want refused at global 3", res)
	}
	if res.GlobalRequests != 3 {
		t.Fatalf("global requests after refusal = %d, want 3", res.GlobalRequests)
	}

	// A new day starts clean, and counts are per (client, guest).
	res, err = s.ReserveMCPQuota(ctx, "web", "alice", "2026-12-12", 2, 3)
	if err != nil {
		t.Fatalf("reserve next day: %v", err)
	}
	if !res.Allowed || res.Requests != 1 {
		t.Fatalf("next day = %+v, want allowed with 1", res)
	}
	req, _, err := s.MCPQuotaFor(ctx, "web", "alice", day)
	if err != nil {
		t.Fatalf("MCPQuotaFor: %v", err)
	}
	if req != 2 {
		t.Fatalf("alice requests today = %d, want 2", req)
	}
}

func TestReserveMCPQuotaGlobalIgnoresPerIPRows(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const day = "2026-12-11"
	// The webui mirrors each accepted request into a per-address row
	// (client "webui-ip-*"); those rows must not count toward the shared
	// global budget or every web request would consume two units.
	for i := 0; i < 2; i++ {
		if res, err := s.ReserveMCPQuota(ctx, "webui-ip-anon", "deadbeef", day, 0, 0); err != nil || !res.Allowed {
			t.Fatalf("ip row %d: %+v %v", i, res, err)
		}
	}
	res, err := s.ReserveMCPQuota(ctx, "web", "alice", day, 5, 2)
	if err != nil {
		t.Fatalf("reserve alice: %v", err)
	}
	if !res.Allowed || res.GlobalRequests != 1 {
		t.Fatalf("reserve alice = %+v, want allowed at global 1", res)
	}
	res, err = s.ReserveMCPQuota(ctx, "web", "bob", day, 5, 2)
	if err != nil {
		t.Fatalf("reserve bob: %v", err)
	}
	if !res.Allowed || res.GlobalRequests != 2 {
		t.Fatalf("reserve bob = %+v, want allowed at global 2", res)
	}
	res, err = s.ReserveMCPQuota(ctx, "web", "carol", day, 5, 2)
	if err != nil {
		t.Fatalf("reserve carol: %v", err)
	}
	if res.Allowed {
		t.Fatalf("carol = %+v, want refused at global 2", res)
	}
}

func TestReserveMCPQuotaNegativeLimitsAreUnlimited(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		res, err := s.ReserveMCPQuota(ctx, "web", "alice", "2026-12-11", -1, -1)
		if err != nil {
			t.Fatalf("reserve %d: %v", i, err)
		}
		if !res.Allowed {
			t.Fatalf("reserve %d refused under unlimited limits: %+v", i, res)
		}
	}
}

func TestAddMCPQuotaTokensAccumulates(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const day = "2026-12-11"
	if _, err := s.ReserveMCPQuota(ctx, "web", "alice", day, 10, 10); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := s.AddMCPQuotaTokens(ctx, "web", "alice", day, 120); err != nil {
		t.Fatalf("add tokens: %v", err)
	}
	if err := s.AddMCPQuotaTokens(ctx, "web", "alice", day, 80); err != nil {
		t.Fatalf("add tokens 2: %v", err)
	}
	if err := s.AddMCPQuotaTokens(ctx, "web", "alice", day, 0); err != nil {
		t.Fatalf("add zero tokens: %v", err)
	}
	_, tokens, err := s.MCPQuotaFor(ctx, "web", "alice", day)
	if err != nil {
		t.Fatalf("MCPQuotaFor: %v", err)
	}
	if tokens != 200 {
		t.Fatalf("tokens = %d, want 200", tokens)
	}
}

func TestMarkMessagesCompressedHidesFromActiveWindow(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	sess := mustCreateSession(t, s, "mcp")
	first := mustAppend(t, s, sess.ID, "user", "hello")
	mustAppend(t, s, sess.ID, "assistant", "hi there")
	last := mustAppend(t, s, sess.ID, "user", "follow-up")

	active, err := s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages: %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("active = %d messages, want 3", len(active))
	}

	n, err := s.MarkMessagesCompressed(ctx, sess.ID, []int64{first.ID})
	if err != nil {
		t.Fatalf("MarkMessagesCompressed: %v", err)
	}
	if n != 1 {
		t.Fatalf("marked %d rows, want 1", n)
	}
	active, err = s.GetActiveMessages(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetActiveMessages after trim: %v", err)
	}
	if len(active) != 2 || active[0].ID == first.ID {
		t.Fatalf("active after trim = %d messages starting at %d, want 2 starting after %d", len(active), active[0].ID, first.ID)
	}
	if active[len(active)-1].ID != last.ID {
		t.Fatalf("newest message %d missing from active window", last.ID)
	}

	// Idempotent: re-marking rows already compressed changes nothing.
	n, err = s.MarkMessagesCompressed(ctx, sess.ID, []int64{first.ID})
	if err != nil {
		t.Fatalf("re-mark: %v", err)
	}
	if n != 0 {
		t.Fatalf("re-marked %d rows, want 0", n)
	}
	if _, err := s.MarkMessagesCompressed(ctx, sess.ID, nil); err != nil {
		t.Fatalf("mark empty list: %v", err)
	}
}
