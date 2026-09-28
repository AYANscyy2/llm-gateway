// Package testutil holds helpers shared by tests across packages.
package testutil

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// NoLeaks fails the test if goroutines that did not exist at the time of the
// call are still running when the test finishes. It polls briefly because
// goroutines exit asynchronously after their work is cancelled.
//
// Goroutines belonging to the runtime, the testing framework, and net/http's
// idle-connection keep-alive pool are ignored; the latter is bounded and
// owned by http.Transport, not by request handling.
func NoLeaks(t testing.TB) {
	t.Helper()
	before := goroutineIDs()
	t.Cleanup(func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		var leaked []string
		for {
			leaked = leaked[:0]
			for id, stack := range goroutineIDs() {
				if _, existed := before[id]; !existed {
					leaked = append(leaked, stack)
				}
			}
			if len(leaked) == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if len(leaked) > 0 {
			t.Errorf("%d leaked goroutine(s):\n%s", len(leaked), strings.Join(leaked, "\n"))
		}
	})
}

var ignoredStacks = []string{
	"testing.(*T).Run",
	"testing.RunTests",
	"testing.(*M).Run",
	"testing.tRunner",
	"runtime.goexit",
	"os/signal.signal_recv",
	"os/signal.loop",
	"net/http.(*persistConn).readLoop",
	"net/http.(*persistConn).writeLoop",
	"net/http.(*Transport).dialConnFor",
	"net/http.(*Server).Serve", // httptest servers are closed by t.Cleanup ordering
	"runtime/trace",
	"testing/synctest",
}

// goroutineIDs returns a map of goroutine ID → first stack line for all
// goroutines, minus ignored ones.
func goroutineIDs() map[string]string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	out := make(map[string]string)
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if g == "" {
			continue
		}
		header, _, _ := strings.Cut(g, "\n")
		if !strings.HasPrefix(header, "goroutine ") {
			continue
		}
		ignore := false
		for _, s := range ignoredStacks {
			if strings.Contains(g, s) {
				ignore = true
				break
			}
		}
		if ignore {
			continue
		}
		id := strings.Fields(header)[1]
		out[id] = summarize(g)
	}
	return out
}

func summarize(stack string) string {
	lines := strings.Split(stack, "\n")
	if len(lines) > 6 {
		lines = lines[:6]
	}
	return strings.Join(lines, "\n")
}

// CloseIdleConns drops the shared transport's keep-alive connections.
// Their reader goroutines are owned by http.Transport and outlive the
// request, so a test that finishes right after one must close them or
// NoLeaks sees them in the next test's "after" set.
func CloseIdleConns() {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}
