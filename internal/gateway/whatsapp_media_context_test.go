package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/config"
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

// TestWhatsAppQuotedContext pins the quote-reply note: the reply carries the
// message it answers, so "what about this?" has a referent.
func TestWhatsAppQuotedContext(t *testing.T) {
	own := types.NewJID("886912345678", types.DefaultUserServer)
	other := types.NewJID("886900000000", types.DefaultUserServer)
	ext := func(text string, info *waE2E.ContextInfo) *waE2E.Message {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(text),
			ContextInfo: info,
		}}
	}

	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{
			"quoted bot text",
			ext("那要怎麼修？", &waE2E.ContextInfo{
				StanzaID:      proto.String("Q1"),
				Participant:   proto.String(own.String()),
				QuotedMessage: &waE2E.Message{Conversation: proto.String("deploy failed on staging")},
			}),
			`[replying to the bot's message: "deploy failed on staging"]`,
		},
		{
			"quoted user image caption",
			ext("看起來如何？", &waE2E.ContextInfo{
				Participant:   proto.String(other.String()),
				QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("before.png")}},
			}),
			`[replying to the user's message: "before.png"]`,
		},
		{
			"quoted sticker",
			ext("哈哈", &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}},
			}),
			`[replying to a message: "[sticker]"]`,
		},
		{
			"stanza without the quoted body",
			ext("this one", &waE2E.ContextInfo{StanzaID: proto.String("Q9")}),
			"[replying to an earlier message]",
		},
		{"no context", ext("plain text", nil), ""},
		{"conversation message", &waE2E.Message{Conversation: proto.String("plain")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := whatsAppQuotedContext(tc.msg, own, types.JID{}); got != tc.want {
				t.Fatalf("whatsAppQuotedContext = %q, want %q", got, tc.want)
			}
		})
	}

	// A long quoted message is collapsed to one line and bounded.
	long := ext("summarize", &waE2E.ContextInfo{
		QuotedMessage: &waE2E.Message{Conversation: proto.String(strings.Repeat("長文 ", 400))},
	})
	got := whatsAppQuotedContext(long, own, types.JID{})
	if r := []rune(got); len(r) > 460 {
		t.Fatalf("quoted note is %d runes, want <= 460", len(r))
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("quoted note spans lines: %q", got)
	}
	if !strings.HasSuffix(got, "…\"]") {
		t.Fatalf("quoted note not truncated: %q", got)
	}
}

// TestWhatsAppHandleMessageQuotedReply pins the adapter wiring: the reply text
// arrives with the quoted context prefixed, including a quote-replied sticker.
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
	want := "[replying to the bot's message: \"deploy failed on staging\"]\n那要怎麼修？"
	if got[0].Text != want {
		t.Fatalf("text = %q, want %q", got[0].Text, want)
	}

	// A sticker sent as a reply carries both notes.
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
	if want := "[replying to a message: \"this one?\"]\n[sticker]"; got[1].Text != want {
		t.Fatalf("sticker reply text = %q, want %q", got[1].Text, want)
	}
}
