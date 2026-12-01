package embeddings

import (
	"context"
	"strings"
	"sync"
	"time"
)

// fakeEmbedder maps text to a fixed vector by keyword, so tests exercise the
// pipeline deterministically and offline. Unknown text yields zeroVector (or
// err, when configured to fail).
type fakeEmbedder struct {
	mu        sync.Mutex
	calls     int
	inputs    int
	batches   [][]string
	keywords  map[string][]float32
	zero      []float32
	err       error
	failTexts map[string]bool // texts that fail the batch they appear in
	delay     time.Duration
	onCall    func() // invoked at the start of every Embed call
}

func newFakeEmbedder(keywords map[string][]float32, zero []float32) *fakeEmbedder {
	return &fakeEmbedder{keywords: keywords, zero: zero}
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, Usage, error) {
	f.mu.Lock()
	f.calls++
	f.inputs += len(texts)
	f.batches = append(f.batches, append([]string(nil), texts...))
	err := f.err
	fail := f.failTexts
	delay := f.delay
	onCall := f.onCall
	f.mu.Unlock()

	if onCall != nil {
		onCall()
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, Usage{}, ctx.Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, Usage{}, err
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if fail[text] {
			return nil, Usage{}, errPoisonInput
		}
		vec := f.zero
		lower := strings.ToLower(text)
		for kw, v := range f.keywords {
			if strings.Contains(lower, kw) {
				vec = v
				break
			}
		}
		out[i] = append([]float32(nil), vec...)
	}
	return out, Usage{PromptTokens: len(texts), TotalTokens: len(texts), Requests: 1}, nil
}

func (f *fakeEmbedder) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeEmbedder) textsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []string
	for _, batch := range f.batches {
		all = append(all, batch...)
	}
	return all
}

// errPoisonInput simulates a provider that always fails one specific text.
var errPoisonInput = fakeError("fake: poison input rejected")

type fakeError string

func (e fakeError) Error() string { return string(e) }
