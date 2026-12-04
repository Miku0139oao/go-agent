package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/acp"
)

// runACPOnce boots `go-agent acp` on home, performs initialize + session/new,
// optionally sends one prompt, then closes stdin and waits for the server to
// exit. It returns the session id and, when a prompt ran, the assistant text.
func runACPOnce(t *testing.T, home, prompt string) (sessionID, reply string) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = outR.Close()
	})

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
	var text strings.Builder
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
							text.WriteString(s)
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

	if prompt != "" {
		send(map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "session/prompt",
			"params": map[string]any{
				"sessionId": newRes.SessionID,
				"prompt":    []any{map[string]any{"type": "text", "text": prompt}},
			},
		})
		readUntil("3")
	}

	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("acp server exited with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("acp server did not exit after stdin closed")
	}
	return newRes.SessionID, text.String()
}

// TestACPDefersSessionPersistenceUntilFirstPrompt pins the probe fix: a bare
// session/new (T3 Code re-probes every few minutes) must leave no store row;
// the row appears with the first prompt.
func TestACPDefersSessionPersistenceUntilFirstPrompt(t *testing.T) {
	home := t.TempDir()
	setupCapturingLLM(t, home)

	probeID, _ := runACPOnce(t, home, "")
	if probeID == "" {
		t.Fatal("session/new returned no id")
	}
	if out := mustRun(t, home, "", "sessions", "list"); !strings.Contains(out, "no sessions found") {
		t.Fatalf("session/new alone persisted a row:\n%s", out)
	}

	promptID, reply := runACPOnce(t, home, "hello there")
	if promptID == "" || strings.TrimSpace(reply) == "" {
		t.Fatalf("prompted session id=%q reply=%q", promptID, reply)
	}
	out := mustRun(t, home, "", "sessions", "list")
	if strings.Contains(out, probeID) {
		t.Fatalf("probe-only session %s was persisted:\n%s", probeID, out)
	}
	if !strings.Contains(out, promptID) {
		t.Fatalf("prompted session %s missing from the store:\n%s", promptID, out)
	}
}
