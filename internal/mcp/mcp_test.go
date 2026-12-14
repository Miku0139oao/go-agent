package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const echoSchemaJSON = `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`

func echoTool() *sdk.Tool {
	var schema map[string]any
	_ = json.Unmarshal([]byte(echoSchemaJSON), &schema)
	return &sdk.Tool{
		Name:        "echo",
		Description: "Echo text back",
		InputSchema: schema,
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}
}

func echoHandler(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
		return nil, err
	}
	return &sdk.CallToolResult{
		Content: []sdk.Content{&sdk.TextContent{Text: "echo: " + args.Text}},
	}, nil
}

func boomTool() *sdk.Tool {
	return &sdk.Tool{
		Name:        "boom",
		Description: "Always fails",
		InputSchema: map[string]any{"type": "object"},
	}
}

func boomHandler(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
	return &sdk.CallToolResult{
		Content: []sdk.Content{&sdk.TextContent{Text: "boom failure"}},
		IsError: true,
	}, nil
}

// connectInMemory starts a test MCP server and connects a Manager to it via
// the SDK's in-memory transports.
func connectInMemory(t *testing.T, mgr *Manager, serverName string) {
	t.Helper()
	ctx := context.Background()

	srv := sdk.NewServer(&sdk.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	srv.AddTool(echoTool(), echoHandler)
	srv.AddTool(boomTool(), boomHandler)

	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("connect server: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	if err := mgr.ConnectTransport(ctx, serverName, clientTransport); err != nil {
		t.Fatalf("ConnectTransport: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
}

func TestManagerDiscoverWrapExecute(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager()
	connectInMemory(t, mgr, "demo")

	tools := mgr.Tools()
	if len(tools) != 2 {
		t.Fatalf("discovered %d tools, want 2", len(tools))
	}
	if got := tools[0].Name(); got != "mcp_demo_boom" {
		t.Fatalf("tools[0] = %q, want mcp_demo_boom", got)
	}
	if got := tools[1].Name(); got != "mcp_demo_echo" {
		t.Fatalf("tools[1] = %q, want mcp_demo_echo", got)
	}

	var echo interface {
		Name() string
		Description() string
		ParametersSchema() map[string]any
		Execute(context.Context, json.RawMessage) (string, error)
	}
	for _, candidate := range tools {
		if candidate.Name() == "mcp_demo_echo" {
			echo = candidate
		}
	}
	if echo == nil {
		t.Fatal("echo tool not wrapped")
	}
	if echo.Description() != "Echo text back" {
		t.Fatalf("description not forwarded: %q", echo.Description())
	}
	schema := echo.ParametersSchema()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema properties not forwarded: %#v", schema)
	}
	if _, ok := props["text"]; !ok {
		t.Fatalf("schema is missing the text property: %#v", schema)
	}

	if !isReadOnlyTool(echo) {
		t.Fatal("readOnlyHint was not forwarded")
	}

	out, err := echo.Execute(ctx, json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "echo: hi" {
		t.Fatalf("Execute output = %q", out)
	}

	// The no-argument tool still works when args are absent.
	var boom interface {
		Execute(context.Context, json.RawMessage) (string, error)
	}
	for _, candidate := range tools {
		if candidate.Name() == "mcp_demo_boom" {
			boom = candidate
		}
	}
	if boom == nil {
		t.Fatal("boom tool not wrapped")
	}
	if isReadOnlyTool(boom) {
		t.Fatal("boom tool should not be read-only")
	}
	if _, err := boom.Execute(ctx, nil); err == nil {
		t.Fatal("expected error result from boom tool")
	} else if !strings.Contains(err.Error(), "boom failure") {
		t.Fatalf("error does not include server detail: %v", err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := len(mgr.Tools()); got != 0 {
		t.Fatalf("Tools() after Close = %d", got)
	}
	if _, err := echo.Execute(ctx, json.RawMessage(`{"text":"after close"}`)); err == nil {
		t.Fatal("Execute after Close unexpectedly succeeded")
	}
}

// require_user_bearer: tools that write per-user state must fail closed when
// the call would fall back to the server's shared Authorization header, and
// run normally once the turn supplies the user's own bearer token.
func TestRequireUserBearerGuardsSharedCredentialTools(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager()
	connectInMemory(t, mgr, "shop")

	var echo *remoteTool
	for _, tl := range mgr.Tools() {
		if rt, ok := tl.(*remoteTool); ok && rt.name == "mcp_shop_echo" {
			rt.requireUserBearer = true
			echo = rt
		}
	}
	if echo == nil {
		t.Fatal("echo tool not wrapped as remoteTool")
	}

	// No per-request bearer: both the direct tool entry point and the
	// manager's live path (used by lazy mcp_call) reject without dialing.
	if _, err := echo.Execute(ctx, json.RawMessage(`{"text":"hi"}`)); !errors.Is(err, errUserBearerRequired) {
		t.Fatalf("Execute without bearer err = %v, want errUserBearerRequired", err)
	}
	if _, err := mgr.callTool(ctx, "mcp_shop_echo", json.RawMessage(`{"text":"hi"}`)); !errors.Is(err, errUserBearerRequired) {
		t.Fatalf("callTool without bearer err = %v, want errUserBearerRequired", err)
	}

	// A turn carrying the linked user's own token runs the tool.
	userCtx := WithBearer(ctx, "user-token")
	if out, err := echo.Execute(userCtx, json.RawMessage(`{"text":"hi"}`)); err != nil || out != "echo: hi" {
		t.Fatalf("Execute with bearer = %q, %v", out, err)
	}
	if out, err := mgr.callTool(userCtx, "mcp_shop_echo", json.RawMessage(`{"text":"hi"}`)); err != nil || out != "echo: hi" {
		t.Fatalf("callTool with bearer = %q, %v", out, err)
	}

	// Config matching accepts either the remote name or the exposed name.
	if !matchesAnyPattern([]string{"tos_remember"}, "tos_remember", "mcp_shop_tos_remember") {
		t.Fatal("remote name should match require_user_bearer")
	}
	if !matchesAnyPattern([]string{"mcp_shop_tos_*"}, "tos_remember", "mcp_shop_tos_remember") {
		t.Fatal("exposed name should match require_user_bearer")
	}
	if matchesAnyPattern([]string{"tos_remember"}, "tos_recall", "mcp_shop_tos_recall") {
		t.Fatal("unrelated tool must not match require_user_bearer")
	}
}

func isReadOnlyTool(v any) bool {
	if ro, ok := v.(interface{ IsReadOnly() bool }); ok {
		return ro.IsReadOnly()
	}
	return false
}

func TestManagerNameSanitization(t *testing.T) {
	mgr := NewManager()
	connectInMemory(t, mgr, "My Server.v2")
	names := make([]string, 0, len(mgr.Tools()))
	for _, tool := range mgr.Tools() {
		names = append(names, tool.Name())
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "mcp_My_Server_v2_echo") {
		t.Fatalf("sanitized tool names = %q", joined)
	}
	if mgr.ServerNames()[0] != "My Server.v2" {
		t.Fatalf("ServerNames = %v", mgr.ServerNames())
	}
}

func TestManagerConnectAllPartialFailure(t *testing.T) {
	mgr := NewManager()
	missing := filepath.Join(os.TempDir(), "go-agent-definitely-missing-binary-xyz")
	errs := mgr.ConnectAll(context.Background(), []ServerConfig{
		{Name: "bad-transport", Transport: "carrier-pigeon"},
		{Name: "missing-binary", Transport: "stdio", Command: missing},
	})
	if len(errs) != 2 {
		t.Fatalf("ConnectAll returned %d errors, want 2: %v", len(errs), errs)
	}
	if len(mgr.Tools()) != 0 {
		t.Fatalf("failed servers leaked tools: %v", mgr.Tools())
	}
	if got := len(mgr.ServerNames()); got != 0 {
		t.Fatalf("failed servers were registered: %v", mgr.ServerNames())
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestTransportForValidation(t *testing.T) {
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "stdio"}, nil); err == nil {
		t.Fatal("stdio without command was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "http"}, nil); err == nil {
		t.Fatal("http without url was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "why"}, nil); err == nil {
		t.Fatal("unknown transport was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", URL: "https://example.com/mcp"}, nil); err != nil {
		t.Fatalf("http transport inferred from URL failed: %v", err)
	}
}

// staticMCPEnv is a test EnvResolver that appends one runtime-only value.
type staticMCPEnv struct{ kv string }

func (e staticMCPEnv) ChildEnv(base []string) []string {
	return append(append([]string(nil), base...), e.kv)
}

// TestTransportForStdioUsesRuntimeEnv pins the MCP stdio spawn site: the child
// environment is the runtime resolver's environment plus the server's own env,
// with the server's entries winning.
func TestTransportForStdioUsesRuntimeEnv(t *testing.T) {
	transport, err := transportFor(ServerConfig{
		Name:    "x",
		Command: "some-mcp-server",
		Env:     map[string]string{"FROM_SERVER": "server-value"},
	}, staticMCPEnv{kv: "FROM_RUNTIME=runtime-value"})
	if err != nil {
		t.Fatalf("transportFor: %v", err)
	}
	cmdTransport, ok := transport.(*sdk.CommandTransport)
	if !ok {
		t.Fatalf("transport type = %T", transport)
	}
	joined := strings.Join(cmdTransport.Command.Env, "\n")
	if !strings.Contains(joined, "FROM_RUNTIME=runtime-value") {
		t.Fatalf("stdio env missing the runtime value: %v", cmdTransport.Command.Env)
	}
	if !strings.Contains(joined, "FROM_SERVER=server-value") {
		t.Fatalf("stdio env missing the server value: %v", cmdTransport.Command.Env)
	}
}

func TestIsNetworkTransport(t *testing.T) {
	cases := []struct {
		cfg  ServerConfig
		want bool
	}{
		{ServerConfig{Transport: "http", URL: "https://x"}, true},
		{ServerConfig{URL: "https://x"}, true}, // inferred
		{ServerConfig{Transport: "stdio", Command: "srv"}, false},
		{ServerConfig{Command: "srv"}, false},
		{ServerConfig{Transport: "sse", URL: "https://x"}, true},
		{ServerConfig{Transport: "streamable-http", URL: "https://x"}, true},
		{ServerConfig{Transport: "streamable", URL: "https://x"}, true},
	}
	for i, tc := range cases {
		if got := IsNetworkTransport(tc.cfg); got != tc.want {
			t.Fatalf("case %d: IsNetworkTransport(%+v) = %v, want %v", i, tc.cfg, got, tc.want)
		}
	}
}

func TestHeaderTransport(t *testing.T) {
	var got http.Header
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
	})
	ht := &headerTransport{base: base, headers: map[string]string{"Authorization": "Bearer test"}}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ht.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got.Get("Authorization") != "Bearer test" {
		t.Fatalf("header not injected: %v", got)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("headerTransport mutated the caller's request")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMergedEnv(t *testing.T) {
	got := mergedEnv([]string{"A=1", "B=2", "MALFORMED"}, map[string]string{"B": "20", "C": "3"})
	joined := strings.Join(got, ",")
	for _, want := range []string{"A=1", "B=20", "C=3"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("mergedEnv = %q, missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "MALFORMED") {
		t.Fatalf("mergedEnv kept a malformed entry: %q", joined)
	}
	if got := mergedEnv([]string{"A=1"}, nil); len(got) != 1 || got[0] != "A=1" {
		t.Fatalf("mergedEnv with no extras = %v", got)
	}
}

func TestToolNameSanitization(t *testing.T) {
	got := toolName("my server/one", "do-it.now")
	want := "mcp_my_server_one_do_it_now"
	if got != want {
		t.Fatalf("toolName = %q, want %q", got, want)
	}
	if sanitizeName("") != "_" {
		t.Fatalf("sanitizeName(\"\") = %q", sanitizeName(""))
	}
}

func TestToolAllowedGlobs(t *testing.T) {
	cfg := ServerConfig{
		Name:    "gh",
		Include: []string{"create_*", "mcp_gh_list_*"},
		Exclude: []string{"*_delete", "mcp_gh_admin"},
	}
	cases := []struct {
		remote string
		want   bool
	}{
		{"create_issue", true},
		{"list_repos", true},
		{"delete_issue", false}, // excluded wins
		{"admin", false},        // excluded by exposed name
		{"get_issue", false},    // not included
	}
	for _, tc := range cases {
		if got := toolAllowed(cfg, tc.remote); got != tc.want {
			t.Errorf("toolAllowed(%q) = %v, want %v", tc.remote, got, tc.want)
		}
	}
	if !toolAllowed(ServerConfig{Name: "x"}, "anything") {
		t.Error("empty include list should allow every tool")
	}
}

func TestLazyToolsSearchDescribeCall(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager()
	connectInMemory(t, mgr, "demo")
	lazy := NewLazyTools(mgr)
	if len(lazy) != 3 {
		t.Fatalf("lazy tools = %d, want 3", len(lazy))
	}
	byName := make(map[string]interface {
		Name() string
		Description() string
		ParametersSchema() map[string]any
		Execute(context.Context, json.RawMessage) (string, error)
	})
	for _, tool := range lazy {
		byName[tool.Name()] = tool
	}

	search := byName["mcp_search"]
	if search == nil {
		t.Fatal("mcp_search missing")
	}
	out, err := search.Execute(ctx, json.RawMessage(`{"query":"echo"}`))
	if err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	if !strings.Contains(out, "mcp_demo_echo") || strings.Contains(out, "mcp_demo_boom") {
		t.Fatalf("search result = %q", out)
	}

	describe := byName["mcp_describe"]
	if describe == nil {
		t.Fatal("mcp_describe missing")
	}
	out, err = describe.Execute(ctx, json.RawMessage(`{"name":"mcp_demo_echo"}`))
	if err != nil {
		t.Fatalf("mcp_describe: %v", err)
	}
	if !strings.Contains(out, "Echo text back") || !strings.Contains(out, `"text"`) {
		t.Fatalf("describe result = %q", out)
	}
	if _, err := describe.Execute(ctx, json.RawMessage(`{"name":"mcp_demo_unknown"}`)); err == nil {
		t.Fatal("mcp_describe accepted an unknown tool")
	}

	call := byName["mcp_call"]
	if call == nil {
		t.Fatal("mcp_call missing")
	}
	out, err = call.Execute(ctx, json.RawMessage(`{"name":"mcp_demo_echo","arguments":{"text":"hi"}}`))
	if err != nil {
		t.Fatalf("mcp_call: %v", err)
	}
	if out != "echo: hi" {
		t.Fatalf("mcp_call output = %q", out)
	}
	if _, err := call.Execute(ctx, json.RawMessage(`{"name":"mcp_demo_boom"}`)); err == nil ||
		!strings.Contains(err.Error(), "boom failure") {
		t.Fatalf("mcp_call boom error = %v", err)
	}
}

func TestConnectAllRunsInParallel(t *testing.T) {
	mgr := NewManager()
	mgr.dialFunc = func(_ context.Context, cfg ServerConfig) (*serverConn, error) {
		time.Sleep(100 * time.Millisecond)
		return &serverConn{cfg: cfg}, nil
	}
	servers := []ServerConfig{{Name: "a", Command: "x"}, {Name: "b", Command: "x"}, {Name: "c", Command: "x"}}
	start := time.Now()
	if errs := mgr.ConnectAll(context.Background(), servers); len(errs) != 0 {
		t.Fatalf("ConnectAll errors: %v", errs)
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("ConnectAll took %s; servers were not connected concurrently", elapsed)
	}
	if names := mgr.ServerNames(); len(names) != 3 {
		t.Fatalf("connected servers = %v", names)
	}
}

func TestReconnectRetriesUntilSuccess(t *testing.T) {
	mgr := NewManager()
	mgr.reconnectBase = time.Millisecond
	var attempts atomic.Int32
	mgr.dialFunc = func(_ context.Context, cfg ServerConfig) (*serverConn, error) {
		if attempts.Add(1) < 3 {
			return nil, errors.New("dial failed")
		}
		return &serverConn{cfg: cfg}, nil
	}
	mgr.reconnect(ServerConfig{Name: "flaky"})
	if got := attempts.Load(); got != 3 {
		t.Fatalf("reconnect attempts = %d, want 3", got)
	}
	mgr.mu.RLock()
	_, ok := mgr.servers["flaky"]
	mgr.mu.RUnlock()
	if !ok {
		t.Fatal("reconnected server was not registered")
	}

	// A closed manager stops reconnect attempts.
	closed := NewManager()
	closed.reconnectBase = time.Millisecond
	closed.closed = true
	var closedAttempts atomic.Int32
	closed.dialFunc = func(_ context.Context, cfg ServerConfig) (*serverConn, error) {
		closedAttempts.Add(1)
		return &serverConn{cfg: cfg}, nil
	}
	closed.reconnect(ServerConfig{Name: "x"})
	if got := closedAttempts.Load(); got != 0 {
		t.Fatalf("closed manager attempted %d reconnects", got)
	}
}
