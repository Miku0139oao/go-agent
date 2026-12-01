package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

// OAuthConfig is the resolved OAuth 2.1 configuration for one MCP server.
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	Scopes       []string
	// RedirectURL overrides the loopback callback URL. Empty means an
	// ephemeral 127.0.0.1 port with /callback.
	RedirectURL string
}

// storedOAuthToken is one server's persisted OAuth session. It carries the
// oauth2.Config fields needed to restore a TokenSource without repeating
// discovery or dynamic registration.
type storedOAuthToken struct {
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret,omitempty"`
	AuthURL      string    `json:"auth_url"`
	TokenURL     string    `json:"token_url"`
	RedirectURL  string    `json:"redirect_url,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expiry       time.Time `json:"expiry,omitempty"`
}

// oauthTokenStore persists tokens for every OAuth-enabled MCP server in one
// JSON file keyed by server name.
type oauthTokenStore struct {
	path string
	mu   sync.Mutex
}

var (
	oauthStoresMu sync.Mutex
	oauthStores   = map[string]*oauthTokenStore{}
)

// oauthStoreFor returns the process-wide store for path, so concurrent server
// connections never race on the same file.
func oauthStoreFor(path string) *oauthTokenStore {
	path = strings.TrimSpace(path)
	if path == "" {
		path = defaultMCPTokenFile()
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	oauthStoresMu.Lock()
	defer oauthStoresMu.Unlock()
	if store, ok := oauthStores[path]; ok {
		return store
	}
	store := &oauthTokenStore{path: path}
	oauthStores[path] = store
	return store
}

func defaultMCPTokenFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "mcp_tokens.json"
	}
	return filepath.Join(home, ".go-agent", "mcp_tokens.json")
}

// loadAll reads the token file. A missing or empty file is an empty store.
// The caller must hold s.mu.
func (s *oauthTokenStore) loadAll() (map[string]storedOAuthToken, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]storedOAuthToken{}, nil
		}
		return nil, fmt.Errorf("mcp oauth: read %s: %w", s.path, err)
	}
	tokens := map[string]storedOAuthToken{}
	if len(bytes.TrimSpace(data)) == 0 {
		return tokens, nil
	}
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, fmt.Errorf("mcp oauth: parse %s: %w", s.path, err)
	}
	return tokens, nil
}

// load restores one server's oauth2 config and token. ok is false when no
// usable session is stored.
func (s *oauthTokenStore) load(server string) (cfg *oauth2.Config, token *oauth2.Token, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.loadAll()
	if err != nil {
		return nil, nil, false, err
	}
	rec, found := all[server]
	if !found || rec.AccessToken == "" || rec.AuthURL == "" || rec.TokenURL == "" {
		return nil, nil, false, nil
	}
	cfg = &oauth2.Config{
		ClientID:     rec.ClientID,
		ClientSecret: rec.ClientSecret,
		RedirectURL:  rec.RedirectURL,
		Scopes:       rec.Scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:  rec.AuthURL,
			TokenURL: rec.TokenURL,
		},
	}
	token = &oauth2.Token{
		AccessToken:  rec.AccessToken,
		TokenType:    rec.TokenType,
		RefreshToken: rec.RefreshToken,
		Expiry:       rec.Expiry,
	}
	return cfg, token, true, nil
}

// save writes one server's session atomically with 0600 permissions.
func (s *oauthTokenStore) save(server string, cfg *oauth2.Config, token *oauth2.Token) error {
	if cfg == nil || token == nil {
		return errors.New("mcp oauth: nil config or token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.loadAll()
	if err != nil {
		return err
	}
	all[server] = storedOAuthToken{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		AuthURL:      cfg.Endpoint.AuthURL,
		TokenURL:     cfg.Endpoint.TokenURL,
		RedirectURL:  cfg.RedirectURL,
		Scopes:       cfg.Scopes,
		AccessToken:  token.AccessToken,
		TokenType:    token.TokenType,
		RefreshToken: token.RefreshToken,
		Expiry:       token.Expiry,
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("mcp oauth: encode tokens: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mcp oauth: create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".mcp_tokens-*")
	if err != nil {
		return fmt.Errorf("mcp oauth: create token file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("mcp oauth: chmod token file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("mcp oauth: write token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("mcp oauth: close token file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("mcp oauth: replace token file: %w", err)
	}
	cleanup = false
	return nil
}

// savingTokenSource persists a session whenever the access token changes.
type savingTokenSource struct {
	mu          sync.Mutex
	src         oauth2.TokenSource
	saver       func(*oauth2.Config, *oauth2.Token) error
	config      *oauth2.Config
	accessToken string
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, err := s.src.Token()
	if err != nil {
		return nil, err
	}
	if s.accessToken != token.AccessToken {
		s.accessToken = token.AccessToken
		_ = s.saver(s.config, token)
	}
	return token, nil
}

// newSavingTokenSource wraps src so refreshed tokens are written back to the
// store. initial is the token already on disk, if any.
func newSavingTokenSource(src oauth2.TokenSource, cfg *oauth2.Config, initial *oauth2.Token, saver func(*oauth2.Config, *oauth2.Token) error) oauth2.TokenSource {
	if src == nil {
		return nil
	}
	accessToken := ""
	if initial != nil {
		accessToken = initial.AccessToken
	}
	return &savingTokenSource{src: src, saver: saver, config: cfg, accessToken: accessToken}
}

// loopbackAuth serves OAuth callbacks on a loopback listener. The listener is
// bound once, because its port must appear in the redirect URL before the SDK
// handler is built. It always accepts connections: a callback that arrives
// outside an authorization attempt is answered and closed instead of
// lingering in the accept backlog, and a failed attempt can be retried on the
// same listener.
type loopbackAuth struct {
	url      string
	path     string
	listener net.Listener
	server   *http.Server

	mu      sync.Mutex
	pending *authAttempt
}

// authAttempt is one interactive authorization in flight.
type authAttempt struct {
	wantState string
	result    chan authResult
}

// deliver hands the first result of an attempt to the waiting authorize call;
// duplicate callbacks after the first are ignored.
func (a *authAttempt) deliver(res authResult) {
	select {
	case a.result <- res:
	default:
	}
}

type authResult struct {
	code  string
	state string
	iss   string
	err   error
}

// newLoopbackAuth binds the callback listener and starts serving it. An empty
// redirectURL selects an ephemeral 127.0.0.1 port; a custom URL must point at
// a loopback interface.
func newLoopbackAuth(redirectURL string) (*loopbackAuth, error) {
	redirectURL = strings.TrimSpace(redirectURL)
	host := "127.0.0.1:0"
	path := "/callback"
	if redirectURL != "" {
		u, err := url.Parse(redirectURL)
		if err != nil {
			return nil, fmt.Errorf("mcp oauth: invalid redirect_url: %w", err)
		}
		if u.Scheme != "http" {
			return nil, fmt.Errorf("mcp oauth: redirect_url must use http on a loopback address")
		}
		if !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("mcp oauth: redirect_url host %q is not loopback", u.Hostname())
		}
		host = u.Host
		path = u.Path
		if path == "" {
			path = "/callback"
		}
	}
	listener, err := net.Listen("tcp", host)
	if err != nil {
		return nil, fmt.Errorf("mcp oauth: listen for callback: %w", err)
	}
	l := &loopbackAuth{
		url:      "http://" + listener.Addr().String() + path,
		path:     path,
		listener: listener,
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, l.handleCallback)
	l.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = l.server.Serve(listener) }()
	return l, nil
}

// beginAttempt makes a fresh attempt the live one; a callback still queued for
// a previous attempt is rejected by its state.
func (l *loopbackAuth) beginAttempt(wantState string) *authAttempt {
	attempt := &authAttempt{wantState: wantState, result: make(chan authResult, 1)}
	l.mu.Lock()
	l.pending = attempt
	l.mu.Unlock()
	return attempt
}

// finishAttempt clears the live attempt if it is still ours.
func (l *loopbackAuth) finishAttempt(attempt *authAttempt) {
	l.mu.Lock()
	if l.pending == attempt {
		l.pending = nil
	}
	l.mu.Unlock()
}

// handleCallback answers every request on the callback path. With no attempt
// in flight it replies 410 so the connection is closed immediately; a stale
// callback whose state does not match the live attempt is ignored rather than
// allowed to kill it; and only the first valid callback of an attempt is
// delivered.
func (l *loopbackAuth) handleCallback(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	attempt := l.pending
	l.mu.Unlock()
	if attempt == nil {
		http.Error(w, "no authorization in progress", http.StatusGone)
		return
	}
	query := r.URL.Query()
	if attempt.wantState != "" && query.Get("state") != attempt.wantState {
		http.Error(w, "state mismatch", http.StatusBadRequest)
		return
	}
	if errText := query.Get("error"); errText != "" {
		detail := query.Get("error_description")
		if detail != "" {
			errText += ": " + detail
		}
		http.Error(w, "authorization failed", http.StatusBadRequest)
		attempt.deliver(authResult{err: errors.New("mcp oauth: " + errText)})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<!doctype html><title>go-agent</title><p>Authorization complete. You can close this window.</p>"))
	attempt.deliver(authResult{
		code:  query.Get("code"),
		state: query.Get("state"),
		iss:   query.Get("iss"),
	})
}

func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// authorize is the auth.AuthorizationCodeFetcher: it prints the URL, opens a
// browser best-effort, and waits for the redirect to the loopback listener.
// Every call starts a fresh attempt, so a failed authorization can be retried.
func (l *loopbackAuth) authorize(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
	wantState := ""
	if u, err := url.Parse(args.URL); err == nil {
		wantState = u.Query().Get("state")
	}
	fmt.Fprintf(os.Stderr, "\nMCP server requires authorization.\nOpen this URL in your browser:\n\n  %s\n\n", args.URL)
	go openBrowser(args.URL)

	attempt := l.beginAttempt(wantState)
	defer l.finishAttempt(attempt)

	select {
	case res := <-attempt.result:
		if res.err != nil {
			return nil, res.err
		}
		if res.code == "" {
			return nil, errors.New("mcp oauth: callback carried no authorization code")
		}
		return &auth.AuthorizationResult{Code: res.code, State: res.state, Iss: res.iss}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *loopbackAuth) close() {
	if l.server != nil {
		_ = l.server.Close()
	}
	if l.listener != nil {
		_ = l.listener.Close()
	}
}

// openBrowser asks the OS to open url. Failure is silent: the URL is also
// printed to stderr.
func openBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	_ = cmd.Start()
}

// tokenUsable reports whether a stored token can be used or refreshed. An
// expired token with no refresh token makes oauth2's token source fail
// forever, so such a session must fall through to a fresh interactive
// authorization instead of wedging every request.
func tokenUsable(token *oauth2.Token) bool {
	if token == nil || strings.TrimSpace(token.AccessToken) == "" {
		return false
	}
	return token.Valid() || strings.TrimSpace(token.RefreshToken) != ""
}

// newOAuthHandler builds the authorization-code handler for one server,
// restoring any stored session and persisting new or refreshed tokens.
func newOAuthHandler(server string, cfg ServerConfig) (auth.OAuthHandler, error) {
	if cfg.OAuth == nil {
		return nil, errors.New("mcp oauth: missing oauth configuration")
	}
	loopback, err := newLoopbackAuth(cfg.OAuth.RedirectURL)
	if err != nil {
		return nil, err
	}
	store := oauthStoreFor(cfg.TokenFile)

	loadedCfg, loadedToken, restored, err := store.load(server)
	if err != nil {
		loopback.close()
		return nil, err
	}
	var initial oauth2.TokenSource
	if restored && tokenUsable(loadedToken) {
		initial = newSavingTokenSource(
			loadedCfg.TokenSource(context.Background(), loadedToken),
			loadedCfg, loadedToken,
			func(c *oauth2.Config, t *oauth2.Token) error { return store.save(server, c, t) },
		)
	}

	handlerCfg := &auth.AuthorizationCodeHandlerConfig{
		RedirectURL:              loopback.url,
		AuthorizationCodeFetcher: loopback.authorize,
		RequestRefreshToken:      true,
		InitialTokenSource:       initial,
		NewTokenSource: func(ctx context.Context, oauthCfg *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			if err := store.save(server, oauthCfg, token); err != nil {
				return nil, err
			}
			return newSavingTokenSource(
				oauthCfg.TokenSource(ctx, token),
				oauthCfg, token,
				func(c *oauth2.Config, t *oauth2.Token) error { return store.save(server, c, t) },
			), nil
		},
	}
	if len(cfg.OAuth.Scopes) > 0 {
		scopes := append([]string(nil), cfg.OAuth.Scopes...)
		handlerCfg.ScopeFilter = func([]string) []string { return scopes }
	}
	if clientID := strings.TrimSpace(cfg.OAuth.ClientID); clientID != "" {
		creds := &oauthex.ClientCredentials{ClientID: clientID}
		if cfg.OAuth.ClientSecret != "" {
			creds.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: cfg.OAuth.ClientSecret}
		}
		handlerCfg.PreregisteredClient = creds
	} else {
		handlerCfg.DynamicClientRegistrationConfig = &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName:              "go-agent",
				RedirectURIs:            []string{loopback.url},
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				TokenEndpointAuthMethod: "none",
			},
		}
	}

	handler, err := auth.NewAuthorizationCodeHandler(handlerCfg)
	if err != nil {
		loopback.close()
		return nil, fmt.Errorf("mcp oauth: %w", err)
	}
	return handler, nil
}
