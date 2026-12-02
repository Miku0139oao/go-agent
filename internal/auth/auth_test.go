package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStoreSaveLoadDelete(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	store := NewStore(dir)
	expires := time.Now().Add(time.Hour)
	cred := &Credential{
		Provider:     "claude",
		AccessToken:  "access-token-abcdef123",
		RefreshToken: "refresh-token-abcdef123",
		ExpiresAt:    expires,
		AccountEmail: "me@example.com",
	}
	if err := store.Save(cred); err != nil {
		t.Fatalf("Save: %v", err)
	}

	path := filepath.Join(dir, "claude.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat credential: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("credential mode = %o, want 0600", info.Mode().Perm())
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat auth dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("auth dir mode = %o, want 0700", dirInfo.Mode().Perm())
		}
	}

	loaded, err := store.Load("CLAUDE")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Provider != "claude" {
		t.Fatalf("provider = %q, want claude", loaded.Provider)
	}
	if loaded.AccessToken != cred.AccessToken || loaded.RefreshToken != cred.RefreshToken {
		t.Fatalf("tokens did not round-trip: %+v", loaded)
	}
	if !loaded.ExpiresAt.Equal(expires) {
		t.Fatalf("expiry = %v, want %v", loaded.ExpiresAt, expires)
	}

	if err := store.Delete("claude"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Load("claude"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("Load after delete error = %v, want ErrNotLoggedIn", err)
	}
	if err := store.Delete("claude"); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("second Delete error = %v, want ErrNotLoggedIn", err)
	}
}

func TestStoreRejectsEmptyTokenAndUnknownProvider(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Credential{Provider: "claude"}); err == nil {
		t.Fatal("Save accepted an empty access token")
	}
	if err := store.Save(&Credential{Provider: "bogus", AccessToken: "token-value-123456"}); err == nil {
		t.Fatal("Save accepted an unsupported provider")
	}
}

func TestStoreListAndCorruptFile(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := store.Save(&Credential{Provider: "claude", AccessToken: "access-token-abcdef123"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&Credential{Provider: "codex", AccessToken: "access-token-abcdef456"}); err != nil {
		t.Fatal(err)
	}
	creds, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(creds) != 2 || creds[0].Provider != "claude" || creds[1].Provider != "codex" {
		t.Fatalf("List = %+v, want claude then codex", creds)
	}

	// A corrupt credential is reported without hiding the readable one.
	if err := os.WriteFile(filepath.Join(dir, "claude.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err = store.List()
	if err == nil {
		t.Fatal("List did not report the corrupt credential")
	}
	if len(creds) != 1 || creds[0].Provider != "codex" {
		t.Fatalf("List = %+v, want only codex", creds)
	}
}

func TestStoreRejectsProviderMismatch(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	data := []byte(`{"provider":"claude","access_token":"access-token-abcdef123"}`)
	if err := os.WriteFile(filepath.Join(dir, "codex.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("codex"); err == nil || !strings.Contains(err.Error(), "belongs to provider") {
		t.Fatalf("Load error = %v, want provider mismatch", err)
	}
}

func TestEnsureFreshSkipsValidCredential(t *testing.T) {
	store := NewStore(t.TempDir())
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.WriteString(w, `{"access_token":"unused-token-abcdef","expires_in":3600}`)
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}
	if err := store.Save(&Credential{
		Provider:     "claude",
		AccessToken:  "current-token-abcdef",
		RefreshToken: "refresh-token-abcdef",
		ExpiresAt:    time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	cred, err := store.EnsureFresh(context.Background(), "claude")
	if err != nil {
		t.Fatalf("EnsureFresh: %v", err)
	}
	if cred.AccessToken != "current-token-abcdef" {
		t.Fatalf("access token = %q, want the current one", cred.AccessToken)
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("token endpoint hit %d times, want 0", got)
	}
}

func TestEnsureFreshRefreshesExpiredCredential(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })

	var mu sync.Mutex
	var payload map[string]any
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		payload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"new-access-token-abcdef","token_type":"Bearer","expires_in":3600,"scope":"user:inference"}`)
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}

	if err := store.Save(&Credential{
		Provider:     "claude",
		AccessToken:  "old-access-token-abcdef",
		RefreshToken: "refresh-token-abcdef",
		ExpiresAt:    now.Add(-time.Minute),
		ClientID:     "client-123",
	}); err != nil {
		t.Fatal(err)
	}

	cred, err := store.EnsureFresh(context.Background(), "claude")
	if err != nil {
		t.Fatalf("EnsureFresh: %v", err)
	}
	if cred.AccessToken != "new-access-token-abcdef" {
		t.Fatalf("access token = %q, want refreshed token", cred.AccessToken)
	}
	if cred.RefreshToken != "refresh-token-abcdef" {
		t.Fatalf("refresh token = %q, want the original preserved when the response omits one", cred.RefreshToken)
	}
	if want := now.Add(time.Hour); !cred.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", cred.ExpiresAt, want)
	}
	if cred.TokenType != "Bearer" || len(cred.Scopes) != 1 || cred.Scopes[0] != "user:inference" {
		t.Fatalf("token metadata = %+v", cred)
	}

	mu.Lock()
	gotPayload, gotRequests := payload, requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("token endpoint hit %d times, want 1", gotRequests)
	}
	if gotPayload["grant_type"] != "refresh_token" ||
		gotPayload["refresh_token"] != "refresh-token-abcdef" ||
		gotPayload["client_id"] != "client-123" {
		t.Fatalf("refresh payload = %+v", gotPayload)
	}

	// The refreshed credential is persisted.
	loaded, err := store.Load("claude")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.AccessToken != "new-access-token-abcdef" {
		t.Fatalf("persisted access token = %q", loaded.AccessToken)
	}
}

func TestEnsureFreshInvalidGrantRequiresLogin(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "http error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"refresh token revoked"}`)
			},
		},
		{
			name: "error body with 200",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			server := httptest.NewServer(tc.handler)
			defer server.Close()
			store.SetHTTPClient(server.Client())
			store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}
			if err := store.Save(&Credential{
				Provider:     "claude",
				AccessToken:  "old-access-token-abcdef",
				RefreshToken: "refresh-token-abcdef",
				ExpiresAt:    time.Now().Add(-time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			_, err := store.EnsureFresh(context.Background(), "claude")
			if !errors.Is(err, ErrReauthRequired) {
				t.Fatalf("EnsureFresh error = %v, want ErrReauthRequired", err)
			}
			// A dead grant must not clobber the stored credential.
			loaded, loadErr := store.Load("claude")
			if loadErr != nil {
				t.Fatalf("credential was removed or corrupted: %v", loadErr)
			}
			if loaded.AccessToken != "old-access-token-abcdef" || loaded.RefreshToken != "refresh-token-abcdef" {
				t.Fatalf("credential changed after invalid_grant: %+v", loaded)
			}
		})
	}
}

func TestEnsureFreshExpiredWithoutRefreshToken(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Credential{
		Provider:    "claude",
		AccessToken: "old-access-token-abcdef",
		ExpiresAt:   time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	_, err := store.EnsureFresh(context.Background(), "claude")
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("EnsureFresh error = %v, want ErrReauthRequired", err)
	}
}

func TestEnsureFreshSingleFlight(t *testing.T) {
	store := NewStore(t.TempDir())
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"new-access-token-abcdef","expires_in":3600}`)
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}
	if err := store.Save(&Credential{
		Provider:     "claude",
		AccessToken:  "old-access-token-abcdef",
		RefreshToken: "refresh-token-abcdef",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cred, err := store.EnsureFresh(context.Background(), "claude")
			if err == nil && cred.AccessToken != "new-access-token-abcdef" {
				err = errors.New("unexpected access token: " + cred.AccessToken)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent EnsureFresh: %v", err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("token endpoint hit %d times, want 1 (single-flight)", got)
	}
}

func TestCodexRefreshUpdatesIdentity(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })

	idToken := testIDToken(t, map[string]any{
		"email": "codex@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-123",
			"chatgpt_plan_type":  "plus",
			"organization_id":    "org-456",
		},
	})
	var form url.Values
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		mu.Lock()
		form = r.PostForm
		mu.Unlock()
		if got := r.Header.Get("originator"); got != codexOriginator {
			t.Errorf("originator = %q, want %q", got, codexOriginator)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-codex-token-abcdef",
			"expires_in":   3600,
			"id_token":     idToken,
		})
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderCodex: server.URL}

	if err := store.Save(&Credential{
		Provider:     "codex",
		AccessToken:  "old-codex-token-abcdef",
		RefreshToken: "refresh-token-abcdef",
		ExpiresAt:    now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	cred, err := store.EnsureFresh(context.Background(), "codex")
	if err != nil {
		t.Fatalf("EnsureFresh: %v", err)
	}
	if cred.AccessToken != "new-codex-token-abcdef" || cred.RefreshToken != "refresh-token-abcdef" {
		t.Fatalf("credential = %+v", cred)
	}
	if cred.AccountEmail != "codex@example.com" || cred.AccountID != "acct-123" ||
		cred.PlanType != "plus" || cred.OrgID != "org-456" {
		t.Fatalf("identity = %+v", cred)
	}

	mu.Lock()
	gotForm := form
	mu.Unlock()
	if gotForm.Get("grant_type") != "refresh_token" ||
		gotForm.Get("refresh_token") != "refresh-token-abcdef" ||
		gotForm.Get("scope") != codexRefreshScopes {
		t.Fatalf("refresh form = %v", gotForm)
	}
}

func TestTokenSourceHeaders(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })
	if err := store.Save(&Credential{
		Provider:    "claude",
		AccessToken: "claude-access-token-abcdef",
		ExpiresAt:   now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&Credential{
		Provider:    "codex",
		AccessToken: "codex-access-token-abcdef",
		ExpiresAt:   now.Add(time.Hour),
		AccountID:   "acct-123",
		Extra:       map[string]string{"session_id": "session-123"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&Credential{
		Provider:    "gemini",
		AccessToken: "google-access-token-abcdef",
		ExpiresAt:   now.Add(time.Hour),
		ProjectID:   "proj-123",
		PlanType:    "pro",
	}); err != nil {
		t.Fatal(err)
	}

	claudeSource, err := NewTokenSource(store, "claude")
	if err != nil {
		t.Fatal(err)
	}
	token, err := claudeSource.Token(context.Background())
	if err != nil {
		t.Fatalf("claude token: %v", err)
	}
	if token.AccessToken != "claude-access-token-abcdef" {
		t.Fatalf("claude access token = %q", token.AccessToken)
	}
	if got := token.Headers["anthropic-beta"]; got != claudeOAuthBeta {
		t.Fatalf("anthropic-beta = %q, want %q", got, claudeOAuthBeta)
	}
	if token.Headers["User-Agent"] != claudeCLIUserAgent {
		t.Fatalf("User-Agent = %q", token.Headers["User-Agent"])
	}

	codexSource, err := NewTokenSource(store, "codex")
	if err != nil {
		t.Fatal(err)
	}
	token, err = codexSource.Token(context.Background())
	if err != nil {
		t.Fatalf("codex token: %v", err)
	}
	if token.AccessToken != "codex-access-token-abcdef" {
		t.Fatalf("codex access token = %q", token.AccessToken)
	}
	if token.Headers["chatgpt-account-id"] != "acct-123" ||
		token.Headers["originator"] != codexOriginator ||
		token.Headers["version"] != codexVersion ||
		token.Headers["session_id"] != "session-123" {
		t.Fatalf("codex headers = %+v", token.Headers)
	}

	geminiSource, err := NewTokenSource(store, "gemini")
	if err != nil {
		t.Fatal(err)
	}
	token, err = geminiSource.Token(context.Background())
	if err != nil {
		t.Fatalf("gemini token: %v", err)
	}
	if token.AccessToken != "google-access-token-abcdef" {
		t.Fatalf("gemini access token = %q", token.AccessToken)
	}
	if token.Attributes["project"] != "proj-123" || token.Attributes["plan"] != "pro" {
		t.Fatalf("gemini attributes = %+v", token.Attributes)
	}
}

func TestExchangeClaude(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"access_token":"claude-access-token-abcdef",
			"refresh_token":"refresh-token-abcdef",
			"token_type":"Bearer",
			"expires_in":3600,
			"scope":"user:inference user:profile",
			"organization":{"uuid":"org-123"},
			"account":{"uuid":"acct-123","email_address":"me@example.com"}
		}`)
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}

	desc, ok := Lookup("claude")
	if !ok {
		t.Fatal("claude descriptor missing")
	}
	tr, err := exchangeClaude(context.Background(), store, desc, "auth-code", "state-1", "verifier-1")
	if err != nil {
		t.Fatalf("exchangeClaude: %v", err)
	}
	if payload["grant_type"] != "authorization_code" ||
		payload["code"] != "auth-code" ||
		payload["code_verifier"] != "verifier-1" ||
		payload["state"] != "state-1" ||
		payload["redirect_uri"] != desc.RedirectURI ||
		payload["client_id"] != desc.ClientID {
		t.Fatalf("exchange payload = %+v", payload)
	}

	cred := newCredential(now, desc, tr)
	if cred.Provider != "claude" || cred.AccessToken != "claude-access-token-abcdef" ||
		cred.RefreshToken != "refresh-token-abcdef" {
		t.Fatalf("credential = %+v", cred)
	}
	if cred.AccountEmail != "me@example.com" || cred.AccountID != "acct-123" || cred.OrgID != "org-123" {
		t.Fatalf("identity = %+v", cred)
	}
	if want := now.Add(time.Hour); !cred.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", cred.ExpiresAt, want)
	}
	if len(cred.Scopes) != 2 || cred.Scopes[0] != "user:inference" {
		t.Fatalf("scopes = %v", cred.Scopes)
	}
}

func TestExchangeCodex(t *testing.T) {
	store := NewStore(t.TempDir())
	var form url.Values
	idToken := testIDToken(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-123",
		},
		"organizations": []map[string]any{
			{"id": "org-default", "is_default": true},
		},
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		form = r.PostForm
		if got := r.Header.Get("User-Agent"); got != codexUserAgent {
			t.Errorf("User-Agent = %q, want %q", got, codexUserAgent)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "codex-access-token-abcdef",
			"refresh_token": "refresh-token-abcdef",
			"expires_in":    3600,
			"id_token":      idToken,
		})
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderCodex: server.URL}

	desc, ok := Lookup("codex")
	if !ok {
		t.Fatal("codex descriptor missing")
	}
	tr, err := exchangeCodex(context.Background(), store, desc, "auth-code", desc.RedirectURI, "verifier-1")
	if err != nil {
		t.Fatalf("exchangeCodex: %v", err)
	}
	if form.Get("grant_type") != "authorization_code" ||
		form.Get("code") != "auth-code" ||
		form.Get("code_verifier") != "verifier-1" ||
		form.Get("redirect_uri") != desc.RedirectURI ||
		form.Get("client_id") != desc.ClientID {
		t.Fatalf("exchange form = %v", form)
	}
	identity, err := decodeCodexIDToken(tr.IDToken)
	if err != nil {
		t.Fatalf("decodeCodexIDToken: %v", err)
	}
	if identity.AccountID != "acct-123" || identity.OrgID != "org-default" {
		t.Fatalf("identity = %+v", identity)
	}
}

func TestParseCodeInput(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantCode  string
		wantState string
	}{
		{"bare code", "  abc123  ", "abc123", ""},
		{"code and state", "abc123#state456", "abc123", "state456"},
		{
			"callback url",
			"http://localhost:1455/auth/callback?code=abc123&state=state456",
			"abc123", "state456",
		},
		{"empty", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, state := parseCodeInput(tc.input)
			if code != tc.wantCode || state != tc.wantState {
				t.Fatalf("parseCodeInput(%q) = (%q, %q), want (%q, %q)",
					tc.input, code, state, tc.wantCode, tc.wantState)
			}
		})
	}
}

func TestDecodeCodexIDTokenRejectsMalformed(t *testing.T) {
	cases := []string{"", "not-a-jwt", "a.!!!.c"}
	for _, input := range cases {
		if _, err := decodeCodexIDToken(input); err == nil {
			t.Fatalf("decodeCodexIDToken(%q) succeeded, want error", input)
		}
	}
}

// TestCodexResidencyClaimAndHeader pins audit #27: the residency claim from
// the ID token is stored on the credential and replayed as the header that
// residency-enforced workspaces require.
func TestCodexResidencyClaimAndHeader(t *testing.T) {
	token := testIDToken(t, map[string]any{
		"email":     "user@example.com",
		"residency": "us",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-1",
		},
	})
	identity, err := decodeCodexIDToken(token)
	if err != nil {
		t.Fatalf("decodeCodexIDToken: %v", err)
	}
	if identity.Residency != "us" {
		t.Fatalf("residency = %q, want us", identity.Residency)
	}

	cred := &Credential{}
	applyCodexIDToken(cred, token)
	if cred.Extra["residency"] != "us" {
		t.Fatalf("credential residency = %q, want us", cred.Extra["residency"])
	}
	headers := codexOAuthHeaders(cred)
	if got := headers["x-openai-internal-codex-residency"]; got != "us" {
		t.Fatalf("residency header = %q, want us", got)
	}

	// The auth-claim spelling is accepted too.
	nested := testIDToken(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-1",
			"codex_residency":    "eu",
		},
	})
	identity, err = decodeCodexIDToken(nested)
	if err != nil {
		t.Fatalf("decodeCodexIDToken(nested): %v", err)
	}
	if identity.Residency != "eu" {
		t.Fatalf("nested residency = %q, want eu", identity.Residency)
	}

	// No claim: no header (unchanged behavior for unrestricted workspaces).
	bare := testIDToken(t, map[string]any{"email": "x@y.z"})
	cred = &Credential{}
	applyCodexIDToken(cred, bare)
	if _, ok := codexOAuthHeaders(cred)["x-openai-internal-codex-residency"]; ok {
		t.Fatal("residency header sent without a claim")
	}
}

func testIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal id_token claims: %v", err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// --- Google / Gemini / Antigravity ----------------------------------------

func TestGoogleAuthorizeURL(t *testing.T) {
	desc, ok := Lookup("antigravity")
	if !ok {
		t.Fatal("antigravity descriptor missing")
	}
	raw := googleAuthorizeURL(desc, "verifier-1", "state-1")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	q := u.Query()
	if u.Host != "accounts.google.com" || u.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("authorize endpoint = %s", u)
	}
	if q.Get("client_id") != desc.ClientID || q.Get("redirect_uri") != desc.RedirectURI {
		t.Fatalf("client/redirect = %q / %q", q.Get("client_id"), q.Get("redirect_uri"))
	}
	if q.Get("access_type") != "offline" || q.Get("prompt") != "consent" ||
		q.Get("include_granted_scopes") != "true" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("authorize params = %v", q)
	}
	if q.Get("state") != "state-1" || !strings.Contains(q.Get("scope"), "cloud-platform") {
		t.Fatalf("state/scope = %q / %q", q.Get("state"), q.Get("scope"))
	}
	if q.Get("code_challenge") != codeChallenge("verifier-1") {
		t.Fatalf("code_challenge = %q", q.Get("code_challenge"))
	}
}

func TestExchangeAndProvisionGoogle(t *testing.T) {
	var mu sync.Mutex
	var exchangeForm url.Values
	var loadBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			mu.Lock()
			exchangeForm = r.PostForm
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"google-access-token-abcdef","refresh_token":"google-refresh-token-abcdef","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform"}`)
		case "/userinfo":
			if got := r.Header.Get("Authorization"); got != "Bearer google-access-token-abcdef" {
				t.Errorf("userinfo Authorization = %q", got)
			}
			_, _ = io.WriteString(w, `{"email":"user@example.com"}`)
		case "/v1internal:loadCodeAssist":
			if got := r.Header.Get("User-Agent"); got != geminiCLIUserAgent {
				t.Errorf("loadCodeAssist User-Agent = %q", got)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode loadCodeAssist: %v", err)
			}
			mu.Lock()
			loadBody = body
			mu.Unlock()
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"proj-123","currentTier":{"id":"free-tier"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	store.SetHTTPClient(srv.Client())
	store.tokenURLOverride = map[Provider]string{ProviderGemini: srv.URL + "/token"}
	store.cloudCodeBaseOverride = srv.URL
	store.userInfoURLOverride = srv.URL + "/userinfo"

	desc, ok := Lookup("gemini")
	if !ok {
		t.Fatal("gemini descriptor missing")
	}
	tr, err := exchangeGoogle(context.Background(), store, desc, "auth-code", desc.RedirectURI, "verifier-1")
	if err != nil {
		t.Fatalf("exchangeGoogle: %v", err)
	}
	if tr.AccessToken != "google-access-token-abcdef" {
		t.Fatalf("access token = %q", tr.AccessToken)
	}
	mu.Lock()
	form := exchangeForm
	mu.Unlock()
	if form.Get("grant_type") != "authorization_code" ||
		form.Get("client_id") != desc.ClientID ||
		form.Get("client_secret") != desc.ClientSecret ||
		form.Get("code") != "auth-code" ||
		form.Get("code_verifier") != "verifier-1" ||
		form.Get("redirect_uri") != desc.RedirectURI {
		t.Fatalf("exchange form = %v", form)
	}

	cred := newCredential(store.nowTime(), desc, tr)
	if warnings := store.enrichGoogleCredential(context.Background(), desc, cred); len(warnings) != 0 {
		t.Fatalf("enrich warnings = %v", warnings)
	}
	if cred.AccountEmail != "user@example.com" || cred.ProjectID != "proj-123" ||
		cred.TierID != "free-tier" || cred.PlanType != "free" {
		t.Fatalf("identity = %+v", cred)
	}
	mu.Lock()
	metadata, _ := loadBody["metadata"].(map[string]any)
	mu.Unlock()
	if metadata["ideType"] != "ANTIGRAVITY" || metadata["pluginType"] != "GEMINI" {
		t.Fatalf("loadCodeAssist metadata = %+v", metadata)
	}
}

func TestProvisionGoogleOnboardsProject(t *testing.T) {
	var mu sync.Mutex
	var onboardBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			if got := r.Header.Get("User-Agent"); got != antigravityUserAgent {
				t.Errorf("loadCodeAssist User-Agent = %q", got)
			}
			_, _ = io.WriteString(w, `{"allowedTiers":[{"id":"free-tier","isDefault":true},{"id":"g1-pro-tier"}]}`)
		case "/v1internal:onboardUser":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode onboardUser: %v", err)
			}
			mu.Lock()
			onboardBody = body
			mu.Unlock()
			_, _ = io.WriteString(w, `{"done":true,"response":{"cloudaicompanionProject":{"id":"proj-onboard"}}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	store.SetHTTPClient(srv.Client())
	store.cloudCodeBaseOverride = srv.URL
	desc, ok := Lookup("antigravity")
	if !ok {
		t.Fatal("antigravity descriptor missing")
	}
	project, tierID, plan, err := store.provisionGoogleProject(context.Background(), desc, "google-access-token-abcdef")
	if err != nil {
		t.Fatalf("provisionGoogleProject: %v", err)
	}
	if project != "proj-onboard" || tierID != "free-tier" || plan != "free" {
		t.Fatalf("provisioning = (%q, %q, %q)", project, tierID, plan)
	}
	mu.Lock()
	body := onboardBody
	mu.Unlock()
	if body["tierId"] != "free-tier" {
		t.Fatalf("onboard tierId = %v", body["tierId"])
	}
	metadata, _ := body["metadata"].(map[string]any)
	if metadata["ideType"] != "ANTIGRAVITY" || metadata["platform"] != "PLATFORM_UNSPECIFIED" {
		t.Fatalf("onboard metadata = %+v", metadata)
	}
}

func TestProvisionGoogleUsesResourceManagerProject(t *testing.T) {
	var onboardCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			_, _ = io.WriteString(w, `{"currentTier":{"id":"g1-pro-tier"}}`)
		case "/projects":
			if got := r.Header.Get("Authorization"); got != "Bearer google-access-token-abcdef" {
				t.Errorf("projects Authorization = %q", got)
			}
			_, _ = io.WriteString(w, `{"projects":[
				{"projectId":"random-proj","name":"Random","lifecycleState":"ACTIVE"},
				{"projectId":"default-proj","name":"Default","lifecycleState":"ACTIVE"},
				{"projectId":"companion-proj","name":"cloud-ai-companion","lifecycleState":"ACTIVE"},
				{"projectId":"deleted-proj","name":"cloud-ai-companion old","lifecycleState":"DELETE_REQUESTED"}
			]}`)
		case "/v1internal:onboardUser":
			atomic.AddInt32(&onboardCalls, 1)
			t.Error("onboardUser must not be called when a tier already exists")
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := NewStore(t.TempDir())
	store.SetHTTPClient(srv.Client())
	store.cloudCodeBaseOverride = srv.URL
	store.resourceManagerURLOverride = srv.URL + "/projects"
	desc, _ := Lookup("gemini")
	project, tierID, plan, err := store.provisionGoogleProject(context.Background(), desc, "google-access-token-abcdef")
	if err != nil {
		t.Fatalf("provisionGoogleProject: %v", err)
	}
	if project != "companion-proj" || tierID != "g1-pro-tier" || plan != "pro" {
		t.Fatalf("provisioning = (%q, %q, %q)", project, tierID, plan)
	}
	if got := atomic.LoadInt32(&onboardCalls); got != 0 {
		t.Fatalf("onboardUser called %d times", got)
	}
}

func TestLoginGooglePasteFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"google-access-token-abcdef","refresh_token":"google-refresh-token-abcdef","token_type":"Bearer","expires_in":3600}`)
		case "/userinfo":
			_, _ = io.WriteString(w, `{"email":"user@example.com"}`)
		case "/v1internal:loadCodeAssist":
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"proj-123","paidTier":{"id":"g1-pro-tier"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	store := NewStore(dir)
	store.SetHTTPClient(srv.Client())
	store.tokenURLOverride = map[Provider]string{ProviderGemini: srv.URL + "/token"}
	store.cloudCodeBaseOverride = srv.URL
	store.userInfoURLOverride = srv.URL + "/userinfo"

	var out bytes.Buffer
	cred, err := Login(context.Background(), store, "gemini", LoginOptions{
		In:          strings.NewReader("auth-code\n"),
		Out:         &out,
		Err:         &out,
		OpenBrowser: func(string) {},
	})
	if err != nil {
		t.Fatalf("Login: %v\noutput:\n%s", err, out.String())
	}
	if cred.Provider != "gemini" || cred.AccountEmail != "user@example.com" ||
		cred.ProjectID != "proj-123" || cred.PlanType != "pro" {
		t.Fatalf("credential = %+v", cred)
	}
	if !strings.Contains(out.String(), "accounts.google.com") {
		t.Fatalf("login output lacks the authorize URL:\n%s", out.String())
	}
	loaded, err := store.Load("gemini")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.ProjectID != "proj-123" {
		t.Fatalf("persisted project = %q", loaded.ProjectID)
	}
}

func TestGoogleRefreshPreservesProject(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })
	var form url.Values
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		mu.Lock()
		form = r.PostForm
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"google-new-token-abcdef","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer srv.Close()
	store.SetHTTPClient(srv.Client())
	store.tokenURLOverride = map[Provider]string{ProviderAntigravity: srv.URL}
	desc, _ := Lookup("antigravity")
	if err := store.Save(&Credential{
		Provider:     "antigravity",
		AccessToken:  "google-old-token-abcdef",
		RefreshToken: "google-refresh-token-abcdef",
		ExpiresAt:    now.Add(-time.Minute),
		ClientID:     desc.ClientID,
		ProjectID:    "proj-123",
		TierID:       "g1-pro-tier",
		PlanType:     "pro",
	}); err != nil {
		t.Fatal(err)
	}
	cred, err := store.EnsureFresh(context.Background(), "antigravity")
	if err != nil {
		t.Fatalf("EnsureFresh: %v", err)
	}
	if cred.AccessToken != "google-new-token-abcdef" || cred.RefreshToken != "google-refresh-token-abcdef" {
		t.Fatalf("tokens = %+v", cred)
	}
	if cred.ProjectID != "proj-123" || cred.PlanType != "pro" {
		t.Fatalf("project/plan lost on refresh: %+v", cred)
	}
	mu.Lock()
	gotForm := form
	mu.Unlock()
	if gotForm.Get("grant_type") != "refresh_token" ||
		gotForm.Get("refresh_token") != "google-refresh-token-abcdef" ||
		gotForm.Get("client_id") != desc.ClientID ||
		gotForm.Get("client_secret") != desc.ClientSecret ||
		gotForm.Get("scope") != "" {
		t.Fatalf("refresh form = %v", gotForm)
	}
}

func TestPlanFromTier(t *testing.T) {
	cases := map[string]string{
		"free-tier":        "free",
		"g1-pro-tier":      "pro",
		"g1-ultra-tier":    "ultra",
		"g1-ultra-2x-tier": "ultra",
		"LEGACY":           "",
		"aistudio-paid":    "",
		"":                 "",
	}
	for tier, want := range cases {
		if got := planFromTier(tier); got != want {
			t.Fatalf("planFromTier(%q) = %q, want %q", tier, got, want)
		}
	}
}

func TestEnsureFreshRetriesUnpersistedRotation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	store := NewStore(dir)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return now })
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.WriteString(w, `{"access_token":"from-server-abcdef","expires_in":3600}`)
	}))
	defer server.Close()
	store.SetHTTPClient(server.Client())
	store.tokenURLOverride = map[Provider]string{ProviderClaude: server.URL}

	if err := store.Save(&Credential{
		Provider:     "claude",
		AccessToken:  "stale-access-abcdef",
		RefreshToken: "stale-refresh-abcdef",
		ExpiresAt:    now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate an earlier refresh that rotated the credential but could not
	// persist it: the in-memory copy is newer than the file on disk.
	path := filepath.Join(dir, "claude.json")
	store.refreshed.Store(path, &Credential{
		Provider:     "claude",
		AccessToken:  "rotated-access-abcdef",
		RefreshToken: "rotated-refresh-abcdef",
		ExpiresAt:    now.Add(time.Hour),
	})

	cred, err := store.EnsureFresh(context.Background(), "claude")
	if err != nil {
		t.Fatalf("EnsureFresh: %v", err)
	}
	if cred.AccessToken != "rotated-access-abcdef" {
		t.Fatalf("access token = %q, want the cached rotation", cred.AccessToken)
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("token endpoint hit %d times, want 0 (cached rotation is still valid)", got)
	}
	saved, err := store.Load("claude")
	if err != nil {
		t.Fatalf("Load after retry: %v", err)
	}
	if saved.AccessToken != "rotated-access-abcdef" || saved.RefreshToken != "rotated-refresh-abcdef" {
		t.Fatalf("persisted credential = %+v, want the rotated one", saved)
	}
	if _, ok := store.refreshed.Load(path); ok {
		t.Fatal("cache entry should be cleared once the retry succeeded")
	}
}

func TestLockCredentialFileReclaimsStaleLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude.json")
	release, err := lockCredentialFile(path, credentialLockTimeout)
	if err != nil {
		t.Fatalf("lockCredentialFile: %v", err)
	}
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	release()
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lock file still present after release: %v", err)
	}

	// A lock left behind by a crashed process must not block refreshes forever.
	if err := os.WriteFile(path+".lock", []byte("1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-credentialLockStale - time.Minute)
	if err := os.Chtimes(path+".lock", old, old); err != nil {
		t.Fatal(err)
	}
	release, err = lockCredentialFile(path, credentialLockTimeout)
	if err != nil {
		t.Fatalf("stale lock not reclaimed: %v", err)
	}
	release()
}

func TestLoopbackWaitRejectsMismatchedCallbackState(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &loopbackServer{
		listener: listener,
		path:     "/callback",
		result:   make(chan callbackResult, 1),
	}
	type outcome struct {
		res callbackResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := l.wait(context.Background(), "expected-state", 5*time.Second)
		done <- outcome{res: res, err: err}
	}()

	base := "http://" + listener.Addr().String() + "/callback"
	// An unsolicited error callback with a forged state must be ignored;
	// otherwise any local process could abort a pending login.
	resp, err := http.Get(base + "?error=access_denied&state=forged")
	if err != nil {
		t.Fatalf("forged callback request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged callback status = %d, want 400", resp.StatusCode)
	}

	// The genuine callback then completes the login with its code.
	resp, err = http.Get(base + "?code=auth-code-abcdef&state=expected-state")
	if err != nil {
		t.Fatalf("genuine callback request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("genuine callback status = %d, want 200", resp.StatusCode)
	}

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("wait: %v", out.err)
		}
		if out.res.err != nil {
			t.Fatalf("forged callback wrongly delivered an error: %v", out.res.err)
		}
		if out.res.code != "auth-code-abcdef" {
			t.Fatalf("code = %q, want the genuine authorization code", out.res.code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the loopback result")
	}
}

// TestSaveAndDeleteTakeTheCrossProcessLock pins lock unification: writers use
// the same sentinel lock as refreshes, so a credential is never rewritten
// while another process rotates it.
func TestSaveAndDeleteTakeTheCrossProcessLock(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	store.lockTimeout = 50 * time.Millisecond
	path := filepath.Join(dir, "claude.json")
	cred := &Credential{
		Provider:     "claude",
		AccessToken:  "access-abcdef",
		RefreshToken: "refresh-abcdef",
		ExpiresAt:    time.Now().Add(time.Hour),
	}

	if err := os.WriteFile(path+".lock", []byte("1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(cred); err == nil || !strings.Contains(err.Error(), "credential lock") {
		t.Fatalf("Save under a held lock = %v, want the lock timeout error", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("Save wrote the credential despite the held lock")
	}
	if err := store.Delete("claude"); err == nil || !strings.Contains(err.Error(), "credential lock") {
		t.Fatalf("Delete under a held lock = %v, want the lock timeout error", err)
	}

	// A stale lock belongs to a crashed process and is reclaimed.
	old := time.Now().Add(-credentialLockStale - time.Minute)
	if err := os.Chtimes(path+".lock", old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(cred); err != nil {
		t.Fatalf("Save with a stale lock: %v", err)
	}
	if _, err := store.Load("claude"); err != nil {
		t.Fatalf("Load after Save: %v", err)
	}
}

// TestEnsureFreshFallsBackToValidTokenWhenLocked pins availability: a lock
// wait that times out must not fail a request whose access token is still
// valid, and must still fail once the token has actually expired.
func TestEnsureFreshFallsBackToValidTokenWhenLocked(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	store.lockTimeout = 50 * time.Millisecond
	path := filepath.Join(dir, "claude.json")
	// Inside the refresh window (3 min) but not expired.
	cred := &Credential{
		Provider:     "claude",
		AccessToken:  "still-valid-abcdef",
		RefreshToken: "refresh-abcdef",
		ExpiresAt:    time.Now().Add(time.Minute),
	}
	if err := store.Save(cred); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Point the token endpoint at a dead address so a refresh attempt would
	// fail loudly rather than being masked.
	store.tokenURLOverride = map[Provider]string{ProviderClaude: "http://127.0.0.1:1/token"}

	if err := os.WriteFile(path+".lock", []byte("1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.EnsureFresh(context.Background(), "claude")
	if err != nil {
		t.Fatalf("EnsureFresh with a valid token under a held lock = %v, want the current credential", err)
	}
	if got.AccessToken != "still-valid-abcdef" {
		t.Fatalf("access token = %q, want the stored one", got.AccessToken)
	}

	// Once the token is actually expired, the lock failure is fatal.
	if err := os.Remove(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	cred.ExpiresAt = time.Now().Add(-time.Minute)
	if err := store.Save(cred); err != nil {
		t.Fatalf("Save expired credential: %v", err)
	}
	if err := os.WriteFile(path+".lock", []byte("1 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureFresh(context.Background(), "claude"); err == nil || !strings.Contains(err.Error(), "credential lock") {
		t.Fatalf("EnsureFresh with an expired token under a held lock = %v, want the lock error", err)
	}
}
