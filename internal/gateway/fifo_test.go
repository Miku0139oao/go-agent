package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

// TestChatFIFOOrdersWaiters pins the core of send-order execution: tickets
// wait in ticket order, not in whatever order their goroutines call Wait.
func TestChatFIFOOrdersWaiters(t *testing.T) {
	var f chatFIFO
	t0 := f.take()
	t1 := f.take()
	order := make(chan uint64, 2)
	go func() { f.wait(t1); order <- t1; f.done(t1) }()
	go func() { f.wait(t0); order <- t0; f.done(t0) }()
	for _, want := range []uint64{t0, t1} {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("ticket %d proceeded before %d", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("ticket %d never proceeded", want)
		}
	}
}

// TestChatFIFOSkipBetweenTurns pins slash-command bypass: a skipped ticket is
// passed over when serving reaches it, in order, without stalling the queue.
func TestChatFIFOSkipBetweenTurns(t *testing.T) {
	var f chatFIFO
	t0 := f.take()
	t1 := f.take() // a /stop between two turns
	t2 := f.take()
	f.skip(t1) // the command answered immediately

	proceeded := make(chan struct{}, 1)
	go func() { f.wait(t2); close(proceeded); f.done(t2) }()

	f.wait(t0)
	select {
	case <-proceeded:
		t.Fatal("later turn ran before the current turn finished")
	default:
	}
	f.done(t0) // must advance over the skipped t1
	select {
	case <-proceeded:
	case <-time.After(2 * time.Second):
		t.Fatal("skipped ticket stalled the queue")
	}
}

// TestHandleMessageTurnsRunInArrivalOrder reproduces the double-send race: the
// later message's goroutine starts first, but the earlier message's turn must
// still run first.
func TestHandleMessageTurnsRunInArrivalOrder(t *testing.T) {
	f := newRouterFixture(t)
	r := f.makeRouter(f.adapter)

	var mu sync.Mutex
	var prompts []string
	release := make(chan struct{})
	f.provider.setFn(func(_ context.Context, req llm.ChatRequest) (*llm.CompletionResponse, error) {
		mu.Lock()
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == llm.RoleUser {
				prompts = append(prompts, req.Messages[i].Content)
				break
			}
		}
		first := len(prompts) == 1
		mu.Unlock()
		if first {
			<-release // hold the first turn open
		}
		return &llm.CompletionResponse{Content: "ok"}, nil
	})

	ch := r.chatFor(Target{Platform: "discord", ChatID: "chat-fifo"})
	tA := ch.arrival.take()
	tB := ch.arrival.take()

	send := func(ticket uint64, text string) {
		go r.HandleMessage(context.Background(), f.adapter, IncomingMessage{
			ID:         "m-" + text,
			Target:     Target{Platform: "discord", ChatID: "chat-fifo", UserID: "user-1"},
			Text:       text,
			IsDM:       true,
			Timestamp:  time.Now(),
			arrival:    ticket,
			hasArrival: true,
		})
	}
	// The later message's goroutine starts first; the earlier one follows.
	send(tB, "second message")
	time.Sleep(10 * time.Millisecond)
	send(tA, "first message")

	waitPrompts := func(n int) []string {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			if len(prompts) >= n {
				out := append([]string(nil), prompts...)
				mu.Unlock()
				return out
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("timed out waiting for %d prompts; got %v", n, prompts)
		return nil
	}

	got := waitPrompts(1)
	if !strings.Contains(got[0], "first message") {
		t.Fatalf("first turn prompt = %q, want the earlier message", got[0])
	}
	mu.Lock()
	if len(prompts) != 1 {
		mu.Unlock()
		t.Fatalf("later message ran before the first turn finished: %v", prompts)
	}
	mu.Unlock()

	close(release)
	got = waitPrompts(2)
	if !strings.Contains(got[1], "second message") {
		t.Fatalf("second turn prompt = %q, want the later message", got[1])
	}
}

// TestTryParseTextReplyWithoutPendingApproval pins that ordinary chat which
// happens to look like an approval answer reaches the agent.
func TestTryParseTextReplyWithoutPendingApproval(t *testing.T) {
	b := NewApprovalBroker(2 * time.Second)
	for _, text := range []string{"yes", "no thanks", "approve ab12", "always check logs"} {
		if handled, _ := b.TryParseTextReply(text, testApprovalScope("chan-1", "user-a")); handled {
			t.Fatalf("%q was swallowed as an approval with nothing pending", text)
		}
	}
}

// TestChatFIFOSkipWakesParkedWaiter pins that skip is the call that advances
// serving to a parked ticket and must broadcast: a dropped message (or a slash
// command) releases its slot and wakes the next waiter.
func TestChatFIFOSkipWakesParkedWaiter(t *testing.T) {
	var f chatFIFO
	t0 := f.take()
	t1 := f.take()

	proceeded := make(chan struct{})
	go func() {
		f.wait(t1)
		close(proceeded)
	}()

	// Wait until the goroutine is parked inside wait.
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		parked := f.waiters
		f.mu.Unlock()
		if parked > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter never parked")
		}
		time.Sleep(time.Millisecond)
	}

	f.skip(t0)
	select {
	case <-proceeded:
	case <-time.After(2 * time.Second):
		t.Fatal("skip did not wake the parked waiter")
	}
}

// TestRetryWaitsForEarlierTurn pins that /retry's re-run is ordered like a
// turn. The slash path skips the message's own arrival ticket, so without a
// fresh ticket inside commandRetry the retried turn could undo and re-run
// before an earlier message that was sent first but whose turn is still
// queued — retrying the wrong prompt.
func TestRetryWaitsForEarlierTurn(t *testing.T) {
	f := newRouterFixture(t)
	f.provider.setFn(textReply("done"))
	f.send("chat-retry-order", "hello")

	ch := f.chatState("chat-retry-order")
	earlier := ch.arrival.take() // earlier message stamped but not served yet

	done := make(chan struct{})
	go func() {
		f.send("chat-retry-order", "/retry")
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("/retry ran before the earlier message finished")
	case <-time.After(150 * time.Millisecond):
	}
	ch.arrival.done(earlier)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("/retry never proceeded after the earlier message finished")
	}
}
