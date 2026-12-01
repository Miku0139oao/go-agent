package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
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

func testIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal id_token claims: %v", err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}
