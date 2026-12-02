package tools

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Script bridge limits. The bridge lets a run_go program call a small
// allow-list of read-only tools (read_file, search_files, and — only after the
// operator opts in — web_search/web_extract) over loopback HTTP, so a batch
// task can replace several model/tool round trips with one script.
const (
	bridgeCallLimit     = 64
	bridgeMaxResponse   = 8 << 20
	bridgeMaxInFlight   = 4
	bridgeMaxBody       = 64 << 10
	bridgeMaxHeader     = 8 << 10
	bridgeHeaderTimeout = 5 * time.Second
	bridgeCallDeadline  = 30 * time.Second
	bridgeClientTimeout = 90 * time.Second
	bridgeEnvelopeSlack = 64 << 10
	bridgeStubFile      = "zz_agent_bridge.go"

	bridgeEnvURL     = "GO_AGENT_RPC_URL"
	bridgeEnvToken   = "GO_AGENT_RPC_TOKEN"
	bridgeEnvVersion = "GO_AGENT_RPC_VERSION"
	bridgeEnvTools   = "GO_AGENT_RPC_TOOLS"
)

// bridgeExposableTools is the complete set of tools a script may ever reach.
// Everything else (writes, patch, terminal, process, memory, skills, cron,
// delegation, vision, MCP and run_go itself) is never exposed.
var bridgeExposableTools = []string{"read_file", "search_files", "web_search", "web_extract"}

// SetScriptBridge enables the run_go script bridge with candidates as the tool
// allow-list. Candidates are re-filtered here (fail closed): only read-only
// tools, only the fixed names in bridgeExposableTools, and web tools only when
// the operator enabled the network bridge. The tools are executed as
// configured, so guards, credential denial and worktree confinement apply.
func (t *RunGoTool) SetScriptBridge(candidates []Tool, network bool) {
	allowed := make(map[string]Tool)
	for _, candidate := range candidates {
		if candidate == nil || !IsReadOnly(candidate) {
			continue
		}
		switch candidate.Name() {
		case "read_file", "search_files":
		case "web_search", "web_extract":
			if !network {
				continue
			}
		default:
			continue
		}
		allowed[candidate.Name()] = candidate
	}
	t.bridgeTools = allowed
	t.bridgeNetwork = network && (allowed["web_search"] != nil || allowed["web_extract"] != nil)
}

// bridgeEnabled reports whether Execute may start the bridge at all. Sandbox
// backends always disable it: the container has no route to the host's
// loopback listener and its network policy is "none".
func (t *RunGoTool) bridgeEnabled() bool {
	return t.backend == nil && len(t.bridgeTools) > 0
}

// NarrowScriptBridge returns a copy of the tool whose bridge allow-list is
// intersected with names. A delegated child whose allowlist drops read_file,
// search_files or a web tool must not reach it through run_go either. A
// disabled bridge stays disabled, and the receiver's snapshot is never
// mutated (registries share tool values, so narrowing must copy).
func (t *RunGoTool) NarrowScriptBridge(names map[string]bool) *RunGoTool {
	if t.bridgeTools == nil {
		return t
	}
	kept := make([]Tool, 0, len(t.bridgeTools))
	for name, candidate := range t.bridgeTools {
		if names[name] {
			kept = append(kept, candidate)
		}
	}
	clone := *t
	clone.SetScriptBridge(kept, t.bridgeNetwork)
	return &clone
}

// bridgePlan decides whether this script gets the generated stub and, if so,
// which approval surface it belongs to. The surface marker is part of the
// session-approval cache key so an approval granted for a script without the
// bridge is never reused for the same code with bridge tools attached.
func (t *RunGoTool) bridgePlan(wrappedSrc string) (referenced bool, surface string, toolNames []string) {
	if !t.bridgeEnabled() || !referencesAgentBridge(wrappedSrc) {
		return false, "", nil
	}
	toolNames = sortedToolNames(t.bridgeTools)
	if t.bridgeNetwork {
		return true, "rpc1:" + strings.Join(toolNames, ","), toolNames
	}
	return true, "rpc0", toolNames
}

// cloneBridgeTools re-roots the bridge tool snapshot for a delegated child.
// Confined clones use each tool's ConfinedWorkDirAware implementation when it
// has one, so a worktree-isolated subagent cannot read outside its tree
// through the script bridge either.
func cloneBridgeTools(src map[string]Tool, dir string, confined bool) map[string]Tool {
	if src == nil {
		return nil
	}
	out := make(map[string]Tool, len(src))
	for name, candidate := range src {
		if confined {
			if aware, ok := candidate.(ConfinedWorkDirAware); ok {
				out[name] = aware.WithConfinedWorkDir(dir)
				continue
			}
		}
		if aware, ok := candidate.(WorkDirAware); ok {
			out[name] = aware.WithWorkDir(dir)
			continue
		}
		out[name] = candidate
	}
	return out
}

func sortedToolNames(m map[string]Tool) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// referencesAgentBridge reports whether the program references an
// agentBridge.<method> selector. It parses the source, so the token appearing
// in a comment or string literal does not inject the stub.
func referencesAgentBridge(src string) bool {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, 0)
	if err != nil {
		return false
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "agentBridge" {
			found = true
			return false
		}
		return true
	})
	return found
}

// bridgeApprovalLine is the first line of the approval detail for a script
// that uses the bridge: the reviewer sees exactly which tools the program can
// reach, and whether the network is involved.
func bridgeApprovalLine(toolNames []string, network bool) string {
	list := strings.Join(toolNames, ", ")
	if network {
		return "bridge: " + list + " (read-only; web_search/web_extract reach the network through the operator-enabled script bridge)"
	}
	return "bridge: " + list + " (read-only; no writes, no shell, no other tools)"
}

// scriptBridge is one script execution's bridge: its own listener, token,
// tool snapshot, budgets and memo table. It is created after the approval
// gate and closed when the script exits.
type scriptBridge struct {
	listener net.Listener
	server   *http.Server
	url      string
	token    string
	ctx      context.Context
	cancel   context.CancelFunc
	tools    map[string]Tool
	sem      chan struct{}

	mu        sync.Mutex
	calls     int
	written   int
	exhausted bool
	memo      map[string]string
}

func (t *RunGoTool) startScriptBridge(parent context.Context) (*scriptBridge, error) {
	live := make(map[string]Tool, len(t.bridgeTools))
	for name, candidate := range t.bridgeTools {
		// Re-verify at server start: a tool that stopped being read-only (or a
		// future registration bug) must not become script-reachable.
		if IsReadOnly(candidate) {
			live[name] = candidate
		}
	}
	if len(live) == 0 {
		return nil, errors.New("bridge: no read-only tools available")
	}
	token, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("bridge: token: %w", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bridge: listen: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	b := &scriptBridge{
		listener: listener,
		url:      "http://" + listener.Addr().String(),
		token:    token,
		ctx:      ctx,
		cancel:   cancel,
		tools:    live,
		sem:      make(chan struct{}, bridgeMaxInFlight),
		memo:     make(map[string]string),
	}
	b.server = &http.Server{
		Handler:           b,
		ReadHeaderTimeout: bridgeHeaderTimeout,
		MaxHeaderBytes:    bridgeMaxHeader,
	}
	go func() { _ = b.server.Serve(listener) }()
	return b, nil
}

// close cancels in-flight tool calls first (the script is gone), then shuts the
// listener down. Both steps are idempotent.
func (b *scriptBridge) close() {
	b.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = b.server.Shutdown(shutdownCtx)
	_ = b.listener.Close()
}

func (b *scriptBridge) env() []string {
	return []string{
		bridgeEnvURL + "=" + b.url,
		bridgeEnvToken + "=" + b.token,
		bridgeEnvVersion + "=1",
		bridgeEnvTools + "=" + strings.Join(sortedToolNames(b.tools), ","),
	}
}

type bridgeCallRequest struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

type bridgeCallResponse struct {
	OK        bool   `json:"ok"`
	Result    string `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (b *scriptBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/call" {
		http.NotFound(w, r)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		b.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bridgeMaxBody))
	if err != nil {
		b.writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 64 KiB")
		return
	}
	var call bridgeCallRequest
	if err := json.Unmarshal(body, &call); err != nil {
		b.writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	tool, ok := b.tools[call.Tool]
	if !ok {
		b.writeError(w, http.StatusForbidden, fmt.Sprintf("tool %q is not exposed to scripts", call.Tool))
		return
	}
	if !IsReadOnly(tool) {
		b.writeError(w, http.StatusForbidden, fmt.Sprintf("tool %q is not read-only", call.Tool))
		return
	}
	if !b.reserveCall() {
		b.writeError(w, http.StatusTooManyRequests,
			fmt.Sprintf("script bridge call budget exhausted (%d calls per script)", bridgeCallLimit))
		return
	}
	args := call.Args
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	// Memoized lookups are answered before queueing so repeated searches do
	// not consume an in-flight slot. read_file stays uncached: a script may
	// poll a file it is watching.
	cacheKey := ""
	if bridgeMemoizedTool(call.Tool) {
		cacheKey = call.Tool + "\x00" + canonicalBridgeArgs(args)
		if cached, ok := b.memoGet(cacheKey); ok {
			b.writeResult(w, cached)
			return
		}
	}

	select {
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	case <-r.Context().Done():
		b.writeError(w, http.StatusServiceUnavailable, "request canceled")
		return
	case <-b.ctx.Done():
		b.writeError(w, http.StatusServiceUnavailable, "script bridge is shutting down")
		return
	}

	// The per-call deadline starts only after the slot is held: time spent
	// queueing behind other calls must not eat the tool's own budget.
	ctx, cancel := context.WithTimeout(r.Context(), bridgeCallDeadline)
	stop := context.AfterFunc(b.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	out, err := tool.Execute(ctx, args)
	if err != nil {
		b.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if cacheKey != "" {
		b.memoPut(cacheKey, out)
	}
	b.writeResult(w, out)
}

func (b *scriptBridge) reserveCall() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.calls >= bridgeCallLimit {
		return false
	}
	b.calls++
	return true
}

func (b *scriptBridge) memoGet(key string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	value, ok := b.memo[key]
	return value, ok
}

func (b *scriptBridge) memoPut(key, value string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.memo) < bridgeCallLimit {
		b.memo[key] = value
	}
}

func bridgeMemoizedTool(name string) bool {
	switch name {
	case "search_files", "web_search", "web_extract":
		return true
	}
	return false
}

// canonicalBridgeArgs normalizes argument JSON so map ordering cannot defeat
// the memo key.
func canonicalBridgeArgs(raw json.RawMessage) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(normalized)
}

func (b *scriptBridge) writeResult(w http.ResponseWriter, result string) {
	b.reply(w, http.StatusOK, bridgeCallResponse{OK: true, Result: result})
}

func (b *scriptBridge) writeError(w http.ResponseWriter, status int, message string) {
	b.reply(w, status, bridgeCallResponse{OK: false, Error: message})
}

// minimalBridgeBudgetError is the fixed reply once the per-script response
// budget is exhausted. It is deliberately tiny and bounded by the call cap.
const minimalBridgeBudgetError = `{"ok":false,"error":"script bridge response budget exhausted"}`

// reply checks the complete envelope (not just the payload) against the
// per-script response budget, truncating an oversized success result at a
// UTF-8 boundary instead of dropping it entirely.
func (b *scriptBridge) reply(w http.ResponseWriter, status int, resp bridgeCallResponse) {
	wire, err := json.Marshal(resp)
	if err != nil {
		wire = []byte(minimalBridgeBudgetError)
	}

	b.mu.Lock()
	if b.exhausted {
		b.mu.Unlock()
		writeMinimalBridgeBudgetError(w)
		return
	}
	remaining := bridgeMaxResponse - b.written
	if remaining <= 0 {
		b.exhausted = true
		b.mu.Unlock()
		writeMinimalBridgeBudgetError(w)
		return
	}
	if len(wire) > remaining {
		resp, wire = fitBridgeResponse(resp, remaining)
		if len(wire) > remaining {
			b.exhausted = true
			b.mu.Unlock()
			writeMinimalBridgeBudgetError(w)
			return
		}
	}
	b.written += len(wire)
	if resp.Truncated || b.written >= bridgeMaxResponse {
		b.exhausted = true
	}
	b.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(wire)
}

func writeMinimalBridgeBudgetError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, minimalBridgeBudgetError)
}

// fitBridgeResponse trims a successful result so its complete JSON envelope
// fits in remaining bytes. A result that cannot fit (even the fixed error
// envelope) is replaced by the short budget error.
func fitBridgeResponse(resp bridgeCallResponse, remaining int) (bridgeCallResponse, []byte) {
	if resp.OK {
		// Measure the exact envelope overhead with a one-byte result so the
		// result field is present, then leave room for the marker (whose
		// newline costs an extra byte once JSON-escaped) plus a small margin.
		probe, _ := json.Marshal(bridgeCallResponse{OK: true, Result: "x", Truncated: true})
		overhead := len(probe) - 1
		const marker = "\n[script bridge: response truncated at the 8 MiB per-script budget]"
		keep := remaining - overhead - len(marker) - 2
		if keep > 0 {
			text := truncateBridgeText(resp.Result, keep) + marker
			truncated := bridgeCallResponse{OK: true, Result: text, Truncated: true}
			wire, _ := json.Marshal(truncated)
			if len(wire) <= remaining {
				return truncated, wire
			}
		}
	}
	fallback := bridgeCallResponse{OK: false, Error: "script bridge response budget exhausted"}
	wire, _ := json.Marshal(fallback)
	return fallback, wire
}

// truncateBridgeText cuts s to at most max bytes without splitting a rune.
func truncateBridgeText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		if max <= 0 {
			return ""
		}
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// randomHex returns n crypto-random bytes as lowercase hex.
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// bridgeSuffixSeq is the non-cryptographic fallback for identifier suffixes;
// uniqueness between runs is what matters there, not secrecy (the token is
// generated separately and always fails closed).
var bridgeSuffixSeq atomic.Uint64

func bridgeRandomSuffix() string {
	if raw, err := randomHex(4); err == nil {
		return "_" + raw
	}
	return fmt.Sprintf("_%08x", bridgeSuffixSeq.Add(1))
}

// buildScriptBridgeStub renders zz_agent_bridge.go. The URL and token live in
// a function closure, never in a package-level variable, so model code in the
// same package cannot read or rewrite them into a general-purpose request
// client. Identifiers get a fresh random suffix on every execution.
//
// With an empty URL the stub still compiles and every helper returns a clear
// "unavailable" error: a failed bind must not stop the script from running.
func buildScriptBridgeStub(baseURL, token string, toolNames []string) string {
	urlName := "rpcURL" + bridgeRandomSuffix()
	tokenName := "rpcToken" + bridgeRandomSuffix()
	clientName := "rpcClient" + bridgeRandomSuffix()
	callName := "rpcCall" + bridgeRandomSuffix()
	limitName := "rpcLimit" + bridgeRandomSuffix()

	available := make(map[string]bool, len(toolNames))
	for _, name := range toolNames {
		available[name] = true
	}

	var fields, inits []string
	if available["read_file"] {
		fields = append(fields, "ReadFile func(path string) (string, error)")
		inits = append(inits, fmt.Sprintf(`		ReadFile: func(path string) (string, error) {
			return %s("read_file", map[string]any{"path": path})
		},`, callName))
	}
	if available["search_files"] {
		fields = append(fields, "SearchFiles func(pattern, glob string) (string, error)")
		inits = append(inits, fmt.Sprintf(`		SearchFiles: func(pattern, glob string) (string, error) {
			return %s("search_files", map[string]any{"pattern": pattern, "glob": glob})
		},`, callName))
	}
	if available["web_search"] {
		fields = append(fields, "WebSearch func(query string) (string, error)")
		inits = append(inits, fmt.Sprintf(`		WebSearch: func(query string) (string, error) {
			return %s("web_search", map[string]any{"query": query})
		},`, callName))
	}
	if available["web_extract"] {
		fields = append(fields, "WebExtract func(url string) (string, error)")
		inits = append(inits, fmt.Sprintf(`		WebExtract: func(url string) (string, error) {
			return %s("web_extract", map[string]any{"url": url})
		},`, callName))
	}

	structText := "struct {\n\t\t" + strings.Join(fields, "\n\t\t") + "\n\t}"
	stub := scriptBridgeStubTemplate
	for placeholder, value := range map[string]string{
		"{{STRUCT}}":         structText,
		"{{URL_NAME}}":       urlName,
		"{{URL}}":            baseURL,
		"{{TOKEN_NAME}}":     tokenName,
		"{{TOKEN}}":          token,
		"{{CLIENT_NAME}}":    clientName,
		"{{CLIENT_TIMEOUT}}": fmt.Sprintf("%d * time.Second", int(bridgeClientTimeout/time.Second)),
		"{{LIMIT_NAME}}":     limitName,
		"{{LIMIT}}":          fmt.Sprintf("%d", bridgeMaxResponse+bridgeEnvelopeSlack),
		"{{CALL_NAME}}":      callName,
		"{{INITS}}":          strings.Join(inits, "\n"),
		"{{TAG_OK}}":         "`json:\"ok\"`",
		"{{TAG_RESULT}}":     "`json:\"result\"`",
		"{{TAG_ERROR}}":      "`json:\"error\"`",
		"{{TAG_TRUNCATED}}":  "`json:\"truncated\"`",
	} {
		stub = strings.ReplaceAll(stub, placeholder, value)
	}
	return stub
}

const scriptBridgeStubTemplate = `// Code generated by the go-agent run_go script bridge. DO NOT EDIT.
//
// The bridge URL and token are captured by the closure below; no
// package-level variable holds them, so code in this package cannot read or
// rewrite them into a general-purpose HTTP client.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

var agentBridge = func() {{STRUCT}} {
	{{URL_NAME}} := "{{URL}}"
	{{TOKEN_NAME}} := "{{TOKEN}}"
	{{CLIENT_NAME}} := &http.Client{Timeout: {{CLIENT_TIMEOUT}}}
	{{LIMIT_NAME}} := int64({{LIMIT}})
	{{CALL_NAME}} := func(toolName string, args map[string]any) (string, error) {
		if {{URL_NAME}} == "" {
			return "", fmt.Errorf("agentBridge unavailable: the script bridge is not running")
		}
		payload, err := json.Marshal(map[string]any{"tool": toolName, "args": args})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequest(http.MethodPost, {{URL_NAME}}+"/call", bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+{{TOKEN_NAME}})
		req.Header.Set("Content-Type", "application/json")
		resp, err := {{CLIENT_NAME}}.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, {{LIMIT_NAME}}))
		if err != nil {
			return "", err
		}
		var envelope struct {
			OK        bool   {{TAG_OK}}
			Result    string {{TAG_RESULT}}
			Error     string {{TAG_ERROR}}
			Truncated bool   {{TAG_TRUNCATED}}
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return "", fmt.Errorf("agentBridge.%s: HTTP %d: %s", toolName, resp.StatusCode, string(body))
		}
		if !envelope.OK {
			return "", fmt.Errorf("agentBridge.%s: %s", toolName, envelope.Error)
		}
		return envelope.Result, nil
	}
	return {{STRUCT}}{
{{INITS}}
	}
}()
`
