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
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/store"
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
}

// TurnFunc runs one guest turn. resumeID is empty for a fresh conversation;
// externalChatID is "<client>|<guest>|<conversation>" and must be persisted
// so the next call can find the session again.
type TurnFunc func(ctx context.Context, resumeID, externalChatID string, req TurnRequest) (*agent.TurnResult, error)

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
	if d.Logger == nil {
		d.Logger = log.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.MaxMessageChars <= 0 {
		d.MaxMessageChars = DefaultMaxMessageChars
	}
	return &Server{
		deps:     d,
		logger:   d.Logger,
		now:      d.Now,
		limiter:  newRateLimiter(),
		inflight: newConcurrencyLimiter(d.Limits.PerGuestConcurrency, d.Limits.GlobalConcurrency),
	}, nil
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
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		return toolErr("bad_request", "message must not be empty", 0), AskOutput{}, nil
	}
	if utf8.RuneCountInString(msg) > s.deps.MaxMessageChars {
		return toolErr("bad_request", fmt.Sprintf("message must be at most %d characters", s.deps.MaxMessageChars), 0), AskOutput{}, nil
	}
	conv := strings.TrimSpace(in.ConversationID)
	if conv == "" {
		conv = newConversationID()
	} else if !validConversationID(conv) {
		return toolErr("bad_request", "conversation_id must be 1-128 characters of [A-Za-z0-9._-]", 0), AskOutput{}, nil
	}

	now := s.now()
	if ok, retry := s.limiter.allow(id, now, s.deps.Limits.PerGuestPerMinute); !ok {
		return toolErr("rate_limited", "too many requests; retry shortly", retry), AskOutput{}, nil
	}
	if !s.inflight.acquire(id) {
		return toolErr("busy", "another request from this visitor is still running; retry shortly", 2), AskOutput{}, nil
	}
	defer s.inflight.release(id)

	day := now.UTC().Format("2006-01-02")
	resv, err := s.deps.Store.ReserveMCPQuota(ctx, id.Client, id.Guest, day, s.deps.Limits.PerGuestPerDay, s.deps.Limits.GlobalPerDay)
	if err != nil {
		s.logger.Printf("quota reserve failed: %v", err)
		return toolErr("internal", "the assistant is temporarily unavailable", 0), AskOutput{}, nil
	}
	left := -1
	if s.deps.Limits.PerGuestPerDay > 0 {
		left = s.deps.Limits.PerGuestPerDay - resv.Requests
		if left < 0 {
			left = 0
		}
	}
	if !resv.Allowed {
		return toolErr("quota_exceeded", "this visitor has reached today's question limit", 0), AskOutput{}, nil
	}

	// The session key includes the authenticated client so one caller can
	// never resume another caller's conversation (parity with the quota and
	// concurrency keys, which are also (client, guest)).
	ext := id.Client + "|" + id.Guest + "|" + conv
	resumeID := ""
	sess, err := s.deps.Store.FindLatestSessionByExternalChat(ctx, SessionSource, ext)
	switch {
	case err == nil && sess != nil:
		if s.deps.Memory.IdleReset > 0 && now.Sub(sess.UpdatedAt) > s.deps.Memory.IdleReset {
			// The conversation id stays valid, but its history is stale.
			s.logger.Printf("client=%s guest=%s conv=%s idle %.1fh; starting fresh",
				id.Client, id.Guest, conv, now.Sub(sess.UpdatedAt).Hours())
		} else {
			resumeID = sess.ID
			if terr := s.trimHistory(ctx, sess.ID); terr != nil {
				s.logger.Printf("memory trim failed (session %s): %v", sess.ID, terr)
			}
		}
	case errors.Is(err, store.ErrNotFound):
		// First turn of the conversation.
	default:
		s.logger.Printf("session lookup failed: %v", err)
		return toolErr("internal", "the assistant is temporarily unavailable", 0), AskOutput{}, nil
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
	result, err := s.deps.Turn(tctx, resumeID, ext, TurnRequest{
		Message:       msg,
		MaxIterations: s.deps.TurnLimits.MaxIterations,
	})
	if err != nil {
		switch {
		case errors.Is(tctx.Err(), context.DeadlineExceeded):
			s.logger.Printf("client=%s guest=%s conv=%s turn timed out after %s", id.Client, id.Guest, conv, s.deps.TurnLimits.Timeout)
			return toolErr("timeout", "the assistant did not finish in time; simplify the question or retry", 0), AskOutput{}, nil
		case ctx.Err() != nil:
			return toolErr("internal", "the request was canceled", 0), AskOutput{}, nil
		default:
			s.logger.Printf("client=%s guest=%s conv=%s turn failed: %v", id.Client, id.Guest, conv, err)
			return toolErr("internal", "the assistant failed; retry later", 0), AskOutput{}, nil
		}
	}
	reply := ""
	if result != nil {
		// FinalText only: any reasoning trace stays internal.
		reply = strings.TrimSpace(result.FinalText)
		if tokens := result.Usage.InputTokens + result.Usage.OutputTokens; tokens > 0 {
			if terr := s.deps.Store.AddMCPQuotaTokens(context.WithoutCancel(ctx), id.Client, id.Guest, day, tokens); terr != nil {
				s.logger.Printf("quota token update failed: %v", terr)
			}
		}
	}
	if reply == "" {
		reply = "抱歉，這次沒有取得可以回答的內容，請換個方式再問一次。"
	}
	s.logger.Printf("client=%s guest=%s conv=%s ok in %s", id.Client, id.Guest, conv, s.now().Sub(started).Round(time.Millisecond))
	out = AskOutput{Reply: reply, ConversationID: conv, Quota: AskQuota{RequestsLeftToday: left}}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: reply}}}, out, nil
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
