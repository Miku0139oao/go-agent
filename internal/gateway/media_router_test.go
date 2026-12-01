package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// mediaMockAdapter adds MediaAdapter and MediaLimitAdapter to mockAdapter.
type mediaMockAdapter struct {
	*mockAdapter

	mediaMu sync.Mutex
	sent    []mediaSendCall
}

type mediaSendCall struct {
	target Target
	media  OutboundMedia
}

func newMediaMockAdapter(name string) *mediaMockAdapter {
	return &mediaMockAdapter{mockAdapter: newMockAdapter(name)}
}

func (a *mediaMockAdapter) SendMedia(_ context.Context, target Target, media OutboundMedia) error {
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	a.sent = append(a.sent, mediaSendCall{target: target, media: media})
	return nil
}

// MaxMediaBytes reports small limits so tests can exercise the per-kind size
// policy without allocating megabytes.
func (a *mediaMockAdapter) MaxMediaBytes(kind MediaKind) int64 {
	if kind == MediaKindImage {
		return 4096
	}
	return MaxOutboundMediaBytes
}

func (a *mediaMockAdapter) mediaCalls() []mediaSendCall {
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	return append([]mediaSendCall(nil), a.sent...)
}

var (
	_ MediaAdapter      = (*mediaMockAdapter)(nil)
	_ MediaLimitAdapter = (*mediaMockAdapter)(nil)
)

// toolsInRequest returns the tool names offered in one chat request.
func toolsInRequest(req llm.ChatRequest) map[string]bool {
	names := make(map[string]bool, len(req.Tools))
	for _, tool := range req.Tools {
		names[tool.Name] = true
	}
	return names
}

func TestRouterSendMediaToolOnlyForMediaAdapters(t *testing.T) {
	media := newMediaMockAdapter("discord")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)
	sendMessage(t, r, media, "chat-media-tools", "user-1", "hello")

	reqs := f.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded")
	}
	if !toolsInRequest(reqs[0])[tools.SendMediaToolName] {
		t.Fatalf("send_media missing from the tool set: %v", toolsInRequest(reqs[0]))
	}

	plain := newRouterFixture(t)
	plain.send("chat-plain", "hello")
	reqs = plain.provider.snapshotRequests()
	if len(reqs) == 0 {
		t.Fatal("no provider requests recorded for the plain adapter")
	}
	if toolsInRequest(reqs[0])[tools.SendMediaToolName] {
		t.Fatal("a plain adapter must not get send_media")
	}
}

func TestRouterSendMediaBindsChatTarget(t *testing.T) {
	f := newRouterFixture(t)
	media := newMediaMockAdapter("discord")
	r := f.makeRouterWith(media, 0)

	if err := os.WriteFile(filepath.Join(f.workingDir, "chart.png"), mediaPNG, 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	calls := 0
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID:        "call-1",
				Name:      tools.SendMediaToolName,
				Arguments: `{"path":"chart.png","caption":"daily"}`,
			}}}, nil
		}
		return &llm.CompletionResponse{Content: "sent"}, nil
	})

	sendMessage(t, r, media, "chat-media-send", "user-1", "send me chart.png")
	if got := media.lastText(); got != "sent" {
		t.Fatalf("final reply = %q", got)
	}

	sent := media.mediaCalls()
	if len(sent) != 1 {
		t.Fatalf("send_media calls = %d, want 1", len(sent))
	}
	call := sent[0]
	if call.target.Platform != "discord" || call.target.ChatID != "chat-media-send" {
		t.Fatalf("target = %+v", call.target)
	}
	if call.media.Filename != "chart.png" || call.media.Kind != MediaKindImage || call.media.MIMEType != "image/png" {
		t.Fatalf("media = %+v", call.media)
	}
	if call.media.Caption != "daily" {
		t.Fatalf("caption = %q", call.media.Caption)
	}
	if !bytes.Equal(call.media.Data, mediaPNG) {
		t.Fatal("sent data does not match the file")
	}
}

func TestRouterSendMediaRejectsEscapedPath(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	f := newRouterFixture(t)
	f.workingDir = workDir
	media := newMediaMockAdapter("discord")
	r := f.makeRouterWith(media, 0)

	args, err := json.Marshal(map[string]string{"path": filepath.Join("..", "outside.txt")})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := 0
	f.provider.setFn(func(context.Context, llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{
				ID:        "call-1",
				Name:      tools.SendMediaToolName,
				Arguments: string(args),
			}}}, nil
		}
		return &llm.CompletionResponse{Content: "done"}, nil
	})

	sendMessage(t, r, media, "chat-media-escape", "user-1", "send ../outside.txt")
	if got := media.lastText(); got != "done" {
		t.Fatalf("final reply = %q", got)
	}
	if len(media.mediaCalls()) != 0 {
		t.Fatal("send_media must not be called for an escaped path")
	}
	sess := f.sessionFor("chat-media-escape")
	outs := strings.Join(toolMessages(t, f.store, sess.ID), "\n")
	if !strings.Contains(outs, "outside the working directory") {
		t.Fatalf("tool output = %q, want the escape error", outs)
	}
}
