package auth

import (
	"context"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TokenSource adapts a stored subscription credential to llm.TokenSource: it
// refreshes on demand and supplies the provider-specific headers the
// inference endpoint requires.
type TokenSource struct {
	store    *Store
	provider string
}

// NewTokenSource returns a TokenSource for a supported provider.
func NewTokenSource(store *Store, provider string) (*TokenSource, error) {
	if store == nil {
		return nil, errNilStore
	}
	desc, ok := Lookup(provider)
	if !ok {
		return nil, unknownProviderError(provider)
	}
	return &TokenSource{store: store, provider: string(desc.Name)}, nil
}

// Token implements llm.TokenSource.
func (t *TokenSource) Token(ctx context.Context) (llm.Token, error) {
	cred, err := t.store.EnsureFresh(ctx, t.provider)
	if err != nil {
		return llm.Token{}, err
	}
	token := llm.Token{AccessToken: cred.AccessToken}
	switch Provider(cred.Provider) {
	case ProviderClaude:
		token.Headers = claudeOAuthHeaders()
	case ProviderCodex:
		token.Headers = codexOAuthHeaders(cred)
	case ProviderGemini, ProviderAntigravity:
		attributes := make(map[string]string, 2)
		if cred.ProjectID != "" {
			attributes["project"] = cred.ProjectID
		}
		if cred.PlanType != "" {
			attributes["plan"] = cred.PlanType
		}
		if len(attributes) > 0 {
			token.Attributes = attributes
		}
	}
	return token, nil
}

// Provider returns the canonical provider name.
func (t *TokenSource) Provider() string { return t.provider }
