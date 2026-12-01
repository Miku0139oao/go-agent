package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// ErrReauthRequired reports that a stored credential can no longer be
// refreshed and the user must log in again.
var ErrReauthRequired = errors.New("auth: subscription credentials need a new login")

// refreshSkew refreshes this long before the recorded expiry so a request that
// starts with a valid token never fails mid-stream. Matches sub2api's
// request-path window.
const refreshSkew = 3 * time.Minute

// maxAuthResponseBytes caps how much of a token endpoint response is read.
const maxAuthResponseBytes = 1 << 20

// tokenResponse is the shared OAuth token endpoint payload. Claude adds the
// organization/account blocks; Codex adds id_token.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
	IDToken      string `json:"id_token"`
	Organization *struct {
		UUID string `json:"uuid"`
	} `json:"organization"`
	Account *struct {
		UUID         string `json:"uuid"`
		EmailAddress string `json:"email_address"`
	} `json:"account"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// tokenHTTPError is a non-2xx token endpoint response. The body is already
// redacted and truncated.
type tokenHTTPError struct {
	Status int
	Host   string
	Body   string
	Code   string
}

func (e *tokenHTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("auth: %s returned HTTP %d (%s)", e.Host, e.Status, e.Code)
	}
	return fmt.Sprintf("auth: %s returned HTTP %d: %s", e.Host, e.Status, e.Body)
}

// EnsureFresh returns the provider's credential, refreshing it first when the
// access token expires within refreshSkew. A per-file mutex serialises
// goroutines in this process and a sentinel lock file extends that to other
// processes sharing the home directory, so a rotated refresh token is never
// applied twice. If a refresh succeeds but persisting it fails, the rotated
// credential is retained in memory and the next call retries the write rather
// than discarding the only copy of the new refresh token.
func (s *Store) EnsureFresh(ctx context.Context, provider string) (*Credential, error) {
	path, err := s.path(provider)
	if err != nil {
		return nil, err
	}
	lock := lockFor(path)
	lock.Lock()
	defer lock.Unlock()

	cred, err := s.loadLocked(provider)
	if err != nil {
		return nil, err
	}
	cached := s.cachedCredential(path)
	if cached != nil && cached.ExpiresAt.After(cred.ExpiresAt) {
		// A rotation this process could not persist is newer than the file.
		cred = cached
	} else if cached != nil {
		// The file is current (another process or a new login replaced it).
		s.refreshed.Delete(path)
		cached = nil
	}
	if !cred.expiresWithin(s.nowTime(), refreshSkew) {
		if cached != nil {
			// Retry persisting the unpersisted rotation under the same
			// cross-process lock writers use; while it cannot be taken, the
			// credential stays usable in memory and the next call tries again.
			if release, lockErr := s.lockCredentialFile(path); lockErr == nil {
				if err := s.saveLocked(path, cached); err == nil {
					s.refreshed.Delete(path)
				}
				release()
			}
		}
		return cred, nil
	}
	if strings.TrimSpace(cred.RefreshToken) == "" {
		return nil, fmt.Errorf("%w: %s access token expired and no refresh token is stored; run `go-agent login %s`",
			ErrReauthRequired, cred.Provider, cred.Provider)
	}

	release, err := s.lockCredentialFile(path)
	if err != nil {
		// Another process holds the refresh lock. When the token on hand is
		// still valid (just inside the refresh window), keep working with it
		// instead of failing the request; the next call retries the refresh.
		if !cred.expiresWithin(s.nowTime(), 0) {
			return cred, nil
		}
		return nil, err
	}
	defer release()
	// Another process may have refreshed while this one waited for the lock.
	if disk, err := s.loadLocked(provider); err == nil && disk.ExpiresAt.After(cred.ExpiresAt) {
		s.refreshed.Delete(path)
		if !disk.expiresWithin(s.nowTime(), refreshSkew) {
			return disk, nil
		}
		cred = disk
	}
	refreshed, err := s.refreshLocked(ctx, cred)
	if err != nil {
		return nil, err
	}
	if err := s.saveLocked(path, refreshed); err != nil {
		s.refreshed.Store(path, refreshed)
		return refreshed, nil
	}
	s.refreshed.Delete(path)
	return refreshed, nil
}

// refreshLocked dispatches to the provider-specific refresh exchange. The
// caller holds the path lock and must persist the returned credential.
func (s *Store) refreshLocked(ctx context.Context, cred *Credential) (*Credential, error) {
	switch Provider(cred.Provider) {
	case ProviderClaude:
		return s.refreshClaude(ctx, cred)
	case ProviderCodex:
		return s.refreshCodex(ctx, cred)
	case ProviderGemini, ProviderAntigravity:
		return s.refreshGoogle(ctx, cred)
	default:
		return nil, fmt.Errorf("auth: token refresh is not implemented for %q", cred.Provider)
	}
}

func (s *Store) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// --- HTTP helpers ----------------------------------------------------------

// postJSON sends a JSON body and returns the response bytes.
func (s *Store) postJSON(ctx context.Context, endpoint string, payload any, headers map[string]string) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("auth: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("auth: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return s.do(req)
}

// postForm sends an application/x-www-form-urlencoded body.
func (s *Store) postForm(ctx context.Context, endpoint string, form url.Values, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("auth: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return s.do(req)
}

func (s *Store) do(req *http.Request) ([]byte, error) {
	client := s.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: %s request: %w", req.URL.Host, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("auth: read %s response: %w", req.URL.Host, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		code := ""
		var parsed tokenResponse
		if json.Unmarshal(body, &parsed) == nil {
			code = strings.TrimSpace(parsed.Error)
		}
		return nil, &tokenHTTPError{
			Status: resp.StatusCode,
			Host:   req.URL.Host,
			Body:   redactSnippet(body),
			Code:   code,
		}
	}
	return body, nil
}

// decodeTokenResponse parses a token endpoint payload, mapping OAuth errors
// onto ErrReauthRequired where the refresh can never succeed again.
func decodeTokenResponse(body []byte) (*tokenResponse, error) {
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("auth: decode token response: %w", err)
	}
	if tr.Error != "" {
		err := fmt.Errorf("auth: token endpoint error: %s", tr.Error)
		if strings.EqualFold(tr.Error, "invalid_grant") {
			return nil, fmt.Errorf("%w: %v", ErrReauthRequired, err)
		}
		return nil, err
	}
	if strings.TrimSpace(tr.AccessToken) == "" {
		return nil, errors.New("auth: token endpoint returned no access token")
	}
	if tr.TokenType == "" {
		tr.TokenType = "Bearer"
	}
	return &tr, nil
}

// reauthIfInvalidGrant upgrades a token endpoint failure to ErrReauthRequired
// when the server says the grant is dead (revoked or rotated refresh token).
func reauthIfInvalidGrant(err error) error {
	var httpErr *tokenHTTPError
	if errors.As(err, &httpErr) && strings.EqualFold(httpErr.Code, "invalid_grant") {
		return fmt.Errorf("%w: %v", ErrReauthRequired, err)
	}
	return err
}

// redactSnippet scrubs and truncates an error body for safe surfacing.
func redactSnippet(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "(empty response)"
	}
	text = redact.Redact(text)
	if len(text) > 512 {
		text = text[:512] + "…"
	}
	return text
}

// --- credential updates ----------------------------------------------------

// applyTokenResponse copies a refresh result onto a credential. A missing
// refresh_token in the response never clears the stored one, because some
// providers only rotate it sometimes.
func applyTokenResponse(now time.Time, cred *Credential, tr *tokenResponse) *Credential {
	cred.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		cred.RefreshToken = tr.RefreshToken
	}
	if tr.TokenType != "" {
		cred.TokenType = tr.TokenType
	}
	if tr.Scope != "" {
		cred.Scopes = strings.Fields(tr.Scope)
	}
	cred.ExpiresAt = expiryFrom(now, tr.ExpiresIn)
	if tr.Organization != nil && tr.Organization.UUID != "" {
		cred.OrgID = tr.Organization.UUID
	}
	if tr.Account != nil {
		if tr.Account.UUID != "" {
			cred.AccountID = tr.Account.UUID
		}
		if tr.Account.EmailAddress != "" {
			cred.AccountEmail = tr.Account.EmailAddress
		}
	}
	return cred
}

// newCredential builds a fresh credential from a login exchange.
func newCredential(now time.Time, desc Descriptor, tr *tokenResponse) *Credential {
	cred := &Credential{
		Provider:  string(desc.Name),
		TokenType: tr.TokenType,
		ClientID:  desc.ClientID,
		Scopes:    append([]string(nil), desc.Scopes...),
	}
	applyTokenResponse(now, cred, tr)
	return cred
}

// expiryFrom converts expires_in into an absolute expiry. Non-positive values
// expire immediately, forcing a refresh on the next request rather than
// trusting an untimestamped token forever.
func expiryFrom(now time.Time, seconds int64) time.Time {
	if seconds <= 0 {
		return now
	}
	return now.Add(time.Duration(seconds) * time.Second)
}
