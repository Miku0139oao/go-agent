package webhook

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestServerStartStop(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv, err := NewServer(ServerConfig{Listen: "127.0.0.1:0", Handler: handler})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if srv.Addr() == nil {
		t.Fatal("Addr is nil")
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

func TestNewServerValidatesInput(t *testing.T) {
	if _, err := NewServer(ServerConfig{Listen: "127.0.0.1:0"}); err == nil {
		t.Fatal("a missing handler must be rejected")
	}
	if _, err := NewServer(ServerConfig{Listen: "127.0.0.1:notaport", Handler: http.NotFoundHandler()}); err == nil {
		t.Fatal("an invalid listen address must be rejected")
	}
}
