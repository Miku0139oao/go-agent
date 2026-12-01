package auth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// claudeTokenUserAgent mirrors the client the token endpoint is known to
// accept; the endpoint is the one used by Claude Code's OAuth flow.
const claudeTokenUserAgent = "axios/1.13.6"

// claudeCLIUserAgent identifies go-agent's subscription requests.
const claudeCLIUserAgent = "claude-cli/2.1.321 (external, cli)"

// claudeOAuthBeta is the beta feature set accepted for subscription
// (Claude Code) OAuth tokens.
const claudeOAuthBeta = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14"

// claudeAuthorizeURL builds Claude's hosted authorization URL. Its client only
// accepts the platform callback page, so go-agent shows the URL and asks for
// the resulting code instead of running a loopback listener.
func claudeAuthorizeURL(desc Descriptor, verifier, state string) string {
	q := url.Values{}
	q.Set("code", "true")
	q.Set("client_id", desc.ClientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", desc.RedirectURI)
	q.Set("scope", strings.Join(desc.Scopes, " "))
	q.Set("code_challenge", codeChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	return desc.AuthorizeURL + "?" + q.Encode()
}

// loginClaude runs the manual paste flow: open the URL, wait for the user to
// copy the code shown on the callback page, then exchange it for tokens.
func loginClaude(ctx context.Context, store *Store, desc Descriptor, opts LoginOptions) (*Credential, error) {
	verifier, err := randomBase64(32)
	if err != nil {
		return nil, err
	}
	state, err := randomBase64(32)
	if err != nil {
		return nil, err
	}
	authURL := claudeAuthorizeURL(desc, verifier, state)
	fmt.Fprintf(opts.Err, "Claude subscription login\n\n1. Open this URL and approve access:\n\n   %s\n\n", authURL)
	opts.OpenBrowser(authURL)

	line, err := promptLine(opts.Err, opts.In, "2. Paste the authorization code (or the full callback URL): ")
	if err != nil {
		return nil, err
	}
	code, gotState := parseCodeInput(line)
	if code == "" {
		return nil, errors.New("auth: no authorization code pasted")
	}
	if gotState != "" && gotState != state {
		return nil, errors.New("auth: OAuth state mismatch; login aborted")
	}

	tr, err := exchangeClaude(ctx, store, desc, code, gotState, verifier)
	if err != nil {
		return nil, err
	}
	cred := newCredential(store.nowTime(), desc, tr)
	if err := store.Save(cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// exchangeClaude redeems the authorization code. The endpoint expects a JSON
// body, unlike standard form-encoded OAuth exchanges.
func exchangeClaude(ctx context.Context, store *Store, desc Descriptor, code, state, verifier string) (*tokenResponse, error) {
	payload := map[string]string{
		"code":          code,
		"grant_type":    "authorization_code",
		"client_id":     desc.ClientID,
		"redirect_uri":  desc.RedirectURI,
		"code_verifier": verifier,
	}
	if state != "" {
		payload["state"] = state
	}
	body, err := store.postJSON(ctx, store.tokenURL(desc), payload, claudeTokenHeaders())
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	return decodeTokenResponse(body)
}

// refreshClaude exchanges the stored refresh token for a new access token.
func (s *Store) refreshClaude(ctx context.Context, cred *Credential) (*Credential, error) {
	desc, ok := Lookup(string(ProviderClaude))
	if !ok {
		return nil, unknownProviderError(string(ProviderClaude))
	}
	payload := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": cred.RefreshToken,
		"client_id":     valueOr(cred.ClientID, desc.ClientID),
	}
	body, err := s.postJSON(ctx, s.tokenURL(desc), payload, claudeTokenHeaders())
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	tr, err := decodeTokenResponse(body)
	if err != nil {
		return nil, err
	}
	return applyTokenResponse(s.nowTime(), cred, tr), nil
}

func claudeTokenHeaders() map[string]string {
	return map[string]string{"User-Agent": claudeTokenUserAgent}
}

// claudeOAuthHeaders are the provider-specific headers the subscription
// endpoint expects alongside an OAuth bearer token. They are applied by the
// TokenSource, so they never alter the request body, system prompt, or tool
// definitions.
func claudeOAuthHeaders() map[string]string {
	return map[string]string{
		"anthropic-beta": claudeOAuthBeta,
		"x-app":          "cli",
		"anthropic-dangerous-direct-browser-access": "true",
		"User-Agent": claudeCLIUserAgent,
	}
}

// valueOr returns value when non-empty, otherwise fallback.
func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}
