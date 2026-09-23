package main

import (
	"context"
	"sync"
	"time"
)

// closedLoopConfig drives the throughput sweep: W workers, each sending the
// next request as soon as the previous returns. This is the one place a
// closed loop is the right instrument, because the question is "how many
// requests per second can the system finish", not "what latency does a
// client see". Its latency numbers are service times and understate the
// tail (see openloop.go); the renderer labels them as such.
type closedLoopConfig struct {
	Workers  int
	Warmup   time.Duration
	Duration time.Duration
}

func runClosed(ctx context.Context, cfg closedLoopConfig, issue func(ctx context.Context, intended time.Time, i int) sample) runResult {
	t0 := time.Now()
	res := runResult{start: t0, measureStart: t0.Add(cfg.Warmup)}
	res.measureEnd = res.measureStart.Add(cfg.Duration)

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		samples []sample
	)
	for w := range cfg.Workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				now := time.Now()
				if !now.Before(res.measureEnd) || ctx.Err() != nil {
					return
				}
				// intended == now: a closed-loop worker is never late, which
				// is precisely the blind spot being documented.
				s := issue(ctx, now, w*1_000_000+i)
				if s.intended.Before(res.measureStart) {
					continue
				}
				mu.Lock()
				samples = append(samples, s)
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	res.samples = samples
	return res
}
