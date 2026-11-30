package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "stdio"}); err == nil {
		t.Fatal("stdio without command was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "http"}); err == nil {
		t.Fatal("http without url was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", Transport: "why"}); err == nil {
		t.Fatal("unknown transport was accepted")
	}
	if _, err := transportFor(ServerConfig{Name: "x", URL: "https://example.com/mcp"}); err != nil {
		t.Fatalf("http transport inferred from URL failed: %v", err)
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
