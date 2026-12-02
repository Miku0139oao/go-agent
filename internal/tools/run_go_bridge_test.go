package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// bridgeTestTool is a controllable tool instance for bridge unit tests.
type bridgeTestTool struct {
	name     string
	readOnly bool

	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, raw json.RawMessage) (string, error)
}

func (t *bridgeTestTool) Name() string        { return t.name }
func (t *bridgeTestTool) Description() string { return "test tool" }
func (t *bridgeTestTool) ParametersSchema() map[string]any {
	return map[string]any{"type": "object"}
}
func (t *bridgeTestTool) IsReadOnly() bool { return t.readOnly }

func (t *bridgeTestTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	if t.fn != nil {
		return t.fn(ctx, raw)
	}
	return "ok", nil
}

func (t *bridgeTestTool) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

func newScriptBridgeForTest(t *testing.T, tools map[string]Tool) *scriptBridge {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b := &scriptBridge{
		ctx:    ctx,
		cancel: cancel,
		token:  "test-token",
		tools:  tools,
		sem:    make(chan struct{}, bridgeMaxInFlight),
		memo:   make(map[string]string),
	}
	t.Cleanup(cancel)
	return b
}

func bridgeCall(b *scriptBridge, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/call", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, req)
	return rec
}

func decodeBridgeResponse(t *testing.T, rec *httptest.ResponseRecorder) bridgeCallResponse {
	t.Helper()
	var resp bridgeCallResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode envelope %q: %v", rec.Body.String(), err)
	}
	return resp
}

func TestScriptBridgeAuthAndAllowlist(t *testing.T) {
	tool := &bridgeTestTool{name: "read_file", readOnly: true, fn: func(context.Context, json.RawMessage) (string, error) {
		return "file-content", nil
	}}
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})

	// Wrong token: 401, no tool execution.
	if rec := bridgeCall(b, "wrong-token", `{"tool":"read_file","args":{}}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d", rec.Code)
	}
	if tool.callCount() != 0 {
		t.Fatal("unauthorized call reached the tool")
	}

	// Unknown (never-exposed) tool name: 403.
	rec := bridgeCall(b, "test-token", `{"tool":"write_file","args":{}}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown tool status = %d", rec.Code)
	}
	if resp := decodeBridgeResponse(t, rec); resp.OK || !strings.Contains(resp.Error, "not exposed") {
		t.Fatalf("unknown tool envelope = %+v", resp)
	}

	// A registered tool that is not read-only is refused at call time.
	notReadOnly := &bridgeTestTool{name: "read_file", readOnly: false}
	b2 := newScriptBridgeForTest(t, map[string]Tool{"read_file": notReadOnly})
	rec = bridgeCall(b2, "test-token", `{"tool":"read_file","args":{}}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-read-only status = %d", rec.Code)
	}
	if notReadOnly.callCount() != 0 {
		t.Fatal("non-read-only tool executed")
	}

	// The allowlisted read-only tool runs and returns its configured result.
	rec = bridgeCall(b, "test-token", `{"tool":"read_file","args":{"path":"x"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("allowlisted status = %d", rec.Code)
	}
	if resp := decodeBridgeResponse(t, rec); !resp.OK || resp.Result != "file-content" {
		t.Fatalf("allowlisted envelope = %+v", resp)
	}
}

// TestSetScriptBridgeFilters pins the fail-closed allow-list: fixed names only,
// read-only only, and web tools only after operator opt-in.
func TestSetScriptBridgeFilters(t *testing.T) {
	read := &bridgeTestTool{name: "read_file", readOnly: true}
	search := &bridgeTestTool{name: "search_files", readOnly: false}
	write := &bridgeTestTool{name: "write_file", readOnly: true}
	web := &bridgeTestTool{name: "web_search", readOnly: true}
	patch := &bridgeTestTool{name: "patch", readOnly: true}
	candidates := []Tool{read, search, write, web, patch}

	tool := NewRunGoTool(t.TempDir(), nil)
	tool.SetScriptBridge(candidates, false)
	if got := sortedToolNames(tool.bridgeTools); len(got) != 1 || got[0] != "read_file" {
		t.Fatalf("offline allow-list = %v", got)
	}
	if tool.bridgeNetwork {
		t.Fatal("network marked enabled without web tools")
	}

	tool.SetScriptBridge(candidates, true)
	if got := sortedToolNames(tool.bridgeTools); strings.Join(got, ",") != "read_file,web_search" {
		t.Fatalf("network allow-list = %v", got)
	}
	if !tool.bridgeNetwork {
		t.Fatal("network not marked enabled with web tools")
	}
}

func TestScriptBridgeCallBudget(t *testing.T) {
	tool := &bridgeTestTool{name: "read_file", readOnly: true}
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})

	for i := 0; i < bridgeCallLimit; i++ {
		rec := bridgeCall(b, "test-token", `{"tool":"read_file","args":{"path":"x"}}`)
		if resp := decodeBridgeResponse(t, rec); !resp.OK {
			t.Fatalf("call %d failed: %+v", i, resp)
		}
	}
	rec := bridgeCall(b, "test-token", `{"tool":"read_file","args":{"path":"x"}}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-budget status = %d", rec.Code)
	}
	if resp := decodeBridgeResponse(t, rec); resp.OK || !strings.Contains(resp.Error, "call budget exhausted") {
		t.Fatalf("over-budget envelope = %+v", resp)
	}
	if got := tool.callCount(); got != bridgeCallLimit {
		t.Fatalf("tool executed %d times, want %d", got, bridgeCallLimit)
	}
}

func TestScriptBridgeMemoization(t *testing.T) {
	search := &bridgeTestTool{name: "search_files", readOnly: true, fn: func(context.Context, json.RawMessage) (string, error) {
		return "search-result", nil
	}}
	read := &bridgeTestTool{name: "read_file", readOnly: true, fn: func(context.Context, json.RawMessage) (string, error) {
		return "read-result", nil
	}}
	b := newScriptBridgeForTest(t, map[string]Tool{"search_files": search, "read_file": read})

	twoCalls := func(name string) {
		for i := 0; i < 2; i++ {
			body := fmt.Sprintf(`{"tool":%q,"args":{"pattern":"x","glob":"*.go"}}`, name)
			if name == "read_file" {
				body = `{"tool":"read_file","args":{"path":"x"}}`
			}
			rec := bridgeCall(b, "test-token", body)
			if resp := decodeBridgeResponse(t, rec); !resp.OK {
				t.Fatalf("%s call %d failed: %+v", name, i, resp)
			}
		}
	}
	twoCalls("search_files")
	if got := search.callCount(); got != 1 {
		t.Fatalf("search_files executed %d times, want memoized 1", got)
	}
	// read_file is deliberately not memoized: a script may poll it.
	twoCalls("read_file")
	if got := read.callCount(); got != 2 {
		t.Fatalf("read_file executed %d times, want 2", got)
	}
	// The memo key is canonical JSON: differing key order still hits.
	rec := bridgeCall(b, "test-token", `{"tool":"search_files","args":{"glob":"*.go","pattern":"x"}}`)
	if resp := decodeBridgeResponse(t, rec); !resp.OK || resp.Result != "search-result" {
		t.Fatalf("canonical memo miss: %+v", resp)
	}
	if got := search.callCount(); got != 1 {
		t.Fatalf("reordered args executed search_files %d times, want 1", got)
	}
}

func TestScriptBridgeInFlightCap(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	blocking := &bridgeTestTool{name: "read_file", readOnly: true, fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
		started <- struct{}{}
		select {
		case <-release:
			return "done", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": blocking})

	var wg sync.WaitGroup
	run := func() {
		defer wg.Done()
		rec := bridgeCall(b, "test-token", `{"tool":"read_file","args":{}}`)
		if rec.Code != http.StatusOK {
			t.Errorf("call status = %d", rec.Code)
		}
	}
	for i := 0; i < bridgeMaxInFlight; i++ {
		wg.Add(1)
		go run()
	}
	for i := 0; i < bridgeMaxInFlight; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight call never started")
		}
	}

	wg.Add(1)
	go run()
	select {
	case <-started:
		t.Fatal("a fifth call entered the tool while four were in flight")
	case <-time.After(150 * time.Millisecond):
	}

	// Free one slot; the queued call must proceed.
	release <- struct{}{}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("queued call never started after a slot freed")
	}
	for i := 0; i < bridgeMaxInFlight; i++ {
		release <- struct{}{}
	}
	wg.Wait()
}

func TestScriptBridgeCancelOnShutdown(t *testing.T) {
	started := make(chan struct{}, 1)
	blocking := &bridgeTestTool{name: "read_file", readOnly: true, fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": blocking})

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- bridgeCall(b, "test-token", `{"tool":"read_file","args":{}}`)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("call never started")
	}
	b.cancel()
	select {
	case rec := <-done:
		if resp := decodeBridgeResponse(t, rec); resp.OK {
			t.Fatalf("shutdown returned success: %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight call did not abort on bridge shutdown")
	}
}

func TestScriptBridgeBodyLimit(t *testing.T) {
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": &bridgeTestTool{name: "read_file", readOnly: true}})
	big := strings.Repeat("a", bridgeMaxBody+1024)
	rec := bridgeCall(b, "test-token", fmt.Sprintf(`{"tool":"read_file","args":{"path":%q}}`, big))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d", rec.Code)
	}
	if resp := decodeBridgeResponse(t, rec); resp.OK {
		t.Fatalf("oversized body accepted: %+v", resp)
	}
}

func TestScriptBridgeHeaderLimit(t *testing.T) {
	b := newScriptBridgeForTest(t, map[string]Tool{"read_file": &bridgeTestTool{name: "read_file", readOnly: true}})
	srv := httptest.NewUnstartedServer(b)
	srv.Config.MaxHeaderBytes = bridgeMaxHeader
	srv.Start()
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/call", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Pad", strings.Repeat("a", bridgeMaxHeader*2))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("oversized header status = %d, want 431", resp.StatusCode)
	}
}

// TestScriptBridgeEnvelopeBudget pins the response cap: it is checked on the
// complete JSON envelope, a result that does not fit is truncated rather than
// dropped, and exhausting the budget turns later calls into a short error.
func TestScriptBridgeEnvelopeBudget(t *testing.T) {
	result := strings.Repeat("x", 1000)
	tool := &bridgeTestTool{name: "read_file", readOnly: true, fn: func(context.Context, json.RawMessage) (string, error) {
		return result, nil
	}}
	body := `{"tool":"read_file","args":{"path":"x"}}`
	full, err := json.Marshal(bridgeCallResponse{OK: true, Result: result})
	if err != nil {
		t.Fatalf("marshal full envelope: %v", err)
	}

	t.Run("cap+1 fits", func(t *testing.T) {
		b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})
		b.written = bridgeMaxResponse - (len(full) + 1)
		resp := decodeBridgeResponse(t, bridgeCall(b, "test-token", body))
		if !resp.OK || resp.Result != result || resp.Truncated {
			t.Fatalf("cap+1 envelope = %+v", resp)
		}
		if b.written != bridgeMaxResponse-(len(full)+1)+len(full) {
			t.Fatalf("accounted bytes = %d", b.written)
		}
	})

	t.Run("cap fits exactly", func(t *testing.T) {
		b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})
		b.written = bridgeMaxResponse - len(full)
		resp := decodeBridgeResponse(t, bridgeCall(b, "test-token", body))
		if !resp.OK || resp.Result != result {
			t.Fatalf("cap envelope = %+v", resp)
		}
		if b.written != bridgeMaxResponse {
			t.Fatalf("accounted bytes = %d, want %d", b.written, bridgeMaxResponse)
		}
	})

	t.Run("cap-1 truncates", func(t *testing.T) {
		b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})
		b.written = bridgeMaxResponse - (len(full) - 1)
		resp := decodeBridgeResponse(t, bridgeCall(b, "test-token", body))
		if !resp.OK || !resp.Truncated {
			t.Fatalf("cap-1 envelope = %+v", resp)
		}
		if len(resp.Result) >= len(result) {
			t.Fatalf("cap-1 result was not truncated: %d bytes", len(resp.Result))
		}
		if b.written > bridgeMaxResponse {
			t.Fatalf("cap-1 accounting = %d, over the cap", b.written)
		}
		if !b.exhausted {
			t.Fatal("a truncated response should exhaust the budget")
		}
	})

	t.Run("exhausted stays minimal", func(t *testing.T) {
		b := newScriptBridgeForTest(t, map[string]Tool{"read_file": tool})
		b.written = bridgeMaxResponse
		b.exhausted = true
		rec := bridgeCall(b, "test-token", body)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("exhausted status = %d", rec.Code)
		}
		if rec.Body.String() != minimalBridgeBudgetError {
			t.Fatalf("exhausted body = %q", rec.Body.String())
		}
		if b.written != bridgeMaxResponse {
			t.Fatalf("minimal error was accounted: %d", b.written)
		}
	})
}

func TestReferencesAgentBridge(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"selector", "package main\n\nfunc main() { _, _ = agentBridge.ReadFile(\"x\") }\n", true},
		{"wrapped fragment", `agentBridge.SearchFiles("a", "*.go")`, true},
		{"comment only", "package main\n\n// agentBridge.ReadFile is mentioned here\nfunc main() {}\n", false},
		{"string only", "package main\n\nvar s = \"agentBridge.ReadFile\"\n\nfunc main() { _ = s }\n", false},
		{"unparseable", "package main\n\nfunc main() {\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := referencesAgentBridge(wrapGoSource(tc.src)); got != tc.want {
				t.Fatalf("referencesAgentBridge = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClassifierScansOnlyModelCode pins the design constraint that made the
// stub a generated second file: the generated stub imports net/http, but the
// classifier only ever receives the model's source.
func TestClassifierScansOnlyModelCode(t *testing.T) {
	modelCode := "package main\n\nfunc main() { _, _ = agentBridge.ReadFile(\"x\") }\n"
	if dangerous, reason := ClassifyGoCode(modelCode); dangerous {
		t.Fatalf("bridge-using model code classified dangerous: %s", reason)
	}
	stub := buildScriptBridgeStub("http://127.0.0.1:1", "token", []string{"read_file"})
	if !strings.Contains(stub, `"net/http"`) {
		t.Fatal("stub does not import net/http; the test no longer proves the constraint")
	}
	if dangerous, _ := ClassifyGoCode(stub); !dangerous {
		t.Fatal("stub alone is not classified dangerous; the test no longer proves the constraint")
	}
}

func TestBridgeStubGeneration(t *testing.T) {
	tools := []string{"read_file", "search_files"}
	stub := buildScriptBridgeStub("http://127.0.0.1:1234", "secret-token", tools)
	for _, want := range []string{"agentBridge", "ReadFile", "SearchFiles", "http://127.0.0.1:1234", "secret-token"} {
		if !strings.Contains(stub, want) {
			t.Fatalf("stub missing %q:\n%s", want, stub)
		}
	}
	if strings.Contains(stub, "WebSearch") {
		t.Fatal("offline stub exposes WebSearch")
	}
	if other := buildScriptBridgeStub("http://127.0.0.1:1234", "secret-token", tools); other == stub {
		t.Fatal("two generations produced identical stub text")
	}

	// The URL and token are closure locals: the only package-level variable is
	// agentBridge itself.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, bridgeStubFile, stub, 0)
	if err != nil {
		t.Fatalf("generated stub does not parse: %v\n%s", err, stub)
	}
	var vars []string
	for name, obj := range file.Scope.Objects {
		if obj.Kind == ast.Var {
			vars = append(vars, name)
		}
	}
	if len(vars) != 1 || vars[0] != "agentBridge" {
		t.Fatalf("package-level vars = %v, want only agentBridge", vars)
	}
	if got := strings.Count(stub, "secret-token"); got != 1 {
		t.Fatalf("token appears %d times in the stub", got)
	}

	// Network tools add their helpers; an empty URL still compiles and reports
	// unavailable instead of blocking the script.
	webStub := buildScriptBridgeStub("http://127.0.0.1:1234", "t", []string{"read_file", "web_search", "web_extract"})
	for _, want := range []string{"WebSearch", "WebExtract"} {
		if !strings.Contains(webStub, want) {
			t.Fatalf("network stub missing %q", want)
		}
	}
	unavailable := buildScriptBridgeStub("", "", []string{"read_file"})
	if !strings.Contains(unavailable, "agentBridge unavailable") {
		t.Fatal("unavailable stub lacks the unavailable error")
	}
}

func TestRunGoApprovalKeySurface(t *testing.T) {
	const code = "package main\n\nfunc main() {}\n"
	plain := runGoApprovalKey("/work", "", code)
	offline := runGoApprovalKey("/work", "rpc0", code)
	networked := runGoApprovalKey("/work", "rpc1:read_file,search_files,web_search", code)
	if plain == offline {
		t.Fatal("bridge surface reused the plain approval key")
	}
	if offline == networked {
		t.Fatal("offline and network bridge surfaces share an approval key")
	}
	if again := runGoApprovalKey("/work", "rpc0", code); again != offline {
		t.Fatal("same surface/code/dir is not deterministic")
	}
	if other := runGoApprovalKey("/other", "rpc0", code); other == offline {
		t.Fatal("different dir shares the approval key")
	}
}

func TestRunGoBridgeEndToEnd(t *testing.T) {
	requireGoToolchain(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello bridge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalYOLO, nil))
	tool.SetScriptBridge([]Tool{NewReadFileTool(dir), NewSearchFilesTool(dir)}, false)
	if !tool.bridgeEnabled() {
		t.Fatal("bridge not enabled in local mode")
	}

	code := `package main

import (
	"fmt"
	"os"
)

func main() {
	content, err := agentBridge.ReadFile("hello.txt")
	if err != nil {
		panic(err)
	}
	fmt.Print(content)
	matches, err := agentBridge.SearchFiles("hello", "*.txt")
	if err != nil {
		panic(err)
	}
	fmt.Print(matches)
	fmt.Println("env:", os.Getenv("GO_AGENT_RPC_VERSION"), os.Getenv("GO_AGENT_RPC_TOOLS"), os.Getenv("GO_AGENT_RPC_TOKEN") != "")
}
`
	out, err := executeRunGo(t, tool, map[string]any{"code": code})
	if err != nil {
		t.Fatalf("bridge script: %v\n%s", err, out)
	}
	for _, want := range []string{"hello bridge", "hello.txt", "env: 1 read_file,search_files true"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRunGoBridgeWithoutEnvFailsCleanly pins that a script referencing
// agentBridge without bridge tools (no stub injected) fails at compile time
// instead of hanging or silently succeeding.
func TestRunGoBridgeWithoutEnvFailsCleanly(t *testing.T) {
	requireGoToolchain(t)
	tool := NewRunGoTool(t.TempDir(), nil)
	out, err := executeRunGo(t, tool, map[string]any{
		"code": "package main\n\nfunc main() { _, _ = agentBridge.ReadFile(\"x\") }\n",
	})
	if err != nil {
		t.Fatalf("compile failure should be reported in output: %v", err)
	}
	if !strings.Contains(out, "undefined: agentBridge") {
		t.Fatalf("expected a clean undefined-symbol error:\n%s", out)
	}
}

// TestRunGoBridgeNetworkApproval pins the network opt-in policy: ask mode must
// prompt for any script referencing agentBridge, and deny-dangerous must
// refuse it.
func TestRunGoBridgeNetworkApproval(t *testing.T) {
	dir := t.TempDir()
	var prompts int
	var captured ApprovalRequest
	deny := ApprovalFunc(func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		prompts++
		captured = req
		return DecisionDeny, nil
	})
	networkTools := []Tool{
		NewReadFileTool(dir),
		NewSearchFilesTool(dir),
		&bridgeTestTool{name: "web_search", readOnly: true},
		&bridgeTestTool{name: "web_extract", readOnly: true},
	}
	code := "package main\n\nfunc main() { _, _ = agentBridge.WebSearch(\"x\") }\n"

	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalAsk, deny))
	tool.SetScriptBridge(networkTools, true)
	if _, err := executeRunGo(t, tool, map[string]any{"code": code}); err == nil {
		t.Fatal("ask mode ran a network bridge script without approval")
	}
	if prompts != 1 {
		t.Fatalf("ask mode prompted %d times, want 1", prompts)
	}
	if !strings.Contains(captured.Detail, "bridge: read_file, search_files, web_extract, web_search") {
		t.Fatalf("approval detail = %q", captured.Detail)
	}
	if !strings.Contains(captured.Detail, "network") {
		t.Fatalf("approval detail does not disclose network access: %q", captured.Detail)
	}

	denied := NewRunGoTool(dir, NewCommandGuard(ApprovalDenyDangerous, nil))
	denied.SetScriptBridge(networkTools, true)
	out, err := executeRunGo(t, denied, map[string]any{"code": code})
	if err == nil || !strings.Contains(err.Error(), "dangerous") {
		t.Fatalf("deny-dangerous did not refuse: %v (out=%q)", err, out)
	}
	if out != "" {
		t.Fatalf("refused bridge script produced output: %q", out)
	}
}

// TestRunGoBridgeOfflineDoesNotPrompt pins that the read-only bridge alone is
// not an approval trigger, matching direct read_file/search_files use.
func TestRunGoBridgeOfflineDoesNotPrompt(t *testing.T) {
	requireGoToolchain(t)
	dir := t.TempDir()
	var prompts int
	allow := ApprovalFunc(func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		prompts++
		return DecisionAllowOnce, nil
	})
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalAsk, allow))
	tool.SetScriptBridge([]Tool{NewReadFileTool(dir), NewSearchFilesTool(dir)}, false)
	code := "package main\n\nvar _ = agentBridge.ReadFile\n\nfunc main() { println(\"safe\") }\n"
	out, err := executeRunGo(t, tool, map[string]any{"code": code})
	if err != nil {
		t.Fatalf("offline bridge script: %v\n%s", err, out)
	}
	if prompts != 0 {
		t.Fatalf("read-only bridge prompted %d time(s)", prompts)
	}
	if !strings.Contains(out, "safe") {
		t.Fatalf("script output missing:\n%s", out)
	}
}

// TestRunGoBridgeBackendDisabled pins that a sandbox backend never gets a
// listener, bridge env or stub: the container cannot reach the host loopback.
func TestRunGoBridgeBackendDisabled(t *testing.T) {
	dir := t.TempDir()
	tool := NewRunGoTool(dir, NewCommandGuard(ApprovalYOLO, nil))
	backend := &recordingBackend{result: ExecResult{ExitCode: 0, Duration: time.Millisecond}}
	tool.SetBackend(backend)
	tool.SetScriptBridge([]Tool{NewReadFileTool(dir), NewSearchFilesTool(dir)}, false)
	if tool.bridgeEnabled() {
		t.Fatal("bridge enabled under a sandbox backend")
	}

	out, err := executeRunGo(t, tool, map[string]any{
		"code": "package main\n\nfunc main() { _, _ = agentBridge.ReadFile(\"x\") }\n",
	})
	if err != nil {
		t.Fatalf("backend run: %v\n%s", err, out)
	}
	if strings.Contains(backend.req.Command, bridgeStubFile) {
		t.Fatalf("backend command includes the bridge stub: %s", backend.req.Command)
	}
	if strings.Contains(backend.req.Command, bridgeEnvURL) {
		t.Fatalf("backend command carries bridge env: %s", backend.req.Command)
	}
}

// TestRunGoBridgeConfinedClone pins clone propagation: a worktree-isolated
// child's script bridge is re-rooted and confined with the child's tools.
func TestRunGoBridgeConfinedClone(t *testing.T) {
	parent := t.TempDir()
	child := t.TempDir()
	if err := os.WriteFile(filepath.Join(child, "inside.txt"), []byte("child-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.txt"), []byte("parent-file"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := NewRunGoTool(parent, nil)
	run.SetScriptBridge([]Tool{NewReadFileTool(parent), NewSearchFilesTool(parent)}, false)
	cloned, ok := run.WithConfinedWorkDir(child).(*RunGoTool)
	if !ok {
		t.Fatal("WithConfinedWorkDir did not return *RunGoTool")
	}
	read := cloned.bridgeTools["read_file"]
	if read == nil {
		t.Fatal("cloned bridge lost read_file")
	}

	raw, _ := json.Marshal(map[string]any{"path": "inside.txt"})
	out, err := read.Execute(context.Background(), raw)
	if err != nil || !strings.Contains(out, "child-file") {
		t.Fatalf("confined read inside = %q, %v", out, err)
	}
	raw, _ = json.Marshal(map[string]any{"path": "../outside.txt"})
	if _, err := read.Execute(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("confined read escaped the child root: %v", err)
	}
	raw, _ = json.Marshal(map[string]any{"path": filepath.Join(parent, "outside.txt")})
	if _, err := read.Execute(context.Background(), raw); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("confined read accepted an absolute path: %v", err)
	}

	// WithWorkDir re-roots (without confining), so the same snapshot follows
	// the child at a plain worktree clone as well.
	rerooted, ok := run.WithWorkDir(child).(*RunGoTool)
	if !ok {
		t.Fatal("WithWorkDir did not return *RunGoTool")
	}
	raw, _ = json.Marshal(map[string]any{"path": "inside.txt"})
	if out, err := rerooted.bridgeTools["read_file"].Execute(context.Background(), raw); err != nil || !strings.Contains(out, "child-file") {
		t.Fatalf("re-rooted read = %q, %v", out, err)
	}
}

// TestNarrowScriptBridgeIntersects pins the delegated-child contract: a
// narrowed registry may only shrink the bridge, never grow it, and narrowing
// returns a copy so the parent session's snapshot is untouched.
func TestNarrowScriptBridgeIntersects(t *testing.T) {
	dir := t.TempDir()
	tool := NewRunGoTool(dir, nil)
	tool.SetScriptBridge([]Tool{
		NewReadFileTool(dir),
		NewSearchFilesTool(dir),
		&bridgeTestTool{name: "web_search", readOnly: true},
	}, true)

	narrowed := tool.NarrowScriptBridge(map[string]bool{"read_file": true})
	names := sortedToolNames(narrowed.bridgeTools)
	if len(names) != 1 || names[0] != "read_file" {
		t.Fatalf("narrowed bridge = %v, want [read_file]", names)
	}
	if narrowed.bridgeNetwork {
		t.Fatal("network flag survived after the web tools were removed")
	}
	if !tool.bridgeNetwork {
		t.Fatal("parent network flag changed")
	}
	if got := len(tool.bridgeTools); got != 3 {
		t.Fatalf("parent bridge mutated: %d tools", got)
	}

	// A disabled bridge must stay disabled.
	disabled := NewRunGoTool(dir, nil)
	if narrowed := disabled.NarrowScriptBridge(map[string]bool{"read_file": true}); narrowed.bridgeTools != nil {
		t.Fatal("narrowing enabled a bridge that was disabled")
	}
}

// TestNarrowedBridgeDescriptionMatchesSnapshot pins the description contract:
// run_go must advertise only the helpers its bridge snapshot actually exposes,
// so a delegated child allowlisted to one tool is never told the others exist.
func TestNarrowedBridgeDescriptionMatchesSnapshot(t *testing.T) {
	dir := t.TempDir()
	tool := NewRunGoTool(dir, nil)
	tool.SetScriptBridge([]Tool{
		NewReadFileTool(dir),
		NewSearchFilesTool(dir),
		&bridgeTestTool{name: "web_search", readOnly: true},
		&bridgeTestTool{name: "web_extract", readOnly: true},
	}, true)

	narrowed := tool.NarrowScriptBridge(map[string]bool{"read_file": true})
	desc := narrowed.Description()
	if !strings.Contains(desc, "agentBridge.ReadFile") {
		t.Fatalf("description lost the surviving helper: %q", desc)
	}
	for _, gone := range []string{"SearchFiles", "WebSearch", "WebExtract"} {
		if strings.Contains(desc, gone) {
			t.Fatalf("description advertises %s with no helper in the snapshot: %q", gone, desc)
		}
	}

	// The parent still advertises everything.
	parent := tool.Description()
	for _, want := range []string{"ReadFile", "SearchFiles", "WebSearch", "WebExtract"} {
		if !strings.Contains(parent, want) {
			t.Fatalf("parent description missing %s: %q", want, parent)
		}
	}
}
