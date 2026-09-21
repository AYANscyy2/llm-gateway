package ratelimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"llmgw/internal/testutil"
)

// clock is a fake time source; tests advance it explicitly.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestLimiter(c *clock) *Limiter {
	return New(Options{Now: c.now, IdleTTL: 10 * time.Minute, SweepInterval: time.Millisecond})
}

// level reads the raw token gauge, debt included.
func (l *Limiter) level(keyID int64) (req, tok int64) {
	b := l.get(keyID)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.requests.level, b.tokens.level
}

func TestGaugeRefill(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		level     int64
		cap       int64
		elapsed   time.Duration
		wantLevel int64
		wantLast  time.Duration // offset from base, -1 means "now"
	}{
		{name: "partial refill", level: 0, cap: 60, elapsed: 30 * time.Second, wantLevel: 30, wantLast: 30 * time.Second},
		{name: "caps at capacity, last jumps to now", level: 0, cap: 60, elapsed: 90 * time.Second, wantLevel: 60, wantLast: -1},
		{name: "two idle minutes always full", level: -60, cap: 60, elapsed: 2 * time.Minute, wantLevel: 60, wantLast: -1},
		{name: "debt recovers proportionally", level: -30, cap: 60, elapsed: 30 * time.Second, wantLevel: 0, wantLast: 30 * time.Second},
		{name: "sub-token time is carried, not lost", level: 0, cap: 60, elapsed: 1500 * time.Millisecond, wantLevel: 1, wantLast: time.Second},
		{name: "capacity shrink clamps", level: 100, cap: 50, elapsed: 0, wantLevel: 50, wantLast: -1},
		{name: "no time, no change", level: 10, cap: 60, elapsed: 0, wantLevel: 10, wantLast: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := gauge{level: tc.level, last: base}
			now := base.Add(tc.elapsed)
			g.refill(now, tc.cap)
			if g.level != tc.wantLevel {
				t.Errorf("level = %d, want %d", g.level, tc.wantLevel)
			}
			want := base.Add(tc.wantLast)
			if tc.wantLast == -1 {
				want = now
			}
			if !g.last.Equal(want) {
				t.Errorf("last = %s, want %s", g.last.Sub(base), want.Sub(base))
			}
		})
	}

	t.Run("carry accumulates across accesses", func(t *testing.T) {
		g := gauge{level: 0, last: base}
		g.refill(base.Add(1500*time.Millisecond), 60)
		g.refill(base.Add(3000*time.Millisecond), 60)
		if g.level != 3 {
			t.Fatalf("two 1.5s refills at 1/s should give 3 tokens, got %d", g.level)
		}
	})
	t.Run("fresh gauge starts full", func(t *testing.T) {
		var g gauge
		g.refill(base, 42)
		if g.level != 42 || !g.last.Equal(base) {
			t.Fatalf("got level %d last %v", g.level, g.last)
		}
	})
}

func TestGaugeWait(t *testing.T) {
	cases := []struct {
		level, need, cap int64
		want             time.Duration
	}{
		{level: 5, need: 1, cap: 60, want: 0},
		{level: 0, need: 1, cap: 60, want: time.Second},
		{level: 0, need: 1, cap: 90, want: 667 * time.Millisecond}, // ceil
		{level: -150, need: 100, cap: 6000, want: 2500 * time.Millisecond},
		{level: 0, need: 60, cap: 60, want: time.Minute},
	}
	for _, tc := range cases {
		g := gauge{level: tc.level}
		if got := g.wait(tc.need, tc.cap); got != tc.want {
			t.Errorf("wait(level=%d need=%d cap=%d) = %s, want %s", tc.level, tc.need, tc.cap, got, tc.want)
		}
	}
}

func TestReserve(t *testing.T) {
	lim := Limits{RPM: 10, TPM: 100}
	type step struct {
		advance   time.Duration
		tokens    int
		reconcile int // -1: don't reconcile
		wantErr   string
		wantRetry time.Duration
		wantReq   int64
		wantTok   int64
	}
	cases := []struct {
		name  string
		steps []step
	}{
		{name: "take at exactly capacity", steps: []step{
			{tokens: 100, reconcile: -1, wantReq: 9, wantTok: 0},
		}},
		{name: "oversized is a distinct error", steps: []step{
			{tokens: 101, wantErr: "oversized", wantReq: 100, wantTok: 100},
		}},
		{name: "tokens exhausted: rpm not consumed, retry-after from deficit", steps: []step{
			{tokens: 100, reconcile: -1, wantReq: 9, wantTok: 0},
			{tokens: 50, wantErr: "tokens", wantRetry: 30 * time.Second, wantReq: 9, wantTok: 0},
		}},
		{name: "requests exhausted: tpm not consumed", steps: []step{
			{tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1},
			{tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1}, {tokens: 1, reconcile: -1, wantReq: 0, wantTok: 90},
			{tokens: 5, wantErr: "requests", wantRetry: 6 * time.Second, wantReq: 0, wantTok: 90},
		}},
		{name: "both exhausted: retry-after is the max", steps: []step{
			{tokens: 100, reconcile: -1, wantReq: 9, wantTok: 0},
			{tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1},
			{tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1}, {tokens: 0, reconcile: -1, wantReq: 0, wantTok: 0},
			// requests: 1 of 10/min → 6s; tokens: 100 of 100/min → 60s
			{tokens: 100, wantErr: "requests", wantRetry: time.Minute, wantReq: 0, wantTok: 0},
		}},
		{name: "refund of unused reservation", steps: []step{
			{tokens: 80, reconcile: 30, wantReq: 9, wantTok: 70},
		}},
		{name: "overrun goes into debt and later requests wait it out", steps: []step{
			// 100 - 40 reserved = 60; refund 40, charge 160 → -60.
			{tokens: 40, reconcile: 160, wantReq: 9, wantTok: -60},
			{tokens: 1, wantErr: "tokens", wantRetry: 36600 * time.Millisecond, wantReq: 9, wantTok: -60},
			{advance: 36 * time.Second, tokens: 1, wantErr: "tokens", wantRetry: 600 * time.Millisecond, wantReq: 10, wantTok: 0},
			{advance: 600 * time.Millisecond, tokens: 1, reconcile: 1, wantReq: 9, wantTok: 0},
		}},
		{name: "debt floor is -capacity", steps: []step{
			{tokens: 10, reconcile: 100000, wantReq: 9, wantTok: -100},
			{advance: 2 * time.Minute, tokens: 100, reconcile: 100, wantReq: 9, wantTok: 0},
		}},
		{name: "full minute idle restores capacity", steps: []step{
			{tokens: 100, reconcile: -1, wantReq: 9, wantTok: 0},
			{advance: time.Minute, tokens: 100, reconcile: -1, wantReq: 9, wantTok: 0},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			l := newTestLimiter(c)
			for i, s := range tc.steps {
				c.advance(s.advance)
				res, err := l.Reserve(1, lim, s.tokens)
				var limited *LimitedError
				var oversized *OversizedError
				switch {
				case s.wantErr == "" && err != nil:
					t.Fatalf("step %d: unexpected error %v", i, err)
				case s.wantErr == "oversized":
					if !errors.As(err, &oversized) {
						t.Fatalf("step %d: want OversizedError, got %v", i, err)
					}
				case s.wantErr != "":
					if !errors.As(err, &limited) || limited.Dimension != s.wantErr {
						t.Fatalf("step %d: want LimitedError on %s, got %v", i, s.wantErr, err)
					}
					if limited.RetryAfter != s.wantRetry {
						t.Errorf("step %d: retry-after = %s, want %s", i, limited.RetryAfter, s.wantRetry)
					}
				}
				if res != nil && s.reconcile >= 0 {
					res.Reconcile(s.reconcile)
				}
				if s.wantErr == "oversized" {
					if l.Len() != 0 {
						t.Fatalf("step %d: oversized request created a bucket", i)
					}
					continue
				}
				if s.wantReq == 0 && s.wantTok == 0 && s.wantErr == "" && i < len(tc.steps)-1 {
					continue // intermediate step, unchecked
				}
				req, tok := l.level(1)
				if req != s.wantReq || tok != s.wantTok {
					t.Errorf("step %d: levels req=%d tok=%d, want %d/%d", i, req, tok, s.wantReq, s.wantTok)
				}
			}
		})
	}
}

func TestRefundCap(t *testing.T) {
	c := newClock()
	l := newTestLimiter(c)
	lim := Limits{RPM: 10, TPM: 100}
	first, err := l.Reserve(1, lim, 50)
	if err != nil {
		t.Fatal(err)
	}
	// 30s later the gauge has refilled to capacity on its own.
	c.advance(30 * time.Second)
	second, err := l.Reserve(1, lim, 0)
	if err != nil {
		t.Fatal(err)
	}
	second.Reconcile(0)
	if _, tok := l.level(1); tok != 100 {
		t.Fatalf("tokens = %d, want 100 after refill", tok)
	}
	// Refunding the first reservation now must not overfill.
	first.Reconcile(0)
	if _, tok := l.level(1); tok != 100 {
		t.Fatalf("tokens = %d, want 100 (refund capped)", tok)
	}
}

func TestReserveState(t *testing.T) {
	c := newClock()
	l := newTestLimiter(c)
	res, err := l.Reserve(1, Limits{RPM: 60, TPM: 600}, 200)
	if err != nil {
		t.Fatal(err)
	}
	want := State{Limits: Limits{RPM: 60, TPM: 600}, RemainingRequests: 59, RemainingTokens: 400, ResetRequests: time.Second, ResetTokens: 20 * time.Second}
	if res.State != want {
		t.Errorf("state = %+v, want %+v", res.State, want)
	}
	res.Reconcile(1000) // debt: -400
	_, err = l.Reserve(1, Limits{RPM: 60, TPM: 600}, 1)
	var limited *LimitedError
	if !errors.As(err, &limited) {
		t.Fatalf("want limited, got %v", err)
	}
	if limited.State.RemainingTokens != 0 || limited.State.ResetTokens != 100*time.Second {
		t.Errorf("debt state = %+v", limited.State)
	}
	if limited.Error() == "" {
		t.Error("empty message")
	}
}

func TestInvalidLimits(t *testing.T) {
	l := newTestLimiter(newClock())
	if _, err := l.Reserve(1, Limits{RPM: 0, TPM: 1}, 0); !errors.Is(err, ErrInvalidLimits) {
		t.Fatalf("got %v", err)
	}
}

func TestReconcileIdempotent(t *testing.T) {
	c := newClock()
	l := newTestLimiter(c)
	res, _ := l.Reserve(1, Limits{RPM: 10, TPM: 100}, 50)
	res.Reconcile(10)
	res.Reconcile(10)
	if _, tok := l.level(1); tok != 90 {
		t.Fatalf("second reconcile must be a no-op, tokens = %d", tok)
	}
	b := l.get(1)
	if b.inflight != 0 {
		t.Fatalf("inflight = %d", b.inflight)
	}
}

func TestMultiKeyIsolation(t *testing.T) {
	l := newTestLimiter(newClock())
	lim := Limits{RPM: 1, TPM: 100}
	if _, err := l.Reserve(1, lim, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(1, lim, 1); err == nil {
		t.Fatal("key 1 should be exhausted")
	}
	if _, err := l.Reserve(2, lim, 1); err != nil {
		t.Fatalf("key 2 must be unaffected: %v", err)
	}
}

func TestEviction(t *testing.T) {
	c := newClock()
	l := newTestLimiter(c)
	lim := Limits{RPM: 10, TPM: 100}
	res, err := l.Reserve(1, lim, 100)
	if err != nil {
		t.Fatal(err)
	}
	other, err := l.Reserve(2, lim, 1)
	if err != nil {
		t.Fatal(err)
	}
	other.Reconcile(1)

	c.advance(11 * time.Minute)
	if n := l.sweep(c.now()); n != 1 || l.Len() != 1 {
		t.Fatalf("sweep evicted %d (len %d); key 1 has an open reservation and must stay", n, l.Len())
	}

	// Reconcile lands on the live bucket; then it becomes evictable.
	res.Reconcile(100)
	if n := l.sweep(c.now()); n != 1 || l.Len() != 0 {
		t.Fatalf("sweep evicted %d (len %d), want 1/0", n, l.Len())
	}
	// A late second reconcile against the evicted bucket: no panic, no
	// resurrection.
	res.Reconcile(0)
	if l.Len() != 0 {
		t.Fatal("reconcile resurrected an evicted bucket")
	}

	// A stale pointer whose bucket was evicted forces a fresh lookup.
	stale := l.get(3)
	if _, err := l.Reserve(3, lim, 1); err != nil {
		t.Fatal(err)
	}
	stale.mu.Lock()
	stale.evicted = true
	stale.mu.Unlock()
	l.mu.Lock()
	delete(l.buckets, 3)
	l.mu.Unlock()
	if _, err := l.Reserve(3, lim, 1); err != nil || l.Len() != 1 {
		t.Fatalf("reserve after forced evict: err=%v len=%d", err, l.Len())
	}
	if l.get(3) == stale {
		t.Fatal("reserve reused the evicted bucket")
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	testutil.NoLeaks(t)
	c := newClock()
	l := newTestLimiter(c)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	cancel()
	<-done
}

func TestRunEvicts(t *testing.T) {
	testutil.NoLeaks(t)
	c := newClock()
	l := newTestLimiter(c)
	res, err := l.Reserve(1, Limits{RPM: 1, TPM: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	res.Reconcile(0)
	c.advance(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	// The 1ms ticker fires on its own; wait for the effect rather than
	// sleeping a guessed amount.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for l.Len() != 0 {
		select {
		case <-deadline.C:
			t.Fatal("janitor never evicted the idle bucket")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	<-done
}

func TestConcurrentExactAdmission(t *testing.T) {
	const goroutines, cap = 1000, 100
	l := newTestLimiter(newClock())
	lim := Limits{RPM: cap, TPM: 1 << 30}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, negative := 0, false
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := l.Reserve(1, lim, 1)
			if err == nil {
				mu.Lock()
				admitted++
				if res.State.RemainingRequests < 0 {
					negative = true
				}
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if admitted != cap || negative {
		t.Fatalf("admitted %d of %d (negative remaining: %v), want exactly %d", admitted, goroutines, negative, cap)
	}
	if req, _ := l.level(1); req != 0 {
		t.Fatalf("requests level = %d, want 0", req)
	}
}

func TestConcurrentReserveAndReconcile(t *testing.T) {
	const goroutines = 500
	l := newTestLimiter(newClock())
	lim := Limits{RPM: goroutines, TPM: 1000}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				res, err := l.Reserve(1, lim, 100)
				if err == nil {
					res.Reconcile(0)
					return
				}
				// Rejected on tokens: 10 concurrent holders at most. Wait for
				// a refund rather than time; the clock is frozen.
				var limited *LimitedError
				if !errors.As(err, &limited) || limited.Dimension != "tokens" {
					t.Errorf("unexpected error %v", err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	req, tok := l.level(1)
	if req != 0 || tok != 1000 {
		t.Fatalf("final levels req=%d tok=%d, want 0/1000 (every reservation fully refunded)", req, tok)
	}
	if b := l.get(1); b.inflight != 0 {
		t.Fatalf("inflight = %d", b.inflight)
	}
}
