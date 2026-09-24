package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"llmgw/internal/testutil"
)

// TestOpenLoopKeepsSchedule: with an instant handler, request i is sent at
// t0 + i/rate, so the lag stays small and the count matches the schedule.
func TestOpenLoopKeepsSchedule(t *testing.T) {
	testutil.NoLeaks(t)
	var intendedSeen []time.Duration
	var start time.Time
	res := runOpen(context.Background(), openLoopConfig{Rate: 200, Warmup: 0, Duration: 200 * time.Millisecond, MaxInflight: 100},
		func(_ context.Context, intended time.Time, i int) sample {
			if i == 0 {
				start = intended
			}
			intendedSeen = append(intendedSeen, intended.Sub(start))
			return sample{intended: intended, lag: time.Since(intended), status: 200}
		})
	// 200 rps for 200ms is 40 slots; allow the final slot to be cut.
	if len(res.samples) < 38 || len(res.samples) > 40 {
		t.Fatalf("got %d samples, want ~40", len(res.samples))
	}
	if res.overflow != 0 {
		t.Errorf("overflow = %d, want 0", res.overflow)
	}
	lag := make(Dist, 0, len(res.samples))
	for _, s := range res.samples {
		lag = append(lag, s.lag)
	}
	// A generator that cannot hold a 5ms schedule on an idle machine would
	// make every latency number suspect; that is what maxLag guards.
	if p99 := lag.Summarize().P99US; p99 > 20_000 {
		t.Errorf("scheduling lag p99 = %dµs on an instant handler", p99)
	}
}

// TestOpenLoopRecordsStallAsLatency is the coordinated-omission regression
// test. One handler stalls; the open-loop generator must report elevated
// latency for the requests that were *due* during the stall, and the
// closed-loop generator over the same handler must not.
func TestOpenLoopRecordsStallAsLatency(t *testing.T) {
	testutil.NoLeaks(t)
	const stall = 300 * time.Millisecond
	var stalled atomic.Bool
	handler := func(_ context.Context, intended time.Time, i int) sample {
		// The first request blocks the (single) upstream for `stall`;
		// everything scheduled meanwhile is still issued by an open loop.
		if i == 0 && stalled.CompareAndSwap(false, true) {
			time.Sleep(stall)
		}
		return sample{intended: intended, lag: time.Since(intended), latency: time.Since(intended), status: 200}
	}
	open := runOpen(context.Background(), openLoopConfig{Rate: 100, Duration: 500 * time.Millisecond, MaxInflight: 1000}, handler)

	openLat := latencies(open)
	if openLat.Summarize().P99US < stall.Microseconds()/2 {
		t.Errorf("open loop hid the stall: p99 = %s, stall = %v", us(openLat.Summarize().P99US), stall)
	}

	stalled.Store(false)
	closed := runClosed(context.Background(), closedLoopConfig{Workers: 1, Duration: 500 * time.Millisecond}, handler)
	closedLat := latencies(closed)
	var slow int
	for _, v := range closedLat {
		if v > 10*time.Millisecond {
			slow++
		}
	}
	// The single closed-loop worker spent the stall *inside* the stalled
	// request, so it issued nothing meanwhile: exactly one sample is slow,
	// and the requests a real client would have sent during the stall are
	// simply absent from the sample. That is coordinated omission, and it is
	// why the tail below looks healthy when the server was not.
	if slow != 1 {
		t.Errorf("closed loop reported %d slow samples, want exactly the stalled one", slow)
	}
	if p99 := closedLat.Summarize().P99US; p99 > (10 * time.Millisecond).Microseconds() {
		t.Errorf("closed-loop p99 = %s; the point of this test is that it looks fine", us(p99))
	}
}

func latencies(r runResult) Dist {
	d := make(Dist, 0, len(r.samples))
	for _, s := range r.samples {
		d = append(d, s.latency)
	}
	return d
}

// TestOpenLoopWarmupExcludedByTime: warmup is a wall-clock window, not a
// request count, so the same warmup means the same seconds at any rate.
func TestOpenLoopWarmupExcludedByTime(t *testing.T) {
	testutil.NoLeaks(t)
	res := runOpen(context.Background(), openLoopConfig{Rate: 100, Warmup: 150 * time.Millisecond, Duration: 150 * time.Millisecond, MaxInflight: 100},
		func(_ context.Context, intended time.Time, i int) sample {
			return sample{intended: intended, status: 200}
		})
	for _, s := range res.samples {
		if s.intended.Before(res.measureStart) {
			t.Fatalf("sample from the warmup window leaked into the measurement")
		}
	}
	if len(res.samples) < 13 || len(res.samples) > 16 {
		t.Errorf("got %d samples, want ~15 (150ms at 100rps)", len(res.samples))
	}
}

// TestOpenLoopOverflowIsRecordedNotThrottled: when the in-flight guard is
// reached the request is dropped and counted. Blocking instead would slow
// the schedule down, which is coordinated omission by another name.
func TestOpenLoopOverflowIsRecordedNotThrottled(t *testing.T) {
	testutil.NoLeaks(t)
	res := runOpen(context.Background(), openLoopConfig{Rate: 500, Duration: 200 * time.Millisecond, MaxInflight: 2},
		func(ctx context.Context, intended time.Time, i int) sample {
			time.Sleep(100 * time.Millisecond)
			return sample{intended: intended, status: 200}
		})
	if res.overflow == 0 {
		t.Fatal("want dropped requests when the in-flight cap is reached")
	}
	r, bad := summarizeRun(1, res, uniqueWorkload{}, false, 1_000_000)
	if r.Overflow != res.overflow {
		t.Errorf("Overflow = %d, want %d", r.Overflow, res.overflow)
	}
	if len(bad) == 0 {
		t.Error("a run with dropped requests must be marked invalid")
	}
}

// TestRunCancellation: cancelling stops the schedule and every goroutine.
func TestRunCancellation(t *testing.T) {
	testutil.NoLeaks(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	res := runOpen(ctx, openLoopConfig{Rate: 100, Duration: 10 * time.Second, MaxInflight: 100},
		func(ctx context.Context, intended time.Time, i int) sample {
			<-ctx.Done()
			return sample{intended: intended, err: ctx.Err()}
		})
	if time.Since(res.start) > 5*time.Second {
		t.Error("cancellation did not stop the run promptly")
	}
}

// TestInvalidRepetitionsExcludedFromMedians: a repetition where the
// generator fell behind measured the generator, not the gateway. It stays in
// the file and in the report, but it must not move the medians.
func TestInvalidRepetitionsExcludedFromMedians(t *testing.T) {
	good := runReport{Index: 1, Valid: true, Latency: Summary{Count: 10, P50US: 100, P99US: 200}}
	alsoGood := runReport{Index: 2, Valid: true, Latency: Summary{Count: 10, P50US: 110, P99US: 210}}
	bad := runReport{Index: 3, Valid: false, Invalid: []string{"lag"}, Latency: Summary{Count: 10, P50US: 90000, P99US: 99000}}

	var res result
	res.Invalid = []string{"run 3: lag"}
	res.aggregate([]runReport{good, alsoGood, bad}, false)
	if res.Latency.Median.P99US > 210 {
		t.Errorf("median p99 = %d; the invalid repetition leaked into it", res.Latency.Median.P99US)
	}
	if len(res.Runs) != 3 {
		t.Errorf("the invalid repetition must still be reported, got %d runs", len(res.Runs))
	}
	if res.Valid {
		t.Error("a result with an invalid repetition must be marked invalid")
	}

	// If nothing is usable, report what there is rather than an empty table.
	var only result
	only.Invalid = []string{"run 1: lag"}
	only.aggregate([]runReport{bad}, false)
	if only.Latency.Median.P99US != 99000 {
		t.Errorf("with no usable run, the numbers should still be reported: %+v", only.Latency.Median)
	}
}
