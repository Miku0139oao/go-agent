package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Codex CLI identity headers. The ChatGPT backend validates the originator and
// client version for subscription OAuth requests.
const (
	codexOriginator     = "codex_cli_rs"
	codexVersion        = "0.146.0"
	codexUserAgent      = "codex_cli_rs/0.146.0 (Ubuntu 22.4.0; x86_64) xterm-256color"
	codexRefreshScopes  = "openid profile email"
	codexRefreshGrant   = "refresh_token"
	codexAuthCodeGrant  = "authorization_code"
	codexAuthorizeHint  = "id_token_add_organizations"
	codexSimplifiedFlow = "codex_cli_simplified_flow"
)

// codexAuthorizeURL builds the ChatGPT OAuth URL for the loopback flow. The
// verifier is the 64-byte hex string the Codex CLI uses, so the challenge is
// computed over that literal value.
func codexAuthorizeURL(desc Descriptor, verifier, state, redirect string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", desc.ClientID)
	q.Set("redirect_uri", redirect)
	q.Set("scope", strings.Join(desc.Scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set(codexAuthorizeHint, "true")
	q.Set(codexSimplifiedFlow, "true")
	return desc.AuthorizeURL + "?" + q.Encode()
}

// loginCodex runs the loopback PKCE flow. When the callback port cannot be
// bound (for example, another Codex login is running), it falls back to the
// same manual paste used by Claude.
func loginCodex(ctx context.Context, store *Store, desc Descriptor, opts LoginOptions) (*Credential, error) {
	verifier, err := randomHex(64)
	if err != nil {
		return nil, err
	}
	state, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	redirect := desc.RedirectURI
	listener, listenErr := newLoopbackServer(redirect)
	if listenErr == nil {
		defer listener.close()
	}

	authURL := codexAuthorizeURL(desc, verifier, state, redirect)
	fmt.Fprintf(opts.Err, "Codex (ChatGPT) subscription login\n\nOpen this URL in your browser:\n\n   %s\n\n", authURL)
	opts.OpenBrowser(authURL)

	var code, gotState string
	if listenErr == nil {
		fmt.Fprintf(opts.Err, "Waiting for the browser callback on %s ...\n", listener.url)
		res, err := listener.wait(ctx, state, loginCallbackWait)
		if err != nil {
			return nil, err
		}
		if res.err != nil {
			return nil, res.err
		}
		code, gotState = res.code, res.state
	} else {
		fmt.Fprintf(opts.Err, "Could not start the loopback listener (%v).\nFinish signing in, then paste the redirect URL or authorization code: ", listenErr)
		line, err := promptLine(opts.Err, opts.In, "")
		if err != nil {
			return nil, err
		}
		code, gotState = parseCodeInput(line)
		if gotState != "" && gotState != state {
			return nil, errors.New("auth: OAuth state mismatch; login aborted")
		}
	}
	if code == "" {
		return nil, errors.New("auth: no authorization code received")
	}

	tr, err := exchangeCodex(ctx, store, desc, code, redirect, verifier)
	if err != nil {
		return nil, err
	}
	cred := newCredential(store.nowTime(), desc, tr)
	applyCodexIDToken(cred, tr.IDToken)
	if session := newUUID(); session != "" {
		if cred.Extra == nil {
			cred.Extra = make(map[string]string)
		}
		cred.Extra["session_id"] = session
	}
	if err := store.Save(cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// exchangeCodex redeems the authorization code using the form-encoded OAuth
// token endpoint.
func exchangeCodex(ctx context.Context, store *Store, desc Descriptor, code, redirect, verifier string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", codexAuthCodeGrant)
	form.Set("client_id", desc.ClientID)
	form.Set("code", code)
	form.Set("redirect_uri", redirect)
	form.Set("code_verifier", verifier)
	body, err := store.postForm(ctx, store.tokenURL(desc), form, codexTokenHeaders())
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	return decodeTokenResponse(body)
}

// refreshCodex exchanges the refresh token for a new access token and updates
// account identity from the returned id_token when present.
func (s *Store) refreshCodex(ctx context.Context, cred *Credential) (*Credential, error) {
	desc, ok := Lookup(string(ProviderCodex))
	if !ok {
		return nil, unknownProviderError(string(ProviderCodex))
	}
	form := url.Values{}
	form.Set("grant_type", codexRefreshGrant)
	form.Set("refresh_token", cred.RefreshToken)
	form.Set("client_id", valueOr(cred.ClientID, desc.ClientID))
	form.Set("scope", codexRefreshScopes)
	body, err := s.postForm(ctx, s.tokenURL(desc), form, codexTokenHeaders())
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	tr, err := decodeTokenResponse(body)
	if err != nil {
		return nil, err
	}
	applyTokenResponse(s.nowTime(), cred, tr)
	applyCodexIDToken(cred, tr.IDToken)
	return cred, nil
}

func codexTokenHeaders() map[string]string {
	return map[string]string{
		"User-Agent": codexUserAgent,
		"originator": codexOriginator,
	}
}

// codexOAuthHeaders are the headers the ChatGPT backend expects on inference
// requests made with a subscription token.
func codexOAuthHeaders(cred *Credential) map[string]string {
	headers := map[string]string{
		"originator": codexOriginator,
		"version":    codexVersion,
		"User-Agent": codexUserAgent,
	}
	if cred == nil {
		return headers
	}
	if cred.AccountID != "" {
		headers["chatgpt-account-id"] = cred.AccountID
	}
	if cred.Extra != nil {
		if session := cred.Extra["session_id"]; session != "" {
			headers["session_id"] = session
		}
		// Residency-enforced workspaces reject inference requests that omit
		// the residency claim carried by the ID token (audit #27).
		if residency := cred.Extra["residency"]; residency != "" {
			headers["x-openai-internal-codex-residency"] = residency
		}
	}
	return headers
}

// --- id_token identity -----------------------------------------------------

type codexIdentity struct {
	Email     string
	AccountID string
	PlanType  string
	OrgID     string
	// Residency is the compute-residency region the workspace enforces; it
	// must be replayed as a header on inference requests (audit #27).
	Residency string
}

// applyCodexIDToken updates the credential's account fields from a JWT
// id_token. A malformed token is ignored: the access token still works without
// the account header for most requests.
func applyCodexIDToken(cred *Credential, idToken string) {
	identity, err := decodeCodexIDToken(idToken)
	if err != nil || identity == nil {
		return
	}
	if identity.Email != "" {
		cred.AccountEmail = identity.Email
	}
	if identity.AccountID != "" {
		cred.AccountID = identity.AccountID
	}
	if identity.PlanType != "" {
		cred.PlanType = identity.PlanType
	}
	if identity.OrgID != "" {
		cred.OrgID = identity.OrgID
	}
	if identity.Residency != "" {
		if cred.Extra == nil {
			cred.Extra = make(map[string]string)
		}
		cred.Extra["residency"] = identity.Residency
	}
}

// decodeCodexIDToken extracts ChatGPT account claims from the unverified JWT
// payload. The token arrived directly from the TLS token endpoint; it is
// parsed for identity metadata, not used for authorization decisions.
func decodeCodexIDToken(idToken string) (*codexIdentity, error) {
	idToken = strings.TrimSpace(idToken)
	if idToken == "" {
		return nil, errors.New("auth: empty id_token")
	}
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return nil, errors.New("auth: malformed id_token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil, fmt.Errorf("auth: decode id_token payload: %w", err)
		}
	}
	var claims struct {
		Email string `json:"email"`
		// Residency appears at the top level on some issuers and inside the
		// OpenAI auth claim on others; accept both spellings.
		Residency string `json:"residency"`
		Auth      struct {
			ChatGPTAccountID string `json:"chatgpt_account_id"`
			ChatGPTPlanType  string `json:"chatgpt_plan_type"`
			OrganizationID   string `json:"organization_id"`
			Residency        string `json:"residency"`
			CodexResidency   string `json:"codex_residency"`
		} `json:"https://api.openai.com/auth"`
		Organizations []struct {
			ID        string `json:"id"`
			IsDefault bool   `json:"is_default"`
		} `json:"organizations"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("auth: parse id_token: %w", err)
	}
	residency := claims.Auth.CodexResidency
	if residency == "" {
		residency = claims.Auth.Residency
	}
	if residency == "" {
		residency = claims.Residency
	}
	identity := &codexIdentity{
		Email:     claims.Email,
		AccountID: claims.Auth.ChatGPTAccountID,
		PlanType:  claims.Auth.ChatGPTPlanType,
		OrgID:     claims.Auth.OrganizationID,
		Residency: strings.TrimSpace(residency),
	}
	if identity.OrgID == "" {
		for _, org := range claims.Organizations {
			if org.IsDefault {
				identity.OrgID = org.ID
				break
			}
		}
		if identity.OrgID == "" && len(claims.Organizations) > 0 {
			identity.OrgID = claims.Organizations[0].ID
		}
	}
	return identity, nil
}
