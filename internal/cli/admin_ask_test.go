package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/mcpserve"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

func TestIsAdminDebugToolName(t *testing.T) {
	for _, name := range []string{"tos_admin_health", "mcp_shop_tos_admin_search_logs", "mcp_other_tos_admin_alerts"} {
		if !isAdminDebugToolName(name) {
			t.Fatalf("%q should be an admin debug tool", name)
		}
	}
	for _, name := range []string{"toads_admin_health", "mcp_shop_tos_remember", "tos_admin", ""} {
		if isAdminDebugToolName(name) {
			t.Fatalf("%q should not be an admin debug tool", name)
		}
	}
}

func adminTurnTestRuntime(t *testing.T, p llm.Provider) *Runtime {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.DefaultConfig()
	cfg.Provider = "fake"
	cfg.Model = "fake-model"
	home := t.TempDir()
	return &Runtime{
		HomeDir: home,
		WorkDir: filepath.Join(home, "workspace"),
		Cfg:     cfg,
		Paths: config.Paths{
			Home:     home,
			SoulFile: filepath.Join(home, "SOUL.md"),
			TmpDir:   filepath.Join(home, "tmp"),
		},
		Env:      config.NewEnvResolverWithProc(nil, func(string) (string, bool) { return "", false }),
		Store:    st,
		Provider: p,
	}
}

// TestRunAdminEphemeralTurnReplaysHistoryAndTools pins the ephemeral admin
// path: the browser-held history is replayed into the prompt, only the
// supplied admin tool set exists, the admin soul replaces the profile soul,
// and nothing is written to the profile's persistent store.
func TestRunAdminEphemeralTurnReplaysHistoryAndTools(t *testing.T) {
	tool := &fakeCalibrateTool{name: "mcp_shop_tos_admin_health", readOnly: true, out: "健康：全部正常"}
	sp := &scriptedCalibrateProvider{steps: []calibrateStep{
		{
			toolCalls: []llm.ToolCall{{ID: "c1", Name: tool.Name(), Arguments: `{}`}},
			usage:     llm.Usage{InputTokens: 100, OutputTokens: 20},
		},
		{
			content: "系統目前正常（依據 tos_admin_health）。",
			usage:   llm.Usage{InputTokens: 150, OutputTokens: 30},
		},
	}}
	rt := adminTurnTestRuntime(t, sp)

	var events []agent.Event
	sink := func(ev agent.Event) { events = append(events, ev) }
	res, err := runAdminEphemeralTurn(rt, context.Background(), mcpserve.TurnRequest{
		Message:         "現在健康嗎？",
		MaxIterations:   8,
		Sink:            sink,
		ExtraTools:      []tools.Tool{tool},
		ReplaceMCPTools: true,
		Ephemeral:       true,
		History: []mcpserve.TurnHistoryMessage{
			{Role: "user", Content: "先自我介紹"},
			{Role: "assistant", Content: "我是除錯助手"},
		},
		SoulOverride: mcpserve.AdminAskSoulPrompt,
	})
	if err != nil {
		t.Fatalf("ephemeral turn: %v", err)
	}
	if res.FinalText != "系統目前正常（依據 tos_admin_health）。" {
		t.Fatalf("FinalText = %q", res.FinalText)
	}
	if calls := tool.callList(); len(calls) != 1 {
		t.Fatalf("admin tool calls = %d, want 1", len(calls))
	}
	if len(sp.reqs) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(sp.reqs))
	}
	first := sp.reqs[0]
	if !strings.HasPrefix(first.SystemPrompt, mcpserve.AdminAskSoulPrompt) {
		head := first.SystemPrompt
		if len(head) > 80 {
			head = head[:80]
		}
		t.Fatalf("system prompt does not start with the admin soul: %q", head)
	}
	if strings.Contains(first.SystemPrompt, "神魔之塔攻略助手") {
		t.Fatalf("admin system prompt leaked the shop profile soul")
	}
	if len(first.Tools) != 1 || first.Tools[0].Name != tool.Name() {
		t.Fatalf("tools = %+v, want only the admin tool", first.Tools)
	}
	// History + the new user message reach the model in order.
	var roles, contents []string
	for _, m := range first.Messages {
		roles = append(roles, m.Role)
		contents = append(contents, m.Content)
	}
	if len(first.Messages) != 3 || roles[0] != "user" || contents[0] != "先自我介紹" ||
		roles[1] != "assistant" || contents[1] != "我是除錯助手" ||
		roles[2] != "user" || !strings.Contains(contents[2], "現在健康嗎？") {
		t.Fatalf("first request messages = %+v (roles=%v)", first.Messages, roles)
	}
	// Second request carries the tool result and the tool definition.
	second := sp.reqs[1]
	if len(second.Tools) != 1 {
		t.Fatalf("second request tools = %d, want 1", len(second.Tools))
	}
	foundToolResult := false
	for _, m := range second.Messages {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, "健康：全部正常") {
			foundToolResult = true
		}
	}
	if !foundToolResult {
		t.Fatalf("second request missing tool result: %+v", second.Messages)
	}
	// Deltas stream through the sink.
	gotDelta := false
	for _, ev := range events {
		if ev.Type == agent.EventTextDelta && strings.Contains(ev.Text, "系統目前正常") {
			gotDelta = true
		}
	}
	if !gotDelta {
		t.Fatalf("no text delta reached the sink: %+v", events)
	}
	// Nothing reached the persistent runtime store (no session/transcript).
	if sess, err := rt.Store.FindLatestSessionByExternalChat(context.Background(), "admin-ask", "admin-ask|ephemeral"); err == nil && sess != nil {
		t.Fatalf("admin turn persisted a session in the runtime store: %+v", sess)
	}
	// But usage is recorded in the real ledger.
	totals, err := rt.Store.UsageTotalsBySourceSince(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("usage totals: %v", err)
	}
	foundUsage := false
	for _, t := range totals {
		if t.Source == "admin-ask" && t.InputTokens == 250 && t.OutputTokens == 50 {
			foundUsage = true
		}
	}
	if !foundUsage {
		t.Fatalf("usage totals = %+v, want admin-ask 250/50", totals)
	}
}

// TestAdminAskToolsFiltersAndFailsClosed pins the tool filter: only
// tos_admin_* read-only tools pass, and an empty admin credential is refused.
func TestAdminAskToolsFiltersAndFailsClosed(t *testing.T) {
	// The played-back admin tools arrive from the visitor dialer; with a fake
	// runtime we exercise the filter indirectly through isAdminDebugToolName
	// and the credential requirement.
	rt := adminTurnTestRuntime(t, &scriptedCalibrateProvider{})
	if _, _, err := adminAskTools(rt)(context.Background(), "", ""); err == nil {
		t.Fatal("adminAskTools must fail closed without a per-user credential")
	}
	if got := isAdminDebugToolName("mcp_shop_tos_admin_search_logs"); !got {
		t.Fatal("admin tool name not recognized")
	}
	if got := isAdminDebugToolName("mcp_shop_tos_search"); got {
		t.Fatal("guest tool name must not match the admin filter")
	}
}
