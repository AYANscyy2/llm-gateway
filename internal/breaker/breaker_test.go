package breaker

import (
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTest(threshold int) (*Breaker, *clock, *[]string) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	var log []string
	b := New(Options{FailureThreshold: threshold, Cooldown: 30 * time.Second, Now: c.now,
		OnTransition: func(from, to State) { log = append(log, from.String()+">"+to.String()) }})
	return b, c, &log
}

// step is one action in a scripted sequence; "allow" asserts the returned
// value via wantAllow.
type step struct {
	do        string // allow | success | failure | cancel | advance
	wantAllow bool
	advance   time.Duration
	wantState State
}

func TestTransitions(t *testing.T) {
	cases := []struct {
		name  string
		steps []step
		log   string
	}{
		{
			name: "opens at threshold, not before; success resets",
			steps: []step{
				{do: "failure", wantState: Closed},
				{do: "success", wantState: Closed},
				{do: "failure", wantState: Closed},
				{do: "failure", wantState: Open},
				{do: "allow", wantAllow: false, wantState: Open},
			},
			log: "closed>open",
		},
		{
			name: "cooldown then one probe succeeds",
			steps: []step{
				{do: "failure"}, {do: "failure", wantState: Open},
				{do: "advance", advance: 29 * time.Second},
				{do: "allow", wantAllow: false, wantState: Open},
				{do: "advance", advance: time.Second},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
				{do: "allow", wantAllow: false, wantState: HalfOpen},
				{do: "success", wantState: Closed},
				{do: "allow", wantAllow: true, wantState: Closed},
			},
			log: "closed>open open>half_open half_open>closed",
		},
		{
			name: "probe failure reopens with a fresh cooldown",
			steps: []step{
				{do: "failure"}, {do: "failure", wantState: Open},
				{do: "advance", advance: 30 * time.Second},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
				{do: "failure", wantState: Open},
				{do: "advance", advance: 29 * time.Second},
				{do: "allow", wantAllow: false, wantState: Open},
				{do: "advance", advance: time.Second},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
			},
			log: "closed>open open>half_open half_open>open open>half_open",
		},
		{
			name: "cancel releases the probe without deciding",
			steps: []step{
				{do: "failure"}, {do: "failure", wantState: Open},
				{do: "advance", advance: 30 * time.Second},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
				{do: "cancel", wantState: HalfOpen},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
				{do: "allow", wantAllow: false, wantState: HalfOpen},
			},
			log: "closed>open open>half_open",
		},
		{
			name: "late failure while open is ignored",
			steps: []step{
				{do: "failure"}, {do: "failure", wantState: Open},
				{do: "failure", wantState: Open},
				{do: "advance", advance: 30 * time.Second},
				{do: "allow", wantAllow: true, wantState: HalfOpen},
			},
			log: "closed>open open>half_open",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, c, log := newTest(2)
			for i, s := range tc.steps {
				switch s.do {
				case "allow":
					if got := b.Allow(); got != s.wantAllow {
						t.Fatalf("step %d: Allow = %t, want %t", i, got, s.wantAllow)
					}
				case "success":
					b.Success()
				case "failure":
					b.Failure()
				case "cancel":
					b.Cancel()
				case "advance":
					c.advance(s.advance)
				}
				if s.do != "advance" && b.State() != s.wantState {
					t.Fatalf("step %d (%s): state = %s, want %s", i, s.do, b.State(), s.wantState)
				}
			}
			if got := strings.Join(*log, " "); got != tc.log {
				t.Errorf("transitions = %q, want %q", got, tc.log)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	b, c, _ := newTest(1)
	if b.RetryAfter() != 0 {
		t.Fatal("closed breaker has no retry-after")
	}
	b.Failure()
	c.advance(10 * time.Second)
	if got := b.RetryAfter(); got != 20*time.Second {
		t.Fatalf("RetryAfter = %v, want 20s", got)
	}
	c.advance(time.Minute)
	if got := b.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter past cooldown = %v, want 0", got)
	}
}

func TestSingleProbeUnderLoad(t *testing.T) {
	b, c, _ := newTest(1)
	b.Failure()
	c.advance(30 * time.Second)
	for round := range 3 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		allowed := 0
		for range 100 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if b.Allow() {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if allowed != 1 {
			t.Fatalf("round %d: %d goroutines allowed, want exactly 1", round, allowed)
		}
		if b.State() != HalfOpen {
			t.Fatalf("round %d: state = %s", round, b.State())
		}
		b.Cancel() // release for the next round
	}
	b.Allow()
	b.Success()
	if b.State() != Closed {
		t.Fatal("probe success should close")
	}
}
