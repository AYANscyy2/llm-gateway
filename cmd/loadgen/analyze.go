package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
)

// benchLine is one LLMGW_BENCH_METRICS log line from the gateway.
type benchLine struct {
	Time     time.Time `json:"time"`
	Msg      string    `json:"msg"`
	Total    int64     `json:"total_us"`
	Upstream int64     `json:"upstream_us"`
	Overhead int64     `json:"overhead_us"`
	Usage    int64     `json:"usage_write_us"`
	Backoff  int64     `json:"backoff_us"`
	Embed    int64     `json:"embed_us"`
	TTFT     int64     `json:"ttft_us"`
	Stream   bool      `json:"stream"`
}

// cmdAnalyze merges the gateway's own per-request timings into a result
// file. Only lines inside a repetition's measurement window are counted, so
// warmup requests and other scenarios' traffic are excluded exactly the way
// the client-side samples are.
//
// This is the paired measurement: overhead_us is one number per request
// (handler time minus time blocked upstream), so its p99 is the p99 of the
// gateway's real per-request overhead. The external "gateway p99 minus
// direct p99" in the rendered tables is a difference of percentiles taken
// over different requests, which is a weaker claim and is labelled as one.
func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	resultPath := fs.String("result", "", "results JSON to merge into")
	logPath := fs.String("log", "", "gateway JSON log (one object per line)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *resultPath == "" || *logPath == "" {
		return errors.New("analyze: -result and -log are required")
	}
	var res result
	if err := readJSON(*resultPath, &res); err != nil {
		return err
	}
	// A direct-to-mock arm never reaches the gateway, so there is nothing of
	// its own in the gateway's log; saying so is not a failure.
	if res.Params.Target != "gateway" {
		fmt.Fprintf(os.Stderr, "loadgen: %s targets the %s, no gateway timings to merge\n", *resultPath, res.Params.Target)
		return nil
	}
	f, err := os.Open(*logPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var overhead, upstream, total, usageWrite, backoff, embed, ttft Dist
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	skipped := 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue // docker compose prefixes are not JSON
		}
		var bl benchLine
		if err := json.Unmarshal(line, &bl); err != nil || bl.Msg != "bench" {
			continue
		}
		if !inAnyWindow(bl.Time, res.Runs) {
			skipped++
			continue
		}
		overhead = append(overhead, time.Duration(bl.Overhead)*time.Microsecond)
		upstream = append(upstream, time.Duration(bl.Upstream)*time.Microsecond)
		total = append(total, time.Duration(bl.Total)*time.Microsecond)
		usageWrite = append(usageWrite, time.Duration(bl.Usage)*time.Microsecond)
		backoff = append(backoff, time.Duration(bl.Backoff)*time.Microsecond)
		if bl.Embed > 0 {
			embed = append(embed, time.Duration(bl.Embed)*time.Microsecond)
		}
		if bl.TTFT > 0 {
			ttft = append(ttft, time.Duration(bl.TTFT)*time.Microsecond)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read %s: %w", *logPath, err)
	}
	if len(overhead) == 0 {
		return fmt.Errorf("no bench log lines inside the measurement windows of %s (%d outside); is LLMGW_BENCH_METRICS set?", *resultPath, skipped)
	}
	in := &internalSummary{
		Source: *logPath, Requests: len(overhead),
		Overhead: overhead.Summarize(), Upstream: upstream.Summarize(),
		Total: total.Summarize(), UsageWrite: usageWrite.Summarize(), Backoff: backoff.Summarize(),
	}
	if len(embed) > 0 {
		e := embed.Summarize()
		in.Embed = &e
	}
	if len(ttft) > 0 {
		t := ttft.Summarize()
		in.TTFT = &t
	}
	res.Internal = in
	if err := writeJSON(*resultPath, &res); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "loadgen: merged %d gateway samples into %s (overhead p50=%s p99=%s)\n",
		in.Requests, *resultPath, us(in.Overhead.P50US), us(in.Overhead.P99US))
	return nil
}

func inAnyWindow(t time.Time, runs []runReport) bool {
	for _, r := range runs {
		if !t.Before(r.MeasureStart) && !t.After(r.MeasureEnd) {
			return true
		}
	}
	return false
}
