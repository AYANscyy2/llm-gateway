package provider

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

// timeoutErr is a net.Error whose Timeout() is configurable.
type timeoutErr struct{ timeout bool }

func (e timeoutErr) Error() string   { return "net" }
func (e timeoutErr) Timeout() bool   { return e.timeout }
func (e timeoutErr) Temporary() bool { return false }

var _ net.Error = timeoutErr{}

func TestClassifyTransportError(t *testing.T) {
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"deadline", context.DeadlineExceeded, ErrUpstreamTimeout},
		{"wrapped deadline", errors.Join(errors.New("x"), context.DeadlineExceeded), ErrUpstreamTimeout},
		{"net timeout", timeoutErr{timeout: true}, ErrUpstreamTimeout},
		{"net non-timeout", timeoutErr{}, ErrUpstreamUnavailable},
		{"plain error", errors.New("connection refused"), ErrUpstreamUnavailable},
		{"cancel passes through", context.Canceled, context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyTransportError(tc.in)
			if !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if tc.want == context.Canceled && got != context.Canceled {
				t.Fatalf("cancel must not be wrapped, got %#v", got)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		hdr  string
		want time.Duration
	}{
		{"absent", "", 0},
		{"seconds", "7", 7 * time.Second},
		{"zero", "0", 0},
		{"negative", "-3", 0},
		{"http date in future", now.Add(90 * time.Second).UTC().Format(http.TimeFormat), 90 * time.Second},
		{"http date in past", now.Add(-time.Minute).UTC().Format(http.TimeFormat), 0},
		{"garbage", "soon", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.hdr != "" {
				h.Set("Retry-After", tc.hdr)
			}
			if got := ParseRetryAfter(h, now); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdleTimer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	it := NewIdleTimer(30*time.Millisecond, cancel)
	defer it.Stop()
	for range 3 {
		time.Sleep(15 * time.Millisecond)
		it.Touch()
	}
	if ctx.Err() != nil || it.Fired() {
		t.Fatal("fired despite being touched")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("did not fire after going idle")
	}
	if !it.Fired() {
		t.Fatal("Fired() false after firing")
	}

	// Disabled timer never fires.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	NewIdleTimer(0, cancel2).Touch()
	if ctx2.Err() != nil {
		t.Fatal("disabled timer fired")
	}
}
