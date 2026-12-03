package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/Miku0139oao/go-agent/internal/toolfmt"
)

// sessionPermission is the PermissionFunc handed to a Backend. The session ID
// is not known until the backend returns the Session, so it is filled in
// afterward.
type sessionPermission struct {
	srv *Server
	mu  sync.RWMutex
	id  string
}

func (p *sessionPermission) setID(id string) {
	p.mu.Lock()
	p.id = id
	p.mu.Unlock()
}

func (p *sessionPermission) ask(ctx context.Context, req PermissionRequest) (PermissionDecision, error) {
	p.mu.RLock()
	id := p.id
	p.mu.RUnlock()
	return p.srv.askPermission(ctx, id, req)
}

// sessionState is the server's per-session bookkeeping.
type sessionState struct {
	id   string
	sess Session

	// cancelMu guards the active-turn bookkeeping. It is separate from the
	// turn execution itself so session/cancel never waits on a running turn.
	cancelMu sync.Mutex
	cancel   context.CancelFunc
	active   bool
}

func (st *sessionState) beginTurn(cancel context.CancelFunc) bool {
	st.cancelMu.Lock()
	defer st.cancelMu.Unlock()
	if st.active {
		return false
	}
	st.active = true
	st.cancel = cancel
	return true
}

func (st *sessionState) endTurn() {
	st.cancelMu.Lock()
	st.active = false
	st.cancel = nil
	st.cancelMu.Unlock()
}

func (st *sessionState) cancelTurn() {
	st.cancelMu.Lock()
	cancel := st.cancel
	st.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Server speaks ACP v1 over a pair of streams.
//
// The read loop never blocks on session/prompt: prompts run in their own
// goroutine so session/cancel notifications and responses to outbound
// session/request_permission calls are always processed promptly.
type Server struct {
	backend Backend
	in      io.Reader
	out     io.Writer
	errLog  io.Writer

	writeMu sync.Mutex

	mu       sync.Mutex
	sessions map[string]*sessionState
	pending  map[string]chan RPCMessage
	reqSeq   uint64

	ctx context.Context
	wg  sync.WaitGroup
}

// NewServer creates an ACP server reading frames from in and writing frames to
// out. Diagnostics go to errLog (io.Discard when nil); out only ever receives
// JSON-RPC frames. The backend must be non-nil.
func NewServer(backend Backend, in io.Reader, out io.Writer, errLog io.Writer) *Server {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	if errLog == nil {
		errLog = io.Discard
	}
	return &Server{
		backend:  backend,
		in:       in,
		out:      out,
		errLog:   errLog,
		sessions: make(map[string]*sessionState),
		pending:  make(map[string]chan RPCMessage),
	}
}

type readFrame struct {
	line []byte
	err  error
}

// Serve runs the read loop until in reaches EOF or ctx is cancelled. It then
// cancels all active turns, unblocks outbound requests, and waits for handlers
// to finish. Serve returns nil for a clean EOF or cancellation.
func (s *Server) Serve(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.ctx = runCtx
	defer cancel()

	frames := make(chan readFrame)
	go s.readFrames(runCtx, frames)

	var readErr error
loop:
	for {
		select {
		case <-runCtx.Done():
			break loop
		case fr, ok := <-frames:
			if !ok {
				break loop
			}
			if len(fr.line) > 0 {
				s.handleLine(runCtx, fr.line)
			}
			if fr.err != nil {
				if !errors.Is(fr.err, io.EOF) {
					readErr = fr.err
				}
				break loop
			}
		}
	}

	cancel()
	s.cancelActiveTurns()
	s.wg.Wait()
	return readErr
}

// readFrames reads newline-delimited frames with ReadBytes so arbitrarily large
// lines (e.g. base64 images) work; bufio.Scanner's token limit is not used.
func (s *Server) readFrames(ctx context.Context, frames chan<- readFrame) {
	defer close(frames)
	br := bufio.NewReaderSize(s.in, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) == 0 && err == nil {
			continue
		}
		select {
		case frames <- readFrame{line: line, err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var msg RPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		s.sendError(json.RawMessage("null"), ErrCodeParse, "parse error: "+err.Error())
		return
	}
	hasResultOrErr := len(bytes.TrimSpace(msg.Result)) > 0 || msg.Error != nil
	switch {
	case msg.Method == "" && len(msg.ID) > 0 && hasResultOrErr:
		s.handleResponse(msg)
	case msg.Method == "" && len(msg.ID) > 0:
		s.sendError(msg.ID, ErrCodeInvalidRequest, "invalid request: missing method")
	case msg.Method == "":
		s.sendError(json.RawMessage("null"), ErrCodeInvalidRequest, "invalid request: missing method")
	case len(msg.ID) == 0:
		s.handleNotification(msg)
	default:
		s.handleRequest(ctx, msg)
	}
}

// handleRequest dispatches a client request. session/prompt registers its turn
// synchronously (so a following session/cancel always sees it) and then runs in
// a goroutine. All other requests run in goroutines so the read loop stays free.
func (s *Server) handleRequest(ctx context.Context, msg RPCMessage) {
	if msg.Method == "session/prompt" {
		s.startPrompt(ctx, msg)
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.dispatchRequest(ctx, msg)
	}()
}

func (s *Server) handleNotification(msg RPCMessage) {
	switch msg.Method {
	case "session/cancel":
		var p SessionCancelParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			s.logf("ignoring malformed session/cancel: %v", err)
			return
		}
		s.cancelSession(p.SessionID)
	default:
		s.logf("ignoring notification %q", msg.Method)
	}
}

func (s *Server) dispatchRequest(ctx context.Context, msg RPCMessage) {
	switch msg.Method {
	case "initialize":
		s.handleInitialize(msg)
	case "authenticate":
		s.handleAuthenticate(msg)
	case "session/new":
		s.handleSessionNew(ctx, msg)
	case "session/load":
		s.handleSessionLoad(ctx, msg)
	case "session/cancel":
		s.handleCancelRequest(msg)
	case "session/set_mode":
		s.handleSetMode(msg)
	case "session/set_model":
		s.handleSetModel(ctx, msg)
	case "session/set_config_option":
		s.handleSetConfigOption(ctx, msg)
	case "session/steer":
		s.handleSteer(msg)
	case "session/prompt":
		// Defensive: not reached through handleRequest.
		s.startPrompt(ctx, msg)
	default:
		s.sendError(msg.ID, ErrCodeMethodNotFound, "method not found: "+msg.Method)
	}
}

// ---------------------------------------------------------------------------
// handshake
// ---------------------------------------------------------------------------

func (s *Server) handleInitialize(msg RPCMessage) {
	if len(msg.Params) > 0 {
		var p InitializeParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			s.sendError(msg.ID, ErrCodeInvalidParams, "invalid initialize params: "+err.Error())
			return
		}
	}
	s.sendResult(msg.ID, InitializeResult{
		ProtocolVersion: ProtocolVersion,
		AgentCapabilities: AgentCapabilities{
			LoadSession: true,
			PromptCapabilities: &PromptCapabilities{
				Image:           true,
				EmbeddedContext: true,
			},
		},
		AgentInfo: Implementation{
			Name:    AgentName,
			Title:   AgentName,
			Version: AgentVersion,
		},
		AuthMethods: []AuthMethod{},
	})
}

// handleAuthenticate accepts every method: this agent has no auth flow. The
// result is an empty object per the ACP schema.
func (s *Server) handleAuthenticate(msg RPCMessage) {
	if len(msg.Params) > 0 {
		var p AuthenticateParams
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			s.sendError(msg.ID, ErrCodeInvalidParams, "invalid authenticate params: "+err.Error())
			return
		}
	}
	s.sendResult(msg.ID, struct{}{})
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

func (s *Server) handleSessionNew(ctx context.Context, msg RPCMessage) {
	var p SessionNewParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/new params: "+err.Error())
		return
	}
	perm := &sessionPermission{srv: s}
	sess, err := s.backend.NewSession(ctx, p.Cwd, p.MCPServers, perm.ask)
	if err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "create session: "+err.Error())
		return
	}
	if sess == nil {
		s.sendError(msg.ID, ErrCodeInternal, "create session: backend returned nil session")
		return
	}
	perm.setID(sess.ID())
	if err := s.registerSession(sess); err != nil {
		s.sendError(msg.ID, ErrCodeInternal, err.Error())
		return
	}
	s.sendResult(msg.ID, SessionNewResult{
		SessionID:     sess.ID(),
		Modes:         modesFor(sess),
		ConfigOptions: configOptionsFor(sess),
	})
}

func (s *Server) handleSessionLoad(ctx context.Context, msg RPCMessage) {
	var p SessionLoadParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/load params: "+err.Error())
		return
	}
	if p.SessionID == "" {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/load params: missing sessionId")
		return
	}
	perm := &sessionPermission{srv: s, id: p.SessionID}
	sess, err := s.backend.LoadSession(ctx, p.SessionID, p.Cwd, p.MCPServers, perm.ask)
	if err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "load session: "+err.Error())
		return
	}
	if sess == nil {
		s.sendError(msg.ID, ErrCodeInternal, "load session: backend returned nil session")
		return
	}
	perm.setID(sess.ID())
	if err := s.registerSession(sess); err != nil {
		s.sendError(msg.ID, ErrCodeInternal, err.Error())
		return
	}

	history, err := sess.History(ctx)
	if err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "load session history: "+err.Error())
		return
	}
	for _, entry := range history {
		s.emitHistory(sess.ID(), entry)
	}
	s.sendResult(msg.ID, SessionLoadResult{
		Modes:         modesFor(sess),
		ConfigOptions: configOptionsFor(sess),
	})
}

func (s *Server) registerSession(sess Session) error {
	st := &sessionState{id: sess.ID(), sess: sess}
	if st.id == "" {
		if closer, ok := sess.(io.Closer); ok {
			_ = closer.Close()
		}
		return errors.New("backend returned a session with an empty id")
	}
	var replaced Session
	s.mu.Lock()
	if old, ok := s.sessions[st.id]; ok {
		old.cancelMu.Lock()
		active := old.active
		old.cancelMu.Unlock()
		if active {
			s.mu.Unlock()
			if closer, ok := sess.(io.Closer); ok {
				_ = closer.Close()
			}
			return fmt.Errorf("session %q already has an active turn", st.id)
		}
		replaced = old.sess
	}
	s.sessions[st.id] = st
	s.mu.Unlock()

	if replaced != nil && replaced != sess {
		if closer, ok := replaced.(io.Closer); ok {
			_ = closer.Close()
		}
	}
	return nil
}

func (s *Server) lookupSession(id string) *sessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *Server) cancelSession(id string) {
	st := s.lookupSession(id)
	if st == nil {
		return
	}
	st.cancelTurn()
}

// modesFor builds the modes object for session responses. Sessions may
// implement ModeProvider; otherwise a single mode derived from CurrentMode is
// advertised.
func modesFor(sess Session) *SessionModes {
	current := sess.CurrentMode()
	if current == "" {
		current = ModeDefault
	}
	if mp, ok := sess.(ModeProvider); ok {
		if avail := mp.Modes(); len(avail) > 0 {
			return &SessionModes{CurrentModeID: current, AvailableModes: avail}
		}
	}
	avail := []SessionMode{{ID: ModeDefault, Name: "Default"}}
	if current != ModeDefault {
		avail = append(avail, SessionMode{ID: current, Name: current})
	}
	return &SessionModes{CurrentModeID: current, AvailableModes: avail}
}

// configOptionsFor returns the session's advertised config options, or nil
// when the session does not implement ConfigOptionProvider.
func configOptionsFor(sess Session) []SessionConfigOption {
	if cp, ok := sess.(ConfigOptionProvider); ok {
		return cp.ConfigOptions()
	}
	return nil
}

func (s *Server) handleCancelRequest(msg RPCMessage) {
	var p SessionCancelParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/cancel params: "+err.Error())
		return
	}
	s.cancelSession(p.SessionID)
	s.sendResult(msg.ID, struct{}{})
}

// handleSteer delivers mid-turn guidance without cancelling the prompt. The
// session may queue it when no prompt is active; the next prompt then sees it.
func (s *Server) handleSteer(msg RPCMessage) {
	var p SessionSteerParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/steer params: "+err.Error())
		return
	}
	if strings.TrimSpace(p.Text) == "" {
		s.sendError(msg.ID, ErrCodeInvalidParams, "session/steer: text is required")
		return
	}
	st := s.lookupSession(p.SessionID)
	if st == nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown session %q", p.SessionID))
		return
	}
	steerer, ok := st.sess.(SteerProvider)
	if !ok || !steerer.Steer(p.Text) {
		s.sendError(msg.ID, ErrCodeInvalidRequest, "session "+p.SessionID+" does not accept steering")
		return
	}
	s.sendResult(msg.ID, map[string]string{"status": "queued"})
}

func (s *Server) handleSetMode(msg RPCMessage) {
	var p SessionSetModeParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/set_mode params: "+err.Error())
		return
	}
	st := s.lookupSession(p.SessionID)
	if st == nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown session %q", p.SessionID))
		return
	}
	if err := st.sess.SetMode(p.ModeID); err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "set mode: "+err.Error())
		return
	}
	s.sendResult(msg.ID, struct{}{})
	s.emitConfigOptionUpdate(st)
}

func (s *Server) handleSetModel(ctx context.Context, msg RPCMessage) {
	var p SessionSetModelParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/set_model params: "+err.Error())
		return
	}
	st := s.lookupSession(p.SessionID)
	if st == nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown session %q", p.SessionID))
		return
	}
	if err := st.sess.SetModel(ctx, p.ModelID); err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "set model: "+err.Error())
		return
	}
	s.sendResult(msg.ID, struct{}{})
	s.emitConfigOptionUpdate(st)
}

// handleSetConfigOption applies one session configuration change (model,
// thought level or mode) through the session's ConfigOptionProvider and
// replies with the refreshed option list. A config_option_update notification
// follows so clients that keep the list live stay in sync.
func (s *Server) handleSetConfigOption(ctx context.Context, msg RPCMessage) {
	var p SessionSetConfigOptionParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/set_config_option params: "+err.Error())
		return
	}
	if strings.TrimSpace(p.ConfigID) == "" {
		s.sendError(msg.ID, ErrCodeInvalidParams, "session/set_config_option: configId is required")
		return
	}
	st := s.lookupSession(p.SessionID)
	if st == nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown session %q", p.SessionID))
		return
	}
	provider, ok := st.sess.(ConfigOptionProvider)
	if !ok {
		s.sendError(msg.ID, ErrCodeInvalidRequest, "session "+p.SessionID+" does not support config options")
		return
	}
	value, ok := DecodeConfigOptionValue(p.Value)
	if !ok {
		s.sendError(msg.ID, ErrCodeInvalidParams, "session/set_config_option: value must be a string")
		return
	}
	options, err := provider.SetConfigOption(ctx, p.ConfigID, value)
	if err != nil {
		s.sendError(msg.ID, ErrCodeInternal, "set config option: "+err.Error())
		return
	}
	s.sendResult(msg.ID, SessionSetConfigOptionResult{ConfigOptions: options})
	s.emitRawUpdate(UpdatePayload{SessionUpdate: UpdateConfigOption, ConfigOptions: options}, st.id)
}

// emitConfigOptionUpdate pushes a config_option_update notification when the
// session advertises config options, keeping clients in sync after a legacy
// session/set_mode or session/set_model call.
func (s *Server) emitConfigOptionUpdate(st *sessionState) {
	if _, ok := st.sess.(ConfigOptionProvider); !ok {
		return
	}
	s.emitRawUpdate(UpdatePayload{
		SessionUpdate: UpdateConfigOption,
		ConfigOptions: configOptionsFor(st.sess),
	}, st.id)
}

// ---------------------------------------------------------------------------
// prompts
// ---------------------------------------------------------------------------

// startPrompt validates the request, claims the session's single turn slot,
// and runs the turn in a goroutine. It is called synchronously from the read
// loop so a session/cancel arriving later always finds the active turn.
func (s *Server) startPrompt(ctx context.Context, msg RPCMessage) {
	var p SessionPromptParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.sendError(msg.ID, ErrCodeInvalidParams, "invalid session/prompt params: "+err.Error())
		return
	}

	// Hold s.mu across lookup and beginTurn so a concurrent session/load cannot
	// swap s.sessions[id] between the two steps.
	turnCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	st := s.sessions[p.SessionID]
	if st == nil {
		s.mu.Unlock()
		cancel()
		s.sendError(msg.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown session %q", p.SessionID))
		return
	}
	if !st.beginTurn(cancel) {
		s.mu.Unlock()
		cancel()
		s.sendError(msg.ID, ErrCodeInvalidRequest, "session already has an active prompt")
		return
	}
	s.mu.Unlock()
	input := BuildPromptInput(p.Prompt)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		stop, err := s.runPromptTurn(turnCtx, st, input)
		cancel()
		// Release the turn slot before writing the response. Otherwise a client
		// that reacts to the response by immediately sending the next
		// session/prompt races with endTurn and is rejected with "session
		// already has an active prompt". This is the goroutine's only endTurn
		// call on every path: a deferred second endTurn would clear the active
		// flag of a turn begun after this one released the slot.
		st.endTurn()
		if err != nil {
			s.sendError(msg.ID, ErrCodeInternal, "prompt failed: "+err.Error())
			return
		}
		s.sendResult(msg.ID, SessionPromptResult{StopReason: stop})
	}()
}

func (s *Server) runPromptTurn(ctx context.Context, st *sessionState, in PromptInput) (stop string, err error) {
	defer func() {
		if r := recover(); r != nil {
			stop = ""
			err = fmt.Errorf("panic during prompt: %v", r)
		}
	}()
	runErr := st.sess.RunPrompt(ctx, in, func(ev TurnEvent) {
		s.emitUpdate(st.id, ev)
	})
	switch {
	case ctx.Err() != nil,
		errors.Is(runErr, context.Canceled),
		errors.Is(runErr, ErrTurnCancelled):
		return StopCancelled, nil
	case errors.Is(runErr, ErrMaxTokens):
		return StopMaxTokens, nil
	case errors.Is(runErr, ErrRefused):
		return StopRefused, nil
	case runErr != nil:
		return "", runErr
	default:
		return StopEndTurn, nil
	}
}

// ---------------------------------------------------------------------------
// session updates
// ---------------------------------------------------------------------------

func (s *Server) emitUpdate(sessionID string, ev TurnEvent) {
	switch ev.Type {
	case EventTextDelta:
		if ev.Text == "" {
			return
		}
		s.emitMessageChunk(sessionID, UpdateAgentMessageChunk, ev.Text)
	case EventThinkingDelta:
		if ev.Text == "" {
			return
		}
		s.emitMessageChunk(sessionID, UpdateAgentThoughtChunk, ev.Text)
	case EventToolStart:
		id := ev.ToolCallID
		if id == "" {
			id = "tool-call"
		}
		title := ev.ToolName
		if title == "" {
			title = "tool call"
		}
		s.emitRawUpdate(UpdatePayload{
			SessionUpdate: UpdateToolCall,
			ToolCallID:    id,
			Title:         title,
			Kind:          inferToolKind(ev.ToolName),
			Status:        ToolStatusInProgress,
			RawInput:      rawJSON(ev.ToolArgs),
		}, sessionID)
	case EventToolEnd:
		id := ev.ToolCallID
		if id == "" {
			id = "tool-call"
		}
		status := ToolStatusCompleted
		text := ev.Output
		if ev.Err != nil {
			status = ToolStatusFailed
			if text == "" {
				text = ev.Err.Error()
			}
		} else if toolfmt.EndStatus(ev.ToolName, ev.Output, nil) != toolfmt.OK {
			// The tool's own status line is authoritative: a non-zero exit
			// reported in the output must not surface as "completed".
			status = ToolStatusFailed
		}
		s.emitRawUpdate(UpdatePayload{
			SessionUpdate: UpdateToolCallUpdate,
			ToolCallID:    id,
			Status:        status,
			Content: []ToolCallContent{{
				Type:    ToolContentTypeContent,
				Content: &ContentBlock{Type: ContentTypeText, Text: text},
			}},
		}, sessionID)
	}
}

func (s *Server) emitHistory(sessionID string, entry HistoryEntry) {
	if entry.Text == "" {
		return
	}
	var kind string
	switch strings.ToLower(strings.TrimSpace(entry.Role)) {
	case "user":
		kind = UpdateUserMessageChunk
	case "assistant", "agent":
		kind = UpdateAgentMessageChunk
	default:
		return
	}
	s.emitMessageChunk(sessionID, kind, entry.Text)
}

func (s *Server) emitMessageChunk(sessionID, kind, text string) {
	s.emitRawUpdate(UpdatePayload{
		SessionUpdate: kind,
		Content:       ContentBlock{Type: ContentTypeText, Text: text},
	}, sessionID)
}

func (s *Server) emitRawUpdate(update UpdatePayload, sessionID string) {
	params, err := json.Marshal(SessionUpdate{SessionID: sessionID, Update: update})
	if err != nil {
		s.logf("marshal session/update: %v", err)
		return
	}
	if err := s.writeMessage(RPCMessage{JSONRPC: "2.0", Method: "session/update", Params: params}); err != nil {
		s.logf("write session/update: %v", err)
	}
}

// ---------------------------------------------------------------------------
// outbound requests and responses
// ---------------------------------------------------------------------------

func (s *Server) askPermission(ctx context.Context, sessionID string, req PermissionRequest) (PermissionDecision, error) {
	title := req.Title
	if title == "" {
		title = req.Command
	}
	if title == "" {
		title = "tool call"
	}
	callID := req.ToolCallID
	if callID == "" {
		callID = "permission"
	}
	raw := make(map[string]any)
	if req.Command != "" {
		raw["command"] = req.Command
	}
	if req.Reason != "" {
		raw["reason"] = req.Reason
	}
	var rawInput json.RawMessage
	if len(raw) > 0 {
		rawInput = mustJSON(raw)
	}

	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = inferToolKind(title)
	}
	params := RequestPermissionParams{
		SessionID: sessionID,
		ToolCall: ToolCallRef{
			ToolCallID: callID,
			Title:      title,
			Kind:       kind,
			Status:     ToolStatusPending,
			RawInput:   rawInput,
		},
		Options: DefaultPermissionOptions(),
	}
	result, err := s.callClient(ctx, "session/request_permission", params)
	if err != nil {
		if ctx.Err() != nil {
			return DecisionDeny, ctx.Err()
		}
		s.logf("session/request_permission: %v", err)
		return DecisionDeny, nil
	}
	decision, err := DecodePermissionResult(result)
	if err != nil {
		s.logf("bad permission response: %v", err)
		return DecisionDeny, nil
	}
	return decision, nil
}

// callClient sends a JSON-RPC request to the client and waits for its response,
// the context, or server shutdown. It is safe to call from turn goroutines; the
// read loop delivers responses without blocking.
func (s *Server) callClient(ctx context.Context, method string, params any) (json.RawMessage, error) {
	paramData, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.reqSeq++
	id := "agent-req-" + strconv.FormatUint(s.reqSeq, 10)
	ch := make(chan RPCMessage, 1)
	s.pending[id] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	quotedID, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	if err := s.writeMessage(RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage(quotedID),
		Method:  method,
		Params:  paramData,
	}); err != nil {
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *Server) handleResponse(msg RPCMessage) {
	key := rpcIDKey(msg.ID)
	s.mu.Lock()
	ch := s.pending[key]
	delete(s.pending, key)
	s.mu.Unlock()
	if ch == nil {
		s.logf("dropping response for unknown request id %q", key)
		return
	}
	select {
	case ch <- msg:
	default:
	}
}

// rpcIDKey normalizes a JSON-RPC id to a map key.
func rpcIDKey(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	return string(bytes.TrimSpace(raw))
}

// ---------------------------------------------------------------------------
// writes and shutdown
// ---------------------------------------------------------------------------

func (s *Server) sendResult(id json.RawMessage, result any) {
	data, err := json.Marshal(result)
	if err != nil {
		s.sendError(id, ErrCodeInternal, "encode result: "+err.Error())
		return
	}
	if err := s.writeMessage(RPCMessage{JSONRPC: "2.0", ID: id, Result: data}); err != nil {
		s.logf("write response: %v", err)
	}
}

func (s *Server) sendError(id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	if err := s.writeMessage(RPCMessage{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &RPCError{Code: code, Message: message},
	}); err != nil {
		s.logf("write error response: %v", err)
	}
}

// writeMessage serializes msg as one NDJSON frame. It is the only path to out,
// so non-JSON log data can never corrupt the protocol stream.
func (s *Server) writeMessage(msg RPCMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.out.Write(data)
	return err
}

func (s *Server) cancelActiveTurns() {
	s.mu.Lock()
	sessions := make([]*sessionState, 0, len(s.sessions))
	for _, st := range s.sessions {
		sessions = append(sessions, st)
	}
	s.mu.Unlock()
	for _, st := range sessions {
		st.cancelTurn()
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.errLog == nil {
		return
	}
	fmt.Fprintf(s.errLog, "acp: "+format+"\n", args...)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}

// rawJSON returns s as raw JSON when it is valid JSON, otherwise as a JSON
// string. Empty input yields nil so the field is omitted.
func rawJSON(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil
	}
	return data
}

func inferToolKind(name string) string {
	n := strings.ToLower(name)
	switch {
	case containsAny(n, "terminal", "exec", "shell", "bash", "process", "command", "run"):
		return ToolKindExecute
	case containsAny(n, "search", "grep", "find", "glob", "query"):
		return ToolKindSearch
	case containsAny(n, "fetch", "http", "url", "download", "extract", "web"):
		return ToolKindFetch
	case containsAny(n, "read", "cat", "view", "list", "get", "open", "stat"):
		return ToolKindRead
	case containsAny(n, "edit", "write", "patch", "create", "update", "delete", "move", "rename", "apply"):
		return ToolKindEdit
	default:
		return ToolKindOther
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
