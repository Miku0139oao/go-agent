package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/redact"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// orderedMockAdapter records SendText and SendMedia calls in one interleaved
// event log so tests can pin the platform-level order, and can fail a chosen
// event.
type orderedMockAdapter struct {
	name string

	mu      sync.Mutex
	events  []string
	failAt  int // 1-based event index to fail; 0 never fails
	failErr error
}

func (a *orderedMockAdapter) Name() string { return a.name }

func (a *orderedMockAdapter) Start(ctx context.Context, _ func(context.Context, IncomingMessage)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (a *orderedMockAdapter) SendTyping(context.Context, Target) error { return nil }

func (a *orderedMockAdapter) RequestApproval(context.Context, Target, tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	return tools.DecisionDeny, nil
}

func (a *orderedMockAdapter) Stop(context.Context) error { return nil }

func (a *orderedMockAdapter) record(event string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, event)
	if a.failAt > 0 && len(a.events) == a.failAt {
		if a.failErr != nil {
			return a.failErr
		}
		return errors.New("mock: send failed")
	}
	return nil
}

func (a *orderedMockAdapter) SendText(_ context.Context, _ Target, text string) error {
	return a.record("text:" + text)
}

func (a *orderedMockAdapter) SendMedia(_ context.Context, _ Target, media OutboundMedia) error {
	return a.record("media:" + media.Filename + ":" + media.Caption)
}

func (a *orderedMockAdapter) snapshotEvents() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.events...)
}

var _ Adapter = (*orderedMockAdapter)(nil)

func newOrderedSendTool(t *testing.T, adapter *orderedMockAdapter) *sendMessageTool {
	t.Helper()
	return newSendMessageTool(sendMessageConfig{
		workDir: t.TempDir(),
		current: &Target{Platform: adapter.name, ChatID: "chat-1"},
		adapter: func(platform string) (Adapter, bool) {
			if platform == adapter.name {
				return adapter, true
			}
			return nil, false
		},
	})
}

func (f *orderedMockAdapter) write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// TestSendMessageDeliveryOrder pins the exact platform-level call order of a
// mixed batch: text, then that message's attachments, then the next message.
func TestSendMessageDeliveryOrder(t *testing.T) {
	adapter := &orderedMockAdapter{name: "discord"}
	tool := newOrderedSendTool(t, adapter)
	adapter.write(t, tool.cfg.workDir, "chart.png", mediaPNG)
	adapter.write(t, tool.cfg.workDir, "notes.csv", []byte("a,b\n1,2\n"))

	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"messages":[
		{"text":"first"},
		{"text":"the chart","files":["chart.png"]},
		{"text":"report and data","files":["notes.csv","chart.png"]}
	]}`)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := []string{
		"text:first",
		"media:chart.png:the chart",
		"text:report and data",
		"media:notes.csv:",
		"media:chart.png:",
	}
	if got := adapter.snapshotEvents(); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %#v, want %#v", got, want)
	}
}

// TestSendMessageMediaFailureStopsBatch pins stop-on-error on the attachment
// path: the text and earlier files are delivered, the failing file aborts the
// batch, later messages are not attempted, and the progress count is exact.
func TestSendMessageMediaFailureStopsBatch(t *testing.T) {
	adapter := &orderedMockAdapter{name: "discord", failAt: 3, failErr: errors.New("upload refused")}
	tool := newOrderedSendTool(t, adapter)
	adapter.write(t, tool.cfg.workDir, "x.png", mediaPNG)
	adapter.write(t, tool.cfg.workDir, "y.png", mediaPNG)

	_, err := tool.Execute(context.Background(), json.RawMessage(`{"messages":[
		{"text":"a","files":["x.png","y.png"]},
		{"text":"b"}
	]}`))
	if err == nil || !strings.Contains(err.Error(), "delivered 2 message(s)") || !strings.Contains(err.Error(), "batch item 1 of 2") {
		t.Fatalf("error = %v", err)
	}
	want := []string{"text:a", "media:x.png:", "media:y.png:"}
	if got := adapter.snapshotEvents(); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %#v, want %#v (later messages must not be attempted)", got, want)
	}
}

// TestSendMessageRedactsSecrets pins that message text — caption path included
// — goes through the shared redactor, matching every other outbound path.
func TestSendMessageRedactsSecrets(t *testing.T) {
	const secret = "send-message-secret-value-4242"
	redact.RegisterSecret(secret)

	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, nil, "discord")
	f.write("chart.png", mediaPNG)

	if _, err := f.exec(`{"messages":[{"text":"the key is ` + secret + `"},{"text":"k=` + secret + `","files":["chart.png"]}]}`); err != nil {
		t.Fatalf("execute: %v", err)
	}
	discord := f.media("discord")
	for _, text := range discord.sentTexts() {
		if strings.Contains(text, secret) || !strings.Contains(text, redact.Placeholder) {
			t.Fatalf("text not redacted: %q", text)
		}
	}
	calls := discord.mediaCalls()
	if len(calls) != 1 || strings.Contains(calls[0].media.Caption, secret) || !strings.Contains(calls[0].media.Caption, redact.Placeholder) {
		t.Fatalf("caption not redacted: %+v", calls)
	}
}

// TestSendMessageFileAsOverride pins the per-file as argument: an image over
// the platform's image cap can still go as a document, and an invalid as value
// is refused.
func TestSendMessageFileAsOverride(t *testing.T) {
	current := &Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net"}
	f := newSendFixture(t, current, nil, "whatsapp") // mock image cap: 4096 bytes
	big := append(append([]byte{}, mediaPNG...), make([]byte, 5000)...)
	f.write("big.png", big)

	if _, err := f.exec(`{"messages":[{"files":[{"path":"big.png","as":"file"}]}]}`); err != nil {
		t.Fatalf("as=file: %v", err)
	}
	calls := f.media("whatsapp").mediaCalls()
	if len(calls) != 1 || calls[0].media.Kind != MediaKindFile {
		t.Fatalf("kind = %q, want file", calls[0].media.Kind)
	}

	if _, err := f.exec(`{"messages":[{"files":[{"path":"big.png","as":"document"}]}]}`); err == nil {
		t.Fatal("invalid as value accepted")
	}
}

// TestSendMessageRejectsUnknownArguments pins strict argument decoding: a
// misspelled destination field must fail the call instead of silently falling
// back to the current chat.
func TestSendMessageRejectsUnknownArguments(t *testing.T) {
	current := &Target{Platform: "discord", ChatID: "chat-1"}
	f := newSendFixture(t, current, []config.SendTargetConfig{{Platform: "discord", ChatID: "chat-2"}}, "discord")
	f.write("a.png", mediaPNG)

	_, err := f.exec(`{"channel_id":"chat-2","messages":[{"text":"private"}]}`)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown top-level field error = %v", err)
	}
	_, err = f.exec(`{"messages":[{"files":[{"path":"a.png","aas":"file"}]}]}`)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown file-object field error = %v", err)
	}
	if got := f.media("discord").sentTexts(); len(got) != 0 {
		t.Fatalf("a call with unknown fields sent something: %#v", got)
	}
	if got := f.media("discord").mediaCalls(); len(got) != 0 {
		t.Fatalf("a call with unknown fields sent media: %d", len(got))
	}
}

// TestSendMessageSchemaMatchesSessionShape pins the schema text: a chat
// session advertises the current-chat defaults, a cron session (no current
// chat) requires a named destination.
func TestSendMessageSchemaMatchesSessionShape(t *testing.T) {
	chat := newSendFixture(t, &Target{Platform: "discord", ChatID: "chat-1"}, nil, "discord")
	props := chat.tool.ParametersSchema()["properties"].(map[string]any)
	if desc := props["platform"].(map[string]any)["description"].(string); !strings.Contains(desc, "Defaults to the current chat") {
		t.Fatalf("chat platform description = %q", desc)
	}

	cron := newSendFixture(t, nil, []config.SendTargetConfig{{Platform: "discord", ChatID: "chat-9"}}, "discord")
	props = cron.tool.ParametersSchema()["properties"].(map[string]any)
	if desc := props["platform"].(map[string]any)["description"].(string); !strings.Contains(desc, "Required") {
		t.Fatalf("cron platform description = %q", desc)
	}
	if desc := props["chat_id"].(map[string]any)["description"].(string); !strings.Contains(desc, "Required") {
		t.Fatalf("cron chat_id description = %q", desc)
	}
}

// TestSendMessageDescriptionListsEveryTarget pins that the destination
// catalog is not silently truncated: the 13th configured label is visible and
// addressable too.
func TestSendMessageDescriptionListsEveryTarget(t *testing.T) {
	var allowed []config.SendTargetConfig
	for i := 0; i < 13; i++ {
		allowed = append(allowed, config.SendTargetConfig{
			Platform: "discord",
			ChatID:   "chat-" + strconv.Itoa(i),
			Label:    "label-" + strconv.Itoa(i),
			UseFor:   "purpose-" + strconv.Itoa(i),
		})
	}
	f := newSendFixture(t, &Target{Platform: "discord", ChatID: "chat-1"}, allowed, "discord")
	desc := f.tool.Description()
	if !strings.Contains(desc, "label-12") || !strings.Contains(desc, "purpose-12") {
		t.Fatalf("description dropped the 13th destination: %q", desc)
	}

	if _, err := f.exec(`{"to":"label-12","messages":[{"text":"hi"}]}`); err != nil {
		t.Fatalf("13th label: %v", err)
	}
	if got := f.media("discord").sentTexts(); len(got) != 1 {
		t.Fatalf("texts = %#v", got)
	}
}
