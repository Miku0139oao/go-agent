package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/acp"
)

// TestACPPromptGoalRunsAutonomousLoop drives a /goal prompt end-to-end over
// the ACP wire: the prompt must not fail as an unknown command but run goal
// cycles, stream the cycle notice as assistant text, and finish with the goal
// summary. --max-cycles 1 keeps the canned provider (which never says [DONE])
// from looping.
func TestACPPromptGoalRunsAutonomousLoop(t *testing.T) {
	home := t.TempDir()
	bodies := setupCapturingLLM(t, home)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outR.Close() })

	cmd := NewRootCmd()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--home", home, "acp"})

	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	enc := json.NewEncoder(inW)
	dec := json.NewDecoder(outR)
	send := func(v any) {
		t.Helper()
		if err := enc.Encode(v); err != nil {
			t.Fatalf("encode: %v", err)
		}
	}

	type readResult struct {
		msg acp.RPCMessage
		err error
	}
	frames := make(chan readResult, 64)
	stopRead := make(chan struct{})
	t.Cleanup(func() { close(stopRead) })
	go func() {
		for {
			var msg acp.RPCMessage
			err := dec.Decode(&msg)
			select {
			case frames <- readResult{msg: msg, err: err}:
			case <-stopRead:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	read := func() acp.RPCMessage {
		t.Helper()
		select {
		case res := <-frames:
			if res.err != nil {
				t.Fatalf("decode: %v", res.err)
			}
			return res.msg
		case <-time.After(20 * time.Second):
			t.Fatal("timed out waiting for an ACP frame")
			return acp.RPCMessage{}
		}
	}

	var reply strings.Builder
	readUntil := func(id string) acp.RPCMessage {
		t.Helper()
		for {
			msg := read()
			if string(msg.ID) == id {
				if msg.Error != nil {
					t.Fatalf("request %s failed: %+v", id, msg.Error)
				}
				return msg
			}
			if msg.Method == "session/update" {
				var upd acp.SessionUpdate
				if err := json.Unmarshal(msg.Params, &upd); err != nil {
					t.Fatalf("decode session/update: %v", err)
				}
				if upd.Update.SessionUpdate == acp.UpdateAgentMessageChunk {
					if block, ok := upd.Update.Content.(map[string]any); ok {
						if s, ok := block["text"].(string); ok {
							reply.WriteString(s)
						}
					}
				}
			}
		}
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": acp.ProtocolVersion},
	})
	readUntil("1")

	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{"cwd": home, "mcpServers": []any{}},
	})
	var newRes acp.SessionNewResult
	if err := json.Unmarshal(readUntil("2").Result, &newRes); err != nil || newRes.SessionID == "" {
		t.Fatalf("session/new result = %+v err=%v", newRes, err)
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": newRes.SessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "/goal finish everything --max-cycles 1"}},
		},
	})
	var promptRes acp.SessionPromptResult
	if err := json.Unmarshal(readUntil("3").Result, &promptRes); err != nil {
		t.Fatalf("decode prompt result: %v", err)
	}
	if promptRes.StopReason != acp.StopEndTurn {
		t.Fatalf("stop reason = %q, want end_turn", promptRes.StopReason)
	}

	text := reply.String()
	for _, want := range []string{"goal: cycle 1/1", "goal not achieved after 1 cycle(s)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("goal reply missing %q:\n%s", want, text)
		}
	}

	// One cycle means exactly one provider request.
	body := nextBody(t, bodies)
	msgs, _ := body["messages"].([]any)
	foundGoal := false
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		content, _ := msg["content"].(string)
		if strings.Contains(content, "# Goal") && strings.Contains(content, "finish everything") {
			foundGoal = true
		}
	}
	if !foundGoal {
		t.Fatalf("goal prompt never reached the provider: %+v", msgs)
	}
	select {
	case extra := <-bodies:
		t.Fatalf("unexpected extra provider request: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
}
