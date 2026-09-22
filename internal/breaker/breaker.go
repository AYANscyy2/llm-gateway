// Package breaker implements a per-target circuit breaker: after a run of
// consecutive failures the target is skipped for a cooldown, then a single
// probe request is let through to decide whether it has recovered.
package breaker

import (
	"sync"
	"time"
)

// State is the breaker's position.
type State int

const (
	// Closed: healthy, every call is allowed.
	Closed State = iota
	// Open: failing, calls are refused until the cooldown elapses.
	Open
	// HalfOpen: cooldown elapsed, one probe call is allowed at a time.
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// Options configure a Breaker. Now is injected for tests; OnTransition is
// called outside the lock after every state change.
type Options struct {
	FailureThreshold int
	Cooldown         time.Duration
	Now              func() time.Time
	OnTransition     func(from, to State)
}

// Breaker is safe for concurrent use. The contract: after an Allow that
// returned true, call exactly one of Success, Failure or Cancel. Cancel
// means "no information" (the client went away) and exists so a
// half-open probe that never completes doesn't keep the breaker stuck.
type Breaker struct {
	opts Options

	mu       sync.Mutex
	state    State
	failures int
	openedAt time.Time
	probing  bool
}

// New returns a closed breaker.
func New(o Options) *Breaker {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Breaker{opts: o}
}

// Allow reports whether a call may proceed now. In Open it flips to
// HalfOpen once the cooldown has elapsed; in HalfOpen only one caller at a
// time gets true until that probe reports.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	var tr *transition
	defer b.finish(&tr)
	switch b.state {
	case Closed:
		return true
	case Open:
		if b.opts.Now().Sub(b.openedAt) < b.opts.Cooldown {
			return false
		}
		tr = b.set(HalfOpen)
		b.probing = true
		return true
	default: // HalfOpen
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

// Success resets the breaker to Closed.
func (b *Breaker) Success() {
	b.mu.Lock()
	var tr *transition
	defer b.finish(&tr)
	b.failures = 0
	b.probing = false
	if b.state != Closed {
		tr = b.set(Closed)
	}
}

// Failure counts against the threshold in Closed and re-opens from
// HalfOpen.
func (b *Breaker) Failure() {
	b.mu.Lock()
	var tr *transition
	defer b.finish(&tr)
	b.probing = false
	switch b.state {
	case Closed:
		b.failures++
		if b.failures >= b.opts.FailureThreshold {
			tr = b.open()
		}
	case HalfOpen:
		tr = b.open()
	case Open:
		// A call admitted before the breaker opened, reporting late.
		// Nothing to learn that the open state doesn't already say.
	}
}

// Cancel releases a probe slot without recording an outcome.
func (b *Breaker) Cancel() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}

// State returns the current state without side effects.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// RetryAfter is how long until an Open breaker will admit a probe; zero
// when it isn't Open.
func (b *Breaker) RetryAfter() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != Open {
		return 0
	}
	return max(b.opts.Cooldown-b.opts.Now().Sub(b.openedAt), 0)
}

type transition struct{ from, to State }

// set changes state under the lock and returns the transition for finish
// to report once the lock is released.
func (b *Breaker) set(to State) *transition {
	tr := &transition{from: b.state, to: to}
	b.state = to
	return tr
}

func (b *Breaker) open() *transition {
	b.openedAt = b.opts.Now()
	b.failures = 0
	return b.set(Open)
}

// finish unlocks and then fires the transition callback, so a callback
// that logs (or calls back into the breaker) can't deadlock.
func (b *Breaker) finish(tr **transition) {
	b.mu.Unlock()
	if *tr != nil && b.opts.OnTransition != nil {
		b.opts.OnTransition((*tr).from, (*tr).to)
	}
}
