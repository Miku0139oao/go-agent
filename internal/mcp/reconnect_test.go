package mcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// TestReconnectAttemptIsBounded pins the per-attempt timeout: a server that
// accepts the dial and then hangs must not pin the reconnect loop forever.
func TestReconnectAttemptIsBounded(t *testing.T) {
	m := NewManager()
	m.reconnectBase = time.Millisecond
	m.reconnectTimeout = 30 * time.Millisecond
	var attempts atomic.Int32
	m.dialFunc = func(ctx context.Context, _ ServerConfig) (*serverConn, error) {
		attempts.Add(1)
		<-ctx.Done() // hang until the attempt context expires
		return nil, ctx.Err()
	}

	start := time.Now()
	m.reconnect(ServerConfig{Name: "hung"})
	elapsed := time.Since(start)

	if got := attempts.Load(); got != 6 {
		t.Fatalf("attempts = %d, want the 6-attempt budget", got)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("reconnect took %s; the per-attempt timeout did not bound the dial", elapsed)
	}
}

// TestReconnectStopsOnClose pins prompt shutdown: Close must interrupt a long
// backoff sleep instead of leaving the watcher parked.
func TestReconnectStopsOnClose(t *testing.T) {
	m := NewManager()
	m.reconnectBase = 10 * time.Second // long enough that only Close can wake it
	m.reconnectTimeout = time.Minute
	m.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		return nil, errors.New("dial failed")
	}
	done := make(chan struct{})
	go func() {
		m.reconnect(ServerConfig{Name: "down"})
		close(done)
	}()

	time.Sleep(20 * time.Millisecond) // let it enter the first backoff sleep
	start := time.Now()
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("reconnect took %s to stop after Close", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not stop after Close")
	}
}
