package acp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// configSession is a fakeSession that also implements ConfigOptionProvider.
type configSession struct {
	*fakeSession

	mu     sync.Mutex
	values map[string]string
	sets   []string
}

func newConfigSession(id string) *configSession {
	return &configSession{
		fakeSession: &fakeSession{id: id},
		values: map[string]string{
			"model":         "openai:gpt-4o",
			"thought_level": "default",
			"mode":          "ask",
		},
	}
}

func (s *configSession) ConfigOptions() []SessionConfigOption {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.optionsLocked()
}

func (s *configSession) optionsLocked() []SessionConfigOption {
	return []SessionConfigOption{
		{
			ConfigID: "model", Name: "Model", Category: ConfigCategoryModel,
			Type: ConfigOptionTypeSelect, CurrentValue: s.values["model"],
			Options: []SessionConfigOptionValue{
				{Value: "openai:gpt-4o", Name: "gpt-4o"},
				{Value: "openai:gpt-4.1", Name: "gpt-4.1"},
			},
		},
		{
			ConfigID: "thought_level", Name: "Reasoning Effort", Category: ConfigCategoryThoughtLevel,
			Type: ConfigOptionTypeSelect, CurrentValue: s.values["thought_level"],
			Options: []SessionConfigOptionValue{
				{Value: "default", Name: "Default"},
				{Value: "high", Name: "High"},
			},
		},
		{
			ConfigID: "mode", Name: "Mode", Category: ConfigCategoryMode,
			Type: ConfigOptionTypeSelect, CurrentValue: s.values["mode"],
			Options: []SessionConfigOptionValue{
				{Value: "plan", Name: "Plan"},
				{Value: "ask", Name: "Ask"},
			},
		},
	}
}

func (s *configSession) SetConfigOption(_ context.Context, configID, value string) ([]SessionConfigOption, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.values[configID]; !ok {
		return nil, errors.New("unknown config option " + configID)
	}
	s.values[configID] = value
	s.sets = append(s.sets, configID+"="+value)
	return s.optionsLocked(), nil
}

func (s *configSession) applied() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sets...)
}

func optionByID(options []SessionConfigOption, id string) *SessionConfigOption {
	for i := range options {
		if options[i].ConfigID == id {
			return &options[i]
		}
	}
	return nil
}

// TestSessionNewAdvertisesConfigOptions pins the advertisement: session/new
// carries the three select options with their categories and current values.
func TestSessionNewAdvertisesConfigOptions(t *testing.T) {
	session := newConfigSession("sess-cfg")
	backend := &fakeBackend{newFn: func(context.Context, string, []MCPServerSpec, PermissionFunc) (Session, error) {
		return session, nil
	}}
	p := newTestPeer(t, backend)
	_ = p.mustInitialize(t)

	res, rpcErr := p.call("session/new", SessionNewParams{Cwd: "/tmp"})
	requireOK(t, rpcErr)
	var newRes SessionNewResult
	mustUnmarshal(t, res, &newRes)
	if len(newRes.ConfigOptions) != 3 {
		t.Fatalf("configOptions = %d, want 3: %+v", len(newRes.ConfigOptions), newRes.ConfigOptions)
	}
	model := optionByID(newRes.ConfigOptions, "model")
	if model == nil || model.Category != ConfigCategoryModel || model.Type != ConfigOptionTypeSelect {
		t.Fatalf("model option = %+v", model)
	}
	if model.CurrentValue != "openai:gpt-4o" || len(model.Options) != 2 {
		t.Fatalf("model option current/options = %q/%d", model.CurrentValue, len(model.Options))
	}
	if effort := optionByID(newRes.ConfigOptions, "thought_level"); effort == nil || effort.Category != ConfigCategoryThoughtLevel {
		t.Fatalf("thought_level option = %+v", effort)
	}
	mode := optionByID(newRes.ConfigOptions, "mode")
	if mode == nil || mode.Category != ConfigCategoryMode || mode.CurrentValue != "ask" {
		t.Fatalf("mode option = %+v", mode)
	}
}

// TestConfigOptionsUseV1FieldName pins the wire shape of session config
// options to the published ACP v1 field name, "id". The v2 draft renamed the
// field to "configId"; T3 Code's v1 generation decodes that name too but then
// stores the payload raw and indexes it by ".id", so a configId-named option
// is id-less downstream and every later turn start dies with
// "Cannot read properties of undefined (reading 'trim')". Both session/new
// and session/load must therefore speak v1. A "configId" key in the payload
// re-triggers that failure path.
func TestConfigOptionsUseV1FieldName(t *testing.T) {
	session := newConfigSession("sess-ids")
	backend := &fakeBackend{
		newFn: func(context.Context, string, []MCPServerSpec, PermissionFunc) (Session, error) {
			return session, nil
		},
		loadFn: func(context.Context, string, string, []MCPServerSpec, PermissionFunc) (Session, error) {
			return session, nil
		},
	}
	p := newTestPeer(t, backend)
	_ = p.mustInitialize(t)

	res, rpcErr := p.call("session/new", SessionNewParams{Cwd: "/tmp"})
	requireOK(t, rpcErr)
	assertV1OptionIDs(t, res, "session/new")

	loadRes, rpcErr := p.call("session/load", SessionLoadParams{SessionID: "sess-ids", Cwd: "/tmp"})
	requireOK(t, rpcErr)
	assertV1OptionIDs(t, loadRes, "session/load")
}

// assertV1OptionIDs checks every config option in a response carries the v1
// "id" key and no v2 "configId" key.
func assertV1OptionIDs(t *testing.T, raw []byte, label string) {
	t.Helper()
	var shape struct {
		ConfigOptions []map[string]any `json:"configOptions"`
	}
	mustUnmarshal(t, raw, &shape)
	if len(shape.ConfigOptions) == 0 {
		t.Fatalf("%s carried no configOptions", label)
	}
	for _, option := range shape.ConfigOptions {
		id, _ := option["id"].(string)
		if id == "" {
			t.Fatalf("%s option has no v1 id: %v", label, option)
		}
		if _, present := option["configId"]; present {
			t.Fatalf("%s option carries the v2 configId key, which breaks v1 clients downstream: %v", label, option)
		}
	}
}

// TestSetConfigOptionAppliesAndNotifies pins the request path: the option is
// applied through the provider, the response carries the refreshed list, and
// a config_option_update notification follows.
func TestSetConfigOptionAppliesAndNotifies(t *testing.T) {
	session := newConfigSession("sess-set")
	backend := &fakeBackend{newFn: func(context.Context, string, []MCPServerSpec, PermissionFunc) (Session, error) {
		return session, nil
	}}
	p := newTestPeer(t, backend)
	_ = p.mustInitialize(t)

	res, rpcErr := p.call("session/new", SessionNewParams{Cwd: "/tmp"})
	requireOK(t, rpcErr)
	var newRes SessionNewResult
	mustUnmarshal(t, res, &newRes)

	raw, rpcErr := p.call("session/set_config_option", map[string]any{
		"sessionId": newRes.SessionID,
		"configId":  "thought_level",
		"value":     "high",
	})
	requireOK(t, rpcErr)
	var setRes SessionSetConfigOptionResult
	mustUnmarshal(t, raw, &setRes)
	effort := optionByID(setRes.ConfigOptions, "thought_level")
	if effort == nil || effort.CurrentValue != "high" {
		t.Fatalf("refreshed thought_level = %+v, want high", effort)
	}
	if got := session.applied(); len(got) != 1 || got[0] != "thought_level=high" {
		t.Fatalf("applied = %v, want [thought_level=high]", got)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-p.notifs:
			if msg.Method != "session/update" {
				continue
			}
			var upd SessionUpdate
			mustUnmarshal(t, msg.Params, &upd)
			if upd.Update.SessionUpdate != UpdateConfigOption {
				continue
			}
			if upd.SessionID != newRes.SessionID {
				t.Fatalf("update sessionId = %q", upd.SessionID)
			}
			got := optionByID(upd.Update.ConfigOptions, "thought_level")
			if got == nil || got.CurrentValue != "high" {
				t.Fatalf("update thought_level = %+v, want high", got)
			}
			return
		case <-deadline:
			t.Fatal("no config_option_update notification was sent")
		}
	}
}

// TestSetConfigOptionRejectsBadInput pins the error paths: non-string values
// are invalid params, unknown options are refused by the session, and a
// session without ConfigOptionProvider is told so.
func TestSetConfigOptionRejectsBadInput(t *testing.T) {
	session := newConfigSession("sess-bad")
	plain := &fakeSession{id: "sess-plain"}
	backend := &fakeBackend{newFn: func(ctx context.Context, cwd string, mcp []MCPServerSpec, ask PermissionFunc) (Session, error) {
		if cwd == "/plain" {
			return plain, nil
		}
		return session, nil
	}}
	p := newTestPeer(t, backend)
	_ = p.mustInitialize(t)

	res, rpcErr := p.call("session/new", SessionNewParams{Cwd: "/tmp"})
	requireOK(t, rpcErr)
	var newRes SessionNewResult
	mustUnmarshal(t, res, &newRes)

	if _, rpcErr := p.call("session/set_config_option", map[string]any{
		"sessionId": newRes.SessionID, "configId": "thought_level", "value": 3,
	}); rpcErr == nil || rpcErr.Code != ErrCodeInvalidParams {
		t.Fatalf("numeric value error = %+v, want invalid params", rpcErr)
	}
	if _, rpcErr := p.call("session/set_config_option", map[string]any{
		"sessionId": newRes.SessionID, "configId": "bogus", "value": "x",
	}); rpcErr == nil || rpcErr.Code != ErrCodeInternal {
		t.Fatalf("unknown option error = %+v, want internal error from the session", rpcErr)
	}
	if _, rpcErr := p.call("session/set_config_option", map[string]any{
		"sessionId": "nope", "configId": "mode", "value": "plan",
	}); rpcErr == nil || rpcErr.Code != ErrCodeInvalidParams {
		t.Fatalf("unknown session error = %+v, want invalid params", rpcErr)
	}

	res, rpcErr = p.call("session/new", SessionNewParams{Cwd: "/plain"})
	requireOK(t, rpcErr)
	var plainRes SessionNewResult
	mustUnmarshal(t, res, &plainRes)
	if len(plainRes.ConfigOptions) != 0 {
		t.Fatalf("plain session advertised configOptions: %+v", plainRes.ConfigOptions)
	}
	if _, rpcErr := p.call("session/set_config_option", map[string]any{
		"sessionId": plainRes.SessionID, "configId": "mode", "value": "plan",
	}); rpcErr == nil || rpcErr.Code != ErrCodeInvalidRequest {
		t.Fatalf("plain session set_config_option error = %+v, want invalid request", rpcErr)
	}
}

// TestLegacySetModelEmitsConfigUpdate pins that the legacy set_model path also
// pushes config_option_update, so a client on the old call keeps its picker in
// sync.
func TestLegacySetModelEmitsConfigUpdate(t *testing.T) {
	session := newConfigSession("sess-legacy")
	backend := &fakeBackend{newFn: func(context.Context, string, []MCPServerSpec, PermissionFunc) (Session, error) {
		return session, nil
	}}
	p := newTestPeer(t, backend)
	_ = p.mustInitialize(t)
	res, rpcErr := p.call("session/new", SessionNewParams{Cwd: "/tmp"})
	requireOK(t, rpcErr)
	var newRes SessionNewResult
	mustUnmarshal(t, res, &newRes)

	// Drain the session/new result only; the notification follows set_model.
	if _, rpcErr := p.call("session/set_model", SessionSetModelParams{SessionID: newRes.SessionID, ModelID: "openai:gpt-4.1"}); rpcErr != nil {
		t.Fatalf("session/set_model: %+v", rpcErr)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-p.notifs:
			if msg.Method != "session/update" {
				continue
			}
			var upd SessionUpdate
			mustUnmarshal(t, msg.Params, &upd)
			if upd.Update.SessionUpdate != UpdateConfigOption {
				continue
			}
			if len(upd.Update.ConfigOptions) == 0 {
				t.Fatal("config_option_update carried no options")
			}
			return
		case <-deadline:
			t.Fatal("legacy set_model did not emit config_option_update")
		}
	}
}

// Compile-time guards.
var (
	_ ConfigOptionProvider = (*configSession)(nil)
	_ Session              = (*configSession)(nil)
)
