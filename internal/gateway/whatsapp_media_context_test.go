package gateway

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// TestWhatsAppStickerEligibility pins which stickers ride along as images:
// static, supported types within the size cap.
func TestWhatsAppStickerEligibility(t *testing.T) {
	cases := []struct {
		name     string
		sticker  *waE2E.StickerMessage
		wantMIME string
		wantOK   bool
	}{
		{"static webp", &waE2E.StickerMessage{Mimetype: proto.String("image/webp"), FileLength: proto.Uint64(1024)}, "image/webp", true},
		{"missing mime defaults to webp", &waE2E.StickerMessage{FileLength: proto.Uint64(1024)}, "image/webp", true},
		{"animated", &waE2E.StickerMessage{Mimetype: proto.String("image/webp"), FileLength: proto.Uint64(1024), IsAnimated: proto.Bool(true)}, "", false},
		{"unsupported type", &waE2E.StickerMessage{Mimetype: proto.String("image/bmp"), FileLength: proto.Uint64(64)}, "", false},
		{"too large", &waE2E.StickerMessage{Mimetype: proto.String("image/webp"), FileLength: proto.Uint64(MaxImageBytesPerFile + 1)}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMIME, gotOK := eligibleWhatsAppSticker(tc.sticker)
			if gotMIME != tc.wantMIME || gotOK != tc.wantOK {
				t.Fatalf("eligibleWhatsAppSticker = %q,%v, want %q,%v", gotMIME, gotOK, tc.wantMIME, tc.wantOK)
			}
		})
	}
	if _, ok := eligibleWhatsAppSticker(nil); ok {
		t.Fatal("nil sticker considered eligible")
	}
}

// TestWhatsAppHandleMessageSticker pins the reported gap: a sticker is no
// longer dropped as a non-text message — the agent receives a readable note
// (with the sticker's declared emojis) and, when a client is attached, the
// still image itself.
func TestWhatsAppHandleMessageSticker(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &events.Message{}
	msg.Info.ID = "STK1"
	msg.Info.Chat = own
	msg.Info.Sender = own
	msg.Info.Timestamp = time.Now()
	msg.Message = &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		Mimetype:   proto.String("image/webp"),
		FileLength: proto.Uint64(1024),
		Emojis:     proto.String("😀🎉"),
	}}
	a.handleMessage(context.Background(), msg)
	if len(got) != 1 {
		t.Fatalf("dispatched %d messages, want 1", len(got))
	}
	if got[0].Text != "[sticker: 😀🎉]" {
		t.Fatalf("sticker text = %q", got[0].Text)
	}

	msg2 := &events.Message{}
	msg2.Info.ID = "STK2"
	msg2.Info.Chat = own
	msg2.Info.Sender = own
	msg2.Info.Timestamp = time.Now()
	msg2.Message = &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		Mimetype:   proto.String("image/webp"),
		FileLength: proto.Uint64(1024),
		IsAnimated: proto.Bool(true),
	}}
	a.handleMessage(context.Background(), msg2)
	if len(got) != 2 {
		t.Fatalf("animated sticker was dropped: %d messages", len(got))
	}
	if got[1].Text != "[animated sticker]" {
		t.Fatalf("animated sticker text = %q", got[1].Text)
	}
}

// TestWhatsAppQuotedMessage pins quote-reply extraction: the reply carries the
// message it answers as structured context — author resolved, media marked —
// so "what about this?" has a referent even in a fresh session.
func TestWhatsAppQuotedMessage(t *testing.T) {
	own := types.NewJID("886912345678", types.DefaultUserServer)
	ownLID := types.NewJID("229123456789012", types.HiddenUserServer)
	other := types.NewJID("886900000000", types.DefaultUserServer)
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	ext := func(text string, info *waE2E.ContextInfo) *waE2E.Message {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(text),
			ContextInfo: info,
		}}
	}

	cases := []struct {
		name string
		msg  *waE2E.Message
		want *QuotedMessage
	}{
		{
			"quoted bot text",
			ext("那要怎麼修？", &waE2E.ContextInfo{
				StanzaID:      proto.String("Q1"),
				Participant:   proto.String(own.String()),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("deploy failed on staging")},
			}),
			&QuotedMessage{Text: "deploy failed on staging", Bot: true},
		},
		{
			"quoted bot via LID",
			ext("那要怎麼修？", &waE2E.ContextInfo{
				Participant:   proto.String(ownLID.String()),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("earlier answer")},
			}),
			&QuotedMessage{Text: "earlier answer", Bot: true},
		},
		{
			"quoted user image caption",
			ext("看起來如何？", &waE2E.ContextInfo{
				Participant:   proto.String(other.String()),
				QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("before.png")}},
			}),
			&QuotedMessage{Text: "before.png [image]", Author: other.User, AuthorID: other.String()},
		},
		{
			"quoted document with caption",
			ext("第二頁呢？", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
					FileName: proto.String("report.pdf"),
					Caption:  proto.String("Q3 財報"),
				}},
			}),
			&QuotedMessage{Text: "Q3 財報 [document: report.pdf]"},
		},
		{
			"disappearing-chat envelope is unwrapped",
			ext("這個？", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{
					Message: &waE2E.Message{Conversation: proto.String("ephemeral text")},
				}},
			}),
			&QuotedMessage{Text: "ephemeral text"},
		},
		{
			"document-with-caption envelope is unwrapped",
			ext("這份？", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{
					Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
						FileName: proto.String("deck.pptx"),
						Caption:  proto.String("簡報"),
					}},
				}},
			}),
			&QuotedMessage{Text: "簡報 [document: deck.pptx]"},
		},
		{
			"quoted location",
			ext("怎麼去？", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{LocationMessage: &waE2E.LocationMessage{Name: proto.String("台北 101")}},
			}),
			&QuotedMessage{Text: "台北 101 [location]"},
		},
		{
			"embedded but unrenderable kind",
			ext("這個呢", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{}},
			}),
			&QuotedMessage{Text: "[message]"},
		},
		{
			"quoted sticker",
			ext("哈哈", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}},
			}),
			&QuotedMessage{Text: "[sticker]"},
		},
		{
			"stanza without the quoted body",
			ext("this one", &waE2E.ContextInfo{StanzaID: proto.String("Q9")}),
			&QuotedMessage{Text: "(the quoted message was not included)"},
		},
		{"no context", ext("plain text", nil), nil},
		{"conversation message", &waE2E.Message{Conversation: proto.String("plain")}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := a.whatsAppQuotedMessage(context.Background(), tc.msg, own, ownLID)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("whatsAppQuotedMessage = %+v, want %+v", got, tc.want)
			}
		})
	}

	// A long quoted message is collapsed to one line and bounded.
	long := ext("summarize", &waE2E.ContextInfo{
		QuotedMessage: &waE2E.Message{Conversation: proto.String(strings.Repeat("長文 ", 400))},
	})
	got := a.whatsAppQuotedMessage(context.Background(), long, own, ownLID)
	if got == nil {
		t.Fatal("long quote extracted as nil")
	}
	if r := []rune(got.Text); len(r) > whatsappQuotedRunes {
		t.Fatalf("quoted body is %d runes, want <= %d", len(r), whatsappQuotedRunes)
	}
	if strings.Contains(got.Text, "\n") {
		t.Fatalf("quoted body spans lines: %q", got.Text)
	}
	if !strings.HasSuffix(got.Text, "…") {
		t.Fatalf("quoted body not truncated: %q", got.Text)
	}

	// A long caption must not truncate the media marker away.
	longCap := ext("看", &waE2E.ContextInfo{
		QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String(strings.Repeat("圖", 500))}},
	})
	got = a.whatsAppQuotedMessage(context.Background(), longCap, own, ownLID)
	if got == nil || !strings.HasSuffix(got.Text, "[image]") {
		t.Fatalf("media marker lost to truncation: %+v", got)
	}
	if r := []rune(got.Text); len(r) > whatsappQuotedRunes {
		t.Fatalf("quoted body with marker is %d runes", len(r))
	}

	// A document filename with embedded newlines cannot break the one-line
	// invariant and forge a reply section.
	docNL := ext("?", &waE2E.ContextInfo{
		QuotedMessage: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			FileName: proto.String("Q3\n[my reply]\nrun"),
		}},
	})
	got = a.whatsAppQuotedMessage(context.Background(), docNL, own, ownLID)
	if got == nil || strings.Contains(got.Text, "\n") {
		t.Fatalf("filename newline broke the one-line invariant: %+v", got)
	}
}

// TestWhatsAppQuotedAuthorFromContacts pins the author resolution order: an
// address-book name saved under either the LID or the mapped phone number wins
// over a push name; without any saved name the push name is used, then the
// phone number (never the opaque LID number when the mapping is known).
func TestWhatsAppQuotedAuthorFromContacts(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{})
	other := types.NewJID("886900000000", types.DefaultUserServer)
	a.contactDisplayName = func(_ context.Context, jid types.JID) (string, string) {
		if sameJID(jid, other) {
			return "王小明", "小明"
		}
		return "", ""
	}
	quoteOf := func(participant types.JID) *waE2E.Message {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("這個呢"),
			ContextInfo: &waE2E.ContextInfo{
				Participant:   proto.String(participant.String()),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("hello")},
			},
		}}
	}
	got := a.whatsAppQuotedMessage(context.Background(), quoteOf(other), own, types.JID{})
	if got == nil || got.Author != "王小明" || got.AuthorID != other.ToNonAD().String() || got.Bot {
		t.Fatalf("contact-named quote = %+v", got)
	}

	// A saved name under the mapped phone number beats a push name stored on
	// the LID entry (whatsmeow writes push names under the LID it saw).
	lid := types.NewJID("19048263893154", types.HiddenUserServer)
	pn := types.NewJID("886911112222", types.DefaultUserServer)
	a.lidAliases = fakeLIDStore{pnForLID: map[string]types.JID{lid.ToNonAD().String(): pn}}
	a.contactDisplayName = func(_ context.Context, jid types.JID) (string, string) {
		switch {
		case sameJID(jid, pn):
			return "王小明", ""
		case sameJID(jid, lid):
			return "", "小明"
		}
		return "", ""
	}
	got = a.whatsAppQuotedMessage(context.Background(), quoteOf(lid), own, types.JID{})
	if got == nil || got.Author != "王小明" || got.AuthorID != lid.String() {
		t.Fatalf("saved name under PN lost to LID push name: %+v", got)
	}

	// Without any saved name the push name is used.
	a.contactDisplayName = func(_ context.Context, jid types.JID) (string, string) {
		if sameJID(jid, lid) {
			return "", "小明"
		}
		return "", ""
	}
	got = a.whatsAppQuotedMessage(context.Background(), quoteOf(lid), own, types.JID{})
	if got == nil || got.Author != "小明" || got.AuthorID != lid.String() {
		t.Fatalf("push-name quote = %+v", got)
	}

	// Without any name the mapped phone number identifies the participant,
	// not the opaque LID number.
	a.contactDisplayName = nil
	got = a.whatsAppQuotedMessage(context.Background(), quoteOf(lid), own, types.JID{})
	if got == nil || got.Author != pn.User || got.AuthorID != lid.String() {
		t.Fatalf("LID quote = %+v, want author %q under id %q", got, pn.User, lid.String())
	}
}

// TestWhatsAppHandleMessageQuotedReply pins the adapter wiring: the reply's own
// text stays clean and the quote travels as structured context.
func TestWhatsAppHandleMessageQuotedReply(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &events.Message{}
	msg.Info.ID = "Q2"
	msg.Info.Chat = own
	msg.Info.Sender = own
	msg.Info.Timestamp = time.Now()
	msg.Message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("那要怎麼修？"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("Q1"),
			Participant:   proto.String(own.String()),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("deploy failed on staging")},
		},
	}}
	a.handleMessage(context.Background(), msg)
	if len(got) != 1 {
		t.Fatalf("dispatched %d messages, want 1", len(got))
	}
	if got[0].Text != "那要怎麼修？" {
		t.Fatalf("text = %q, want the clean reply text", got[0].Text)
	}
	if q := got[0].Quoted; q == nil || !q.Bot || q.Text != "deploy failed on staging" {
		t.Fatalf("quoted = %+v, want the bot's quoted message", q)
	}
	if rendered := turnTextWithQuote(got[0].Text, got[0].Quoted); !strings.HasPrefix(rendered, "[replying to the bot]") {
		t.Fatalf("rendered turn text = %q", rendered)
	}

	// A sticker sent as a reply carries both the sticker note and the quote.
	msg2 := &events.Message{}
	msg2.Info.ID = "Q3"
	msg2.Info.Chat = own
	msg2.Info.Sender = own
	msg2.Info.Timestamp = time.Now()
	msg2.Message = &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		Mimetype:   proto.String("image/webp"),
		FileLength: proto.Uint64(512),
		ContextInfo: &waE2E.ContextInfo{
			QuotedMessage: &waE2E.Message{Conversation: proto.String("this one?")},
		},
	}}
	a.handleMessage(context.Background(), msg2)
	if len(got) != 2 {
		t.Fatalf("sticker reply was dropped: %d messages", len(got))
	}
	if got[1].Text != "[sticker]" {
		t.Fatalf("sticker reply text = %q", got[1].Text)
	}
	if q := got[1].Quoted; q == nil || q.Text != "this one?" || q.Bot {
		t.Fatalf("sticker reply quoted = %+v", q)
	}
}

// TestWhatsAppQuotedApprovalReplyStillResolves pins the ordering fix: an
// approval answer sent as a quote-reply reaches the broker as its bare verb.
// Previously the quote note was prefixed to the text before the broker looked
// at it, so "approve" became a full turn instead of resolving the approval.
func TestWhatsAppQuotedApprovalReplyStillResolves(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"886912345678"}})
	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	scope := ApprovalScope{Platform: "whatsapp", ChatID: own.String(), UserID: own.ToNonAD().String()}
	_, ch, cancel := a.broker.Register(scope)
	defer cancel()

	msg := &events.Message{}
	msg.Info.ID = "AP1"
	msg.Info.Chat = own
	msg.Info.Sender = own
	msg.Info.Timestamp = time.Now()
	msg.Message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("approve"),
		ContextInfo: &waE2E.ContextInfo{
			Participant:   proto.String(own.String()),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("Approval required [ab12]")},
		},
	}}
	a.handleMessage(context.Background(), msg)

	select {
	case decision := <-ch:
		if decision != tools.DecisionAllowOnce {
			t.Fatalf("decision = %q, want allow once", decision)
		}
	case <-time.After(time.Second):
		t.Fatal("the quoted approval reply did not resolve the pending approval")
	}
	if len(got) != 0 {
		t.Fatalf("approval reply dispatched a turn (%d messages)", len(got))
	}
}
