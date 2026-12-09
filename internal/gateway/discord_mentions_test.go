package gateway

import (
	"encoding/json"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestAgentAllowedMentionsPolicy pins the gateway-wide mention policy: user
// mentions are parsed so a deliberate <@id> notifies, everyone and role
// mentions never are so generated text cannot mass-ping, and replies keep the
// replied-author ping.
func TestAgentAllowedMentionsPolicy(t *testing.T) {
	policy := agentAllowedMentions
	if policy == nil {
		t.Fatal("agentAllowedMentions is nil")
	}
	if len(policy.Parse) != 1 || policy.Parse[0] != discord.AllowedMentionTypeUsers {
		t.Fatalf("parse = %v, want exactly [users]", policy.Parse)
	}
	for _, banned := range []discord.AllowedMentionType{discord.AllowedMentionTypeEveryone, discord.AllowedMentionTypeRoles} {
		for _, got := range policy.Parse {
			if got == banned {
				t.Fatalf("parse includes %q: generated text could mass-ping", banned)
			}
		}
	}
	if !policy.RepliedUser {
		t.Fatal("RepliedUser false: replies would stop pinging the replied author")
	}
}

// assertion of the wire shape, not the Go value: what matters is what the
// API receives, and disgo's serialization is what the API sees.
type mentionEnvelope struct {
	AllowedMentions *discord.AllowedMentions `json:"allowed_mentions"`
}

func assertMentionWirePolicy(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: marshal: %v", name, err)
	}
	var env mentionEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("%s: unmarshal: %v", name, err)
	}
	am := env.AllowedMentions
	if am == nil {
		t.Fatalf("%s: wire payload has no allowed_mentions: %s", name, raw)
	}
	if len(am.Parse) != 1 || am.Parse[0] != discord.AllowedMentionTypeUsers {
		t.Fatalf("%s: wire parse = %v, want exactly [users] (payload %s)", name, am.Parse, raw)
	}
	if !am.RepliedUser {
		t.Fatalf("%s: wire replied_user is false", name)
	}
	if len(am.Roles) != 0 || len(am.Users) != 0 {
		t.Fatalf("%s: wire roles/users lists = %v/%v, want neither", name, am.Roles, am.Users)
	}
}

// TestAgentMessageBuildersCarryMentionPolicy pins the wire policy on every
// message path the gateway creates: plain text, reply, media caption, approval
// prompt and edit. Each is asserted through its marshaled payload, so a
// serialization change cannot pass vacuously on a key name alone.
func TestAgentMessageBuildersCarryMentionPolicy(t *testing.T) {
	msg := newAgentMessage("hello <@123>")
	assertMentionWirePolicy(t, "text", msg)
	if msg.AllowedMentions != agentAllowedMentions {
		t.Fatal("text message lost the shared policy pointer")
	}

	reply := newAgentReply("hi", snowflake.ID(42))
	assertMentionWirePolicy(t, "reply", reply)
	if reply.MessageReference == nil || reply.MessageReference.MessageID == nil || *reply.MessageReference.MessageID != snowflake.ID(42) {
		t.Fatalf("reply reference = %+v, want message 42", reply.MessageReference)
	}

	update := newAgentUpdate("edited")
	assertMentionWirePolicy(t, "edit", update)

	media := buildDiscordMediaMessage(OutboundMedia{Filename: "a.png", Data: []byte{1}, Caption: "cap <@1>"})
	assertMentionWirePolicy(t, "media", media)

	approval := approvalMessage(tools.ApprovalRequest{Command: "ls"}, "abc123")
	assertMentionWirePolicy(t, "approval", approval)
}
