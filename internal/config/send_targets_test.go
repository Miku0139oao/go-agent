package config

import (
	"strings"
	"testing"
)

// TestValidateSendTargets pins gateway.send_targets validation: every entry
// needs a known platform and a chat_id, and labels must be unique.
func TestValidateSendTargets(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Gateway.SendTargets = []SendTargetConfig{
		{Platform: "discord", ChatID: "123456789012345678"},
		{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net", Label: "我自己", UseFor: "private"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid send targets rejected: %v", err)
	}

	for _, target := range []SendTargetConfig{
		{Platform: "discord"},
		{ChatID: "123"},
		{Platform: "  ", ChatID: "123"},
		{Platform: "discrod", ChatID: "123"},
	} {
		bad := DefaultConfig()
		bad.Gateway.SendTargets = []SendTargetConfig{target}
		err := bad.Validate()
		if err == nil || !strings.Contains(err.Error(), "gateway.send_targets") {
			t.Fatalf("entry %+v: error = %v, want a send_targets validation error", target, err)
		}
	}

	dup := DefaultConfig()
	dup.Gateway.SendTargets = []SendTargetConfig{
		{Platform: "discord", ChatID: "1", Label: "ops"},
		{Platform: "whatsapp", ChatID: "2", Label: "OPS"},
	}
	err := dup.Validate()
	if err == nil || !strings.Contains(err.Error(), "label") {
		t.Fatalf("duplicate label error = %v", err)
	}
}

// TestSendTargetsYAMLForms pins the two accepted YAML shapes through the
// production strict decoder, including the strictness inside a mapping entry:
// an unknown key (a typo such as use-for) is an error, as is the natural
// unquoted "platform: chat" form, which YAML parses as a one-key mapping.
func TestSendTargetsYAMLForms(t *testing.T) {
	src := `
gateway:
  send_targets:
    - "discord:123456789012345678"
    - platform: whatsapp
      chat_id: 886912345678@s.whatsapp.net
      label: 我自己
      use_for: personal reminders
`
	cfg := DefaultConfig()
	if err := decodeConfigYAML([]byte(src), cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	targets := cfg.Gateway.SendTargets
	if len(targets) != 2 {
		t.Fatalf("targets = %d, want 2", len(targets))
	}
	if targets[0].Platform != "discord" || targets[0].ChatID != "123456789012345678" || targets[0].Label != "" {
		t.Fatalf("scalar form = %+v", targets[0])
	}
	if targets[1].Platform != "whatsapp" || targets[1].ChatID != "886912345678@s.whatsapp.net" ||
		targets[1].Label != "我自己" || targets[1].UseFor != "personal reminders" {
		t.Fatalf("mapping form = %+v", targets[1])
	}

	for name, bad := range map[string]string{
		"malformed scalar":       "gateway:\n  send_targets:\n    - \"nocolon\"\n",
		"unknown mapping key":    "gateway:\n  send_targets:\n    - platform: discord\n      chat_id: \"1\"\n      use-for: ops\n",
		"unquoted platform:chat": "gateway:\n  send_targets:\n    - whatsapp: 886912345678@s.whatsapp.net\n",
		"sequence entry":         "gateway:\n  send_targets:\n    - [discord, \"1\"]\n",
	} {
		cfg := DefaultConfig()
		if err := decodeConfigYAML([]byte(bad), cfg); err == nil {
			t.Fatalf("%s: entry accepted", name)
		}
	}
}
