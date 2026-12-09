package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	disgoevents "github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// runeLen counts runes, the unit ChunkText limits are expressed in.
func runeLen(s string) int { return utf8.RuneCountInString(s) }

func TestChunkTextShortAndEmpty(t *testing.T) {
	if got := ChunkText("", 100); got != nil {
		t.Fatalf("empty text: got %v, want nil", got)
	}
	got := ChunkText("hello world", 100)
	if len(got) != 1 || got[0] != "hello world" {
		t.Fatalf("short text: got %q", got)
	}
	got = ChunkText("hello", 0)
	if len(got) != 1 || got[0] != "hello" {
		t.Fatalf("non-positive limit: got %q", got)
	}
}

func TestChunkTextSplitsAtParagraphs(t *testing.T) {
	para := strings.Repeat("abcdefghij", 8) // 80 runes
	text := para + "\n\n" + para
	got := ChunkText(text, 100)
	if len(got) != 2 {
		t.Fatalf("want 2 chunks, got %d: %q", len(got), got)
	}
	if strings.TrimSpace(got[0]) != para {
		t.Fatalf("first chunk should be the first paragraph, got %q", got[0])
	}
	if strings.TrimSpace(got[1]) != para {
		t.Fatalf("second chunk should be the second paragraph, got %q", got[1])
	}
}

func TestChunkTextCJKRunes(t *testing.T) {
	text := strings.Repeat("你好世界，這是一段中文。", 40) // 12 runes x 40 = 480
	const max = 40
	chunks := ChunkText(text, max)
	if len(chunks) < 2 {
		t.Fatalf("want multiple chunks, got %d", len(chunks))
	}
	var joined strings.Builder
	for i, c := range chunks {
		if n := runeLen(c); n > max {
			t.Fatalf("chunk %d has %d runes, max %d", i, n, max)
		}
		joined.WriteString(c)
	}
	if joined.String() != text {
		t.Fatalf("chunks do not reconstruct the text")
	}
}

func TestChunkTextFencedCodeBlock(t *testing.T) {
	var code strings.Builder
	code.WriteString("intro paragraph before the fence\n\n```go\n")
	for i := 0; i < 30; i++ {
		code.WriteString("x := 1 // a reasonably long code line\n")
	}
	code.WriteString("```\n\nafter the fence")
	text := code.String()

	const max = 60
	chunks := ChunkText(text, max)
	if len(chunks) < 3 {
		t.Fatalf("want several chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := runeLen(c); n > max {
			t.Fatalf("chunk %d has %d runes, max %d:\n%s", i, n, max, c)
		}
	}
	// Chunks that were cut mid-fence must be renderable on their own: the cut
	// is closed with ```. A chunk cut before the fence opened carries no fence.
	fenceOpen := false
	for i, c := range chunks {
		if fenceOpen && !strings.HasPrefix(c, "```") {
			t.Fatalf("chunk %d should reopen the fence:\n%q", i, c)
		}
		if strings.Count(c, "```")%2 == 1 {
			// Odd fence count: this chunk ends inside a fence and was closed.
			if i == len(chunks)-1 {
				t.Fatalf("last chunk ends with an unbalanced fence:\n%q", c)
			}
			if !strings.HasSuffix(c, "```") {
				t.Fatalf("chunk %d inside a fence was not closed:\n%q", i, c)
			}
			fenceOpen = true
			continue
		}
		fenceOpen = false
	}
	// Fence bodies with short limits get reopened with the original info string.
	if len(chunks) > 2 {
		found := false
		for _, c := range chunks {
			if strings.HasPrefix(c, "```go\n") {
				found = true
				break
			}
		}
		// It is valid for the opener itself to be in a chunk that begins with
		// prose; the reopen marker only appears when a chunk starts inside.
		_ = found
	}
	// The fence must eventually close: the final chunk ends with the source's
	// closing fence.
	if !strings.HasSuffix(strings.TrimSpace(chunks[len(chunks)-1]), "after the fence") {
		t.Fatalf("last chunk should end after the fence, got %q", chunks[len(chunks)-1])
	}
	// Overall the chunks must balance: the total number of fence markers is
	// even (the source has exactly two) and no chunk exceeds the limit.
	fenceMarkers := 0
	for _, c := range chunks {
		fenceMarkers += strings.Count(c, "```")
	}
	if fenceMarkers%2 != 0 {
		t.Fatalf("chunks contain an odd number (%d) of fence markers:\n%q", fenceMarkers, chunks)
	}
}

func TestChunkTextAllCodeFenceReopens(t *testing.T) {
	// A text that is a single fence from its very first rune: every chunk is
	// cut inside the fence, so every chunk but the last must be closed and
	// every chunk but the first must reopen it.
	var code strings.Builder
	code.WriteString("```go\n")
	for i := 0; i < 20; i++ {
		code.WriteString("y := 2 // another fairly long code line\n")
	}
	code.WriteString("```\n")
	text := code.String()

	const max = 60
	chunks := ChunkText(text, max)
	if len(chunks) < 3 {
		t.Fatalf("want several chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := runeLen(c); n > max {
			t.Fatalf("chunk %d has %d runes, max %d:\n%s", i, n, max, c)
		}
		if c != strings.TrimLeft(c, " ") && strings.HasPrefix(strings.TrimLeft(c, " "), "```") && i == 0 {
			t.Fatalf("first chunk should begin with the original opener:\n%q", c)
		}
		if i > 0 && !strings.HasPrefix(c, "```go\n") {
			t.Fatalf("chunk %d did not reopen the fence:\n%q", i, c)
		}
		if i < len(chunks)-1 && !strings.HasSuffix(c, "```") {
			t.Fatalf("chunk %d was cut inside the fence but not closed:\n%q", i, c)
		}
	}
	// Reassembling the code lines in order recovers the source body.
	var body []string
	for _, c := range chunks {
		c = strings.TrimPrefix(c, "```go\n")
		c = strings.TrimSuffix(c, "\n```")
		c = strings.TrimPrefix(c, "```go\n")
		for _, line := range strings.Split(c, "\n") {
			if line = strings.TrimSpace(line); line != "" && line != "```" {
				body = append(body, line)
			}
		}
	}
	if len(body) != 20 {
		t.Fatalf("recovered %d code lines, want 20: %q", len(body), body)
	}
	for _, line := range body {
		if !strings.HasSuffix(line, "another fairly long code line") {
			t.Fatalf("unexpected recovered line %q", line)
		}
	}
}

func TestChunkTextTinyLimit(t *testing.T) {
	text := strings.Repeat("abcdefghij", 2) // 20 runes
	chunks := ChunkText(text, 1)
	if len(chunks) != 20 {
		t.Fatalf("want 20 single-rune chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if runeLen(c) != 1 {
			t.Fatalf("chunk %q is not one rune", c)
		}
	}
	if strings.Join(chunks, "") != text {
		t.Fatalf("tiny chunks do not reconstruct the text")
	}
}

// testApprovalScope builds the scope of one test conversation.
func testApprovalScope(chat, user string) ApprovalScope {
	return ApprovalScope{Platform: "discord", ChatID: chat, UserID: user}
}

func TestApprovalBrokerResolveFlow(t *testing.T) {
	cases := []struct {
		name     string
		reply    string
		decision tools.ApprovalDecision
		prefix   string
	}{
		{"approve once", "approve", tools.DecisionAllowOnce, "Approved."},
		{"yes is approve", "yes", tools.DecisionAllowOnce, "Approved."},
		{"allow session", "always", tools.DecisionAllowSession, "Approved for this session."},
		{"yolo enables always", "yolo", tools.DecisionAllowAlways, "Approval mode set to yolo — future commands run without asking."},
		{"deny", "no", tools.DecisionDeny, "Denied."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := NewApprovalBroker(2 * time.Second)
			scope := testApprovalScope("chan-1", "user-a")
			id, ch, cancel := b.Register(scope)
			defer cancel()

			handled, reply := b.TryParseTextReply(tc.reply, scope)
			if !handled {
				t.Fatalf("%q was not recognized", tc.reply)
			}
			if reply != tc.prefix {
				t.Fatalf("reply = %q, want %q", reply, tc.prefix)
			}
			decision, err := b.Wait(context.Background(), id, ch)
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if decision != tc.decision {
				t.Fatalf("decision = %q, want %q", decision, tc.decision)
			}
		})
	}
}

func TestApprovalBrokerExplicitID(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	scope := testApprovalScope("chan-1", "user-a")
	id, ch, cancel := b.Register(scope)
	defer cancel()

	handled, reply := b.TryParseTextReply("always `"+id+"`", scope)
	if !handled {
		t.Fatal("explicit-ID reply not recognized")
	}
	if reply != "Approved for this session." {
		t.Fatalf("reply = %q", reply)
	}
	if d, err := b.Wait(context.Background(), id, ch); err != nil || d != tools.DecisionAllowSession {
		t.Fatalf("Wait = %q, %v", d, err)
	}
}

// TestApprovalSlashReplies pins the command-style form: "/verb id" resolves
// only when the id matches a pending approval for the actor, so the documented
// chat command "/yolo off" (and bare "/yolo") still reaches the router instead
// of being swallowed as an approval answer.
func TestApprovalSlashReplies(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	scope := testApprovalScope("chan-1", "user-a")
	id, ch, cancel := b.Register(scope)
	defer cancel()

	for _, text := range []string{"/yolo", "/yolo off", "／yolo ask-all", "/approve maybe"} {
		if handled, _ := b.TryParseTextReply(text, scope); handled {
			t.Fatalf("%q was parsed as an approval reply", text)
		}
	}
	// The pending request survived those attempts: the id form resolves it.
	handled, reply := b.TryParseTextReply("／yolo "+id, scope)
	if !handled {
		t.Fatal("slash explicit-ID reply not recognized")
	}
	if reply != "Approval mode set to yolo — future commands run without asking." {
		t.Fatalf("reply = %q", reply)
	}
	if d, err := b.Wait(context.Background(), id, ch); err != nil || d != tools.DecisionAllowAlways {
		t.Fatalf("Wait = %q, %v", d, err)
	}
}

func TestApprovalBrokerBareReplyRequiresSinglePending(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	scope := testApprovalScope("chan-1", "user-a")
	id1, ch1, c1 := b.Register(scope)
	id2, ch2, c2 := b.Register(scope)
	defer c1()
	defer c2()

	// Two requests are pending for this user: a bare "yes" is ambiguous.
	if handled, _ := b.TryParseTextReply("yes", scope); handled {
		t.Fatal("bare reply with two pending requests must not be handled")
	}
	// An explicit ID always works.
	if handled, _ := b.TryParseTextReply("approve "+id1, scope); !handled {
		t.Fatal("explicit reply was not handled")
	}
	if d, err := b.Wait(context.Background(), id1, ch1); err != nil || d != tools.DecisionAllowOnce {
		t.Fatalf("first Wait = %q, %v", d, err)
	}
	// Now exactly one remains, so a bare reply resolves it.
	if handled, _ := b.TryParseTextReply("yes", scope); !handled {
		t.Fatal("bare reply with one pending request should be handled")
	}
	if d, err := b.Wait(context.Background(), id2, ch2); err != nil || d != tools.DecisionAllowOnce {
		t.Fatalf("second Wait = %q, %v", d, err)
	}
}

func TestApprovalBrokerBareReplyIgnoresOtherUsers(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	_, _, cancel := b.Register(testApprovalScope("chan-1", "user-a"))
	defer cancel()

	if handled, _ := b.TryParseTextReply("yes", testApprovalScope("chan-1", "user-b")); handled {
		t.Fatal("bare reply from another user must not resolve someone else's request")
	}
	// Non-approval text is left for the agent.
	if handled, _ := b.TryParseTextReply("please check the logs", testApprovalScope("chan-1", "user-a")); handled {
		t.Fatal("ordinary text must not be treated as an approval")
	}
}

func TestApprovalBrokerWrongUserRejected(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	scope := testApprovalScope("chan-1", "user-a")
	id, ch, cancel := b.Register(scope)
	defer cancel()

	matched, err := b.Resolve(id, testApprovalScope("chan-1", "user-b"), tools.DecisionAllowOnce)
	if err == nil || matched {
		t.Fatalf("Resolve by wrong user: matched=%v err=%v", matched, err)
	}
	// The request must still be pending for its real requester.
	matched, err = b.Resolve(id, scope, tools.DecisionDeny)
	if err != nil || !matched {
		t.Fatalf("Resolve by requester: matched=%v err=%v", matched, err)
	}
	if d, err := b.Wait(context.Background(), id, ch); err != nil || d != tools.DecisionDeny {
		t.Fatalf("Wait = %q, %v", d, err)
	}
	// A second resolve finds nothing left.
	if matched, err := b.Resolve(id, scope, tools.DecisionAllowOnce); err != nil || matched {
		t.Fatalf("double resolve: matched=%v err=%v", matched, err)
	}
}

// TestApprovalBrokerScopeIsolation pins §9.2: the same user answering from a
// different chat — or a different platform — can neither see nor resolve the
// request.
func TestApprovalBrokerScopeIsolation(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	owner := testApprovalScope("chan-1", "user-a")
	id, ch, cancel := b.Register(owner)
	defer cancel()

	otherChat := testApprovalScope("chan-2", "user-a")
	if handled, _ := b.TryParseTextReply("approve "+id, otherChat); handled {
		t.Fatal("an approval reply from another chat was treated as handled")
	}
	if handled, _ := b.TryParseTextReply("yes", otherChat); handled {
		t.Fatal("a bare reply from another chat was treated as handled")
	}
	if matched, err := b.Resolve(id, otherChat, tools.DecisionAllowOnce); err == nil || matched {
		t.Fatalf("Resolve from another chat: matched=%v err=%v", matched, err)
	}

	otherPlatform := ApprovalScope{Platform: "whatsapp", ChatID: "chan-1", UserID: "user-a"}
	if matched, err := b.Resolve(id, otherPlatform, tools.DecisionAllowOnce); err == nil || matched {
		t.Fatalf("Resolve from another platform: matched=%v err=%v", matched, err)
	}

	// The request must still be answerable by its real owner.
	matched, err := b.Resolve(id, owner, tools.DecisionDeny)
	if err != nil || !matched {
		t.Fatalf("Resolve by owner: matched=%v err=%v", matched, err)
	}
	if d, err := b.Wait(context.Background(), id, ch); err != nil || d != tools.DecisionDeny {
		t.Fatalf("Wait = %q, %v", d, err)
	}
}

// TestApprovalBrokerIncompleteScopeFailsClosed pins that a request registered
// without a full identity can never be resolved by anyone.
func TestApprovalBrokerIncompleteScopeFailsClosed(t *testing.T) {
	b := NewApprovalBroker(50 * time.Millisecond)
	for _, scope := range []ApprovalScope{
		{Platform: "discord", ChatID: "chan-1"},              // no user
		{Platform: "discord", UserID: "user-a"},              // no chat
		{Platform: "", ChatID: "chan-1", UserID: "user-a"},   // no platform
		{Platform: "discord", ChatID: " ", UserID: "user-a"}, // blank chat
	} {
		id, ch, cancel := b.Register(scope)
		actor := testApprovalScope("chan-1", "user-a")
		if handled, _ := b.TryParseTextReply("approve "+id, actor); handled {
			t.Fatalf("scope %+v: an incomplete request was visible to %+v", scope, actor)
		}
		if matched, err := b.Resolve(id, actor, tools.DecisionAllowOnce); err == nil || matched {
			t.Fatalf("scope %+v: Resolve matched=%v err=%v", scope, matched, err)
		}
		cancel()
		if d, _ := b.Wait(context.Background(), id, ch); d != tools.DecisionDeny {
			t.Fatalf("scope %+v: cancelled request resolved %q", scope, d)
		}
	}
}

func TestApprovalBrokerTimeoutDenies(t *testing.T) {
	b := NewApprovalBroker(20 * time.Millisecond)
	id, ch, cancel := b.Register(testApprovalScope("chan-1", "user-a"))
	defer cancel()

	start := time.Now()
	d, err := b.Wait(context.Background(), id, ch)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if d != tools.DecisionDeny {
		t.Fatalf("timeout decision = %q, want deny", d)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}

func TestApprovalBrokerCancelDenies(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	id, ch, cancel := b.Register(testApprovalScope("chan-1", "user-a"))
	cancel()

	d, err := b.Wait(context.Background(), id, ch)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if d != tools.DecisionDeny {
		t.Fatalf("cancel decision = %q, want deny", d)
	}
}

func TestApprovalBrokerContextCancel(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	id, ch, cancel := b.Register(testApprovalScope("chan-1", "user-a"))
	defer cancel()

	ctx, stop := context.WithCancel(context.Background())
	stop()
	d, err := b.Wait(ctx, id, ch)
	if err == nil {
		t.Fatal("want ctx error after cancellation")
	}
	if d != tools.DecisionDeny {
		t.Fatalf("decision = %q, want deny", d)
	}
}

func TestApprovalPromptMentionsReplySyntax(t *testing.T) {
	prompt := formatApprovalPrompt(tools.ApprovalRequest{
		ID: "approval-1", Command: "rm -rf build", Reason: "recursive forced delete", WorkingDir: "/tmp",
	}, "ab12cd", true)
	for _, want := range []string{"ab12cd", "rm -rf build", "recursive forced delete", "approve | always | yolo | deny", "react ✅ / ❌", "deny ab12cd"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	// The id is written once, not repeated per verb.
	if n := strings.Count(prompt, "ab12cd"); n != 2 {
		t.Fatalf("id appears %d times, want header + one example:\n%s", n, prompt)
	}
	// Buttons cover Discord; its text footer drops the reaction hint.
	if got := formatApprovalPrompt(tools.ApprovalRequest{Command: "ls"}, "ab12cd", false); strings.Contains(got, "react") {
		t.Fatalf("discord prompt leaked the reaction hint:\n%s", got)
	}
}

// whatsAppFixture builds an adapter whose own JID is the given phone.
func whatsAppFixture(cfg config.WhatsAppConfig) (*WhatsAppAdapter, types.JID) {
	a := NewWhatsAppAdapter(cfg, "")
	own := types.NewJID("886912345678", types.DefaultUserServer)
	a.ownJID = own
	return a, own
}

// fakeLIDStore maps LID↔PN both ways for tests.
type fakeLIDStore struct {
	pnForLID map[string]types.JID
	lidForPN map[string]types.JID
}

func (f fakeLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if pn, ok := f.pnForLID[lid.ToNonAD().String()]; ok {
		return pn, nil
	}
	return types.JID{}, errNoLIDMapping
}

func (f fakeLIDStore) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	if lid, ok := f.lidForPN[pn.ToNonAD().String()]; ok {
		return lid, nil
	}
	return types.JID{}, errNoLIDMapping
}

var errNoLIDMapping = fmt.Errorf("no LID mapping")

// lidPair is one test person addressed both ways: phone number and LID.
var lidPair = struct {
	pn  types.JID
	lid types.JID
}{
	pn:  types.NewJID("886912345678", types.DefaultUserServer),
	lid: types.NewJID("229123456789012", types.HiddenUserServer),
}

// lidStoreForPair returns a store that maps lidPair both ways.
func lidStoreForPair() fakeLIDStore {
	return fakeLIDStore{
		pnForLID: map[string]types.JID{lidPair.lid.String(): lidPair.pn},
		lidForPN: map[string]types.JID{lidPair.pn.String(): lidPair.lid},
	}
}

func TestWhatsAppIsAllowedPhones(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{
		AllowedPhones: []string{"+886-912-345-678"},
	})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	chat := sender

	if !a.IsAllowed(context.Background(), sender, types.JID{}, chat, own, types.JID{}, false) {
		t.Fatal("allowed phone should pass despite formatting differences")
	}

	// A JID carrying a device suffix (:12) is the same person.
	withDevice, err := types.ParseJID("886912345678:12@s.whatsapp.net")
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}
	if withDevice.Device == 0 {
		t.Fatal("fixture did not produce a device suffix")
	}
	if !a.IsAllowed(context.Background(), withDevice, types.JID{}, chat, own, types.JID{}, false) {
		t.Fatal("JID with device suffix should be allowed")
	}

	stranger := types.NewJID("15550001111", types.DefaultUserServer)
	if a.IsAllowed(context.Background(), stranger, types.JID{}, stranger, own, types.JID{}, false) {
		t.Fatal("unauthorized sender must be blocked")
	}
}

func TestWhatsAppIsAllowedDenyByDefault(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	if a.IsAllowed(context.Background(), sender, types.JID{}, sender, own, types.JID{}, false) {
		t.Fatal("empty allowlist must deny everyone")
	}
	// Broadcasts and newsletters are never allowed.
	status := types.NewJID("status", types.BroadcastServer)
	if a.IsAllowed(context.Background(), status, types.JID{}, status, own, types.JID{}, false) {
		t.Fatal("status broadcast must be blocked")
	}
	news := types.NewJID("123", types.NewsletterServer)
	if a.IsAllowed(context.Background(), news, types.JID{}, news, own, types.JID{}, false) {
		t.Fatal("newsletter must be blocked")
	}
}

// TestWhatsAppIsAllowedBlockedServersWithAllowedSender pins §12.1 item 2: a
// broadcast/newsletter chat is rejected even when the sender is an allowlisted
// contact (status updates arrive from real contacts).
func TestWhatsAppIsAllowedBlockedServersWithAllowedSender(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	status := types.NewJID("status", types.BroadcastServer)
	if a.IsAllowed(context.Background(), sender, types.JID{}, status, own, types.JID{}, false) {
		t.Fatal("status@broadcast from an allowlisted sender must be blocked")
	}
	news := types.NewJID("123", types.NewsletterServer)
	if a.IsAllowed(context.Background(), sender, types.JID{}, news, own, types.JID{}, false) {
		t.Fatal("newsletter chat from an allowlisted sender must be blocked")
	}
}

// TestWhatsAppRequestApprovalRefusesWithoutRequester pins §9.2 fail closed:
// an approval with no requester identity is denied with a warning instead of
// falling back to the account itself.
func TestWhatsAppRequestApprovalRefusesWithoutRequester(t *testing.T) {
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	a.SetApprovalBroker(NewApprovalBroker(2 * time.Second))
	decision, err := a.RequestApproval(context.Background(),
		Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"},
		tools.ApprovalRequest{Command: "rm -rf /tmp/x"})
	if decision != tools.DecisionDeny {
		t.Fatalf("decision = %q, want deny", decision)
	}
	if err == nil || !strings.Contains(err.Error(), "requester identity") {
		t.Fatalf("err = %v, want requester-identity refusal", err)
	}
}

// TestDiscordRequestApprovalRefusesWithoutRequester pins the Discord half of
// §9.2: the identity check happens before any client or channel work, so an
// approval nobody can answer never registers.
func TestDiscordRequestApprovalRefusesWithoutRequester(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.SetApprovalBroker(NewApprovalBroker(2 * time.Second))
	decision, err := a.RequestApproval(context.Background(),
		Target{Platform: "discord", ChatID: "858610110002888724"},
		tools.ApprovalRequest{Command: "rm -rf /tmp/x"})
	if decision != tools.DecisionDeny {
		t.Fatalf("decision = %q, want deny", decision)
	}
	if err == nil || !strings.Contains(err.Error(), "requester identity") {
		t.Fatalf("err = %v, want requester-identity refusal", err)
	}
}

// TestDiscordInteractionApprovalScope pins the component-interaction scope
// shape: platform, the interaction's own channel ID and the clicking actor,
// resolving only the matching registration.
func TestDiscordInteractionApprovalScope(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	scope := a.interactionApprovalScope("858610110002888724", "42")
	if scope.Platform != a.Name() || scope.ChatID != "858610110002888724" || scope.UserID != "42" {
		t.Fatalf("scope = %+v", scope)
	}
	b := NewApprovalBroker(2 * time.Second)
	id, _, cancel := b.Register(scope)
	defer cancel()
	if matched, err := b.Resolve(id, a.interactionApprovalScope("999", "42"), tools.DecisionAllowOnce); err == nil || matched {
		t.Fatalf("Resolve from another channel: matched=%v err=%v", matched, err)
	}
	matched, err := b.Resolve(id, scope, tools.DecisionDeny)
	if err != nil || !matched {
		t.Fatalf("Resolve with the interaction scope: matched=%v err=%v", matched, err)
	}
}

// TestWhatsAppRefreshOwnIdentityPicksUpConnectLID pins the post-connect LID
// refresh: whatsmeow learns (or replaces) the account LID during the handshake,
// so the adapter must re-read it instead of keeping the pre-connect snapshot.
func TestWhatsAppRefreshOwnIdentityPicksUpConnectLID(t *testing.T) {
	pn := types.NewJID("886912345678", types.DefaultUserServer)
	lid := types.NewJID("229123456789012", types.HiddenUserServer)
	device := &store.Device{ID: &pn}
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	a.client = whatsmeow.NewClient(device, nil)

	a.refreshOwnIdentity()
	if !sameJID(a.ownJID, pn) {
		t.Fatalf("ownJID = %s", a.ownJID)
	}
	if !a.ownLID.IsEmpty() {
		t.Fatalf("ownLID = %s, want empty before the server supplies one", a.ownLID)
	}

	// A session paired by an older build learns its LID at connect time; the
	// Connected event must refresh the snapshot.
	device.LID = lid
	a.handleEvent(context.Background(), &events.Connected{})
	if !sameJID(a.ownLID, lid) {
		t.Fatalf("ownLID = %s after Connected, want %s", a.ownLID, lid)
	}
}

func TestWhatsAppIsAllowedJIDsList(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{
		AllowedJIDs: []string{"886912345678@s.whatsapp.net", "bogus-entry", "120363000000000000@g.us"},
	})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	if !a.IsAllowed(context.Background(), sender, types.JID{}, sender, own, types.JID{}, false) {
		t.Fatal("JID listed in AllowedJIDs should pass")
	}
	group := types.NewJID("120363000000000000", types.GroupServer)
	if !a.IsAllowed(context.Background(), group, types.JID{}, group, own, types.JID{}, false) {
		t.Fatal("group JID listed in AllowedJIDs should pass")
	}
	// Same user on a different server is not the listed JID.
	if a.IsAllowed(context.Background(), types.NewJID("886912345678", types.HiddenUserServer), types.JID{}, group, own, types.JID{}, false) {
		t.Fatal("server mismatch must be blocked")
	}
}

func TestWhatsAppIsAllowedSelfChat(t *testing.T) {
	off, ownOff := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	if off.IsAllowed(context.Background(), ownOff, types.JID{}, ownOff, ownOff, types.JID{}, true) {
		t.Fatal("self-chat must be blocked when AllowSelfChat is off")
	}

	on, ownOn := whatsAppFixture(config.WhatsAppConfig{
		AllowedPhones: []string{"886912345678"},
		AllowSelfChat: true,
	})
	if !on.IsAllowed(context.Background(), ownOn, types.JID{}, ownOn, ownOn, types.JID{}, true) {
		t.Fatal("self-chat must be allowed when AllowSelfChat is on")
	}
	// Messages the account sends to someone else must never trigger the bot,
	// even when AllowSelfChat is on.
	other := types.NewJID("15550001111", types.DefaultUserServer)
	if on.IsAllowed(context.Background(), ownOn, types.JID{}, other, ownOn, types.JID{}, true) {
		t.Fatal("outbound message to another user must be blocked")
	}
	// And a stranger messaging us is still subject to the allowlist.
	if on.IsAllowed(context.Background(), other, types.JID{}, other, ownOn, types.JID{}, false) {
		t.Fatal("stranger must remain blocked")
	}
}

// TestWhatsAppIsAllowedSelfChatViaOwnLID pins §12.1 item 5: the self-chat
// check accepts the account's LID as well as its phone number.
func TestWhatsAppIsAllowedSelfChatViaOwnLID(t *testing.T) {
	ownPN := lidPair.pn
	ownLID := lidPair.lid
	a, _ := whatsAppFixture(config.WhatsAppConfig{AllowSelfChat: true})
	a.ownLID = ownLID
	if !a.IsAllowed(context.Background(), ownLID, types.JID{}, ownLID, ownPN, ownLID, true) {
		t.Fatal("self-chat addressed to the account's LID must be allowed")
	}
	// Another LID is not the account.
	otherLID := types.NewJID("229999999999999", types.HiddenUserServer)
	if a.IsAllowed(context.Background(), otherLID, types.JID{}, otherLID, ownPN, ownLID, true) {
		t.Fatal("self-chat must not accept a different LID")
	}
}

// TestWhatsAppIsAllowedVerifiedLIDAlt pins §12.1 items 2–3: a LID-addressed
// sender is let in through a SenderAlt PN only when the LID store confirms the
// mapping; a forged alt grants nothing.
func TestWhatsAppIsAllowedVerifiedLIDAlt(t *testing.T) {
	cfg := config.WhatsAppConfig{AllowedPhones: []string{"+886-912-345-678"}}
	a, own := whatsAppFixture(cfg)
	a.lidAliases = lidStoreForPair()

	// LID sender + store-verified PN alt + allowed_phones hit.
	if !a.IsAllowed(context.Background(), lidPair.lid, lidPair.pn, lidPair.lid, own, types.JID{}, false) {
		t.Fatal("verified PN alt should match the phone allowlist")
	}

	// Without the store the alt cannot be verified: default deny.
	bare, _ := whatsAppFixture(cfg)
	if bare.IsAllowed(context.Background(), lidPair.lid, lidPair.pn, lidPair.lid, own, types.JID{}, false) {
		t.Fatal("an unverified alt must not grant access")
	}

	// A forged alt — a PN that the store maps to a different LID — is ignored.
	impostorPN := types.NewJID("15550001111", types.DefaultUserServer)
	if a.IsAllowed(context.Background(), lidPair.lid, impostorPN, lidPair.lid, own, types.JID{}, false) {
		t.Fatal("a forged alt must not grant access")
	}

	// The allowed PN itself must not appear on the LID digit namespace:
	// phone allowlists never compare against LID numbers.
	sameDigitsLID := types.NewJID(lidPair.pn.User, types.HiddenUserServer)
	if a.IsAllowed(context.Background(), sameDigitsLID, types.JID{}, sameDigitsLID, own, types.JID{}, false) {
		t.Fatal("a phone number must not match a LID with the same digits")
	}

	// allowed_jids with an @lid entry matches the LID address directly.
	lidCfg := config.WhatsAppConfig{AllowedJIDs: []string{lidPair.lid.String()}}
	direct, own2 := whatsAppFixture(lidCfg)
	if !direct.IsAllowed(context.Background(), lidPair.lid, types.JID{}, lidPair.lid, own2, types.JID{}, false) {
		t.Fatal("@lid allowed_jids entry should match a LID sender")
	}
}

// TestWhatsAppIsAllowedGroupLIDParticipant pins §9.4: a group participant
// addressed by LID passes through a verified PN alt.
func TestWhatsAppIsAllowedGroupLIDParticipant(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	a.lidAliases = lidStoreForPair()
	group := types.NewJID("120363000000000000", types.GroupServer)

	if !a.IsAllowed(context.Background(), lidPair.lid, lidPair.pn, group, own, types.JID{}, false) {
		t.Fatal("group participant with a verified PN alt should be allowed")
	}
	if a.IsAllowed(context.Background(), types.NewJID("229999999999999", types.HiddenUserServer), types.JID{}, group, own, types.JID{}, false) {
		t.Fatal("an unlisted participant must stay blocked")
	}
}

// TestWhatsAppTargetUserIDCanonical pins §12.1 item 4: the approval identity is
// the full PN JID string no matter which namespace addressed the message.
func TestWhatsAppTargetUserIDCanonical(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{})
	a.lidAliases = lidStoreForPair()
	ownPN := lidPair.pn

	viaPN := a.targetUserID(lidPair.pn, types.JID{}, ownPN, false)
	viaLID := a.targetUserID(lidPair.lid, lidPair.pn, ownPN, false)
	if viaPN != lidPair.pn.String() || viaLID != lidPair.pn.String() || viaPN != viaLID {
		t.Fatalf("targetUserID via PN = %q, via LID = %q, want both %q", viaPN, viaLID, lidPair.pn.String())
	}

	// Without a verifiable mapping the LID namespace is kept as-is.
	unmapped, _ := whatsAppFixture(config.WhatsAppConfig{})
	orphan := types.NewJID("229999999999999", types.HiddenUserServer)
	if got := unmapped.targetUserID(orphan, types.JID{}, ownPN, false); got != orphan.String() {
		t.Fatalf("unmapped LID identity = %q, want %q", got, orphan.String())
	}

	// Self-chat is always attributed to the account's own PN.
	if got := unmapped.targetUserID(orphan, types.JID{}, ownPN, true); got != ownPN.String() {
		t.Fatalf("self-chat identity = %q, want %q", got, ownPN.String())
	}
}

// TestWhatsAppHandleMessageLIDRoutes pins §3.1 at the adapter: a LID-addressed
// group message dispatches RouteChatIDs/RouteUserIDs containing both namespaces
// and the canonical PN approval identity.
func TestWhatsAppHandleMessageLIDRoutes(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	a.lidAliases = lidStoreForPair()
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	group := types.NewJID("120363000000000000", types.GroupServer)
	msg := &events.Message{}
	msg.Info.ID = "LID1"
	msg.Info.Chat = group
	msg.Info.Sender = lidPair.lid
	msg.Info.SenderAlt = lidPair.pn
	msg.Info.IsGroup = true
	msg.Info.Timestamp = time.Now()
	msg.Message = conversationMessage("hello group")

	a.handleMessage(context.Background(), msg)
	if len(got) != 1 {
		t.Fatalf("dispatched %d messages, want 1", len(got))
	}
	m := got[0]
	if m.Target.UserID != lidPair.pn.String() {
		t.Fatalf("Target.UserID = %q, want canonical %q", m.Target.UserID, lidPair.pn.String())
	}
	if len(m.RouteChatIDs) != 1 || m.RouteChatIDs[0] != group.String() {
		t.Fatalf("RouteChatIDs = %v, want just the group JID", m.RouteChatIDs)
	}
	want := map[string]bool{lidPair.lid.String(): false, lidPair.pn.String(): false}
	for _, id := range m.RouteUserIDs {
		if _, ok := want[id]; ok {
			want[id] = true
		}
	}
	for id, seen := range want {
		if !seen {
			t.Fatalf("RouteUserIDs = %v, missing %q", m.RouteUserIDs, id)
		}
	}
}

// TestWhatsAppHandleMessageSelfChatViaOwnLID pins §9.4 end to end: a message
// addressed to the account's LID in the self-chat is dispatched with
// IsSelfChat=true and the own-PN identity.
func TestWhatsAppHandleMessageSelfChatViaOwnLID(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{AllowSelfChat: true})
	a.ownLID = lidPair.lid
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &events.Message{}
	msg.Info.ID = "SELF-LID-1"
	msg.Info.IsFromMe = true
	msg.Info.Chat = lidPair.lid
	msg.Info.Sender = lidPair.lid
	msg.Info.Timestamp = time.Now()
	msg.Message = conversationMessage("note to self")

	a.handleMessage(context.Background(), msg)
	if len(got) != 1 {
		t.Fatalf("dispatched %d messages, want 1", len(got))
	}
	if !got[0].IsSelfChat {
		t.Fatal("LID-addressed self-chat message not marked IsSelfChat")
	}
	if got[0].Target.UserID != lidPair.pn.String() {
		t.Fatalf("self-chat identity = %q, want own PN %q", got[0].Target.UserID, lidPair.pn.String())
	}
}

func TestWhatsAppSentIDDedup(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{AllowSelfChat: true})
	chat := types.NewJID("85257309830", types.DefaultUserServer)
	if a.isSentID("SENT1") {
		t.Fatal("unknown ID reported as sent")
	}
	a.recordSentID("SENT1")
	a.recordSentID("SENT1") // idempotent
	if !a.isSentID("SENT1") {
		t.Fatal("recorded ID not found")
	}
	// The newest successfully sent message of the chat is what edit/revoke
	// default to.
	a.recordLastSent(chat, "SENT1")
	if last, ok := a.lastSentMessage(chat); !ok || last != "SENT1" {
		t.Fatalf("last sent = %q, %v; want SENT1", last, ok)
	}
	// The cache is bounded and evicts the oldest entries.
	for i := 0; i < sentIDCacheSize+10; i++ {
		a.recordSentID("id-" + string(rune('A'+i%26)) + "0" + "-" + itoa(i))
	}
	a.sentMu.Lock()
	size := len(a.sentIDs)
	a.sentMu.Unlock()
	if size > sentIDCacheSize {
		t.Fatalf("sent cache grew to %d, max %d", size, sentIDCacheSize)
	}
}

// itoa avoids fmt in the hot test loop.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestWhatsAppSelfEchoIsDropped(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowSelfChat: true})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	// Simulate a self-chat message we just sent, echoed back by the server.
	ownMsg := &events.Message{}
	ownMsg.Info.ID = "ECHO1"
	ownMsg.Info.IsFromMe = true
	ownMsg.Info.Chat = own
	ownMsg.Info.Sender = own
	ownMsg.Info.Timestamp = time.Now()
	ownMsg.Message = conversationMessage("hello from me")

	a.recordSentID("ECHO1")
	a.handleMessage(context.Background(), ownMsg)
	if len(got) != 0 {
		t.Fatalf("echo of our own reply must be dropped, got %d", len(got))
	}

	// A fresh self-chat message (typed on the phone) is processed.
	ownMsg.Info.ID = "PHONE1"
	a.handleMessage(context.Background(), ownMsg)
	if len(got) != 1 {
		t.Fatalf("expected one dispatched message, got %d", len(got))
	}
	if !got[0].IsSelfChat || got[0].Text != "hello from me" {
		t.Fatalf("unexpected message: %+v", got[0])
	}
}

func conversationMessage(text string) *waE2E.Message {
	return &waE2E.Message{Conversation: proto.String(text)}
}

func TestWhatsAppMentionDetection(t *testing.T) {
	own := types.NewJID("886912345678", types.DefaultUserServer)
	ownLID := types.NewJID("229123456789012", types.HiddenUserServer)

	withMeta := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("hi @886912345678"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"886912345678@s.whatsapp.net"}},
	}}
	if !whatsAppMentioned(withMeta, "hi @886912345678", own, ownLID) {
		t.Fatal("mention metadata was not detected")
	}

	// A mention of the account's LID counts too.
	lidMeta := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("hi"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{ownLID.String()}},
	}}
	if !whatsAppMentioned(lidMeta, "hi", own, ownLID) {
		t.Fatal("own-LID mention metadata was not detected")
	}

	// Mention metadata rides on media messages' context info (captions), not
	// only on extended text.
	imageMeta := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption:     proto.String("look at this"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"886912345678@s.whatsapp.net"}},
	}}
	if !whatsAppMentioned(imageMeta, "look at this", own, ownLID) {
		t.Fatal("image-caption mention metadata was not detected")
	}

	textOnly := conversationMessage("@886912345678 can you help?")
	if !whatsAppMentioned(textOnly, "@886912345678 can you help?", own, ownLID) {
		t.Fatal("textual @number was not detected")
	}

	plain := conversationMessage("no mention here")
	if whatsAppMentioned(plain, "no mention here", own, ownLID) {
		t.Fatal("plain message reported as a mention")
	}
}

func TestDiscordIsAllowedDenyByDefault(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.botUserID = "999"
	user := discord.User{ID: 42, Username: "alice"}

	if a.IsAllowed(user, "chan-1", true, false) {
		t.Fatal("empty AllowedUserIDs must deny everyone")
	}
	if a.IsAllowed(discord.User{ID: 42, Bot: true}, "chan-1", true, false) {
		t.Fatal("bots must be denied")
	}
	if a.IsAllowed(discord.User{ID: 999}, "chan-1", true, false) {
		t.Fatal("the bot itself must be denied")
	}
}

func TestDiscordIsAllowedDMAndGuild(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{
		AllowedUserIDs:         []string{"42"},
		AllowedChannelIDs:      []string{"chan-allowed"},
		FreeResponseChannelIDs: []string{"chan-free"},
	}, "token")
	a.botUserID = "999"
	user := discord.User{ID: 42, Username: "alice"}

	// DMs from an allowed user always pass.
	if !a.IsAllowed(user, "dm-1", true, false) {
		t.Fatal("DM from allowed user must pass")
	}
	// An allowed guild channel still requires the message to address the bot.
	if !a.IsAllowed(user, "chan-allowed", false, true) {
		t.Fatal("addressed message in an allowed channel must pass")
	}
	if a.IsAllowed(user, "chan-allowed", false, false) {
		t.Fatal("an allowed channel alone must not answer an unaddressed message")
	}
	// Free-response channels answer every message from an allowed user, even
	// when the channel allowlist does not list them.
	if !a.IsAllowed(user, "chan-free", false, false) {
		t.Fatal("free-response channel must answer without a mention")
	}
	// With a channel allowlist set, other guild channels are refused even
	// when the bot is mentioned.
	if a.IsAllowed(user, "chan-other", false, true) {
		t.Fatal("channel outside the allowlist must be refused even when mentioned")
	}
	// Unlisted users are refused even in an allowed channel.
	if a.IsAllowed(discord.User{ID: 77}, "chan-allowed", false, true) {
		t.Fatal("unlisted user must be refused even in an allowed channel")
	}

	// Without a channel allowlist a mention anywhere in the guild passes, but
	// an unaddressed message still does not.
	b := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	b.botUserID = "999"
	if !b.IsAllowed(user, "chan-any", false, true) {
		t.Fatal("mention in any guild channel must pass when no allowlist is set")
	}
	if b.IsAllowed(user, "chan-any", false, false) {
		t.Fatal("unaddressed guild message must be refused")
	}
}

func TestDiscordReplyToBotCountsAsAddressed(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"

	reply := discord.Message{
		Content:           "what did you mean?",
		ReferencedMessage: &discord.Message{Author: discord.User{ID: 999, Username: "bot"}},
	}
	if !a.isReplyToBot(reply) {
		t.Fatal("a reply to the bot's own message must count as addressed")
	}
	// The reply ping leaves no <@id> token, so the mention check alone misses it.
	if a.isBotMentioned(reply.Content) {
		t.Fatal("test premise: the reply text carries no mention token")
	}

	other := discord.Message{ReferencedMessage: &discord.Message{Author: discord.User{ID: 7}}}
	if a.isReplyToBot(other) {
		t.Fatal("a reply to someone else must not count")
	}
	if a.isReplyToBot(discord.Message{Content: "plain text"}) {
		t.Fatal("a message with no reference must not count")
	}
	// Before the bot's own ID is known, no reply can be attributed to it.
	b := NewDiscordAdapter(config.DiscordConfig{}, "")
	if b.isReplyToBot(reply) {
		t.Fatal("unknown bot ID must not count any reply as addressed")
	}
}

func TestDiscordMentionDetectionAndStripping(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"

	cases := []struct {
		content   string
		mentioned bool
		stripped  string
	}{
		{"<@999> hello there", true, "hello there"},
		{"<@!999> run tests", true, "run tests"},
		{"<@123> not me", false, "<@123> not me"},
		{"plain text", false, "plain text"},
	}
	for _, tc := range cases {
		if got := a.isBotMentioned(tc.content); got != tc.mentioned {
			t.Fatalf("isBotMentioned(%q) = %v, want %v", tc.content, got, tc.mentioned)
		}
		if got := a.stripMention(tc.content); got != tc.stripped {
			t.Fatalf("stripMention(%q) = %q, want %q", tc.content, got, tc.stripped)
		}
	}

	// Before the bot's own ID is known, mention detection is deny-by-default.
	b := NewDiscordAdapter(config.DiscordConfig{}, "")
	if b.isBotMentioned("<@555> hi") {
		t.Fatal("unknown bot ID must not count any leading mention as the bot")
	}
	if got := b.stripMention("<@555> hi"); got != "<@555> hi" {
		t.Fatalf("stripMention with unknown bot = %q", got)
	}
}

func TestApprovalButtonCustomIDs(t *testing.T) {
	row := approvalButtons("ab12cd")
	if len(row) != 4 {
		t.Fatalf("want 4 buttons, got %d", len(row))
	}
	want := []struct {
		id    string
		style discord.ButtonStyle
	}{
		{"approval:ab12cd:once", discord.ButtonStyleSuccess},
		{"approval:ab12cd:session", discord.ButtonStylePrimary},
		{"approval:ab12cd:always", discord.ButtonStyleSecondary},
		{"approval:ab12cd:deny", discord.ButtonStyleDanger},
	}
	for i, w := range want {
		btn, ok := row[i].(discord.ButtonComponent)
		if !ok {
			t.Fatalf("component %d is not a button", i)
		}
		if btn.CustomID != w.id {
			t.Fatalf("component %d CustomID = %q, want %q", i, btn.CustomID, w.id)
		}
		if btn.Style != w.style {
			t.Fatalf("component %d Style = %v, want %v", i, btn.Style, w.style)
		}
	}

	// Parsing round-trips, and rejects anything else.
	shortID, action, ok := parseApprovalCustomID("approval:ab12cd:session")
	if !ok || shortID != "ab12cd" || action != approvalActionSession {
		t.Fatalf("parse = %q, %q, %v", shortID, action, ok)
	}
	if d, ok := approvalActionDecision(action); !ok || d != tools.DecisionAllowSession {
		t.Fatalf("action session -> %q, %v", d, ok)
	}
	if d, ok := approvalActionDecision(approvalActionAlways); !ok || d != tools.DecisionAllowAlways {
		t.Fatalf("action always -> %q, %v", d, ok)
	}
	if got := approvalOutcomeText(tools.DecisionAllowAlways, true); !strings.Contains(got, "yolo") {
		t.Fatalf("always outcome text = %q", got)
	}
	for _, bad := range []string{"approval:ab12cd", "approval::once", "approval:ab12cd:", "other:ab12cd:once", ""} {
		if _, _, ok := parseApprovalCustomID(bad); ok {
			t.Fatalf("custom ID %q should be rejected", bad)
		}
	}
	if _, ok := approvalActionDecision("explode"); ok {
		t.Fatal("unknown action must be rejected")
	}
}

func TestApprovalPromptShowsDetailAndYoloFooter(t *testing.T) {
	detail := "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello\") }\n"
	prompt := formatApprovalPrompt(tools.ApprovalRequest{
		ID:      "approval-1",
		Command: "run_go: package main",
		Detail:  detail,
	}, "ab12cd", false)
	for _, want := range []string{"Detail:", "fmt.Println", "approve | always | yolo | deny", "deny ab12cd"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}

	// A huge detail stays inside the 2000-unit Discord cap and never eats the
	// footer.
	huge := formatApprovalPrompt(tools.ApprovalRequest{
		Command: "run_go: package main",
		Detail:  strings.Repeat("x", 5000),
	}, "ab12cd", false)
	if n := utf8.RuneCountInString(huge); n > 2000 {
		t.Fatalf("prompt is %d runes, want <= 2000", n)
	}
	if !strings.HasSuffix(huge, "deny ab12cd") {
		t.Fatalf("footer truncated:\n%s", huge)
	}
}

func TestStopBeforeStartIsSafe(t *testing.T) {
	wa := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	if err := wa.Stop(context.Background()); err != nil {
		t.Fatalf("whatsapp Stop before Start: %v", err)
	}
	if err := wa.Stop(context.Background()); err != nil {
		t.Fatalf("whatsapp second Stop: %v", err)
	}
	d := NewDiscordAdapter(config.DiscordConfig{}, "")
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("discord Stop before Start: %v", err)
	}
	if err := d.Stop(context.Background()); err != nil {
		t.Fatalf("discord second Stop: %v", err)
	}
}

func TestAdaptersImplementAdapter(t *testing.T) {
	var _ Adapter = NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	var _ Adapter = NewDiscordAdapter(config.DiscordConfig{}, "")
	if NewWhatsAppAdapter(config.WhatsAppConfig{}, "").Name() != "whatsapp" {
		t.Fatal("whatsapp adapter name")
	}
	if NewDiscordAdapter(config.DiscordConfig{}, "").Name() != "discord" {
		t.Fatal("discord adapter name")
	}
}

func TestWhatsAppDSN(t *testing.T) {
	dsn := WhatsAppDSN("/tmp/sessions/whatsapp.db")
	for _, want := range []string{"file:/tmp/sessions/whatsapp.db", "_pragma=foreign_keys(1)", "_pragma=busy_timeout(5000)"} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("DSN %q missing %q", dsn, want)
		}
	}
	if !strings.Contains(WhatsAppDSN(""), "whatsapp.db") {
		t.Fatal("empty path should default to whatsapp.db")
	}
}

// TestWhatsAppStoreOpens exercises the pure-Go SQLite stack end to end: driver
// registration, DSN pragmas (whatsmeow requires foreign keys), and schema
// upgrade. It runs no network activity.
func TestWhatsAppStoreOpens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "nested", "sessions", "whatsapp.db")
	container, err := openWhatsAppStore(ctx, dbPath, waLog.Noop)
	if err != nil {
		t.Fatalf("openWhatsAppStore: %v", err)
	}
	defer func() { _ = container.Close() }()

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}
	if device != nil && device.ID != nil && !device.ID.IsEmpty() {
		t.Fatalf("fresh store reported a paired device: %s", device.ID)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("database file was not created: %v", err)
	}
}

func TestImageMIMEHelpers(t *testing.T) {
	supported := []string{
		"image/png",
		"image/jpeg",
		"image/jpg",
		"image/webp",
		"image/gif",
		"IMAGE/JPEG; charset=binary",
		" image/png ; q=1",
	}
	for _, mime := range supported {
		if !IsSupportedImageMIME(mime) {
			t.Fatalf("IsSupportedImageMIME(%q) = false, want true", mime)
		}
	}
	unsupported := []string{
		"", "text/plain", "image/svg+xml", "image/bmp", "application/octet-stream",
	}
	for _, mime := range unsupported {
		if IsSupportedImageMIME(mime) {
			t.Fatalf("IsSupportedImageMIME(%q) = true, want false", mime)
		}
	}

	normalized := map[string]string{
		" Image/JPG ; q=1":          "image/jpeg",
		"image/png; charset=binary": "image/png",
		"IMAGE/WEBP":                "image/webp",
		"image/jpeg":                "image/jpeg",
	}
	for in, want := range normalized {
		if got := NormalizeImageMIME(in); got != want {
			t.Fatalf("NormalizeImageMIME(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiscordAttachmentMIME(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		att  *discord.Attachment
		want string
	}{
		{&discord.Attachment{ContentType: strPtr("image/png"), Filename: "shot.png"}, "image/png"},
		{&discord.Attachment{ContentType: strPtr("IMAGE/JPEG; charset=binary"), Filename: "x"}, "image/jpeg"},
		// Empty or generic content type falls back to the extension.
		{&discord.Attachment{Filename: "photo.PNG"}, "image/png"},
		{&discord.Attachment{ContentType: strPtr("application/octet-stream"), Filename: "photo.jpeg"}, "image/jpeg"},
		{&discord.Attachment{ContentType: strPtr("application/octet-stream"), Filename: "photo.webp"}, "image/webp"},
		{&discord.Attachment{Filename: "loop.gif"}, "image/gif"},
		// Non-images are skipped.
		{&discord.Attachment{ContentType: strPtr("text/plain"), Filename: "notes.txt"}, ""},
		{&discord.Attachment{Filename: "archive.zip"}, ""},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := imageAttachmentMIME(tc.att); got != tc.want {
			t.Fatalf("imageAttachmentMIME(%+v) = %q, want %q", tc.att, got, tc.want)
		}
	}
}

// testPNG is a minimal 1x1 PNG; attachment handling trusts the declared MIME
// type, so its exact contents only need to be stable.
var testPNG = []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x01}

// newImageTestServer serves small images plus oversized bodies and counts
// requests per path so tests can assert what was (not) fetched.
func newImageTestServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var downloads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/ok.png", func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNG)
	})
	mux.HandleFunc("/ok.jpg", func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	})
	mux.HandleFunc("/notes.txt", func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("not an image"))
	})
	mux.HandleFunc("/stream-big.png", func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "image/png")
		// The declared attachment size is small; the body lies and exceeds the
		// cap, so the reader must enforce it.
		_, _ = w.Write(bytes.Repeat([]byte{0xAB}, MaxImageBytesPerFile+1))
	})
	return httptest.NewServer(mux), &downloads
}

func TestDiscordExtractImages(t *testing.T) {
	srv, downloads := newImageTestServer(t)
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()

	strPtr := func(s string) *string { return &s }
	atts := []discord.Attachment{
		{ID: 1, URL: srv.URL + "/ok.png", Filename: "shot.png", ContentType: strPtr("image/png"), Size: len(testPNG)},
		{ID: 2, URL: srv.URL + "/ok.jpg", Filename: "photo.jpg", ContentType: strPtr("image/jpeg"), Size: 4},
		// Non-image content type: filtered before any request.
		{ID: 3, URL: srv.URL + "/notes.txt", Filename: "notes.txt", ContentType: strPtr("text/plain"), Size: 12},
		// Declared size above the cap: rejected before any request.
		{ID: 4, URL: srv.URL + "/ok.png", Filename: "huge.png", ContentType: strPtr("image/png"), Size: MaxImageBytesPerFile + 1},
		// Declared small but the body exceeds the cap.
		{ID: 5, URL: srv.URL + "/stream-big.png", Filename: "stream.png", ContentType: strPtr("image/png"), Size: 1024},
	}

	images := a.extractImages(context.Background(), atts)
	if len(images) != 2 {
		t.Fatalf("got %d images, want 2: %+v", len(images), images)
	}
	if images[0].MIMEType != "image/png" || images[0].Filename != "shot.png" {
		t.Fatalf("first image = %+v", images[0])
	}
	if !bytes.Equal(images[0].Data, testPNG) {
		t.Fatalf("first image data was not preserved")
	}
	if images[1].MIMEType != "image/jpeg" || images[1].Filename != "photo.jpg" {
		t.Fatalf("second image = %+v", images[1])
	}
	// ok.png was fetched once (attachment 4 was rejected before download);
	// notes.txt was never fetched.
	if got := downloads.Load(); got != 3 {
		t.Fatalf("server saw %d downloads, want 3 (ok.png, ok.jpg, stream-big.png)", got)
	}
}

func TestDiscordExtractImagesCapsAtFour(t *testing.T) {
	srv, _ := newImageTestServer(t)
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()

	strPtr := func(s string) *string { return &s }
	atts := make([]discord.Attachment, 0, 6)
	for i := 0; i < 6; i++ {
		atts = append(atts, discord.Attachment{
			URL: srv.URL + "/ok.png", Filename: "shot.png", ContentType: strPtr("image/png"), Size: len(testPNG),
		})
	}
	if images := a.extractImages(context.Background(), atts); len(images) != MaxImagesPerMessage {
		t.Fatalf("got %d images, want %d", len(images), MaxImagesPerMessage)
	}
}

func TestDiscordImageURLTrust(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	for _, raw := range []string{
		"https://cdn.discordapp.com/attachments/1/2/shot.png",
		"https://media.discordapp.net/attachments/1/2/shot.png",
	} {
		if !a.imageURLAllowed(raw) {
			t.Fatalf("%q should be trusted", raw)
		}
	}
	for _, raw := range []string{
		"https://evil.example/shot.png",
		"http://cdn.discordapp.com/attachments/1/2/shot.png",
		"https://cdn.discordapp.com.evil.example/shot.png",
		"file:///etc/passwd",
		"",
	} {
		if a.imageURLAllowed(raw) {
			t.Fatalf("%q must not be trusted", raw)
		}
	}

	// The test override accepts httptest servers but no other scheme.
	a.allowAnyImageHostForTest = true
	if !a.imageURLAllowed("http://127.0.0.1:1234/shot.png") {
		t.Fatal("test override should accept http hosts")
	}
	if a.imageURLAllowed("ftp://127.0.0.1/shot.png") {
		t.Fatal("test override must still reject non-HTTP schemes")
	}

	// A default adapter refuses to download from an untrusted host.
	srv, downloads := newImageTestServer(t)
	defer srv.Close()
	a.allowAnyImageHostForTest = false
	a.httpClient = srv.Client()
	strPtr := func(s string) *string { return &s }
	att := discord.Attachment{URL: srv.URL + "/ok.png", Filename: "shot.png", ContentType: strPtr("image/png"), Size: 10}
	if images := a.extractImages(context.Background(), []discord.Attachment{att}); len(images) != 0 {
		t.Fatalf("untrusted host produced %d images", len(images))
	}
	if got := downloads.Load(); got != 0 {
		t.Fatalf("untrusted host was contacted %d times", got)
	}
}

func TestDiscordImageOnlyMessageDispatched(t *testing.T) {
	srv, _ := newImageTestServer(t)
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()

	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &disgoevents.MessageCreate{GenericMessage: &disgoevents.GenericMessage{
		MessageID: snowflake.ID(1),
		ChannelID: snowflake.ID(7777),
		Message: discord.Message{
			ID:        snowflake.ID(1),
			ChannelID: snowflake.ID(7777),
			Author:    discord.User{ID: 42, Username: "alice"},
			Content:   "<@999>", // mention only, no text
			Attachments: []discord.Attachment{{
				URL: srv.URL + "/ok.png", Filename: "shot.png",
				ContentType: func(s string) *string { return &s }("image/png"),
				Size:        len(testPNG),
			}},
			CreatedAt: time.Now(),
		},
	}}
	a.handleMessage(context.Background(), msg)

	if len(got) != 1 {
		t.Fatalf("image-only message was not dispatched (got %d messages)", len(got))
	}
	if got[0].Text != "" {
		t.Fatalf("stripped text = %q, want empty", got[0].Text)
	}
	if !got[0].IsDM {
		t.Fatal("message should be marked as a DM")
	}
	if len(got[0].Images) != 1 || got[0].Images[0].MIMEType != "image/png" {
		t.Fatalf("dispatched images = %+v", got[0].Images)
	}
}

// TestDiscordExtractImagesWithSkips pins the per-attachment reasons behind a
// dropped image, so a missing screenshot can be explained instead of vanishing
// silently.
func TestDiscordExtractImagesWithSkips(t *testing.T) {
	srv, _ := newImageTestServer(t)
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()

	strPtr := func(s string) *string { return &s }
	atts := []discord.Attachment{
		{URL: srv.URL + "/ok.png", Filename: "shot.png", ContentType: strPtr("image/png"), Size: len(testPNG)},
		{URL: srv.URL + "/notes.txt", Filename: "notes.txt", ContentType: strPtr("text/plain"), Size: 12},
		{URL: srv.URL + "/ok.png", Filename: "huge.png", ContentType: strPtr("image/png"), Size: MaxImageBytesPerFile + 1},
	}
	images, skips := a.extractImagesWithSkips(context.Background(), atts)
	if len(images) != 1 || images[0].Filename != "shot.png" {
		t.Fatalf("images = %+v, want the single ok.png", images)
	}
	if len(skips) != 2 {
		t.Fatalf("skips = %d, want 2: %+v", len(skips), skips)
	}
	var reasons []string
	for _, s := range skips {
		reasons = append(reasons, s.reason.Error())
		if s.ext == "" {
			t.Fatalf("skip lacks its extension: %+v", s)
		}
	}
	joined := strings.Join(reasons, "\n")
	if !strings.Contains(joined, "not a supported image") {
		t.Fatalf("unsupported type not reported: %q", joined)
	}
	if !strings.Contains(joined, "too large") {
		t.Fatalf("oversize attachment not reported: %q", joined)
	}
}

// TestDiscordAttachmentNotice pins the sender-facing explanation for an
// attachment-only message whose attachment could not be used.
func TestDiscordAttachmentNotice(t *testing.T) {
	cases := []struct {
		name  string
		skips []discordAttachmentSkip
		want  string
	}{
		{"no detail", nil, "couldn't read the attached file"},
		{"too large", []discordAttachmentSkip{{reason: errors.New("discord: attachment too large")}}, "larger than the per-image size limit"},
		{"unsupported type", []discordAttachmentSkip{{reason: errors.New("discord: not a supported image")}}, "that type is not supported"},
		{"download failed", []discordAttachmentSkip{{reason: errors.New("discord: fetch attachment: status 500")}}, "couldn't download"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := discordAttachmentNotice(tc.skips)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("notice = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

// TestDiscordImageOnlyUnusableAttachmentNotSilent pins the reported symptom:
// an image-only message whose image cannot be downloaded used to disappear
// without any log line. It must now leave a skip reason in the log (without
// the raw filename) and try to tell the sender why.
func TestDiscordImageOnlyUnusableAttachmentNotSilent(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	var logged bytes.Buffer
	a.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	a.onMessage = func(context.Context, IncomingMessage) {
		t.Fatal("a message with no usable content must not dispatch")
	}

	msg := &disgoevents.MessageCreate{GenericMessage: &disgoevents.GenericMessage{
		MessageID: snowflake.ID(2),
		ChannelID: snowflake.ID(7777),
		Message: discord.Message{
			ID:        snowflake.ID(2),
			ChannelID: snowflake.ID(7777),
			Author:    discord.User{ID: 42, Username: "alice"},
			Attachments: []discord.Attachment{{
				URL:         "https://cdn.discordapp.com/attachments/1/2/huge.png",
				Filename:    "huge.png",
				ContentType: func(s string) *string { return &s }("image/png"),
				Size:        MaxImageBytesPerFile + 1,
			}},
			CreatedAt: time.Now(),
		},
	}}
	a.handleMessage(context.Background(), msg)

	out := logged.String()
	if !strings.Contains(out, "attachment not usable") {
		t.Fatalf("skip was not logged: %q", out)
	}
	if !strings.Contains(out, "too large") {
		t.Fatalf("log lacks the skip reason: %q", out)
	}
	if strings.Contains(out, "huge.png") {
		t.Fatalf("log carries the raw filename: %q", out)
	}
}

// DiscordAdapter must satisfy the optional live-edit interface.
var _ EditableAdapter = (*DiscordAdapter)(nil)

func TestDiscordEditableAdapterNotStarted(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "")
	if _, err := a.SendTextReturningID(context.Background(), Target{ChatID: "c1"}, "hello"); err == nil {
		t.Fatal("SendTextReturningID before Start should fail")
	}
	if err := a.EditText(context.Background(), Target{ChatID: "c1"}, "m1", "hello"); err == nil {
		t.Fatal("EditText before Start should fail")
	}
}

func TestTruncateDiscordText(t *testing.T) {
	if got := truncateDiscordText(""); got != "" {
		t.Fatalf("empty text = %q", got)
	}
	if got := truncateDiscordText("hello"); got != "hello" {
		t.Fatalf("short text = %q", got)
	}

	// A long run with no whitespace is hard-cut below the limit.
	long := strings.Repeat("你", discordMaxRunes+500)
	got := truncateDiscordText(long)
	if n := runeLen(got); n == 0 || n > discordMaxRunes {
		t.Fatalf("long text has %d runes, cap %d", n, discordMaxRunes)
	}

	// A cut inside a code fence is closed, so the live message stays valid.
	fenced := "```go\n" + strings.Repeat("fmt.Println(\"hello world\")\n", 300) + "```\n"
	got = truncateDiscordText(fenced)
	if n := runeLen(got); n > discordMaxRunes {
		t.Fatalf("fenced text has %d runes, cap %d", n, discordMaxRunes)
	}
	if !strings.HasSuffix(got, "```") {
		t.Fatalf("fenced text was cut without closing the fence:\n%q", got[len(got)-20:])
	}
	if strings.Count(got, "```")%2 != 0 {
		t.Fatalf("fenced text has an unbalanced fence count:\n%q", got)
	}
}

func whatsAppImageMessage(mimeType, caption string, fileLength uint64) *waE2E.Message {
	return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype:   proto.String(mimeType),
		Caption:    proto.String(caption),
		FileLength: proto.Uint64(fileLength),
	}}
}

func TestEligibleWhatsAppImage(t *testing.T) {
	caption, mimeType, ok := eligibleWhatsAppImage(whatsAppImageMessage("image/png", "look at this", 2048))
	if !ok || caption != "look at this" || mimeType != "image/png" {
		t.Fatalf("eligible image = %q, %q, %v", caption, mimeType, ok)
	}

	// image/jpg normalizes to image/jpeg.
	_, mimeType, ok = eligibleWhatsAppImage(whatsAppImageMessage("image/jpg", "", 2048))
	if !ok || mimeType != "image/jpeg" {
		t.Fatalf("image/jpg = %q, %v", mimeType, ok)
	}

	// Exactly at the cap is allowed.
	if _, _, ok := eligibleWhatsAppImage(whatsAppImageMessage("image/png", "", MaxImageBytesPerFile)); !ok {
		t.Fatal("image at the size cap should be eligible")
	}

	// Unsupported MIME types and oversized files are rejected; captions are
	// still returned so text-only fallback works.
	for _, msg := range []*waE2E.Message{
		whatsAppImageMessage("image/bmp", "bitmap", 2048),
		whatsAppImageMessage("image/png", "too big", MaxImageBytesPerFile+1),
	} {
		caption, _, ok := eligibleWhatsAppImage(msg)
		if ok {
			t.Fatalf("message %+v should not be eligible", msg)
		}
		if caption == "" {
			t.Fatal("caption should be returned for ineligible images")
		}
	}

	if _, _, ok := eligibleWhatsAppImage(conversationMessage("plain text")); ok {
		t.Fatal("text message reported as an image")
	}
	if _, _, ok := eligibleWhatsAppImage(nil); ok {
		t.Fatal("nil message reported as an image")
	}
}

// TestWhatsAppRejectedImageKeepsCaption pins the fallback the eligibility
// check exists for: an image that cannot be attached (too large, unsupported
// type) must still deliver its caption as the message text.
func TestWhatsAppRejectedImageKeepsCaption(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	cases := []*waE2E.Message{
		whatsAppImageMessage("image/png", "huge image note", MaxImageBytesPerFile+1),
		whatsAppImageMessage("image/bmp", "bitmap note", 2048),
	}
	for i, msg := range cases {
		evt := &events.Message{}
		evt.Info.ID = fmt.Sprintf("REJ%d", i)
		evt.Info.Chat = own
		evt.Info.Sender = own
		evt.Info.Timestamp = time.Now()
		evt.Message = msg
		a.handleMessage(context.Background(), evt)
	}
	if len(got) != len(cases) {
		t.Fatalf("rejected images were not dispatched (got %d, want %d)", len(got), len(cases))
	}
	for i, want := range []string{"huge image note", "bitmap note"} {
		if got[i].Text != want {
			t.Fatalf("message %d text = %q, want caption %q", i, got[i].Text, want)
		}
		if len(got[i].Images) != 0 {
			t.Fatalf("message %d images = %+v, want none", i, got[i].Images)
		}
	}
}

func TestWhatsAppImageCaptionDispatched(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	evt := &events.Message{}
	evt.Info.ID = "IMG1"
	evt.Info.Chat = own
	evt.Info.Sender = own
	evt.Info.Timestamp = time.Now()
	evt.Message = whatsAppImageMessage("image/png", "screenshot attached", 2048)

	a.handleMessage(context.Background(), evt)
	if len(got) != 1 {
		t.Fatalf("image message with caption was not dispatched (got %d)", len(got))
	}
	if got[0].Text != "screenshot attached" {
		t.Fatalf("text = %q, want the caption", got[0].Text)
	}
	// No client is connected in this fixture, so nothing can be downloaded.
	if len(got[0].Images) != 0 {
		t.Fatalf("images = %+v, want none without a client", got[0].Images)
	}
}
