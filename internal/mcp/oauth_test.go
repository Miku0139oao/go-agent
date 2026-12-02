package mcp

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func TestOAuthTokenStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_tokens.json")
	store := &oauthTokenStore{path: path}
	cfg := &oauth2.Config{
		ClientID: "client-id",
		Endpoint: oauth2.Endpoint{
			AuthURL:  "https://as.example.com/authorize",
			TokenURL: "https://as.example.com/token",
		},
		RedirectURL: "http://127.0.0.1:4567/callback",
		Scopes:      []string{"mcp.read"},
	}
	token := &oauth2.Token{
		AccessToken:  "access-1",
		TokenType:    "Bearer",
		RefreshToken: "refresh-1",
		Expiry:       time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}
	if err := store.save("remote", cfg, token); err != nil {
		t.Fatalf("save: %v", err)
	}

	loadedCfg, loadedToken, ok, err := store.load("remote")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if loadedCfg.ClientID != cfg.ClientID || loadedCfg.Endpoint != cfg.Endpoint ||
		loadedCfg.RedirectURL != cfg.RedirectURL || len(loadedCfg.Scopes) != 1 {
		t.Fatalf("loaded config = %+v", loadedCfg)
	}
	if loadedToken.AccessToken != "access-1" || loadedToken.RefreshToken != "refresh-1" ||
		!loadedToken.Expiry.Equal(token.Expiry) {
		t.Fatalf("loaded token = %+v", loadedToken)
	}

	// A fresh reader sees the same file.
	fresh := &oauthTokenStore{path: path}
	if _, _, ok, err := fresh.load("remote"); err != nil || !ok {
		t.Fatalf("fresh load: ok=%v err=%v", ok, err)
	}
	if _, _, ok, _ := fresh.load("other"); ok {
		t.Fatal("unknown server restored a session")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v, want 0600", info.Mode().Perm())
	}
}

// staticTokenSource returns a fixed token.
type staticTokenSource struct{ token *oauth2.Token }

func (s *staticTokenSource) Token() (*oauth2.Token, error) { return s.token, nil }

func TestSavingTokenSourcePersistsRefresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_tokens.json")
	store := &oauthTokenStore{path: path}
	cfg := &oauth2.Config{
		ClientID: "client",
		Endpoint: oauth2.Endpoint{AuthURL: "https://as/auth", TokenURL: "https://as/token"},
	}
	initial := &oauth2.Token{AccessToken: "old", RefreshToken: "refresh-old"}
	if err := store.save("remote", cfg, initial); err != nil {
		t.Fatal(err)
	}

	refreshed := &oauth2.Token{
		AccessToken:  "new",
		TokenType:    "Bearer",
		RefreshToken: "refresh-new",
		Expiry:       time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}
	source := newSavingTokenSource(&staticTokenSource{token: refreshed}, cfg, initial,
		func(c *oauth2.Config, tok *oauth2.Token) error { return store.save("remote", c, tok) })
	if _, err := source.Token(); err != nil {
		t.Fatalf("Token: %v", err)
	}

	_, saved, ok, err := store.load("remote")
	if err != nil || !ok {
		t.Fatalf("load after refresh: ok=%v err=%v", ok, err)
	}
	if saved.AccessToken != "new" || saved.RefreshToken != "refresh-new" {
		t.Fatalf("persisted token = %+v", saved)
	}
}

func TestLoopbackAuthURLs(t *testing.T) {
	auth, err := newLoopbackAuth("")
	if err != nil {
		t.Fatalf("newLoopbackAuth: %v", err)
	}
	if !strings.HasPrefix(auth.url, "http://127.0.0.1:") || !strings.HasSuffix(auth.url, "/callback") {
		t.Fatalf("default loopback url = %q", auth.url)
	}
	auth.close()

	custom, err := newLoopbackAuth("http://127.0.0.1:0/oauth/cb")
	if err != nil {
		t.Fatalf("custom loopback: %v", err)
	}
	if !strings.HasSuffix(custom.url, "/oauth/cb") {
		t.Fatalf("custom loopback url = %q", custom.url)
	}
	custom.close()

	if _, err := newLoopbackAuth("http://example.com/callback"); err == nil {
		t.Fatal("non-loopback redirect_url accepted")
	}
	if _, err := newLoopbackAuth("https://127.0.0.1/callback"); err == nil {
		t.Fatal("https redirect_url accepted")
	}
}

func TestNewOAuthHandlerConstruction(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "mcp_tokens.json")

	preregistered := ServerConfig{
		Name:      "remote",
		Transport: "http",
		URL:       "https://mcp.example.com/mcp",
		OAuth:     &OAuthConfig{ClientID: "client-id", ClientSecret: "secret", Scopes: []string{"mcp.read"}},
		TokenFile: tokenFile,
	}
	handler, err := newOAuthHandler("remote", preregistered)
	if err != nil {
		t.Fatalf("preregistered handler: %v", err)
	}
	if handler == nil {
		t.Fatal("nil handler")
	}

	dynamic := ServerConfig{
		Name:      "dynamic",
		Transport: "http",
		URL:       "https://mcp.example.com/mcp",
		OAuth:     &OAuthConfig{},
		TokenFile: tokenFile,
	}
	if _, err := newOAuthHandler("dynamic", dynamic); err != nil {
		t.Fatalf("dynamic registration handler: %v", err)
	}
}

func TestTransportCarriesOAuthHandler(t *testing.T) {
	cfg := ServerConfig{
		Name:      "remote",
		Transport: "http",
		URL:       "https://mcp.example.com/mcp",
		OAuth:     &OAuthConfig{ClientID: "client-id"},
		TokenFile: filepath.Join(t.TempDir(), "mcp_tokens.json"),
	}
	transport, err := transportFor(cfg, nil)
	if err != nil {
		t.Fatalf("transportFor: %v", err)
	}
	streamable, ok := transport.(*sdk.StreamableClientTransport)
	if !ok {
		t.Fatalf("transport type = %T", transport)
	}
	if streamable.OAuthHandler == nil {
		t.Fatal("OAuthHandler was not wired into the transport")
	}

	cfg.OAuth = nil
	plain, err := transportFor(cfg, nil)
	if err != nil {
		t.Fatalf("plain transportFor: %v", err)
	}
	if plain.(*sdk.StreamableClientTransport).OAuthHandler != nil {
		t.Fatal("plain transport unexpectedly has an OAuthHandler")
	}
}

// TestOAuthStoreSharedAcrossInstances guards the process-wide store registry:
// two connections pointed at the same token file must share one mutex.
func TestOAuthStoreSharedAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp_tokens.json")
	first := oauthStoreFor(path)
	second := oauthStoreFor(path)
	if first != second {
		t.Fatal("oauthStoreFor returned distinct stores for one path")
	}
}

func TestOAuthTokenStoreRejectsEmptySave(t *testing.T) {
	store := &oauthTokenStore{path: filepath.Join(t.TempDir(), "mcp_tokens.json")}
	if err := store.save("remote", nil, nil); err == nil {
		t.Fatal("save accepted nil config and token")
	}
	if _, _, ok, err := store.load("remote"); err != nil || ok {
		t.Fatalf("empty store load = ok %v err %v", ok, err)
	}
}

func TestTokenUsable(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name  string
		token *oauth2.Token
		want  bool
	}{
		{"nil", nil, false},
		{"empty", &oauth2.Token{}, false},
		{"expired without refresh", &oauth2.Token{AccessToken: "a", Expiry: past}, false},
		{"expired with refresh", &oauth2.Token{AccessToken: "a", RefreshToken: "r", Expiry: past}, true},
		{"unexpired", &oauth2.Token{AccessToken: "a", Expiry: time.Now().Add(time.Hour)}, true},
		{"no expiry", &oauth2.Token{AccessToken: "a"}, true},
	}
	for _, tc := range cases {
		if got := tokenUsable(tc.token); got != tc.want {
			t.Errorf("%s: tokenUsable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The callback listener answers requests even with no authorization in flight
// (no accept-backlog socket leak) and serves repeated attempts: a failed or
// stale authorization can be retried, and a stale state cannot kill the live
// attempt.
func TestLoopbackAuthAnswersAndRetries(t *testing.T) {
	l, err := newLoopbackAuth("")
	if err != nil {
		t.Fatalf("newLoopbackAuth: %v", err)
	}
	defer l.close()

	get := func(u string) int {
		t.Helper()
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}

	if code := get(l.url); code != http.StatusGone {
		t.Fatalf("idle callback status = %d, want 410", code)
	}

	attempt := l.beginAttempt("state-a")
	if code := get(l.url + "?state=state-a&code=code-1"); code != http.StatusOK {
		t.Fatalf("first callback status = %d", code)
	}
	select {
	case res := <-attempt.result:
		if res.err != nil || res.code != "code-1" || res.state != "state-a" {
			t.Fatalf("first result = %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("first attempt got no result")
	}
	l.finishAttempt(attempt)

	// A later re-authorization (revoked token) must work on the same listener.
	retry := l.beginAttempt("state-b")
	if code := get(l.url + "?state=state-a&code=stale"); code != http.StatusBadRequest {
		t.Fatalf("stale state status = %d, want 400", code)
	}
	select {
	case res := <-retry.result:
		t.Fatalf("stale callback delivered %+v", res)
	default:
	}
	if code := get(l.url + "?state=state-b&code=code-2"); code != http.StatusOK {
		t.Fatalf("retry callback status = %d", code)
	}
	select {
	case res := <-retry.result:
		if res.err != nil || res.code != "code-2" {
			t.Fatalf("retry result = %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("retry got no result")
	}
	l.finishAttempt(retry)
}
