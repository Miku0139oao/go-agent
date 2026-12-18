package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/mcpserve"
)

// TestChatTurnsDisableAutoContinue pins the chat-surface opt-out on both web
// entry points: neither the anonymous/member guest turn nor the ephemeral
// admin debug turn may auto-answer its own closing follow-up offer. Their
// replies are carried by the turn's final text only, so a second automatic
// model call would replace the visible answer with the continuation.
func TestChatTurnsDisableAutoContinue(t *testing.T) {
	const answer = "已整理完第 1 到第 3 波。要我接著列第 4 到第 9 波嗎？"

	cases := []struct {
		name string
		run  func(rt *Runtime) (string, int, error)
	}{
		{
			name: "mcp guest turn",
			run: func(rt *Runtime) (string, int, error) {
				sp := rt.Provider.(*scriptedCalibrateProvider)
				turn := mcpGuestTurn(rt)
				res, err := turn(context.Background(), "", "webui|guest|conv_auto_continue", mcpserve.TurnRequest{
					Message:       "查關卡 11950 的第 1 到第 3 波",
					MaxIterations: 8,
				})
				if res == nil {
					return "", len(sp.reqs), err
				}
				return res.FinalText, len(sp.reqs), err
			},
		},
		{
			name: "admin ephemeral turn",
			run: func(rt *Runtime) (string, int, error) {
				sp := rt.Provider.(*scriptedCalibrateProvider)
				res, err := runAdminEphemeralTurn(rt, context.Background(), mcpserve.TurnRequest{
					Message:         "系統健康嗎？",
					MaxIterations:   8,
					Ephemeral:       true,
					ReplaceMCPTools: true,
					SoulOverride:    mcpserve.AdminAskSoulPrompt,
				})
				if res == nil {
					return "", len(sp.reqs), err
				}
				return res.FinalText, len(sp.reqs), err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sp := &scriptedCalibrateProvider{steps: []calibrateStep{
				{content: answer},
				{content: "不應被自動續答。"},
			}}
			rt := adminTurnTestRuntime(t, sp)
			got, calls, err := tc.run(rt)
			if err != nil {
				t.Fatalf("turn: %v", err)
			}
			if calls != 1 {
				t.Fatalf("provider calls = %d, want 1 (auto-continue disabled)", calls)
			}
			if got != answer || !strings.Contains(got, "要我接著") {
				t.Fatalf("FinalText = %q, want the original reply containing the follow-up offer", got)
			}
		})
	}
}
