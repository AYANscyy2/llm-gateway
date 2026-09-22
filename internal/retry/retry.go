// Package retry decides whether and how long to wait before retrying one
// upstream target. It knows nothing about HTTP; the gateway feeds it the
// attempt number and any Retry-After hint and asks for a delay.
package retry

import (
	"context"
	"math/rand/v2"
	"time"
)

// Policy is the backoff configuration. Rand returns [0,1); it is injected
// so tests can pin the jitter.
type Policy struct {
	MaxAttempts   int // per target
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	RetryAfterCap time.Duration
	Rand          func() float64
}

// Next returns how long to wait before attempt n+1 on the same target,
// given that attempt n (1-based) just failed with an optional Retry-After
// hint. ok=false means "don't retry this target": the attempt budget is
// spent, or the upstream asked for a longer pause than the gateway is
// willing to hold a client request for. A Retry-After within the cap is
// honored exactly (no jitter: the upstream named a time); otherwise the
// delay is full jitter, rand(0, min(MaxDelay, BaseDelay·2^(n-1))).
func (p Policy) Next(n int, retryAfter time.Duration) (delay time.Duration, ok bool) {
	if n >= p.MaxAttempts {
		return 0, false
	}
	if retryAfter > 0 {
		if retryAfter > p.RetryAfterCap {
			return 0, false
		}
		return retryAfter, true
	}
	ceiling := p.BaseDelay
	for i := 1; i < n && ceiling < p.MaxDelay; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, p.MaxDelay)
	r := rand.Float64
	if p.Rand != nil {
		r = p.Rand
	}
	return time.Duration(r() * float64(ceiling)), true
}

// Sleeper waits, or returns early when ctx ends. It is an interface so
// tests substitute a fake and never sleep.
type Sleeper interface {
	Sleep(ctx context.Context, d time.Duration) error
}

// TimerSleeper is the real thing.
type TimerSleeper struct{}

// Sleep blocks for d unless ctx is done first, in which case it returns
// ctx.Err() immediately. time.NewTimer plus select is the idiom: the
// timer fires on its channel, ctx.Done() is a channel too, and select
// picks whichever is ready first. Stop releases the timer if ctx won, so
// a cancelled wait doesn't leave a timer live until it would have fired.
func (TimerSleeper) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
