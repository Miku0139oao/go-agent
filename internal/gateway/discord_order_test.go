package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	disgoevents "github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// discordEvent builds a minimal authorized message event for onMessageCreate.
func discordEvent(id int64, channel snowflake.ID, user snowflake.ID, text string, atts ...discord.Attachment) *disgoevents.MessageCreate {
	return &disgoevents.MessageCreate{GenericMessage: &disgoevents.GenericMessage{
		MessageID: snowflake.ID(id),
		ChannelID: channel,
		Message: discord.Message{
			ID:          snowflake.ID(id),
			ChannelID:   channel,
			Author:      discord.User{ID: user, Username: "alice"},
			Content:     text,
			Attachments: atts,
			CreatedAt:   time.Now(),
		},
	}}
}

// TestDiscordSameChannelDispatchFollowsSendOrder reproduces the overtaking
// race one layer above the router: the first message's attachment download is
// still running when the second message is fully handled, and the second must
// not reach the callback first.
func TestDiscordSameChannelDispatchFollowsSendOrder(t *testing.T) {
	downloadStarted := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case downloadStarted <- struct{}{}:
		default:
		}
		<-releaseCh
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNG)
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()
	a.started = true
	a.runCtx = context.Background()

	var mu sync.Mutex
	var got []string
	a.onMessage = func(_ context.Context, m IncomingMessage) {
		mu.Lock()
		got = append(got, m.Text)
		mu.Unlock()
	}
	defer a.wg.Wait()
	defer release()

	mime := "image/png"
	first := discordEvent(1, 7777, 42, "first image", discord.Attachment{
		URL: srv.URL + "/slow.png", Filename: "slow.png",
		ContentType: &mime, Size: len(testPNG),
	})
	second := discordEvent(2, 7777, 42, "second message")

	a.onMessageCreate(first)
	select {
	case <-downloadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("attachment download never started")
	}
	a.onMessageCreate(second)

	// The second message has no attachment and would reach the callback at
	// once without the channel FIFO.
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	before := len(got)
	mu.Unlock()
	if before != 0 {
		t.Fatalf("dispatch while the earlier message was still downloading: %v", got)
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d message(s) dispatched after release", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if got[0] != "first image" || got[1] != "second message" {
		t.Fatalf("dispatch order = %v, want send order", got)
	}
}

// TestDiscordDroppedMessageReleasesTicket pins that a message dropped before
// dispatch (here, empty text) does not stall its channel's later messages.
func TestDiscordDroppedMessageReleasesTicket(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	var got []string
	a.onMessage = func(_ context.Context, m IncomingMessage) { got = append(got, m.Text) }

	// Not started: dispatch runs synchronously on this goroutine.
	a.onMessageCreate(discordEvent(1, 7777, 42, ""))
	done := make(chan struct{})
	go func() {
		a.onMessageCreate(discordEvent(2, 7777, 42, "hello"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a dropped message stalled the channel queue")
	}
	if len(got) != 1 || got[0] != "hello" {
		t.Fatalf("dispatched = %v, want [hello]", got)
	}
}

// TestDiscordSlashCommandBypassesChannelOrder pins that /stop is not queued
// behind an earlier message's attachment work: the router answers commands
// immediately and skips its own arrival slot, and the adapter must do the same.
func TestDiscordSlashCommandBypassesChannelOrder(t *testing.T) {
	started := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-releaseCh
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNG)
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()
	a.started = true
	a.runCtx = context.Background()

	var mu sync.Mutex
	var got []string
	a.onMessage = func(_ context.Context, m IncomingMessage) {
		mu.Lock()
		got = append(got, m.Text)
		mu.Unlock()
	}
	defer a.wg.Wait()
	defer release()

	mime := "image/png"
	a.onMessageCreate(discordEvent(1, 7777, 42, "first", discord.Attachment{
		URL: srv.URL + "/slow.png", Filename: "slow.png",
		ContentType: &mime, Size: len(testPNG),
	}))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("attachment download never started")
	}
	a.onMessageCreate(discordEvent(2, 7777, 42, "/stop"))

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		sawStop := len(got) > 0 && got[0] == "/stop"
		mu.Unlock()
		if sawStop {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slash command queued behind the download: %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
}

// TestDiscordSteerCommandKeepsChannelOrder pins that only /stop bypasses the
// channel queue: /steer can become a turn when no turn is active, so it must
// wait behind an earlier message that is still downloading and not run ahead
// of it.
func TestDiscordSteerCommandKeepsChannelOrder(t *testing.T) {
	started := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-releaseCh
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNG)
	}))
	defer srv.Close()

	a := NewDiscordAdapter(config.DiscordConfig{AllowedUserIDs: []string{"42"}}, "token")
	a.botUserID = "999"
	a.allowAnyImageHostForTest = true
	a.httpClient = srv.Client()
	a.started = true
	a.runCtx = context.Background()

	var mu sync.Mutex
	var got []string
	a.onMessage = func(_ context.Context, m IncomingMessage) {
		mu.Lock()
		got = append(got, m.Text)
		mu.Unlock()
	}
	defer a.wg.Wait()
	defer release()

	mime := "image/png"
	a.onMessageCreate(discordEvent(1, 7777, 42, "first", discord.Attachment{
		URL: srv.URL + "/slow.png", Filename: "slow.png",
		ContentType: &mime, Size: len(testPNG),
	}))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("attachment download never started")
	}
	a.onMessageCreate(discordEvent(2, 7777, 42, "/steer be concise"))

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	before := len(got)
	mu.Unlock()
	if before != 0 {
		t.Fatalf("slash command overtook the downloading message: %v", got)
	}

	release()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d message(s) dispatched after release", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if got[0] != "first" || got[1] != "/steer be concise" {
		t.Fatalf("dispatch order = %v, want send order", got)
	}
}
