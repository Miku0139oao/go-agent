package embeddings

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/store"
)

const (
	// maxInputRunes truncates one message before embedding. Six thousand runes
	// (~1.5k tokens for CJK, ~6k characters for Latin text) covers a long turn
	// while keeping one request's payload small; cutting at a rune boundary
	// never splits UTF-8.
	maxInputRunes = 6000
	// poisonThreshold is how many consecutive failures at the same cursor skip
	// the oldest candidate, so one bad message cannot stall the indexer.
	poisonThreshold = 3
)

// Indexer keeps message_embeddings in sync in the background: one goroutine on
// a ticker embeds new or stale messages in small batches. It reuses the
// usage_ledger for accounting and checks the daily budget itself, because the
// chat-side budget guard only runs before model calls.
type Indexer struct {
	st         *store.Store
	embedder   Embedder
	model      string
	batchSize  int
	dimensions int
	interval   time.Duration
	dailyLimit float64
	OnUsage    func(Usage)
	OnWarn     func(string)
	now        func() time.Time

	mu                  sync.Mutex // serializes RunOnce and guards the cursor
	afterID             int64
	consecutiveFailures int
	lastFailedID        int64
	skipped             int
	warnedOnce          sync.Once

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewIndexer builds an Indexer. dimensions, when positive, pins the expected
// vector width so a settings change re-embeds stale rows; batchSize falls back
// to 32 and is capped at 64; dailyLimit <= 0 disables the budget check.
func NewIndexer(st *store.Store, embedder Embedder, model string, batchSize int, interval time.Duration, dimensions int, dailyLimit float64, onUsage func(Usage), onWarn func(string)) *Indexer {
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	if batchSize > MaxBatchSize {
		batchSize = MaxBatchSize
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &Indexer{
		st:         st,
		embedder:   embedder,
		model:      strings.TrimSpace(model),
		batchSize:  batchSize,
		dimensions: dimensions,
		interval:   interval,
		dailyLimit: dailyLimit,
		OnUsage:    onUsage,
		OnWarn:     onWarn,
		now:        time.Now,
	}
}

// SkippedMessages reports how many poisons were skipped so far (for the CLI's
// reindex summary).
func (ix *Indexer) SkippedMessages() int {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.skipped
}

// Start launches the background loop once. Repeated calls are ignored.
func (ix *Indexer) Start() {
	if ix == nil {
		return
	}
	ix.mu.Lock()
	if ix.cancel != nil {
		ix.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ix.cancel = cancel
	ix.mu.Unlock()

	ix.wg.Add(1)
	go func() {
		defer ix.wg.Done()
		ticker := time.NewTicker(ix.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := ix.RunOnce(ctx, 15*time.Second, 256); err != nil && ctx.Err() == nil {
					// RunOnce already warns once for embedding failures; route
					// every other error through the same warn-once so a
					// persistently failing endpoint cannot append a warning
					// (and grow rt.Warnings) on every tick.
					ix.warnedOnce.Do(func() { ix.warn("embeddings: indexer: " + err.Error()) })
				}
			}
		}
	}()
}

// Close stops the loop and waits up to ctx's deadline for it to finish an
// in-flight batch.
func (ix *Indexer) Close(ctx context.Context) error {
	if ix == nil {
		return nil
	}
	ix.mu.Lock()
	cancel := ix.cancel
	ix.cancel = nil
	ix.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		ix.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("embeddings: indexer shutdown: %w", ctx.Err())
	}
}

// RunOnce indexes candidates until none remain, messages reaches maxMessages,
// budget elapses or ctx ends. It is safe for concurrent use but never runs two
// scans at once.
func (ix *Indexer) RunOnce(ctx context.Context, budget time.Duration, maxMessages int) (indexed int, err error) {
	if ix == nil || ix.st == nil || ix.embedder == nil {
		return 0, nil
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()

	deadline := ix.now().Add(budget)
	// budget <= 0 means "no time budget" (CLI reindex drives batches itself).
	hasDeadline := budget > 0

	for {
		if ctx.Err() != nil {
			return indexed, ctx.Err()
		}
		if hasDeadline && ix.now().After(deadline) {
			return indexed, nil
		}
		if maxMessages > 0 && indexed >= maxMessages {
			return indexed, nil
		}
		if stop, err := ix.checkDailyBudget(ctx); err != nil {
			return indexed, err
		} else if stop {
			return indexed, nil
		}

		batchLimit := ix.batchSize
		if maxMessages > 0 && maxMessages-indexed < batchLimit {
			batchLimit = maxMessages - indexed
		}
		cands, err := ix.st.MessagesNeedingEmbedding(ctx, ix.model, ix.dimensions, ix.afterID, batchLimit)
		if err != nil {
			return indexed, err
		}
		if len(cands) == 0 {
			return indexed, nil
		}

		texts := make([]string, len(cands))
		for i, c := range cands {
			texts[i] = truncateRunes(c.Content, maxInputRunes)
		}
		vectors, usage, err := ix.embedder.Embed(ctx, texts)
		if err != nil {
			if ctx.Err() != nil {
				return indexed, ctx.Err()
			}
			ix.consecutiveFailures++
			ix.lastFailedID = cands[0].MessageID
			ix.warnedOnce.Do(func() { ix.warn("embeddings: indexing paused: " + err.Error()) })
			if ix.consecutiveFailures >= poisonThreshold {
				// Same head failing repeatedly: assume the oldest message is a
				// poison the provider rejects and step over it.
				ix.afterID = cands[0].MessageID
				ix.skipped++
				ix.consecutiveFailures = 0
				continue
			}
			return indexed, err
		}
		if len(vectors) != len(cands) {
			return indexed, fmt.Errorf("embeddings: embedder returned %d vectors for %d messages", len(vectors), len(cands))
		}

		for i, c := range cands {
			if err := ix.st.UpsertMessageEmbedding(ctx, c.MessageID, ix.model, vectors[i]); err != nil {
				return indexed, err
			}
			ix.afterID = c.MessageID
			indexed++
		}
		ix.consecutiveFailures = 0
		if ix.OnUsage != nil {
			ix.OnUsage(usage)
		}
	}
}

// checkDailyBudget reports whether today's ledger spend already reached the
// configured daily limit. A zero limit means no check. It is silent on
// purpose: pausing indexing is expected behavior, not a warning.
func (ix *Indexer) checkDailyBudget(ctx context.Context) (stop bool, err error) {
	if ix.dailyLimit <= 0 {
		return false, nil
	}
	now := ix.now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	spent, err := ix.st.UsageUSDSince(ctx, dayStart)
	if err != nil {
		return false, err
	}
	return spent >= ix.dailyLimit, nil
}

// truncateRunes cuts s to at most n runes without splitting UTF-8.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// warn forwards a warning when one is configured.
func (ix *Indexer) warn(msg string) {
	if ix.OnWarn != nil {
		ix.OnWarn(msg)
	}
}
