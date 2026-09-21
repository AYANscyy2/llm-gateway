// Package ratelimit implements per-key token buckets on two dimensions,
// requests per minute and tokens per minute, with a reserve-then-reconcile
// protocol for the token dimension because output tokens are unknown until
// a request completes. State is in-memory and per process.
package ratelimit

import (
	"sync"
	"time"
)

// gauge is one token-bucket dimension. It holds `level` tokens and refills
// toward `cap` at a rate of `cap` per minute, computed lazily from `last`
// on every access. No goroutine or ticker touches it.
//
// All arithmetic is integer, in milliseconds and tokens. `last` advances
// only by the time the refill actually consumed, so a sub-token fraction
// of elapsed time carries over to the next access instead of being lost.
type gauge struct {
	level int64
	last  time.Time
}

const minuteMS = int64(time.Minute / time.Millisecond)

// refill brings the gauge up to date at now under capacity cap. A gauge
// that has never been touched starts full. Two idle minutes always mean
// full: the debt floor is -cap (see reconcile), so that is enough to
// recover from anything, and the short-circuit keeps the multiplication
// below from overflowing for any sane cap.
func (g *gauge) refill(now time.Time, cap int64) {
	if g.last.IsZero() {
		g.level, g.last = cap, now
		return
	}
	elapsed := now.Sub(g.last)
	if elapsed >= 2*time.Minute {
		g.level, g.last = cap, now
		return
	}
	if elapsed > 0 {
		ms := int64(elapsed / time.Millisecond)
		add := ms * cap / minuteMS
		g.level += add
		// Advance last by the whole milliseconds the added tokens account
		// for, never past now; the remainder is still owed to us.
		g.last = g.last.Add(time.Duration(add*minuteMS/cap) * time.Millisecond)
	}
	if g.level >= cap {
		g.level, g.last = cap, now
	}
}

// wait returns how long until the gauge holds at least need tokens.
func (g *gauge) wait(need, cap int64) time.Duration {
	deficit := need - g.level
	if deficit <= 0 {
		return 0
	}
	ms := (deficit*minuteMS + cap - 1) / cap
	return time.Duration(ms) * time.Millisecond
}

// bucket is the per-key state: both gauges under one lock so a request is
// admitted on both dimensions or on neither. The lock is only ever held
// for arithmetic, never across I/O.
type bucket struct {
	mu       sync.Mutex
	requests gauge
	tokens   gauge
	lastUsed time.Time
	// inflight counts reservations not yet reconciled; the janitor never
	// evicts a bucket that has any.
	inflight int
	// evicted is set (under mu) when the janitor removes the bucket from
	// the map, so a caller holding a stale pointer knows to look again.
	evicted bool
}
