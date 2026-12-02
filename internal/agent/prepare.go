package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// compressionPrepareAheadBandRatio starts a background prepare once the prompt
// size reaches this fraction of the compression trigger, mirroring Hermes'
// PREPARE_BAND_RATIO.
const compressionPrepareAheadBandRatio = 0.12

// maxPrepareAttemptsPerTurn bounds prepare starts within one turn.
const maxPrepareAttemptsPerTurn = 2

// prepareAheadTimeout hard-caps one prepare pass; the idle watchdog still
// applies to the summarizer call itself.
const prepareAheadTimeout = 3 * time.Minute

// compressionPreparer holds the prepare-ahead state. It has its own mutex
// because r.mu is held for a whole turn while background passes complete.
type compressionPreparer struct {
	mu       sync.Mutex
	inFlight bool
	cancel   context.CancelFunc
	// gen is bumped on supersede/abort; a stale goroutine cannot publish.
	gen      uint64
	result   *PreparedCompression
	fails    int
	cooldown time.Time
}

// begin marks a pass running. ok is false when one is already running, a
// result is already published, or the failure cooldown is active; the caller
// must cancel the context it built.
func (p *compressionPreparer) begin(cancel context.CancelFunc, now time.Time) (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight || p.result != nil || now.Before(p.cooldown) {
		return 0, false
	}
	p.gen++
	p.inFlight = true
	p.cancel = cancel
	return p.gen, true
}

// finish publishes a completed pass or records a failure. Stale generations
// (superseded, aborted or consumed) are ignored. Cancellation and timeout are
// normal outcomes: they never arm the failure ladder.
func (p *compressionPreparer) finish(gen uint64, prep *PreparedCompression, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if gen != p.gen {
		return
	}
	p.inFlight = false
	p.cancel = nil
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		p.fails++
		idx := min(p.fails-1, len(compressionFailureBackoff)-1)
		p.cooldown = time.Now().Add(compressionFailureBackoff[idx])
		return
	}
	if prep == nil {
		return
	}
	p.result = prep
}

// take consumes a published result. An in-flight pass is canceled instead
// (the inline trigger supersedes it) and its late result is discarded.
func (p *compressionPreparer) take() *PreparedCompression {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight {
		if p.cancel != nil {
			p.cancel()
			p.cancel = nil
		}
		p.gen++
		p.inFlight = false
		return nil
	}
	prep := p.result
	p.result = nil
	return prep
}

// cancelInFlight stops a running pass but retains a published result for a
// later turn's trigger: a completed prepare is not thrown away at turn end.
func (p *compressionPreparer) cancelInFlight() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight {
		if p.cancel != nil {
			p.cancel()
			p.cancel = nil
		}
		p.gen++
		p.inFlight = false
	}
}

// abort cancels a running pass and discards a published result. It is used
// when the history the result depends on may change (undo, forced or explicit
// compression) and on shutdown.
func (p *compressionPreparer) abort() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.gen++
	p.inFlight = false
	p.result = nil
}

// cancelPreparedCompression stops an in-flight prepare at turn end while
// keeping a published result. The caller holds r.mu.
func (r *SessionRunner) cancelPreparedCompression() { r.prepare.cancelInFlight() }

// abortPreparedCompression discards prepared work whose span may change. The
// caller holds r.mu.
func (r *SessionRunner) abortPreparedCompression() { r.prepare.abort() }

// takePreparedCompression consumes a published summary for splicing. The
// caller holds r.mu.
func (r *SessionRunner) takePreparedCompression() *PreparedCompression { return r.prepare.take() }

// maybePrepareAhead starts a background summarization when the prompt size is
// in the prepare band [limit*(1-ratio), limit). The caller holds r.mu, so every
// shared field is read here; the goroutine touches only captured values, the
// store pointer, atomic flags and the preparer's own mutex.
func (r *SessionRunner) maybePrepareAhead(ctx context.Context, size, limit float64) {
	if r.cfg.Config == nil || !r.cfg.Config.Compression.PrepareAhead {
		return
	}
	if r.compressTripped || time.Now().Before(r.compressCooldown) {
		return
	}
	if r.compressTurnAttempts >= maxCompressionAttemptsPerTurn || r.prepareTurnAttempts >= maxPrepareAttemptsPerTurn {
		return
	}
	bandFloor := limit * (1 - compressionPrepareAheadBandRatio)
	if size < bandFloor || size >= limit || ctx.Err() != nil {
		return
	}
	provider := r.cfg.CompressionProvider
	if provider == nil {
		provider = r.cfg.SummaryProvider
	}
	if provider == nil {
		provider = r.provider
	}
	if provider == nil {
		return
	}
	model := r.modelName
	if strings.TrimSpace(r.cfg.Config.SummaryModel) != "" {
		model = r.cfg.Config.SummaryModel
	}
	if m := strings.TrimSpace(r.cfg.CompressionModel); m != "" {
		model = m
	}
	compCfg := CompressionConfig{
		HeadKeep:       DefaultHeadKeep,
		TailKeep:       r.compressionTailKeep(),
		PromptCacheKey: r.promptCacheKey(),
		IdleTimeout:    r.idleTimeout,
	}
	sessionID := r.session.ID
	prepareCtx, cancel := context.WithTimeout(ctx, prepareAheadTimeout)
	gen, ok := r.prepare.begin(cancel, time.Now())
	if !ok {
		cancel()
		return
	}
	r.prepareTurnAttempts++
	r.prepareWG.Add(1)
	go func() {
		defer r.prepareWG.Done()
		defer cancel()
		if err := r.checkBudget(prepareCtx, nil); err != nil {
			r.prepare.finish(gen, nil, err)
			return
		}
		prep, usage, err := PrepareCompression(prepareCtx, r.cfg.Store, provider, model, sessionID, compCfg)
		// Record what the pass spent even when it failed or was canceled; a
		// shutting-down runner must not write to a closing store.
		if usage != (llm.Usage{}) && !r.closed.Load() {
			bookCtx, bookCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = r.cfg.Store.AddTokenUsage(bookCtx, sessionID, usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens)
			r.recordUsageLedger(bookCtx, "compression", provider.Name(), model, usage)
			bookCancel()
		}
		r.prepare.finish(gen, prep, err)
	}()
}
