package auth

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// loginCallbackWait bounds how long a loopback login waits for the browser
// callback before giving up.
const loginCallbackWait = 10 * time.Minute

// LoginOptions controls terminal and browser interaction during a login.
type LoginOptions struct {
	In          io.Reader
	Out         io.Writer
	Err         io.Writer
	OpenBrowser func(string)
	HTTPClient  *http.Client
}

func (o *LoginOptions) fill() {
	if o.In == nil {
		o.In = os.Stdin
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Err == nil {
		o.Err = o.Out
	}
	if o.OpenBrowser == nil {
		o.OpenBrowser = openBrowser
	}
}

// Login runs the provider's OAuth flow, stores the resulting credential under
// <home>/auth/<provider>.json, and returns it.
func Login(ctx context.Context, store *Store, provider string, opts LoginOptions) (*Credential, error) {
	if store == nil {
		return nil, errNilStore
	}
	desc, ok := Lookup(provider)
	if !ok {
		return nil, unknownProviderError(provider)
	}
	opts.fill()
	if opts.HTTPClient != nil {
		store.SetHTTPClient(opts.HTTPClient)
	}
	switch desc.Name {
	case ProviderClaude:
		return loginClaude(ctx, store, desc, opts)
	case ProviderCodex:
		return loginCodex(ctx, store, desc, opts)
	case ProviderGemini, ProviderAntigravity:
		return loginGoogle(ctx, store, desc, opts)
	default:
		return nil, fmt.Errorf("auth: login for %q is not implemented yet", desc.Name)
	}
}

// --- PKCE and random helpers ----------------------------------------------

func randomBase64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("auth: random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("auth: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func codeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// newUUID returns a random RFC 4122 version 4 UUID, or "" if randomness fails.
func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// --- terminal helpers ------------------------------------------------------

// promptLine writes prompt and reads one non-empty trimmed line.
func promptLine(out io.Writer, in io.Reader, prompt string) (string, error) {
	if prompt != "" {
		fmt.Fprint(out, prompt)
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("auth: read input: %w", err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("auth: no input provided")
	}
	return line, nil
}

// parseCodeInput extracts a code and optional state from pasted input that may
// be a bare code, code#state (Claude's callback page), or a full redirect URL
// (Codex's loopback callback).
func parseCodeInput(input string) (code, state string) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", ""
	}
	lower := strings.ToLower(input)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		if u, err := url.Parse(input); err == nil {
			q := u.Query()
			return strings.TrimSpace(q.Get("code")), strings.TrimSpace(q.Get("state"))
		}
	}
	if i := strings.IndexByte(input, '#'); i >= 0 {
		return strings.TrimSpace(input[:i]), strings.TrimSpace(input[i+1:])
	}
	return input, ""
}

// openBrowser launches the system browser without a shell.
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

// --- loopback callback server ---------------------------------------------

type callbackResult struct {
	code  string
	state string
	err   error
}

type loopbackServer struct {
	listener net.Listener
	url      string
	path     string
	result   chan callbackResult
}

// newLoopbackServer binds the redirect URI's loopback port. Only 127.0.0.1 is
// bound; the public host name in the URL is what the browser visits.
func newLoopbackServer(redirect string) (*loopbackServer, error) {
	u, err := url.Parse(redirect)
	if err != nil {
		return nil, fmt.Errorf("auth: parse redirect %q: %w", redirect, err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("auth: redirect %q is not an http URL", redirect)
	}
	host := u.Hostname()
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("auth: redirect host %q is not loopback", host)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return nil, fmt.Errorf("auth: listen on 127.0.0.1:%s: %w", port, err)
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	return &loopbackServer{
		listener: listener,
		url:      "http://localhost:" + port + path,
		path:     path,
		result:   make(chan callbackResult, 1),
	}, nil
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

func (l *loopbackServer) close() { _ = l.listener.Close() }

func (l *loopbackServer) deliver(res callbackResult) {
	select {
	case l.result <- res:
	default:
	}
}

// wait serves the callback until the browser returns, ctx ends, or timeout
// elapses.
func (l *loopbackServer) wait(ctx context.Context, wantState string, timeout time.Duration) (callbackResult, error) {
	mux := http.NewServeMux()
	mux.HandleFunc(l.path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotState := strings.TrimSpace(q.Get("state"))
		// Reject unsolicited callbacks before acting on anything they carry;
		// otherwise any local process could abort a pending login.
		if wantState != "" && subtle.ConstantTimeCompare([]byte(gotState), []byte(wantState)) != 1 {
			http.Error(w, "State mismatch. You can close this window.", http.StatusBadRequest)
			return
		}
		if e := strings.TrimSpace(q.Get("error")); e != "" {
			desc := strings.TrimSpace(q.Get("error_description"))
			l.deliver(callbackResult{err: fmt.Errorf("auth: provider returned %s %s", e, desc)})
			http.Error(w, "Authorization failed. You can close this window.", http.StatusBadRequest)
			return
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			l.deliver(callbackResult{err: errors.New("auth: callback carried no authorization code")})
			http.Error(w, "Missing authorization code. You can close this window.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "Authorization received. You can close this window and return to go-agent.")
		l.deliver(callbackResult{code: code, state: gotState})
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	defer server.Close()
	go func() {
		if err := server.Serve(l.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			l.deliver(callbackResult{err: fmt.Errorf("auth: callback server: %w", err)})
		}
	}()

	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	select {
	case res := <-l.result:
		// Drain the in-flight callback response before tearing the listener
		// down; an immediate Close can truncate the confirmation page and
		// surface as EOF on the client.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = server.Shutdown(shutdownCtx)
		cancel()
		return res, nil
	case <-waitCtx.Done():
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return callbackResult{}, errors.New("auth: timed out waiting for the browser callback; rerun `go-agent login` if the window was closed")
		}
		return callbackResult{}, waitCtx.Err()
	}
}
