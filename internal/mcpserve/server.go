package mcpserve

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

const (
	// ToolName is the single tool the guest surface exposes.
	ToolName = "guest_ask"
	// SharedGuest is the bucket used when a caller sends no X-Guest-Id.
	SharedGuest = "shared"
	// SessionSource is the store session source for guest conversations.
	SessionSource = "mcp"
)

// Identity is the authenticated caller plus the visitor it acts for.
type Identity struct {
	Client string
	Guest  string
}

type identityKey struct{}

func identityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// TurnRequest is what the server asks the host runtime to run.
type TurnRequest struct {
	Message       string
	MaxIterations int
	// Sink, when non-nil, receives the turn's streaming events. The web UI
	// forwards assistant text deltas; the MCP path leaves it nil.
	Sink agent.EventSink
	// ExtraTools are session-scoped tools that override same-named global MCP
	// tools. The web UI passes tools bound to the visitor's own MCP credential
	// so per-token quotas and tool visibility apply upstream.
	ExtraTools []tools.Tool
	// ReplaceMCPTools drops the profile's shared MCP tools from this session
	// before ExtraTools are added. The web UI sets it whenever the visitor has
	// a per-visitor credential: that credential's tool set is then the entire
	// MCP surface, so a tool it hides can never fall back to the service token.
	ReplaceMCPTools bool
	// Images are inline vision parts attached to this turn's user message.
	// The web UI supplies decoded uploads; the agent persists only a short
	// "[attached image: …]" marker, never the bytes.
	Images []llm.ImagePart
	// Ephemeral marks a turn that must not persist anything: the admin debug
	// endpoint runs each request against a per-request in-memory store and
	// never creates a conversation or transcript on disk.
	Ephemeral bool
	// History carries browser-held prior messages for an ephemeral turn,
	// oldest first. The final user message travels in Message.
	History []TurnHistoryMessage
	// SoulOverride, when non-empty, replaces the profile soul prompt for this
	// turn with a minimal system prompt (soul + runtime context).
	SoulOverride string
}

// TurnHistoryMessage is one browser-held message replayed into an ephemeral
// turn (the admin debug assistant keeps the conversation in the browser).
type TurnHistoryMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// TurnFunc runs one guest turn. resumeID is empty for a fresh conversation;
// externalChatID is "<client>|<guest>|<conversation>" and must be persisted
// so the next call can find the session again.
type TurnFunc func(ctx context.Context, resumeID, externalChatID string, req TurnRequest) (*agent.TurnResult, error)

// WebToolsFunc returns the tools one web UI visitor may list and call. token
// is the visitor's short-lived MCP credential ("" for anonymous visitors);
// clientIP is the visitor address the front proxy reported, already validated
// and normalized by webRequestIP ("" when the proxy did not report one), so
// outbound connections can forward it upstream; close releases anything bound
// to the visitor and may be nil.
type WebToolsFunc func(ctx context.Context, token, clientIP string) (toolSet []tools.Tool, close func(), err error)

// Deps is the host wiring. Tokens maps caller name to its bearer token value
// (resolved from the environment by the CLI; values never reach logs).
type Deps struct {
	Store           *store.Store
	Turn            TurnFunc
	Tokens          map[string]string
	Limits          Limits
	TurnLimits      TurnLimits
	Memory          MemoryLimits
	MaxMessageChars int
	Model           string
	Logger          *log.Logger
	Now             func() time.Time
	// WebUI configures the optional browser page (chat + tool playground).
	WebUI WebUISettings
	// WebTools supplies the allow-listed tools for the browser page. Required
	// when WebUI.Enabled.
	WebTools WebToolsFunc
	// AdminTools supplies the admin debug assistant's read-only tools using
	// the admin's own short-lived MCP credential. When nil, POST
	// /api/admin/ask fails closed instead of falling back to WebTools.
	AdminTools WebToolsFunc
	// MediaDir is where MCP tool-result images are saved (the profile's
	// tmp/mcp_media). The web UI reads images back from here to show them to
	// the visitor; empty disables image delivery.
	MediaDir string
	// Calibrate runs one one-shot expert-article calibration for the
	// /internal/expert-calibrate endpoint. Nil disables the endpoint.
	Calibrate ExpertCalibrateFunc
	// BaseContext, when set, cancels in-flight turns when it is canceled
	// (the CLI passes its SIGINT/SIGTERM context). This keeps a graceful
	// shutdown from waiting out every turn's timeout.
	BaseContext context.Context
}

// AskInput is the guest_ask request. The description doubles as the schema
// description the caller's model sees.
type AskInput struct {
	Message        string `json:"message" jsonschema:"the visitor's question, in their own language (1 to the configured character limit)"`
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"the conversation_id returned by a previous guest_ask call; pass it back to continue that conversation, omit it to start a new one"`
}

// AskOutput is the guest_ask response.
type AskOutput struct {
	Reply          string   `json:"reply" jsonschema:"the assistant's final answer, in the visitor's language; it never contains intermediate reasoning or tool traces"`
	ConversationID string   `json:"conversation_id" jsonschema:"pass this back as conversation_id to continue the conversation"`
	Quota          AskQuota `json:"quota"`
}

// AskQuota reports the caller-visible quota state.
type AskQuota struct {
	RequestsLeftToday int `json:"requests_left_today" jsonschema:"remaining requests for this visitor today (UTC); -1 means unlimited"`
}

// Server is the guest MCP server. Construct with New, expose Handler.
type Server struct {
	deps     Deps
	logger   *log.Logger
	now      func() time.Time
	limiter  *rateLimiter
	inflight *concurrencyLimiter
	// convGate serializes in-flight turns per conversation (and a member's
	// default-conversation resolution) so concurrent turns can never interleave
	// rows in one session or roll back each other's messages.
	convGate *conversationGate
	// webAuth caches session-check outcomes (members, and brief negative
	// results). Guarded by webAuthMu.
	webAuthMu sync.Mutex
	webAuth   map[string]webAuthEntry
	// webCheckSlots bounds concurrent outbound session checks across every
	// visitor, so unauthenticated traffic cannot amplify 1:1 into requests to
	// the site's check endpoint. Nil when the web UI is disabled.
	webCheckSlots chan struct{}
	// webAskSlots bounds concurrent /api/ask body reads and image decodes,
	// independent of visitor identity (anonymous cookies are client-minted, so
	// a cookie-keyed gate cannot bound this work). Nil when the web UI is
	// disabled.
	webAskSlots chan struct{}
	// webFeedbackGate is the per-address hourly gate on /api/feedback: a
	// low-volume abuse brake for a write path that fans out to the site's
	// internal sink. Nil when the web UI is disabled.
	webFeedbackGate *hourGate
	// webAdminAskGate is the per-admin hourly turn gate on /api/admin/ask
	// (60 turns/hour/admin). Nil when the web UI is disabled.
	webAdminAskGate *hourGate
	// webTurns holds the server-held chat turns behind /api/ask plus their
	// resume and cancel endpoints. Nil when the web UI is disabled.
	webTurns *webTurnRegistry
	// calibrateSlots bounds concurrent /internal/expert-calibrate runs: each
	// is a billable completion on the provider the guest turns share. Always
	// non-nil; the endpoint is always mounted.
	calibrateSlots chan struct{}
	// ipUnknownLog is the unix time of the last "client address unknown" log:
	// a missing proxy header silently disables the per-address gates and must
	// be visible without flooding the log.
	ipUnknownLog atomic.Int64
}

// New validates the wiring and applies defaults for optional fields.
func New(d Deps) (*Server, error) {
	if d.Store == nil {
		return nil, errors.New("mcpserve: Store is required")
	}
	if d.Turn == nil {
		return nil, errors.New("mcpserve: Turn is required")
	}
	if len(d.Tokens) == 0 {
		return nil, errors.New("mcpserve: at least one client token is required")
	}
	seenTokens := make(map[string]string, len(d.Tokens))
	for name, tok := range d.Tokens {
		// No trimming: the name is used verbatim in the session key and quota
		// table, so a padded name must fail rather than silently normalize.
		if !clientNamePattern.MatchString(name) || tok == "" {
			return nil, fmt.Errorf("mcpserve: client name %q and its token must be non-empty and the name must match [A-Za-z0-9._-]{1,64}", name)
		}
		// Two clients sharing a token value would make the authenticated
		// identity depend on map iteration order, splitting every limit that
		// is keyed by it.
		if other, ok := seenTokens[tok]; ok {
			return nil, fmt.Errorf("mcpserve: clients %q and %q use the same token value; give each caller its own token", other, name)
		}
		seenTokens[tok] = name
	}
	if d.WebUI.Enabled {
		if _, ok := d.Tokens[WebUIClient]; ok {
			return nil, fmt.Errorf("mcpserve: client name %q is reserved for the web UI; rename that MCP client", WebUIClient)
		}
		if d.WebTools == nil {
			return nil, errors.New("mcpserve: WebTools is required when the web UI is enabled")
		}
	}
	if d.Logger == nil {
		d.Logger = log.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.MaxMessageChars <= 0 {
		d.MaxMessageChars = DefaultMaxMessageChars
	}
	// Resolve the Pro cap here as well as in SettingsFrom so a Deps built
	// directly (tests, embedders) derives the same cap from its per-visitor
	// limit: an unset ProConcurrency never ends up stricter than
	// PerGuestConcurrency (including a zero/unlimited or negative per_guest).
	d.Limits.ProConcurrency = resolveProConcurrency(d.Limits.PerGuestConcurrency, d.Limits.ProConcurrency)
	srv := &Server{
		deps:           d,
		logger:         d.Logger,
		now:            d.Now,
		limiter:        newRateLimiter(),
		inflight:       newConcurrencyLimiter(d.Limits.PerGuestConcurrency, d.Limits.GlobalConcurrency),
		convGate:       newConversationGate(),
		calibrateSlots: make(chan struct{}, expertCalibrateConcurrency),
	}
	if d.WebUI.Enabled {
		srv.webCheckSlots = make(chan struct{}, webCheckConcurrency)
		srv.webAskSlots = make(chan struct{}, webAskParseConcurrency)
		srv.webFeedbackGate = newHourGate(webFeedbackPerIPPerHour)
		srv.webAdminAskGate = newHourGate(webAdminAskPerHour)
		srv.webTurns = newWebTurnRegistry(d.Now)
	}
	return srv, nil
}

// Handler returns the HTTP surface: POST /mcp (authenticated MCP streamable
// HTTP, stateless JSON responses) and GET /healthz.
func (s *Server) Handler() http.Handler {
	stream := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		id, _ := identityFrom(r.Context())
		// The HTTP request context follows the client connection; capture it
		// so the turn is canceled when the caller disconnects, regardless of
		// which MCP protocol version the caller negotiated.
		return s.mcpServer(id, r.Context())
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// JSON responses keep a website backend's HTTP client simple; there
		// are no server-initiated messages to stream.
		JSONResponse: true,
		// Newer-protocol clients get their handler context tied to the HTTP
		// request by the SDK; ask() also ties the turn to the request context
		// directly so older clients are covered too.
		PropagateRequestCancellation: true,
		// Requests are authenticated with a bearer token on every call, and
		// external deployments sit behind a TLS proxy whose Host header is
		// not localhost; the SDK's DNS-rebinding check would reject them.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        1 << 20,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.withAuth(stream))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// The internal calibration endpoint is always mounted: the token check
	// fails closed, and an unwired LLM answers 503 after authentication.
	mux.HandleFunc("POST "+ExpertCalibratePath, s.withInternalToken(s.handleExpertCalibrate))
	// The admin console's read-only conversation log, machine-token guarded
	// the same way: the co-located site backend authenticates the operator
	// and forwards here.
	mux.HandleFunc("GET "+AdminConversationsPath, s.withInternalToken(s.handleInternalAdminConversations))
	mux.HandleFunc("GET "+AdminConversationsPath+"/{id}", s.withInternalToken(s.handleInternalAdminConversationDetail))
	if s.deps.WebUI.Enabled {
		s.mountWebUI(mux)
	}
	return mux
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		token, ok := bearerToken(header)
		if !ok {
			httpError(w, http.StatusUnauthorized, "unauthorized", "missing or malformed bearer token")
			return
		}
		client, ok := s.matchToken(token)
		if !ok {
			httpError(w, http.StatusUnauthorized, "unauthorized", "invalid bearer token")
			return
		}
		guest := strings.TrimSpace(r.Header.Get("X-Guest-Id"))
		if guest == "" {
			guest = SharedGuest
		}
		if !ValidGuestID(guest) {
			httpError(w, http.StatusBadRequest, "bad_request", "X-Guest-Id must be 1-128 characters of [A-Za-z0-9._-]")
			return
		}
		ctx := context.WithValue(r.Context(), identityKey{}, Identity{Client: client, Guest: guest})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// matchToken compares in constant time across every configured client and
// returns the client name of the match.
func (s *Server) matchToken(token string) (string, bool) {
	match := ""
	for name, want := range s.deps.Tokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
			match = name
		}
	}
	return match, match != ""
}

func bearerToken(header string) (string, bool) {
	fields := strings.Fields(header)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") || fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

func httpError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="go-agent-mcp"`)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorPayload{Code: code, Message: message})
}

func (s *Server) mcpServer(id Identity, reqCtx context.Context) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "go-agent-mcp", Version: "1"}, &mcp.ServerOptions{
		Instructions: "Shop assistant endpoint. Call guest_ask with the visitor's message and pass the returned conversation_id back to continue the conversation. " +
			"Each reply is the assistant's final answer only; it never includes intermediate reasoning or tool traces. " +
			"Visitor identity travels in the X-Guest-Id HTTP header and is not a tool parameter.",
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: ToolName,
		Description: "Answer a visitor's question about products, prices, stock, sales and promotions using read-only shop data, in the visitor's language. " +
			"Continue a conversation by passing the conversation_id from a previous call; omit it to start a new conversation.",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Ask the shop assistant",
			ReadOnlyHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AskInput) (*mcp.CallToolResult, AskOutput, error) {
		return s.ask(ctx, id, reqCtx, in)
	})
	return srv
}

// ask runs the whole request policy: validate, rate limit, take a
// concurrency slot, reserve daily quota, trim memory, run the turn, and
// shape the result. Caller-visible failures are isError results with a JSON
// payload; they never carry turn internals.
//
// reqCtx is the HTTP request's context. The turn is canceled when the caller
// disconnects (reqCtx ends) or the server is shutting down (BaseContext ends),
// for every protocol version, so abandoned calls do not keep burning tokens
// or holding concurrency slots.
func (s *Server) ask(ctx context.Context, id Identity, reqCtx context.Context, in AskInput) (res *mcp.CallToolResult, out AskOutput, err error) {
	// Tool handlers run in goroutines spawned by the MCP SDK, outside the
	// HTTP server's recovery; one panic here would kill the whole process.
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("guest_ask panic: %v\n%s", p, debug.Stack())
			res, out, err = toolErr("internal", "the assistant failed; retry later", 0), AskOutput{}, nil
		}
	}()
	r, fault := s.runGuestTurn(ctx, reqCtx, id, strings.TrimSpace(in.Message), strings.TrimSpace(in.ConversationID), guestTurnOptions{PerGuestPerDay: s.deps.Limits.PerGuestPerDay, Kind: "mcp"})
	if fault != nil {
		return toolErr(fault.Code, fault.Message, fault.RetryAfter), AskOutput{}, nil
	}
	out = AskOutput{Reply: r.Reply, ConversationID: r.ConversationID, Quota: AskQuota{RequestsLeftToday: r.RequestsLeft}}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.Reply}}}, out, nil
}

// guestTurnResult is the outcome of one policy-checked guest turn, shared by
// the MCP tool and the browser page.
type guestTurnResult struct {
	Reply          string
	ConversationID string
	RequestsLeft   int
	// Tokens and ToolCalls are observability only: they feed the turn log so
	// abuse (long prompts, many tool round trips) is visible per request, and
	// are not returned to callers.
	Tokens     int
	ToolCalls  int
	Iterations int
}

// guestTurnOptions carries the per-call policy of one guest turn.
type guestTurnOptions struct {
	// Sink, when non-nil, receives the turn's streaming events.
	Sink agent.EventSink
	// PerGuestPerDay is the effective per-visitor daily quota for this identity
	// (the web UI uses different values for members and anonymous visitors).
	PerGuestPerDay int
	// ReplaceMCPTools drops the profile's shared MCP tools; the visitor-bound
	// ExtraTools are then the session's entire MCP surface.
	ReplaceMCPTools bool
	// PrepareTools, when set, runs after the rate, concurrency and quota gates
	// and before the turn. The web API uses it to dial the visitor's MCP
	// servers only for requests that will actually run. A fault aborts the
	// turn; a non-nil close func runs after it.
	PrepareTools func(context.Context) ([]tools.Tool, func(), *errorPayload)
	// Images are inline vision parts for this turn (web UI uploads only).
	Images []llm.ImagePart
	// Kind labels the entry point in the turn log ("anon", "member", "mcp").
	Kind string
	// IPClient, IPHash and PerIPPerDay carry the web UI's per-address daily
	// quota identity. runGuestTurn charges it after the rate and concurrency
	// gates so a rejected request does not consume address quota.
	IPClient    string
	IPHash      string
	PerIPPerDay int
	// Concurrency overrides the per-identity in-flight turn cap for this call
	// (zero uses the server's PerGuestConcurrency). The web UI passes the
	// larger Pro cap for members on the "pro" plan.
	Concurrency int
	// AutoResumeMember makes an empty conversation id resume the visitor's most
	// recent conversation (the browser page's signed-in member continuity).
	// The lookup and the turn are serialized with other conversation-less
	// asks from the same visitor, so two concurrent asks cannot each create a
	// separate conversation. Only the web UI sets it; MCP callers always get
	// a fresh conversation when they omit the id.
	AutoResumeMember bool
}

// runGuestTurn applies the whole guest policy — validation, per-minute rate,
// concurrency, daily quota, memory trim, turn execution and reply shaping.
// Callers wrap it with their own panic recovery because the two entry points
// run on different goroutines.
func (s *Server) runGuestTurn(ctx context.Context, reqCtx context.Context, id Identity, msg, conv string, opts guestTurnOptions) (*guestTurnResult, *errorPayload) {
	if msg == "" && len(opts.Images) == 0 {
		return nil, &errorPayload{Code: "bad_request", Message: "message must not be empty"}
	}
	if utf8.RuneCountInString(msg) > s.deps.MaxMessageChars {
		return nil, &errorPayload{Code: "bad_request", Message: fmt.Sprintf("message must be at most %d characters", s.deps.MaxMessageChars)}
	}
	if conv != "" && !validConversationID(conv) {
		return nil, &errorPayload{Code: "bad_request", Message: "conversation_id must be 1-128 characters of [A-Za-z0-9._-]"}
	}

	now := s.now()
	if ok, retry := s.limiter.allow(id, now, s.deps.Limits.PerGuestPerMinute); !ok {
		s.logReject(opts, id, "rate_limited")
		return nil, &errorPayload{Code: "rate_limited", Message: "too many requests; retry shortly", RetryAfter: retry}
	}
	concurrency := s.inflight.perGuest
	if opts.Concurrency != 0 {
		concurrency = opts.Concurrency
	}
	if !s.inflight.acquireLimit(id, concurrency) {
		s.logReject(opts, id, "busy")
		return nil, &errorPayload{Code: "busy", Message: "another request from this visitor is still running; retry shortly", RetryAfter: 2}
	}
	defer s.inflight.release(id)

	// One in-flight turn per conversation. With per-visitor caps above 1
	// (Pro members) two turns on the same conversation would otherwise
	// interleave their rows in one session, and a failed turn's rollback
	// (cleanupFailedTurn) could delete a sibling turn's messages or session.
	// A signed-in member asking without a conversation id resumes their most
	// recent conversation; the lookup and the turn hold the visitor prefix key
	// too, so concurrent asks cannot each mint their own conversation.
	var gateKeys []string
	if conv == "" && opts.AutoResumeMember {
		prefix := id.Client + "|" + id.Guest + "|"
		if !s.convGate.tryAcquire(prefix) {
			s.logReject(opts, id, "busy")
			return nil, &errorPayload{Code: "busy", Message: "another request from this visitor is still running; retry shortly", RetryAfter: 2}
		}
		gateKeys = append(gateKeys, prefix)
		if latest, lerr := s.deps.Store.FindLatestSessionByExternalChatPrefix(ctx, SessionSource, prefix); lerr == nil && latest != nil {
			conv = conversationFromExternalChatID(latest.ExternalChatID, prefix)
		}
	}
	if conv == "" {
		conv = newConversationID()
	}
	// The session key includes the authenticated client so one caller can
	// never resume another caller's conversation (parity with the quota and
	// concurrency keys, which are also (client, guest)).
	ext := id.Client + "|" + id.Guest + "|" + conv
	if !s.convGate.tryAcquire(ext) {
		s.convGate.release(gateKeys...)
		s.logReject(opts, id, "busy")
		return nil, &errorPayload{Code: "busy", Message: "another request for this conversation is still running; retry shortly", RetryAfter: 2}
	}
	gateKeys = append(gateKeys, ext)
	defer s.convGate.release(gateKeys...)

	day := now.UTC().Format("2006-01-02")
	// The per-address daily cap (web UI) is charged after the rate and
	// concurrency gates: a busy or rate-limited request must not consume it.
	if fault := s.reserveWebIPQuotaKey(ctx, opts.IPClient, opts.IPHash, day, opts.PerIPPerDay); fault != nil {
		return nil, fault
	}
	resv, err := s.deps.Store.ReserveMCPQuota(ctx, id.Client, id.Guest, day, opts.PerGuestPerDay, s.deps.Limits.GlobalPerDay)
	if err != nil {
		s.logger.Printf("quota reserve failed: %v", err)
		return nil, &errorPayload{Code: "internal", Message: "the assistant is temporarily unavailable"}
	}
	left := -1
	if opts.PerGuestPerDay > 0 {
		left = opts.PerGuestPerDay - resv.Requests
		if left < 0 {
			left = 0
		}
	}
	if !resv.Allowed {
		s.logger.Printf("client=%s kind=%s guest=%s ip=%s reject=quota_exceeded per_guest=%d/%d global=%d/%d",
			id.Client, opts.Kind, id.Guest, shortIPHash(opts.IPHash), resv.Requests, opts.PerGuestPerDay, resv.GlobalRequests, s.deps.Limits.GlobalPerDay)
		msg := "this visitor has reached today's question limit"
		if s.deps.Limits.GlobalPerDay > 0 && resv.GlobalRequests >= s.deps.Limits.GlobalPerDay &&
			(opts.PerGuestPerDay <= 0 || resv.Requests < opts.PerGuestPerDay) {
			msg = "the assistant has reached today's overall limit; retry tomorrow"
		}
		return nil, &errorPayload{Code: "quota_exceeded", Message: msg}
	}

	// The session key includes the authenticated client so one caller can
	// never resume another caller's conversation (parity with the quota and
	// concurrency keys, which are also (client, guest)).
	resumeID := ""
	var prevLastMsgID int64
	sess, err := s.deps.Store.FindLatestSessionByExternalChat(ctx, SessionSource, ext)
	switch {
	case err == nil && sess != nil:
		if s.deps.Memory.IdleReset > 0 && now.Sub(sess.UpdatedAt) > s.deps.Memory.IdleReset {
			// The conversation id stays valid, but its history is stale.
			s.logger.Printf("client=%s guest=%s conv=%s idle %.1fh; starting fresh",
				id.Client, id.Guest, conv, now.Sub(sess.UpdatedAt).Hours())
		} else {
			resumeID = sess.ID
			if lastID, lerr := s.deps.Store.LastMessageID(ctx, sess.ID); lerr == nil {
				prevLastMsgID = lastID
			}
			if terr := s.trimHistory(ctx, sess.ID); terr != nil {
				s.logger.Printf("memory trim failed (session %s): %v", sess.ID, terr)
			}
		}
	case errors.Is(err, store.ErrNotFound):
		// First turn of the conversation.
	default:
		s.logger.Printf("session lookup failed: %v", err)
		return nil, &errorPayload{Code: "internal", Message: "the assistant is temporarily unavailable"}
	}

	tctx, cancel := context.WithTimeout(ctx, s.deps.TurnLimits.Timeout)
	defer cancel()
	var stops []func() bool
	if reqCtx != nil {
		stops = append(stops, context.AfterFunc(reqCtx, cancel))
	}
	if s.deps.BaseContext != nil {
		stops = append(stops, context.AfterFunc(s.deps.BaseContext, cancel))
	}
	defer func() {
		for _, stop := range stops {
			stop()
		}
	}()
	started := now
	var extraTools []tools.Tool
	if opts.PrepareTools != nil {
		toolSet, closeFn, fault := opts.PrepareTools(tctx)
		if closeFn != nil {
			defer closeFn()
		}
		if fault != nil {
			return nil, fault
		}
		extraTools = toolSet
	}
	result, err := s.deps.Turn(tctx, resumeID, ext, TurnRequest{
		Message:         msg,
		MaxIterations:   s.deps.TurnLimits.MaxIterations,
		Sink:            opts.Sink,
		ExtraTools:      extraTools,
		ReplaceMCPTools: opts.ReplaceMCPTools,
		Images:          opts.Images,
	})
	if err != nil {
		s.cleanupFailedTurn(SessionSource, ext, resumeID, prevLastMsgID)
		switch {
		case errors.Is(tctx.Err(), context.DeadlineExceeded):
			s.logger.Printf("client=%s guest=%s conv=%s turn timed out after %s", id.Client, id.Guest, conv, s.deps.TurnLimits.Timeout)
			return nil, &errorPayload{Code: "timeout", Message: "the assistant did not finish in time; simplify the question or retry"}
		case ctx.Err() != nil:
			return nil, &errorPayload{Code: "internal", Message: "the request was canceled"}
		default:
			s.logger.Printf("client=%s guest=%s conv=%s turn failed: %v", id.Client, id.Guest, conv, err)
			return nil, &errorPayload{Code: "internal", Message: "the assistant failed; retry later"}
		}
	}
	if resumeID != "" {
		_ = s.deps.Store.UnarchiveExternalChat(context.WithoutCancel(ctx), SessionSource, ext)
	}
	reply := ""
	tokens, toolCalls, iterations := 0, 0, 0
	if result != nil {
		// FinalText only: any reasoning trace stays internal.
		reply = strings.TrimSpace(result.FinalText)
		tokens = result.Usage.InputTokens + result.Usage.OutputTokens
		toolCalls = result.ToolCallsExecuted
		iterations = result.Iterations
		if tokens > 0 {
			if terr := s.deps.Store.AddMCPQuotaTokens(context.WithoutCancel(ctx), id.Client, id.Guest, day, tokens); terr != nil {
				s.logger.Printf("quota token update failed: %v", terr)
			}
		}
	}
	if reply == "" {
		reply = "抱歉，這次沒有取得可以回答的內容，請換個方式再問一次。"
	}
	// tools=0 is the cheap proxy for "the turn did not ground its answer in
	// the game database"; iter counts model calls in the turn.
	s.logger.Printf("client=%s kind=%s guest=%s ip=%s conv=%s ok in %s iter=%d tools=%d tokens=%d chars=%d",
		id.Client, opts.Kind, id.Guest, shortIPHash(opts.IPHash), conv, s.now().Sub(started).Round(time.Millisecond),
		iterations, toolCalls, tokens, utf8.RuneCountInString(reply))
	return &guestTurnResult{Reply: reply, ConversationID: conv, RequestsLeft: left, Tokens: tokens, ToolCalls: toolCalls, Iterations: iterations}, nil
}

// cleanupFailedTurn removes messages left behind when a guest turn fails
// mid-execution before producing a reply, preventing duplicate user prompts on
// retry or orphan empty sessions in history.
func (s *Server) cleanupFailedTurn(source, externalChatID, resumeID string, prevLastMsgID int64) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	latest, err := s.deps.Store.FindLatestSessionByExternalChat(cleanupCtx, source, externalChatID)
	if err != nil || latest == nil {
		return
	}
	if resumeID == "" || latest.ID != resumeID {
		_ = s.deps.Store.DeleteSession(cleanupCtx, latest.ID)
		return
	}
	_, _, _ = s.deps.Store.DeleteLastTurnAfter(cleanupCtx, resumeID, prevLastMsgID)
}

// logReject records a request refused by the shared gates. The pre-identity
// limiter throttles these lines naturally.
func (s *Server) logReject(opts guestTurnOptions, id Identity, code string) {
	s.logger.Printf("client=%s kind=%s guest=%s ip=%s reject=%s", id.Client, opts.Kind, id.Guest, shortIPHash(opts.IPHash), code)
}

// shortIPHash shortens a hashed address for logs without exposing it in full.
func shortIPHash(hash string) string {
	if hash == "" {
		return "-"
	}
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// errorPayload is the isError body callers parse.
type errorPayload struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	RetryAfter int    `json:"retry_after,omitempty"`
}

// toolErr builds an isError tool result carrying a JSON error object.
func toolErr(code, message string, retryAfter int) *mcp.CallToolResult {
	body, _ := json.Marshal(errorPayload{Code: code, Message: message, RetryAfter: retryAfter})
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
}
