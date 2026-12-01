package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/embeddings"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// initEmbeddings builds the semantic-recall service when embeddings.enabled is
// set: the HTTP client, the hybrid searcher handed to session_search, and the
// background indexer. Failures are returned so LoadRuntime can record them as
// a startup warning — semantic recall never blocks startup.
func (rt *Runtime) initEmbeddings() error {
	if rt == nil || rt.Cfg == nil {
		return nil
	}
	ec := rt.Cfg.Embeddings
	if !ec.Enabled {
		return nil
	}
	if rt.Store == nil {
		return errors.New("embeddings: store is not initialized")
	}
	keyEnv := strings.TrimSpace(ec.APIKeyEnv)
	apiKey := strings.TrimSpace(os.Getenv(keyEnv))
	if apiKey == "" {
		return fmt.Errorf("embeddings: %s is not set; add it to %s or disable embeddings",
			keyEnv, rt.Paths.EnvFile)
	}
	model := strings.TrimSpace(ec.Model)
	client, err := embeddings.NewClient(embeddings.ClientConfig{
		BaseURL:    ec.BaseURL,
		APIKey:     apiKey,
		Model:      model,
		Dimensions: ec.Dimensions,
		Timeout:    timeSeconds(ec.TimeoutSecs),
		BatchSize:  ec.BatchSize,
	})
	if err != nil {
		return err
	}
	searcher := embeddings.NewSearcher(rt.Store, client, model,
		ec.TopN, ec.RRFK, ec.MaxScan, timeSeconds(ec.TimeoutSecs), rt.addWarning)
	indexer := embeddings.NewIndexer(rt.Store, client, model, ec.BatchSize,
		timeSeconds(ec.IndexEverySecs), ec.Dimensions, rt.Cfg.Budget.DailyUSDLimit,
		func(u embeddings.Usage) { rt.recordEmbeddingUsage(model, u) }, rt.addWarning)
	indexer.Start()
	rt.Embeddings = &embeddings.Service{Client: client, Searcher: searcher, Indexer: indexer}
	return nil
}

// timeSeconds converts a whole-second config value to a duration.
func timeSeconds(secs int) time.Duration {
	return time.Duration(secs) * time.Second
}

// recordEmbeddingUsage appends one indexing batch to the usage ledger. Source
// "embeddings" keeps it out of chat accounting while still counting toward the
// daily budget.
func (rt *Runtime) recordEmbeddingUsage(model string, u embeddings.Usage) {
	if rt == nil || rt.Store == nil {
		return
	}
	price := 0.0
	if rt.Cfg != nil {
		price = rt.Cfg.Embeddings.PricePerMTok
	}
	_ = rt.Store.RecordUsage(context.Background(), store.UsageEntry{
		Profile:      rt.Profile,
		Source:       "embeddings",
		Provider:     "embeddings",
		Model:        model,
		InputTokens:  u.PromptTokens,
		OutputTokens: 0,
		EstimatedUSD: float64(u.PromptTokens) / 1e6 * price,
	})
}

// SessionSearcher returns the hybrid backend for session_search, or nil when
// semantic recall is off. The nil is untyped so callers can compare it to nil.
func (rt *Runtime) SessionSearcher() tools.SessionSearcher {
	if rt == nil || rt.Embeddings == nil || rt.Embeddings.Searcher == nil {
		return nil
	}
	return rt.Embeddings.Searcher
}

// stopEmbeddings stops the background indexer, waiting up to ctx for it to
// finish the batch in flight.
func (rt *Runtime) stopEmbeddings(ctx context.Context) error {
	if rt == nil || rt.Embeddings == nil || rt.Embeddings.Indexer == nil {
		return nil
	}
	return rt.Embeddings.Indexer.Close(ctx)
}
