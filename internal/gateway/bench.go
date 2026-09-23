package gateway

import (
	"context"
	"log/slog"
	"time"
)

// benchLog emits one line per request with the timings the Phase 7 harness
// needs and the usage row cannot carry: microseconds rather than
// milliseconds, and the split between time the handler spent waiting on an
// upstream and time it spent doing its own work.
//
// overhead_us is the headline: handler wall time minus the time blocked in
// provider calls (which includes the semantic tier's embedding call,
// embed_us, as well as the chat attempts) and minus retry backoff
// (backoff_us). Backoff is time the gateway deliberately spends asleep
// between attempts; counting it as overhead would make the retry policy
// look like a performance defect instead of the choice it is. Unlike "gateway p99 minus direct-to-mock p99", which is a
// difference of two percentiles measured on different requests, this is one
// paired number per request, so percentiles over it are percentiles of the
// real per-request overhead.
//
// It is emitted after the synchronous usage write (reported separately as
// usage_write_us) because that write is inside the handler too: for a
// non-streaming response net/http holds the buffered body until the handler
// returns, so the client waits for it and an overhead number that excluded
// it would not match what the load generator measures.
//
// Off unless LLMGW_BENCH_METRICS is set; then it costs one boolean test.
func (g *Gateway) benchLog(ctx context.Context, ev event, usageWrite time.Duration) {
	if !g.bench || ev.started.IsZero() {
		return
	}
	total := time.Since(ev.started)
	attrs := []slog.Attr{
		slog.String("model", ev.Model),
		slog.String("provider", ev.Provider),
		slog.Bool("stream", ev.Stream),
		slog.String("status", string(ev.Status)),
		slog.String("cache", ev.CacheResult),
		slog.Int("attempts", len(ev.Attempts)),
		slog.Int64("total_us", total.Microseconds()),
		slog.Int64("upstream_us", ev.upstream.Microseconds()),
		slog.Int64("overhead_us", overhead(total, ev.upstream+ev.backoff).Microseconds()),
		slog.Int64("backoff_us", ev.backoff.Microseconds()),
		slog.Int64("usage_write_us", usageWrite.Microseconds()),
	}
	if ev.embed > 0 {
		attrs = append(attrs, slog.Int64("embed_us", ev.embed.Microseconds()))
	}
	if ev.ttft > 0 {
		attrs = append(attrs, slog.Int64("ttft_us", ev.ttft.Microseconds()))
	}
	g.logger.LogAttrs(ctx, slog.LevelInfo, "bench", attrs...)
}

// overhead is total minus the time accounted elsewhere, floored at zero. Both come from the same
// monotonic clock and upstream is measured strictly inside total, so a
// negative value is impossible; the floor means that if the accounting is
// ever wrong the harness sees zero rather than a nonsensical negative
// percentile.
func overhead(total, upstream time.Duration) time.Duration {
	if upstream > total {
		return 0
	}
	return total - upstream
}
