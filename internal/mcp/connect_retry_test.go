package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestConnectAllRetryPicksUpLateServer pins the startup retry behavior: a
// server whose first dials fail (a local daemon that is still restarting while
// go-agent starts) must be picked up once it comes back, within the connect
// budget, instead of leaving the process with no tools for its whole lifetime.
func TestConnectAllRetryPicksUpLateServer(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.reconnectBase = 5 * time.Millisecond
	var dials atomic.Int32
	inner := inMemoryDial(t, mgr, &dials)
	mgr.dialFunc = func(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
		if dials.Load() < 2 {
			dials.Add(1)
			return nil, errors.New("dial tcp 127.0.0.1:18080: connect: connection refused")
		}
		return inner(ctx, cfg)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	errs := mgr.ConnectAllRetry(ctx, []ServerConfig{{Name: "shop", URL: "http://127.0.0.1:18080/mcp"}})
	if len(errs) != 0 {
		t.Fatalf("ConnectAllRetry errors = %v, want none after the late connect", errs)
	}
	if got := len(mgr.Tools()); got == 0 {
		t.Fatal("no tools registered after the server came up late")
	}
	if names := mgr.ServerNames(); len(names) != 1 || names[0] != "shop" {
		t.Fatalf("ServerNames = %v, want [shop]", names)
	}
}

// TestConnectAllRetryBoundedByContext pins that a server which never comes
// back still yields the last real dial failure when the budget expires, and
// that the loop ends promptly at the deadline instead of retrying forever.
func TestConnectAllRetryBoundedByContext(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.reconnectBase = 2 * time.Millisecond
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("connect: connection refused")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	errs := mgr.ConnectAllRetry(ctx, []ServerConfig{{Name: "shop", URL: "http://127.0.0.1:18080/mcp"}})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("ConnectAllRetry ran %s, want it bounded by ctx", elapsed)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `mcp server "shop"`) ||
		!strings.Contains(errs[0].Error(), "connection refused") {
		t.Fatalf("errs = %v, want the last real dial failure", errs)
	}
	if dials.Load() < 2 {
		t.Fatalf("dials = %d, want retries within the budget", dials.Load())
	}
}

// TestConnectAllRetryStopsOnClose pins prompt shutdown: closing the manager
// interrupts a long backoff instead of leaving the connect goroutine parked.
func TestConnectAllRetryStopsOnClose(t *testing.T) {
	mgr := NewManager()
	mgr.reconnectBase = 10 * time.Second // long enough that only Close can wake it
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		return nil, errors.New("dial failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.ConnectAllRetry(context.Background(), []ServerConfig{{Name: "shop", URL: "http://127.0.0.1:18080/mcp"}})
	}()

	time.Sleep(20 * time.Millisecond) // let it enter the first backoff sleep
	start := time.Now()
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("ConnectAllRetry took %s to stop after Close", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ConnectAllRetry did not stop after Close")
	}
}

// TestConnectAllRetryReportsConfigErrorImmediately pins that a configuration
// error (here: an HTTP server without a URL) is not retried until the budget
// expires; the failure is returned right away with its original message.
func TestConnectAllRetryReportsConfigErrorImmediately(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.reconnectBase = time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	errs := mgr.ConnectAllRetry(ctx, []ServerConfig{{Name: "shop", Transport: "http"}})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ConnectAllRetry ran %s, want an immediate report of the config error", elapsed)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "http transport requires a url") {
		t.Fatalf("errs = %v, want the missing-url error", errs)
	}
}

// TestConnectAllRetryDoesNotRetryOAuthOrStdio pins that only plain HTTP
// servers are retried. An OAuth server (each transport binds a loopback
// callback listener and may start an interactive flow) and a stdio server
// (a missing command fails identically every time) get a single attempt.
func TestConnectAllRetryDoesNotRetryOAuthOrStdio(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.reconnectBase = time.Second
	var oauthDials, stdioDials atomic.Int32
	mgr.dialFunc = func(_ context.Context, cfg ServerConfig) (*serverConn, error) {
		switch cfg.Name {
		case "oauth":
			oauthDials.Add(1)
		case "local":
			stdioDials.Add(1)
		}
		return nil, errors.New("dial failed")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	errs := mgr.ConnectAllRetry(ctx, []ServerConfig{
		{Name: "oauth", URL: "http://127.0.0.1:18080/mcp", OAuth: &OAuthConfig{}},
		{Name: "local", Command: "echo"},
	})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ConnectAllRetry ran %s, want a single attempt per non-retryable server", elapsed)
	}
	if len(errs) != 2 {
		t.Fatalf("errs = %v, want one error per server", errs)
	}
	if oauthDials.Load() != 1 || stdioDials.Load() != 1 {
		t.Fatalf("dials oauth=%d stdio=%d, want 1 each", oauthDials.Load(), stdioDials.Load())
	}
}

// TestConnectAllRetryHTTPRejections pins the HTTP classification against the
// real SDK transport: a 401 rejection is permanent and reported at once,
// while a transient 500 keeps being retried within the budget.
func TestConnectAllRetryHTTPRejections(t *testing.T) {
	t.Run("401 is permanent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()
		mgr := NewManager()
		defer mgr.Close()
		mgr.reconnectBase = 5 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		errs := mgr.ConnectAllRetry(ctx, []ServerConfig{{Name: "shop", URL: srv.URL + "/mcp"}})
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("ConnectAllRetry ran %s, want an immediate report of the 401", elapsed)
		}
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "Unauthorized") {
			t.Fatalf("errs = %v, want the Unauthorized failure", errs)
		}
	})

	t.Run("500 is retried", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}))
		defer srv.Close()
		mgr := NewManager()
		defer mgr.Close()
		mgr.reconnectBase = 2 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		errs := mgr.ConnectAllRetry(ctx, []ServerConfig{{Name: "shop", URL: srv.URL + "/mcp"}})
		if len(errs) != 1 {
			t.Fatalf("errs = %v, want the last dial failure", errs)
		}
		if requests.Load() < 2 {
			t.Fatalf("requests = %d, want transient 500s retried within the budget", requests.Load())
		}
	})
}
