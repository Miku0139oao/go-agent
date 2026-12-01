package embeddings

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

func newIndexTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	sess := &store.Session{Source: "cli", Provider: "openai", Model: "gpt-4o"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatalf("session: %v", err)
	}
	return st, sess.ID
}

func appendRole(t *testing.T, st *store.Store, sessionID, role, content string) *store.Message {
	t.Helper()
	msg := &store.Message{SessionID: sessionID, Role: role, Content: content}
	if err := st.AppendMessage(context.Background(), msg); err != nil {
		t.Fatalf("append: %v", err)
	}
	return msg
}

func seedEmbedder() *fakeEmbedder {
	return newFakeEmbedder(map[string][]float32{"cat": {1, 0}, "dog": {0, 1}}, []float32{1, 0})
}

func TestIndexerRunOnceIdempotent(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "a cat sat")
	appendRole(t, st, sessID, "assistant", "a dog ran")

	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, time.Minute, 0, 0, nil, nil)
	ctx := context.Background()

	indexed, err := ix.RunOnce(ctx, time.Minute, 0)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if indexed != 2 {
		t.Fatalf("indexed = %d, want 2", indexed)
	}
	if n, _ := st.CountMessageEmbeddings(ctx, "m1"); n != 2 {
		t.Fatalf("stored = %d", n)
	}

	// A second pass must not re-embed anything.
	indexed, err = ix.RunOnce(ctx, time.Minute, 0)
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if indexed != 0 {
		t.Fatalf("second run indexed = %d, want 0", indexed)
	}
	if fake.callCount() != 1 {
		t.Fatalf("embed calls = %d, want 1", fake.callCount())
	}
}

func TestIndexerFiltersRolesAndBlank(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "keep me")
	appendRole(t, st, sessID, "tool", "tool output")
	appendRole(t, st, sessID, "system", "system injection")
	appendRole(t, st, sessID, "summary", "kept summary")
	appendRole(t, st, sessID, "assistant", "   \n\t  ")

	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, time.Minute, 0, 0, nil, nil)
	if _, err := ix.RunOnce(context.Background(), time.Minute, 0); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	seen := fake.textsSeen()
	if len(seen) != 2 {
		t.Fatalf("embedded texts = %v, want user+summary only", seen)
	}
	for _, text := range seen {
		if text == "tool output" || text == "system injection" {
			t.Fatalf("indexed a filtered role: %v", seen)
		}
	}
}

func TestIndexerTruncatesWithoutSplittingUTF8(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	long := strings.Repeat("中", maxInputRunes+500)
	appendRole(t, st, sessID, "user", long)

	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, time.Minute, 0, 0, nil, nil)
	if _, err := ix.RunOnce(context.Background(), time.Minute, 0); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	seen := fake.textsSeen()
	if len(seen) != 1 {
		t.Fatalf("texts = %d", len(seen))
	}
	if n := len([]rune(seen[0])); n != maxInputRunes {
		t.Fatalf("truncated to %d runes, want %d", n, maxInputRunes)
	}
	if !strings.HasPrefix(seen[0], "中") || strings.ContainsRune(seen[0], '�') {
		t.Fatal("truncation split a UTF-8 sequence")
	}
}

func TestIndexerReembedsOnModelOrDimChange(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	msg := appendRole(t, st, sessID, "user", "a cat sat")
	ctx := context.Background()

	ix := NewIndexer(st, seedEmbedder(), "m1", 32, time.Minute, 0, 0, nil, nil)
	if _, err := ix.RunOnce(ctx, time.Minute, 0); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// Same model, same dim: nothing to do.
	if n, _ := ix.RunOnce(ctx, time.Minute, 0); n != 0 {
		t.Fatalf("unchanged run indexed = %d", n)
	}

	// Model change re-embeds.
	fake2 := seedEmbedder()
	ix2 := NewIndexer(st, fake2, "m2", 32, time.Minute, 0, 0, nil, nil)
	if n, err := ix2.RunOnce(ctx, time.Minute, 0); err != nil || n != 1 {
		t.Fatalf("model change run = (%d, %v)", n, err)
	}
	if n, _ := st.CountMessageEmbeddings(ctx, "m1"); n != 0 {
		t.Fatalf("old model rows = %d, want 0 (upsert replaces)", n)
	}

	// Dimension change (same model) re-embeds: the fake returns 2-dim vectors,
	// so asking for dim 8 must keep re-embedding every pass.
	ix3 := NewIndexer(st, seedEmbedder(), "m2", 32, time.Minute, 8, 0, nil, nil)
	if n, err := ix3.RunOnce(ctx, time.Minute, 0); err != nil || n != 1 {
		t.Fatalf("dim change run = (%d, %v)", n, err)
	}
	if _, _, ok, _ := st.MessageEmbedding(ctx, msg.ID); !ok {
		t.Fatal("message lost its embedding")
	}
}

func TestIndexerMaxMessages(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	for i := 0; i < 5; i++ {
		appendRole(t, st, sessID, "user", "a cat sat")
	}
	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 2, time.Minute, 0, 0, nil, nil)

	indexed, err := ix.RunOnce(context.Background(), time.Minute, 3)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if indexed != 3 {
		t.Fatalf("indexed = %d, want 3 (maxMessages)", indexed)
	}
	if n, _ := st.CountMessageEmbeddings(context.Background(), "m1"); n != 3 {
		t.Fatalf("stored = %d, want 3", n)
	}
}

func TestIndexerPoisonSkip(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	poison := appendRole(t, st, sessID, "user", "POISON cat")
	appendRole(t, st, sessID, "user", "a cat sat")
	appendRole(t, st, sessID, "user", "a dog ran")

	fake := seedEmbedder()
	fake.failTexts = map[string]bool{"POISON cat": true}
	var warns int
	var mu sync.Mutex
	ix := NewIndexer(st, fake, "m1", 1, time.Minute, 0, 0, nil, func(string) {
		mu.Lock()
		warns++
		mu.Unlock()
	})
	ctx := context.Background()

	// The fake fails the whole batch containing the poison, so each run fails
	// at the same head cursor. The third consecutive failure at that cursor
	// skips the poison and the same run then indexes the healthy messages.
	var errs int
	for i := 0; i < poisonThreshold-1; i++ {
		if _, err := ix.RunOnce(ctx, time.Minute, 0); err != nil {
			errs++
		}
	}
	if errs != poisonThreshold-1 {
		t.Fatalf("failures = %d, want %d before the skip", errs, poisonThreshold-1)
	}
	indexed, err := ix.RunOnce(ctx, time.Minute, 0)
	if err != nil {
		t.Fatalf("run after poison skip: %v", err)
	}
	if indexed != 2 {
		t.Fatalf("indexed after skip = %d, want 2", indexed)
	}
	if ix.SkippedMessages() != 1 {
		t.Fatalf("skipped = %d, want 1", ix.SkippedMessages())
	}
	if _, _, ok, _ := st.MessageEmbedding(ctx, poison.ID); ok {
		t.Fatal("poison message was embedded")
	}
	mu.Lock()
	if warns != 1 {
		t.Fatalf("warnings = %d, want 1", warns)
	}
	mu.Unlock()
}

func TestIndexerResetsFailuresAfterSuccess(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "a cat sat")

	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, time.Minute, 0, 0, nil, nil)
	ctx := context.Background()

	// Two failures, then a success, then two failures: no skip may happen.
	fake.err = fakeError("down")
	if _, err := ix.RunOnce(ctx, time.Minute, 0); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := ix.RunOnce(ctx, time.Minute, 0); err == nil {
		t.Fatal("expected failure")
	}
	fake.mu.Lock()
	fake.err = nil
	fake.mu.Unlock()
	if _, err := ix.RunOnce(ctx, time.Minute, 0); err != nil {
		t.Fatalf("recovery run: %v", err)
	}
	// A new message gives the next run something to embed (and fail on).
	appendRole(t, st, sessID, "user", "a dog ran")
	fake.mu.Lock()
	fake.err = fakeError("down")
	fake.mu.Unlock()
	if _, err := ix.RunOnce(ctx, time.Minute, 0); err == nil {
		t.Fatal("expected failure")
	}
	if ix.SkippedMessages() != 0 {
		t.Fatalf("skipped = %d after intermittent failures", ix.SkippedMessages())
	}
}

func TestIndexerDailyBudgetStops(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "a cat sat")
	ctx := context.Background()
	if err := st.RecordUsage(ctx, store.UsageEntry{Source: "embeddings", Provider: "embeddings", Model: "m1", EstimatedUSD: 1.5}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, time.Minute, 0, 1.0, nil, nil) // limit $1, $1.50 spent today
	indexed, err := ix.RunOnce(ctx, time.Minute, 0)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if indexed != 0 || fake.callCount() != 0 {
		t.Fatalf("indexed = %d calls = %d with the daily budget exhausted", indexed, fake.callCount())
	}

	// Without a limit the same state indexes normally.
	ix2 := NewIndexer(st, seedEmbedder(), "m2", 32, time.Minute, 0, 0, nil, nil)
	if n, err := ix2.RunOnce(ctx, time.Minute, 0); err != nil || n != 1 {
		t.Fatalf("unlimited run = (%d, %v)", n, err)
	}
}

func TestIndexerOnUsageReported(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "a cat sat")
	var usage Usage
	ix := NewIndexer(st, seedEmbedder(), "m1", 32, time.Minute, 0, 0, func(u Usage) { usage = u }, nil)
	if _, err := ix.RunOnce(context.Background(), time.Minute, 0); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if usage.PromptTokens != 1 || usage.Requests != 1 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestIndexerStartAndClose(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	appendRole(t, st, sessID, "user", "a cat sat")
	fake := seedEmbedder()
	ix := NewIndexer(st, fake, "m1", 32, 10*time.Millisecond, 0, 0, nil, nil)
	ix.Start()
	ix.Start() // idempotent

	deadline := time.Now().Add(5 * time.Second)
	for {
		if n, _ := st.CountMessageEmbeddings(context.Background(), "m1"); n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background indexer never indexed the seeded message")
		}
		time.Sleep(5 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ix.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is repeatable.
	if err := ix.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// A persistently failing endpoint must produce exactly one warning even though
// the ticker keeps retrying: the background loop and RunOnce share the
// warn-once, so a long-running process never appends a warning per tick.
func TestIndexerStartWarnsOnceAcrossTicks(t *testing.T) {
	st, sessID := newIndexTestStore(t)
	// Several messages so poison skips keep revealing new candidates and the
	// ticker keeps retrying.
	for i := 0; i < 6; i++ {
		appendRole(t, st, sessID, "user", "a cat sat")
	}
	fake := seedEmbedder()
	fake.err = errors.New("endpoint down")

	var mu sync.Mutex
	warns := 0
	ix := NewIndexer(st, fake, "m1", 32, 2*time.Millisecond, 0, 0, nil, func(string) {
		mu.Lock()
		warns++
		mu.Unlock()
	})
	ix.Start()

	// Several retry ticks: wait until at least five embed attempts failed.
	deadline := time.Now().Add(5 * time.Second)
	for {
		fake.mu.Lock()
		calls := fake.calls
		fake.mu.Unlock()
		if calls >= 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("indexer retried only %d times", calls)
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ix.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	got := warns
	mu.Unlock()
	if got != 1 {
		t.Fatalf("warnings = %d after repeated failures, want 1", got)
	}
}
