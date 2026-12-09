package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// sendFixture wires a send_message tool over fake adapters in a temp
// workspace.
type sendFixture struct {
	t        *testing.T
	tool     *sendMessageTool
	dir      string
	adapters map[string]Adapter
}

// newSendFixture creates the fixture. platforms maps an adapter name to a
// media-capable fake; use plainAdapter for a text-only one.
func newSendFixture(t *testing.T, current *Target, allowed []config.SendTargetConfig, platforms ...string) *sendFixture {
	t.Helper()
	f := &sendFixture{t: t, dir: t.TempDir(), adapters: map[string]Adapter{}}
	for _, platform := range platforms {
		f.adapters[platform] = newMediaMockAdapter(platform)
	}
	f.tool = newSendMessageTool(sendMessageConfig{
		workDir: f.dir,
		current: current,
		allowed: allowed,
		adapter: func(platform string) (Adapter, bool) {
			a, ok := f.adapters[platform]
			return a, ok
		},
		limit: func(platform string, kind MediaKind) int64 {
			if lim, ok := f.adapters[platform].(MediaLimitAdapter); ok {
				return lim.MaxMediaBytes(kind)
			}
			return MaxOutboundMediaBytes
		},
	})
	return f
}

func (f *sendFixture) write(name string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o644); err != nil {
		f.t.Fatalf("write %s: %v", name, err)
	}
}

func (f *sendFixture) exec(args string) (string, error) {
	f.t.Helper()
	return f.tool.Execute(context.Background(), json.RawMessage(args))
}

func (f *sendFixture) media(platform string) *mediaMockAdapter {
	f.t.Helper()
	media, ok := f.adapters[platform].(*mediaMockAdapter)
	if !ok {
		f.t.Fatalf("adapter %q is not media-capable", platform)
	}
	return media
}

// TestSendMessageBatchToCurrentChat pins the batch contract on the bound
// chat: text-only messages send text, a single-file message with a short text
// sends one captioned attachment, and a multi-file message sends its text
// first and then every attachment.
func TestSendMessageBatchToCurrentChat(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil, "discord")
	f.write("chart.png", mediaPNG)
	f.write("notes.csv", []byte("a,b\n1,2\n"))

	result, err := f.exec(`{"messages":[
		{"text":"first"},
		{"text":"the chart","files":["chart.png"]},
		{"text":"report and data","files":["notes.csv","chart.png"]}
	]}`)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(result, "5 message(s)") || !strings.Contains(result, "3 file attachment(s)") {
		t.Fatalf("result = %q", result)
	}

	discord := f.media("discord")
	if got := discord.sentTexts(); len(got) != 2 || got[0] != "first" || got[1] != "report and data" {
		t.Fatalf("text messages = %#v", got)
	}
	calls := discord.mediaCalls()
	if len(calls) != 3 {
		t.Fatalf("media calls = %d, want 3", len(calls))
	}
	wantCaptions := []string{"the chart", "", ""}
	wantNames := []string{"chart.png", "notes.csv", "chart.png"}
	for i, call := range calls {
		if call.media.Caption != wantCaptions[i] {
			t.Fatalf("media %d caption = %q, want %q", i, call.media.Caption, wantCaptions[i])
		}
		if call.media.Filename != wantNames[i] {
			t.Fatalf("media %d filename = %q, want %q", i, call.media.Filename, wantNames[i])
		}
		if call.target.Platform != "discord" || call.target.ChatID != "chat-1" {
			t.Fatalf("media %d target = %+v", i, call.target)
		}
	}
}

// TestSendMessageLongTextIsNotCaption pins the caption boundary: text over
// the caption limit travels as its own message and the attachment carries no
// caption.
func TestSendMessageLongTextIsNotCaption(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil, "discord")
	f.write("chart.png", mediaPNG)
	long := strings.Repeat("字", maxMediaCaptionRunes+1)

	if _, err := f.exec(`{"messages":[{"text":"` + long + `","files":["chart.png"]}]}`); err != nil {
		t.Fatalf("execute: %v", err)
	}
	discord := f.media("discord")
	if got := discord.sentTexts(); len(got) != 1 || got[0] != long {
		t.Fatalf("long text not sent as its own message: %d texts", len(got))
	}
	calls := discord.mediaCalls()
	if len(calls) != 1 || calls[0].media.Caption != "" {
		t.Fatalf("attachment carried a caption: %+v", calls)
	}

	// Exactly at the limit still rides as a caption.
	f2 := newSendFixture(t, current, nil, "discord")
	f2.write("chart.png", mediaPNG)
	exact := strings.Repeat("字", maxMediaCaptionRunes)
	if _, err := f2.exec(`{"messages":[{"text":"` + exact + `","files":["chart.png"]}]}`); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := f2.media("discord").sentTexts(); len(got) != 0 {
		t.Fatalf("caption-length text was sent separately: %#v", got)
	}
	calls = f2.media("discord").mediaCalls()
	if len(calls) != 1 || calls[0].media.Caption != exact {
		t.Fatalf("caption at the limit not attached: %+v", calls)
	}
}

// TestSendMessageTargetPolicy pins the destination rules: the bound chat
// needs no arguments, configured targets are reachable (including another
// platform), and everything else is refused with actionable advice.
func TestSendMessageTargetPolicy(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	allowed := []config.SendTargetConfig{
		{Platform: "whatsapp", ChatID: "886900000000@s.whatsapp.net"},
		{Platform: "discord", ChatID: "chat-2"},
	}
	f := newSendFixture(t, current, allowed, "discord", "whatsapp")

	// No target at all: the bound chat.
	if _, err := f.exec(`{"messages":[{"text":"hi"}]}`); err != nil {
		t.Fatalf("current chat: %v", err)
	}
	if got := f.media("discord").sentTexts(); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("current chat texts = %#v", got)
	}

	// Another platform, allow-listed.
	if _, err := f.exec(`{"platform":"WhatsApp","chat_id":"886900000000@s.whatsapp.net","messages":[{"text":"cross"}]}`); err != nil {
		t.Fatalf("allowed cross-platform target: %v", err)
	}
	if got := f.media("whatsapp").sentTexts(); len(got) != 1 || got[0] != "cross" {
		t.Fatalf("whatsapp texts = %#v", got)
	}

	// Another chat on the current platform, allow-listed.
	if _, err := f.exec(`{"chat_id":"chat-2","messages":[{"text":"second"}]}`); err != nil {
		t.Fatalf("allowed same-platform target: %v", err)
	}

	// Not allow-listed.
	_, err := f.exec(`{"chat_id":"chat-3","messages":[{"text":"nope"}]}`)
	if err == nil || !strings.Contains(err.Error(), "gateway.send_targets") || !strings.Contains(err.Error(), "discord:chat-3") {
		t.Fatalf("unlisted target error = %v", err)
	}

	// Another platform without a chat id must not fall back to the current
	// chat id.
	_, err = f.exec(`{"platform":"whatsapp","messages":[{"text":"nope"}]}`)
	if err == nil || !strings.Contains(err.Error(), "chat_id is required") {
		t.Fatalf("missing chat id error = %v", err)
	}

	// Unknown platform.
	_, err = f.exec(`{"platform":"telegram","chat_id":"1","messages":[{"text":"nope"}]}`)
	if err == nil || !strings.Contains(err.Error(), "no adapter registered") {
		t.Fatalf("unknown platform error = %v", err)
	}
}

// TestSendMessageCronSessionRequiresConfiguredTarget pins the cron-session
// shape: no bound chat, so the platform and chat must be named and
// allow-listed.
func TestSendMessageCronSessionRequiresConfiguredTarget(t *testing.T) {
	f := newSendFixture(t, nil, []config.SendTargetConfig{{Platform: "discord", ChatID: "chat-9"}}, "discord")

	_, err := f.exec(`{"messages":[{"text":"hi"}]}`)
	if err == nil || !strings.Contains(err.Error(), "platform is required") {
		t.Fatalf("no-target error = %v", err)
	}
	if _, err := f.exec(`{"platform":"discord","chat_id":"chat-9","messages":[{"text":"hi"}]}`); err != nil {
		t.Fatalf("configured target: %v", err)
	}
	if got := f.media("discord").sentTexts(); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("texts = %#v", got)
	}
}

// TestSendMessageBatchLimits pins the per-call caps; every violation must
// fail before anything is sent.
func TestSendMessageBatchLimits(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	cases := []struct {
		name string
		args string
		want string
	}{
		{"no messages", `{"messages":[]}`, "messages is required"},
		{"too many messages", `{"messages":[` + strings.Repeat(`{"text":"x"},`, maxSendMessages) + `{"text":"x"}]}`, "the limit is 10"},
		{"too many files in one message", `{"messages":[{"files":["a","b","c","d","e"]}]}`, "the limit is 4"},
		{"too many files in total", `{"messages":[
			{"files":["a","b","c","d"]},{"files":["e","f","g","h"]},{"files":["i"]}]}`, "the limit is 8"}, {"empty entry", `{"messages":[{"text":"ok"},{"text":"  "}]}`, "no text, files or embed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSendFixture(t, current, nil, "discord")
			for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
				f.write(name, []byte("x"))
			}
			_, err := f.exec(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if got := f.media("discord").sentTexts(); len(got) != 0 {
				t.Fatalf("partial send before validation finished: %#v", got)
			}
			if got := f.media("discord").mediaCalls(); len(got) != 0 {
				t.Fatalf("partial media send before validation finished: %d", len(got))
			}
		})
	}
}

// TestSendMessageValidatesAllFilesBeforeSending pins atomic validation: one
// bad path anywhere in the batch fails the whole call without sending.
func TestSendMessageValidatesAllFilesBeforeSending(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil, "discord")
	f.write("chart.png", mediaPNG)
	f.write(".env", []byte("SECRET=1"))

	_, err := f.exec(`{"messages":[{"text":"first","files":["chart.png"]},{"text":"second","files":["missing.png"]}]}`)
	if err == nil || !strings.Contains(err.Error(), "message 2") {
		t.Fatalf("missing file error = %v", err)
	}

	_, err = f.exec(`{"messages":[{"text":"first"},{"files":[".env"]}]}`)
	if err == nil || !strings.Contains(err.Error(), "sensitive file") {
		t.Fatalf("denied path error = %v", err)
	}
	if got := f.media("discord").sentTexts(); len(got) != 0 {
		t.Fatalf("sent before validation finished: %#v", got)
	}
	if got := f.media("discord").mediaCalls(); len(got) != 0 {
		t.Fatalf("media sent before validation finished: %d", len(got))
	}
}

// TestSendMessagePlainAdapterRefusesFiles pins that a text-only adapter
// refuses attachments instead of silently dropping them.
func TestSendMessagePlainAdapterRefusesFiles(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil)
	f.adapters["discord"] = newMockAdapter("discord")
	f.tool = newSendMessageTool(sendMessageConfig{
		workDir: f.dir,
		current: current,
		adapter: func(platform string) (Adapter, bool) {
			a, ok := f.adapters[platform]
			return a, ok
		},
	})
	f.write("chart.png", mediaPNG)

	_, err := f.exec(`{"messages":[{"text":"with file","files":["chart.png"]}]}`)
	if err == nil || !strings.Contains(err.Error(), "cannot send files") {
		t.Fatalf("error = %v", err)
	}
	if got := f.adapters["discord"].(*mockAdapter).sentTexts(); len(got) != 0 {
		t.Fatalf("text sent although the files were refused: %#v", got)
	}
}

// TestSendMessagePartialFailureReportsProgress pins the stop-on-error
// contract: earlier messages stay delivered, later ones are not attempted,
// and the error says how far the batch got.
func TestSendMessagePartialFailureReportsProgress(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil, "discord")
	discord := f.media("discord")
	discord.setSucceedFirst(1)
	discord.setFailSends(1)

	_, err := f.exec(`{"messages":[{"text":"one"},{"text":"two"},{"text":"three"}]}`)
	if err == nil || !strings.Contains(err.Error(), "delivered 1 message(s)") || !strings.Contains(err.Error(), "batch item 2 of 3") {
		t.Fatalf("error = %v", err)
	}
	if got := discord.sentTexts(); len(got) != 2 {
		t.Fatalf("attempted = %d messages, want 2 (the failure stops the batch)", len(got))
	}
}

// TestSendMessageDescriptionListsTargets pins that the model can discover the
// configured destinations — labels and use-for hints included — from the tool
// description.
func TestSendMessageDescriptionListsTargets(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	allowed := []config.SendTargetConfig{
		{Platform: "whatsapp", ChatID: "886900000000@s.whatsapp.net", Label: "我自己", UseFor: "私人提醒"},
		{Platform: "discord", ChatID: "chat-2"},
	}
	f := newSendFixture(t, current, allowed, "discord", "whatsapp")
	desc := f.tool.Description()
	for _, want := range []string{`"我自己"`, "whatsapp:886900000000@s.whatsapp.net", "私人提醒", "discord:chat-2", "current chat", "Markdown"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description missing %q: %q", want, desc)
		}
	}
}

// TestSendMessageLabelTarget pins label addressing: to resolves a configured
// label case-insensitively, cannot be combined with platform/chat_id, and
// fails clearly for unknown or ambiguous labels.
func TestSendMessageLabelTarget(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	allowed := []config.SendTargetConfig{
		{Platform: "whatsapp", ChatID: "886900000000@s.whatsapp.net", Label: " Personal "},
	}
	f := newSendFixture(t, current, allowed, "discord", "whatsapp")

	if _, err := f.exec(`{"to":"personal","messages":[{"text":"hi"}]}`); err != nil {
		t.Fatalf("label target: %v", err)
	}
	if got := f.media("whatsapp").sentTexts(); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("whatsapp texts = %#v", got)
	}

	if _, err := f.exec(`{"to":"personal","platform":"discord","messages":[{"text":"hi"}]}`); err == nil {
		t.Fatal("to combined with platform was accepted")
	}
	_, err := f.exec(`{"to":"nope","messages":[{"text":"hi"}]}`)
	if err == nil || !strings.Contains(err.Error(), "no configured destination is labeled") {
		t.Fatalf("unknown label error = %v", err)
	}

	// Config validation rejects duplicate labels, but a hand-built tool (or a
	// profile config that changed under a live session) must still fail
	// closed instead of guessing.
	ambiguous := []config.SendTargetConfig{
		{Platform: "discord", ChatID: "chat-2", Label: "ops"},
		{Platform: "whatsapp", ChatID: "886900000000@s.whatsapp.net", Label: "OPS"},
	}
	f2 := newSendFixture(t, current, ambiguous, "discord", "whatsapp")
	_, err = f2.exec(`{"to":"ops","messages":[{"text":"hi"}]}`)
	if err == nil || !strings.Contains(err.Error(), "matches 2 destinations") {
		t.Fatalf("ambiguous label error = %v", err)
	}
	if len(f2.media("discord").sentTexts()) != 0 || len(f2.media("whatsapp").sentTexts()) != 0 {
		t.Fatal("ambiguous label sent something")
	}
}

// TestRouterRegistersSendMessageTool pins the gateway wiring: a chat session
// over a media-capable adapter sees send_message alongside send_media.
func TestRouterRegistersSendMessageTool(t *testing.T) {
	media := newMediaMockAdapter("discord")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)
	sendMessage(t, r, media, "chat-send-tools", "user-1", "hello")

	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded")
	}
	requested := toolsInRequest(reqs[0])
	if !requested[tools.SendMessageToolName] {
		t.Fatalf("send_message missing from the tool set: %v", requested)
	}
}

// TestGatewaySendToolsRequiresTargets pins the non-chat provider used by
// cron agent turns: no configured targets means no tool at all, and a
// configured one is callable.
func TestGatewaySendToolsRequiresTargets(t *testing.T) {
	f := newRouterFixture(t)
	r := f.makeRouterWith(newMediaMockAdapter("discord"), 0)
	other := newMediaMockAdapter("whatsapp")
	r.RegisterAdapter(other)

	if toolsForGateway := r.GatewaySendTools(f.workingDir); len(toolsForGateway) != 0 {
		t.Fatalf("tools = %d without send targets, want none", len(toolsForGateway))
	}

	// The router reads send targets from its primary config.
	f.cfg.Gateway.SendTargets = []config.SendTargetConfig{{Platform: "whatsapp", ChatID: "886900000000@s.whatsapp.net"}}
	toolsForGateway := r.GatewaySendTools(f.workingDir)
	if len(toolsForGateway) != 1 || toolsForGateway[0].Name() != tools.SendMessageToolName {
		t.Fatalf("tools = %v", toolsForGateway)
	}
	if _, err := toolsForGateway[0].Execute(context.Background(),
		json.RawMessage(`{"platform":"whatsapp","chat_id":"886900000000@s.whatsapp.net","messages":[{"text":"from cron"}]}`)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := other.sentTexts(); len(got) != 1 || got[0] != "from cron" {
		t.Fatalf("whatsapp texts = %#v", got)
	}
}

// TestSendMessageBoundWhatsAppChat pins the WhatsApp shape of the bound-chat
// default: a JID target, an image attachment classified from content, and the
// short text riding as its caption.
func TestSendMessageBoundWhatsAppChat(t *testing.T) {
	jid := "886912345678@s.whatsapp.net"
	current := &Target{Platform: "whatsapp", ChatID: jid}
	f := newSendFixture(t, current, nil, "whatsapp")
	f.write("chart.png", mediaPNG)

	if _, err := f.exec(`{"messages":[{"text":"今日圖表","files":["chart.png"]}]}`); err != nil {
		t.Fatalf("execute: %v", err)
	}
	whatsapp := f.media("whatsapp")
	if got := whatsapp.sentTexts(); len(got) != 0 {
		t.Fatalf("caption rode as a separate message: %#v", got)
	}
	calls := whatsapp.mediaCalls()
	if len(calls) != 1 {
		t.Fatalf("media calls = %d, want 1", len(calls))
	}
	if calls[0].target.Platform != "whatsapp" || calls[0].target.ChatID != jid {
		t.Fatalf("target = %+v", calls[0].target)
	}
	if calls[0].media.Kind != MediaKindImage || calls[0].media.Caption != "今日圖表" {
		t.Fatalf("media = kind %q caption %q", calls[0].media.Kind, calls[0].media.Caption)
	}
}

// TestSendMessagePerPlatformFileLimits pins that the destination platform's
// per-kind limit is enforced by the loader: an image over the platform's image
// cap is refused before sending, while a smaller one passes.
func TestSendMessagePerPlatformFileLimits(t *testing.T) {
	jid := "886912345678@s.whatsapp.net"
	current := &Target{Platform: "whatsapp", ChatID: jid}
	f := newSendFixture(t, current, nil, "whatsapp") // mock image limit: 4096 bytes
	f.write("small.png", mediaPNG)
	f.write("big.png", append(append([]byte{}, mediaPNG...), make([]byte, 5000)...))

	_, err := f.exec(`{"messages":[{"text":"big","files":["big.png"]}]}`)
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized image error = %v", err)
	}
	if got := f.media("whatsapp").mediaCalls(); len(got) != 0 {
		t.Fatalf("oversized image reached the adapter: %d call(s)", len(got))
	}

	if _, err := f.exec(`{"messages":[{"text":"small","files":["small.png"]}]}`); err != nil {
		t.Fatalf("image under the limit: %v", err)
	}
	if got := f.media("whatsapp").mediaCalls(); len(got) != 1 {
		t.Fatalf("media calls = %d, want 1", len(got))
	}
}

// TestMediaLimitForRealAdapters pins that the tool's limit source consults the
// real adapters: Discord's 8 MiB, WhatsApp's per-kind image/document caps, and
// the hard fallback for unknown platforms.
func TestMediaLimitForRealAdapters(t *testing.T) {
	f := newRouterFixture(t)
	r := f.makeRouterWith(nil, 0)
	r.RegisterAdapter(NewDiscordAdapter(config.DiscordConfig{}, ""))
	r.RegisterAdapter(NewWhatsAppAdapter(config.WhatsAppConfig{}, ""))

	if got := r.mediaLimitFor("discord", MediaKindImage); got != discordMaxMediaBytes {
		t.Fatalf("discord image limit = %d, want %d", got, discordMaxMediaBytes)
	}
	if got := r.mediaLimitFor("whatsapp", MediaKindImage); got != maxWhatsAppImageBytes {
		t.Fatalf("whatsapp image limit = %d, want %d", got, maxWhatsAppImageBytes)
	}
	if got := r.mediaLimitFor("whatsapp", MediaKindFile); got != maxWhatsAppFileBytes {
		t.Fatalf("whatsapp file limit = %d, want %d", got, maxWhatsAppFileBytes)
	}
	if got := r.mediaLimitFor("unknown", MediaKindFile); got != MaxOutboundMediaBytes {
		t.Fatalf("unknown platform limit = %d, want the hard cap %d", got, MaxOutboundMediaBytes)
	}
}

// TestRouterRegistersSendMessageToolWhatsApp pins the same registration for a
// WhatsApp chat session: both supported platforms see the tool.
func TestRouterRegistersSendMessageToolWhatsApp(t *testing.T) {
	media := newMediaMockAdapter("whatsapp")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)
	sendMessage(t, r, media, "886912345678@s.whatsapp.net", "user-1", "hello")

	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded")
	}
	if requested := toolsInRequest(reqs[0]); !requested[tools.SendMessageToolName] {
		t.Fatalf("send_message missing from the tool set: %v", requested)
	}
}
