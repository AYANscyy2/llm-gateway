package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"llmgw/internal/testutil"
)

// slowHandler blocks until either release is closed or the request context
// is cancelled, and records which one happened.
type slowHandler struct {
	release   chan struct{}
	started   chan struct{}
	cancelled chan struct{}
}

func (s *slowHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	close(s.started)
	select {
	case <-s.release:
		w.WriteHeader(http.StatusOK)
	case <-r.Context().Done():
		close(s.cancelled)
	}
}

func start(t *testing.T, drain time.Duration, h http.Handler) (addr string, done chan error, stop context.CancelFunc) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- Run(ctx, ln, drain, h, slog.New(slog.DiscardHandler)) }()
	return ln.Addr().String(), done, cancel
}

func TestDrainWaitsForInflight(t *testing.T) {
	testutil.NoLeaks(t)
	h := &slowHandler{release: make(chan struct{}), started: make(chan struct{}), cancelled: make(chan struct{})}
	addr, done, stop := start(t, 5*time.Second, h)

	respc := make(chan *http.Response, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		respc <- resp
	}()
	<-h.started
	stop()

	select {
	case <-done:
		t.Fatal("Run returned while a request was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(h.release)
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if resp := <-respc; resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("in-flight request should complete, got %v", resp)
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
}

func TestDrainTimeoutCancelsInflight(t *testing.T) {
	testutil.NoLeaks(t)
	h := &slowHandler{release: make(chan struct{}), started: make(chan struct{}), cancelled: make(chan struct{})}
	addr, done, stop := start(t, 100*time.Millisecond, h)

	go func() {
		resp, err := http.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-h.started
	t0 := time.Now()
	stop()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if el := time.Since(t0); el < 100*time.Millisecond || el > 2*time.Second {
		t.Fatalf("shutdown took %v, want ≈ drain timeout", el)
	}
	select {
	case <-h.cancelled:
	case <-time.After(time.Second):
		t.Fatal("handler context was not cancelled after drain timeout")
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
}
