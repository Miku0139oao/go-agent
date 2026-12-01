package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// 1x1 transparent PNG.
const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// ---------------------------------------------------------------------------
// a real bidirectional ACP client over io.Pipe
// ---------------------------------------------------------------------------

type rpcResponse struct {
	Result json.RawMessage
	Err    *RPCError
}

type testPeer struct {
	t    *testing.T
	inW  *io.PipeWriter // client -> server
	outR *io.PipeReader // server -> client

	notifs  chan RPCMessage
	orphans chan RPCMessage

	writeMu sync.Mutex

	mu      sync.Mutex
	seq     int
	waiters map[string]chan RPCMessage
	errs    []error
	handler func(RPCMessage) (any, *RPCError)
}

func newTestPeer(t *testing.T, backend Backend) *testPeer {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srv := NewServer(backend, c2sR, s2cW, io.Discard)

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()

	p := &testPeer{
		t:       t,
		inW:     c2sW,
		outR:    s2cR,
		notifs:  make(chan RPCMessage, 256),
		orphans: make(chan RPCMessage, 32),
		waiters: make(map[string]chan RPCMessage),
	}
	go p.readLoop()

	t.Cleanup(func() {
		cancel()
		_ = c2sW.Close()
		_ = s2cR.Close()
		select {
		case err := <-serveErr:
			if err != nil {
				t.Errorf("Serve returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Serve did not return after shutdown")
		}
		p.mu.Lock()
		errs := append([]error(nil), p.errs...)
		p.mu.Unlock()
		for _, err := range errs {
			t.Errorf("client reader: %v", err)
		}
	})
	return p
}

func (p *testPeer) noteError(err error) {
	p.mu.Lock()
	p.errs = append(p.errs, err)
	p.mu.Unlock()
}

func (p *testPeer) readLoop() {
	br := bufio.NewReader(p.outR)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			p.handleLine(trimmed)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				p.noteError(err)
			}
			return
		}
	}
}

func (p *testPeer) handleLine(line []byte) {
	if len(line) == 0 {
		return
	}
	var msg RPCMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		p.noteError(fmt.Errorf("bad server frame %q: %w", line, err))
		return
	}
	switch {
	case msg.Method == "" && len(msg.ID) > 0:
		key := rpcIDKey(msg.ID)
		p.mu.Lock()
		ch := p.waiters[key]
		delete(p.waiters, key)
		p.mu.Unlock()
		if ch != nil {
			ch <- msg
			return
		}
		p.pushOrphan(msg)
	case msg.Method != "" && len(msg.ID) == 0:
		select {
		case p.notifs <- msg:
		default:
			p.noteError(errors.New("notification buffer overflow"))
		}
	case msg.Method != "":
		go p.handleServerRequest(msg)
	default:
		p.pushOrphan(msg)
	}
}

func (p *testPeer) handleServerRequest(msg RPCMessage) {
	p.mu.Lock()
	handler := p.handler
	p.mu.Unlock()
	if handler == nil {
		p.respond(msg.ID, nil, &RPCError{Code: ErrCodeMethodNotFound, Message: "no client handler"})
		return
	}
	result, rpcErr := handler(msg)
	p.respond(msg.ID, result, rpcErr)
}

func (p *testPeer) pushOrphan(msg RPCMessage) {
	select {
	case p.orphans <- msg:
	default:
		p.noteError(errors.New("orphan buffer overflow"))
	}
}

func (p *testPeer) setHandler(handler func(RPCMessage) (any, *RPCError)) {
	p.mu.Lock()
	p.handler = handler
	p.mu.Unlock()
}

func (p *testPeer) writeJSON(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		p.noteError(fmt.Errorf("marshal client frame: %w", err))
		return
	}
	p.writeRaw(string(data) + "\n")
}

func (p *testPeer) writeRaw(s string) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, _ = io.WriteString(p.inW, s) // errors surface when the pipe closes
}

func (p *testPeer) nextID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	return fmt.Sprintf("client-req-%d", p.seq)
}

func (p *testPeer) callAsync(method string, params any) <-chan rpcResponse {
	id := p.nextID()
	waiter := make(chan RPCMessage, 1)
	p.mu.Lock()
	p.waiters[id] = waiter
	p.mu.Unlock()

	p.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})

	out := make(chan rpcResponse, 1)
	go func() {
		msg := <-waiter
		out <- rpcResponse{Result: msg.Result, Err: msg.Error}
	}()
	return out
}

func (p *testPeer) call(method string, params any) (json.RawMessage, *RPCError) {
	p.t.Helper()
	select {
	case resp := <-p.callAsync(method, params):
		return resp.Result, resp.Err
	case <-time.After(5 * time.Second):
		p.t.Fatalf("timed out waiting for %s response", method)
		return nil, nil
	}
}

func (p *testPeer) sendNotification(method string, params any) {
	p.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (p *testPeer) respond(id json.RawMessage, result any, rpcErr *RPCError) {
	frame := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
	}
	if rpcErr != nil {
		frame["error"] = rpcErr
	} else {
		if result == nil {
			result = struct{}{}
		}
		frame["result"] = result
	}
	p.writeJSON(frame)
}

func (p *testPeer) nextNotification() (RPCMessage, bool) {
	select {
	case msg := <-p.notifs:
		return msg, true
	case <-time.After(5 * time.Second):
		return RPCMessage{}, false
	}
}

func (p *testPeer) nextOrphan() (RPCMessage, bool) {
	select {
	case msg := <-p.orphans:
		return msg, true
	case <-time.After(5 * time.Second):
		return RPCMessage{}, false
	}
}

// wireUpdate is the test-side decoding of a session/update notification.
type wireUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		ToolCallID    string          `json:"toolCallId"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
		RawInput      json.RawMessage `json:"rawInput"`
	} `json:"update"`
}

func expectNotification(t *testing.T, p *testPeer) wireUpdate {
	t.Helper()
	msg, ok := p.nextNotification()
	if !ok {
		t.Fatal("timed out waiting for session/update notification")
	}
	if msg.Method != "session/update" {
		t.Fatalf("notification method = %q, want session/update", msg.Method)
	}
	var u wireUpdate
	if err := json.Unmarshal(msg.Params, &u); err != nil {
		t.Fatalf("decode session/update: %v", err)
	}
	return u
}

func expectUpdate(t *testing.T, p *testPeer, kind string) wireUpdate {
	t.Helper()
	u := expectNotification(t, p)
	if u.Update.SessionUpdate != kind {
		t.Fatalf("update kind = %q, want %q (raw: %+v)", u.Update.SessionUpdate, kind, u.Update)
	}
	return u
}

func contentText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var c struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("decode content block: %v (raw %s)", err, raw)
	}
	if c.Type != ContentTypeText {
		t.Fatalf("content type = %q, want text", c.Type)
	}
	return c.Text
}

func requireOK(t *testing.T, rpcErr *RPCError) {
	t.Helper()
	if rpcErr != nil {
		t.Fatalf("unexpected RPC error %d: %s", rpcErr.Code, rpcErr.Message)
	}
}

func mustUnmarshal(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("empty result payload")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %T: %v (raw %s)", v, err, raw)
	}
}

func (p *testPeer) mustInitialize(t *testing.T) InitializeResult {
	t.Helper()
	res, rpcErr := p.call("initialize", InitializeParams{ProtocolVersion: 1})
	requireOK(t, rpcErr)
	var init InitializeResult
	mustUnmarshal(t, res, &init)
	return init
}

// ---------------------------------------------------------------------------
// fake backend / session
// ---------------------------------------------------------------------------

type fakeBackend struct {
	newFn  func(ctx context.Context, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error)
	loadFn func(ctx context.Context, sessionID, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error)
}

func (b *fakeBackend) NewSession(ctx context.Context, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error) {
	if b.newFn == nil {
		return nil, errors.New("fakeBackend: NewSession not configured")
	}
	return b.newFn(ctx, cwd, mcp, ask)
}

func (b *fakeBackend) LoadSession(ctx context.Context, sessionID, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error) {
	if b.loadFn == nil {
		return nil, errors.New("fakeBackend: LoadSession not configured")
	}
	return b.loadFn(ctx, sessionID, cwd, mcp, ask)
}

type fakeSession struct {
	id string

	mu      sync.Mutex
	mode    string
	model   string
	history []HistoryEntry
	ask     PermissionFunc
	runFn   func(ctx context.Context, in PromptInput, sink func(TurnEvent), ask PermissionFunc) error
}

func (s *fakeSession) ID() string { return s.id }

func (s *fakeSession) CurrentMode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == "" {
		return ModeDefault
	}
	return s.mode
}

func (s *fakeSession) SetMode(modeID string) error {
	s.mu.Lock()
	s.mode = modeID
	s.mu.Unlock()
	return nil
}

func (s *fakeSession) SetModel(_ context.Context, modelID string) error {
	s.mu.Lock()
	s.model = modelID
	s.mu.Unlock()
	return nil
}

func (s *fakeSession) History(_ context.Context) ([]HistoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HistoryEntry(nil), s.history...), nil
}

func (s *fakeSession) RunPrompt(ctx context.Context, in PromptInput, sink func(TurnEvent)) error {
	s.mu.Lock()
	run := s.runFn
	ask := s.ask
	s.mu.Unlock()
	if run == nil {
		return nil
	}
	return run(ctx, in, sink, ask)
}

func (s *fakeSession) setAsk(ask PermissionFunc) {
	s.mu.Lock()
	s.ask = ask
	s.mu.Unlock()
}

func (s *fakeSession) setRun(run func(ctx context.Context, in PromptInput, sink func(TurnEvent), ask PermissionFunc) error) {
	s.mu.Lock()
	s.runFn = run
	s.mu.Unlock()
}

func (s *fakeSession) modeAndModel() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode, s.model
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

func TestInitializeAuthenticateAndPrompt(t *testing.T) {
	var got PromptInput
	session := &fakeSession{id: "sess-1"}
	session.setRun(func(_ context.Context, in PromptInput, sink func(TurnEvent), _ PermissionFunc) error {
		got = in
		sink(TurnEvent{Type: EventThinkingDelta, Text: "planning"})
		sink(TurnEvent{Type: EventTextDelta, Text: "Hello "})
		sink(TurnEvent{Type: EventTextDelta, Text: "world"})
		sink(TurnEvent{Type: EventToolStart, ToolCallID: "call-1", ToolName: "terminal", ToolArgs: `{"command":"ls -la"}`})
		sink(TurnEvent{Type: EventToolEnd, ToolCallID: "call-1", ToolName: "terminal", Output: "file.txt"})
		return nil
	})
	backend := &fakeBackend{newFn: func(_ context.Context, _ string, _ []MCPServerSpec, ask PermissionFunc) (Session, error) {
		session.setAsk(ask)
		return session, nil
	}}
	p := newTestPeer(t, backend)

	init := p.mustInitialize(t)
	if init.ProtocolVersion != ProtocolVersion {
		t.Errorf("protocolVersion = %d, want %d", init.ProtocolVersion, ProtocolVersion)
	}
	if init.AgentInfo.Name != AgentName || init.AgentInfo.Title != AgentName || init.AgentInfo.Version != AgentVersion {
		t.Errorf("agentInfo = %+v", init.AgentInfo)
	}
	if !init.AgentCapabilities.LoadSession {
		t.Error("agentCapabilities.loadSession = false, want true")
	}
	pc := init.AgentCapabilities.PromptCapabilities
	if pc == nil || !pc.Image || !pc.EmbeddedContext {
		t.Errorf("promptCapabilities = %+v, want image+embeddedContext", pc)
	}
	if init.AuthMethods == nil || len(init.AuthMethods) != 0 {
		t.Errorf("authMethods = %#v, want empty array", init.AuthMethods)
	}

	res, rpcErr := p.call("authenticate", AuthenticateParams{MethodID: "none"})
	requireOK(t, rpcErr)
	if strings.TrimSpace(string(res)) != "{}" {
		t.Errorf("authenticate result = %s, want {}", res)
	}

	res, rpcErr = p.call("session/new", SessionNewParams{Cwd: "C:/work", MCPServers: []MCPServerSpec{}})
	requireOK(t, rpcErr)
	var newRes SessionNewResult
	mustUnmarshal(t, res, &newRes)
	if newRes.SessionID != "sess-1" {
		t.Errorf("sessionId = %q, want sess-1", newRes.SessionID)
	}
	if newRes.Modes == nil || newRes.Modes.CurrentModeID != ModeDefault || len(newRes.Modes.AvailableModes) == 0 {
		t.Errorf("modes = %+v", newRes.Modes)
	}

	pngBytes, err := base64.StdEncoding.DecodeString(pngBase64)
	if err != nil {
		t.Fatalf("decode test PNG: %v", err)
	}
	res, rpcErr = p.call("session/prompt", SessionPromptParams{
		SessionID: "sess-1",
		Prompt: []ContentBlock{
			{Type: ContentTypeText, Text: "hello from client"},
			{Type: ContentTypeImage, MIMEType: "image/png", Data: pngBase64},
			{Type: ContentTypeResource, Resource: &EmbeddedResource{
				URI: "file:///repo/main.go", MIMEType: "text/x-go", Text: "package main",
			}},
		},
	})
	requireOK(t, rpcErr)
	var promptRes SessionPromptResult
	mustUnmarshal(t, res, &promptRes)
	if promptRes.StopReason != StopEndTurn {
		t.Errorf("stopReason = %q, want %q", promptRes.StopReason, StopEndTurn)
	}

	if !strings.Contains(got.Text, "hello from client") {
		t.Errorf("PromptInput.Text = %q, want text block", got.Text)
	}
	if !strings.Contains(got.Text, "package main") {
		t.Errorf("PromptInput.Text = %q, want embedded resource text", got.Text)
	}
	if len(got.Images) != 1 {
		t.Fatalf("PromptInput.Images = %d, want 1", len(got.Images))
	}
	if got.Images[0].MIMEType != "image/png" {
		t.Errorf("image mimeType = %q", got.Images[0].MIMEType)
	}
	if !bytes.Equal(got.Images[0].Data, pngBytes) {
		t.Errorf("image data mismatch: got %d bytes, want %d", len(got.Images[0].Data), len(pngBytes))
	}
	if len(got.Resources) != 1 || got.Resources[0].URI != "file:///repo/main.go" || got.Resources[0].Text != "package main" {
		t.Errorf("PromptInput.Resources = %+v", got.Resources)
	}

	u := expectUpdate(t, p, UpdateAgentThoughtChunk)
	if u.SessionID != "sess-1" {
		t.Errorf("thought chunk sessionId = %q", u.SessionID)
	}
	if text := contentText(t, u.Update.Content); text != "planning" {
		t.Errorf("thought chunk text = %q, want planning", text)
	}

	u = expectUpdate(t, p, UpdateAgentMessageChunk)
	if text := contentText(t, u.Update.Content); text != "Hello " {
		t.Errorf("message chunk text = %q, want %q", text, "Hello ")
	}
	u = expectUpdate(t, p, UpdateAgentMessageChunk)
	if text := contentText(t, u.Update.Content); text != "world" {
		t.Errorf("message chunk text = %q, want world", text)
	}

	u = expectUpdate(t, p, UpdateToolCall)
	if u.Update.ToolCallID != "call-1" || u.Update.Title != "terminal" {
		t.Errorf("tool_call = %+v", u.Update)
	}
	if u.Update.Kind != ToolKindExecute {
		t.Errorf("tool kind = %q, want execute", u.Update.Kind)
	}
	if u.Update.Status != ToolStatusInProgress {
		t.Errorf("tool status = %q, want in_progress", u.Update.Status)
	}
	var rawInput struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(u.Update.RawInput, &rawInput); err != nil || rawInput.Command != "ls -la" {
		t.Errorf("tool rawInput = %s (err %v), want command ls -la", u.Update.RawInput, err)
	}

	u = expectUpdate(t, p, UpdateToolCallUpdate)
	if u.Update.ToolCallID != "call-1" || u.Update.Status != ToolStatusCompleted {
		t.Errorf("tool_call_update = %+v", u.Update)
	}
	var contents []struct {
		Type    string `json:"type"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(u.Update.Content, &contents); err != nil {
		t.Fatalf("decode tool content: %v", err)
	}
	if len(contents) != 1 || contents[0].Type != ToolContentTypeContent ||
		contents[0].Content.Type != ContentTypeText || contents[0].Content.Text != "file.txt" {
		t.Errorf("tool content = %+v", contents)
	}
}

func TestSessionLoadReplaysHistory(t *testing.T) {
	session := &fakeSession{
		id:      "loaded-1",
		history: []HistoryEntry{{Role: "user", Text: "earlier question"}, {Role: "assistant", Text: "earlier answer"}},
	}
	var seenID, seenCwd string
	var seenServers []MCPServerSpec
	backend := &fakeBackend{loadFn: func(_ context.Context, sessionID, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error) {
		seenID, seenCwd, seenServers = sessionID, cwd, mcp
		session.setAsk(ask)
		return session, nil
	}}
	p := newTestPeer(t, backend)
	p.mustInitialize(t)

	res, rpcErr := p.call("session/load", SessionLoadParams{
		SessionID:  "loaded-1",
		Cwd:        "C:/repo",
		MCPServers: []MCPServerSpec{{Type: "stdio", Name: "mcp", Command: "mcp-server"}},
	})
	requireOK(t, rpcErr)
	var loadRes SessionLoadResult
	mustUnmarshal(t, res, &loadRes)
	if loadRes.Modes == nil || loadRes.Modes.CurrentModeID != ModeDefault {
		t.Errorf("load modes = %+v", loadRes.Modes)
	}
	if seenID != "loaded-1" || seenCwd != "C:/repo" {
		t.Errorf("LoadSession args = (%q, %q)", seenID, seenCwd)
	}
	if len(seenServers) != 1 || seenServers[0].Command != "mcp-server" {
		t.Errorf("LoadSession mcpServers = %+v", seenServers)
	}

	u := expectUpdate(t, p, UpdateUserMessageChunk)
	if u.SessionID != "loaded-1" || contentText(t, u.Update.Content) != "earlier question" {
		t.Errorf("user replay = %+v", u)
	}
	u = expectUpdate(t, p, UpdateAgentMessageChunk)
	if u.SessionID != "loaded-1" || contentText(t, u.Update.Content) != "earlier answer" {
		t.Errorf("agent replay = %+v", u)
	}

	// The loaded session is live and addressable.
	_, rpcErr = p.call("session/set_mode", SessionSetModeParams{SessionID: "loaded-1", ModeID: "plan"})
	requireOK(t, rpcErr)
}

func TestPermissionDecisionVariants(t *testing.T) {
	cases := []struct {
		name   string
		result any
		want   string
	}{
		{
			name:   "spec allow_once",
			result: map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}},
			want:   string(DecisionAllowOnce),
		},
		{
			name:   "spec allow_always",
			result: map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow_always"}},
			want:   string(DecisionAllowAlways),
		},
		{
			name:   "spec reject_once",
			result: map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "reject_once"}},
			want:   string(DecisionDeny),
		},
		{
			name:   "spec cancelled",
			result: map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
			want:   string(DecisionDeny),
		},
		{
			name:   "legacy flat allow_once",
			result: map[string]any{"optionId": "allow_once"},
			want:   string(DecisionAllowOnce),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			sid := "perm-" + strings.ReplaceAll(tc.name, " ", "-")
			session := &fakeSession{id: sid}
			session.setRun(func(ctx context.Context, _ PromptInput, sink func(TurnEvent), ask PermissionFunc) error {
				decision, err := ask(ctx, PermissionRequest{
					ToolCallID: "tc-1",
					Title:      "terminal",
					Command:    "ls -la",
					Reason:     "inspect files",
				})
				if err != nil {
					return err
				}
				sink(TurnEvent{Type: EventTextDelta, Text: "decision:" + string(decision)})
				return nil
			})
			backend := &fakeBackend{newFn: func(_ context.Context, _ string, _ []MCPServerSpec, ask PermissionFunc) (Session, error) {
				session.setAsk(ask)
				return session, nil
			}}
			p := newTestPeer(t, backend)
			p.mustInitialize(t)

			var gotParams RequestPermissionParams
			var gotReqID string
			var paramsMu sync.Mutex
			p.setHandler(func(msg RPCMessage) (any, *RPCError) {
				if msg.Method != "session/request_permission" {
					return nil, &RPCError{Code: ErrCodeMethodNotFound, Message: "unexpected method " + msg.Method}
				}
				var params RequestPermissionParams
				if err := json.Unmarshal(msg.Params, &params); err != nil {
					return nil, &RPCError{Code: ErrCodeInternal, Message: err.Error()}
				}
				paramsMu.Lock()
				gotParams = params
				gotReqID = rpcIDKey(msg.ID)
				paramsMu.Unlock()
				return tc.result, nil
			})

			_, rpcErr := p.call("session/new", SessionNewParams{Cwd: "C:/work"})
			requireOK(t, rpcErr)

			res, rpcErr := p.call("session/prompt", SessionPromptParams{
				SessionID: sid,
				Prompt:    []ContentBlock{{Type: ContentTypeText, Text: "please run ls"}},
			})
			requireOK(t, rpcErr)
			var promptRes SessionPromptResult
			mustUnmarshal(t, res, &promptRes)
			if promptRes.StopReason != StopEndTurn {
				t.Errorf("stopReason = %q, want end_turn", promptRes.StopReason)
			}

			u := expectUpdate(t, p, UpdateAgentMessageChunk)
			if text := contentText(t, u.Update.Content); text != "decision:"+tc.want {
				t.Errorf("decision chunk = %q, want decision:%s", text, tc.want)
			}

			paramsMu.Lock()
			params, reqID := gotParams, gotReqID
			paramsMu.Unlock()
			if !strings.HasPrefix(reqID, "agent-req-") {
				t.Errorf("outbound request id = %q, want agent-req-*", reqID)
			}
			if params.SessionID != sid {
				t.Errorf("permission sessionId = %q, want %q", params.SessionID, sid)
			}
			if params.ToolCall.ToolCallID != "tc-1" || params.ToolCall.Title != "terminal" {
				t.Errorf("permission toolCall = %+v", params.ToolCall)
			}
			if len(params.Options) != 3 {
				t.Fatalf("permission options = %+v, want 3", params.Options)
			}
			wantOptions := []PermissionOption{
				{OptionID: OptionAllowOnce, Name: "Allow Once", Kind: OptionAllowOnce},
				{OptionID: OptionAllowAlways, Name: "Allow for Session", Kind: OptionAllowAlways},
				{OptionID: OptionRejectOnce, Name: "Reject", Kind: OptionRejectOnce},
			}
			if fmt.Sprint(params.Options) != fmt.Sprint(wantOptions) {
				t.Errorf("permission options = %+v, want %+v", params.Options, wantOptions)
			}
		})
	}
}

func TestConcurrentCancelInterruptsTurn(t *testing.T) {
	started := make(chan struct{}, 1)
	session := &fakeSession{id: "cancel-1"}
	session.setRun(func(ctx context.Context, _ PromptInput, sink func(TurnEvent), _ PermissionFunc) error {
		sink(TurnEvent{Type: EventThinkingDelta, Text: "working"})
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("turn was not cancelled")
		}
	})
	backend := &fakeBackend{newFn: func(_ context.Context, _ string, _ []MCPServerSpec, ask PermissionFunc) (Session, error) {
		session.setAsk(ask)
		return session, nil
	}}
	p := newTestPeer(t, backend)
	p.mustInitialize(t)
	_, rpcErr := p.call("session/new", SessionNewParams{Cwd: "C:/work"})
	requireOK(t, rpcErr)

	respCh := p.callAsync("session/prompt", SessionPromptParams{
		SessionID: "cancel-1",
		Prompt:    []ContentBlock{{Type: ContentTypeText, Text: "do something long"}},
	})

	u := expectUpdate(t, p, UpdateAgentThoughtChunk)
	if contentText(t, u.Update.Content) != "working" {
		t.Errorf("thought chunk = %+v", u)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("RunPrompt did not start")
	}

	// The read loop must stay responsive while a turn is running.
	_, rpcErr = p.call("session/set_model", SessionSetModelParams{SessionID: "cancel-1", ModelID: "model-during-turn"})
	requireOK(t, rpcErr)

	p.sendNotification("session/cancel", SessionCancelParams{SessionID: "cancel-1"})

	select {
	case resp := <-respCh:
		requireOK(t, resp.Err)
		var promptRes SessionPromptResult
		mustUnmarshal(t, resp.Result, &promptRes)
		if promptRes.StopReason != StopCancelled {
			t.Fatalf("stopReason = %q, want cancelled", promptRes.StopReason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session/cancel did not interrupt the turn")
	}

	_, model := session.modeAndModel()
	if model != "model-during-turn" {
		t.Errorf("model = %q, want model-during-turn", model)
	}

	// The session's turn slot is free again.
	session.setRun(func(_ context.Context, _ PromptInput, sink func(TurnEvent), _ PermissionFunc) error {
		sink(TurnEvent{Type: EventTextDelta, Text: "done"})
		return nil
	})
	res, rpcErr := p.call("session/prompt", SessionPromptParams{
		SessionID: "cancel-1",
		Prompt:    []ContentBlock{{Type: ContentTypeText, Text: "again"}},
	})
	requireOK(t, rpcErr)
	var second SessionPromptResult
	mustUnmarshal(t, res, &second)
	if second.StopReason != StopEndTurn {
		t.Errorf("second stopReason = %q, want end_turn", second.StopReason)
	}
	if u := expectUpdate(t, p, UpdateAgentMessageChunk); contentText(t, u.Update.Content) != "done" {
		t.Errorf("second turn update = %+v", u)
	}
}

func TestSetModeModelErrorsMalformedAndLargePrompt(t *testing.T) {
	session := &fakeSession{id: "sess-big"}
	sizes := make(chan int, 1)
	session.setRun(func(_ context.Context, in PromptInput, sink func(TurnEvent), _ PermissionFunc) error {
		n := -1
		if len(in.Images) > 0 {
			n = len(in.Images[0].Data)
		}
		sizes <- n
		sink(TurnEvent{Type: EventTextDelta, Text: "big-ok"})
		return nil
	})
	backend := &fakeBackend{newFn: func(_ context.Context, _ string, _ []MCPServerSpec, ask PermissionFunc) (Session, error) {
		session.setAsk(ask)
		return session, nil
	}}
	p := newTestPeer(t, backend)
	p.mustInitialize(t)

	// Unknown session is an invalid-params error.
	_, rpcErr := p.call("session/prompt", SessionPromptParams{SessionID: "ghost"})
	if rpcErr == nil || rpcErr.Code != ErrCodeInvalidParams {
		t.Errorf("unknown session error = %v, want %d", rpcErr, ErrCodeInvalidParams)
	}

	_, rpcErr = p.call("session/new", SessionNewParams{Cwd: "C:/work"})
	requireOK(t, rpcErr)

	_, rpcErr = p.call("session/set_mode", SessionSetModeParams{SessionID: "sess-big", ModeID: "plan"})
	requireOK(t, rpcErr)
	_, rpcErr = p.call("session/set_model", SessionSetModelParams{SessionID: "sess-big", ModelID: "model-x"})
	requireOK(t, rpcErr)
	mode, model := session.modeAndModel()
	if mode != "plan" || model != "model-x" {
		t.Errorf("mode/model = (%q, %q), want (plan, model-x)", mode, model)
	}

	// Unknown method.
	_, rpcErr = p.call("does/not/exist", struct{}{})
	if rpcErr == nil || rpcErr.Code != ErrCodeMethodNotFound {
		t.Errorf("unknown method error = %v, want %d", rpcErr, ErrCodeMethodNotFound)
	}

	// Malformed JSON frame -> parse error with null id.
	p.writeRaw("{this is not json\n")
	orphan, ok := p.nextOrphan()
	if !ok {
		t.Fatal("no response to malformed frame")
	}
	if string(orphan.ID) != "null" {
		t.Errorf("parse error id = %s, want null", orphan.ID)
	}
	if orphan.Error == nil || orphan.Error.Code != ErrCodeParse {
		t.Errorf("parse error = %v, want code %d", orphan.Error, ErrCodeParse)
	}

	// A >100KB base64 image must survive the NDJSON frame path.
	blob := make([]byte, 150*1024)
	for i := range blob {
		blob[i] = byte((i * 31) % 251)
	}
	encoded := base64.StdEncoding.EncodeToString(blob)
	res, rpcErr := p.call("session/prompt", SessionPromptParams{
		SessionID: "sess-big",
		Prompt: []ContentBlock{
			{Type: ContentTypeText, Text: "big image"},
			{Type: ContentTypeImage, MIMEType: "image/png", Data: encoded},
		},
	})
	requireOK(t, rpcErr)
	var promptRes SessionPromptResult
	mustUnmarshal(t, res, &promptRes)
	if promptRes.StopReason != StopEndTurn {
		t.Errorf("stopReason = %q, want end_turn", promptRes.StopReason)
	}

	select {
	case n := <-sizes:
		if n != len(blob) {
			t.Errorf("decoded image size = %d, want %d", n, len(blob))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session did not observe the large image prompt")
	}
	if u := expectUpdate(t, p, UpdateAgentMessageChunk); contentText(t, u.Update.Content) != "big-ok" {
		t.Errorf("large prompt update = %+v", u)
	}
}
