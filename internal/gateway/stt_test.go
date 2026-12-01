package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	disgoevents "github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"go.mau.fi/whatsmeow/proto/waE2E"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/Miku0139oao/go-agent/internal/config"
)

type fakeTranscriber struct {
	text  string
	err   error
	mime  string
	audio []byte
	calls int
}

func (f *fakeTranscriber) Transcribe(_ context.Context, audio []byte, mimeType string) (string, error) {
	f.calls++
	f.audio = audio
	f.mime = mimeType
	return f.text, f.err
}

func TestTranscribeAudioNote(t *testing.T) {
	tr := &fakeTranscriber{text: "  你好  "}
	note := TranscribeAudioNote(context.Background(), tr,
		AudioAttachment{MIMEType: "audio/ogg", Data: []byte("ogg")}, nil)
	if note != "[語音轉錄] 你好" {
		t.Fatalf("note = %q", note)
	}
	if tr.mime != "audio/ogg" || string(tr.audio) != "ogg" {
		t.Fatalf("transcriber saw mime=%q audio=%q", tr.mime, tr.audio)
	}

	if got := TranscribeAudioNote(context.Background(), nil,
		AudioAttachment{Data: []byte("x")}, nil); got != "" {
		t.Fatalf("nil transcriber note = %q", got)
	}
	if got := TranscribeAudioNote(context.Background(), tr,
		AudioAttachment{MIMEType: "audio/ogg"}, nil); got != "" {
		t.Fatalf("empty audio note = %q", got)
	}

	var warned bool
	failing := &fakeTranscriber{err: errors.New("boom")}
	if got := TranscribeAudioNote(context.Background(), failing,
		AudioAttachment{Data: []byte("x")}, func(string, ...any) { warned = true }); got != "" {
		t.Fatalf("failing note = %q", got)
	}
	if !warned {
		t.Fatal("failure was not reported to warnf")
	}

	blank := &fakeTranscriber{text: "   "}
	if got := TranscribeAudioNote(context.Background(), blank,
		AudioAttachment{Data: []byte("x")}, nil); got != "" {
		t.Fatalf("blank transcript note = %q", got)
	}
}

func TestDiscordAudioAttachmentMIME(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		att  discord.Attachment
		want string
	}{
		{discord.Attachment{ContentType: strPtr("audio/ogg; codecs=opus")}, "audio/ogg"},
		{discord.Attachment{ContentType: strPtr("audio/mpeg")}, "audio/mpeg"},
		{discord.Attachment{Filename: "voice.ogg"}, "audio/ogg"},
		{discord.Attachment{Filename: "clip.m4a"}, "audio/mp4"},
		{discord.Attachment{Filename: "song.wav"}, "audio/wav"},
		{discord.Attachment{Filename: "note.opus"}, "audio/ogg"},
		{discord.Attachment{ContentType: strPtr("video/mp4"), Filename: "clip.mp4"}, ""},
		{discord.Attachment{Filename: "doc.pdf"}, ""},
	}
	for _, c := range cases {
		if got := audioAttachmentMIME(&c.att); got != c.want {
			t.Fatalf("audioAttachmentMIME(%+v) = %q, want %q", c.att, got, c.want)
		}
	}
}

func TestDiscordTranscribesVoiceOnlyMessage(t *testing.T) {
	audio := []byte("OggS-fake-opus")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/ogg")
		_, _ = w.Write(audio)
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()
	tr := &fakeTranscriber{text: "幫我看一下這個錯誤"}
	a.SetTranscriber(tr)

	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	strPtr := func(s string) *string { return &s }
	msg := &disgoevents.MessageCreate{GenericMessage: &disgoevents.GenericMessage{
		MessageID: snowflake.ID(1),
		ChannelID: snowflake.ID(7777),
		Message: discord.Message{
			ID:        snowflake.ID(1),
			ChannelID: snowflake.ID(7777),
			Author:    discord.User{ID: 42, Username: "alice"},
			Content:   "<@999>", // mention only, no text
			Attachments: []discord.Attachment{{
				URL:         srv.URL + "/voice.ogg",
				Filename:    "voice.ogg",
				ContentType: strPtr("audio/ogg"),
				Size:        len(audio),
			}},
			CreatedAt: time.Now(),
		},
	}}
	a.handleMessage(context.Background(), msg)

	if len(got) != 1 {
		t.Fatalf("voice-only message was not dispatched (got %d)", len(got))
	}
	if got[0].Text != "[語音轉錄] 幫我看一下這個錯誤" {
		t.Fatalf("text = %q", got[0].Text)
	}
	if tr.mime != "audio/ogg" || string(tr.audio) != string(audio) {
		t.Fatalf("transcriber saw mime=%q audio=%q", tr.mime, tr.audio)
	}
	if len(got[0].Images) != 0 {
		t.Fatalf("images = %+v", got[0].Images)
	}
}

func TestDiscordAudioIgnoredWithoutTranscriber(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("audio"))
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()

	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &disgoevents.MessageCreate{GenericMessage: &disgoevents.GenericMessage{
		MessageID: snowflake.ID(2),
		ChannelID: snowflake.ID(7777),
		Message: discord.Message{
			ID:        snowflake.ID(2),
			ChannelID: snowflake.ID(7777),
			Author:    discord.User{ID: 42, Username: "alice"},
			Attachments: []discord.Attachment{{
				URL:      srv.URL + "/voice.ogg",
				Filename: "voice.ogg",
				Size:     5,
			}},
			CreatedAt: time.Now(),
		},
	}}
	a.handleMessage(context.Background(), msg)
	if len(got) != 0 {
		t.Fatalf("audio-only message dispatched without a transcriber: %+v", got)
	}
}

func TestWhatsAppTranscribesVoiceMessage(t *testing.T) {
	a, own := whatsAppFixture(config.WhatsAppConfig{AllowedPhones: []string{"+886912345678"}})
	a.audioDownload = func(context.Context, *waE2E.AudioMessage) ([]byte, error) {
		return []byte("OggS"), nil
	}
	tr := &fakeTranscriber{text: "你好嗎"}
	a.SetTranscriber(tr)

	var got []IncomingMessage
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m) }

	msg := &waEvents.Message{}
	msg.Info.ID = "VOICE1"
	msg.Info.Chat = own
	msg.Info.Sender = own
	msg.Info.Timestamp = time.Now()
	msg.Message = &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		Mimetype:   proto.String("audio/ogg; codecs=opus"),
		FileLength: proto.Uint64(4),
		PTT:        proto.Bool(true),
	}}
	a.handleMessage(context.Background(), msg)

	if len(got) != 1 {
		t.Fatalf("voice message was not dispatched (got %d)", len(got))
	}
	if got[0].Text != "[語音轉錄] 你好嗎" {
		t.Fatalf("text = %q", got[0].Text)
	}
	if tr.mime != "audio/ogg" {
		t.Fatalf("mime = %q", tr.mime)
	}
}

func TestEligibleWhatsAppAudio(t *testing.T) {
	audio := func(mime string, size uint64) *waE2E.Message {
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			Mimetype:   proto.String(mime),
			FileLength: proto.Uint64(size),
		}}
	}
	if mime, ok := eligibleWhatsAppAudio(audio("audio/ogg; codecs=opus", 10)); !ok || mime != "audio/ogg" {
		t.Fatalf("ogg voice = %q %v", mime, ok)
	}
	if _, ok := eligibleWhatsAppAudio(audio("video/mp4", 10)); ok {
		t.Fatal("video accepted as audio")
	}
	if _, ok := eligibleWhatsAppAudio(audio("audio/ogg", MaxAudioBytesPerFile+1)); ok {
		t.Fatal("oversized audio accepted")
	}
	if _, ok := eligibleWhatsAppAudio(&waE2E.Message{}); ok {
		t.Fatal("empty message accepted")
	}
}
