package main

import (
	"context"
	"runtime"
	"sync"
	"time"
)

// Coordinated omission, and why this generator is open-loop.
//
// A closed-loop generator with W workers sends the next request only after
// the previous one returns. If the server stalls for 200ms, those workers
// simply do not send: the requests that *would* have arrived during the
// stall are never issued, so their latencies never enter the sample. The
// measured tail is then systematically better than what a real client
// population experiences, and the error grows with exactly the stalls we
// care about.
//
// This generator fixes the arrival schedule up front (send[i] = t0 + i/rate)
// and launches each request at its slot no matter how many are already in
// flight, measuring latency from the *intended* send time. A stall shows up
// as elevated latency on every request scheduled during it, which is what a
// queueing client would have seen. Closed-loop lives in closedloop.go and is
// used only for the throughput sweep, where "how many can it finish" is the
// question being asked.

// spinWindow is how long the scheduler busy-waits at the end of each sleep.
//
// A plain timer wakes up late: on this machine time.Timer overshoots by a
// few hundred microseconds fairly consistently, and that overshoot lands in
// every latency sample, because latency is measured from the intended send
// time. It largely cancels when one arm is subtracted from the other, but
// the quantity being measured here is itself a few hundred microseconds, so
// "it cancels" is not good enough. Sleeping until just before the slot and
// then spinning to it costs one generator core — which is why the generator
// gets its own cores — and brings the lag down to the tens of microseconds.
// It is capped at half the arrival interval so that at high rates the
// scheduler is not spinning through most of every slot.
const maxSpinWindow = 2 * time.Millisecond

func spinWindowFor(interval time.Duration) time.Duration {
	return min(maxSpinWindow, interval/2)
}

// waitUntil blocks until t, or until ctx is done.
func waitUntil(ctx context.Context, timer *time.Timer, t time.Time, spin time.Duration) {
	if d := time.Until(t) - spin; d > 0 {
		timer.Reset(d)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
	for time.Now().Before(t) {
		if ctx.Err() != nil {
			return
		}
		// Yield rather than tight-looping: the generator's own request
		// goroutines share these cores and must still get scheduled.
		runtime.Gosched()
	}
}

// openLoopConfig parameterises one run.
type openLoopConfig struct {
	Rate     float64 // requests per second
	Warmup   time.Duration
	Duration time.Duration // measured window, after warmup
	// MaxInflight is a crash guard, not a throttle: reaching it means the
	// system under test cannot keep up at this rate, and the run is marked
	// invalid rather than silently slowed down (which would reintroduce
	// coordinated omission through the back door).
	MaxInflight int
}

// runResult is the raw outcome of one run, before summarising.
type runResult struct {
	samples  []sample
	overflow int // requests dropped because MaxInflight was reached
	start    time.Time
	// measureStart is when the warmup ended; samples intended before it are
	// already excluded from samples.
	measureStart time.Time
	measureEnd   time.Time
}

// runOpen drives cfg.Rate requests per second at issue, for warmup+duration.
//
// Go shape: one goroutine per scheduled request, a WaitGroup for completion,
// and a semaphore channel as the in-flight guard. There is deliberately no
// worker pool, because a pool is what makes a generator closed-loop. Every
// goroutine exits when its request returns or ctx is cancelled, which is the
// request's own context, so the exit condition is the HTTP call itself.
func runOpen(ctx context.Context, cfg openLoopConfig, issue func(ctx context.Context, intended time.Time, i int) sample) runResult {
	interval := time.Duration(float64(time.Second) / cfg.Rate)
	spin := spinWindowFor(interval)
	t0 := time.Now()
	res := runResult{start: t0, measureStart: t0.Add(cfg.Warmup)}
	res.measureEnd = res.measureStart.Add(cfg.Duration)

	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		sem  = make(chan struct{}, cfg.MaxInflight)
		over int
	)
	// Preallocating avoids growing a slice while the measurement runs.
	est := int(cfg.Rate*cfg.Duration.Seconds()) + 64
	samples := make([]sample, 0, est)

	// One timer, reset per slot: a fresh time.After per iteration would
	// leave a timer alive until it fired, thousands per run.
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if !timer.Stop() {
		<-timer.C
	}

	for i := 0; ; i++ {
		intended := t0.Add(time.Duration(i) * interval)
		if !intended.Before(res.measureEnd) {
			break
		}
		waitUntil(ctx, timer, intended, spin)
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		default:
			mu.Lock()
			over++
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func(i int, intended time.Time) {
			defer wg.Done()
			defer func() { <-sem }()
			s := issue(ctx, intended, i)
			// Warmup samples are dropped by intended time, not by count:
			// dropping the first N requests would drop a different slice of
			// wall time at every rate.
			if s.intended.Before(res.measureStart) {
				return
			}
			mu.Lock()
			samples = append(samples, s)
			mu.Unlock()
		}(i, intended)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	res.samples, res.overflow = samples, over
	return res
}
