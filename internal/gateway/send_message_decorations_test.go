package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// decoratedAdapter is a media-capable fake that also implements the optional
// options/embed capabilities, recording what the tool hands it.
type decoratedAdapter struct {
	*mediaMockAdapter

	mu          sync.Mutex
	optionTexts []decoratedText
	embeds      []OutboundEmbed
}

type decoratedText struct {
	text string
	opts TextOptions
}

func (a *decoratedAdapter) SendTextWithOptions(_ context.Context, _ Target, text string, opts TextOptions) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.optionTexts = append(a.optionTexts, decoratedText{text: text, opts: opts})
	return nil
}

func (a *decoratedAdapter) SendEmbed(_ context.Context, _ Target, embed OutboundEmbed) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.embeds = append(a.embeds, embed)
	return nil
}

var (
	_ Adapter            = (*decoratedAdapter)(nil)
	_ OptionsTextAdapter = (*decoratedAdapter)(nil)
	_ EmbedAdapter       = (*decoratedAdapter)(nil)
)

// decoratedFixture wires send_message over one decorated adapter.
type decoratedFixture struct {
	t       *testing.T
	dir     string
	tool    *sendMessageTool
	adapter *decoratedAdapter
}

func newDecoratedFixture(t *testing.T, platform, chatID string, lastInbound func() (InboundRef, bool)) *decoratedFixture {
	t.Helper()
	f := &decoratedFixture{t: t, dir: t.TempDir(), adapter: &decoratedAdapter{mediaMockAdapter: newMediaMockAdapter(platform)}}
	f.tool = newSendMessageTool(sendMessageConfig{
		workDir:     f.dir,
		current:     &Target{Platform: platform, ChatID: chatID},
		adapter:     func(string) (Adapter, bool) { return f.adapter, true },
		lastInbound: lastInbound,
	})
	return f
}

func (f *decoratedFixture) exec(args string) (string, error) {
	f.t.Helper()
	return f.tool.Execute(context.Background(), json.RawMessage(args))
}

// TestSendMessageDiscordReplyAndEmbed pins the Discord decorations: a reply
// reference on the text message and a separate embed card.
func TestSendMessageDiscordReplyAndEmbed(t *testing.T) {
	f := newDecoratedFixture(t, "discord", "c1", nil)
	result, err := f.exec(`{"messages":[
		{"text":"see above","reply_to":"111"},
		{"embed":{"title":"Report","description":"all good","color":65280,"footer":"go-agent",
			"fields":[{"name":"jobs","value":"15","inline":true}]}}
	]}`)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(result, "2 message(s)") {
		t.Fatalf("result = %q", result)
	}
	texts := f.adapter.optionTexts
	if len(texts) != 1 || texts[0].text != "see above" || texts[0].opts.ReplyTo != "111" {
		t.Fatalf("option texts = %+v", texts)
	}
	if len(f.adapter.embeds) != 1 {
		t.Fatalf("embeds = %+v", f.adapter.embeds)
	}
	embed := f.adapter.embeds[0]
	if embed.Title != "Report" || embed.Color != 65280 || embed.Footer != "go-agent" {
		t.Fatalf("embed = %+v", embed)
	}
	if len(embed.Fields) != 1 || embed.Fields[0].Name != "jobs" || !embed.Fields[0].Inline {
		t.Fatalf("embed fields = %+v", embed.Fields)
	}
}

// TestSendMessageEmbedValidation pins the Discord embed size rules before any
// send happens.
func TestSendMessageEmbedValidation(t *testing.T) {
	f := newDecoratedFixture(t, "discord", "c1", nil)
	longTitle := strings.Repeat("x", maxEmbedTitleRunes+1)
	cases := []struct {
		name string
		args string
		want string
	}{
		{"empty", `{"messages":[{"embed":{}}]}`, "title or a description"},
		{"long title", `{"messages":[{"embed":{"title":"` + longTitle + `"}}]}`, "title is capped"},
		{"bad url", `{"messages":[{"embed":{"title":"x","url":"ftp://x"}}]}`, "http"},
		{"bad color", `{"messages":[{"embed":{"title":"x","color":-1}}]}`, "color"},
		{"too many fields", `{"messages":[{"embed":{"title":"x","fields":[` + strings.Repeat(`{"name":"n","value":"v"},`, maxEmbedFields) + `{"name":"n","value":"v"}]}}]}`, "fields"},
		{"empty field", `{"messages":[{"embed":{"title":"x","fields":[{"name":"n"}]}}]}`, "name and value"},
		// Discord rejects an embed whose text parts total more than 6000
		// characters, even when every part is within its own cap.
		{"aggregate size", `{"messages":[{"embed":{"title":"x","fields":[` +
			strings.Repeat(`{"name":"n","value":"`+strings.Repeat("v", maxEmbedFieldValueRunes)+`"},`, 6) +
			`{"name":"n","value":"v"}]}}]}`, "6000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.exec(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if len(f.adapter.embeds) != 0 {
		t.Fatal("no embed may be sent when validation fails")
	}
}

// TestSendMessageDecorationPlatformRules pins the platform restrictions:
// mentions are WhatsApp-only, embeds Discord-only, and a decorated message
// never folds its text into a caption.
func TestSendMessageDecorationPlatformRules(t *testing.T) {
	discord := newDecoratedFixture(t, "discord", "c1", nil)
	if _, err := discord.exec(`{"messages":[{"text":"hi <@1>","mentions":["1"]}]}`); err == nil || !strings.Contains(err.Error(), "WhatsApp feature") {
		t.Fatalf("mentions on discord: err = %v", err)
	}

	whatsapp := newDecoratedFixture(t, "whatsapp", "g1@g.us", nil)
	if _, err := whatsapp.exec(`{"messages":[{"embed":{"title":"x"}}]}`); err == nil || !strings.Contains(err.Error(), "Discord feature") {
		t.Fatalf("embed on whatsapp: err = %v", err)
	}

	// A reply plus an attachment must not become a captioned attachment: the
	// text carries the reply and the file follows uncaptioned.
	discord.write("a.png", mediaPNG)
	if _, err := discord.exec(`{"messages":[{"text":"look","files":["a.png"],"reply_to":"111"}]}`); err != nil {
		t.Fatalf("reply with file: %v", err)
	}
	if len(discord.adapter.optionTexts) != 1 {
		t.Fatalf("option texts = %+v", discord.adapter.optionTexts)
	}
	calls := discord.adapter.mediaCalls()
	if len(calls) != 1 || calls[0].media.Caption != "" {
		t.Fatalf("media calls = %+v, want one uncaptioned file", calls)
	}
}

func (f *decoratedFixture) write(name string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o644); err != nil {
		f.t.Fatalf("write %s: %v", name, err)
	}
}

// TestSendMessageWhatsAppReplyAndMentions pins the WhatsApp decorations: the
// tracked inbound message keys the quote, and mention JIDs pass through.
func TestSendMessageWhatsAppReplyAndMentions(t *testing.T) {
	inbound := InboundRef{Platform: "whatsapp", ChatID: "g1@g.us", MessageID: "M1", UserID: "u1@s.whatsapp.net"}
	f := newDecoratedFixture(t, "whatsapp", "g1@g.us", func() (InboundRef, bool) { return inbound, true })

	if _, err := f.exec(`{"messages":[{"text":"@85257309830 看一下","reply_to":"M1","mentions":["85257309830"]}]}`); err != nil {
		t.Fatalf("whatsapp decorations: %v", err)
	}
	if len(f.adapter.optionTexts) != 1 {
		t.Fatalf("option texts = %+v", f.adapter.optionTexts)
	}
	got := f.adapter.optionTexts[0]
	if got.opts.ReplyTo != "M1" || got.opts.ReplyAuthor != "u1@s.whatsapp.net" {
		t.Fatalf("opts = %+v", got.opts)
	}
	if len(got.opts.Mentions) != 1 || got.opts.Mentions[0] != "85257309830" {
		t.Fatalf("mentions = %v", got.opts.Mentions)
	}

	// "this" names the triggering message without the model knowing its id.
	if _, err := f.exec(`{"messages":[{"text":"ok","reply_to":"this"}]}`); err != nil {
		t.Fatalf("reply_to this: %v", err)
	}
	if f.adapter.optionTexts[1].opts.ReplyTo != "M1" {
		t.Fatalf("reply_to this resolved to %+v", f.adapter.optionTexts[1].opts)
	}
	// Quoting anything but the tracked inbound message is refused: WhatsApp
	// needs that message's author JID.
	if _, err := f.exec(`{"messages":[{"text":"hi","reply_to":"M2"}]}`); err == nil || !strings.Contains(err.Error(), "triggered this turn") {
		t.Fatalf("foreign quote: err = %v", err)
	}
	// A decorated message is one WhatsApp message; chunking cannot apply.
	long := strings.Repeat("x", whatsappChunkRunes+1)
	if _, err := f.exec(fmt.Sprintf(`{"messages":[{"text":%q,"reply_to":"this"}]}`, long)); err == nil || !strings.Contains(err.Error(), "one WhatsApp message") {
		t.Fatalf("decorated length: err = %v", err)
	}
	if _, err := f.exec(`{"messages":[{"text":"hi","mentions":["not a jid"]}]}`); err == nil || !strings.Contains(err.Error(), "mention") {
		t.Fatalf("bad mention: err = %v", err)
	}
	if _, err := f.exec(`{"messages":[{"mentions":["85257309830"]}]}`); err == nil || !strings.Contains(err.Error(), "no text") {
		t.Fatalf("mentions without text: err = %v", err)
	}
}
