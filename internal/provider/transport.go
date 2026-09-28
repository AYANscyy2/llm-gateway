package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// NewTransport is the outbound transport every adapter uses: a clone of
// the stdlib default with ResponseHeaderTimeout set and a larger
// per-host idle pool. http.Client.Timeout stays unset on purpose -- it is
// one deadline for the whole exchange and would cut a long stream --
// so time-to-headers is bounded here and the body by the request context.
//
// The type assertion is checked rather than assumed: http.DefaultTransport
// is documented as *http.Transport, but a program that replaced it should
// get a working client, not a panic inside a constructor.
func NewTransport(responseHeaderTimeout time.Duration) *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	t := base.Clone()
	t.ResponseHeaderTimeout = responseHeaderTimeout
	t.MaxIdleConnsPerHost = 32
	return t
}

// ClassifyTransportError maps an error from http.Client.Do or a body read
// onto the sentinel errors above. Client cancellation is passed through
// unwrapped so the gateway can tell it apart from an upstream fault.
//
// net.Error is an interface with a Timeout() method; errors.As walks the
// wrap chain and succeeds if any link implements it. That is how
// Transport.ResponseHeaderTimeout and dial timeouts, which are not
// context errors, still classify as timeouts.
func ClassifyTransportError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
	case errors.Is(err, context.Canceled):
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
	}
	return fmt.Errorf("%w: %v", ErrUpstreamUnavailable, err)
}

// ParseRetryAfter reads a Retry-After header, which is either delay
// seconds or an HTTP date. Missing, unparsable, or past values yield 0.
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// IdleTimer cancels a stream's context when no upstream event arrives for
// the configured duration. The timer callback runs on a runtime-managed
// goroutine and only calls cancel, so there is nothing to leak. Fired
// lets the stream distinguish its own timeout from a caller's cancel,
// since both surface as context.Canceled on the body read.
type IdleTimer struct {
	d      time.Duration
	cancel context.CancelFunc
	timer  *time.Timer
	fired  atomic.Bool
}

// NewIdleTimer returns an armed timer; d <= 0 disables it.
func NewIdleTimer(d time.Duration, cancel context.CancelFunc) *IdleTimer {
	t := &IdleTimer{d: d, cancel: cancel}
	t.Touch()
	return t
}

// Touch (re)starts the countdown.
func (t *IdleTimer) Touch() {
	if t.d <= 0 {
		return
	}
	if t.timer == nil {
		t.timer = time.AfterFunc(t.d, func() {
			t.fired.Store(true)
			t.cancel()
		})
		return
	}
	t.timer.Reset(t.d)
}

// Fired reports whether the timer expired and cancelled the context.
func (t *IdleTimer) Fired() bool { return t.fired.Load() }

// Duration is the configured idle limit.
func (t *IdleTimer) Duration() time.Duration { return t.d }

// Stop disarms the timer.
func (t *IdleTimer) Stop() {
	if t.timer != nil {
		t.timer.Stop()
	}
}
