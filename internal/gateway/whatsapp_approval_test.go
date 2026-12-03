package gateway

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestWhatsAppReactionDecision pins the reaction → decision mapping, including
// both emoji presentations, reaction removals and unrelated emoji.
func TestWhatsAppReactionDecision(t *testing.T) {
	for _, text := range []string{"✅", "✔️", "☑️", "👍"} {
		if d, ok := whatsAppReactionDecision(text); !ok || d != tools.DecisionAllowOnce {
			t.Fatalf("%q → %q,%v, want approve-once", text, d, ok)
		}
	}
	for _, text := range []string{"❌", "✖️", "🚫", "👎"} {
		if d, ok := whatsAppReactionDecision(text); !ok || d != tools.DecisionDeny {
			t.Fatalf("%q → %q,%v, want deny", text, d, ok)
		}
	}
	for _, text := range []string{"", "❤️", "😂", "✅ please run it"} {
		if _, ok := whatsAppReactionDecision(text); ok {
			t.Fatalf("%q was recognized as an approval answer", text)
		}
	}
}

// TestHandleApprovalReactionResolves pins the reaction path: a reaction on the
// prompt message resolves that request for the requester; reactions from
// anyone else, on other messages, or with unrelated emoji change nothing.
func TestHandleApprovalReactionResolves(t *testing.T) {
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	own := types.NewJID("886912345678", types.DefaultUserServer)
	a.ownJID = own
	phone := own.ToNonAD().String()
	scope := ApprovalScope{Platform: "whatsapp", ChatID: phone, UserID: phone}
	ctx := context.Background()

	reaction := func(target, emoji string) *waE2E.ReactionMessage {
		return &waE2E.ReactionMessage{
			Key:  &waCommon.MessageKey{ID: proto.String(target)},
			Text: proto.String(emoji),
		}
	}
	info := types.MessageInfo{MessageSource: types.MessageSource{Sender: own, Chat: own}}

	// A matching reaction resolves the pending approval and clears the ref.
	id, ch, cancel := a.broker.Register(scope)
	defer cancel()
	a.setPromptRef("MSG1", approvalPromptRef{scope: scope, shortID: id})
	a.handleApprovalReaction(ctx, info, reaction("MSG1", "✅"), types.JID{}, a.ownJID)
	select {
	case d := <-ch:
		if d != tools.DecisionAllowOnce {
			t.Fatalf("decision = %q, want approve-once", d)
		}
	case <-time.After(time.Second):
		t.Fatal("reaction did not resolve the approval")
	}
	if _, ok := a.promptRef("MSG1"); ok {
		t.Fatal("prompt ref survived resolution")
	}

	// Another allowlisted person reacting on the prompt fails the actor check.
	id2, ch2, cancel2 := a.broker.Register(scope)
	defer cancel2()
	a.setPromptRef("MSG2", approvalPromptRef{scope: scope, shortID: id2})
	other := types.NewJID("886900000000", types.DefaultUserServer)
	a.handleApprovalReaction(ctx, types.MessageInfo{MessageSource: types.MessageSource{Sender: other, Chat: own}}, reaction("MSG2", "❌"), types.JID{}, a.ownJID)
	select {
	case d := <-ch2:
		t.Fatalf("wrong actor resolved the approval: %q", d)
	case <-time.After(50 * time.Millisecond):
	}
	if _, ok := a.promptRef("MSG2"); !ok {
		t.Fatal("wrong actor removed the prompt ref")
	}

	// An unrelated message ID and an unrelated emoji both change nothing.
	a.handleApprovalReaction(ctx, info, reaction("SOMEONE-ELSE", "✅"), types.JID{}, a.ownJID)
	a.handleApprovalReaction(ctx, info, reaction("MSG2", "😂"), types.JID{}, a.ownJID)
	select {
	case d := <-ch2:
		t.Fatalf("non-approval reaction resolved the approval: %q", d)
	case <-time.After(50 * time.Millisecond):
	}
	a.broker.Resolve(id2, scope, tools.DecisionDeny) // settle the pending entry
}
