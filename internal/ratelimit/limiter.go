package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Limits is the effective policy for one key. Both must be positive.
type Limits struct {
	RPM int
	TPM int
}

// State is a snapshot of a key's buckets, for x-ratelimit-* headers.
// Remaining never goes below zero even when the token gauge is in debt;
// Reset is the time until the gauge is full again.
type State struct {
	Limits            Limits
	RemainingRequests int
	RemainingTokens   int
	ResetRequests     time.Duration
	ResetTokens       time.Duration
}

// LimitedError reports a rejected reservation. Dimension is "requests" or
// "tokens" (the first one that failed; RetryAfter covers both).
type LimitedError struct {
	Dimension  string
	Requested  int
	RetryAfter time.Duration
	State      State
}

func (e *LimitedError) Error() string {
	limit, remaining := e.State.Limits.RPM, e.State.RemainingRequests
	if e.Dimension == "tokens" {
		limit, remaining = e.State.Limits.TPM, e.State.RemainingTokens
	}
	return fmt.Sprintf("rate limit reached on %s per minute: limit %d, remaining %d, requested %d; retry in %s",
		e.Dimension, limit, remaining, e.Requested, e.RetryAfter)
}

// OversizedError reports a reservation that exceeds the key's TPM capacity
// and therefore could never be admitted, however long the client waits.
type OversizedError struct {
	Tokens   int
	Capacity int
}

func (e *OversizedError) Error() string {
	return fmt.Sprintf("request needs %d tokens but the key's limit is %d tokens per minute", e.Tokens, e.Capacity)
}

// ErrInvalidLimits is returned for non-positive limits, which config and
// schema validation should have made impossible.
var ErrInvalidLimits = errors.New("ratelimit: limits must be positive")

// Options configure a Limiter. Zero values pick the defaults.
type Options struct {
	// Now is the clock; tests inject a fake one.
	Now func() time.Time
	// IdleTTL is how long a key must be unused before its bucket is
	// evicted. It must be at least two minutes so that a re-created bucket
	// (which starts full) equals what refill would have produced.
	IdleTTL time.Duration
	// SweepInterval is how often Run looks for idle buckets.
	SweepInterval time.Duration
}

const (
	defaultIdleTTL       = 10 * time.Minute
	defaultSweepInterval = time.Minute
)

// Limiter holds one bucket per key. The map is guarded by a plain mutex
// held only for a pointer lookup; the real work happens under each
// bucket's own lock, so unrelated keys contend for nanoseconds at most.
type Limiter struct {
	now           func() time.Time
	idleTTL       time.Duration
	sweepInterval time.Duration

	mu      sync.Mutex
	buckets map[int64]*bucket
}

// New builds a Limiter. It starts no goroutine; call Run for eviction.
func New(o Options) *Limiter {
	l := &Limiter{now: o.Now, idleTTL: o.IdleTTL, sweepInterval: o.SweepInterval, buckets: make(map[int64]*bucket)}
	if l.now == nil {
		l.now = time.Now
	}
	if l.idleTTL < 2*time.Minute {
		l.idleTTL = defaultIdleTTL
	}
	if l.sweepInterval <= 0 {
		l.sweepInterval = defaultSweepInterval
	}
	return l
}

// Reservation is an admitted request's claim on its key's buckets. It must
// be reconciled exactly once; further calls are no-ops.
type Reservation struct {
	b      *bucket
	tokens int64
	limits Limits
	done   bool
	// State is the bucket snapshot taken right after admission.
	State State
}

// Reserve admits one request that expects to use `tokens` tokens, or
// explains why not. Both dimensions are checked under one lock and
// consumed together or not at all. A request larger than the TPM
// capacity gets *OversizedError without touching the bucket.
func (l *Limiter) Reserve(keyID int64, lim Limits, tokens int) (*Reservation, error) {
	if lim.RPM <= 0 || lim.TPM <= 0 {
		return nil, ErrInvalidLimits
	}
	if tokens > lim.TPM {
		return nil, &OversizedError{Tokens: tokens, Capacity: lim.TPM}
	}
	if tokens < 0 {
		tokens = 0
	}
	rpm, tpm, need := int64(lim.RPM), int64(lim.TPM), int64(tokens)
	for {
		b := l.get(keyID)
		b.mu.Lock()
		if b.evicted {
			// Lost a race with the janitor; the map no longer has this
			// pointer, so look up (and create) again.
			b.mu.Unlock()
			continue
		}
		now := l.now()
		b.requests.refill(now, rpm)
		b.tokens.refill(now, tpm)
		b.lastUsed = now

		if b.requests.level < 1 || b.tokens.level < need {
			err := &LimitedError{Dimension: "requests", Requested: 1}
			if b.requests.level >= 1 {
				err.Dimension, err.Requested = "tokens", tokens
			}
			err.RetryAfter = max(b.requests.wait(1, rpm), b.tokens.wait(need, tpm))
			err.State = snapshot(b, lim)
			b.mu.Unlock()
			return nil, err
		}
		b.requests.level--
		b.tokens.level -= need
		b.inflight++
		st := snapshot(b, lim)
		b.mu.Unlock()
		return &Reservation{b: b, tokens: need, limits: lim, State: st}, nil
	}
}

// Reconcile settles the reservation against the tokens actually used.
// Unused reservation is refunded, capped at capacity; overrun puts the
// token gauge into debt (down to -capacity), which later requests wait
// out. Idempotent, and safe on an evicted bucket (it is simply dropped).
func (r *Reservation) Reconcile(actualTokens int) {
	b := r.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	b.inflight--
	if b.evicted {
		return
	}
	tpm := int64(r.limits.TPM)
	now := b.lastUsed // Reconcile is not an access for refill purposes.
	if actualTokens < 0 {
		actualTokens = 0
	}
	b.tokens.refill(now, tpm)
	b.tokens.level += r.tokens - int64(actualTokens)
	if b.tokens.level > tpm {
		b.tokens.level, b.tokens.last = tpm, now
	}
	if b.tokens.level < -tpm {
		b.tokens.level = -tpm
	}
}

// get returns the bucket for keyID, creating it if needed.
func (l *Limiter) get(keyID int64) *bucket {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[keyID]
	if !ok {
		b = &bucket{}
		l.buckets[keyID] = b
	}
	return b
}

// snapshot must be called with b.mu held.
func snapshot(b *bucket, lim Limits) State {
	rpm, tpm := int64(lim.RPM), int64(lim.TPM)
	return State{
		Limits:            lim,
		RemainingRequests: int(max(b.requests.level, 0)),
		RemainingTokens:   int(max(b.tokens.level, 0)),
		ResetRequests:     b.requests.wait(rpm, rpm),
		ResetTokens:       b.tokens.wait(tpm, tpm),
	}
}

// Run evicts idle buckets every SweepInterval until ctx is done. It is the
// Limiter's only goroutine; the caller owns it and must wait for it to
// return before treating the limiter as stopped.
func (l *Limiter) Run(ctx context.Context) {
	t := time.NewTicker(l.sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.sweep(l.now())
		}
	}
}

// sweep drops buckets unused for IdleTTL that have no open reservation.
// Lock order is map → bucket, the same order Reserve never takes (it
// releases the map lock before locking the bucket), so no inversion.
func (l *Limiter) sweep(now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for id, b := range l.buckets {
		b.mu.Lock()
		if b.inflight == 0 && now.Sub(b.lastUsed) >= l.idleTTL {
			b.evicted = true
			delete(l.buckets, id)
			n++
		}
		b.mu.Unlock()
	}
	return n
}

// Len reports how many keys currently have a bucket.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
