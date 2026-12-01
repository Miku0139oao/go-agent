package tui

import (
	"bytes"
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

func altPress(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Mod: tea.ModAlt} }

// pasteImage drives Alt+V with the fake clipboard reader installed and applies
// the resulting message, returning the pasted part.
func pasteImage(t *testing.T, m *Model) llm.ImagePart {
	t.Helper()
	_, cmd := m.Update(altPress('v'))
	if cmd == nil {
		t.Fatal("alt+v returned no command")
	}
	msg := cmd()
	paste, ok := msg.(pasteImageMsg)
	if !ok {
		t.Fatalf("alt+v command produced %T, want pasteImageMsg", msg)
	}
	if paste.err != nil {
		t.Fatalf("clipboard read: %v", paste.err)
	}
	_, _ = m.Update(msg)
	return paste.part
}

func TestAltVPasteAttachesImageAndShowsChip(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	m := NewModel(context.Background(), env.opts)
	want := llm.ImagePart{
		MIMEType: "image/png",
		Filename: "shot.png",
		Data:     bytes.Repeat([]byte{7}, 2048),
	}
	m.readClipboardImage = func(context.Context) (llm.ImagePart, error) { return want, nil }

	pasteImage(t, m)

	if len(m.pendingImages) != 1 || m.pendingImages[0].Filename != "shot.png" {
		t.Fatalf("pendingImages = %+v", m.pendingImages)
	}
	view := viewContent(m)
	if !strings.Contains(view, "1 image · alt+x clear") {
		t.Fatalf("composer chip missing from view:\n%s", view)
	}
	if !strings.Contains(view, "attached shot.png (2.0 KB)") {
		t.Fatalf("toast missing from view:\n%s", view)
	}
}

func TestAltXClearsPendingAttachments(t *testing.T) {
	env := newTestEnv(t, &mockProvider{})
	m := NewModel(context.Background(), env.opts)
	m.readClipboardImage = func(context.Context) (llm.ImagePart, error) {
		return llm.ImagePart{MIMEType: "image/png", Filename: "cat.png", Data: []byte{1, 2, 3}}, nil
	}
	pasteImage(t, m)

	_, _ = m.Update(altPress('x'))

	if len(m.pendingImages) != 0 {
		t.Fatalf("pendingImages after alt+x = %+v", m.pendingImages)
	}
	if view := viewContent(m); strings.Contains(view, "alt+x clear") {
		t.Fatalf("attachment chip survived alt+x:\n%s", view)
	}
}

// TestImageOnlySubmitSendsImageToProvider pins the grok-style behavior: a
// pasted image with no text is a valid prompt, the transcript shows a marker
// instead of bytes, and the provider receives the image on the live message.
func TestImageOnlySubmitSendsImageToProvider(t *testing.T) {
	provider := &mockProvider{replies: []func(llm.ChatRequest) *llm.CompletionResponse{textReply("I see a red dot.")}}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	m.readClipboardImage = func(context.Context) (llm.ImagePart, error) {
		return llm.ImagePart{MIMEType: "image/png", Filename: "shot.png", Data: []byte{9, 9, 9, 9}}, nil
	}
	pasteImage(t, m)

	if cmd := m.submit(); cmd == nil {
		t.Fatal("image-only submit was rejected")
	}
	drainTurn(t, m)

	if len(m.pendingImages) != 0 {
		t.Fatalf("pendingImages not cleared on submit: %+v", m.pendingImages)
	}
	view := viewContent(m)
	if !strings.Contains(view, "[attached image: shot.png]") {
		t.Fatalf("transcript missing attachment marker:\n%s", view)
	}

	req := provider.lastRequest(t)
	var lastUser *llm.Message
	for i := range req.Messages {
		if req.Messages[i].Role == llm.RoleUser {
			lastUser = &req.Messages[i]
		}
	}
	if lastUser == nil {
		t.Fatal("provider received no user message")
	}
	if len(lastUser.Images) != 1 || lastUser.Images[0].Filename != "shot.png" {
		t.Fatalf("live user message images = %+v", lastUser.Images)
	}
}

// TestImageSubmitWithoutSessionKeepsAttachment ensures a failed submit (no
// runner attached) doesn't silently discard the pasted image.
func TestImageSubmitWithoutSessionKeepsAttachment(t *testing.T) {
	m := NewModel(context.Background(), Options{})
	m.readClipboardImage = func(context.Context) (llm.ImagePart, error) {
		return llm.ImagePart{MIMEType: "image/png", Filename: "shot.png", Data: []byte{1}}, nil
	}
	pasteImage(t, m)

	m.submit()

	if len(m.pendingImages) != 1 {
		t.Fatalf("pendingImages after failed submit = %+v", m.pendingImages)
	}
	if view := viewContent(m); !strings.Contains(view, "no active session") {
		t.Fatalf("missing no-session notice:\n%s", view)
	}
}

func TestSlashCommandRejectsPendingImages(t *testing.T) {
	provider := &mockProvider{}
	env := newTestEnv(t, provider)
	m := NewModel(context.Background(), env.opts)
	m.readClipboardImage = func(context.Context) (llm.ImagePart, error) {
		return llm.ImagePart{MIMEType: "image/png", Filename: "shot.png", Data: []byte{1}}, nil
	}
	pasteImage(t, m)
	typeKeys(m, "/status")

	m.submit()

	if len(m.pendingImages) != 1 {
		t.Fatalf("rejected submit must keep the attachment; pendingImages = %+v", m.pendingImages)
	}
	if view := viewContent(m); !strings.Contains(view, "slash commands can't carry image attachments") {
		t.Fatalf("missing rejection notice:\n%s", view)
	}
	if provider.calls != 0 {
		t.Fatalf("slash+image submit reached the provider %d times", provider.calls)
	}
}
