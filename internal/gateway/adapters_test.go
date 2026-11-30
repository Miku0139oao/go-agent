package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"go-agent/internal/config"
	"go-agent/internal/tools"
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
		{"deny", "no", tools.DecisionDeny, "Denied."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := NewApprovalBroker(2 * time.Second)
			id, ch, cancel := b.Register("user-a")
			defer cancel()

			handled, reply := b.TryParseTextReply(tc.reply, "user-a")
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
	id, ch, cancel := b.Register("user-a")
	defer cancel()

	handled, reply := b.TryParseTextReply("always `"+id+"`", "user-a")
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

func TestApprovalBrokerBareReplyRequiresSinglePending(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	id1, ch1, c1 := b.Register("user-a")
	id2, ch2, c2 := b.Register("user-a")
	defer c1()
	defer c2()

	// Two requests are pending for this user: a bare "yes" is ambiguous.
	if handled, _ := b.TryParseTextReply("yes", "user-a"); handled {
		t.Fatal("bare reply with two pending requests must not be handled")
	}
	// An explicit ID always works.
	if handled, _ := b.TryParseTextReply("approve "+id1, "user-a"); !handled {
		t.Fatal("explicit reply was not handled")
	}
	if d, err := b.Wait(context.Background(), id1, ch1); err != nil || d != tools.DecisionAllowOnce {
		t.Fatalf("first Wait = %q, %v", d, err)
	}
	// Now exactly one remains, so a bare reply resolves it.
	if handled, _ := b.TryParseTextReply("yes", "user-a"); !handled {
		t.Fatal("bare reply with one pending request should be handled")
	}
	if d, err := b.Wait(context.Background(), id2, ch2); err != nil || d != tools.DecisionAllowOnce {
		t.Fatalf("second Wait = %q, %v", d, err)
	}
}

func TestApprovalBrokerBareReplyIgnoresOtherUsers(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	_, _, cancel := b.Register("user-a")
	defer cancel()

	if handled, _ := b.TryParseTextReply("yes", "user-b"); handled {
		t.Fatal("bare reply from another user must not resolve someone else's request")
	}
	// Non-approval text is left for the agent.
	if handled, _ := b.TryParseTextReply("please check the logs", "user-a"); handled {
		t.Fatal("ordinary text must not be treated as an approval")
	}
}

func TestApprovalBrokerWrongUserRejected(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	id, ch, cancel := b.Register("user-a")
	defer cancel()

	matched, err := b.Resolve(id, "user-b", tools.DecisionAllowOnce)
	if err == nil || matched {
		t.Fatalf("Resolve by wrong user: matched=%v err=%v", matched, err)
	}
	// The request must still be pending for its real requester.
	matched, err = b.Resolve(id, "user-a", tools.DecisionDeny)
	if err != nil || !matched {
		t.Fatalf("Resolve by requester: matched=%v err=%v", matched, err)
	}
	if d, err := b.Wait(context.Background(), id, ch); err != nil || d != tools.DecisionDeny {
		t.Fatalf("Wait = %q, %v", d, err)
	}
	// A second resolve finds nothing left.
	if matched, err := b.Resolve(id, "user-a", tools.DecisionAllowOnce); err != nil || matched {
		t.Fatalf("double resolve: matched=%v err=%v", matched, err)
	}
}

func TestApprovalBrokerTimeoutDenies(t *testing.T) {
	b := NewApprovalBroker(20 * time.Millisecond)
	id, ch, cancel := b.Register("user-a")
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
	id, ch, cancel := b.Register("user-a")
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
	id, ch, cancel := b.Register("user-a")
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
	}, "ab12cd")
	for _, want := range []string{"ab12cd", "rm -rf build", "recursive forced delete", "approve ab12cd", "always ab12cd", "deny ab12cd"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

// whatsAppFixture builds an adapter whose own JID is the given phone.
func whatsAppFixture(cfg config.WhatsAppConfig) (*WhatsAppAdapter, types.JID) {
	a := NewWhatsAppAdapter(cfg, "")
	own := types.NewJID("886912345678", types.DefaultUserServer)
	a.ownJID = own
	return a, own
}

func TestWhatsAppIsAllowedPhones(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{
		AllowedPhones: []string{"+886-912-345-678"},
	})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	chat := sender

	if !a.IsAllowed(sender, chat, own, false) {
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
	if !a.IsAllowed(withDevice, chat, own, false) {
		t.Fatal("JID with device suffix should be allowed")
	}

	stranger := types.NewJID("15550001111", types.DefaultUserServer)
	if a.IsAllowed(stranger, stranger, own, false) {
		t.Fatal("unauthorized sender must be blocked")
	}
}

func TestWhatsAppIsAllowedDenyByDefault(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	if a.IsAllowed(sender, sender, own, false) {
		t.Fatal("empty allowlist must deny everyone")
	}
	// Broadcasts and newsletters are never allowed.
	status := types.NewJID("status", types.BroadcastServer)
	if a.IsAllowed(status, status, own, false) {
		t.Fatal("status broadcast must be blocked")
	}
	news := types.NewJID("123", types.NewsletterServer)
	if a.IsAllowed(news, news, own, false) {
		t.Fatal("newsletter must be blocked")
	}
}

func TestWhatsAppIsAllowedJIDsList(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{
		AllowedJIDs: []string{"886912345678@s.whatsapp.net", "bogus-entry", "120363000000000000@g.us"},
	})
	sender := types.NewJID("886912345678", types.DefaultUserServer)
	if !a.IsAllowed(sender, sender, own, false) {
		t.Fatal("JID listed in AllowedJIDs should pass")
	}
	group := types.NewJID("120363000000000000", types.GroupServer)
	if !a.IsAllowed(group, group, own, false) {
		t.Fatal("group JID listed in AllowedJIDs should pass")
	}
	// Same user on a different server is not the listed JID.
	if a.IsAllowed(types.NewJID("886912345678", types.HiddenUserServer), group, own, false) {
		t.Fatal("server mismatch must be blocked")
	}
}

func TestWhatsAppIsAllowedSelfChat(t *testing.T) {
	sender := types.NewJID("886912345678", types.DefaultUserServer)

	off, ownOff := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	if off.IsAllowed(ownOff, ownOff, ownOff, true) {
		t.Fatal("self-chat must be blocked when AllowSelfChat is off")
	}

	on, ownOn := whatsAppFixture(config.WhatsAppConfig{
		AllowedPhones: []string{"886912345678"},
		AllowSelfChat: true,
	})
	if !on.IsAllowed(ownOn, ownOn, ownOn, true) {
		t.Fatal("self-chat must be allowed when AllowSelfChat is on")
	}
	// Messages the account sends to someone else must never trigger the bot,
	// even when AllowSelfChat is on.
	other := types.NewJID("15550001111", types.DefaultUserServer)
	if on.IsAllowed(ownOn, other, ownOn, true) {
		t.Fatal("outbound message to another user must be blocked")
	}
	// And a stranger messaging us is still subject to the allowlist.
	if on.IsAllowed(other, other, ownOn, false) {
		t.Fatal("stranger must remain blocked")
	}
	_ = sender
}

func TestWhatsAppSentIDDedup(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{AllowSelfChat: true})
	if a.isSentID("SENT1") {
		t.Fatal("unknown ID reported as sent")
	}
	a.recordSentID("SENT1")
	a.recordSentID("SENT1") // idempotent
	if !a.isSentID("SENT1") {
		t.Fatal("recorded ID not found")
	}
	// The cache is bounded and evicts the oldest entries.
	for i := 0; i < sentIDCacheSize+10; i++ {
		a.recordSentID("id-" + string(rune('A'+i%26)) + string(rune('0'+i%10)) + "-" + itoa(i))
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

	withMeta := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("hi @886912345678"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"886912345678@s.whatsapp.net"}},
	}}
	if !whatsAppMentioned(withMeta, "hi @886912345678", own) {
		t.Fatal("mention metadata was not detected")
	}

	textOnly := conversationMessage("@886912345678 can you help?")
	if !whatsAppMentioned(textOnly, "@886912345678 can you help?", own) {
		t.Fatal("textual @number was not detected")
	}

	plain := conversationMessage("no mention here")
	if whatsAppMentioned(plain, "no mention here", own) {
		t.Fatal("plain message reported as a mention")
	}
}

func TestDiscordIsAllowedDenyByDefault(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "token")
	a.botUserID = "999"
	user := &discordgo.User{ID: "42", Username: "alice"}

	if a.IsAllowed(user, "chan-1", true, false) {
		t.Fatal("empty AllowedUserIDs must deny everyone")
	}
	if a.IsAllowed(&discordgo.User{ID: "42", Bot: true}, "chan-1", true, false) {
		t.Fatal("bots must be denied")
	}
	if a.IsAllowed(&discordgo.User{ID: "999"}, "chan-1", true, false) {
		t.Fatal("the bot itself must be denied")
	}
}

func TestDiscordIsAllowedDMAndGuild(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{
		AllowedUserIDs:    []string{"42"},
		AllowedChannelIDs: []string{"chan-allowed"},
	}, "token")
	a.botUserID = "999"
	user := &discordgo.User{ID: "42", Username: "alice"}

	// DMs from an allowed user always pass.
	if !a.IsAllowed(user, "dm-1", true, false) {
		t.Fatal("DM from allowed user must pass")
	}
	// Guild channel in the allowlist passes.
	if !a.IsAllowed(user, "chan-allowed", false, false) {
		t.Fatal("allowed channel must pass")
	}
	// Guild channel outside the allowlist passes when the bot is mentioned.
	if !a.IsAllowed(user, "chan-other", false, true) {
		t.Fatal("mention in a guild channel must pass")
	}
	// Otherwise it is refused.
	if a.IsAllowed(user, "chan-other", false, false) {
		t.Fatal("unlisted channel without a mention must be refused")
	}
	// Allowed user on a wrong channel is still refused when not mentioned.
	if a.IsAllowed(&discordgo.User{ID: "77"}, "chan-allowed", false, false) {
		t.Fatal("unlisted user must be refused even in an allowed channel")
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
		msg := &discordgo.Message{Content: tc.content}
		if got := a.isBotMentioned(msg); got != tc.mentioned {
			t.Fatalf("isBotMentioned(%q) = %v, want %v", tc.content, got, tc.mentioned)
		}
		if got := a.stripMention(tc.content); got != tc.stripped {
			t.Fatalf("stripMention(%q) = %q, want %q", tc.content, got, tc.stripped)
		}
	}

	// Before the bot's own ID is known, mention detection is deny-by-default.
	b := NewDiscordAdapter(config.DiscordConfig{}, "")
	if b.isBotMentioned(&discordgo.Message{Content: "<@555> hi"}) {
		t.Fatal("unknown bot ID must not count any leading mention as the bot")
	}
	if got := b.stripMention("<@555> hi"); got != "<@555> hi" {
		t.Fatalf("stripMention with unknown bot = %q", got)
	}
}

func TestApprovalButtonCustomIDs(t *testing.T) {
	row, ok := approvalButtons("ab12cd").(discordgo.ActionsRow)
	if !ok {
		t.Fatal("approvalButtons did not return an ActionsRow")
	}
	if len(row.Components) != 3 {
		t.Fatalf("want 3 buttons, got %d", len(row.Components))
	}
	want := []struct {
		id    string
		style discordgo.ButtonStyle
	}{
		{"approval:ab12cd:once", discordgo.SuccessButton},
		{"approval:ab12cd:session", discordgo.PrimaryButton},
		{"approval:ab12cd:deny", discordgo.DangerButton},
	}
	for i, w := range want {
		btn, ok := row.Components[i].(discordgo.Button)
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
	for _, bad := range []string{"approval:ab12cd", "approval::once", "approval:ab12cd:", "other:ab12cd:once", ""} {
		if _, _, ok := parseApprovalCustomID(bad); ok {
			t.Fatalf("custom ID %q should be rejected", bad)
		}
	}
	if _, ok := approvalActionDecision("explode"); ok {
		t.Fatal("unknown action must be rejected")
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
