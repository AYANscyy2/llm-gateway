package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"

	"llmgw/internal/testutil"
)

func TestStartAdminDisabled(t *testing.T) {
	testutil.NoLeaks(t)
	stop, err := startAdmin("", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	stop()
}

func TestStartAdminServesProfilesAndVars(t *testing.T) {
	testutil.NoLeaks(t)
	// Port 0: the kernel picks a free port, then we ask the listener which
	// one it got. Hardcoding a port would make the test flaky on a busy box.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	stop, err := startAdmin(addr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/vars"} {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
		}
		if len(body) == 0 {
			t.Errorf("GET %s returned an empty body", path)
		}
	}
	http.DefaultClient.CloseIdleConnections()
}
