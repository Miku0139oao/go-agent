package mcpserve

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// The web UI surface is an API port only: the page itself (chat + playground)
// is owned by the integrating site and served from its own origin, which
// reverse-proxies /api/* to this server. Keeping the assets out of this
// repository lets the site's UI ship on its own schedule while this service
// stays a plain JSON/SSE backend.
const (
	// WebUIClient is the synthetic client every browser visitor is attributed
	// to. MCP callers authenticate under their configured client names, so the
	// two surfaces never share quota, memory or rate state.
	WebUIClient = "webui"
	// webGuestCookie stores the per-browser visitor id for anonymous visitors.
	// It is set on the API responses; the integrating site's origin receives it
	// through its proxy.
	webGuestCookie = "go_agent_web"
	// webAnonymousPrefix and webMemberPrefix keep the two identity kinds
	// distinct in the guest id even if a cookie value and a hashed member id
	// ever collided.
	webAnonymousPrefix = "a_"
	webMemberPrefix    = "u_"
	// webAuthCacheLimit bounds the in-memory cookie-check cache.
	webAuthCacheLimit = 4096
	// webCheckTimeout bounds one session-check request to the site.
	webCheckTimeout = 5 * time.Second
	// webRequestBodyLimit bounds /api/tool bodies.
	webRequestBodyLimit = 64 << 10
	// webAskBodyLimit bounds /api/ask bodies. Images travel as base64, so the
	// cap covers two 5 MiB images plus their encoding overhead and the text.
	webAskBodyLimit = 16 << 20
	// webMaxImages and webMaxImageBytes bound one ask's uploads, measured
	// after base64 decoding. Two images at the per-image cap are 10 MiB total,
	// so the per-image cap is also the combined budget.
	webMaxImages     = 2
	webMaxImageBytes = 5 << 20
	// webImagesPerTurn caps tool-result images forwarded to the chat page, so
	// one turn cannot flood the SSE stream with binary payloads.
	webImagesPerTurn = 4
	// webImageBytes caps one forwarded image (the MCP layer keeps files at or
	// under 5 MiB before writing them).
	webImageBytes = 5 << 20
	// webAskParseConcurrency bounds how many /api/ask bodies are read and
	// base64-decoded at once. The per-visitor rate, concurrency and quota gates
	// live inside runGuestTurn and cannot protect this step: anonymous visitors
	// mint their own go_agent_web cookie, so rotating it bypasses any
	// cookie-keyed gate. Body parsing is therefore bounded globally, before the
	// turn's own policy runs. Only bodies that declare more than
	// webAskSmallBody bytes take a slot: ordinary text asks skip the queue so
	// a handful of stalled uploads can never crowd them out.
	webAskParseConcurrency = 4
	// webAskSmallBody is the largest declared body (Content-Length) that is
	// parsed without a slot. A 4000-rune message plus conversation metadata is
	// far below this; an undeclared (chunked) body is treated as large.
	webAskSmallBody = 64 << 10
	// webAskParseWait bounds how long a large body queues for a parse slot.
	// Uploads that cannot start within this window fail fast so connections do
	// not pile up behind a flood.
	webAskParseWait = 10 * time.Second
	// webAskReadTimeout and webAskReadIdle govern slot-holding uploads. The
	// server's 30 s default (ReadTimeout) covers 16 MiB only at ~4-5 Mbps, so
	// these requests extend their own deadline instead of weakening the default
	// for every endpoint. The deadline is pushed forward on every read that
	// makes progress, but never past the absolute cap, so a stalled client
	// frees its parse slot within webAskReadIdle while a slow but progressing
	// upload can still reach the full 16 MiB. Values live in the vars below so
	// tests can shrink the windows.
	// webToolOutputLimit caps one playground tool result shown to the page.
	webToolOutputLimit = 256 << 10
	// webTokenCacheSkew stops using a cached per-user credential this long
	// before it expires, so a request never starts with a token that dies
	// mid-turn.
	webTokenCacheSkew = 30 * time.Second
	// webMaxTokenCache caps how long a token-bearing identity is reused even if
	// the site reports a longer expiry.
	webMaxTokenCache = 15 * time.Minute
	// webSessionPlanField and webSessionQuotaField are the session-check
	// response fields from the admin-console contract (7.2): the plan label
	// and the per-user daily chat quota (0 = service default, negative =
	// unlimited). Both are optional.
	webSessionPlanField  = "plan"
	webSessionQuotaField = "chat_daily_quota"
	// webCheckConcurrency bounds outbound session checks across all visitors.
	// Without it, unauthenticated traffic is amplified 1:1 into requests to the
	// site's rate-limited check endpoint.
	webCheckConcurrency = 8
	// webNegativeCacheTTL briefly remembers a definitive "not signed in" answer
	// so repeated bad cookies do not re-run the outbound check. Transport
	// failures are never cached: they must clear as soon as the site recovers.
	webNegativeCacheTTL = 15 * time.Second
	// webCheckClient keys the pre-identity rate limiter. It is deliberately
	// distinct from WebUIClient so the anti-amplification gate and the
	// per-visitor limiter do not consume each other's budget.
	webCheckClient = "webui-check"
)

// webAskReadTimeout and webAskReadIdle are the upload windows described in
// the const block above; vars so tests can shrink them.
var (
	webAskReadTimeout = 3 * time.Minute
	webAskReadIdle    = 20 * time.Second
)

// webSession is the visitor identity resolved for one request.
type webSession struct {
	// Guest keys quota and memory: "u_<hash>" for members, "a_<cookie>" for
	// anonymous visitors.
	Guest    string
	LoggedIn bool
	// Name is the display name from the session check; never persisted.
	Name string
	// Role is the account role from the session check ("admin"/"user"),
	// checked by the admin debug endpoint. Never persisted or returned.
	Role string
	// UserID is the site's raw user id from the session check, used only to
	// attribute feedback forwarded to the site's internal sink. Never
	// persisted, logged, or returned to the browser.
	UserID string
	// Plan is the site's plan label from the session check ("free"/"pro"). It
	// gates limits.pro_concurrency for signed-in members (matched
	// case-insensitively against "pro") and is passed through to the page.
	Plan string
	// ChatDailyQuota overrides the member daily quota: 0 keeps the
	// configured default, a positive value is the site's daily cap, and a
	// negative value means unlimited. Anonymous visitors are unaffected.
	ChatDailyQuota int
	// MCPToken is the short-lived per-user MCP credential from the session
	// check. It is held in the in-memory identity cache until shortly before
	// its expiry — never persisted, logged, or returned to the browser.
	MCPToken string
}

func (s *Server) mountWebUI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/meta", s.handleWebMeta)
	mux.HandleFunc("POST /api/ask", s.handleWebAsk)
	mux.HandleFunc("GET /api/ask/{id}/stream", s.handleWebAskStream)
	mux.HandleFunc("POST /api/ask/{id}/cancel", s.handleWebAskCancel)
	mux.HandleFunc("GET /api/tools", s.handleWebTools)
	mux.HandleFunc("POST /api/tool", s.handleWebTool)
	mux.HandleFunc("GET /api/conversations", s.handleWebConversations)
	mux.HandleFunc("GET /api/conversations/{id}", s.handleWebConversation)
	mux.HandleFunc("PATCH /api/conversations/{id}", s.handleWebConversationUpdate)
	mux.HandleFunc("DELETE /api/conversations/{id}", s.handleWebConversationDelete)
	mux.HandleFunc("POST /api/conversations/{id}/rewind", s.handleWebConversationRewind)
	mux.HandleFunc("POST /api/feedback", s.handleWebFeedback)
	mux.HandleFunc("POST "+WebAdminAskPath, s.handleWebAdminAsk)
}

// webRequestIP resolves the visitor address the trusted front proxy reported.
// Proxy headers are trusted only when the connection itself arrives over
// loopback: the API listens on loopback behind the site's reverse proxy, which
// rewrites X-Forwarded-For with the address it resolved. Among the header's
// entries the rightmost valid address wins — the one the nearest proxy
// appended — so a client-prepended value cannot impersonate another address.
// Addresses are normalized so a visitor cannot rotate quota identities
// (IPv4-mapped forms collapse to IPv4; IPv6 is truncated to its /64).
func (s *Server) webRequestIP(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimSpace(host)
	if raw := net.ParseIP(host); raw != nil && !raw.IsLoopback() {
		// A direct (non-proxy) connection: its own address is authoritative;
		// any header it sent is ignored.
		return normalizeWebIP(host)
	}
	header := s.deps.WebUI.ClientIPHeader
	if header == "" {
		header = DefaultWebUIClientIPHeader
	}
	return webHeaderIP(r.Header.Values(header))
}

// webHeaderIP returns the rightmost valid address in a proxy header's values.
func webHeaderIP(values []string) (string, bool) {
	if len(values) == 0 {
		return "", false
	}
	parts := strings.Split(strings.Join(values, ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		if ip, ok := normalizeWebIP(strings.TrimSpace(parts[i])); ok {
			return ip, true
		}
	}
	return "", false
}

// normalizeWebIP canonicalizes an address for quota keys: IPv4 (including
// IPv4-mapped IPv6) as-is, IPv6 truncated to the /64 its subscriber shares.
func normalizeWebIP(v string) (string, bool) {
	ip := net.ParseIP(strings.TrimSpace(v))
	if ip == nil {
		return "", false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String(), true
	}
	return ip.Mask(net.CIDRMask(64, 128)).String(), true
}

const (
	webIPClientAnonymous = "webui-ip-anon"
	webIPClientMember    = "webui-ip-member"
)

// webIPQuotaKey hashes a client address for quota accounting: the store needs
// a stable per-address key without accumulating raw addresses.
func webIPQuotaKey(ip string) string {
	sum := sha256.Sum256([]byte("webui-ip:" + ip))
	return hex.EncodeToString(sum[:16])
}

// webIPIdentity resolves the per-address quota identity for one request. A
// limit <= 0 means the cap is disabled. An unresolvable address returns an
// empty identity: the per-address gates fail open (a single shared bucket
// would lock the whole site) but the condition is logged, throttled.
func (s *Server) webIPIdentity(r *http.Request, loggedIn bool) (client, key string, limit int) {
	client, limit = webIPClientAnonymous, s.deps.WebUI.AnonymousPerIPPerDay
	if loggedIn {
		client, limit = webIPClientMember, s.deps.WebUI.MemberPerIPPerDay
	}
	if limit <= 0 {
		return "", "", 0
	}
	ip, ok := s.webRequestIP(r)
	if !ok {
		s.noteWebIPUnknown(r)
		return "", "", 0
	}
	return client, webIPQuotaKey(ip), limit
}

// noteWebIPUnknown logs an unresolvable client address at most once a minute:
// it means the front proxy did not send the configured header, which silently
// disables the per-address gates and must be visible without flooding the log.
func (s *Server) noteWebIPUnknown(r *http.Request) {
	now := s.now().Unix()
	last := s.ipUnknownLog.Load()
	if now-last < 60 || !s.ipUnknownLog.CompareAndSwap(last, now) {
		return
	}
	header := s.deps.WebUI.ClientIPHeader
	if header == "" {
		header = DefaultWebUIClientIPHeader
	}
	s.logger.Printf("webui: client address unknown (header %q missing; remote %s); per-address gates skipped", header, r.RemoteAddr)
}

// reserveWebIPQuotaKey charges one request against a per-address daily cap.
// The cap is keyed by the address only, so clearing the anonymous cookie or
// minting fresh accounts cannot reset it.
func (s *Server) reserveWebIPQuotaKey(ctx context.Context, client, key, day string, limit int) *errorPayload {
	if client == "" || key == "" || limit <= 0 {
		return nil
	}
	resv, err := s.deps.Store.ReserveMCPQuota(ctx, client, key, day, limit, 0)
	if err != nil {
		s.logger.Printf("webui: ip quota reserve failed: %v", err)
		return &errorPayload{Code: "internal", Message: "the assistant is temporarily unavailable"}
	}
	if !resv.Allowed {
		short := key
		if len(short) > 12 {
			short = short[:12]
		}
		s.logger.Printf("webui: ip quota exceeded client=%s ipkey=%s", client, short)
		return &errorPayload{Code: "quota_exceeded", Message: "this address has reached today's question limit"}
	}
	return nil
}

// webStatusLabel maps a tool call to a fixed, user-safe progress label. The
// page renders it next to the spinner while the turn runs; unknown tools get
// a generic label so tool names, arguments and results never reach the
// browser.
func webStatusLabel(name string) string {
	switch {
	case strings.Contains(name, "tos_checkup"):
		return "正在查詢背包資料…"
	case strings.Contains(name, "tos_search"):
		return "正在查詢卡牌與攻略…"
	case strings.Contains(name, "tos_get_card"):
		return "正在查閱卡片資料…"
	case strings.Contains(name, "tos_get_skill"):
		return "正在查閱技能資料…"
	case strings.Contains(name, "tos_get_stage"), strings.Contains(name, "tos_list_stages"):
		return "正在查閱關卡資料…"
	case strings.Contains(name, "tos_enemy_skills"):
		return "正在查詢敵人技能…"
	case strings.Contains(name, "tos_counters"):
		return "正在尋找解盾方法…"
	case strings.Contains(name, "tos_find_cards_by_tag"):
		return "正在篩選卡片…"
	case strings.Contains(name, "tos_extreme_rank"):
		return "正在查詢排行榜…"
	case strings.Contains(name, "tos_forum_search"), strings.Contains(name, "tos_forum_get"):
		return "正在查閱論壇心得…"
	case strings.Contains(name, "tos_team_skill"):
		return "正在查詢隊伍技…"
	case strings.Contains(name, "tos_terms"):
		return "正在查詢名詞…"
	case strings.Contains(name, "tos_recall"):
		return "正在回想先前對話…"
	default:
		return "正在查資料…"
	}
}

// setWebHeaders applies the API's security policy. Responses carry only JSON
// or SSE, never executable page content, and keep no credentials in caches.
func setWebHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func webOriginAllowed(w http.ResponseWriter, r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !sameWebHost(u.Host, r) {
			writeJSONError(w, http.StatusForbidden, errorPayload{Code: "forbidden_origin", Message: "cross-origin requests are not allowed"})
			return false
		}
	}
	return true
}

// webPostAllowed rejects requests a browser could be tricked into making with
// the visitor's cookies. The site's session cookie is shared across subdomains
// (SameSite treats those as same-site), so a forged POST from a sibling origin
// would otherwise reach these handlers. A JSON content type cannot be produced
// by an HTML form and is not a CORS-simple request, so requiring it blocks
// form-based CSRF; a present Origin must also match the request's own host.
func webPostAllowed(w http.ResponseWriter, r *http.Request) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, errorPayload{Code: "unsupported_media_type", Message: "requests must use Content-Type: application/json"})
		return false
	}
	return webOriginAllowed(w, r)
}

// sameWebHost compares an Origin host with the Host this request reached us
// under. The front proxy forwards the original Host, so no header fallback is
// needed — and honouring X-Forwarded-Host would let a forged request name its
// own origin.
func sameWebHost(originHost string, r *http.Request) bool {
	return strings.EqualFold(originHost, r.Host)
}

// ensureWebGuest returns the browser's anonymous visitor id, minting and
// setting the cookie when absent or malformed.
func (s *Server) ensureWebGuest(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(webGuestCookie); err == nil && ValidGuestID(c.Value) {
		return c.Value
	}
	value := newWebGuestID()
	http.SetCookie(w, &http.Cookie{
		Name:     webGuestCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   365 * 24 * 3600,
	})
	return value
}

func newWebGuestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "web_" + hex.EncodeToString([]byte(time.Now().UTC().Format("20060102150405.000000000")))
	}
	return hex.EncodeToString(b[:])
}

// identifyWeb resolves the signed-in member, if any, by forwarding the
// visitor's cookies to the site's session-check endpoint. It never writes a
// response; the zero session means anonymous. A non-nil error means the check
// endpoint itself failed (transport), which callers must not treat as
// "signed out": silently downgrading a member would split their quota and
// memory and could hand them service-token tools.
func (s *Server) identifyWeb(r *http.Request) (webSession, error) {
	auth := s.deps.WebUI.Auth
	if auth.CheckURL == "" || len(r.Cookies()) == 0 {
		return webSession{}, nil
	}
	cookieHeader := selectedCookieHeader(r, auth.Cookies)
	if cookieHeader == "" {
		return webSession{}, nil
	}
	cacheKey := hashID(cookieHeader)
	if e, ok := s.webAuthCached(cacheKey); ok {
		if e.denied {
			return webSession{}, nil
		}
		return webSession{Guest: webMemberPrefix + hashID(e.id), LoggedIn: true, Name: e.name, Role: e.role, UserID: e.id, Plan: e.plan, ChatDailyQuota: e.chatDailyQuota, MCPToken: e.token}, nil
	}
	// Bound outbound checks globally: a flood of invalid or rotated session
	// cookies must not turn this API into an unbounded amplifier for the site's
	// rate-limited check endpoint. Saturation fails closed (auth unavailable),
	// never with a silent anonymous downgrade.
	if !s.acquireWebCheck() {
		return webSession{}, errors.New("webui: too many concurrent session checks")
	}
	defer s.releaseWebCheck()
	ctx, cancel := context.WithTimeout(r.Context(), webCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, auth.CheckURL, nil)
	if err != nil {
		return webSession{}, fmt.Errorf("webui: build check request: %w", err)
	}
	req.Header.Set("Cookie", cookieHeader)
	req.Header.Set("Accept", "application/json")
	// Tell the integrating site the visitor's real address. The check request
	// leaves this process over loopback, so without it the account center would
	// log this machine as the source of every member request. Only an address
	// webRequestIP validated is sent: one normalized value, never a
	// client-supplied chain.
	if ip, ok := s.webRequestIP(r); ok {
		req.Header.Set("X-Forwarded-For", ip)
	}
	// Do not follow redirects: a redirect to a login page is a normal "not
	// signed in" (the integrating site is asked to answer 401 JSON instead).
	client := &http.Client{
		Timeout: webCheckTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return webSession{}, fmt.Errorf("webui: session check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		s.webAuthDeny(cacheKey)
		return webSession{}, nil
	}
	var body map[string]any
	dec := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		s.webAuthDeny(cacheKey)
		return webSession{}, nil
	}
	id := jsonFieldString(body, auth.UserIDField)
	if id == "" {
		s.webAuthDeny(cacheKey)
		return webSession{}, nil
	}
	token := ""
	if auth.MCPTokenField != "" {
		token = jsonFieldString(body, auth.MCPTokenField)
		if token == "" {
			// The site promised a per-user credential and did not send one;
			// treating this as signed in would run the turn (and the
			// playground) on service-token tools, breaking per-user quota
			// accounting upstream. Fail closed to anonymous instead.
			s.logger.Printf("webui: session check returned no %s; treating the visitor as anonymous", auth.MCPTokenField)
			s.webAuthDeny(cacheKey)
			return webSession{}, nil
		}
	}
	name := ""
	if auth.NameField != "" {
		name = jsonFieldString(body, auth.NameField)
	}
	roleField := strings.TrimSpace(auth.RoleField)
	if roleField == "" {
		roleField = "role"
	}
	role := strings.ToLower(jsonFieldString(body, roleField))
	// The admin-console contract extends the session response with the plan
	// label and the per-user daily chat quota (0 = use this service's default,
	// negative = unlimited). Both are optional: sites that do not send them
	// keep the configured defaults.
	plan := jsonFieldString(body, webSessionPlanField)
	quota := 0
	// Accept the quota as a number or a string, like the other site-provided
	// fields: a string encoding must not silently disable the override.
	if raw := jsonFieldString(body, webSessionQuotaField); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= -1 && v <= 1<<20 {
			quota = v
		}
	}
	// Token-bearing checks are cached until the credential's expiry: the site's
	// session endpoint is rate-limited per IP, and its short-lived token stays
	// valid for its whole window (logout/disable revoke it upstream on every
	// MCP call). Without an expiry field, cache_seconds applies.
	var expiry time.Time
	if auth.ExpiryField != "" {
		if raw := jsonFieldString(body, auth.ExpiryField); raw != "" {
			if t, err := time.Parse(time.RFC3339, raw); err == nil {
				expiry = t
			}
		}
	}
	s.webAuthCacheStore(cacheKey, webAuthEntry{id: id, name: name, role: role, plan: plan, chatDailyQuota: quota, token: token}, s.webAuthTTL(auth, token, expiry))
	return webSession{Guest: webMemberPrefix + hashID(id), LoggedIn: true, Name: name, Role: role, UserID: id, Plan: plan, ChatDailyQuota: quota, MCPToken: token}, nil
}

// webAuthTTL decides how long one successful check is reused. Identity-only
// checks use the configured cache lifetime; token-bearing checks use the
// token's remaining lifetime (bounded by webMaxTokenCache), falling back to
// the configured lifetime when the site reports no expiry. A non-positive
// result means "do not cache".
func (s *Server) webAuthTTL(auth WebUIAuthSettings, token string, expiry time.Time) time.Duration {
	if token == "" || expiry.IsZero() {
		if auth.Cache < 0 {
			return 0
		}
		return auth.Cache
	}
	ttl := expiry.Sub(s.now()) - webTokenCacheSkew
	if ttl <= 0 {
		return 0
	}
	if ttl > webMaxTokenCache {
		ttl = webMaxTokenCache
	}
	return ttl
}

type webAuthEntry struct {
	id, name string
	role     string
	token    string
	// plan and chatDailyQuota carry the site's per-user quota contract
	// through the identity cache so cached turns see the same limits.
	plan           string
	chatDailyQuota int
	exp            time.Time
	// denied marks a cached "not signed in" outcome; id/token are empty.
	denied bool
}

func (s *Server) webAuthCached(key string) (webAuthEntry, bool) {
	s.webAuthMu.Lock()
	defer s.webAuthMu.Unlock()
	e, ok := s.webAuth[key]
	if !ok {
		return webAuthEntry{}, false
	}
	if s.now().After(e.exp) {
		delete(s.webAuth, key)
		return webAuthEntry{}, false
	}
	return e, true
}

func (s *Server) webAuthCacheStore(key string, e webAuthEntry, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	s.webAuthMu.Lock()
	defer s.webAuthMu.Unlock()
	if s.webAuth == nil {
		s.webAuth = make(map[string]webAuthEntry)
	}
	if len(s.webAuth) >= webAuthCacheLimit {
		// Evict expired entries first, then the entries closest to expiry. A
		// cookie flood must not drop valid member identities (which would send
		// every one of them back through the rate-limited session check).
		now := s.now()
		for k, old := range s.webAuth {
			if now.After(old.exp) {
				delete(s.webAuth, k)
			}
		}
		for len(s.webAuth) >= webAuthCacheLimit {
			oldestKey := ""
			var oldest time.Time
			for k, e := range s.webAuth {
				if oldestKey == "" || e.exp.Before(oldest) {
					oldestKey, oldest = k, e.exp
				}
			}
			delete(s.webAuth, oldestKey)
		}
	}
	e.exp = s.now().Add(ttl)
	s.webAuth[key] = e
}

// webAuthForget drops the cached identity for this browser. Callers use it
// when the site's MCP layer rejected the cached token (logout, password
// change, disabled account): the next request re-runs the session check and
// falls back to anonymous instead of reusing a dead credential until expiry.
func (s *Server) webAuthForget(r *http.Request) {
	cookieHeader := selectedCookieHeader(r, s.deps.WebUI.Auth.Cookies)
	if cookieHeader == "" {
		return
	}
	key := hashID(cookieHeader)
	s.webAuthMu.Lock()
	delete(s.webAuth, key)
	s.webAuthMu.Unlock()
}

// webAuthDeny caches a definitive signed-out outcome for this browser, briefly
// and keyed like the positive cache. Transport errors are not cached.
func (s *Server) webAuthDeny(cacheKey string) {
	s.webAuthCacheStore(cacheKey, webAuthEntry{denied: true}, webNegativeCacheTTL)
}

// acquireWebCheck takes one outbound-check slot without waiting.
func (s *Server) acquireWebCheck() bool {
	if s.webCheckSlots == nil {
		return true
	}
	select {
	case s.webCheckSlots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Server) releaseWebCheck() {
	if s.webCheckSlots != nil {
		<-s.webCheckSlots
	}
}

// acquireWebAskParse takes one body-parse slot, waiting briefly for a free
// one. The slot covers only reading and decoding the body; the turn itself is
// governed by the per-visitor gates in runGuestTurn.
func (s *Server) acquireWebAskParse(ctx context.Context) bool {
	if s.webAskSlots == nil {
		return true
	}
	select {
	case s.webAskSlots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(webAskParseWait)
	defer timer.Stop()
	select {
	case s.webAskSlots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *Server) releaseWebAskParse() {
	if s.webAskSlots != nil {
		<-s.webAskSlots
	}
}

// hashID returns a stable pseudonym for quota keys and logs. The raw user id
// (or cookie header) never reaches the database or the log. It is an unsalted
// truncated SHA-256, not anonymization: low-entropy ids remain enumerable by
// anyone holding the database, so treat it as a pseudonym only.
func hashID(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:16])
}

func jsonFieldString(body map[string]any, field string) string {
	v, ok := body[field]
	if !ok {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	}
	return ""
}

// selectedCookieHeader builds the Cookie header forwarded to the site's
// session check. With names configured only those cookies are forwarded;
// otherwise the whole browser Cookie header is, minus this page's own visitor
// cookie (which is not the site's business and would also churn the identity
// cache key when it is first minted).
func selectedCookieHeader(r *http.Request, names []string) string {
	parts := make([]string, 0, len(names)+4)
	if len(names) == 0 {
		for _, c := range r.Cookies() {
			if c.Name == webGuestCookie {
				continue
			}
			parts = append(parts, c.Name+"="+c.Value)
		}
		return strings.Join(parts, "; ")
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	for _, c := range r.Cookies() {
		if want[c.Name] {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

// allowWebCheck charges the anti-amplification gate before the outbound
// identity check. It is keyed by the browser's anonymous cookie, not the site
// session, so a flood of invalid or rotated session cookies cannot force one
// check_url request per call. The per-identity limiter still applies after the
// member is resolved, on a separate bucket. It returns false after writing a
// 429 response when the caller must stop.
func (s *Server) allowWebCheck(w http.ResponseWriter, r *http.Request, anonID string) bool {
	preID := Identity{Client: webCheckClient, Guest: webAnonymousPrefix + anonID}
	if ok, retry := s.limiter.allow(preID, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return false
	}
	// The cookie key above resets whenever the visitor's browser drops its
	// anonymous cookie, so charge the same gate per address too: without this,
	// rotating cookies turns the visitor into a fresh bucket and one client can
	// force one outbound check_url per request. The per-address budget is its
	// own (default 60/min): a household, campus or carrier NAT shares it, so it
	// must be far more generous than the per-visitor minute limit.
	if limit := s.deps.WebUI.IPPerMinute; limit > 0 {
		if ip, ok := s.webRequestIP(r); ok {
			ipID := Identity{Client: webCheckClient + "-ip", Guest: webIPQuotaKey(ip)}
			if ok, retry := s.limiter.allow(ipID, s.now(), limit); !ok {
				writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
				return false
			}
		} else {
			s.noteWebIPUnknown(r)
		}
	}
	return true
}

// resolveWebSession applies the login policy shared by every API handler. It
// returns ok=false after writing an error response when the visitor may not
// proceed.
func (s *Server) resolveWebSession(w http.ResponseWriter, r *http.Request) (webSession, bool) {
	anonID := s.ensureWebGuest(w, r)
	if !s.allowWebCheck(w, r, anonID) {
		return webSession{}, false
	}
	sess, err := s.identifyWeb(r)
	if err != nil {
		s.logger.Printf("webui: %v", err)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "auth_unavailable", Message: "the sign-in check is unavailable; retry shortly"})
		return webSession{}, false
	}
	if !sess.LoggedIn {
		if !s.deps.WebUI.AllowAnonymous {
			writeJSONError(w, http.StatusUnauthorized, errorPayload{Code: "login_required", Message: "sign in to use this page"})
			return webSession{}, false
		}
		sess.Guest = webAnonymousPrefix + anonID
	}
	return sess, true
}

func (s *Server) handleWebMeta(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	guest := s.ensureWebGuest(w, r)
	// Every meta call may reach the site's session check (negative results are
	// not cached), so it shares the per-visitor rate limit with the APIs.
	metaID := Identity{Client: WebUIClient, Guest: webAnonymousPrefix + guest}
	if ok, retry := s.limiter.allow(metaID, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return
	}
	// Same per-address gate as resolveWebSession: meta also reaches the site's
	// session check, and a rotated cookie must not reset its budget.
	if limit := s.deps.WebUI.IPPerMinute; limit > 0 {
		if ip, ok := s.webRequestIP(r); ok {
			metaIP := Identity{Client: webCheckClient + "-ip", Guest: webIPQuotaKey(ip)}
			if ok, retry := s.limiter.allow(metaIP, s.now(), limit); !ok {
				writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
				return
			}
		} else {
			s.noteWebIPUnknown(r)
		}
	}
	sess, err := s.identifyWeb(r)
	if err != nil {
		s.logger.Printf("webui: %v", err)
	}
	resp := map[string]any{
		"allow_anonymous":            s.deps.WebUI.AllowAnonymous,
		"allow_anonymous_playground": s.deps.WebUI.AllowAnonymousPlayground,
		"logged_in":                  sess.LoggedIn,
		"login_required":             !sess.LoggedIn && !s.deps.WebUI.AllowAnonymous,
		"login_url":                  s.deps.WebUI.LoginURL,
		"max_message_chars":          s.deps.MaxMessageChars,
		// The site's quota contract, passed through for the page's quota
		// display: the plan label and the effective daily message quota
		// (negative = unlimited, 0 = not enforced).
		"plan":             sess.Plan,
		"chat_daily_quota": s.webDailyQuota(sess),
	}
	if sess.LoggedIn && sess.Name != "" {
		resp["display_name"] = sess.Name
	}
	if err != nil {
		resp["auth_error"] = true
	}
	writeJSON(w, resp)
}

// webTurnConcurrency returns the per-identity in-flight cap for a browser
// session: signed-in members on the site's "pro" plan get limits.pro_concurrency
// (default 3) so paid accounts can run several turns at once; everyone else
// keeps limits.per_guest_concurrency. New resolves an unset ProConcurrency from
// PerGuestConcurrency (never stricter than it), so a non-positive value here
// means the per-visitor cap is disabled (negative per_guest, or a zero-valued
// Deps whose limiter treats zero as unlimited).
func (s *Server) webTurnConcurrency(sess webSession) int {
	if sess.LoggedIn && strings.EqualFold(strings.TrimSpace(sess.Plan), "pro") {
		return s.deps.Limits.ProConcurrency
	}
	return s.deps.Limits.PerGuestConcurrency
}

// webDailyQuota returns the effective per-visitor daily request quota for the
// browser page. A member's chat_daily_quota from the site's session check
// wins when present (positive = cap, negative = unlimited); otherwise members
// inherit limits.per_guest_per_day unless member_per_day overrides it.
// Anonymous visitors get anonymous_per_day, unaffected by the site contract.
func (s *Server) webDailyQuota(sess webSession) int {
	if sess.LoggedIn {
		if sess.ChatDailyQuota != 0 {
			return sess.ChatDailyQuota
		}
		if s.deps.WebUI.MemberPerDay != 0 {
			return s.deps.WebUI.MemberPerDay
		}
		return s.deps.Limits.PerGuestPerDay
	}
	return s.deps.WebUI.AnonymousPerDay
}

// decodeWebImages validates and decodes the page's base64 uploads: at most two
// JPEG or PNG images, 5 MiB each and 10 MiB in total after decoding, with the
// declared media type matched against the file signature. The integrating
// site's UI sends exactly this shape (no multipart), so failures are reported
// with specific codes the page can show next to the attachment control.
func decodeWebImages(in []webImageInput) ([]llm.ImagePart, *errorPayload) {
	if len(in) > webMaxImages {
		return nil, &errorPayload{Code: "too_many_images", Message: fmt.Sprintf("at most %d images are allowed", webMaxImages)}
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]llm.ImagePart, 0, len(in))
	for i, raw := range in {
		mediaType := strings.ToLower(strings.TrimSpace(raw.MediaType))
		var ext string
		switch mediaType {
		case "image/jpeg":
			ext = ".jpg"
		case "image/png":
			ext = ".png"
		default:
			return nil, &errorPayload{Code: "unsupported_image_type", Message: "images must be image/jpeg or image/png"}
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw.Data))
		if err != nil || len(data) == 0 {
			return nil, &errorPayload{Code: "invalid_image", Message: "image data must be non-empty standard base64 without a data: prefix"}
		}
		if len(data) > webMaxImageBytes {
			return nil, &errorPayload{Code: "image_too_large", Message: fmt.Sprintf("each image must be at most %d MiB after decoding", webMaxImageBytes>>20)}
		}
		if !imageSignatureMatches(mediaType, data) {
			return nil, &errorPayload{Code: "invalid_image", Message: "image content does not match its media_type"}
		}
		out = append(out, llm.ImagePart{
			MIMEType: mediaType,
			Data:     data,
			Filename: fmt.Sprintf("image-%d%s", i+1, ext),
		})
	}
	return out, nil
}

// imageSignatureMatches checks the leading bytes of a decoded upload against
// its declared media type, so a mislabeled or non-image payload is rejected
// before it reaches the model provider.
func imageSignatureMatches(mediaType string, data []byte) bool {
	switch mediaType {
	case "image/png":
		return len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	}
	return false
}

type webImageInput struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// errTooManyImages lets the custom decoder surface the specific error code
// through encoding/json.
var errTooManyImages = errors.New("more than webMaxImages images")

// webImageList decodes the images array element by element and stops at the
// first image past the limit. Decoding the whole array first would let a
// 16 MiB body of "{}" entries materialize millions of structs before the count
// check rejects it.
type webImageList []webImageInput

func (l *webImageList) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil { // JSON null, e.g. a page serializing an absent attachment list
		*l = nil
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("images must be an array")
	}
	list := make(webImageList, 0, webMaxImages)
	for dec.More() {
		if len(list) >= webMaxImages {
			return errTooManyImages
		}
		var item webImageInput
		if err := dec.Decode(&item); err != nil {
			return err
		}
		list = append(list, item)
	}
	if _, err := dec.Token(); err != nil { // closing ']'
		return err
	}
	*l = list
	return nil
}

type webAskInput struct {
	Message         string       `json:"message"`
	ConversationID  string       `json:"conversation_id"`
	NewConversation bool         `json:"new_conversation"`
	Images          webImageList `json:"images"`
}

// readWebAsk reads and decodes one /api/ask body, mapping size and shape
// failures to the page's specific error codes. The caller bounds parse
// concurrency; this function bounds size. Reading through MaxBytesReader and
// then unmarshalling (rather than streaming json.Decoder) matches the webhook
// handler and guarantees an over-cap body surfaces as *http.MaxBytesError.
func readWebAsk(w http.ResponseWriter, r *http.Request) (*webAskInput, *errorPayload) {
	tooLarge := &errorPayload{Code: "body_too_large", Message: fmt.Sprintf("request body must be at most %d MiB", webAskBodyLimit>>20)}
	badBody := &errorPayload{Code: "bad_request", Message: "request body must be JSON with a message field"}
	if r.ContentLength > webAskBodyLimit {
		return nil, tooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, webAskBodyLimit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxErr):
			return nil, tooLarge
		case errors.Is(err, os.ErrDeadlineExceeded):
			return nil, &errorPayload{Code: "body_timeout", Message: "the upload did not finish in time; retry on a faster connection"}
		default:
			return nil, badBody
		}
	}
	var in webAskInput
	if err := json.Unmarshal(body, &in); err != nil {
		if errors.Is(err, errTooManyImages) {
			return nil, &errorPayload{Code: "too_many_images", Message: fmt.Sprintf("at most %d images are allowed", webMaxImages)}
		}
		return nil, badBody
	}
	return &in, nil
}

// clearReadDeadline removes the connection's read deadline, if the writer
// supports it. Best effort: recorders and wrappers without deadline support
// report ErrNotSupported and keep the server default.
func clearReadDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// webAskDeadlineReader pushes the connection's read deadline forward whenever
// the client delivers bytes, never past hard. A stalled upload therefore hits
// the idle deadline and frees its parse slot; a slow but progressing one may
// use the whole absolute budget.
type webAskDeadlineReader struct {
	body        io.Reader
	setDeadline func(time.Time) error
	idle        time.Duration
	hard        time.Time
}

func (d *webAskDeadlineReader) Read(p []byte) (int, error) {
	n, err := d.body.Read(p)
	if n > 0 && d.setDeadline != nil {
		next := time.Now().Add(d.idle)
		if d.hard.Before(next) {
			next = d.hard
		}
		_ = d.setDeadline(next)
	}
	return n, err
}

func (d *webAskDeadlineReader) Close() error {
	if c, ok := d.body.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// parseWebAsk reads and decodes one /api/ask body and its images. Bodies that
// declare more than webAskSmallBody bytes (or declare no length) parse under a
// global slot, so upload floods cannot force unbounded reads and decodes while
// ordinary text asks never wait behind them. The slot is released by defer, so
// every error and panic path frees it exactly once.
func (s *Server) parseWebAsk(w http.ResponseWriter, r *http.Request) (*webAskInput, []llm.ImagePart, *errorPayload) {
	if r.ContentLength < 0 || r.ContentLength > webAskSmallBody {
		if !s.acquireWebAskParse(r.Context()) {
			return nil, nil, &errorPayload{Code: "busy", Message: "too many uploads are being processed; retry shortly", RetryAfter: 2}
		}
		defer s.releaseWebAskParse()
		// Only slot-holding requests get the extended deadline; small asks keep
		// the server's short default. Best effort: recorders and wrappers
		// without deadline support report ErrNotSupported, and the server's own
		// timeout still applies.
		rc := http.NewResponseController(w)
		hard := time.Now().Add(webAskReadTimeout)
		first := time.Now().Add(webAskReadIdle)
		if hard.Before(first) {
			first = hard
		}
		if err := rc.SetReadDeadline(first); err == nil {
			r.Body = &webAskDeadlineReader{
				body:        r.Body,
				setDeadline: rc.SetReadDeadline,
				idle:        webAskReadIdle,
				hard:        hard,
			}
		}
	}
	in, fault := readWebAsk(w, r)
	if fault != nil {
		return nil, nil, fault
	}
	images, fault := decodeWebImages(in.Images)
	if fault != nil {
		return nil, nil, fault
	}
	return in, images, nil
}

// webImageMarker matches the text marker the MCP media renderer writes for an
// image saved to the profile's media directory:
//
//	[image: image/png, 12 KiB, saved to /path/mcp_<hash>.png — use vision_analyze to inspect it]
var webImageMarker = regexp.MustCompile(`\[image: ([^,\]]+), \d+ KiB, saved to (.+?) — use vision_analyze to inspect it\]`)

// webMediaFile matches the content-addressed file names saveMCPImage writes.
// The chat page only ever receives files with these names from MediaDir, never
// an arbitrary path a tool might print.
var webMediaFile = regexp.MustCompile(`^mcp_[0-9a-f]{16}\.(png|jpg|jpeg|webp|gif|svg)$`)

// emitWebToolImages turns image markers in one tool result into SSE image
// events for the chat page. Only content-addressed files directly inside
// MediaDir are read, so tool output can never point the browser at another
// file. It returns how many images were emitted (at most remaining).
func (s *Server) emitWebToolImages(emit webEventEmitter, output string, remaining int) int {
	if emit == nil || s.deps.MediaDir == "" || output == "" || remaining <= 0 {
		return 0
	}
	emitted := 0
	for _, m := range webImageMarker.FindAllStringSubmatch(output, -1) {
		if emitted >= remaining {
			break
		}
		mimeType := strings.TrimSpace(m[1])
		name := filepath.Base(strings.TrimSpace(m[2]))
		if !webMediaFile.MatchString(name) {
			continue
		}
		switch mimeType {
		case "image/png", "image/jpeg", "image/webp", "image/gif", "image/svg+xml":
		default:
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.deps.MediaDir, name))
		if err != nil || len(data) == 0 || len(data) > webImageBytes {
			continue
		}
		emit.event("image", map[string]string{
			"mime": mimeType,
			"name": name,
			"data": base64.StdEncoding.EncodeToString(data),
		})
		emitted++
	}
	return emitted
}

func (s *Server) handleWebAsk(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	sw := newSSEWriter(w)
	defer sw.close()
	var turn *webTurn
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui panic: %v\n%s", p, debug.Stack())
			if turn != nil {
				// Close the turn's log too, or a resuming client would wait
				// on a stream that can never end.
				turn.finish("error", errorPayload{Code: "internal", Message: "the assistant failed; retry later"})
				s.webTurns.retire(turn, webTurnTTL)
				return
			}
			if !sw.started() {
				writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the assistant failed; retry later"})
			}
		}
	}()

	if !webPostAllowed(w, r) {
		return
	}
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	in, images, parseFault := s.parseWebAsk(w, r)
	if parseFault != nil {
		writeJSONError(w, webStatus(parseFault.Code), *parseFault)
		return
	}
	// The body is fully parsed, so the upload window must end here. Its last
	// read re-arms the connection's read deadline after the body already hit
	// EOF — i.e. after net/http started its background read with the deadline
	// cleared — and the deadline would then fire during the turn: the
	// background read reports a timeout, net/http cancels the connection
	// context, the in-flight turn dies with "the request was canceled", and
	// the still-open keep-alive connection reuses the canceled context for the
	// next request (which then dies at the quota reservation). Disconnects are
	// still detected via EOF; the turn keeps its own TurnLimits.Timeout.
	clearReadDeadline(w)
	// Hot-question telemetry (admin-console contract 7.4): tell the site's
	// internal sink that a question was asked. Fire-and-forget in a detached
	// goroutine — it must never block or delay the stream, and it carries no
	// user association.
	s.forwardWebQuestion(in.Message)
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	conv := strings.TrimSpace(in.ConversationID)
	if in.NewConversation {
		conv = ""
	}
	perDay := s.webDailyQuota(sess)
	// The per-address daily cap is charged inside runGuestTurn, after the rate
	// and concurrency gates so a rejected request does not burn address quota;
	// it is keyed by the address only, so rotating the anonymous cookie or
	// minting fresh accounts cannot reset it.
	ipClient, ipKey, ipLimit := s.webIPIdentity(r, sess.LoggedIn)
	kind := "anon"
	if sess.LoggedIn {
		kind = "member"
	}
	// The visitor's tool set is dialed inside runGuestTurn, after the rate,
	// concurrency and quota gates: a rejected request must not pay for (or
	// trigger) a full MCP connection storm.
	replaceMCP := sess.MCPToken != ""
	// The visitor's validated address, forwarded on the per-visitor MCP
	// connections so the integrated site logs the real client, not loopback.
	webIP, _ := s.webRequestIP(r)
	var prepare func(context.Context) ([]tools.Tool, func(), *errorPayload)
	if replaceMCP {
		prepare = func(ctx context.Context) ([]tools.Tool, func(), *errorPayload) {
			toolSet, closeFn, err := s.deps.WebTools(ctx, sess.MCPToken, webIP)
			if err != nil {
				s.logger.Printf("webui: tools for visitor credential: %v", err)
				s.webAuthForget(r)
				return nil, nil, &errorPayload{Code: "auth_unavailable", Message: "the tool credential could not be prepared; reload the page"}
			}
			return toolSet, closeFn, nil
		}
	}

	stream := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	turnCtx, reqCtx := r.Context(), r.Context()
	var emit webEventEmitter = sw
	if stream {
		if r.Context().Err() != nil {
			// The client vanished before the stream even opened; nobody can
			// hold this turn's id, so running it would only burn quota.
			return
		}
		// Detach the turn from the request: a dropped connection must not kill
		// the generation. The turn keeps its own timeout (TurnLimits.Timeout)
		// and still dies with the server's BaseContext — runGuestTurn watches
		// both — and the visitor can cancel it via /api/ask/{id}/cancel.
		var cancel context.CancelFunc
		turnCtx, cancel = context.WithCancel(context.WithoutCancel(r.Context()))
		defer cancel()
		var ok bool
		turn, ok = s.webTurns.begin(sess.Guest, cancel)
		if !ok {
			writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "busy", Message: "too many open turns; retry shortly", RetryAfter: 5})
			return
		}
		// No request context: a disconnect must not cancel the turn.
		reqCtx = nil
		emit = &webTurnEmitter{t: turn}
		// The id is the resume capability; hand it out before the stream opens.
		w.Header().Set("X-Turn-Id", turn.id)
	}
	var sink agent.EventSink
	if stream {
		lastStatus := ""
		imagesSent := 0
		sendStatus := func(label string) {
			if label == "" || label == lastStatus {
				return
			}
			lastStatus = label
			emit.event("status", map[string]string{"t": label})
		}
		sink = func(ev agent.Event) {
			// Assistant text plus fixed progress labels only: reasoning traces,
			// tool names, arguments and results never leave the server, matching
			// the guest_ask contract.
			switch ev.Type {
			case agent.EventTextDelta:
				if ev.Text != "" {
					emit.event("delta", map[string]string{"t": ev.Text})
				}
			case agent.EventToolStart:
				sendStatus(webStatusLabel(ev.ToolName))
			case agent.EventToolEnd:
				// Forward any images the tool produced (saved by the MCP media
				// renderer under MediaDir) before the status label resets.
				if imagesSent < webImagesPerTurn {
					imagesSent += s.emitWebToolImages(emit, ev.ToolOutput, webImagesPerTurn-imagesSent)
				}
				// The tool finished; the next model call may take a while, so
				// replace the tool-specific label instead of letting it go stale.
				sendStatus("正在思考…")
			}
		}
		// Open the original stream and make it the turn's live writer; a
		// resumed stream takes over from it. Keepalives cover the wait for
		// the first token; a quiet stream past a proxy's idle timeout would be
		// cut. Failures from here on arrive as an SSE error event.
		turn.attach(sw, 0)
		// Stop feeding the original stream once its client disconnects; a
		// resumed stream may take over in the meantime. Registered after
		// attach so a connection already gone is detached (not left attached).
		defer context.AfterFunc(r.Context(), func() { turn.detach(sw) })()
		if r.Context().Err() != nil {
			// The browser vanished between the body and the stream opening,
			// so it never learned the turn id and nobody can resume it: end
			// the turn now instead of charging quota for an orphan.
			turn.finish("error", errorPayload{Code: "canceled", Message: "the client disconnected"})
			s.webTurns.retire(turn, webTurnTTL)
			return
		}
		// A turn can spend many seconds in model calls and tool round trips
		// before the first text token; tell the page what is happening so the
		// spinner never sits silent.
		sendStatus("正在思考…")
	}
	res, fault := s.runGuestTurn(turnCtx, reqCtx, id, strings.TrimSpace(in.Message), conv, guestTurnOptions{
		Sink:            sink,
		PerGuestPerDay:  perDay,
		Kind:            kind,
		IPClient:        ipClient,
		IPHash:          ipKey,
		PerIPPerDay:     ipLimit,
		ReplaceMCPTools: replaceMCP,
		PrepareTools:    prepare,
		Images:          images,
		Concurrency:     s.webTurnConcurrency(sess),
		// Signed-in members get server-side conversation continuity: without an
		// explicit conversation id, resume their most recent one, so the memory
		// follows the account across browsers and devices. new_conversation
		// opts out of that resume. Anonymous visitors rely on the page passing
		// its conversation id back. runGuestTurn resolves the resume under the
		// conversation gate so concurrent asks cannot race into two sessions.
		AutoResumeMember: sess.LoggedIn && !in.NewConversation,
	})
	if turn != nil {
		if fault != nil {
			if turn.canceled.Load() {
				fault = &errorPayload{Code: "canceled", Message: "the turn was canceled"}
			}
			turn.finish("error", *fault)
			s.webTurns.retire(turn, webTurnTTL)
			return
		}
		done := map[string]any{
			"reply":               res.Reply,
			"conversation_id":     res.ConversationID,
			"requests_left_today": res.RequestsLeft,
			"logged_in":           sess.LoggedIn,
			"turn_id":             turn.id,
		}
		turn.finish("done", done)
		s.webTurns.retire(turn, webTurnTTL)
		return
	}
	if fault != nil {
		if sw.started() {
			sw.event("error", fault)
			return
		}
		writeJSONError(w, webStatus(fault.Code), *fault)
		return
	}
	done := map[string]any{
		"reply":               res.Reply,
		"conversation_id":     res.ConversationID,
		"requests_left_today": res.RequestsLeft,
		"logged_in":           sess.LoggedIn,
	}
	if sw.started() {
		sw.event("done", done)
		return
	}
	writeJSON(w, done)
}

type webToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	ReadOnly    bool           `json:"read_only"`
	Parameters  map[string]any `json:"parameters"`
}

func (s *Server) handleWebTools(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui tools panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the tools are unavailable; retry shortly"})
		}
	}()
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	if ok, retry := s.limiter.allow(id, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return
	}
	// Listing dials the visitor's MCP servers too; hold the concurrency slot so
	// repeated listings cannot open connections in parallel without bound. The
	// slot is the visitor's plan cap (pro_concurrency for Pro members), shared
	// with their running turns.
	if !s.inflight.acquireLimit(id, s.webTurnConcurrency(sess)) {
		writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "busy", Message: "another request from this visitor is still running; retry shortly", RetryAfter: 2})
		return
	}
	defer s.inflight.release(id)
	listIP, _ := s.webRequestIP(r)
	toolSet, closeFn, err := s.deps.WebTools(r.Context(), sess.MCPToken, listIP)
	if err != nil {
		s.logger.Printf("webui: list tools: %v", err)
		if sess.MCPToken != "" {
			s.webAuthForget(r)
		}
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "auth_unavailable", Message: "the tools are unavailable; retry shortly"})
		return
	}
	if closeFn != nil {
		defer closeFn()
	}
	list := make([]webToolInfo, 0, len(toolSet))
	for _, t := range toolSet {
		list = append(list, webToolInfo{
			Name:        t.Name(),
			Description: t.Description(),
			ReadOnly:    tools.IsReadOnly(t),
			Parameters:  t.ParametersSchema(),
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	writeJSON(w, map[string]any{"tools": list, "logged_in": sess.LoggedIn})
}

func (s *Server) handleWebTool(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui tool panic: %v\n%s", p, debug.Stack())
			writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the tool failed; retry later"})
		}
	}()
	if !webPostAllowed(w, r) {
		return
	}
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	// Anonymous playground calls run on the shared service credentials: that
	// is a free data API unless the operator explicitly opts in.
	if !sess.LoggedIn && !s.deps.WebUI.AllowAnonymousPlayground {
		writeJSONError(w, http.StatusForbidden, errorPayload{Code: "login_required", Message: "sign in to use the playground"})
		return
	}
	id := Identity{Client: WebUIClient, Guest: sess.Guest}
	if ok, retry := s.limiter.allow(id, s.now(), s.deps.Limits.PerGuestPerMinute); !ok {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, webRequestBodyLimit)
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "request body must be JSON with a tool name"})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "tool name must not be empty"})
		return
	}
	// Take the concurrency slot and charge the daily quota before dialing the
	// visitor's MCP servers: a busy or quota-exhausted visitor must not force a
	// fresh connection per request. Unknown tool names still consume a unit —
	// the tool list is the allow-list, and probing names is not free.
	if !s.inflight.acquireLimit(id, s.webTurnConcurrency(sess)) {
		writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "busy", Message: "another request from this visitor is still running; retry shortly", RetryAfter: 2})
		return
	}
	defer s.inflight.release(id)
	now := s.now()
	day := now.UTC().Format("2006-01-02")
	// The per-address daily cap is charged after the rate and concurrency
	// gates: a rejected request must not burn address quota.
	ipClient, ipKey, ipLimit := s.webIPIdentity(r, sess.LoggedIn)
	if fault := s.reserveWebIPQuotaKey(r.Context(), ipClient, ipKey, day, ipLimit); fault != nil {
		writeJSONError(w, webStatus(fault.Code), *fault)
		return
	}
	perDay := s.webDailyQuota(sess)
	resv, err := s.deps.Store.ReserveMCPQuota(r.Context(), id.Client, id.Guest, day, perDay, s.deps.Limits.GlobalPerDay)
	if err != nil {
		s.logger.Printf("webui: playground quota: %v", err)
		writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the tool service is temporarily unavailable"})
		return
	}
	left := -1
	if perDay > 0 {
		left = perDay - resv.Requests
		if left < 0 {
			left = 0
		}
	}
	if !resv.Allowed {
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{Code: "quota_exceeded", Message: "this visitor has reached today's request limit"})
		return
	}
	playIP, _ := s.webRequestIP(r)
	toolSet, closeFn, err := s.deps.WebTools(r.Context(), sess.MCPToken, playIP)
	if err != nil {
		s.logger.Printf("webui: tools for playground: %v", err)
		if sess.MCPToken != "" {
			s.webAuthForget(r)
		}
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "auth_unavailable", Message: "the tools are unavailable; retry shortly"})
		return
	}
	if closeFn != nil {
		defer closeFn()
	}
	var tool tools.Tool
	for _, t := range toolSet {
		if t.Name() == in.Name {
			tool = t
			break
		}
	}
	if tool == nil {
		// Unknown or non-allow-listed names are indistinguishable to the
		// caller: the tool list is the allow-list.
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "unknown_tool", Message: "no such tool"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.deps.TurnLimits.Timeout)
	defer cancel()
	out, err := tool.Execute(ctx, in.Arguments)
	if err != nil {
		if ctx.Err() != nil {
			writeJSONError(w, http.StatusGatewayTimeout, errorPayload{Code: "timeout", Message: "the tool did not finish in time"})
			return
		}
		writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "requests_left_today": left})
		return
	}
	if len(out) > webToolOutputLimit {
		out = out[:webToolOutputLimit] + "\n… (output truncated)"
	}
	writeJSON(w, map[string]any{"ok": true, "output": out, "requests_left_today": left})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, p errorPayload) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="go-agent-webui"`)
	}
	w.Header().Set("Content-Type", "application/json")
	if p.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(p.RetryAfter))
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func webStatus(code string) int {
	switch code {
	case "bad_request", "too_many_images", "unsupported_image_type", "image_too_large", "invalid_image":
		return http.StatusBadRequest
	case "body_too_large":
		return http.StatusRequestEntityTooLarge
	case "body_timeout":
		return http.StatusRequestTimeout
	case "rate_limited", "quota_exceeded":
		return http.StatusTooManyRequests
	case "busy":
		return http.StatusServiceUnavailable
	case "auth_unavailable":
		return http.StatusBadGateway
	case "timeout":
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

// conversationFromExternalChatID extracts the conversation part of
// "<client>|<guest>|<conversation>"; the prefix is known, so a plain trim
// suffices and the result is re-validated.
func conversationFromExternalChatID(ext, prefix string) string {
	conv := strings.TrimPrefix(ext, prefix)
	if conv == ext || !validConversationID(conv) {
		return ""
	}
	return conv
}

// sseWriter streams one ask response. Headers are written lazily on the first
// event, so a failure that happens before any output can still be answered
// with a plain JSON error and a real HTTP status.
type sseWriter struct {
	mu       sync.Mutex
	w        http.ResponseWriter
	flusher  http.Flusher
	started_ bool
	closed   bool
	stop     chan struct{}
}

// webEventEmitter is the surface the ask sink needs: a raw stream or a
// server-held turn (which numbers and logs what it forwards).
type webEventEmitter interface {
	event(name string, payload any)
}

var _ webEventEmitter = (*sseWriter)(nil)

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	f, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: f}
}

// webSSEWriteTimeout bounds a single SSE write. A stalled client (zero
// window, dropped network) would otherwise block the turn's write forever
// after keepalive has already stopped reading; the deadline makes the write
// fail and lets net/http tear the connection down.
const webSSEWriteTimeout = 30 * time.Second

// armWriteDeadline refreshes the per-write deadline. Deadlines are absolute
// per connection, so every write arms a fresh one; the call is a no-op when
// the ResponseWriter does not support deadlines (httptest recorders).
func (s *sseWriter) armWriteDeadline() {
	_ = http.NewResponseController(s.w).SetWriteDeadline(time.Now().Add(webSSEWriteTimeout))
}

// started reports whether the SSE headers have been written.
func (s *sseWriter) started() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started_
}

// open commits the event stream and starts the keepalive before the first
// event, so a slow first token cannot leave the connection silent past an
// intermediary's idle timeout. Safe to call more than once.
func (s *sseWriter) open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked()
}

// startLocked writes the SSE headers once and starts the keepalive loop.
// Caller holds s.mu.
func (s *sseWriter) startLocked() bool {
	if s.closed {
		return false
	}
	if s.started_ {
		return true
	}
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// Ask reverse proxies not to buffer the stream; Cloudflare and Caddy pass
	// event streams through, nginx honors this header.
	h.Set("X-Accel-Buffering", "no")
	s.armWriteDeadline()
	s.w.WriteHeader(http.StatusOK)
	// A comment frame commits the response body immediately; SSE clients ignore
	// it, while proxies see bytes before the first token arrives.
	_, _ = io.WriteString(s.w, ": open\n\n")
	if s.flusher != nil {
		s.flusher.Flush()
	}
	s.started_ = true
	s.stop = make(chan struct{})
	go s.keepalive(s.stop)
	return true
}

// keepalive keeps intermediaries (Cloudflare's 100-second idle timeout,
// proxies' read timeouts) from closing a quiet stream; SSE comments are
// ignored by every client.
func (s *sseWriter) keepalive(stop chan struct{}) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.mu.Lock()
			if !s.closed && s.started_ {
				s.armWriteDeadline()
				_, _ = io.WriteString(s.w, ": keepalive\n\n")
				if s.flusher != nil {
					s.flusher.Flush()
				}
			}
			s.mu.Unlock()
		}
	}
}

// event writes one named SSE event, starting the stream when needed. It is
// safe to call from the turn's goroutine.
func (s *sseWriter) event(name string, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.startLocked() {
		return
	}
	s.armWriteDeadline()
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, body)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// writeEvent writes one numbered SSE event; the id lets the browser resume a
// dropped stream with Last-Event-ID. data is already marshalled.
func (s *sseWriter) writeEvent(id int64, name string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.startLocked() {
		return
	}
	s.armWriteDeadline()
	_, _ = fmt.Fprintf(s.w, "id: %d\nevent: %s\ndata: %s\n\n", id, name, data)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// close stops the keepalive loop. It never writes anything.
func (s *sseWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
}
