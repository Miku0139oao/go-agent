package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/acp"
)

// TestACPConfigOptionsReachProvider is the end-to-end guard for the ACP
// configuration path: session/new advertises model/thought_level/mode, a
// session/set_config_option model change and effort change reach the actual
// provider request, and switching to plan mode puts the plan directive into
// the next system prompt.
func TestACPConfigOptionsReachProvider(t *testing.T) {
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
	// readUntil returns the response for id while dropping (and optionally
	// collecting) notifications that arrive before it.
	readUntil := func(id string, onUpdate func(acp.SessionUpdate)) acp.RPCMessage {
		t.Helper()
		for {
			msg := read()
			if string(msg.ID) == id {
				if msg.Error != nil {
					t.Fatalf("request %s failed: %+v", id, msg.Error)
				}
				return msg
			}
			if msg.Method == "session/update" && onUpdate != nil {
				var upd acp.SessionUpdate
				if err := json.Unmarshal(msg.Params, &upd); err != nil {
					t.Fatalf("decode session/update: %v", err)
				}
				onUpdate(upd)
			}
		}
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": acp.ProtocolVersion},
	})
	readUntil("1", nil)

	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "session/new",
		"params": map[string]any{"cwd": home, "mcpServers": []any{}},
	})
	msg := readUntil("2", nil)
	var newRes acp.SessionNewResult
	if err := json.Unmarshal(msg.Result, &newRes); err != nil || newRes.SessionID == "" {
		t.Fatalf("session/new result = %+v err=%v", newRes, err)
	}

	byID := make(map[string]acp.SessionConfigOption, len(newRes.ConfigOptions))
	for _, opt := range newRes.ConfigOptions {
		byID[opt.ConfigID] = opt
	}
	modelOpt, ok := byID["model"]
	if !ok || modelOpt.Category != acp.ConfigCategoryModel || modelOpt.Type != acp.ConfigOptionTypeSelect {
		t.Fatalf("model config option = %+v (all: %+v)", modelOpt, newRes.ConfigOptions)
	}
	if modelOpt.CurrentValue != "openai:gpt-4o" {
		t.Fatalf("model currentValue = %q, want openai:gpt-4o", modelOpt.CurrentValue)
	}
	effortOpt, ok := byID["thought_level"]
	if !ok || effortOpt.Category != acp.ConfigCategoryThoughtLevel {
		t.Fatalf("thought_level config option = %+v", effortOpt)
	}
	if effortOpt.CurrentValue != "default" {
		t.Fatalf("thought_level currentValue = %q, want default", effortOpt.CurrentValue)
	}
	modeOpt, ok := byID["mode"]
	if !ok || modeOpt.Category != acp.ConfigCategoryMode {
		t.Fatalf("mode config option = %+v", modeOpt)
	}
	var sawPlan bool
	for _, v := range modeOpt.Options {
		if v.Value == "plan" {
			sawPlan = true
		}
	}
	if !sawPlan {
		t.Fatalf("mode options lack plan: %+v", modeOpt.Options)
	}

	// Switch model through the config option; the response carries the new
	// current value.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": newRes.SessionID, "configId": "model", "value": "openai:gpt-4.1"},
	})
	msg = readUntil("3", nil)
	var setRes acp.SessionSetConfigOptionResult
	if err := json.Unmarshal(msg.Result, &setRes); err != nil {
		t.Fatalf("decode set_config_option model: %v", err)
	}
	if got := configOptionCurrent(t, setRes.ConfigOptions, "model"); got != "openai:gpt-4.1" {
		t.Fatalf("model after switch = %q", got)
	}

	// Switch reasoning effort to max.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": newRes.SessionID, "configId": "thought_level", "value": "max"},
	})
	msg = readUntil("4", nil)
	if err := json.Unmarshal(msg.Result, &setRes); err != nil {
		t.Fatalf("decode set_config_option effort: %v", err)
	}
	if got := configOptionCurrent(t, setRes.ConfigOptions, "thought_level"); got != "max" {
		t.Fatalf("thought_level after switch = %q", got)
	}

	// Switch to plan mode.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "session/set_config_option",
		"params": map[string]any{"sessionId": newRes.SessionID, "configId": "mode", "value": "plan"},
	})
	msg = readUntil("5", nil)
	if err := json.Unmarshal(msg.Result, &setRes); err != nil {
		t.Fatalf("decode set_config_option mode: %v", err)
	}
	if got := configOptionCurrent(t, setRes.ConfigOptions, "mode"); got != "plan" {
		t.Fatalf("mode after switch = %q", got)
	}

	// The next prompt must reach the provider with the switched model and
	// effort, and with the plan directive in the system prompt.
	send(map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "session/prompt",
		"params": map[string]any{
			"sessionId": newRes.SessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": "plan a change"}},
		},
	})
	readUntil("6", nil)

	body := nextBody(t, bodies)
	if got, _ := body["model"].(string); got != "gpt-4.1" {
		t.Fatalf("provider model = %q, want gpt-4.1 (body: %v)", got, body)
	}
	if got, _ := body["reasoning_effort"].(string); got != "max" {
		t.Fatalf("provider reasoning_effort = %q, want max (body: %v)", got, body)
	}
	if !systemPromptContains(body, "Plan mode is active") {
		t.Fatalf("system prompt is missing the plan directive: %v", body["messages"])
	}

	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("acp exited with error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("acp did not exit after stdin closed")
	}
}

func configOptionCurrent(t *testing.T, options []acp.SessionConfigOption, id string) string {
	t.Helper()
	for _, opt := range options {
		if opt.ConfigID == id {
			return opt.CurrentValue
		}
	}
	t.Fatalf("config option %q missing from %+v", id, options)
	return ""
}

// systemPromptContains reports whether the request body's system message
// contains want.
func systemPromptContains(body map[string]any, want string) bool {
	msgs, _ := body["messages"].([]any)
	for _, raw := range msgs {
		msg, _ := raw.(map[string]any)
		if msg == nil {
			continue
		}
		if role, _ := msg["role"].(string); role != "system" {
			continue
		}
		content, _ := msg["content"].(string)
		return strings.Contains(content, want)
	}
	return false
}
