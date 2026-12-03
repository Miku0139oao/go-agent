package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// fakeResolver implements ProfileResolver for router tests.
type fakeResolver struct {
	mu    sync.Mutex
	calls []RouteIdentity
	match func(id RouteIdentity) (*Resources, error)
}

func (f *fakeResolver) ForChat(_ context.Context, id RouteIdentity) (*Resources, func(), error) {
	f.mu.Lock()
	f.calls = append(f.calls, id)
	fn := f.match
	f.mu.Unlock()
	if fn == nil {
		return nil, func() {}, nil
	}
	res, err := fn(id)
	if err != nil {
		return nil, nil, err
	}
	return res, func() {}, nil
}

func (f *fakeResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// guestResources builds a profile bundle distinct from the fixture's primary
// resources but backed by the same store/workspace (enough for /status).
func guestResources(f *routerFixture, name string) *Resources {
	return &Resources{
		Name:            name,
		Config:          f.cfg,
		Paths:           f.paths,
		Store:           f.store,
		Memory:          f.memoryStore,
		SkillsLoader:    f.skills,
		WorkingDir:      f.workingDir,
		ProviderFactory: f.factory,
	}
}

// TestHandleMessageBindsResolvedProfile pins §3.6: a routed chat is bound to
// the resolved profile before its command runs, the resolver sees the
// adapter's route candidates, and an unmatched resolver leaves the chat
// untouched and answers nothing.
func TestHandleMessageBindsResolvedProfile(t *testing.T) {
	f := newRouterFixture(t)
	guest := guestResources(f, "guest")
	resolver := &fakeResolver{match: func(RouteIdentity) (*Resources, error) {
		return guest, nil
	}}
	f.router.profiles = resolver
	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-1"})

	f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
		Target:       Target{Platform: "discord", ChatID: "chan-1", UserID: "u1"},
		Text:         "/status",
		RouteChatIDs: []string{"chan-1"},
		RouteUserIDs: []string{"u1"},
	})

	if got := ch.boundProfile(); got != "guest" {
		t.Fatalf("bound profile = %q, want guest", got)
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolver.callCount())
	}
	resolver.mu.Lock()
	ident := resolver.calls[0]
	resolver.mu.Unlock()
	if ident.Platform != "discord" || len(ident.ChatIDs) != 1 || ident.ChatIDs[0] != "chan-1" {
		t.Fatalf("resolved identity = %+v", ident)
	}
	texts := f.adapter.sentTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "No active session yet") {
		t.Fatalf("status reply = %q", texts)
	}
	if !strings.Contains(texts[0], "Profile: guest") {
		t.Fatalf("status reply is missing the profile line: %q", texts[0])
	}

	// Retirement returns the chat to the primary resources without deleting
	// the chatState or its FIFO.
	if !f.router.RetireProfileChats(context.Background(), "guest", false) {
		t.Fatal("RetireProfileChats reported busy for an idle chat")
	}
	if got := ch.boundProfile(); got != primaryProfileName {
		t.Fatalf("bound profile after retire = %q, want %s", got, primaryProfileName)
	}
	if f.router.chatFor(Target{Platform: "discord", ChatID: "chan-1"}) != ch {
		t.Fatal("chatState was replaced by retirement")
	}
}

// TestHandleMessageDropsUnmatchedChat pins §3.5: an unmatched chat with
// on_unmatched deny gets no session, no reply and its arrival ticket skipped.
func TestHandleMessageDropsUnmatchedChat(t *testing.T) {
	f := newRouterFixture(t)
	resolver := &fakeResolver{match: func(RouteIdentity) (*Resources, error) {
		return nil, fmt.Errorf("%w (discord)", ErrRouteUnmatched)
	}}
	f.router.profiles = resolver

	f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
		Target: Target{Platform: "discord", ChatID: "chan-9", UserID: "u9"},
		Text:   "hello?",
	})
	if got := f.adapter.sentTexts(); len(got) != 0 {
		t.Fatalf("unmatched chat got replies: %q", got)
	}
	// The next message still runs: the dropped message must not wedge the FIFO.
	f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
		Target: Target{Platform: "discord", ChatID: "chan-9", UserID: "u9"},
		Text:   "/help",
	})
	texts := f.adapter.sentTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "/stop") {
		t.Fatalf("follow-up reply = %q", texts)
	}
}

// TestHandleMessageProfileUnavailableNotice pins §3.5's user-visible
// difference from Hermes: an unavailable profile is reported to the chat, at
// most once per 30 minutes, and never falls back to the primary home.
func TestHandleMessageProfileUnavailableNotice(t *testing.T) {
	f := newRouterFixture(t)
	resolver := &fakeResolver{match: func(RouteIdentity) (*Resources, error) {
		return nil, fmt.Errorf("%w: profile home missing", ErrProfileUnavailable)
	}}
	f.router.profiles = resolver
	msg := IncomingMessage{
		Target: Target{Platform: "discord", ChatID: "chan-2", UserID: "u2"},
		Text:   "hello",
	}
	f.router.HandleMessage(context.Background(), f.adapter, msg)
	f.router.HandleMessage(context.Background(), f.adapter, msg)

	texts := f.adapter.sentTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "temporarily unavailable") {
		t.Fatalf("unavailable notices = %q, want exactly one", texts)
	}
	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-2"})
	if got := ch.boundProfile(); got != primaryProfileName {
		t.Fatalf("unavailable chat was bound to %q; must fail closed", got)
	}
}

// TestHandleMessageInertCommandsSkipResolution pins §3.6: /stop, /steer and
// /help answer immediately without waiting for a profile.
func TestHandleMessageInertCommandsSkipResolution(t *testing.T) {
	f := newRouterFixture(t)
	resolver := &fakeResolver{match: func(RouteIdentity) (*Resources, error) {
		return nil, fmt.Errorf("%w: must not be consulted", ErrProfileUnavailable)
	}}
	f.router.profiles = resolver

	f.router.HandleMessage(context.Background(), f.adapter, IncomingMessage{
		Target: Target{Platform: "discord", ChatID: "chan-3", UserID: "u3"},
		Text:   "/stop",
	})
	if resolver.callCount() != 0 {
		t.Fatalf("/stop consulted the resolver (%d calls)", resolver.callCount())
	}
	texts := f.adapter.sentTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "No active turn") {
		t.Fatalf("/stop reply = %q", texts)
	}
}

// TestCommandNeedsProfileResources pins the §3.6 command split.
func TestCommandNeedsProfileResources(t *testing.T) {
	needs := []string{"/status", "/model", "/new", "/reset", "/compress", "/skills", "/memory", "/mcp", "/skill", "/btw", "/clear", "/undo", "/export", "/retry"}
	inert := []string{"/stop", "/steer", "/help", "/yolo", "/effort", "/unknown"}
	for _, cmd := range needs {
		if !commandNeedsProfileResources(cmd) {
			t.Errorf("%s: needs resources = false", cmd)
		}
	}
	for _, cmd := range inert {
		if commandNeedsProfileResources(cmd) {
			t.Errorf("%s: needs resources = true", cmd)
		}
	}
}

// TestChatIdentifierTag pins the log tag: stable per chat, not the raw id.
func TestChatIdentifierTag(t *testing.T) {
	tag := chatIdentifierTag("886912345678@s.whatsapp.net")
	if tag == "" || strings.Contains(tag, "8869") {
		t.Fatalf("tag = %q, want a short non-reversible tag", tag)
	}
	if tag != chatIdentifierTag("886912345678@s.whatsapp.net") {
		t.Fatal("tag is not stable")
	}
	if tag == chatIdentifierTag("another-chat") {
		t.Fatal("different chats share a tag")
	}
}
