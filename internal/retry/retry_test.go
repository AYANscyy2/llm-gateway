package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

var base = Policy{MaxAttempts: 6, BaseDelay: 100 * time.Millisecond, MaxDelay: 800 * time.Millisecond, RetryAfterCap: 5 * time.Second}

func withRand(p Policy, v float64) Policy {
	p.Rand = func() float64 { return v }
	return p
}

func TestNextJitterBounds(t *testing.T) {
	// ceiling per attempt: 100, 200, 400, 800, 800 (capped)
	ceilings := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond}
	for n, ceil := range ceilings {
		attempt := n + 1
		lo, ok := withRand(base, 0).Next(attempt, 0)
		if !ok || lo != 0 {
			t.Errorf("attempt %d rand=0: got %v ok=%t, want 0", attempt, lo, ok)
		}
		hi, ok := withRand(base, 0.999999).Next(attempt, 0)
		if !ok || hi <= ceil-time.Millisecond || hi >= ceil {
			t.Errorf("attempt %d rand≈1: got %v, want just under %v", attempt, hi, ceil)
		}
		mid, _ := withRand(base, 0.5).Next(attempt, 0)
		if mid != ceil/2 {
			t.Errorf("attempt %d rand=0.5: got %v, want %v", attempt, mid, ceil/2)
		}
	}
	// Default rand stays within bounds too.
	for range 200 {
		d, ok := base.Next(3, 0)
		if !ok || d < 0 || d >= 400*time.Millisecond {
			t.Fatalf("default rand out of range: %v", d)
		}
	}
}

func TestNextMaxAttempts(t *testing.T) {
	p := withRand(base, 0.5)
	p.MaxAttempts = 2
	if _, ok := p.Next(1, 0); !ok {
		t.Error("attempt 1 of 2 should allow a retry")
	}
	if _, ok := p.Next(2, 0); ok {
		t.Error("attempt 2 of 2 must stop")
	}
	p.MaxAttempts = 1
	if _, ok := p.Next(1, 0); ok {
		t.Error("max_attempts=1 means never retry")
	}
}

func TestNextRetryAfter(t *testing.T) {
	p := withRand(base, 0.5)
	cases := []struct {
		ra   time.Duration
		want time.Duration
		ok   bool
	}{
		{time.Second, time.Second, true},
		{5 * time.Second, 5 * time.Second, true}, // exactly the cap is honored
		{6 * time.Second, 0, false},              // above it: fail over instead
		{0, 50 * time.Millisecond, true},         // no hint: jitter
	}
	for _, tc := range cases {
		d, ok := p.Next(1, tc.ra)
		if d != tc.want || ok != tc.ok {
			t.Errorf("Next(1, %v) = %v,%t want %v,%t", tc.ra, d, ok, tc.want, tc.ok)
		}
	}
	// Budget still applies with a hint.
	if _, ok := p.Next(6, time.Second); ok {
		t.Error("Retry-After must not extend the attempt budget")
	}
}

func TestTimerSleeperCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	var s TimerSleeper
	err := s.Sleep(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancelled sleep took %v", time.Since(start))
	}
	if err := s.Sleep(context.Background(), 0); err != nil {
		t.Fatalf("zero sleep err = %v", err)
	}
	if err := s.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("short sleep err = %v", err)
	}
}
