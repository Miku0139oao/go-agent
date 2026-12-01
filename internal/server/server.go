// Package server serves go-agent's optional read-only dashboard: recent
// sessions, cron run history, usage statistics and memory files on a small
// embedded web page.
//
// The dashboard never writes through the store. It is meant for loopback use;
// binding any other interface requires a bearer token (enforced here and by
// config validation).
package server

import (
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

// Options configures a Server.
type Options struct {
	// Store is the open state.db handle to read from.
	Store *store.Store
	// Home is the go-agent home directory; its memories/ directory is shown.
	Home string
	// Listen is the intended bind address, used only to enforce the
	// loopback/token rule. ListenAndServe takes the actual address.
	Listen string
	// Token, when non-empty, must be presented as "Authorization: Bearer
	// <token>" on every request.
	Token string
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Server renders the dashboard.
type Server struct {
	store *store.Store
	home  string
	token string
	tmpl  *template.Template
	mux   *http.ServeMux
	now   func() time.Time
}

// New builds a dashboard server. It fails when the listen address is not
// loopback and no token was supplied.
func New(opts Options) (*Server, error) {
	if opts.Store == nil {
		return nil, errors.New("server: store is required")
	}
	token := strings.TrimSpace(opts.Token)
	if strings.TrimSpace(opts.Listen) != "" && !config.IsLoopbackListen(opts.Listen) && token == "" {
		return nil, fmt.Errorf("server: listen address %q is not loopback; a bearer token is required", opts.Listen)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	tmpl, err := template.New("").Funcs(templateFuncs()).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("server: parse templates: %w", err)
	}
	s := &Server{
		store: opts.Store,
		home:  opts.Home,
		token: token,
		tmpl:  tmpl,
		now:   now,
	}
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /", s.handleOverview)
	s.mux.HandleFunc("GET /sessions", s.handleSessions)
	s.mux.HandleFunc("GET /sessions/view", s.handleSessionView)
	s.mux.HandleFunc("GET /cron", s.handleCron)
	s.mux.HandleFunc("GET /usage", s.handleUsage)
	s.mux.HandleFunc("GET /memory", s.handleMemory)
	return s, nil
}

// Mux exposes the route table so future local endpoints (for example inbound
// webhooks) can mount on the same server. Handlers added after New are still
// wrapped by Handler's auth and security headers.
func (s *Server) Mux() *http.ServeMux { return s.mux }

// Handler returns the dashboard handler with auth and security headers.
func (s *Server) Handler() http.Handler {
	return s.auth(s.security(s.mux))
}

// ListenAndServe serves until ctx is cancelled. The listen address must be
// loopback unless a token is configured.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("server: empty listen address")
	}
	if !config.IsLoopbackListen(addr) && s.token == "" {
		return fmt.Errorf("server: refusing to bind non-loopback address %q without a bearer token", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("server: listen %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("server: shutdown: %w", err)
		}
		<-errCh
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// security applies conservative headers; every page is self-contained.
func (s *Server) security(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// auth enforces the bearer token when one is configured.
func (s *Server) auth(next http.Handler) http.Handler {
	if s.token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, prefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(header, prefix)), []byte(s.token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="go-agent"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// page carries the fields shared by every page.
type page struct {
	Title  string
	Active string
	Home   string
	Now    time.Time
}

func (s *Server) newPage(title, active string) page {
	return page{Title: title, Active: active, Home: s.home, Now: s.now()}
}

// render executes a full-page template.
func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, "render: "+err.Error(), http.StatusInternalServerError)
	}
}

// renderErr reports a data-loading failure.
func (s *Server) renderErr(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

type overviewData struct {
	page
	Sessions   []*store.Session
	Jobs       []*store.CronJob
	UsageToday store.UsageTotals
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessions, err := s.store.ListSessions(ctx, 8, 0)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	jobs, err := s.store.ListCronJobs(ctx, false)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	usage, err := s.store.UsageTotalsSince(ctx, startOfDay(s.now()))
	if err != nil {
		s.renderErr(w, err)
		return
	}
	s.render(w, "overview.html", overviewData{
		page:       s.newPage("Overview", "overview"),
		Sessions:   sessions,
		Jobs:       jobs,
		UsageToday: usage,
	})
}

type sessionsData struct {
	page
	Sessions []*store.Session
	Limit    int
	Offset   int
	PrevOff  int
	NextOff  int
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	const limit = 50
	offset := intParam(r, "offset", 0)
	sessions, err := s.store.ListSessions(r.Context(), limit, offset)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	prev := offset - limit
	if prev < 0 {
		prev = 0
	}
	s.render(w, "sessions.html", sessionsData{
		page:     s.newPage("Sessions", "sessions"),
		Sessions: sessions,
		Limit:    limit,
		Offset:   offset,
		PrevOff:  prev,
		NextOff:  offset + limit,
	})
}

type sessionData struct {
	page
	Session  *store.Session
	Messages []*store.Message
	More     int
}

func (s *Server) handleSessionView(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		http.Error(w, "missing session id", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	sess, err := s.store.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.renderErr(w, err)
		return
	}
	messages, err := s.store.GetActiveMessages(ctx, id)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	more := 0
	const maxShown = 200
	if len(messages) > maxShown {
		more = len(messages) - maxShown
		messages = messages[len(messages)-maxShown:]
	}
	s.render(w, "session.html", sessionData{
		page:     s.newPage("Session", "sessions"),
		Session:  sess,
		Messages: messages,
		More:     more,
	})
}

type cronJobView struct {
	Job  *store.CronJob
	Runs []*store.CronRun
}

type cronData struct {
	page
	Jobs []cronJobView
}

func (s *Server) handleCron(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	jobs, err := s.store.ListCronJobs(ctx, false)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	views := make([]cronJobView, 0, len(jobs))
	for _, job := range jobs {
		runs, err := s.store.ListCronRuns(ctx, job.ID, 5)
		if err != nil {
			s.renderErr(w, err)
			return
		}
		views = append(views, cronJobView{Job: job, Runs: runs})
	}
	s.render(w, "cron.html", cronData{
		page: s.newPage("Cron", "cron"),
		Jobs: views,
	})
}

type usageData struct {
	page
	Today    store.UsageTotals
	Month    store.UsageTotals
	BySource []store.UsageTotals
	MonthKey string
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := s.now()
	today, err := s.store.UsageTotalsSince(ctx, startOfDay(now))
	if err != nil {
		s.renderErr(w, err)
		return
	}
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	month, err := s.store.UsageTotalsSince(ctx, monthStart)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	bySource, err := s.store.UsageTotalsBySourceSince(ctx, monthStart)
	if err != nil {
		s.renderErr(w, err)
		return
	}
	s.render(w, "usage.html", usageData{
		page:     s.newPage("Usage", "usage"),
		Today:    today,
		Month:    month,
		BySource: bySource,
		MonthKey: now.Format("2006-01"),
	})
}

type memoryFile struct {
	Name    string
	Size    int64
	ModTime time.Time
}

type memoryData struct {
	page
	Files    []memoryFile
	Selected string
	Content  string
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(s.home, "memories")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.renderErr(w, err)
		return
	}
	files := make([]memoryFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		files = append(files, memoryFile{Name: entry.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	data := memoryData{page: s.newPage("Memory", "memory"), Files: files}
	if name := strings.TrimSpace(r.URL.Query().Get("f")); name != "" {
		content, err := readMemoryFile(dir, name)
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "memory file not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data.Selected = name
		data.Content = content
	}
	s.render(w, "memory.html", data)
}

// readMemoryFile reads one regular file from the memories directory. Names
// containing path separators or leading dots are rejected so a crafted query
// can never escape the directory.
func readMemoryFile(dir, name string) (string, error) {
	if filepath.Base(name) != name || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid memory file name %q", name)
	}
	info, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("invalid memory file %q", name)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	const maxDisplay = 256 << 10
	if len(data) > maxDisplay {
		return string(data[:maxDisplay]) + "\n… (truncated; the file is larger than 256 KiB)", nil
	}
	return string(data), nil
}

// startOfDay is local midnight for t.
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// intParam parses a non-negative integer query parameter.
func intParam(r *http.Request, name string, def int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return def
	}
	return n
}

// templateFuncs are the helpers used by the page templates.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"ts": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"tsp": func(t *time.Time) string {
			if t == nil || t.IsZero() {
				return "—"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"num": formatNum,
		"usd": func(v float64) string { return fmt.Sprintf("$%.4f", v) },
		"pct": func(cacheRead, input int) string {
			denom := input + cacheRead
			if denom <= 0 {
				return "n/a"
			}
			return fmt.Sprintf("%.1f%%", float64(cacheRead)*100/float64(denom))
		},
		"statusClass": func(status string) string {
			switch status {
			case "ok":
				return "ok"
			case "error":
				return "error"
			case "retrying":
				return "warn"
			default:
				return "muted"
			}
		},
		"content": truncateContent,
		"size":    formatSize,
	}
}

// formatNum renders an integer with thousands separators.
func formatNum(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// formatSize renders bytes as B, KiB or MiB.
func formatSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// truncateContent bounds one message body for display.
func truncateContent(s string) string {
	const max = 4000
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + fmt.Sprintf("\n… (truncated; %d more characters)", len(runes)-max)
}
